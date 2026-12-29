package monitor

import (
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

// What a machine runs is gone while Backplane restarts it, and for a moment after that.
func TestNoAlertsAboutARestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "restart.db")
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
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{Name: "nas", Address: "nas.invalid", SSHPort: 22, SSHUser: "ops", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	job, err := st.CreateFleetJob(ctx, store.FleetJob{HostID: host.ID, Kind: store.RestartKind, Actor: store.ActorSchedule, Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	site, err := st.CreateSite(ctx, "Home", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	it, err := st.CreateIntegration(ctx, store.Integration{SiteID: site.ID, Name: "metrics", Kind: "prometheus", BaseURL: "http://192.0.2.9:9100", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	var status atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(int(status.Load())) }))
	defer target.Close()
	p, err := st.CreateProbe(ctx, store.Probe{
		Name: "App", GroupName: "web", Kind: "http", Target: target.URL,
		IntervalSec: 10, TimeoutMS: 2000, ExpectedStatus: 200, FailThreshold: 1, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(st, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 30*time.Second, 24*time.Hour)

	const both = "Can't reach metrics; App is down"
	for _, tt := range []struct {
		name, status      string
		started, finished time.Duration // ago
		want              string
	}{
		{"it restarts", "running", 2 * time.Minute, 0, ""},
		{"it has just come back", "succeeded", 9 * time.Minute, 4 * time.Minute, ""},
		{"it has been back for a while", "succeeded", 9 * time.Minute, 6 * time.Minute, both},
		{"it didn't come back", "failed", 9 * time.Minute, time.Second, both},
		{"nobody ever ended the job", "running", 21 * time.Minute, 0, both},
	} {
		now := time.Now().UTC()
		if _, err := raw.ExecContext(ctx, `UPDATE fleet_jobs SET status = ?, started_at = ?, finished_at = ? WHERE id = ?`,
			tt.status, now.Add(-tt.started), now.Add(-tt.finished), job.ID); err != nil {
			t.Fatal(err)
		}
		status.Store(http.StatusServiceUnavailable)
		r.CheckOne(ctx, p)
		r.HandleIntegrationPoll(ctx, it, integrations.IntegrationSnapshot{Failures: 3, LastError: "timeout"})
		if got := openTitles(t, st); got != tt.want {
			t.Errorf("%s: open incidents = %q, want %q", tt.name, got, tt.want)
		}

		// A problem from before ends at any time.
		status.Store(http.StatusOK)
		r.CheckOne(ctx, p)
		r.HandleIntegrationPoll(ctx, it, integrations.IntegrationSnapshot{})
		if got := openTitles(t, st); got != "" {
			t.Errorf("%s: still open once everything answers: %q", tt.name, got)
		}
	}

	// Of several devices, one can be over its problem while another one gets its own.
	poll := func(alpha, beta, want string) {
		t.Helper()
		r.HandleIntegrationPoll(ctx, it, integrations.IntegrationSnapshot{LastSuccessAt: time.Now(), Devices: []store.LiveDevice{
			{ExternalID: "a", Name: "alpha", State: alpha}, {ExternalID: "b", Name: "beta", State: beta},
		}})
		if got := openTitles(t, st); got != want {
			t.Errorf("alpha %s, beta %s: open incidents = %q, want %q", alpha, beta, got, want)
		}
	}
	poll("offline", "online", "alpha is offline")
	if _, err := raw.ExecContext(ctx, `UPDATE fleet_jobs SET status = 'running', started_at = ? WHERE id = ?`, time.Now().UTC(), job.ID); err != nil {
		t.Fatal(err)
	}
	poll("offline", "offline", "alpha is offline")
	poll("online", "offline", "")
}

func TestNotificationEndsWithALink(t *testing.T) {
	st, r, it := newAlertEnv(t)
	var got string
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		got = string(body)
	}))
	defer hook.Close()
	const home = "https://backplane.example"
	if err := st.CreateAlertWebhook(t.Context(), "chat", "discord", hook.URL, home); err != nil {
		t.Fatal(err)
	}
	// A long text loses its own end, not the link.
	r.HandleIntegrationPoll(t.Context(), it, integrations.IntegrationSnapshot{Failures: 3, LastError: strings.Repeat("too long ", 1000)})
	r.deliverDue(t.Context(), time.Now())
	if !strings.Contains(got, home+`"`) || !strings.Contains(got, "Can't reach nas") {
		t.Errorf("the notification has no link at its end: %.200q ... %.100q", got, got[max(0, len(got)-100):])
	}
}
