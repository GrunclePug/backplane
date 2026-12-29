package server

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/monitor"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

type stubDialer struct {
	fn func(ctx context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error)
}

func (s *stubDialer) Run(ctx context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
	return s.fn(ctx, target, cmd, opts)
}

func newConfiguredTestServer(t *testing.T, cfg config.Config, dialer bpssh.Dialer) (*Server, *store.Store, *events.Broker) {
	t.Helper()
	ctx := context.Background()
	if cfg.DBPath == "" {
		cfg.DBPath = filepath.Join(t.TempDir(), "test.db")
	}
	if cfg.SessionTTL == 0 {
		cfg.SessionTTL = time.Hour
	}
	if cfg.HistoryRetention == 0 {
		cfg.HistoryRetention = 24 * time.Hour
	}
	if cfg.FleetReadConcurrency == 0 {
		cfg.FleetReadConcurrency = 2
	}
	storetest.Create(t, cfg.DBPath)
	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	broker := events.NewBroker()
	t.Cleanup(broker.Close)
	live := integrations.NewLiveStore()
	intMgr := integrations.NewManager(st, live, broker, logger, 15*time.Second)
	mon := monitor.NewRunner(st, broker, logger, 30*time.Second, cfg.HistoryRetention)
	srv := New(cfg, st, intMgr, mon, broker, logger, "0.12.0-test")
	coord := fleet.NewCoordinator(cfg, st, dialer, broker, logger)
	t.Cleanup(coord.Shutdown)
	srv.SetFleet(coord)
	return srv, st, broker
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestHTTP2FALoginFlowRateLimitAndSSESessionRevocation(t *testing.T) {
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: false}, nil)
	ctx := context.Background()

	u, err := st.CreateInitialUser(ctx, "admin", "password123")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	// Sign in with password-only initially.
	loginForm := url.Values{"username": {"admin"}, "password": {"password123"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	sessCookie := findCookie(rec.Result().Cookies(), sessionCookieName)
	if rec.Code != http.StatusSeeOther || sessCookie == nil {
		t.Fatalf("initial login failed: %d", rec.Code)
	}

	// Start 2FA enrollment via HTTP.
	startForm := url.Values{"current_password": {"password123"}}
	req = httptest.NewRequest(http.MethodPost, "/account/2fa/start", strings.NewReader(startForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("2fa start failed: %d", rec.Code)
	}

	// GET /account must set Cache-Control: no-store and expose pending secret + inline QR SVG.
	req = httptest.NewRequest(http.MethodGet, "/account", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected 200 with Cache-Control: no-store on /account, got %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if !strings.Contains(rec.Body.String(), `data-totp-qr="true"`) || !strings.Contains(rec.Body.String(), `<path d="M`) {
		t.Fatalf("expected inline TOTP QR SVG on /account during pending enrollment")
	}
	pendingSecret, err := st.GetPendingTOTPEnrollment(ctx, u.ID, sessCookie.Value)
	if err != nil || pendingSecret == "" {
		t.Fatalf("expected pending secret, got %q err=%v", pendingSecret, err)
	}

	// Confirm 2FA enrollment; response renders 8 recovery codes once with Cache-Control: no-store and rotates session cookie.
	codeNow, _ := store.TOTPCode(pendingSecret, time.Now().UTC())
	confirmForm := url.Values{"code": {codeNow}}
	req = httptest.NewRequest(http.MethodPost, "/account/2fa/confirm", strings.NewReader(confirmForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), "data-recovery-codes") {
		t.Fatalf("confirm 2fa failed: %d cc=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	sessCookie = findCookie(rec.Result().Cookies(), sessionCookieName)
	if sessCookie == nil {
		t.Fatal("expected rotated session cookie after 2FA confirmation")
	}

	// New login Step 1 returns 2FA challenge cookie scoped to Path=/login (no session cookie yet).
	req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	chCookie := findCookie(rec.Result().Cookies(), challenge2FACookieName)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login/2fa" || chCookie == nil || chCookie.Path != "/login" {
		t.Fatalf("expected 2FA challenge redirect, got code=%d loc=%q cookie=%+v", rec.Code, rec.Header().Get("Location"), chCookie)
	}
	if findCookie(rec.Result().Cookies(), sessionCookieName) != nil {
		t.Fatal("must not issue session cookie before Step 2 succeeds")
	}

	// Step 2 with next TOTP step succeeds!
	nextCode, _ := store.TOTPCodeForStep(pendingSecret, time.Now().UTC().Unix()/30+1)
	step2Form := url.Values{"code": {nextCode}}
	req = httptest.NewRequest(http.MethodPost, "/login/2fa", strings.NewReader(step2Form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(chCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	sess2Cookie := findCookie(rec.Result().Cookies(), sessionCookieName)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" || sess2Cookie == nil {
		t.Fatalf("login 2FA Step 2 failed: code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// Open two SSE streams: one for sessCookie (kept) and one for sess2Cookie (about to be revoked).
	// Verify revoking sess2Cookie terminates its SSE stream AND never writes "session-revoked:" to sessCookie's stream!
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	streamCtx1, cancel1 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel1()
	sseReq1, _ := http.NewRequestWithContext(streamCtx1, http.MethodGet, ts.URL+"/events", nil)
	sseReq1.AddCookie(sessCookie)
	resp1, err := http.DefaultClient.Do(sseReq1)
	if err != nil || resp1.StatusCode != http.StatusOK {
		t.Fatalf("open SSE 1 failed: %v", err)
	}
	defer func() { _ = resp1.Body.Close() }()

	streamCtx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	sseReq2, _ := http.NewRequestWithContext(streamCtx2, http.MethodGet, ts.URL+"/events", nil)
	sseReq2.AddCookie(sess2Cookie)
	resp2, err := http.DefaultClient.Do(sseReq2)
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("open SSE 2 failed: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()

	sess2Obj, _ := st.GetSession(ctx, sess2Cookie.Value)
	revForm := url.Values{"token_hash": {sess2Obj.TokenHash}}
	revReq := httptest.NewRequest(http.MethodPost, "/account/sessions/revoke", strings.NewReader(revForm.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revReq.AddCookie(sessCookie)
	revRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(revRec, revReq)
	if revRec.Code != http.StatusSeeOther {
		t.Fatalf("revoke session failed: %d", revRec.Code)
	}

	// SSE 2 must terminate cleanly on revocation without waiting for the 3s timeout.
	body2, readErr := io.ReadAll(resp2.Body)
	if readErr != nil || streamCtx2.Err() != nil {
		t.Fatalf("expected SSE 2 to close cleanly on revocation before timeout, readErr=%v ctxErr=%v", readErr, streamCtx2.Err())
	}
	if strings.Contains(string(body2), "session-revoked:") {
		t.Fatalf("internal session-revoked topic leaked on SSE 2: %q", string(body2))
	}

	// Publish a normal fleet event on SSE 1, wait deterministically for it to arrive (no sleep),
	// then cancel SSE 1 and assert "session-revoked:" NEVER appeared.
	srv.broker.Publish("fleet", "host:1:done")
	sc := bufio.NewScanner(resp1.Body)
	var seen strings.Builder
	sawFleet := false
	for sc.Scan() {
		line := sc.Text()
		seen.WriteString(line)
		seen.WriteByte('\n')
		if strings.Contains(line, "session-revoked:") {
			t.Fatalf("internal session-revoked topic leaked on SSE 1: %q", seen.String())
		}
		if line == "event: fleet" {
			sawFleet = true
			cancel1()
			break
		}
	}
	if !sawFleet {
		t.Fatalf("expected fleet event on healthy SSE 1, got %q (scan err=%v)", seen.String(), sc.Err())
	}
}

func TestPasswordChangeDoesNotResetTOTPLimiter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, nil)
	u, err := st.CreateInitialUser(ctx, "admin", "password123")
	if err != nil {
		t.Fatalf("CreateInitialUser: %v", err)
	}
	s1, _ := st.CreateSession(ctx, u.ID, time.Hour, "ua", "127.0.0.1")
	sec, err := st.StartTOTPEnrollment(ctx, u.ID, "password123", s1, "127.0.0.1", "ua")
	if err != nil {
		t.Fatalf("StartTOTPEnrollment: %v", err)
	}
	c1, _ := store.TOTPCode(sec, time.Now().UTC())
	s2, _, err := st.ConfirmTOTPEnrollment(ctx, u.ID, s1, c1, time.Hour, "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("ConfirmTOTPEnrollment: %v", err)
	}
	cookie := &http.Cookie{Name: sessionCookieName, Value: s2}

	// Exhaust the per-user TOTP limiter (5 failed 2FA toggle attempts).
	for i := range 5 {
		form := url.Values{"enable": {"0"}, "code": {"000000"}}
		req := httptest.NewRequest(http.MethodPost, "/account/2fa/toggle", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("2fa toggle attempt %d: got %d", i+1, rec.Code)
		}
	}

	// Valid password change uses passwordLimiter and MUST NOT reset totpLimiter.
	pwForm := url.Values{
		"current_password": {"password123"},
		"new_password":     {"newpassword456"},
		"confirm_password": {"newpassword456"},
	}
	pwReq := httptest.NewRequest(http.MethodPost, "/account/password", strings.NewReader(pwForm.Encode()))
	pwReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	pwReq.AddCookie(cookie)
	pwRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pwRec, pwReq)
	if pwRec.Code != http.StatusSeeOther || !strings.Contains(pwRec.Header().Get("Location"), "ok=") {
		t.Fatalf("password change failed: code=%d loc=%q", pwRec.Code, pwRec.Header().Get("Location"))
	}
	var rotatedCookie *http.Cookie
	for _, c := range pwRec.Result().Cookies() {
		if c.Name == sessionCookieName {
			rotatedCookie = c
		}
	}
	if rotatedCookie == nil {
		t.Fatal("expected rotated session cookie after password change")
	}

	// Next TOTP attempt MUST still be rate-limited (Retry-After: 300), even with a valid TOTP code.
	c2, _ := store.TOTPCodeForStep(sec, time.Now().UTC().Unix()/30+1)
	togForm := url.Values{"enable": {"0"}, "code": {c2}}
	togReq := httptest.NewRequest(http.MethodPost, "/account/2fa/toggle", strings.NewReader(togForm.Encode()))
	togReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	togReq.AddCookie(rotatedCookie)
	togRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(togRec, togReq)
	if togRec.Header().Get("Retry-After") != "300" {
		t.Fatalf("expected totpLimiter to stay exhausted after password change, Retry-After=%q loc=%q", togRec.Header().Get("Retry-After"), togRec.Header().Get("Location"))
	}
}

func TestHTTPFleetHTTPSGuardAndRackArcusTab(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	planHash := "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	commitSHA := "4444444444444444444444444444444444444444"

	dialer := &stubDialer{fn: func(_ context.Context, _ bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
		if strings.HasPrefix(cmd, fleet.ArcusBinaryPackage+" status -json") {
			b, _ := json.Marshal(fleet.ArcusStatus{
				SchemaVersion: 1, ArcusVersion: "0.21.0", OSBackend: "pacman", SudoProbed: true, SudoReady: true,
				Dot: fleet.DotStatus{Tracked: true, RepoRoot: "/home/ops/dot", Branch: "master", Commit: commitSHA},
			})
			return bpssh.ExecResult{Stdout: string(b)}, nil
		}
		if strings.HasPrefix(cmd, fleet.ArcusBinaryPackage+" apply -n -json") {
			b, _ := json.Marshal(fleet.ArcusPreview{
				SchemaVersion: 1, Action: "apply", PlanHash: planHash, StepsHash: planHash,
				Dot: fleet.DotStatus{Tracked: true, Commit: commitSHA},
			})
			return bpssh.ExecResult{Stdout: string(b)}, nil
		}
		return bpssh.ExecResult{Stdout: "ok"}, nil
	}}

	// 1. Default SecureCookies=false & InsecureLocalFleet=false must refuse to add a machine even on 127.0.0.1!
	srvInsecure, stInsecure, _ := newConfiguredTestServer(t, config.Config{SecureCookies: false, InsecureLocalFleet: false}, dialer)
	u, _ := stInsecure.CreateInitialUser(ctx, "admin", "password123")
	sess1, _ := stInsecure.CreateSession(ctx, u.ID, time.Hour, "ua", "127.0.0.1")
	elevCookie := &http.Cookie{Name: sessionCookieName, Value: sess1}

	req := httptest.NewRequest(http.MethodPost, "/fleet/join", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(elevCookie)
	rec := httptest.NewRecorder()
	srvInsecure.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden adding a machine without SecureCookies or InsecureLocalFleet (even on loopback), got %d", rec.Code)
	}

	// 2. A host linked to a live rack device renders the Arcus tab in Rack Studio!
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, dialer)
	u2, _ := st.CreateInitialUser(ctx, "admin", "password123")
	sA, _ := st.CreateSession(ctx, u2.ID, time.Hour, "ua", "127.0.0.1")
	cookie := &http.Cookie{Name: sessionCookieName, Value: sA}

	site, _ := st.CreateSite(ctx, "Lab", "lab", "")
	rack, _ := st.CreateRack(ctx, store.Rack{SiteID: site.ID, Name: "Core", UHeight: 24, Mode: "live"})
	dev, _ := st.CreateDevice(ctx, store.Device{RackID: rack.ID, Name: "app-01", Category: "server", UPosition: 1, UHeight: 4, Face: "front"}, nil)

	if _, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name: "app-01", Address: "192.0.2.50", SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true, DeviceID: &dev.ID,
	}); err != nil {
		t.Fatal(err)
	}

	// Verify the home page renders host and Rack Studio device inspector renders the Arcus tab.
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "app-01") {
		t.Fatalf("GET / failed: %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/racks/%d/devices/%d/inspector", rack.ID, dev.ID), nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `data-inspector-tab="arcus"`) || !strings.Contains(rec.Body.String(), "Open machine") {
		t.Fatalf("expected Arcus tab in Rack Studio device inspector, got %d", rec.Code)
	}
}

func TestSafeRelativeNextAndRedirectFragmentOrder(t *testing.T) {
	bad := []string{
		"",
		"https://evil.example/foo",
		"//evil.example/foo",
		`/\evil.example`,
		"/\t/evil.example",
		"/foo\r\nSet-Cookie: x=1",
		"relative/no-slash",
	}
	for _, in := range bad {
		if got := safeRelativeNext(in); got != "" {
			t.Fatalf("safeRelativeNext(%q) = %q, want empty", in, got)
		}
	}
	for _, good := range []string{"/fleet", "/racks/1?face=split", "/account#elevate"} {
		if got := safeRelativeNext(good); got != good {
			t.Fatalf("safeRelativeNext(%q) = %q, want %q", good, got, good)
		}
	}

	rec := httptest.NewRecorder()
	redirectWithMsg(rec, httptest.NewRequest(http.MethodGet, "/", nil), "/account#elevate", "err", "bad code")
	if got := rec.Header().Get("Location"); got != "/account?err=bad+code#elevate" {
		t.Fatalf("redirectWithMsg Location = %q, want /account?err=bad+code#elevate", got)
	}
}

func TestClientIPTrustedProxiesHardening(t *testing.T) {
	t.Parallel()
	srv, _, _ := newConfiguredTestServer(t, config.Config{
		TrustedProxies: []netip.Prefix{
			netip.MustParsePrefix("127.0.0.1/32"),
			netip.MustParsePrefix("10.0.0.0/8"),
		},
	}, nil)

	// Multiple X-Forwarded-For header fields: must walk all headers right-to-left as one chain.
	req := httptest.NewRequest(http.MethodPost, "/login", nil)
	req.RemoteAddr = "127.0.0.1:43210"
	req.Header.Add("X-Forwarded-For", "203.0.113.9")
	req.Header.Add("X-Forwarded-For", "198.51.100.42, 10.1.2.3")
	if got := srv.clientIP(req); got != "198.51.100.42" {
		t.Fatalf("multi-header XFF: got %q, want 198.51.100.42", got)
	}

	// Malformed rightmost hop (ip:port) must stop walk immediately and return peer host (never spoofed left entry or X-Real-IP).
	reqBad := httptest.NewRequest(http.MethodPost, "/login", nil)
	reqBad.RemoteAddr = "127.0.0.1:43210"
	reqBad.Header.Add("X-Forwarded-For", "203.0.113.9, 198.51.100.42:8080")
	reqBad.Header.Set("X-Real-IP", "203.0.113.77")
	if got := srv.clientIP(reqBad); got != "127.0.0.1" {
		t.Fatalf("malformed XFF hop: got %q, want peer 127.0.0.1", got)
	}

	// Missing X-Forwarded-For must NOT fall back to forgeable X-Real-IP.
	reqRealIP := httptest.NewRequest(http.MethodPost, "/login", nil)
	reqRealIP.RemoteAddr = "127.0.0.1:43210"
	reqRealIP.Header.Set("X-Real-IP", "203.0.113.77")
	if got := srv.clientIP(reqRealIP); got != "127.0.0.1" {
		t.Fatalf("X-Real-IP without XFF: got %q, want peer 127.0.0.1", got)
	}

	// Untrusted direct peer must ignore X-Forwarded-For entirely.
	reqUntrusted := httptest.NewRequest(http.MethodPost, "/login", nil)
	reqUntrusted.RemoteAddr = "198.51.100.88:43210"
	reqUntrusted.Header.Add("X-Forwarded-For", "203.0.113.9")
	if got := srv.clientIP(reqUntrusted); got != "198.51.100.88" {
		t.Fatalf("untrusted peer: got %q, want 198.51.100.88", got)
	}
}

func TestInspectorHidesStalePreviewAfterHostRetarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, nil)
	u, _ := st.CreateInitialUser(ctx, "admin", "password123")
	sRaw, _ := st.CreateSession(ctx, u.ID, time.Hour, "ua", "127.0.0.1")
	sess, _ := st.GetSession(ctx, sRaw)

	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name: "retarget-box", Address: "192.0.2.10", SSHPort: 22, SSHUser: "ops", Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost: %v", err)
	}
	planHash := strings.Repeat("b", 64)
	prevJSON, _ := json.Marshal(fleet.ArcusPreview{
		SchemaVersion: 1, Action: "apply", PlanHash: planHash, StepsHash: planHash, RequiresInteractive: true,
		Dot: fleet.DotStatus{Tracked: true, Commit: strings.Repeat("c", 40)},
	})
	prevJob, err := st.CreateFleetJob(ctx, store.FleetJob{
		HostID: host.ID, Kind: "preview", Action: "apply", Status: "running",
		HostConfigVersion: host.ConfigVersion, HostMutationSeq: host.MutationSeq,
	})
	if err != nil {
		t.Fatalf("CreateFleetJob: %v", err)
	}
	if err := st.CompleteFleetJob(ctx, prevJob.ID, store.FleetJobCompletion{
		Status: "succeeded", ResultPlanHash: planHash, PlanJSON: string(prevJSON),
	}); err != nil {
		t.Fatalf("CompleteFleetJob: %v", err)
	}

	// Before retarget, inspector offers the fresh preview and copyable SSH command.
	before, err := srv.buildFleetHostViewData(ctx, host.ID, sess, "overview")
	if err != nil {
		t.Fatalf("buildFleetHostViewData before: %v", err)
	}
	if before.LatestPreview == nil || before.ApplySSHCommand == "" {
		t.Fatalf("expected fresh preview and ApplySSHCommand before retarget, got preview=%v cmd=%q", before.LatestPreview, before.ApplySSHCommand)
	}

	// Retarget the host (bumping config_version); inspector must NOT offer the stale preview or its SSH command!
	host.Address = "192.0.2.99"
	if _, err := st.UpdateManagedHost(ctx, host); err != nil {
		t.Fatalf("UpdateManagedHost: %v", err)
	}
	after, err := srv.buildFleetHostViewData(ctx, host.ID, sess, "overview")
	if err != nil {
		t.Fatalf("buildFleetHostViewData after: %v", err)
	}
	if after.LatestPreview != nil || after.ApplySSHCommand != "" {
		t.Fatalf("expected stale preview and ApplySSHCommand suppressed after retarget, got preview=%+v cmd=%q", after.LatestPreview, after.ApplySSHCommand)
	}
}

func TestInspectorHidesStaleFetchLogAfterDotCommitAdvances(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, nil)
	u, _ := st.CreateInitialUser(ctx, "admin", "password123")
	sRaw, _ := st.CreateSession(ctx, u.ID, time.Hour, "ua", "127.0.0.1")
	sess, _ := st.GetSession(ctx, sRaw)

	shaOld := strings.Repeat("1", 40)
	shaNew := strings.Repeat("2", 40)

	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name: "fetch-box", Address: "192.0.2.15", SSHPort: 22, SSHUser: "ops", Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost: %v", err)
	}
	if err := st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotBranch: "master", DotCommit: shaOld,
	}, host.ConfigVersion); err != nil {
		t.Fatalf("UpsertManagedHostSnapshot: %v", err)
	}
	if err := st.UpdateManagedHostDotFetch(ctx, host.ID, host.ConfigVersion, "master", shaOld, shaNew, false, "", 1, 0, `["2222222 update module"]`, "", time.Now().UTC()); err != nil {
		t.Fatalf("UpdateManagedHostDotFetch: %v", err)
	}

	// While dot_commit is still shaOld, inspector exposes the incoming fetch log from the snapshot.
	before, err := srv.buildFleetHostViewData(ctx, host.ID, sess, "overview")
	if err != nil {
		t.Fatalf("buildFleetHostViewData before: %v", err)
	}
	if len(before.DotIncomingLog) != 1 || before.DotIncomingLog[0] != "2222222 update module" {
		t.Fatalf("expected DotIncomingLog before merge, got %+v", before.DotIncomingLog)
	}

	// Once dot_commit advances to shaNew, the stale incoming log from shaOld MUST be cleared!
	if err := st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotBranch: "master", DotCommit: shaNew,
	}, host.ConfigVersion); err != nil {
		t.Fatalf("UpsertManagedHostSnapshot post-merge: %v", err)
	}
	after, err := srv.buildFleetHostViewData(ctx, host.ID, sess, "overview")
	if err != nil {
		t.Fatalf("buildFleetHostViewData after: %v", err)
	}
	if len(after.DotIncomingLog) != 0 {
		t.Fatalf("expected stale incoming log cleared after dot_commit advanced, got %+v", after.DotIncomingLog)
	}
}

