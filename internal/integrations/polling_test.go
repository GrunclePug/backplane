package integrations

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

func TestProxmoxTaskResult(t *testing.T) {
	const running, done, broken, hang = `{"data":{"status":"running"}}`, `{"data":{"status":"stopped","exitstatus":"OK"}}`, "broken", "hang"
	tests := []struct {
		name    string
		answers []string // the last one repeats
		timeout time.Duration
		want    string
		message string
	}{
		{"finishes", []string{running, done}, 10 * time.Second, "ok", "completed"},
		{"finishes with warnings", []string{`{"data":{"status":"stopped","exitstatus":"WARNINGS: 2"}}`}, 10 * time.Second, "ok", "completed with warnings (2)"},
		{"one failed check doesn't matter", []string{broken, done}, 10 * time.Second, "ok", "completed"},
		{"still running", []string{running}, time.Second, "running", "still running"},
		{"never readable", []string{broken}, time.Second, "unknown", "no such task"},
		{"no longer readable", []string{running, broken}, 1500 * time.Millisecond, "unknown", "no such task"},
		{"never answers", []string{hang}, time.Second, "unknown", "no answer in time"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			checks := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					_, _ = io.WriteString(w, `{"data":"UPID:pve:1"}`)
					return
				}
				mu.Lock()
				answer := tt.answers[min(checks, len(tt.answers)-1)]
				checks++
				mu.Unlock()
				switch answer {
				case broken:
					http.Error(w, "no such task", http.StatusInternalServerError)
				case hang:
					<-r.Context().Done()
				default:
					_, _ = io.WriteString(w, answer)
				}
			}))
			defer srv.Close()

			ctx, cancel := context.WithTimeout(t.Context(), tt.timeout)
			defer cancel()
			res, err := (&ProxmoxProvider{}).ExecuteAction(ctx, srv.Client(), store.Integration{BaseURL: srv.URL}, ActionRequest{
				Action: "vm_start", ExternalID: "pve", GuestType: "qemu", VMID: 101,
			})
			if err != nil || res.Status != tt.want || !strings.Contains(res.Message, tt.message) || res.TaskID != "UPID:pve:1" {
				t.Fatalf("result = %+v, %v; want status %q and message with %q", res, err, tt.want, tt.message)
			}
		})
	}
}

// fakeUniFi is a controller that accepts only the session of its latest login.
type fakeUniFi struct {
	*httptest.Server
	mu       sync.Mutex
	password string
	logins   int // attempts, refused ones included
	session  string
	commands int
}

func newFakeUniFi(t *testing.T) *fakeUniFi {
	f := &fakeUniFi{password: "one"}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeUniFi) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const v1 = "/proxy/network/integration/v1/sites"
	switch {
	case r.URL.Path == v1:
		_, _ = io.WriteString(w, `{"data":[{"id":"s1","internalReference":"default"}]}`)
	case strings.HasPrefix(r.URL.Path, v1):
		_, _ = io.WriteString(w, `{"data":[]}`)
	case r.URL.Path == "/api/auth/login":
		f.logins++
		if body, _ := io.ReadAll(r.Body); !strings.Contains(string(body), `"password":"`+f.password+`"`) {
			http.Error(w, "wrong password", http.StatusForbidden)
			return
		}
		f.session = fmt.Sprintf("session-%d", f.logins)
		http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: f.session})
	default:
		if c, err := r.Cookie("TOKEN"); err != nil || c.Value != f.session {
			http.Error(w, "login required", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost {
			f.commands++
		}
		_, _ = io.WriteString(w, `{"data":[]}`)
	}
}

// expire ends the current session.
func (f *fakeUniFi) expire() {
	f.mu.Lock()
	f.session = "expired"
	f.mu.Unlock()
}

func (f *fakeUniFi) counts() (logins, commands int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logins, f.commands
}

func TestUniFiSessionIsReused(t *testing.T) {
	f := newFakeUniFi(t)
	m := NewManager(nil, nil, nil, nil, 0)
	u := m.providers["unifi"].(*UniFiProvider)
	cfg := store.Integration{ID: 1, Kind: "unifi", BaseURL: f.URL, LocalUsername: "admin", LocalPassword: "one"}

	poll := func() error {
		snap, err := u.Poll(t.Context(), f.Client(), cfg, nil)
		if err == nil && len(snap.PartialErrors) > 0 {
			err = fmt.Errorf("partial: %v", snap.PartialErrors)
		}
		return err
	}
	locate := func() error {
		_, err := u.ExecuteAction(t.Context(), f.Client(), cfg, ActionRequest{Action: "locate_device", MAC: "aa:bb:cc:dd:ee:01"})
		return err
	}
	setPassword := func(controller, saved string) func() {
		return func() {
			f.mu.Lock()
			f.password = controller
			f.mu.Unlock()
			cfg.LocalPassword = saved
		}
	}
	steps := []struct {
		name     string
		before   func()
		run      func() error
		logins   int // by this step
		commands int
		wantErr  string
	}{
		{name: "the first poll logs in", run: poll, logins: 1},
		{name: "the next poll doesn't", run: poll},
		{name: "nor does an action", run: locate, commands: 1},
		{name: "a poll after the session ended", before: f.expire, run: poll, logins: 1},
		{name: "an action after the session ended", before: f.expire, run: locate, logins: 1, commands: 1},
		{name: "the event stream after the session ended", before: f.expire, run: func() error {
			u.watchEventsOnce(t.Context(), f.Client(), cfg, func() {})
			return nil
		}, logins: 1},
		{name: "a connection test checks the credentials", run: func() error {
			_, err := m.TestConnection(t.Context(), cfg)
			return err
		}, logins: 1},
		{name: "a refused login is tried once per poll", before: func() { setPassword("two", "one")(); f.expire() }, run: poll, logins: 1, wantErr: "returned 403"},
		{name: "and again by the next one", run: poll, logins: 1, wantErr: "returned 403"},
		{name: "new credentials", before: setPassword("two", "two"), run: poll, logins: 1},
		{name: "changed credentials don't use the old session", before: setPassword("two", "three"), run: poll, logins: 1, wantErr: "returned 403"},
	}
	for _, s := range steps {
		if s.before != nil {
			s.before()
		}
		logins, commands := f.counts()
		err := s.run()
		if (err != nil) != (s.wantErr != "") || err != nil && !strings.Contains(err.Error(), s.wantErr) {
			t.Fatalf("%s: error = %v, want %q", s.name, err, s.wantErr)
		}
		gotLogins, gotCommands := f.counts()
		if gotLogins-logins != s.logins || gotCommands-commands != s.commands {
			t.Fatalf("%s: %d logins and %d commands, want %d and %d", s.name, gotLogins-logins, gotCommands-commands, s.logins, s.commands)
		}
	}
}

