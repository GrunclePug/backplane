package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// system is one that was asked at 07:40, changed by edit.
func system(product, name string, edit func(*integrations.System)) integrations.System {
	at := homeNow.Add(-20 * time.Minute)
	s := integrations.System{IntegrationID: 3, Product: product, Name: name, Page: "https://192.0.2.10/", Installed: "25.10.7", Answered: at, Asked: at}
	if product == integrations.ProductProxmox {
		s.Installed = "9.2.24"
	}
	if edit != nil {
		edit(&s)
	}
	return s
}

func TestHomeSystems(t *testing.T) {
	const tn, pve = integrations.ProductTrueNAS, integrations.ProductProxmox
	for _, tt := range []struct {
		name, product string
		edit          func(*integrations.System)
		icon, line    string
		ask, detail   string
	}{
		{"a new TrueNAS", tn, func(s *integrations.System) { s.Version = "25.10.9" }, "wait", "25.10.7, 25.10.9 is out", "TrueNAS 25.10.9 is out for box", "25.10.7 is installed."},
		{"a new Proxmox release comes before the reminder", pve, func(s *integrations.System) { s.Version, s.Packages, s.Due = "9.3.1", true, true }, "wait", "9.2.24, 9.3.1 is out", "Proxmox 9.3.1 is out for box", "9.2.24 is installed."},
		{"a newer kernel after 30 days", pve, func(s *integrations.System) { s.Packages, s.Due = true, true }, "wait", "Newer packages are waiting", "box is due for updates", "A newer kernel is waiting, and it has been running for over 30 days."},
		{"routine packages", pve, func(s *integrations.System) { s.Packages = true }, "wait", "Newer packages are waiting", "", ""},
		{"waiting for a restart", tn, func(s *integrations.System) { s.Restart = true }, "wait", "Finishes updating when it restarts", "", ""},
		{"nothing for a TrueNAS", tn, nil, "ok", "25.10.7", "", ""},
		{"nothing for a Proxmox VE node", pve, nil, "ok", "9.2.24", "", ""},
		{"can't tell", pve, func(s *integrations.System) {
			s.Version, s.Unknown = "9.3.1", "the API token needs the role PVEAuditor on this node"
		}, "wait", "Can't tell if an update is out: the API token needs the role PVEAuditor on this node", "", ""},
		{"not asked yet", tn, func(s *integrations.System) { *s = integrations.System{Name: "box", Product: tn} }, "off", "Not checked yet", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := input()
			in.systems = []integrations.System{system(tt.product, "box", tt.edit)}
			data := buildHome(in)
			if got := data.Systems[0]; got.Icon != tt.icon || got.Status != tt.line {
				t.Errorf("line = %s %q, want %s %q", got.Icon, got.Status, tt.icon, tt.line)
			}
			if tt.ask == "" {
				if len(data.Asks) != 0 {
					t.Errorf("asks for %+v", data.Asks)
				}
				return
			}
			if len(data.Asks) != 1 {
				t.Fatalf("%d decisions, want one", len(data.Asks))
			}
			if a := data.Asks[0]; a.Kind != "system" || a.Title != tt.ask || a.Detail != tt.detail || a.System.Page != "https://192.0.2.10/" || a.System.Product != tt.product {
				t.Errorf("decision = %+v, want %q %q", a, tt.ask, tt.detail)
			}
		})
	}
}

func TestHomeHeadlineWithSystems(t *testing.T) {
	const tn, pve = integrations.ProductTrueNAS, integrations.ProductProxmox
	pc := []store.ManagedHostWithStatus{box(1, "pc")}
	for _, tt := range []struct {
		name, headline string
		notes          []string
		hosts          []store.ManagedHostWithStatus
		system         integrations.System
	}{
		{"all fine", "Everything is up to date.", []string{"Last checked today at 07:40."}, pc, system(tn, "nas-01", nil)},
		{"no machine", "Everything is up to date.", []string{"Last checked today at 07:40."}, nil, system(tn, "nas-01", nil)},
		{"a Proxmox VE node", "Nothing needs you.", nil, pc, system(pve, "pve-01", nil)},
		{"a restart", "Nothing needs you.", nil, pc, system(tn, "nas-01", func(s *integrations.System) { s.Restart = true })},
		{"not asked yet", "Nothing needs you.", nil, nil, integrations.System{Product: tn, Name: "nas-01"}},
		{"no answer that counts", "Nothing needs you.", nil, pc, system(tn, "nas-01", func(s *integrations.System) { s.Unknown = "no internet" })},
		{"an update next to updates of a machine", "One thing needs you.", nil, []store.ManagedHostWithStatus{box(1, "pc", packages(3))}, system(tn, "nas-01", func(s *integrations.System) { s.Version = "25.10.9" })},
		{"an update", "One thing needs you.", nil, nil, system(tn, "nas-01", func(s *integrations.System) { s.Version = "25.10.9" })},
	} {
		in := input(tt.hosts...)
		in.systems = []integrations.System{tt.system}
		if data := buildHome(in); data.Headline != tt.headline || !slices.Equal(data.Notes, tt.notes) {
			t.Errorf("%s: got %q %q, want %q %q", tt.name, data.Headline, data.Notes, tt.headline, tt.notes)
		}
	}
}