// A page learns from every answer after how many minutes its session locks, and from a refusal whether that is why.
func TestLockedAnswerTellsWhy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, nil)
	u, err := st.CreateInitialUser(ctx, "admin", "password123")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateSession(ctx, u.ID, time.Hour, "ua", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	ask := func() (int, string, string) {
		req := httptest.NewRequest(http.MethodGet, "/home/badge", nil)
		req.Header.Set("HX-Request", "true")
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code, rec.Header().Get("X-Backplane-Locked"), rec.Header().Get("X-Backplane-Idle-Lock")
	}
	if code, why, mins := ask(); code != http.StatusOK || why != "" || mins != "15" {
		t.Errorf("open session: %d %q %q, want 200, no reason and 15 minutes", code, why, mins)
	}
	letIdle(t, srv.cfg.DBPath, 20*time.Minute)
	if code, why, mins := ask(); code != http.StatusLocked || why != "idle" || mins != "15" {
		t.Errorf("idle session: %d %q %q, want 423 idle and 15 minutes", code, why, mins)
	}
	if err := st.UpdateAuthPolicies(ctx, u.ID, store.AuthPolicyUpdate{IdleLockMinutes: 0}, ""); err != nil {
		t.Fatal(err)
	}
	if code, why, mins := ask(); code != http.StatusOK || why != "" || mins != "0" {
		t.Errorf("idle lock turned off: %d %q %q, want 200, no reason and 0 minutes", code, why, mins)
	}
	if _, err := st.LockSession(ctx, tok); err != nil {
		t.Fatal(err)
	}
	if code, why, _ := ask(); code != http.StatusLocked || why != "true" {
		t.Errorf("locked session: %d %q, want 423 true", code, why)
	}
}