func TestUniFiCallersShareOneLogin(t *testing.T) {
	f := newFakeUniFi(t)
	u := &UniFiProvider{}
	cfg := store.Integration{ID: 1, BaseURL: f.URL, LocalUsername: "admin", LocalPassword: "one"}
	for round := 1; round <= 3; round++ {
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				if err := u.withClassic(t.Context(), f.Client(), cfg, "default", func(cs *classicSession) error {
					return cs.do(t.Context(), f.Client(), http.MethodGet, "/stat/device", nil, nil)
				}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if logins, _ := f.counts(); logins != round {
			t.Fatalf("round %d: %d logins, want one per session", round, logins)
		}
		f.expire()
	}
}

func TestLastSyncIsStoredOnlyOnChange(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sync.db")
	storetest.Create(t, path)
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(ctx, `CREATE TABLE writes (id INTEGER);
		CREATE TRIGGER count_writes AFTER UPDATE ON integrations BEGIN INSERT INTO writes VALUES (NEW.id); END`); err != nil {
		t.Fatal(err)
	}

	failure := "Gateway Timeout"
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch failure {
		case "Gateway Timeout":
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		case "Insufficient Storage":
			w.WriteHeader(http.StatusInsufficientStorage)
			return
		}
		_, _ = io.WriteString(w, "node_memory_MemTotal_bytes 100\nnode_memory_MemAvailable_bytes 50\nnode_uname_info{nodename=\"h\"} 1\n")
	}))
	defer src.Close()
	site, err := st.CreateSite(ctx, "Home", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	it, err := st.CreateIntegration(ctx, store.Integration{SiteID: site.ID, Name: "nas", Kind: "prometheus", BaseURL: src.URL, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := NewManager(st, nil, nil, logger, 0)

	steps := []struct {
		name    string
		failure string
		restart bool
		write   bool
	}{
		{name: "first poll fails", failure: "Gateway Timeout", write: true},
		{name: "same failure", failure: "Gateway Timeout"},
		{name: "first answer", write: true},
		{name: "still fine"},
		{name: "still fine again"},
		{name: "starts failing", failure: "Gateway Timeout", write: true},
		{name: "same failure again", failure: "Gateway Timeout"},
		{name: "fails after a restart", failure: "Gateway Timeout", restart: true},
		{name: "another failure", failure: "Insufficient Storage", write: true},
		{name: "recovers", write: true},
		{name: "fine after a restart", restart: true},
	}
	var lastSuccess time.Time
	var writes int
	for _, s := range steps {
		if s.restart {
			m = NewManager(st, nil, nil, logger, 0)
		}
		failure = s.failure
		if err := m.SyncOne(ctx, it); (err != nil) != (s.failure != "") {
			t.Fatalf("%s: poll error = %v", s.name, err)
		}
		before := writes
		if err := raw.QueryRowContext(ctx, `SELECT COUNT(*) FROM writes`).Scan(&writes); err != nil {
			t.Fatal(err)
		}
		if (writes != before) != s.write {
			t.Fatalf("%s: %d writes, want a write: %v", s.name, writes-before, s.write)
		}
		if snap, _ := m.Live().Snapshot(it.ID); !snap.LastSuccessAt.IsZero() {
			lastSuccess = snap.LastSuccessAt
		}
		got, err := st.GetIntegration(ctx, it.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got.LastError, s.failure) || (got.LastError == "") != (s.failure == "") {
			t.Fatalf("%s: stored error = %q", s.name, got.LastError)
		}
		// A failure must not count as a sync.
		if s.write && (got.LastSyncAt == nil) != lastSuccess.IsZero() || s.write && got.LastSyncAt != nil && !got.LastSyncAt.Equal(lastSuccess) {
			t.Fatalf("%s: stored sync time = %v, want %v", s.name, got.LastSyncAt, lastSuccess)
		}
	}

	// Turning an integration off drops its live data, so its last sync time moves to the database.
	it.Enabled = false
	if err := st.UpdateIntegration(ctx, it); err != nil {
		t.Fatal(err)
	}
	m.ReloadIntegration(ctx, it.ID)
	if got, err := st.GetIntegration(ctx, it.ID); err != nil || got.LastSyncAt == nil || !got.LastSyncAt.Equal(lastSuccess) {
		t.Fatalf("after turning it off: %v, %v; want %v", got.LastSyncAt, err, lastSuccess)
	}
}