func TestHomeSystemLog(t *testing.T) {
	got := systemLine(system(integrations.ProductTrueNAS, "nas-01", func(s *integrations.System) {
		s.Asked, s.Problem = homeNow.Add(-time.Minute), "it didn't answer in time"
	}), homeNow)
	want := []views.HomeLogLine{{At: "Today at 07:59", Text: "Couldn't be checked: it didn't answer in time"}, {At: "Today at 07:40", Text: "Checked"}}
	if !slices.Equal(got.Log, want) || got.Status != "25.10.7" {
		t.Errorf("got %q %+v, want the last answer and %+v", got.Status, got.Log, want)
	}
}

func TestCheckReply(t *testing.T) {
	for _, tt := range []struct {
		problem, unknown string
		level            string
		start, end       string
	}{
		{"", "", "ok", "box: 25.10.7. Checked today at ", "."},
		{"no route", "", "err", "box: 25.10.7. The check today at ", " failed: no route."},
		{"no route", "no route", "err", "box: Can't tell if an update is out: no route. Checked today at ", "."},
		{"no route", "it runs another version than at the last check", "err",
			"box: Can't tell if an update is out: it runs another version than at the last check. The check today at ", " failed: no route."},
	} {
		sys := system(integrations.ProductTrueNAS, "box", func(s *integrations.System) { s.Problem, s.Unknown = tt.problem, tt.unknown })
		level, got := checkReply([]integrations.System{sys}, homeNow)
		if level != tt.level || !strings.HasPrefix(got, tt.start) || !strings.HasSuffix(got, tt.end) {
			t.Errorf("reply = %s %q, want %s %q … %q", level, got, tt.level, tt.start, tt.end)
		}
	}
}

// A node is updated on its own page, then checked again on the home page.
func TestCheckSystemAgain(t *testing.T) {
	srv, st, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	var packages atomic.Value
	packages.Store(`{"Package":"pve-manager","OldVersion":"9.2.24","Version":"9.3.1"}`)
	pve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api2/json/nodes":
			_, _ = io.WriteString(w, `{"data":[{"node":"pve-07","status":"online","uptime":10}]}`)
		case "/api2/json/nodes/pve-07/apt/versions":
			if p := packages.Load().(string); p != "" {
				_, _ = io.WriteString(w, `{"data":[`+p+`]}`)
				return
			}
			http.Error(w, "forbidden", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer pve.Close()
	sites, err := st.ListSites(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	it, err := st.CreateIntegration(t.Context(), store.Integration{SiteID: sites[0].ID, Name: "Cluster", Kind: "proxmox", BaseURL: pve.URL, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); srv.ints.Start(ctx) }()
	defer func() { cancel(); <-done }()

	page := func(path string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Body.String()
	}
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(page("/home/fragment"), "Proxmox 9.3.1 is out for pve-07"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the release never showed up: %s", page("/home/fragment"))
		}
	}
	home := page("/")
	for _, want := range []string{`data-system="pve-07"`, `href="` + pve.URL + `/#v1:0:=node%2Fpve-07:4:31" target="_blank" rel="noopener noreferrer"`, "TrueNAS 25.10.9 is out for nas-01"} {
		if !strings.Contains(home, want) {
			t.Errorf("the home page lacks %q", want)
		}
	}
	if strings.Contains(home, "Add your first machine") {
		t.Error("a page with systems still asks for a first machine")
	}

	check := func(name string) string {
		req := httptest.NewRequest(http.MethodPost, "/systems/"+strconv.FormatInt(it.ID, 10)+"/check", strings.NewReader(url.Values{"name": {name}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Header().Get("HX-Trigger")
	}
	packages.Store(`{"Package":"pve-manager","OldVersion":"9.3.1","Version":"9.3.1"}`)
	if got := check("pve-07"); !strings.Contains(got, `pve-07: 9.3.1. Checked today at `) || !strings.Contains(got, `"isError":false`) {
		t.Errorf("after the installation: %s", got)
	}
	if got := page("/home/fragment"); strings.Contains(got, "9.3.1 is out") {
		t.Error("the decision is still there")
	}
	packages.Store("")
	if got := check("Cluster"); !strings.Contains(got, `pve-07: 9.3.1. The check today at `) || !strings.Contains(got, "needs the role PVEAuditor") {
		t.Errorf("a check that fails: %s", got)
	}

	dashes, err := st.ListDashboards(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dashes[0].IsPublic = true
	if err := st.UpdateDashboard(t.Context(), dashes[0]); err != nil {
		t.Fatal(err)
	}
	if got := page("/d/" + dashes[0].Slug); !strings.Contains(got, "nas-01") || strings.Contains(got, "25.10.9") || strings.Contains(got, "is out") {
		t.Error("the public dashboard mentions updates, or lacks the systems altogether")
	}
}

func TestToastHeaderIsASCII(t *testing.T) {
	const msg = "nas: can’t reach “nas” … 💥"
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	fleetActionReply(rec, req, "/", "err", msg)
	header := rec.Header().Get("HX-Trigger")
	for _, c := range header {
		if c > 126 {
			t.Fatalf("a browser can't read this header: %s", header)
		}
	}
	var got struct {
		Toast struct{ Message string } `json:"bpToast"`
	}
	if err := json.Unmarshal([]byte(header), &got); err != nil || got.Toast.Message != msg {
		t.Errorf("message = %q, %v", got.Toast.Message, err)
	}
}
