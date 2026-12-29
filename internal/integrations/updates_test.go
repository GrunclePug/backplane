package integrations

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

func TestUpdatePage(t *testing.T) {
	for _, tt := range []struct{ product, address, node, want string }{
		{ProductTrueNAS, "https://nas-01.example", "", "https://nas-01.example/ui/system/update"},
		{ProductTrueNAS, "wss://nas-01.example:8443", "", "https://nas-01.example:8443/ui/system/update"},
		{ProductTrueNAS, "https://nas-01.example/api/current", "", "https://nas-01.example/ui/system/update"},
		{ProductTrueNAS, "https://admin:secret@192.0.2.10", "", "https://192.0.2.10/ui/system/update"},
		{ProductProxmox, "https://pve-01.example:8006/", "pve-01", "https://pve-01.example:8006/#v1:0:=node%2Fpve-01:4:31"},
		{ProductProxmox, "http://192.0.2.11:8006", "pve-01", "http://192.0.2.11:8006/#v1:0:=node%2Fpve-01:4:31"},
		{ProductProxmox, "https://pve-01.example", `a:b/"c`, "https://pve-01.example/#v1:0:=node%2Fa%3Ab%2F%22c:4:31"},
		{ProductProxmox, "https://pve-01.example", "", "https://pve-01.example/"},
		{ProductProxmox, "pve-01.example", "pve-01", ""},
		{ProductProxmox, "javascript:alert(1)", "pve-01", ""},
	} {
		if got := updatePage(tt.product, tt.address, tt.node); got != tt.want {
			t.Errorf("page for %s at %s = %q, want %q", tt.product, tt.address, got, tt.want)
		}
	}
}

