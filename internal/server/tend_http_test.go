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
	case strings.HasPrefix(cmd, fleet.TendBinary+" diff-aur"):
		trunc := "false"
		if d.truncated {
			trunc = "true"
		}
		return bpssh.ExecResult{Stdout: `{"schema_version":1,"pkgbase":"demo-aur","commit":"2222222222222222222222222222222222222222","head":"2222222222222222222222222222222222222222","is_head":true,"old_version":"1.0-1","new_version":"1.1-1","maintainer":"alice","flags":[{"group":"net","text":"curl <script>alert(1)</script>"}],"diff":"+pkgver=1.1\n+\u001b[31m<script>xss()</script>\u001b[0m","truncated":` + trunc + `}`}, nil
	case strings.HasPrefix(cmd, fleet.TendBinary+" advise-aur"):
		return bpssh.ExecResult{Stdout: `{"schema_version":1,"pkgbase":"demo-aur","commit":"2222222222222222222222222222222222222222","command":"claude","advice":"Advisory verdict: check source URL."}`}, nil
	case strings.HasPrefix(cmd, fleet.TendBinary+" approve-aur"):
		return bpssh.ExecResult{Stdout: `{"schema_version":1,"tend_version":"0.1.0","pkgbase":"demo-aur","commit":"2222222222222222222222222222222222222222","approved":true,"install_state":"ok","approvals":{"status":"pushed"},"status":"completed"}`}, nil
	case strings.HasPrefix(cmd, fleet.TendBinary+" restart-t3"):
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
