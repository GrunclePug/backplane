package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/fleet"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

type stubTendDialer struct {
	truncated bool
}

func (d *stubTendDialer) Run(_ context.Context, _ bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
	switch {
	case strings.HasPrefix(cmd, fleet.TendBinaryPackage+" restart --json"):
		return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.2.0","service":"t3code","unit":"t3code.service","status":"completed","message":"restarted t3code (t3code.service)"}`}, nil
	case strings.HasPrefix(cmd, fleet.TendBinaryLocal+" diff-aur"), strings.HasPrefix(cmd, fleet.TendBinaryPackage+" diff-aur"):
		trunc := "false"
		if d.truncated {
			trunc = "true"
		}
		return bpssh.ExecResult{Stdout: `{"schema_version":1,"pkgbase":"demo-aur","commit":"2222222222222222222222222222222222222222","head":"2222222222222222222222222222222222222222","is_head":true,"old_version":"1.0-1","new_version":"1.1-1","maintainer":"alice","flags":[{"group":"net","text":"curl <script>alert(1)</script>"}],"diff":"+pkgver=1.1\n+\u001b[31m<script>xss()</script>\u001b[0m","truncated":` + trunc + `}`}, nil
	case strings.HasPrefix(cmd, fleet.TendBinaryLocal+" advise-aur"), strings.HasPrefix(cmd, fleet.TendBinaryPackage+" advise-aur"):
		return bpssh.ExecResult{Stdout: `{"schema_version":1,"pkgbase":"demo-aur","commit":"2222222222222222222222222222222222222222","command":"claude","advice":"Advisory verdict: check source URL."}`}, nil
	case strings.HasPrefix(cmd, fleet.TendBinaryLocal+" approve-aur"), strings.HasPrefix(cmd, fleet.TendBinaryPackage+" approve-aur"):
		return bpssh.ExecResult{Stdout: `{"schema_version":1,"tend_version":"0.1.0","pkgbase":"demo-aur","commit":"2222222222222222222222222222222222222222","approved":true,"install_state":"ok","approvals":{"status":"pushed"},"status":"completed"}`}, nil
	case strings.HasPrefix(cmd, fleet.TendBinaryLocal+" restart-t3"):
		return bpssh.ExecResult{Stdout: `{"schema_version":1,"status":"completed"}`}, nil
	default:
		return bpssh.ExecResult{Stdout: `{"schema_version":1,"arcus_version":"0.4.0","os_backend":"arch","dot":{"tracked":true,"commit":"1111111111111111111111111111111111111111"},"plan":{"steps":[]},"doctor":{"issues":0}}`}, nil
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
		Version: "0.1.0", OSBackend: "pacman", SudoProbed: true, SudoReady: true,
	})

	commit := "2222222222222222222222222222222222222222"
	authReq := func(method, target string, form url.Values) *httptest.ResponseRecorder {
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
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Diff drawer escapes <script>, strips ANSI, and disables Approve when truncated=true.
	rec := authReq(http.MethodGet, "/fleet/aur/diff?host_id=1&pkgbase=demo-aur&commit="+commit, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /fleet/aur/diff = %d: %s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	if strings.Contains(html, "<script>xss()") || strings.Contains(html, "\x1b[31m") {
		t.Fatalf("diff HTML did not escape script or strip ANSI:\n%s", html)
	}
	if !strings.Contains(html, "Approve &amp; Install (disabled)") || !strings.Contains(html, "aurlock upgrade") {
		t.Fatalf("expected truncated disabled state and SSH fallback:\n%s", html)
	}

	// 2. Forged POST /fleet/aur/approve while truncated=true MUST be rejected server-side!
	form := url.Values{
		"host_id":         {"1"},
		"pkgbase":         {"demo-aur"},
		"commit":          {commit},
		"confirm_pkgbase": {"demo-aur"},
	}
	recTrunc := authReq(http.MethodPost, "/fleet/aur/approve", form)
	if recTrunc.Code != http.StatusSeeOther || !strings.Contains(recTrunc.Header().Get("Location"), "truncated") {
		t.Fatalf("expected server-side refusal on truncated approve, got %d loc=%s", recTrunc.Code, recTrunc.Header().Get("Location"))
	}

	// 3. Wrong typed package name rejected even when truncated=false.
	dialer.truncated = false
	badForm := url.Values{
		"host_id":         {"1"},
		"pkgbase":         {"demo-aur"},
		"commit":          {commit},
		"confirm_pkgbase": {"wrong-name"},
	}
	recBad := authReq(http.MethodPost, "/fleet/aur/approve", badForm)
	if recBad.Code != http.StatusSeeOther || !strings.Contains(recBad.Header().Get("Location"), "Type+the+exact+package+name") {
		t.Fatalf("expected typed-name rejection, got %d loc=%s", recBad.Code, recBad.Header().Get("Location"))
	}

	// 4. Advise endpoint runs and caches verdict with advisory label.
	advForm := url.Values{"host_id": {"1"}, "pkgbase": {"demo-aur"}, "commit": {commit}}
	recAdv := authReq(http.MethodPost, "/fleet/aur/advise", advForm)
	if recAdv.Code != http.StatusOK || !strings.Contains(recAdv.Body.String(), "Advisory only") || !strings.Contains(recAdv.Body.String(), "Advisory verdict") {
		t.Fatalf("advise = %d: %s", recAdv.Code, recAdv.Body.String())
	}

	// 5. Valid Approve & Install enqueues job cleanly!
	recOK := authReq(http.MethodPost, "/fleet/aur/approve", form)
	if recOK.Code != http.StatusSeeOther || !strings.Contains(recOK.Header().Get("Location"), "Queued+Approve") {
		t.Fatalf("expected queued approve, got %d loc=%s", recOK.Code, recOK.Header().Get("Location"))
	}

	// 6. Missing or unknown mode on POST /fleet/hosts/{id}/tend-run is rejected instead of defaulting to Full Update!
	for _, badMode := range []string{"", "typo"} {
		badRun := url.Values{
			"mode":    {badMode},
			"dot_rev": {"1111111111111111111111111111111111111111"},
		}
		recBadMode := authReq(http.MethodPost, "/fleet/hosts/1/tend-run", badRun)
		if recBadMode.Code != http.StatusSeeOther || !strings.Contains(recBadMode.Header().Get("Location"), "Invalid+update+mode") {
			t.Fatalf("mode=%q: expected Invalid update mode rejection, got %d loc=%s", badMode, recBadMode.Code, recBadMode.Header().Get("Location"))
		}
	}
}

func TestFleetTendV2ServicesAndConfigError(t *testing.T) {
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
	_ = st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotCommit: "1111111111111111111111111111111111111111",
	}, host.ConfigVersion)

	authReq := func(method, target string, form url.Values) *httptest.ResponseRecorder {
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
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Generic service restart endpoint validates service name.
	recBadSvc := authReq(http.MethodPost, "/fleet/hosts/1/tend/restart", url.Values{"service": {"../bad"}})
	if recBadSvc.Code != http.StatusSeeOther || !strings.Contains(recBadSvc.Header().Get("Location"), "Invalid+service+name") {
		t.Fatalf("expected invalid service rejection, got %d loc=%s", recBadSvc.Code, recBadSvc.Header().Get("Location"))
	}

	// 2. Schema v2 snapshot renders per-service restart button, dual-binary warning, and /usr/bin/tend path.
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:         "0.2.0",
		TendBin:         fleet.TendBinaryPackage,
		OSBackend:       "pacman",
		SudoProbed:      true,
		SudoReady:       true,
		ServicesPending: 1,
		TendJSON:        `{"schema_version":2,"tend_version":"0.2.0","tend_bin":"/usr/bin/tend","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","advisories":{"services_pending":[{"name":"t3code","unit":"t3code.service","have_version":"0.1.12","want_version":"0.1.13"}],"dual_binary_warning":"both /usr/bin/tend and /usr/local/bin/tend exist"}}`,
	})
	recInsp := authReq(http.MethodGet, "/fleet/hosts/1/inspector", nil)
	if recInsp.Code != http.StatusOK {
		t.Fatalf("GET inspector = %d", recInsp.Code)
	}
	inspHTML := recInsp.Body.String()
	if !strings.Contains(inspHTML, "Restart t3code") || !strings.Contains(inspHTML, "data-tend-dual-binary-warning") || !strings.Contains(inspHTML, "/usr/bin/tend") {
		t.Fatalf("inspector missing v2 service restart button or dual-binary warning:\n%s", inspHTML)
	}

	// 3. Config error banner surfaces in UI and blocks tend-run server-side.
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:    "0.2.0",
		TendBin:    fleet.TendBinaryPackage,
		OSBackend:  "pacman",
		SudoProbed: true,
		SudoReady:  true,
		TendJSON:   `{"schema_version":2,"tend_version":"0.2.0","config_error":"unknown config key(s): bogus","os_backend":"pacman"}`,
	})
	recCfgErr := authReq(http.MethodGet, "/fleet/hosts/1/inspector", nil)
	if recCfgErr.Code != http.StatusOK || !strings.Contains(recCfgErr.Body.String(), "data-tend-config-error") || !strings.Contains(recCfgErr.Body.String(), "unknown config key") {
		t.Fatalf("expected config_error banner in inspector, got %d", recCfgErr.Code)
	}
	recBlockedRun := authReq(http.MethodPost, "/fleet/hosts/1/tend-run", url.Values{
		"mode":    {"full"},
		"dot_rev": {"1111111111111111111111111111111111111111"},
	})
	if recBlockedRun.Code != http.StatusSeeOther || !strings.Contains(recBlockedRun.Header().Get("Location"), "tend+config+error") {
		t.Fatalf("expected config_error to block tend-run, got %d loc=%s", recBlockedRun.Code, recBlockedRun.Header().Get("Location"))
	}

	// 4. Valid generic service restart queues cleanly.
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:         "0.2.0",
		TendBin:         fleet.TendBinaryPackage,
		OSBackend:       "pacman",
		SudoProbed:      true,
		SudoReady:       true,
		ServicesPending: 1,
		TendJSON:        `{"schema_version":2,"tend_version":"0.2.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","advisories":{"services_pending":[{"name":"t3code","unit":"t3code.service"}]}}`,
	})
	recSvcOK := authReq(http.MethodPost, "/fleet/hosts/1/tend/restart", url.Values{"service": {"t3code"}})
	if recSvcOK.Code != http.StatusSeeOther || !strings.Contains(recSvcOK.Header().Get("Location"), "Queued+Restart+t3code") {
		t.Fatalf("expected queued restart t3code, got %d loc=%s", recSvcOK.Code, recSvcOK.Header().Get("Location"))
	}

	// 5. Guided "To get clean" checklist, expandable advisories, and split AUR buckets render cleanly.
	host.AllowAutoApproveCleanAUR = true
	if host, err = st.UpdateManagedHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	cleanCommit := strings.Repeat("b", 40)
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:       "0.2.1",
		TendBin:       fleet.TendBinaryPackage,
		OSBackend:     "pacman",
		SudoProbed:    true,
		SudoReady:     true,
		PackagesCount: 3,
		AURCount:      1,
		TendJSON: `{"schema_version":2,"tend_version":"0.2.1","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","packages_count":3,` +
			`"aur_outdated":[{"pkgbase":"zen-browser-bin","names":["zen-browser-bin"],"installed_version":"1.0-1","aur_version":"1.1-1","aur_commit":"` + cleanCommit + `","approved":false,"clean_bump":true}],` +
			`"advisories":{"pacnew_files":["/etc/locale.gen.pacnew"],"rebuild_packages":[{"package":"foo-bin","hint":"aurlock install foo-bin"}],"rebuild_stale":true}}`,
	})
	recInsp2 := authReq(http.MethodGet, "/fleet/hosts/1/inspector", nil)
	if recInsp2.Code != http.StatusOK {
		t.Fatalf("GET inspector 2 = %d", recInsp2.Code)
	}
	html2 := recInsp2.Body.String()
	for _, want := range []string{"data-fleet-clean-checklist", "data-tend-config-drift", "/etc/locale.gen.pacnew", "data-tend-rebuild-list", "foo-bin", "aurlock install foo-bin", "(stale cache)", "1 AUR auto"} {
		if !strings.Contains(html2, want) {
			t.Fatalf("inspector missing %q:\n%s", want, html2)
		}
	}
	recAURFrag := authReq(http.MethodGet, "/fleet/aur-fragment", nil)
	if recAURFrag.Code != http.StatusOK || !strings.Contains(recAURFrag.Body.String(), "data-fleet-aur-auto") || strings.Contains(recAURFrag.Body.String(), "AUR Review Needed") {
		t.Fatalf("expected clean auto-approve bucket without AUR Review Needed, got %d:\n%s", recAURFrag.Code, recAURFrag.Body.String())
	}
}
