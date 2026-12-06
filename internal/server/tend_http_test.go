package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/fleet"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

type stubTendDialer struct {
	mu               sync.Mutex
	truncated        bool
	lastApproveCmd   string
	seenTendRunHosts []string
}

func (d *stubTendDialer) Run(_ context.Context, target bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
	d.mu.Lock()
	truncFlag := d.truncated
	if strings.Contains(cmd, "approve-aur") {
		d.lastApproveCmd = cmd
	}
	if strings.Contains(cmd, " run --non-interactive") {
		d.seenTendRunHosts = append(d.seenTendRunHosts, target.Address)
	}
	d.mu.Unlock()

	switch {
	case strings.HasPrefix(cmd, fleet.TendBinaryPackage+" restart --json"):
		return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.3.0","service":"t3code","unit":"t3code.service","status":"completed","message":"restarted t3code (t3code.service)"}`}, nil
	case strings.HasPrefix(cmd, fleet.TendBinaryLocal+" diff-aur"), strings.HasPrefix(cmd, fleet.TendBinaryPackage+" diff-aur"):
		trunc := "false"
		if truncFlag {
			trunc = "true"
		}
		return bpssh.ExecResult{Stdout: `{"schema_version":1,"pkgbase":"demo-aur","commit":"2222222222222222222222222222222222222222","head":"2222222222222222222222222222222222222222","is_head":true,"old_version":"1.0-1","new_version":"1.1-1","maintainer":"alice","flags":[{"group":"net","text":"curl <script>alert(1)</script>"}],"diff":"+pkgver=1.1\n+\u001b[31m<script>xss()</script>\u001b[0m","truncated":` + trunc + `}`}, nil
	case strings.HasPrefix(cmd, fleet.TendBinaryLocal+" advise-aur"), strings.HasPrefix(cmd, fleet.TendBinaryPackage+" advise-aur"):
		return bpssh.ExecResult{Stdout: `{"schema_version":1,"pkgbase":"demo-aur","commit":"2222222222222222222222222222222222222222","command":"claude","advice":"Advisory verdict: check source URL."}`}, nil
	case strings.HasPrefix(cmd, fleet.TendBinaryLocal+" approve-aur"), strings.HasPrefix(cmd, fleet.TendBinaryPackage+" approve-aur"):
		return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.3.0","pkgbase":"demo-aur","commit":"2222222222222222222222222222222222222222","approved":true,"install_state":"skipped","approvals":{"status":"pushed","pushed_sha":"3333333333333333333333333333333333333333"},"status":"completed"}`}, nil
	case strings.Contains(cmd, " run --non-interactive"):
		return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.3.0","run_id":"ok","status":"completed","stages":[{"stage":"dot-pull","outcome":"ok"},{"stage":"packages","outcome":"ok"}]}`}, nil
	case strings.HasPrefix(cmd, "/bin/sh -s"):
		return bpssh.ExecResult{Stdout: "BRANCH=master\nLOCAL=1111111111111111111111111111111111111111\nUPSTREAM=1111111111111111111111111111111111111111\nDIRTY=0\nAHEAD=0\nBEHIND=0\n---DIRTY---\n---LOG---\n"}, nil
	case strings.HasPrefix(cmd, fleet.TendBinaryPackage+" check"), strings.HasPrefix(cmd, fleet.TendBinaryLocal+" check"):
		return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","sudo_ready":true,"lock_held":false,"packages_count":0,"aur_outdated":[]}`}, nil
	default:
		return bpssh.ExecResult{Stdout: `{"schema_version":1,"arcus_version":"0.22.0","os_backend":"arch","dot":{"tracked":true,"repo_root":"/opt/dot","branch":"master","commit":"1111111111111111111111111111111111111111","dirty":false},"plan":{"steps":[]},"doctor":{"issues":0}}`}, nil
	}
}

