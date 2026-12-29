package monitor

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

func newAlertEnv(t *testing.T) (*store.Store, *Runner, store.Integration) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "alerts.db")
	storetest.Create(t, path)
	st, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	site, err := st.CreateSite(t.Context(), "Home", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	it, err := st.CreateIntegration(t.Context(), store.Integration{
		SiteID: site.ID, Name: "nas", Kind: "prometheus", BaseURL: "http://192.0.2.9:9100", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(st, events.NewBroker(), slog.New(slog.NewTextHandler(io.Discard, nil)), 30*time.Second, 24*time.Hour)
	return st, r, it
}

func openTitles(t *testing.T, st *store.Store) string {
	t.Helper()
	alerts, err := st.ListAlerts(t.Context(), 50)
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, a := range alerts {
		if a.ResolvedAt == nil {
			titles = append(titles, a.Title)
		}
	}
	return strings.Join(titles, "; ")
}

func TestIntegrationIncidentsFollowCurrentState(t *testing.T) {
	type snap = integrations.IntegrationSnapshot
	offline := []store.LiveDevice{{ExternalID: "sw1", Name: "switch", State: "offline"}}
	online := []store.LiveDevice{{ExternalID: "sw1", Name: "switch", State: "online"}}
	damaged := []store.LivePool{{PoolName: "apps", Status: "ONLINE", Healthy: false, Detail: "data corruption"}}

	steps := []struct {
		name string
		snap snap
		want string
	}{
		{"a device already offline at the first poll", snap{Devices: offline}, "switch is offline"},
		{"one failed poll changes nothing", snap{Failures: 1, LastError: "timeout"}, "switch is offline"},
		{"three failed polls", snap{Failures: 3, LastError: "timeout"}, "Can't reach nas; switch is offline"},
		{"a partial answer without the device", snap{PartialErrors: []string{"devices: 500"}}, "switch is offline"},
		{"a partial answer with the device back", snap{Devices: online, PartialErrors: []string{"clients: 500"}}, ""},
		{"a damaged pool that still says online", snap{Devices: online, Pools: damaged}, "Storage pool apps has errors"},
		{"an alert from the source itself", snap{Devices: online, Alerts: []store.LiveAlert{{ID: "u1", Severity: "warning", Text: "Certificate expires"}}}, "Alert from nas"},
		{"everything healthy", snap{Devices: online}, ""},
	}
	st, r, it := newAlertEnv(t)
	for _, s := range steps {
		// Twice, because an unchanged problem must not open a second incident.
		r.HandleIntegrationPoll(t.Context(), it, s.snap)
		r.HandleIntegrationPoll(t.Context(), it, s.snap)
		if got := openTitles(t, st); got != s.want {
			t.Fatalf("%s: open incidents = %q, want %q", s.name, got, s.want)
		}
	}
}

func TestManagerReportsFailedPolls(t *testing.T) {
	st, r, _ := newAlertEnv(t)
	var down atomic.Bool
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "node_memory_MemTotal_bytes 100\nnode_memory_MemAvailable_bytes 50\nnode_uname_info{nodename=\"h\"} 1\n")
	}))
	defer src.Close()
	sites, err := st.ListSites(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	it, err := st.CreateIntegration(t.Context(), store.Integration{SiteID: sites[0].ID, Name: "server", Kind: "prometheus", BaseURL: src.URL, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	m := integrations.NewManager(st, integrations.NewLiveStore(), nil, r.logger, 15*time.Second)
	m.SetPollHandler(r.HandleIntegrationPoll)
	poll := func(wantErr bool) {
		t.Helper()
		if err := m.SyncOne(t.Context(), it); (err != nil) != wantErr {
			t.Fatalf("poll error = %v, want error %v", err, wantErr)
		}
	}

	poll(false)
	down.Store(true)
	poll(true)
	poll(true)
	if got := openTitles(t, st); got != "" {
		t.Fatalf("two failed polls opened %q", got)
	}
	poll(true)
	if got := openTitles(t, st); got != "Can't reach server" {
		t.Fatalf("three failed polls opened %q", got)
	}
	for _, d := range m.Live().ListDevices(it.ID) {
		if d.ShownState() != "stale" {
			t.Fatalf("device of an unreachable source is shown as %q", d.ShownState())
		}
	}
	down.Store(false)
	poll(false)
	if got := openTitles(t, st); got != "" {
		t.Fatalf("still open after recovery: %q", got)
	}
}

func TestNotificationsSurviveWebhookOutage(t *testing.T) {
	st, r, it := newAlertEnv(t)
	var status atomic.Int32
	status.Store(http.StatusServiceUnavailable)
	var mu sync.Mutex
	var got []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if code := int(status.Load()); code != http.StatusOK {
			http.Error(w, "no", code)
			return
		}
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		got = append(got, string(body))
		mu.Unlock()
	}))
	defer hook.Close()
	if err := st.CreateAlertWebhook(t.Context(), "chat", "generic", hook.URL); err != nil {
		t.Fatal(err)
	}
	webhook := func() store.AlertWebhook {
		t.Helper()
		hooks, err := st.ListAlertWebhooks(t.Context())
		if err != nil || len(hooks) != 1 {
			t.Fatalf("webhooks = %v, %v", hooks, err)
		}
		return hooks[0]
	}

	// The problem starts and ends while the webhook is down.
	r.HandleIntegrationPoll(t.Context(), it, integrations.IntegrationSnapshot{Devices: []store.LiveDevice{{ExternalID: "a", Name: "switch", State: "offline"}}})
	r.HandleIntegrationPoll(t.Context(), it, integrations.IntegrationSnapshot{Devices: []store.LiveDevice{{ExternalID: "a", Name: "switch", State: "online"}}})
	r.deliverDue(t.Context(), time.Now())
	if h := webhook(); h.Pending != 2 || !strings.Contains(h.LastError, "503") {
		t.Fatalf("during the outage: pending=%d error=%q", h.Pending, h.LastError)
	}

	// A new Runner has nothing in memory, as after a restart.
	r = NewRunner(st, nil, r.logger, 30*time.Second, 24*time.Hour)
	status.Store(http.StatusOK)
	r.deliverDue(t.Context(), time.Now().Add(time.Hour))
	if len(got) != 2 || !strings.Contains(got[0], `"switch is offline"`) || !strings.Contains(got[1], `"Resolved: switch is offline"`) {
		t.Fatalf("delivered %q, want the problem and then its recovery", got)
	}
	if h := webhook(); h.Pending != 0 || h.LastError != "" {
		t.Fatalf("after recovery: pending=%d error=%q", h.Pending, h.LastError)
	}

	// A notification the receiver refuses must not hold up the next one.
	status.Store(http.StatusBadRequest)
	r.HandleIntegrationPoll(t.Context(), it, integrations.IntegrationSnapshot{Failures: 3, LastError: "x"})
	r.deliverDue(t.Context(), time.Now())
	if h := webhook(); h.Pending != 0 || !strings.Contains(h.LastError, "400") {
		t.Fatalf("after a refusal: pending=%d error=%q", h.Pending, h.LastError)
	}
}

