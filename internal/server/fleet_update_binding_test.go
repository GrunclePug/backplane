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

// A bound --plan-hash tells arcus that every step was reviewed. These tests follow an
// update from what the operator is shown to the command that reaches the host, so a
// stored preview can never be applied by a confirmation that does not name it.
func TestFleetUpdateBindsPreviewOnlyWhenConfirmed(t *testing.T) {
	const reason = "removes managed file: /etc/example.conf"
	sha, planHash := strings.Repeat("a", 40), strings.Repeat("b", 64)

	type env struct {
		srv     *Server
		tok     string
		hosts   []store.ManagedHost
		preview int64
		cmds    chan string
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
			e.hosts, e.preview = append(e.hosts, h), j.ID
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

	for _, hostCount := range []int{1, 2} {
		t.Run("fleet dialog holds reviewed plans on "+strconv.Itoa(hostCount)+" host(s)", func(t *testing.T) {
			e := setup(t, "0.3.2", hostCount)
			page := do(e, http.MethodGet, "/fleet?no_auto_refresh=1", nil).Body.String()
			_, modal, ok := strings.Cut(page, "data-fleet-update-modal-form")
			if !ok {
				t.Fatalf("update dialog has no form:\n%s", page)
			}
			modal, _, _ = strings.Cut(modal, "</form>")
			if got := strings.Count(modal, "data-fleet-update-held"); got != hostCount {
				t.Fatalf("dialog marks %d held plans, want %d:\n%s", got, hostCount, modal)
			}
			form := url.Values{"mode": {"full"}}
			for _, h := range e.hosts {
				form.Add("host_ids", strconv.FormatInt(h.ID, 10))
			}
			if rec := do(e, http.MethodPost, "/fleet/update", form); rec.Code != http.StatusNoContent {
				t.Fatalf("POST /fleet/update = %d: %s", rec.Code, rec.Body.String())
			}
			for range hostCount {
				cmd := nextCmd(t, e)
				if strings.Contains(cmd, "--plan-hash") || !strings.Contains(cmd, "--apply-safe-arcus") {
					t.Fatalf("dialog update must leave reviewed plans to arcus, got %q", cmd)
				}
			}
		})
	}

	t.Run("inspector names what a bound preview applies", func(t *testing.T) {
		e := setup(t, "0.3.2", 1)
		id := strconv.FormatInt(e.hosts[0].ID, 10)
		html := do(e, http.MethodGet, "/fleet/hosts/"+id+"/inspector", nil).Body.String()
		_, confirm, ok := strings.Cut(html, `hx-confirm="Run Update on node-1`)
		if !ok {
			t.Fatalf("inspector has no update confirmation:\n%s", html)
		}
		confirm, _, _ = strings.Cut(confirm, `"`)
		if !strings.Contains(confirm, reason) {
			t.Fatalf("confirmation does not name the reviewed change: %q", confirm)
		}
		do(e, http.MethodPost, "/fleet/update", url.Values{
			"mode": {"full"}, "host_ids": {id}, "dot_rev": {sha}, "preview_job_id": {strconv.FormatInt(e.preview, 10)},
		})
		if cmd := nextCmd(t, e); !strings.Contains(cmd, "--plan-hash '"+planHash+"'") {
			t.Fatalf("confirmed preview was not bound: %q", cmd)
		}
	})

	t.Run("old tend never counts a preview as automatic work", func(t *testing.T) {
		e := setup(t, "0.2.2", 1)
		do(e, http.MethodPost, "/fleet/update", url.Values{"mode": {"full"}, "host_ids": {strconv.FormatInt(e.hosts[0].ID, 10)}})
		if cmd := nextCmd(t, e); strings.Contains(cmd, "--plan-hash") || strings.Contains(cmd, "--apply-safe-arcus") {
			t.Fatalf("tend without safe apply must run arcus check-only, got %q", cmd)
		}
	})
}