func TestFleetTendDiffEscapingAndTruncatedApprovalGuard(t *testing.T) {
	ctx := context.Background()
	dialer := &stubTendDialer{truncated: true}
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, dialer)

	u, err := st.CreateInitialUser(ctx, "admin", "secretpassword123")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name:             "arch-box",
		Address:          "192.0.2.20",
		SSHPort:          22,
		SSHUser:          "tester",
		Enabled:          true,
		AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotCommit: "1111111111111111111111111111111111111111",
	}, host.ConfigVersion)
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version: "0.3.0", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true,
		TendJSON: `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","lock_held":false}`,
	})

	commit := "2222222222222222222222222222222222222222"
	authReq := func(method, target string, form url.Values, htmx bool) *httptest.ResponseRecorder {
		var body *strings.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		} else {
			body = strings.NewReader("")
		}
		req := httptest.NewRequest(method, target, body)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", "https://example.com")
			req.Host = "example.com"
		}
		if htmx {
			req.Header.Set("HX-Request", "true")
		}
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Diff drawer escapes <script>, strips ANSI, and disables Approve when truncated=true.
	rec := authReq(http.MethodGet, "/fleet/aur/diff?host_id=1&pkgbase=demo-aur&commit="+commit, nil, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /fleet/aur/diff = %d: %s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	if strings.Contains(html, "<script>xss()") || strings.Contains(html, "\x1b[31m") {
		t.Fatalf("diff HTML did not escape script or strip ANSI:\n%s", html)
	}
	if !strings.Contains(html, "Approve (disabled)") || !strings.Contains(html, "aurlock upgrade") {
		t.Fatalf("expected truncated disabled state and SSH fallback:\n%s", html)
	}

	// 2. Forged POST /fleet/aur/approve while truncated=true MUST be rejected server-side BEFORE 2FA!
	form := url.Values{
		"host_id":         {"1"},
		"pkgbase":         {"demo-aur"},
		"commit":          {commit},
		"confirm_pkgbase": {"demo-aur"},
	}
	recTrunc := authReq(http.MethodPost, "/fleet/aur/approve", form, false)
	if recTrunc.Code != http.StatusSeeOther || !strings.Contains(recTrunc.Header().Get("Location"), "truncated") {
		t.Fatalf("expected server-side refusal on truncated approve, got %d loc=%s", recTrunc.Code, recTrunc.Header().Get("Location"))
	}

	// 3. Wrong typed package name rejected even when truncated=false.
	dialer.mu.Lock()
	dialer.truncated = false
	dialer.mu.Unlock()
	badForm := url.Values{
		"host_id":         {"1"},
		"pkgbase":         {"demo-aur"},
		"commit":          {commit},
		"confirm_pkgbase": {"wrong-name"},
	}
	recBad := authReq(http.MethodPost, "/fleet/aur/approve", badForm, false)
	if recBad.Code != http.StatusSeeOther || !strings.Contains(recBad.Header().Get("Location"), "Type+the+exact+package+name") {
		t.Fatalf("expected typed-name rejection, got %d loc=%s", recBad.Code, recBad.Header().Get("Location"))
	}

	// 4. Advise endpoint runs and caches verdict with advisory label.
	advForm := url.Values{"host_id": {"1"}, "pkgbase": {"demo-aur"}, "commit": {commit}}
	recAdv := authReq(http.MethodPost, "/fleet/aur/advise", advForm, false)
	if recAdv.Code != http.StatusOK || !strings.Contains(recAdv.Body.String(), "Advisory only") || !strings.Contains(recAdv.Body.String(), "Advisory verdict") {
		t.Fatalf("advise = %d: %s", recAdv.Code, recAdv.Body.String())
	}

	// 5. Default Approve is dot-only (no --install flag) and returns HTMX 204 + HX-Trigger toast!
	recOK := authReq(http.MethodPost, "/fleet/aur/approve", form, true)
	if recOK.Code != http.StatusNoContent || !strings.Contains(recOK.Header().Get("HX-Trigger"), "Queued Approve #") {
		t.Fatalf("expected HTMX 204 queued dot-only approve, got %d trig=%q", recOK.Code, recOK.Header().Get("HX-Trigger"))
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		dialer.mu.Lock()
		cmd := dialer.lastApproveCmd
		dialer.mu.Unlock()
		if cmd != "" {
			if strings.Contains(cmd, "--install") {
				t.Fatalf("expected default approve to omit --install, got %q", cmd)
			}
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 6. Missing or unknown mode on POST /fleet/update is rejected!
	for _, badMode := range []string{"", "no_packages", "typo"} {
		badRun := url.Values{
			"host_ids": {"1"},
			"mode":     {badMode},
			"dot_rev":  {"1111111111111111111111111111111111111111"},
		}
		recBadMode := authReq(http.MethodPost, "/fleet/update", badRun, false)
		if recBadMode.Code != http.StatusSeeOther || !strings.Contains(recBadMode.Header().Get("Location"), "Invalid+update+mode") {
			t.Fatalf("mode=%q: expected Invalid update mode rejection, got %d loc=%s", badMode, recBadMode.Code, recBadMode.Header().Get("Location"))
		}
	}
}

func TestFleetTendV2ServicesUnifiedUpdateAndLiveFragment(t *testing.T) {
	ctx := context.Background()
	dialer := &stubTendDialer{}
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, dialer)

	u, err := st.CreateInitialUser(ctx, "admin", "secretpassword123")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name:             "arch-v2",
		Address:          "192.0.2.21",
		SSHPort:          22,
		SSHUser:          "tester",
		Enabled:          true,
		AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dirtyHost, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name:             "arch-dirty",
		Address:          "192.0.2.22",
		SSHPort:          22,
		SSHUser:          "tester",
		Enabled:          true,
		AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sha := "1111111111111111111111111111111111111111"
	_ = st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotRepoRoot: "/opt/dot", DotBranch: "master", DotCommit: sha,
	}, host.ConfigVersion)
	_ = st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: dirtyHost.ID, Reachable: true, DotTracked: true, DotRepoRoot: "/opt/dot", DotBranch: "master", DotCommit: sha, DotDirty: true, DotDirtyFiles: " M config/arcus/mod.toml",
	}, dirtyHost.ConfigVersion)
	_ = st.UpdateManagedHostTendSnapshot(ctx, dirtyHost.ID, dirtyHost.ConfigVersion, store.TendSnapshotUpdate{
		Version: "0.3.0", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, PackagesCount: 4,
		DotDirtySet: true, DotDirty: true, DotDirtyFiles: " M config/arcus/mod.toml",
		TendJSON: `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","packages_count":4,"dot":{"tracked":true,"dirty":true,"dirty_files":[" M config/arcus/mod.toml"]},"lock_held":false}`,
	})

	authReq := func(method, target string, form url.Values, htmx bool) *httptest.ResponseRecorder {
		var body *strings.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		} else {
			body = strings.NewReader("")
		}
		req := httptest.NewRequest(method, target, body)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", "https://example.com")
			req.Host = "example.com"
		}
		if htmx {
			req.Header.Set("HX-Request", "true")
		}
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Generic service restart endpoint validates service name.
	recBadSvc := authReq(http.MethodPost, "/fleet/hosts/1/tend/restart", url.Values{"service": {"../bad"}}, false)
	if recBadSvc.Code != http.StatusSeeOther || !strings.Contains(recBadSvc.Header().Get("Location"), "Invalid+service+name") {
		t.Fatalf("expected invalid service rejection, got %d loc=%s", recBadSvc.Code, recBadSvc.Header().Get("Location"))
	}

	// 2. Schema v2 snapshot renders per-service restart button and dual-binary warning.
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:         "0.3.0",
		TendBin:         fleet.TendBinaryPackage,
		OSBackend:       "pacman",
		SudoProbed:      true,
		SudoReady:       true,
		ServicesPending: 1,
		TendJSON:        `{"schema_version":2,"tend_version":"0.3.0","tend_bin":"/usr/bin/tend","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","advisories":{"services_pending":[{"name":"t3code","unit":"t3code.service","have_version":"0.1.12","want_version":"0.1.13"}],"dual_binary_warning":"both /usr/bin/tend and /usr/local/bin/tend exist"},"lock_held":false}`,
	})
	recInsp := authReq(http.MethodGet, "/fleet/hosts/1/inspector", nil, false)
	if recInsp.Code != http.StatusOK {
		t.Fatalf("GET inspector = %d", recInsp.Code)
	}
	inspHTML := recInsp.Body.String()
	if !strings.Contains(inspHTML, "Restart t3code") || !strings.Contains(inspHTML, "data-tend-dual-binary-warning") {
		t.Fatalf("inspector missing v2 service restart button or dual-binary warning:\n%s", inspHTML)
	}

	// 3. Config error banner surfaces in UI and blocks POST /fleet/update server-side.
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:    "0.3.0",
		TendBin:    fleet.TendBinaryPackage,
		OSBackend:  "pacman",
		SudoProbed: true,
		SudoReady:  true,
		TendJSON:   `{"schema_version":2,"tend_version":"0.3.0","config_error":"unknown config key(s): bogus","os_backend":"pacman","lock_held":false}`,
	})
	recCfgErr := authReq(http.MethodGet, "/fleet/hosts/1/inspector", nil, false)
	if recCfgErr.Code != http.StatusOK || !strings.Contains(recCfgErr.Body.String(), "data-tend-config-error") || !strings.Contains(recCfgErr.Body.String(), "unknown config key") {
		t.Fatalf("expected config_error banner in inspector, got %d", recCfgErr.Code)
	}
	recBlockedRun := authReq(http.MethodPost, "/fleet/update", url.Values{
		"host_ids": {"1"},
		"mode":     {"full"},
		"dot_rev":  {sha},
	}, false)
	if recBlockedRun.Code != http.StatusSeeOther || !strings.Contains(recBlockedRun.Header().Get("Location"), "tend+config+error") {
		t.Fatalf("expected config_error to block /fleet/update, got %d loc=%s", recBlockedRun.Code, recBlockedRun.Header().Get("Location"))
	}

	// 4. Valid generic service restart queues cleanly.
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:         "0.3.0",
		TendBin:         fleet.TendBinaryPackage,
		OSBackend:       "pacman",
		SudoProbed:      true,
		SudoReady:       true,
		ServicesPending: 1,
		TendJSON:        `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","advisories":{"services_pending":[{"name":"t3code","unit":"t3code.service"}]},"lock_held":false}`,
	})
	recSvcOK := authReq(http.MethodPost, "/fleet/hosts/1/tend/restart", url.Values{"service": {"t3code"}}, false)
	if recSvcOK.Code != http.StatusSeeOther || !strings.Contains(recSvcOK.Header().Get("Location"), "Queued+Restart+t3code") {
		t.Fatalf("expected queued restart t3code, got %d loc=%s", recSvcOK.Code, recSvcOK.Header().Get("Location"))
	}
	// Wait for the async restart job (and its trailing snapshot refresh) to finish before mutating the host snapshot below.
	deadline := time.Now().Add(5 * time.Second)
	idle := false
	for time.Now().Before(deadline) {
		active, lErr := st.ListActiveFleetJobs(ctx)
		if lErr == nil && len(active) == 0 {
			idle = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !idle {
		t.Fatal("timed out waiting for async restart job to finish")
	}

	// 5. Guided checklist, advisories, dirty file listing, and single OOB live-fragment render cleanly.
	host.AllowAutoApproveCleanAUR = true
	if host, err = st.UpdateManagedHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	cleanCommit := strings.Repeat("b", 40)
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:       "0.3.0",
		TendBin:       fleet.TendBinaryPackage,
		OSBackend:     "pacman",
		SudoProbed:    true,
		SudoReady:     true,
		PackagesCount: 3,
		AURCount:      1,
		TendJSON: `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","packages_count":3,"lock_held":false,` +
			`"aur_outdated":[{"pkgbase":"zen-browser-bin","names":["zen-browser-bin"],"installed_version":"1.0-1","aur_version":"1.1-1","aur_commit":"` + cleanCommit + `","approved":false,"clean_bump":true}],` +
			`"advisories":{"pacnew_files":["/etc/locale.gen.pacnew"],"rebuild_packages":[{"package":"foo-bin","hint":"aurlock install foo-bin"}],"rebuild_stale":true}}`,
	})
	recInsp2 := authReq(http.MethodGet, "/fleet/hosts/1/inspector", nil, false)
	if recInsp2.Code != http.StatusOK {
		t.Fatalf("GET inspector 2 = %d", recInsp2.Code)
	}
	html2 := recInsp2.Body.String()
	for _, want := range []string{"data-fleet-clean-checklist", "data-tend-config-drift", "/etc/locale.gen.pacnew", "data-tend-rebuild-list", "foo-bin", "aurlock install foo-bin", "(stale cache)", "1 AUR auto"} {
		if !strings.Contains(html2, want) {
			t.Fatalf("inspector missing %q:\n%s", want, html2)
		}
	}

	recLive := authReq(http.MethodGet, "/fleet/live-fragment", nil, false)
	if recLive.Code != http.StatusOK {
		t.Fatalf("GET /fleet/live-fragment = %d", recLive.Code)
	}
	liveHTML := recLive.Body.String()
	for _, want := range []string{`id="fleet-verdict-bar" hx-swap-oob="innerMorph"`, `id="fleet-needs-you" hx-swap-oob="innerMorph"`, `id="fleet-host-table-body" hx-swap-oob="innerMorph"`, `id="fleet-active-jobs" hx-swap-oob="outerMorph"`, `id="fleet-host-row-1"`, "Update Fleet (1)", "config/arcus/mod.toml", "OS packages only"} {
		if !strings.Contains(liveHTML, want) {
			t.Fatalf("live-fragment missing %q:\n%s", want, liveHTML)
		}
	}

	// 6. Batch POST /fleet/update skips dirty host and queues only clean host; os_only works on dirty host!
	recBatch := authReq(http.MethodPost, "/fleet/update", url.Values{
		"host_ids": {"1", "2"},
		"mode":     {"full"},
	}, true)
	if recBatch.Code != http.StatusNoContent || !strings.Contains(recBatch.Header().Get("HX-Trigger"), "1 skipped") {
		t.Fatalf("expected batch update to queue clean host and skip dirty host, got %d trig=%q", recBatch.Code, recBatch.Header().Get("HX-Trigger"))
	}
	recOSOnly := authReq(http.MethodPost, "/fleet/update", url.Values{
		"host_ids": {"2"},
		"mode":     {"os_only"},
	}, true)
	if recOSOnly.Code != http.StatusNoContent || !strings.Contains(recOSOnly.Header().Get("HX-Trigger"), "OS packages only") {
		t.Fatalf("expected os_only queued on dirty host, got %d trig=%q", recOSOnly.Code, recOSOnly.Header().Get("HX-Trigger"))
	}
}