func TestReadPackages(t *testing.T) {
	const manager = `{"Package":"pve-manager","OldVersion":"9.2.24","Version":"9.2.24"}`
	const helper = `{"Package":"proxmox-kernel-helper","OldVersion":"9.0.4","Version":"9.0.5"}`
	const kernel = `{"Package":"proxmox-kernel-6.17","OldVersion":"6.17.2-1","Version":"6.17.4-1"}`
	const month = 30 * 24 * time.Hour
	for _, tt := range []struct {
		name, packages string
		uptime         time.Duration
		want           System
	}{
		{"nothing", manager, 2 * month, System{Installed: "9.2.24"}},
		{"a release", `{"Package":"pve-manager","OldVersion":"9.2.24","Version":"9.3.1"}`, 0, System{Installed: "9.2.24", Version: "9.3.1", Packages: true}},
		{"a release with two digits", `{"Package":"pve-manager","OldVersion":"9.1.2","Version":"9.10.1"}`, 0, System{Installed: "9.1.2", Version: "9.10.1", Packages: true}},
		{"a newer build of the same release", `{"Package":"pve-manager","OldVersion":"9.2.2","Version":"9.2.24"}`, 0, System{Installed: "9.2.2", Packages: true}},
		{"a kernel after 30 days", manager + "," + kernel, month, System{Installed: "9.2.24", Packages: true, Due: true}},
		{"a kernel before that", manager + "," + kernel, month - time.Second, System{Installed: "9.2.24", Packages: true}},
		{"a kernel helper is no kernel, and is listed twice", manager + "," + helper + "," + helper, 2 * month, System{Installed: "9.2.24", Packages: true}},
		{"a kernel that is already installed", manager + `,{"Package":"proxmox-kernel-6.17.4-1-pve-signed","OldVersion":"6.17.4-1","Version":"6.17.4-1"}`, 2 * month, System{Installed: "9.2.24"}},
		{"a package that isn't installed", manager + `,{"Package":"pve-kernel-6.8","Version":"6.8.1","CurrentState":"NotInstalled"}`, 2 * month, System{Installed: "9.2.24"}},
		{"an empty list", "", 0, System{Problem: "its answer names no version"}},
	} {
		var pkgs []pvePackage
		if err := json.Unmarshal([]byte("["+tt.packages+"]"), &pkgs); err != nil {
			t.Fatal(err)
		}
		var got System
		readPackages(&got, pkgs, tt.uptime)
		if got != tt.want {
			t.Errorf("%s: got %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

func TestProxmoxUpdates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api2/json/nodes":
			_, _ = io.WriteString(w, `{"data":[{"node":"pve-01","status":"online","uptime":5000000},{"node":"pve-02","status":"offline"},
				{"node":"pve-03","status":"online"},{"node":"pve-04","status":"unknown","uptime":10}]}`)
		case "/api2/json/nodes/pve-01/apt/versions":
			_, _ = io.WriteString(w, `{"data":[{"Package":"pve-manager","OldVersion":"9.2.24","Version":"9.2.24"},{"Package":"proxmox-kernel-6.17","OldVersion":"6.17.2-1","Version":"6.17.4-1"}]}`)
		case "/api2/json/nodes/pve-03/apt/versions":
			http.Error(w, `{"data":null}`, http.StatusForbidden)
		case "/api2/json/nodes/pve-04/apt/versions":
			<-r.Context().Done()
		default:
			t.Errorf("asked for %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	ask := func(node string) []System {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		got, err := (&ProxmoxProvider{}).Updates(ctx, store.Integration{Name: "lab", BaseURL: srv.URL, SiteRef: node})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := ask("")
	if len(got) != 4 || got[0].Name != "pve-01" || got[0].Problem != "" || !got[0].Due || got[0].Page != srv.URL+"/#v1:0:=node%2Fpve-01:4:31" {
		t.Fatalf("systems = %+v", got)
	}
	for i, want := range []string{"", "it's offline", "the API token needs the role PVEAuditor on this node", "it didn't answer in time"} {
		if got[i].Problem != want {
			t.Errorf("%s: problem = %q, want %q", got[i].Name, got[i].Problem, want)
		}
	}
	if got := ask("PVE-02"); len(got) != 1 || got[0].Name != "pve-02" {
		t.Errorf("only the chosen node should be asked: %+v", got)
	}
	if got := ask("pve-09"); len(got) != 1 || got[0].Name != "pve-09" || got[0].Problem == "" {
		t.Errorf("a chosen node that doesn't exist: %+v", got)
	}
}

func TestProxmoxNamesNoNodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"data":[]}`) }))
	defer srv.Close()
	got, err := (&ProxmoxProvider{}).Updates(t.Context(), store.Integration{Name: "lab", BaseURL: srv.URL})
	if err != nil || len(got) != 1 || got[0].Name != "lab" || got[0].Problem != "it names no nodes" {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestChosenNodeLeavesItsCluster(t *testing.T) {
	nodes := `{"node":"pve-01","status":"online"}`
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api2/json/nodes" {
			_, _ = io.WriteString(w, `{"data":[`+nodes+`]}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"Package":"pve-manager","OldVersion":"9.2.24","Version":"9.3.1"}]}`)
	}))
	defer srv.Close()
	var systems []System
	ask := func() System {
		t.Helper()
		got, err := (&ProxmoxProvider{}).Updates(t.Context(), store.Integration{Name: "pve-01", BaseURL: srv.URL, SiteRef: "pve-01"})
		if systems = mergeAnswers(systems, got, err, time.Now()); len(systems) != 1 {
			t.Fatalf("systems = %+v", systems)
		}
		return systems[0]
	}
	if s := ask(); s.Version != "9.3.1" {
		t.Fatalf("got %+v", s)
	}
	mu.Lock()
	nodes = `{"node":"pve-02","status":"online"}`
	mu.Unlock()
	if s := ask(); s.Version != "" || !s.Answered.IsZero() || s.Problem != "the cluster has no such node" {
		t.Errorf("the node is gone, but its answer is still there: %+v", s)
	}
}

// fakeTrueNAS answers with the JSON-RPC member that reply returns for a method, or not at all.
func fakeTrueNAS(t *testing.T, reply func(method string) string) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/current" {
			http.NotFound(w, r)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + wsGUID))
		_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:]))
		_ = rw.Flush()
		serveTrueNAS(rw, reply)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func serveTrueNAS(rw *bufio.ReadWriter, reply func(method string) string) {
	for {
		op, data, err := readServerWSFrame(rw.Reader)
		if err != nil || op == wsOpClose {
			return
		}
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(data, &req) != nil {
			return
		}
		if answer := reply(req.Method); answer != "" {
			_ = writeServerWSFrame(rw.Writer, true, wsOpText, fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,%s}`, req.ID, answer))
			_ = rw.Flush()
		}
	}
}

