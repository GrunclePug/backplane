package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/fleet"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

// A --plan-hash tells arcus that every step was reviewed. An update never carries one, so a
// change that needs a review can't slip in with it, whatever previews are stored.
func TestFleetUpdateNeverAppliesReviewedPlans(t *testing.T) {
	const reason = "removes managed file: /etc/example.conf"
	sha, planHash := strings.Repeat("a", 40), strings.Repeat("b", 64)

	type env struct {
		srv   *Server
		tok   string
		hosts []store.ManagedHost
		cmds  chan string
	}
	setup := func(t *testing.T, tendVersion string, hostCount int) env {
		t.Helper()
		ctx := t.Context()
		e := env{cmds: make(chan string, 8)}
		dialer := &funcTendDialer{fn: func(_ context.Context, _ bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
			if strings.Contains(cmd, " run --non-interactive") {
				e.cmds <- cmd
			}
			return bpssh.ExecResult{}, nil
		}}
		srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, dialer)
		e.srv = srv
		u, err := st.CreateInitialUser(ctx, "admin", "secretpassword123")
		if err != nil {
			t.Fatal(err)
		}
		if e.tok, err = st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1"); err != nil {
			t.Fatal(err)
		}
		for i := range hostCount {
			name := "node-" + strconv.Itoa(i+1)
			h, err := st.CreateManagedHost(ctx, store.ManagedHost{
				Name: name, Address: name + ".example.invalid", SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			if err := st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
				HostID: h.ID, CheckedAt: now, Reachable: true, DotTracked: true, DotRepoRoot: "/opt/dot", DotCommit: sha, PendingSteps: 1,
				StatusJSON: `{"schema_version":1,"arcus_version":"0.22.1","os_backend":"arch","dot":{"tracked":true,"commit":"` + sha + `"},"plan":{"steps":[{"stage":9,"stage_name":"user setup","description":"remove config"}],"review_reasons":["` + reason + `"]},"doctor":{"issues":0}}`,
			}, h.ConfigVersion); err != nil {
				t.Fatal(err)
			}
			if err := st.UpdateManagedHostTendSnapshot(ctx, h.ID, h.ConfigVersion, store.TendSnapshotUpdate{
				Version: tendVersion, TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, PackagesCount: 1,
				TendJSON: `{"schema_version":2,"tend_version":"` + tendVersion + `","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","packages_count":1,"sudo_ready":true,"lock_held":false}`,
			}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpdateManagedHostDotFetch(ctx, h.ID, h.ConfigVersion, "master", sha, "", false, "", 0, 0, "", "", now); err != nil {
				t.Fatal(err)
			}
			j, err := st.CreateFleetJob(ctx, store.FleetJob{
				HostID: h.ID, Kind: "preview", Actor: "admin", Status: "running", Action: "apply",
				HostConfigVersion: h.ConfigVersion, HostMutationSeq: h.MutationSeq,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.CompleteFleetJob(ctx, j.ID, store.FleetJobCompletion{
				Status: "succeeded", ResultPlanHash: planHash,
				PlanJSON: `{"schema_version":1,"plan_hash":"` + planHash + `","requires_interactive":false,"review_reasons":["` + reason + `"],"dot":{"tracked":true,"dirty":false,"commit":"` + sha + `"},"steps":[{"stage":9,"stage_name":"user setup","description":"remove config"}]}`,
			}); err != nil {
				t.Fatal(err)
			}
			e.hosts = append(e.hosts, h)
		}
		return e
	}
	do := func(e env, method, target string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", "https://example.com")
			req.Header.Set("HX-Request", "true")
			req.Host = "example.com"
		}
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: e.tok})
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	nextCmd := func(t *testing.T, e env) string {
		t.Helper()
		select {
		case cmd := <-e.cmds:
			return cmd
		case <-time.After(5 * time.Second):
			t.Fatal("no tend run command was dispatched")
			return ""
		}
	}

	update := func(t *testing.T, e env, extra url.Values) {
		t.Helper()
		form := url.Values{}
		for k, v := range extra {
			form[k] = v
		}
		for _, h := range e.hosts {
			form.Add("host_ids", strconv.FormatInt(h.ID, 10))
		}
		if rec := do(e, http.MethodPost, "/fleet/update", form); rec.Code != http.StatusNoContent {
			t.Fatalf("POST /fleet/update = %d: %s", rec.Code, rec.Body.String())
		}
	}

	t.Run("two machines with reviewed plans", func(t *testing.T) {
		e := setup(t, "0.3.2", 2)
		page := do(e, http.MethodGet, "/", nil).Body.String()
		for _, h := range e.hosts {
			if !strings.Contains(page, h.Name+" has 1 setup change to review") {
				t.Fatalf("home page doesn't ask to review the change on %s:\n%s", h.Name, page)
			}
		}
		update(t, e, url.Values{"preview_job_id": {"1"}, "plan_hash": {planHash}})
		for range e.hosts {
			if cmd := nextCmd(t, e); strings.Contains(cmd, "--plan-hash") || !strings.Contains(cmd, "--apply-safe-arcus") {
				t.Fatalf("an update must leave reviewed plans to arcus, got %q", cmd)
			}
		}
	})

	t.Run("tend without safe apply only checks arcus", func(t *testing.T) {
		e := setup(t, "0.2.2", 1)
		update(t, e, nil)
		if cmd := nextCmd(t, e); strings.Contains(cmd, "--plan-hash") || strings.Contains(cmd, "--apply-safe-arcus") {
			t.Fatalf("tend without safe apply must run arcus check-only, got %q", cmd)
		}
	})
}