func TestFleetOverviewResidualsClearedAfterFreshRefresh(t *testing.T) {
	ctx := context.Background()
	dialer := &stubTendDialer{}
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, dialer)

	u, err := st.CreateInitialUser(ctx, "admin", "secretpassword123")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name:             "arch-box",
		Address:          "192.0.2.30",
		SSHPort:          22,
		SSHUser:          "tester",
		Enabled:          true,
		AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dotSHA := strings.Repeat("1", 40)
	now := time.Now().UTC()
	if err := st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID:     host.ID,
		CheckedAt:  now.Add(-2 * time.Second),
		Reachable:  true,
		DotTracked: true,
		DotCommit:  dotSHA,
	}, host.ConfigVersion); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:    "0.3.0",
		TendBin:    fleet.TendBinaryPackage,
		OSBackend:  "pacman",
		SudoProbed: true,
		SudoReady:  true,
		TendJSON:   `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","sudo_ready":true,"lock_held":false}`,
	}); err != nil {
		t.Fatal(err)
	}
	sess, err := st.GetSession(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	job, err := st.CreateTendRunJob(ctx, host.ID, "admin", sess.TokenHash, "", "bp-test-residuals", dotSHA, "full", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteFleetJob(ctx, job.ID, store.FleetJobCompletion{
		Status:   "succeeded",
		PlanJSON: `{"schema_version":2,"tend_version":"0.3.0","run_id":"bp-test-residuals","status":"completed","stages":[{"stage":"arcus","outcome":"needs_review","summary":"2 pending arcus step(s)"}]}`,
	}); err != nil {
		t.Fatal(err)
	}

	getInspector := func() string {
		req := httptest.NewRequest(http.MethodGet, "/fleet/hosts/1/inspector", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET inspector = %d: %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	// Immediately after tend_run finishes (snapshot checked_at <= finished_at), Overview displays residuals.
	beforeRefresh := getInspector()
	if !strings.Contains(beforeRefresh, "Last run follow-up") || !strings.Contains(beforeRefresh, "2 pending arcus step(s)") {
		t.Fatalf("expected residuals on Overview right after tend_run:\n%s", beforeRefresh)
	}

	// After a subsequent Refresh (checked_at > finished_at), stale residuals clear from Overview
	// while remaining in the Jobs tab.
	if err := st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID:     host.ID,
		CheckedAt:  time.Now().UTC().Add(2 * time.Second),
		Reachable:  true,
		DotTracked: true,
		DotCommit:  dotSHA,
	}, host.ConfigVersion); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:    "0.3.0",
		TendBin:    fleet.TendBinaryPackage,
		OSBackend:  "pacman",
		SudoProbed: true,
		SudoReady:  true,
		TendJSON:   `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","sudo_ready":true,"lock_held":false}`,
	}); err != nil {
		t.Fatal(err)
	}
	afterRefresh := getInspector()
	if strings.Contains(afterRefresh, "Last run follow-up") {
		t.Fatalf("expected stale Overview residuals to clear after fresh Refresh:\n%s", afterRefresh)
	}
	if !strings.Contains(afterRefresh, "All clean") || !strings.Contains(afterRefresh, "Follow-up items:") {
		t.Fatalf("expected All clean on Overview and historical Follow-up items in Jobs tab:\n%s", afterRefresh)
	}
}