func TestTrueNASUpdates(t *testing.T) {
	const info = `"result":{"hostname":"nas-01","version":"TrueNAS-25.10.7"}`
	failed := func(name, reason string) string {
		return `"result":{"code":"ERROR","status":null,"error":{"errname":"` + name + `","reason":"` + reason + `"},"update_download_progress":null}`
	}
	const denied = `"error":{"code":-32001,"message":"Method call error","data":{"error":13,"errname":"EACCES","reason":"Not authorized"}}`
	const needsRole = "the API key needs the role Readonly Admin"
	for _, tt := range []struct {
		name, info, status string
		want               System
		wantErr            string
	}{
		{name: "a new version", info: info, status: `"result":{"code":"NORMAL","status":{"current_version":{"train":"T"},"new_version":{"version":"25.10.9","manifest":{}}},"error":null}`, want: System{Version: "25.10.9"}},
		{name: "none", info: info, status: `"result":{"code":"NORMAL","status":{"current_version":{"train":"T"},"new_version":null},"error":null}`},
		{name: "nothing for the update profile", info: info, status: failed("ENOPKG", "No releases match specified update profile.")},
		{name: "installed", info: info, status: failed("EREBOOTREQUIRED", "System reboot is required."), want: System{Restart: true}},
		{name: "no internet", info: info, status: failed("ENETUNREACH", "The update server can't be reached."), want: System{Problem: "The update server can't be reached"}},
		{name: "a long reason", info: info, status: failed("EFAULT", strings.Repeat("ä", 300)), want: System{Problem: strings.Repeat("ä", 200) + "…"}},
		{name: "an older TrueNAS", info: info, status: `"error":{"code":-32601,"message":"Method does not exist"}`, want: System{Problem: "only TrueNAS 25.10 and newer can say so"}},
		{name: "a missing right", info: info, status: denied, want: System{Problem: needsRole}},
		{name: "a missing right for everything", info: denied, wantErr: needsRole},
		{name: "a slow answer", info: info, want: System{Problem: "it didn't answer in time"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := fakeTrueNAS(t, func(method string) string {
				switch method {
				case "auth.login_with_api_key":
					return `"result":true`
				case "system.info":
					return tt.info
				}
				return tt.status
			})
			limit := 10 * time.Second
			if tt.status == "" && tt.wantErr == "" {
				limit = time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			// Both forms of the address reach the API, and neither ends up in the link.
			for _, address := range []string{srv.URL, "wss" + strings.TrimPrefix(srv.URL, "https"), srv.URL + "/api/current"} {
				got, err := (&TrueNASProvider{}).Updates(ctx, store.Integration{BaseURL: address, APIKey: "key", InsecureTLS: true})
				if tt.wantErr != "" {
					if err == nil || err.Error() != tt.wantErr {
						t.Fatalf("error = %v, want %q", err, tt.wantErr)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				want := tt.want
				want.Product, want.Name, want.Installed, want.Page = ProductTrueNAS, "nas-01", "25.10.7", srv.URL+"/ui/system/update"
				if len(got) != 1 || got[0] != want {
					t.Fatalf("%s: got %+v, want %+v", address, got, want)
				}
				if limit == time.Second {
					break
				}
			}
		})
	}

	t.Run("stopping the integration ends a question", func(t *testing.T) {
		asked := make(chan struct{})
		srv := fakeTrueNAS(t, func(method string) string {
			if method == "auth.login_with_api_key" {
				return `"result":true`
			}
			close(asked)
			return ""
		})
		ctx, cancel := context.WithCancel(t.Context())
		go func() { <-asked; cancel() }()
		start := time.Now()
		if _, err := (&TrueNASProvider{}).Updates(ctx, store.Integration{BaseURL: srv.URL, APIKey: "key", InsecureTLS: true}); err == nil || time.Since(start) > 5*time.Second {
			t.Errorf("ended after %s with %v", time.Since(start), err)
		}
	})
}

// pretender is a provider whose poll and answers a test sets.
type pretender struct {
	mu          sync.Mutex
	polls, asks int
	firmware    string // of nas-01 in the poll
	answer      func(ctx context.Context, cfg store.Integration) ([]System, error)
}

func (p *pretender) Poll(context.Context, *http.Client, store.Integration, *IntegrationSnapshot) (store.SnapshotPayload, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.polls++
	return store.SnapshotPayload{Devices: []store.LiveDevice{{ExternalID: "nas-01", Name: "nas-01", Firmware: p.firmware}}}, nil
}

func (p *pretender) ExecuteAction(context.Context, *http.Client, store.Integration, ActionRequest) (ActionResult, error) {
	return ActionResult{}, errors.New("not here")
}

func (p *pretender) Updates(ctx context.Context, cfg store.Integration) ([]System, error) {
	p.mu.Lock()
	p.asks++
	answer := p.answer
	p.mu.Unlock()
	return answer(ctx, cfg)
}

func (p *pretender) set(edit func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	edit()
}

// counts returns how often it was polled and asked for updates.
func (p *pretender) counts() (polls, asks int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.polls, p.asks
}

func answers(systems ...System) func(context.Context, store.Integration) ([]System, error) {
	return func(context.Context, store.Integration) ([]System, error) {
		return append([]System(nil), systems...), nil
	}
}

func fails(reason string) func(context.Context, store.Integration) ([]System, error) {
	return func(context.Context, store.Integration) ([]System, error) { return nil, errors.New(reason) }
}

type updatesLab struct {
	*pretender
	t       *testing.T
	st      *store.Store
	m       *Manager
	it      store.Integration
	signals <-chan events.Event
}

// inUpdatesLab runs fn with a manager that has just started, in a bubble where time only passes
// while everything waits.
func inUpdatesLab(t *testing.T, p *pretender, fn func(l *updatesLab)) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "updates.db")
		storetest.Create(t, path)
		st, err := store.Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		site, err := st.CreateSite(t.Context(), "Home", "home", "")
		if err != nil {
			t.Fatal(err)
		}
		it, err := st.CreateIntegration(t.Context(), store.Integration{SiteID: site.ID, Name: "Storage", Kind: "truenas", BaseURL: "https://nas-01.example", Enabled: true, PollIntervalSec: 15})
		if err != nil {
			t.Fatal(err)
		}
		broker := events.NewBroker()
		signals, unsub, err := broker.Subscribe("fleet")
		if err != nil {
			t.Fatal(err)
		}
		defer unsub()
		m := NewManager(st, nil, broker, slog.New(slog.DiscardHandler), 0)
		m.providers["truenas"] = p
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); m.Start(ctx) }()
		synctest.Wait()
		fn(&updatesLab{p, t, st, m, it, signals})
		cancel()
		<-done
	})
}