func TestWebhookErrorHidesToken(t *testing.T) {
	_, r, _ := newAlertEnv(t)
	err := r.TestWebhook(t.Context(), store.AlertWebhook{Name: "chat", Kind: "discord", URL: "http://127.0.0.1:1/api/webhooks/1/secret-token"})
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("error = %v, want one without the webhook's token", err)
	}
}

func TestRepeatedKeyStaysOutOfAlerts(t *testing.T) {
	const key = "7f3a9c2e-5b71-4d8e-9a60-c01be2d4f583"
	// Something in between refuses every request and shows what it got.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_ = r.Header.Write(w)
	}))
	defer proxy.Close()

	for _, cfg := range []store.Integration{
		{Kind: "unifi", BaseURL: proxy.URL, APIKey: key},
		{Kind: "unifi", BaseURL: strings.Replace(proxy.URL, "//", "//admin:hunter2@", 1)},
		{Kind: "proxmox", BaseURL: proxy.URL, APIKey: "root@pam!backplane=" + key},
	} {
		st, r, it := newAlertEnv(t)
		if err := st.CreateAlertWebhook(t.Context(), "chat", "generic", "http://127.0.0.1:1/"); err != nil {
			t.Fatal(err)
		}
		cfg.ID, cfg.SiteID, cfg.Name = it.ID, it.SiteID, it.Name
		m := integrations.NewManager(st, integrations.NewLiveStore(), nil, r.logger, 15*time.Second)
		m.SetPollHandler(r.HandleIntegrationPoll)
		for range pollFailureThreshold {
			if err := m.SyncOne(t.Context(), cfg); err == nil {
				t.Fatal("the poll worked")
			}
		}
		saved, err := st.GetIntegration(t.Context(), it.ID)
		if err != nil {
			t.Fatal(err)
		}
		alerts, err := st.ListAlerts(t.Context(), 1)
		if err != nil || len(alerts) != 1 {
			t.Fatalf("alerts = %v, %v; want one", alerts, err)
		}
		due, err := st.DueAlertDeliveries(t.Context(), time.Now().Add(time.Minute))
		if err != nil || len(due) != 1 {
			t.Fatalf("notifications = %v, %v; want one", due, err)
		}
		for where, text := range map[string]string{"integration": saved.LastError, "incident": alerts[0].Message, "webhook": due[0].Message} {
			if !strings.HasSuffix(text, "returned 502: the answer isn't shown, because it repeats the key or password") {
				t.Errorf("%s at %s, %s: %q", cfg.Kind, cfg.BaseURL, where, text)
			}
		}
	}
}