func TestFleetAURDiffDrawerShowsCleanBumpReasonAndSnapshotFallback(t *testing.T) {
	ctx := context.Background()
	commit := strings.Repeat("c", 40)
	dialer := &funcTendDialer{fn: func(_ context.Context, _ bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
		if strings.Contains(cmd, "diff-aur") {
			// Simulate diff-aur returning clean_bump=true (no installed-version context),
			// while the host's check snapshot reports clean_bump=false with an installed-version reason.
			return bpssh.ExecResult{Stdout: `{"schema_version":1,"pkgbase":"demo-aur","commit":"` + commit + `","head":"` + commit + `","is_head":true,"old_version":"1.0-1","new_version":"1.1-1","clean_bump":true,"diff":"+pkgver=1.1"}`}, nil
		}
		return bpssh.ExecResult{}, nil
	}}
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, dialer)
	u, err := st.CreateInitialUser(ctx, "admin", "secretpassword123")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name:                     "arch-primary",
		Address:                  "arch-primary.example.invalid",
		SSHPort:                  22,
		SSHUser:                  "tester",
		Enabled:                  true,
		AllowRemoteApply:         true,
		AllowAutoApproveCleanAUR: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	host2, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name:                     "arch-secondary",
		Address:                  "arch-secondary.example.invalid",
		SSHPort:                  22,
		SSHUser:                  "tester",
		Enabled:                  true,
		AllowRemoteApply:         true,
		AllowAutoApproveCleanAUR: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dotSHA := strings.Repeat("1", 40)
	// Primary host reports clean_bump=true (and supplies the diff);
	// secondary host alone reports clean_bump=false with an installed-version reason.
	_ = st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotCommit: dotSHA,
	}, host.ConfigVersion)
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version: "0.3.0", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, AURCount: 1,
		TendJSON: `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","sudo_ready":true,"lock_held":false,"aur_outdated":[{"pkgbase":"demo-aur","names":["demo-aur"],"installed_version":"1.0-1","aur_version":"1.1-1","aur_commit":"` + commit + `","approved":false,"clean_bump":true}]}`,
	})
	_ = st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: host2.ID, Reachable: true, DotTracked: true, DotCommit: dotSHA,
	}, host2.ConfigVersion)
	_ = st.UpdateManagedHostTendSnapshot(ctx, host2.ID, host2.ConfigVersion, store.TendSnapshotUpdate{
		Version: "0.3.0", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, AURCount: 1,
		TendJSON: `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","sudo_ready":true,"lock_held":false,"aur_outdated":[{"pkgbase":"demo-aur","names":["demo-aur"],"installed_version":"1.2-1","aur_version":"1.1-1","aur_commit":"` + commit + `","approved":false,"clean_bump":false,"clean_bump_reason":"candidate version is not newer than installed version"}]}`,
	})

	req := httptest.NewRequest(http.MethodGet, "/fleet/aur/diff?host_id=1&pkgbase=demo-aur&commit="+commit, nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET diff = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "data-aur-clean-reason") || !strings.Contains(body, "candidate version is not newer than installed version") {
		t.Fatalf("expected secondary host clean_bump_reason in primary diff drawer:\n%s", body)
	}

	// Fleet page review pill should also carry the reason in its title attribute.
	reqPage := httptest.NewRequest(http.MethodGet, "/fleet", nil)
	reqPage.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	recPage := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recPage, reqPage)
	if recPage.Code != http.StatusOK {
		t.Fatalf("GET /fleet = %d", recPage.Code)
	}
	if !strings.Contains(recPage.Body.String(), `title="candidate version is not newer than installed version"`) {
		t.Fatalf("expected review pill tooltip with clean_bump_reason:\n%s", recPage.Body.String())
	}

	// If secondary host also reports red flags that primary host's diff-aur omitted,
	// the drawer must merge and render those red flags too.
	_ = st.UpdateManagedHostTendSnapshot(ctx, host2.ID, host2.ConfigVersion, store.TendSnapshotUpdate{
		Version: "0.3.0", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, AURCount: 1, AURFlagged: 1,
		TendJSON: `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","sudo_ready":true,"lock_held":false,"aur_outdated":[{"pkgbase":"demo-aur","names":["demo-aur"],"installed_version":"1.2-1","aur_version":"1.1-1","aur_commit":"` + commit + `","approved":false,"flags":[{"group":"who","text":"history rewritten"}],"clean_bump":false}]}`,
	})
	reqFlagged := httptest.NewRequest(http.MethodGet, "/fleet/aur/diff?host_id=1&pkgbase=demo-aur&commit="+commit, nil)
	reqFlagged.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	recFlagged := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recFlagged, reqFlagged)
	if recFlagged.Code != http.StatusOK {
		t.Fatalf("GET flagged diff = %d: %s", recFlagged.Code, recFlagged.Body.String())
	}
	if !strings.Contains(recFlagged.Body.String(), "Red flags (1)") || !strings.Contains(recFlagged.Body.String(), "history rewritten") {
		t.Fatalf("expected secondary host red flag merged into diff drawer:\n%s", recFlagged.Body.String())
	}
}