// after lets time pass and everything it started settle.
func (l *updatesLab) after(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// signalled returns how many fleet signals came since the last call.
func (l *updatesLab) signalled() int {
	for n := 0; ; n++ {
		select {
		case <-l.signals:
		default:
			return n
		}
	}
}

func (l *updatesLab) one() System {
	l.t.Helper()
	systems := l.m.Systems()
	if len(systems) != 1 {
		l.t.Fatalf("systems = %+v, want one", systems)
	}
	return systems[0]
}

var nas = System{Product: ProductTrueNAS, Name: "nas-01", Installed: "25.10.7", Version: "25.10.9"}

func TestUpdatesAreAskedOnTheirOwnSchedule(t *testing.T) {
	p := &pretender{firmware: "25.10.7", answer: answers(nas)}
	inUpdatesLab(t, p, func(l *updatesLab) {
		_, asks := p.counts()
		if s := l.one(); asks != 1 || s.Version != "25.10.9" || s.Unknown != "" || s.Answered.IsZero() || s.IntegrationID != l.it.ID {
			t.Fatalf("after the start: %d questions, %+v", asks, s)
		}
		if n := l.signalled(); n == 0 {
			t.Error("the first answer sent no signal")
		}
		l.after(3*time.Hour + time.Minute)
		if _, asks := p.counts(); asks != 7 {
			t.Errorf("%d questions after three hours, want one every 30 minutes", asks)
		}
		if n := l.signalled(); n != 0 {
			t.Errorf("%d signals although nothing changed", n)
		}
		done := nas
		done.Version = ""
		p.set(func() { p.answer = answers(done) })
		if len(l.m.CheckUpdates(l.it.ID)) != 1 || l.one().Version != "" || l.signalled() != 1 {
			t.Errorf("a check at a click didn't bring the new answer: %+v", l.one())
		}
		if l.m.CheckUpdates(99) != nil {
			t.Error("an integration that doesn't exist was asked")
		}
	})
}

func TestUpdateAnswersStopCounting(t *testing.T) {
	t.Run("a first question that fails", func(t *testing.T) {
		inUpdatesLab(t, &pretender{answer: fails("connection refused")}, func(l *updatesLab) {
			if s := l.one(); s.Name != "Storage" || s.Unknown != "connection refused" || s.Asked.IsZero() || s.Page != "https://nas-01.example/ui/system/update" {
				t.Errorf("got %+v", s)
			}
		})
	})
	t.Run("an answer that gets too old", func(t *testing.T) {
		p := &pretender{answer: answers(nas)}
		inUpdatesLab(t, p, func(l *updatesLab) {
			p.set(func() { p.answer = fails("no route") })
			l.after(59 * time.Minute)
			if s := l.one(); s.Unknown != "" || s.Version != "25.10.9" || s.Problem != "no route" {
				t.Errorf("before an hour: %+v", s)
			}
			l.signalled()
			l.after(2 * time.Minute)
			if s := l.one(); s.Unknown != "no route" {
				t.Errorf("after an hour: %+v", s)
			}
			if l.signalled() == 0 {
				t.Error("no signal when the answer got too old")
			}
			p.set(func() { p.answer = answers(nas) })
			l.after(30 * time.Minute)
			if s := l.one(); s.Unknown != "" || s.Problem != "" {
				t.Errorf("after it worked again: %+v", s)
			}
		})
	})
	t.Run("another version than in the poll", func(t *testing.T) {
		p := &pretender{firmware: "TrueNAS-25.10.7", answer: answers(nas)}
		inUpdatesLab(t, p, func(l *updatesLab) {
			l.after(time.Minute)
			if s := l.one(); s.Unknown != "" {
				t.Fatalf("the same version: %+v", s)
			}
			l.signalled()
			p.set(func() { p.firmware = "25.10.9" })
			l.after(time.Minute)
			if s := l.one(); s.Unknown == "" || l.signalled() != 1 {
				t.Errorf("after an installation: %+v", s)
			}
			// The answer is newer than the last poll, so it counts at once.
			p.set(func() {
				p.firmware, p.answer = "25.10.10", answers(System{Product: ProductTrueNAS, Name: "nas-01", Installed: "25.10.10"})
			})
			l.m.CheckUpdates(l.it.ID)
			if s := l.one(); s.Unknown != "" || s.Installed != "25.10.10" || s.Version != "" {
				t.Errorf("a check after an installation: %+v", s)
			}
		})
	})
	t.Run("a failed question that names another version", func(t *testing.T) {
		p := &pretender{answer: answers(nas)}
		inUpdatesLab(t, p, func(l *updatesLab) {
			p.set(func() {
				p.answer = answers(System{Product: ProductTrueNAS, Name: "nas-01", Installed: "25.10.9", Problem: "no internet"})
			})
			l.m.CheckUpdates(l.it.ID)
			if s := l.one(); s.Unknown != "no internet" {
				t.Errorf("got %+v", s)
			}
		})
	})
}

func TestUpdatesOfClusterNodes(t *testing.T) {
	node := func(name, problem string) System {
		s := System{Product: ProductProxmox, Name: name, Installed: "9.2.24", Version: "9.3.1", Problem: problem}
		if problem != "" {
			s.Installed, s.Version = "", ""
		}
		return s
	}
	p := &pretender{answer: answers(node("pve-01", ""), node("pve-02", ""), node("pve-03", "it's offline"))}
	inUpdatesLab(t, p, func(l *updatesLab) {
		check := func(when string, want ...string) {
			t.Helper()
			var got []string
			for _, s := range l.m.Systems() {
				got = append(got, fmt.Sprintf("%s %s %s", s.Name, s.Version, s.Unknown))
			}
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("%s: %q, want %q", when, got, want)
			}
		}
		check("at first", "pve-01 9.3.1 ", "pve-02 9.3.1 ", "pve-03  it's offline")
		p.set(func() { p.answer = answers(node("pve-01", ""), node("pve-02", "it's offline"), node("pve-03", "")) })
		l.after(31 * time.Minute)
		check("pve-02 went offline", "pve-01 9.3.1 ", "pve-02 9.3.1 ", "pve-03 9.3.1 ")
		l.after(time.Hour)
		check("pve-02 stayed offline", "pve-01 9.3.1 ", "pve-02 9.3.1 it's offline", "pve-03 9.3.1 ")
		p.set(func() { p.answer = answers(node("pve-01", ""), node("pve-02", "")) })
		l.after(30 * time.Minute)
		check("pve-02 came back and pve-03 left", "pve-01 9.3.1 ", "pve-02 9.3.1 ")
	})

	// An integration can be named like its node, which must not cost the node its link.
	first := newUpdateWatch(t.Context(), &ProxmoxProvider{}, store.Integration{Name: "pve-01", Kind: "proxmox", BaseURL: "https://pve-01.example"}).systems
	offline := System{Product: ProductProxmox, Name: "pve-01", Page: "https://pve-01.example/#node", Problem: "it's offline"}
	if got := mergeAnswers(first, []System{offline}, nil, time.Now()); got[0].Page != offline.Page {
		t.Errorf("a node named like its integration lost its link: %+v", got[0])
	}
}