func TestWebAlertHidesSignIn(t *testing.T) {
	st, r, _ := newAlertEnv(t)
	var up atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			panic(http.ErrAbortHandler)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	// Nothing sends this: the notifications stay queued, where the test reads them.
	if err := st.CreateAlertWebhook(t.Context(), "chat", "generic", "http://127.0.0.1:1/"); err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProbe(t.Context(), store.Probe{
		Name: "App", Kind: "http", Target: "http://user:s3cret@" + host + "/health?key=s3cret",
		IntervalSec: 10, TimeoutMS: 2000, ExpectedStatus: 200, FailThreshold: 1, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.CheckOne(t.Context(), p)
	if p, err = st.GetProbe(t.Context(), p.ID); err != nil || p.LastError != "EOF" {
		t.Errorf("last error = %q, %v; want EOF", p.LastError, err)
	}
	up.Store(true)
	r.CheckOne(t.Context(), p)

	for _, want := range []string{srv.URL + ": EOF", srv.URL + " answered in "} {
		due, err := st.DueAlertDeliveries(t.Context(), time.Now().Add(time.Minute))
		if err != nil || len(due) != 1 {
			t.Fatalf("due notifications = %v, %v; want one", due, err)
		}
		if msg := due[0].Message; !strings.HasPrefix(msg, want) {
			t.Errorf("notification says %q, want it to start with %q", msg, want)
		}
		if err := st.FinishAlertDelivery(t.Context(), due[0], ""); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMistypedTargetStaysOutOfAlerts(t *testing.T) {
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://"+r.Host+":bad/?"+r.URL.RawQuery)
		w.WriteHeader(http.StatusFound)
	}))
	defer redirect.Close()
	for _, tc := range []struct{ kind, target, want string }{
		{"http", redirect.URL + "/?key=s3cret", redirect.URL + ": the answer points to an address that isn't a valid URL"},
		{"http", redirect.URL + "/s3cret/health", redirect.URL + ": the answer points to an address that isn't a valid URL"},
		{"http", "http://user:s3/cret@127.0.0.1", "App: the address isn't a valid URL"},
		{"http", "http://s3cret.invalid/x@127.0.0.1", "App: no details, because the address may hold a password. In a password, write / as %2F and @ as %40"},
		{"http", "http://user:s3#cret@127.0.0.1", "App: the address isn't a valid URL"},
		{"http", "http://user:s3%zzcret@127.0.0.1", "App: the address isn't a valid URL"},
		{"tcp", "http://user:s3cret@127.0.0.1/?key=s3cret", "App: the target isn't host:port"},
		{"tcp", "127.0.0.1:1/health?key=s3cret", "App: the target isn't host:port"},
		{"tcp", "s3cret@127.0.0.1:1", "App: the target isn't host:port"},
		{"tcp", "127.0.0.1:1#s3cret", "App: the target isn't host:port"},
		{"icmp", "127.0.0.1#s3cret", "App: invalid character '#' in ICMP target"},
		{"icmp", "user:s3cret@127.0.0.1", "App: invalid character '@' in ICMP target"},
	} {
		st, r, _ := newAlertEnv(t)
		p, err := st.CreateProbe(t.Context(), store.Probe{Name: "App", Kind: tc.kind, Target: tc.target, TimeoutMS: 2000, FailThreshold: 1, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		r.CheckOne(t.Context(), p)
		alerts, err := st.ListAlerts(t.Context(), 1)
		if err != nil || len(alerts) != 1 {
			t.Fatalf("%s: alerts = %v, %v", tc.target, alerts, err)
		}
		if alerts[0].Message != tc.want {
			t.Errorf("%s: alert says %q, want %q", tc.target, alerts[0].Message, tc.want)
		}
	}
}

func TestIncidentEscalatesAndEndsWithItsMonitor(t *testing.T) {
	st, r, it := newAlertEnv(t)
	if err := st.CreateAlertWebhook(t.Context(), "chat", "generic", "http://192.0.2.1/hook"); err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProbe(t.Context(), store.Probe{Name: "web", Kind: "tcp", Target: "127.0.0.1:1", FailThreshold: 1, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	r.HandleIntegrationPoll(t.Context(), it, integrations.IntegrationSnapshot{Failures: 3, LastError: "x"})
	if res := r.CheckOne(t.Context(), p); res.Status != "down" {
		t.Fatalf("probe status = %q", res.Status)
	}
	if got := openTitles(t, st); got != "web is down; Can't reach nas" {
		t.Fatalf("open incidents = %q", got)
	}

	// Getting worse notifies again, and asks for attention again.
	inc := store.Incident{Key: "test:1", Severity: "warning", Source: "test", Title: "Slow"}
	for _, step := range []struct {
		severity string
		notified bool
	}{{"warning", true}, {"warning", false}, {"critical", true}, {"critical", false}, {"warning", false}} {
		inc.Severity = step.severity
		notified, err := st.OpenIncident(t.Context(), inc)
		if err != nil || notified != step.notified {
			t.Fatalf("%s: notified = %v, %v; want %v", step.severity, notified, err, step.notified)
		}
	}
	if resolved, err := st.ResolveIncident(t.Context(), "test:1", "Fine", ""); err != nil || !resolved {
		t.Fatalf("resolve = %v, %v", resolved, err)
	}

	if err := st.DeleteProbe(t.Context(), p.ID); err != nil {
		t.Fatal(err)
	}
	if got := openTitles(t, st); got != "Can't reach nas" {
		t.Fatalf("after deleting the probe: %q", got)
	}
	it.Enabled = false
	if err := st.UpdateIntegration(t.Context(), it); err != nil {
		t.Fatal(err)
	}
	if got := openTitles(t, st); got != "" {
		t.Fatalf("after turning the integration off: %q", got)
	}
}