// letIdle puts the last activity of all sessions that long ago.
func letIdle(t *testing.T, dbPath string, ago time.Duration) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(t.Context(), `UPDATE sessions SET last_activity_at = ?`, time.Now().UTC().Add(-ago)); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPIdleLockPINUnlockAndPublicDashboardExemption(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, nil)
	u, _ := st.CreateInitialUser(ctx, "admin", "password123")
	rawSess, _ := st.CreateSession(ctx, u.ID, time.Hour, "ua", "127.0.0.1")
	cookie := &http.Cookie{Name: sessionCookieName, Value: rawSess}

	dash, err := st.CreateDashboard(ctx, store.Dashboard{Name: "Wall Display", Slug: "wall", IsPublic: true, RefreshSec: 15})
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}

	// Set a 4-digit PIN via HTTP.
	pinForm := url.Values{"pin": {"2580"}, "confirm_pin": {"2580"}, "credential": {"password123"}}
	req := httptest.NewRequest(http.MethodPost, "/account/pin", strings.NewReader(pinForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "ok=") {
		t.Fatalf("POST /account/pin failed: %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// Lock session via JSON endpoint.
	req = httptest.NewRequest(http.MethodPost, "/account/lock", strings.NewReader("reason=idle"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"locked":true`) {
		t.Fatalf("POST /account/lock failed: %d %s", rec.Code, rec.Body.String())
	}

	// While locked: GET / redirects to /lock, POST returns 423 Locked, and public /d/<slug> stays 200 OK!
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/lock?next=%2F" {
		t.Fatalf("expected locked GET / to redirect to /lock, got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	req = httptest.NewRequest(http.MethodPost, "/fleet/join", strings.NewReader("name=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusLocked || rec.Header().Get("X-Backplane-Locked") != "true" {
		t.Fatalf("expected 423 Locked on POST while locked, got %d header=%q", rec.Code, rec.Header().Get("X-Backplane-Locked"))
	}

	req = httptest.NewRequest(http.MethodGet, "/d/"+dash.Slug, nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "data-idle-lock-mins") {
		t.Fatalf("expected public dashboard 200 OK with no idle lock, got %d", rec.Code)
	}

	// Unlock via 4-digit PIN (JSON).
	unlockForm := url.Values{"method": {"pin"}, "credential": {"2580"}}
	req = httptest.NewRequest(http.MethodPost, "/account/unlock", strings.NewReader(unlockForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"unlocked":true`) {
		t.Fatalf("POST /account/unlock pin failed: %d %s", rec.Code, rec.Body.String())
	}

	// The home page is accessible again.
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on / after PIN unlock, got %d", rec.Code)
	}
}