func TestHangingUpdateQuestionLeavesThePollAlone(t *testing.T) {
	p := &pretender{answer: func(ctx context.Context, _ store.Integration) ([]System, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	inUpdatesLab(t, p, func(l *updatesLab) {
		l.after(16 * time.Second)
		polls, _ := p.counts()
		if s := l.one(); polls != 2 || !s.Asked.IsZero() {
			t.Errorf("%d polls while the first question hangs, %+v", polls, s)
		}
		l.after(10 * time.Second)
		if s := l.one(); s.Unknown != "it didn't answer in time" {
			t.Errorf("after the time limit: %+v", s)
		}
		snap, _ := l.m.Live().Snapshot(l.it.ID)
		if snap.Failures != 0 || snap.LastError != "" || len(snap.PartialErrors) != 0 {
			t.Errorf("the question shows in the poll: %+v", snap)
		}
	})
}

func TestCheckAtAClickEndsWithTheIntegration(t *testing.T) {
	p := &pretender{answer: answers(nas)}
	inUpdatesLab(t, p, func(l *updatesLab) {
		p.set(func() {
			p.answer = func(ctx context.Context, _ store.Integration) ([]System, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
		})
		_, before := p.counts()
		connected := make(chan bool, 2)
		for range 2 {
			go func() { connected <- l.m.CheckUpdates(l.it.ID) != nil }()
		}
		l.after(time.Second)
		l.it.Enabled = false
		if err := l.st.UpdateIntegration(l.t.Context(), l.it); err != nil {
			t.Fatal(err)
		}
		l.m.ReloadIntegration(l.t.Context(), l.it.ID)
		synctest.Wait()
		if len(connected) != 2 || <-connected || <-connected {
			t.Error("the checks went on, or said that the system is still connected")
		}
		if _, asks := p.counts(); asks != before+1 {
			t.Errorf("%d questions, want one: the second click still waited when the integration was turned off", asks-before)
		}
	})
}

// A system that accepts the connection and then says nothing must not hold up a shutdown.
func TestHandshakeEndsWhenCancelled(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	time.AfterFunc(100*time.Millisecond, cancel)
	begin := time.Now()
	if _, err := dialWS(ctx, srv.URL, true, true); err == nil || time.Since(begin) > 20*time.Second {
		t.Errorf("err = %v after %s", err, time.Since(begin))
	}
}

type unreachable struct{ Provider }

func (unreachable) Poll(context.Context, *http.Client, store.Integration, *IntegrationSnapshot) (store.SnapshotPayload, error) {
	return store.SnapshotPayload{}, errors.New("no route to host")
}

// What was read at the old address says nothing about the system at the new one.
func TestNewAddressDropsLiveData(t *testing.T) {
	p := &pretender{answer: answers(nas)}
	inUpdatesLab(t, p, func(l *updatesLab) {
		for _, step := range []struct {
			name     string
			change   func()
			imported bool
			keeps    bool
		}{
			{"another name", func() { l.it.Name = "NAS" }, false, true},
			{"an import with the same settings", func() {}, true, true},
			{"another address", func() { l.it.BaseURL = "https://nas-02.example" }, false, false},
			{"an import with another address", func() { l.it.BaseURL = "https://nas-03.example" }, true, false},
			{"another UniFi site", func() { l.it.SiteRef = "garage" }, false, false},
			{"a first local account", func() { l.it.LocalUsername, l.it.LocalPassword = "local", "p" }, false, false},
			{"another local account", func() { l.it.LocalPassword = "q" }, false, true},
		} {
			l.m.providers["truenas"] = p
			l.after(time.Hour)
			before, _ := l.m.Live().Snapshot(l.it.ID)
			l.m.providers["truenas"] = unreachable{}
			step.change()
			if err := l.st.UpdateIntegration(l.t.Context(), l.it); err != nil {
				t.Fatal(err)
			}
			if step.imported {
				l.m.ReconcileAll(l.t.Context())
			} else {
				l.m.ReloadIntegration(l.t.Context(), l.it.ID)
			}
			synctest.Wait()
			if got := l.m.Live().ListDevices(l.it.ID); len(before.Devices) != 1 || (len(got) == 1) != step.keeps {
				t.Errorf("after %s: %d devices, before %d", step.name, len(got), len(before.Devices))
			}
			if it, err := l.st.GetIntegration(l.t.Context(), l.it.ID); err != nil || !step.keeps && (it.LastSyncAt == nil || !it.LastSyncAt.Equal(before.LastSuccessAt)) {
				t.Errorf("after %s: last sync %v, want %v (%v)", step.name, it.LastSyncAt, before.LastSuccessAt, err)
			}
		}
	})
}

func TestNewSettingsDropUpdateAnswers(t *testing.T) {
	p := &pretender{answer: answers(nas)}
	inUpdatesLab(t, p, func(l *updatesLab) {
		release := make(chan struct{})
		// An answer that is on its way ignores that its question was called off.
		p.set(func() {
			p.answer = func(_ context.Context, cfg store.Integration) ([]System, error) {
				if cfg.BaseURL == "https://nas-01.example" {
					<-release
					return []System{nas}, nil
				}
				return []System{{Product: ProductTrueNAS, Name: "nas-02", Installed: "26.4.1"}}, nil
			}
		})
		go l.m.CheckUpdates(l.it.ID)
		synctest.Wait()
		l.it.BaseURL = "https://nas-02.example"
		if err := l.st.UpdateIntegration(l.t.Context(), l.it); err != nil {
			t.Fatal(err)
		}
		l.signalled()
		l.m.ReloadIntegration(l.t.Context(), l.it.ID)
		synctest.Wait()
		if s := l.one(); s.Name != "nas-02" || l.signalled() == 0 {
			t.Fatalf("after pointing it at another system: %+v", s)
		}
		close(release)
		synctest.Wait()
		if s := l.one(); s.Name != "nas-02" || s.Installed != "26.4.1" || l.signalled() != 0 {
			t.Errorf("an answer with the old settings was used: %+v", s)
		}

		p.set(func() { p.answer = fails("connection refused") })
		l.m.ReconcileAll(l.t.Context()) // as after importing a backup
		synctest.Wait()
		if s := l.one(); s.Name != "Storage" || !s.Answered.IsZero() {
			t.Errorf("an import kept the old answer: %+v", s)
		}

		l.signalled()
		l.it.Enabled = false
		if err := l.st.UpdateIntegration(l.t.Context(), l.it); err != nil {
			t.Fatal(err)
		}
		l.m.ReloadIntegration(l.t.Context(), l.it.ID)
		if len(l.m.Systems()) != 0 || l.signalled() != 1 {
			t.Errorf("turned off, but still there: %+v", l.m.Systems())
		}
	})
}