func TestFleetDoctorInboxSummaryPartitionAndUpdateCTA(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	sha := strings.Repeat("a", 40)
	tendCleanJSON := `{"schema_version":2,"tend_version":"0.3.2","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","sudo_ready":true,"lock_held":false}`

	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, &funcTendDialer{fn: func(context.Context, bpssh.Target, string, bpssh.ExecOptions) (bpssh.ExecResult, error) {
		return bpssh.ExecResult{}, nil
	}})
	u, err := st.CreateInitialUser(ctx, "admin", "secretpassword123")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}

	mkHost := func(name string, allowApply, enabled bool) store.ManagedHost {
		h, err := st.CreateManagedHost(ctx, store.ManagedHost{
			Name: name, Address: name + ".example.invalid", SSHPort: 22, SSHUser: "ops",
			Enabled: enabled, AllowRemoteApply: allowApply, AllowAutoApproveCleanAUR: true,
		})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return h
	}
	setSnap := func(h store.ManagedHost, snap store.ManagedHostSnapshot, tendUpd store.TendSnapshotUpdate) {
		snap.HostID = h.ID
		snap.CheckedAt = now
		if err := st.UpsertManagedHostSnapshot(ctx, snap, h.ConfigVersion); err != nil {
			t.Fatalf("upsert snap %s: %v", h.Name, err)
		}
		if tendUpd.Version != "" {
			if err := st.UpdateManagedHostTendSnapshot(ctx, h.ID, h.ConfigVersion, tendUpd); err != nil {
				t.Fatalf("update tend %s: %v", h.Name, err)
			}
		}
		if snap.DotTracked {
			if err := st.UpdateManagedHostDotFetch(ctx, h.ID, h.ConfigVersion, "master", sha, "", false, "", 0, 0, "", "", now); err != nil {
				t.Fatalf("dot fetch %s: %v", h.Name, err)
			}
		}
	}

	// 1. Clean host, doctor-only host, and arcus-review + doctor host (3-host fleet).
	hClean := mkHost("node-clean", true, true)
	setSnap(hClean, store.ManagedHostSnapshot{Reachable: true, DotTracked: true, DotCommit: sha}, store.TendSnapshotUpdate{
		Version: "0.3.2", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, TendJSON: tendCleanJSON,
	})

	hDoctor := mkHost("node-doctor", true, true)
	setSnap(hDoctor, store.ManagedHostSnapshot{
		Reachable: true, DotTracked: true, DotCommit: sha, DoctorIssues: 1, DoctorRepairable: 1,
		StatusJSON: `{"schema_version":1,"arcus_version":"0.22.1","os_backend":"arch","dot":{"tracked":true,"commit":"` + sha + `"},"plan":{"steps":[]},"doctor":{"issues":1,"repairable":1,"output":"broken symlink"}}`,
	}, store.TendSnapshotUpdate{
		Version: "0.3.2", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, TendJSON: tendCleanJSON,
	})

	hArcus := mkHost("node-arcus", true, true)
	setSnap(hArcus, store.ManagedHostSnapshot{
		Reachable: true, DotTracked: true, DotCommit: sha, PendingSteps: 2, DoctorIssues: 4,
		StatusJSON: `{"schema_version":1,"arcus_version":"0.22.1","os_backend":"arch","dot":{"tracked":true,"commit":"` + sha + `"},"plan":{"steps":[{"stage":9,"stage_name":"user setup","description":"remove config"}],"review_reasons":["removes managed file: /etc/example.conf"]},"doctor":{"issues":4,"repairable":0,"output":"drift"}}`,
	}, store.TendSnapshotUpdate{
		Version: "0.3.2", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, TendJSON: tendCleanJSON,
	})

	req := httptest.NewRequest(http.MethodGet, "/fleet?host="+strconv.FormatInt(hDoctor.ID, 10)+"&no_auto_refresh=1", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	pageData, err := srv.buildFleetPageData(req)
	if err != nil {
		t.Fatalf("buildFleetPageData: %v", err)
	}
	if pageData.SummaryTotal != 3 || pageData.SummaryNeedsYouHosts != 2 || pageData.SummaryClean != 1 || pageData.SummaryNeedsYou != 2 {
		t.Fatalf("unexpected 3-host summary: total=%d needsYouHosts=%d clean=%d needsYouItems=%d",
			pageData.SummaryTotal, pageData.SummaryNeedsYouHosts, pageData.SummaryClean, pageData.SummaryNeedsYou)
	}
	if len(pageData.NeedsYouDoctor) != 1 || pageData.NeedsYouDoctor[0].Host.ID != hDoctor.ID {
		t.Fatalf("expected only node-doctor in NeedsYouDoctor (node-arcus deduplicated), got %+v", pageData.NeedsYouDoctor)
	}
	if len(pageData.NeedsYouReviewArcus) != 1 || pageData.NeedsYouReviewArcus[0].Host.ID != hArcus.ID {
		t.Fatalf("expected node-arcus in NeedsYouReviewArcus, got %+v", pageData.NeedsYouReviewArcus)
	}

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /fleet = %d", rec.Code)
	}
	html := rec.Body.String()
	for _, want := range []string{
		"2 need you",
		"1 clean",
		"Needs you (2)",
		"data-needs-doctor",
		"Doctor findings (1)",
		"1 repairable",
		"arcus doctor -fix",
		"· 4 doctor",
		"/fleet/hosts/" + strconv.FormatInt(hDoctor.ID, 10) + "/inspector?tab=doctor",
		`data-tend-update-btn="secondary"`,
		"Run update",
		"No pending updates were detected in the last check",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("GET /fleet missing %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, "All systems clean") {
		t.Fatalf("must not show All systems clean when doctor/arcus findings exist")
	}
	if strings.Contains(html, `data-tend-update-btn="primary"`) {
		t.Fatalf("doctor-only host with 0 pending updates must not render primary blue Update button")
	}

	// 2. Bound reviewed preview on node-arcus (HasAutomatedWork==false, ArcusHasReview==true) must keep primary Update CTA.
	planHash := strings.Repeat("b", 64)
	prevJob, err := st.CreateFleetJob(ctx, store.FleetJob{
		HostID: hArcus.ID, Kind: "preview", Actor: "admin", Status: "running",
		Action: "apply", HostConfigVersion: hArcus.ConfigVersion, HostMutationSeq: hArcus.MutationSeq,
	})
	if err != nil {
		t.Fatalf("create preview job: %v", err)
	}
	if err := st.CompleteFleetJob(ctx, prevJob.ID, store.FleetJobCompletion{
		Status:         "succeeded",
		ResultPlanHash: planHash,
		PlanJSON:       `{"schema_version":1,"plan_hash":"` + planHash + `","requires_interactive":false,"dot":{"tracked":true,"dirty":false,"commit":"` + sha + `"},"steps":[{"stage":9,"stage_name":"user setup","description":"remove config"}]}`,
	}); err != nil {
		t.Fatalf("complete preview job: %v", err)
	}
	reqArcus := httptest.NewRequest(http.MethodGet, "/fleet/hosts/"+strconv.FormatInt(hArcus.ID, 10)+"/inspector", nil)
	reqArcus.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	recArcus := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recArcus, reqArcus)
	if recArcus.Code != http.StatusOK || !strings.Contains(recArcus.Body.String(), `data-tend-update-btn="primary"`) {
		t.Fatalf("expected primary Update button when reviewed preview is bound, code=%d body:\n%s", recArcus.Code, recArcus.Body.String())
	}

	// 3. Invariant test across all remaining host states: top-bar buckets always sum to SummaryTotal
	//    and every host in a needs-you state appears in at least one inbox section.
	hReady := mkHost("node-ready", true, true)
	setSnap(hReady, store.ManagedHostSnapshot{Reachable: true, DotTracked: true, DotCommit: sha}, store.TendSnapshotUpdate{
		Version: "0.3.2", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, PackagesCount: 3, TendJSON: tendCleanJSON,
	})
	hRO := mkHost("node-readonly", false, true)
	setSnap(hRO, store.ManagedHostSnapshot{Reachable: true, DotTracked: true, DotCommit: sha}, store.TendSnapshotUpdate{
		Version: "0.3.2", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, PackagesCount: 2, TendJSON: tendCleanJSON,
	})
	hOldTend := mkHost("node-oldtend", true, true)
	setSnap(hOldTend, store.ManagedHostSnapshot{Reachable: true, DotTracked: true, DotCommit: sha, PendingSteps: 1}, store.TendSnapshotUpdate{
		Version: "0.2.2", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true,
		TendJSON: `{"schema_version":2,"tend_version":"0.2.2","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","sudo_ready":true,"lock_held":false}`,
	})
	hOffline := mkHost("node-offline", true, true)
	setSnap(hOffline, store.ManagedHostSnapshot{Reachable: false, LastError: "connection refused"}, store.TendSnapshotUpdate{})
	_ = mkHost("node-unchecked", true, true)
	_ = mkHost("node-disabled", true, false)

	reqAll := httptest.NewRequest(http.MethodGet, "/fleet?no_auto_refresh=1", nil)
	reqAll.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	allData, err := srv.buildFleetPageData(reqAll)
	if err != nil {
		t.Fatalf("buildFleetPageData all: %v", err)
	}
	bucketSum := allData.SummaryClean + allData.SummaryReady + allData.SummaryUpdating + allData.SummaryNeedsYouHosts +
		allData.SummaryOffline + allData.SummaryReconcile + allData.SummaryReadOnly + allData.SummaryUnchecked + allData.SummaryDisabled
	if bucketSum != allData.SummaryTotal {
		t.Fatalf("top-bar bucket sum %d != SummaryTotal %d (clean=%d ready=%d upd=%d needsYou=%d offline=%d rec=%d ro=%d unchk=%d dis=%d)",
			bucketSum, allData.SummaryTotal, allData.SummaryClean, allData.SummaryReady, allData.SummaryUpdating,
			allData.SummaryNeedsYouHosts, allData.SummaryOffline, allData.SummaryReconcile,
			allData.SummaryReadOnly, allData.SummaryUnchecked, allData.SummaryDisabled)
	}
	inInbox := map[int64]bool{}
	for _, list := range [][]views.FleetHostItem{allData.NeedsYouDirty, allData.NeedsYouReviewArcus, allData.NeedsYouRestarts, allData.NeedsYouBlockers, allData.NeedsYouDoctor} {
		for _, it := range list {
			inInbox[it.Host.ID] = true
		}
	}
	for _, it := range allData.AllHosts {
		switch it.Verdict.State {
		case "review", "restart", "dirty", "error":
			if !inInbox[it.Host.ID] && it.Verdict.AURNeedsReviewCount == 0 {
				t.Fatalf("host %s has state=%q (%s) but is missing from all NeedsYou inbox sections", it.Host.Name, it.Verdict.State, it.Verdict.NeedsReason)
			}
		}
	}

	// Ready host inspector must render primary Update button.
	reqReady := httptest.NewRequest(http.MethodGet, "/fleet/hosts/"+strconv.FormatInt(hReady.ID, 10)+"/inspector", nil)
	reqReady.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	recReady := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recReady, reqReady)
	if recReady.Code != http.StatusOK || !strings.Contains(recReady.Body.String(), `data-tend-update-btn="primary"`) {
		t.Fatalf("expected primary Update button on ready host, code=%d", recReady.Code)
	}
}

type funcTendDialer struct {
	fn func(ctx context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error)
}

func (d *funcTendDialer) Run(ctx context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
	return d.fn(ctx, target, cmd, opts)
}
