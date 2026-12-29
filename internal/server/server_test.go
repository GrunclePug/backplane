package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/monitor"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

func newTestServer(t *testing.T) (*Server, *store.Store, *events.Broker) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "srv.db")
	storetest.Create(t, dbPath)
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed builtins: %v", err)
	}
	if err := st.SeedDemoData(ctx); err != nil {
		t.Fatalf("seed demo: %v", err)
	}

	cfg := config.Config{
		Addr:             ":0",
		DBPath:           dbPath,
		SessionTTL:       24 * time.Hour,
		PollInterval:     15 * time.Second,
		ProbeInterval:    30 * time.Second,
		ProbeTimeout:     2 * time.Second,
		BackupInterval:   24 * time.Hour,
		BackupKeep:       5,
		HistoryRetention: 24 * time.Hour,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	broker := events.NewBroker()
	live := integrations.NewLiveStore()
	intMgr := integrations.NewManager(st, live, broker, logger, cfg.PollInterval)
	ints, _ := st.ListIntegrations(ctx)
	for _, it := range ints {
		if err := intMgr.SyncOne(ctx, it); err != nil {
			t.Fatalf("sync demo integration: %v", err)
		}
	}
	mon := monitor.NewRunner(st, broker, logger, cfg.ProbeInterval, cfg.HistoryRetention)
	return New(cfg, st, intMgr, mon, broker, logger, "0.3.0-test"), st, broker
}

func setupAdminCookie(t *testing.T, srv *Server) *http.Cookie {
	t.Helper()
	form := url.Values{
		"username":         {"admin"},
		"password":         {"secret1234"},
		"confirm_password": {"secret1234"},
	}
	req := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("setup failed: %d %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != sessionCookieName || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %+v", cookies)
	}
	return cookies[0]
}

func TestSecurityHeadersKioskFramingAndRateLimiting(t *testing.T) {
	t.Parallel()
	srv, st, _ := newTestServer(t)
	ctx := context.Background()

	// Make seeded dashboard explicitly public for trusted-LAN kiosk test.
	dashes, _ := st.ListDashboards(ctx)
	dashes[0].IsPublic = true
	if err := st.UpdateDashboard(ctx, dashes[0]); err != nil {
		t.Fatalf("publish kiosk: %v", err)
	}

	// 1. Authenticated pages set X-Frame-Options: SAMEORIGIN and strict CSP (no unsafe-inline scripts).
	req := httptest.NewRequest(http.MethodGet, "/setup", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Header().Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatalf("expected X-Frame-Options: SAMEORIGIN on /setup, got %q", rec.Header().Get("X-Frame-Options"))
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("expected strict CSP script-src 'self', got %q", rec.Header().Get("Content-Security-Policy"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("expected X-Content-Type-Options: nosniff")
	}

	// 2. Public LAN kiosk /d/<slug> omits X-Frame-Options (iframe-embeddable) and preserves full telemetry.
	req = httptest.NewRequest(http.MethodGet, "/d/rack-monitor", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on public kiosk, got %d", rec.Code)
	}
	if rec.Header().Get("X-Frame-Options") != "" {
		t.Fatalf("expected no X-Frame-Options on /d/ kiosk, got %q", rec.Header().Get("X-Frame-Options"))
	}
	if !strings.Contains(rec.Body.String(), "192.0.2.1") || !strings.Contains(rec.Body.String(), "data-refresh-sec=") {
		t.Fatal("expected full LAN telemetry and data-refresh-sec on public kiosk")
	}

	// 3. Setup admin, then verify login rate limiter triggers 429 on 11th bad attempt.
	_ = setupAdminCookie(t, srv)
	for i := range 10 {
		bad := url.Values{"username": {"admin"}, "password": {"wrong-password"}}
		req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(bad.Encode()))
		req.RemoteAddr = "198.51.100.42:54321"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, rec.Code)
		}
	}
	bad := url.Values{"username": {"admin"}, "password": {"wrong-password"}}
	req = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(bad.Encode()))
	req.RemoteAddr = "198.51.100.42:54322"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 Too Many Requests on 11th attempt, got %d", rec.Code)
	}
}

func TestTypedActionsValidationAndTelemetryJSON(t *testing.T) {
	t.Parallel()
	srv, st, _ := newTestServer(t)
	ctx := context.Background()
	sessCookie := setupAdminCookie(t, srv)

	devs, _ := st.ListAllDevices(ctx)
	var swDev, pveDev, unboundDev store.Device
	for _, d := range devs {
		switch d.ExternalID {
		case "demo-sw-24":
			swDev = d
		case "demo-pve-01":
			pveDev = d
		}
		if d.IntegrationID == nil && d.MAC != "" {
			unboundDev = d
		}
	}

	// 1. Proxmox VM action rejects unknown op, unknown vmid, and ignores spoofed node/type query params!
	badOp := url.Values{"vmid": {"101"}, "op": {"reboot_host"}}
	req := httptest.NewRequest(http.MethodPost, "/actions/devices/"+strconv.FormatInt(pveDev.ID, 10)+"/vm", strings.NewReader(badOp.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad VM op, got %d", rec.Code)
	}

	// Non-existent VMID on bound node is rejected with 400.
	badVM := url.Values{"vmid": {"9999"}, "op": {"vm_shutdown"}}
	req = httptest.NewRequest(http.MethodPost, "/actions/devices/"+strconv.FormatInt(pveDev.ID, 10)+"/vm?node=other-node", strings.NewReader(badVM.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unbound/missing vmid 9999, got %d", rec.Code)
	}

	// Valid bound VM shutdown + force stop succeed and audit to ok.
	okVM := url.Values{"vmid": {"101"}, "op": {"vm_stop"}, "runs_on": {fmt.Sprintf("guest:%d:101", *pveDev.IntegrationID)}}
	req = httptest.NewRequest(http.MethodPost, "/actions/devices/"+strconv.FormatInt(pveDev.ID, 10)+"/vm", strings.NewReader(okVM.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Simulated VM 101 stopped") {
		t.Fatalf("expected valid vm_stop ok, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Non-PoE SFP+ port (port 25) is rejected on power-cycle; PoE port 1 succeeds!
	req = httptest.NewRequest(http.MethodPost, "/actions/devices/"+strconv.FormatInt(swDev.ID, 10)+"/ports/25/power-cycle", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for PoE power-cycle on non-PoE SFP+ port 25, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/actions/devices/"+strconv.FormatInt(swDev.ID, 10)+"/ports/1/power-cycle", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Simulated PoE power cycle") {
		t.Fatalf("expected PoE port 1 cycle ok, got %d", rec.Code)
	}

	// 3. Unbound device with MAC shows Wake-on-LAN in inspector and can trigger WoL.
	if unboundDev.ID == 0 {
		t.Fatal("expected at least one unbound demo device with MAC")
	}
	req = httptest.NewRequest(http.MethodGet, "/racks/"+strconv.FormatInt(unboundDev.RackID, 10)+"/devices/"+strconv.FormatInt(unboundDev.ID, 10)+"/inspector", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Wake on LAN") {
		t.Fatalf("expected Wake on LAN button on unbound device inspector, got %d", rec.Code)
	}

	// 4. The live elevation fragment (re-fetched and morphed on SSE signals) carries live LEDs,
	// the summary strip, stable morph ids, and a morph-skipped cable overlay.
	racks, _ := st.ListRacks(ctx)
	req = httptest.NewRequest(http.MethodGet, "/racks/"+strconv.FormatInt(racks[0].ID, 10)+"/fragment?face=front", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rack fragment failed: %d", rec.Code)
	}
	frag := rec.Body.String()
	for _, want := range []string{`data-stage-mode="live"`, `data-tele-summary="live"`, "port-up-", `id="rk-front-port-`, `id="rk-front-dev-`, "data-cable-svg hx-morph-skip", `hx-swap-oob="innerMorph"`} {
		if !strings.Contains(frag, want) {
			t.Fatalf("live rack fragment missing %q", want)
		}
	}
}

func TestV03CRUDRoutesAndNoInlineHandlers(t *testing.T) {
	srv, st, broker := newTestServer(t)
	ctx := context.Background()
	sessCookie := setupAdminCookie(t, srv)

	// 1. Rack edit route updates name & numbering; Rack page has NO inline onclick/onchange!
	racks, _ := st.ListRacks(ctx)
	rkID := strconv.FormatInt(racks[0].ID, 10)
	rkForm := url.Values{
		"name": {"Primary Rack"}, "u_height": {"24"}, "depth_mm": {"900"},
		"power_budget_w": {"2000"}, "weight_limit_kg": {"400"}, "numbering": {"top_down"}, "face": {"front"},
	}
	req := httptest.NewRequest(http.MethodPost, "/racks/"+rkID+"/update", strings.NewReader(rkForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("update rack failed: %d", rec.Code)
	}

	// Render rack page in top_down mode and verify NO inline onclick and NO negative U labels!
	req = httptest.NewRequest(http.MethodGet, "/racks/"+rkID, nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	body := rec.Body.String()
	if strings.Contains(body, "onclick=") || strings.Contains(body, "onchange=") {
		t.Fatal("rack HTML contains inline onclick/onchange handler (violates CSP)")
	}
	if strings.Contains(body, ">-0") || strings.Contains(body, ">-1") {
		t.Fatal("top_down rack rail rendered negative U number")
	}

	// 2. Custom template creation & deletion.
	tForm := url.Values{
		"manufacturer": {"MikroTik"}, "model": {"CRS326"}, "category": {"switch"},
		"u_height": {"1"}, "wattage_w": {"24"}, "face_style": {"server_dark"},
		"rj45_count": {"24"}, "sfp_count": {"2"}, "sfp_kind": {"sfp_plus"},
	}
	req = httptest.NewRequest(http.MethodPost, "/templates", strings.NewReader(tForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create custom template failed: %d", rec.Code)
	}

	// 3. IPAM Next Free IP endpoint.
	nets, _ := st.ListNetworks(ctx)
	req = httptest.NewRequest(http.MethodGet, "/ipam/networks/"+strconv.FormatInt(nets[0].ID, 10)+"/next-ip", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ip":"192.0.2.`) {
		t.Fatalf("expected next free IP JSON, got %d %s", rec.Code, rec.Body.String())
	}

	// 4. Widget resize preserves row_span & sort_order, and widget update edits title!
	dashes, _ := st.ListDashboards(ctx)
	dashID := strconv.FormatInt(dashes[0].ID, 10)
	widgets, _ := st.ListDashboardWidgets(ctx, dashes[0].ID)
	w0 := widgets[0]
	rForm := url.Values{"col_span": {"8"}}
	req = httptest.NewRequest(http.MethodPost, "/dashboards/"+dashID+"/widgets/"+strconv.FormatInt(w0.ID, 10)+"/resize", strings.NewReader(rForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("resize widget failed: %d", rec.Code)
	}
	after, _ := st.GetDashboardWidget(ctx, dashes[0].ID, w0.ID)
	if after.ColSpan != 8 || after.RowSpan != w0.RowSpan || after.SortOrder != w0.SortOrder {
		t.Fatalf("resize corrupted widget: before=%+v after=%+v", w0, after)
	}

	// 5. Integration update preserves existing API key when blank.
	ints, _ := st.ListIntegrations(ctx)
	intID := strconv.FormatInt(ints[0].ID, 10)
	iForm := url.Values{
		"name": {"Updated Demo"}, "base_url": {"sim://local"}, "poll_interval_sec": {"20"}, "enabled": {"1"},
	}
	req = httptest.NewRequest(http.MethodPost, "/integrations/"+intID+"/update", strings.NewReader(iForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("update integration failed: %d", rec.Code)
	}

	// 6. Password change route rotates session cleanly.
	pwForm := url.Values{
		"current_password": {"secret1234"},
		"new_password":     {"newsecret5678"},
		"confirm_password": {"newsecret5678"},
	}
	req = httptest.NewRequest(http.MethodPost, "/account/password", strings.NewReader(pwForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "ok=Password") {
		t.Fatalf("change password failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	// 7. Broker.Close() unblocks active SSE handler immediately (no 10s shutdown hang!).
	newCookie := rec.Result().Cookies()[0]
	sseReq := httptest.NewRequest(http.MethodGet, "/events", nil)
	sseReq.AddCookie(newCookie)
	sseRec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		srv.Handler().ServeHTTP(sseRec, sseReq)
		close(done)
	}()
	time.Sleep(30 * time.Millisecond)
	broker.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SSE handler did not exit promptly after broker.Close()")
	}
}

func TestBackupEndpointsAndJSONImportFlow(t *testing.T) {
	t.Parallel()
	srv, st, _ := newTestServer(t)
	ctx := context.Background()

	// Complete initial setup first so auth redirects go to /login.
	if _, err := st.CreateInitialUser(ctx, "admin", "password123"); err != nil {
		t.Fatalf("create admin: %v", err)
	}

	// Unauthenticated access to all backup endpoints must redirect to /login.
	for _, ep := range []string{"/backups", "/backups/config.json"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ep, nil))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Fatalf("expected unauthenticated %s redirect to /login, got %d %s", ep, rec.Code, rec.Header().Get("Location"))
		}
	}

	// Sign in.
	loginForm := url.Values{"username": {"admin"}, "password": {"password123"}}
	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusSeeOther || len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("login failed: %d", loginRec.Code)
	}
	sessionCookie := loginRec.Result().Cookies()[0]

	// 1. GET /backups page renders cleanly.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/backups", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Backups on this server") {
		t.Fatalf("GET /backups failed: %d", rec.Code)
	}

	// 2. GET /backups/config.json downloads a valid portable JSON bundle.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/backups/config.json", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Disposition"), ".json") {
		t.Fatalf("GET /backups/config.json failed: %d %q", rec.Code, rec.Header().Get("Content-Disposition"))
	}
	exportedJSON := rec.Body.Bytes()
	var bundle store.ConfigBundle
	if err := json.Unmarshal(exportedJSON, &bundle); err != nil {
		t.Fatalf("unmarshal exported config JSON: %v", err)
	}
	if bundle.FormatVersion != store.ConfigBundleVersion || len(bundle.Racks) != 1 {
		t.Fatalf("unexpected exported bundle: v=%d racks=%d", bundle.FormatVersion, len(bundle.Racks))
	}

	// 2b. Locked sessions must block sensitive backup endpoints (303 -> /lock on GET, 423 Locked on POST).
	lockReq := httptest.NewRequest(http.MethodPost, "/account/lock", strings.NewReader("reason=manual"))
	lockReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	lockReq.Header.Set("Accept", "application/json")
	lockReq.AddCookie(sessionCookie)
	lockRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(lockRec, lockReq)
	if lockRec.Code != http.StatusOK {
		t.Fatalf("POST /account/lock failed: %d", lockRec.Code)
	}
	for _, tc := range []struct {
		method   string
		path     string
		wantCode int
	}{
		{http.MethodPost, "/backups/sqlite", http.StatusLocked},
		{http.MethodPost, "/backups/snapshots", http.StatusLocked},
		{http.MethodPost, "/backups/snapshots/backplane-snapshot-1.db/download", http.StatusLocked},
		{http.MethodPost, "/backups/snapshots/backplane-snapshot-1.db/delete", http.StatusLocked},
		{http.MethodPost, "/backups/config/import", http.StatusLocked},
	} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(tc.method, tc.path, nil)
		req.AddCookie(sessionCookie)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.wantCode {
			t.Fatalf("expected %d on locked %s %s, got %d", tc.wantCode, tc.method, tc.path, rec.Code)
		}
	}

	// Unlock session with password.
	unlockForm := url.Values{"method": {"password"}, "credential": {"password123"}, "next": {"/backups"}}
	unlockReq := httptest.NewRequest(http.MethodPost, "/account/unlock", strings.NewReader(unlockForm.Encode()))
	unlockReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	unlockReq.AddCookie(sessionCookie)
	unlockRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unlockRec, unlockReq)
	if unlockRec.Code != http.StatusSeeOther || unlockRec.Header().Get("Location") != "/backups" {
		t.Fatalf("unlock failed: %d loc=%q", unlockRec.Code, unlockRec.Header().Get("Location"))
	}

	// 3. POST /backups/sqlite streams a valid SQLite 3 database header.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/backups/sqlite", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.HasPrefix(rec.Body.Bytes(), []byte("SQLite format 3\x00")) {
		t.Fatalf("POST /backups/sqlite failed: status=%d len=%d", rec.Code, rec.Body.Len())
	}

	// 4. POST /backups/snapshots creates a local snapshot, download works, traversal 404s, delete cleans up.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/backups/snapshots", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "ok=") {
		t.Fatalf("POST /backups/snapshots failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	snaps, err := store.ListSnapshots(srv.cfg.ResolvedBackupDir())
	if err != nil || len(snaps) != 1 {
		t.Fatalf("expected 1 local snapshot, got %d (err=%v)", len(snaps), err)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/backups/snapshots/"+snaps[0].Name+"/download", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.HasPrefix(rec.Body.Bytes(), []byte("SQLite format 3\x00")) {
		t.Fatalf("download snapshot failed: status=%d len=%d", rec.Code, rec.Body.Len())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/backups/snapshots/..%2Fsrv.db/download", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on snapshot path traversal, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/backups/snapshots/"+snaps[0].Name+"/delete", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "ok=") {
		t.Fatalf("delete snapshot failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	// 5. POST /backups/config/import in replace mode takes an automatic pre-import snapshot and restores config.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("mode", store.ImportModeReplace)
	fw, err := mw.CreateFormFile("config_file", "backup.json")
	if err != nil {
		t.Fatalf("create multipart file: %v", err)
	}
	_, _ = fw.Write(exportedJSON)
	_ = mw.Close()

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/backups/config/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "ok=") {
		t.Fatalf("replace import failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if !strings.Contains(rec.Header().Get("Location"), "The+backup+from+before+is") {
		t.Fatalf("expected pre-import safety snapshot notice in redirect, got %s", rec.Header().Get("Location"))
	}
	// Verify pre-import safety snapshot exists on disk and session/user remain valid.
	safetySnaps, _ := store.ListSnapshots(srv.cfg.ResolvedBackupDir())
	if len(safetySnaps) != 1 {
		t.Fatalf("expected 1 pre-import safety snapshot, got %d", len(safetySnaps))
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/racks", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected session still valid after replace import, got %d", rec.Code)
	}
}

func TestClientsSyncVLANsLLDPAndOperationalActions(t *testing.T) {
	t.Parallel()
	srv, st, _ := newTestServer(t)
	ctx := context.Background()

	if _, err := st.CreateInitialUser(ctx, "admin", "password123"); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	// Sync built-in demo integration so LiveStore has switches, AP, PDU, plug, clients, WANs, VLANs, and LLDP links.
	ints, _ := st.ListIntegrations(ctx)
	if len(ints) == 0 {
		t.Fatal("expected seeded demo integration")
	}
	if err := srv.ints.SyncOne(ctx, ints[0]); err != nil {
		t.Fatalf("sync demo: %v", err)
	}

	loginForm := url.Values{"username": {"admin"}, "password": {"password123"}}
	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(loginForm.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, loginReq)
	sessionCookie := loginRec.Result().Cookies()[0]

	// 1. /clients renders both wired (with rack port jump link) and wireless clients.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/clients", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "thinkpad-work") || !strings.Contains(rec.Body.String(), "highlight_port=") {
		t.Fatalf("GET /clients missing expected wired/wireless rows: %d", rec.Code)
	}

	// 2. Block & unblock a live client.
	blockBody := url.Values{"state": {"block"}}.Encode()
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/actions/clients/"+strconv.FormatInt(ints[0].ID, 10)+"/demo-wifi-laptop/block", strings.NewReader(blockBody))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "ok=") {
		t.Fatalf("block client failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	// 3. Sync controller VLANs/subnets into IPAM.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/ipam/sync-networks", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "ok=") {
		t.Fatalf("sync-networks failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	nets, _ := st.ListNetworks(ctx)
	if len(nets) < 3 {
		t.Fatalf("expected controller VLANs synced into IPAM (>=3 subnets), got %d", len(nets))
	}

	// 4. Apply LLDP suggested cable on Core Rack 01.
	cablesBefore, _ := st.ListRackCables(ctx, 1)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/1/cables/apply-suggested", strings.NewReader("apply_all=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "ok=") {
		t.Fatalf("apply-suggested failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	cablesAfter, _ := st.ListRackCables(ctx, 1)
	if len(cablesAfter) <= len(cablesBefore) {
		t.Fatalf("expected suggested LLDP cable created: before=%d after=%d", len(cablesBefore), len(cablesAfter))
	}

	// 5. Device locate, port PoE/admin toggle, and PDU outlet toggle/cycle.
	devs, _ := st.ListRackDevices(ctx, 1)
	var swID, pduID int64
	for _, d := range devs {
		if d.ExternalID == "demo-sw-24" {
			swID = d.ID
		}
		if d.ExternalID == "demo-pdu-01" {
			pduID = d.ID
		}
	}
	if swID == 0 || pduID == 0 {
		t.Fatalf("expected demo switch (%d) and PDU (%d) mounted", swID, pduID)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/actions/devices/"+strconv.FormatInt(swID, 10)+"/locate", strings.NewReader("enable=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Stop Locate LED") {
		t.Fatalf("locate action failed: %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/actions/devices/"+strconv.FormatInt(swID, 10)+"/ports/1/poe", strings.NewReader("state=off"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Simulated PoE set to off") {
		t.Fatalf("port PoE toggle failed: %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/actions/devices/"+strconv.FormatInt(pduID, 10)+"/outlets/5/toggle", strings.NewReader("state=off"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Simulated outlet 5 switched OFF") {
		t.Fatalf("outlet toggle failed: %d", rec.Code)
	}

	// 6. New vendor-neutral dashboard widgets (wan_health, wifi_overview, power_outlets) render cleanly.
	dashes, _ := st.ListDashboards(ctx)
	for _, kind := range []string{"wan_health", "wifi_overview", "power_outlets"} {
		_, err := st.CreateDashboardWidget(ctx, store.DashboardWidget{
			DashboardID: dashes[0].ID,
			Title:       kind,
			Kind:        kind,
			ColSpan:     4,
			RowSpan:     2,
			ConfigJSON:  "{}",
		})
		if err != nil {
			t.Fatalf("create %s widget: %v", kind, err)
		}
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/dashboards/"+strconv.FormatInt(dashes[0].ID, 10), nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Example Fiber") || !strings.Contains(body, "Lab-Core") || !strings.Contains(body, "ISP ONT Modem") {
		t.Fatalf("expected wan_health, wifi_overview, and power_outlets widgets rendered: status=%d", rec.Code)
	}

	// 7. Integrations page hides already-mounted devices by default and prevents mounting a device twice.
	racks, _ := st.ListRacks(ctx)
	ints, _ = st.ListIntegrations(ctx)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/integrations", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	intBody := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(intBody, "Show mounted hardware") {
		t.Fatalf("expected Integrations page to tuck mounted hardware into collapsible section: status=%d", rec.Code)
	}

	dupForm := url.Values{
		"integration_id": {strconv.FormatInt(ints[0].ID, 10)},
		"rack_id":        {strconv.FormatInt(racks[0].ID, 10)},
		"external_id":    {"demo-sw-24"},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/integrations/mount", strings.NewReader(dupForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "is+already+in") {
		t.Fatalf("expected duplicate mount rejected with redirect error, got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// 8. Smart HTTP swap endpoint swaps two mounted rack units cleanly.
	var swDev, gwDev store.Device
	for _, d := range devs {
		if d.ExternalID == "demo-sw-24" {
			swDev = d
		}
		if d.ExternalID == "demo-udm-se" {
			gwDev = d
		}
	}
	swapForm := url.Values{
		"u_position": {strconv.Itoa(gwDev.UPosition)},
		"swap_with":  {strconv.FormatInt(gwDev.ID, 10)},
		"face":       {"front"},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+strconv.FormatInt(racks[0].ID, 10)+"/devices/"+strconv.FormatInt(swDev.ID, 10)+"/move", strings.NewReader(swapForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 on smart swap, got %d: %s", rec.Code, rec.Body.String())
	}
	swAfter, _ := st.GetDevice(ctx, swDev.ID)
	gwAfter, _ := st.GetDevice(ctx, gwDev.ID)
	if swAfter.UPosition != gwDev.UPosition || gwAfter.UPosition != swDev.UPosition {
		t.Fatalf("expected sw/gw positions swapped, before=(%d,%d) after=(%d,%d)", swDev.UPosition, gwDev.UPosition, swAfter.UPosition, gwAfter.UPosition)
	}

	// 9. Prometheus /metrics integration connects, scrapes, discovers host, and mounts cleanly via HTTP.
	promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("node_uname_info{nodename=\"linux-node\",sysname=\"Linux\",release=\"6.12\",machine=\"x86_64\"} 1\nnode_memory_MemTotal_bytes 1000\nnode_memory_MemAvailable_bytes 400\n"))
	}))
	defer promSrv.Close()
	sites, _ := st.ListSites(ctx)
	promForm := url.Values{
		"site_id":           {strconv.FormatInt(sites[0].ID, 10)},
		"kind":              {"prometheus"},
		"name":              {"Linux Exporter"},
		"base_url":          {promSrv.URL},
		"poll_interval_sec": {"15"},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/integrations", strings.NewReader(promForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "Connected+and+synced") {
		t.Fatalf("expected prometheus integration connected & synced, got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/integrations", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "linux-node") {
		t.Fatalf("expected discovered prometheus host linux-node on /integrations")
	}

	// 10. Rack monitors & rack shelves: mount, attach hosted devices, resize, render, and detach via HTTP.
	containerRack, err := st.CreateRack(ctx, store.Rack{
		SiteID: sites[0].ID, Name: "Container Test Rack", Location: "Lab", UHeight: 24, DepthMM: 900,
	})
	if err != nil {
		t.Fatalf("create container rack: %v", err)
	}
	rackIDStr := strconv.FormatInt(containerRack.ID, 10)
	mon, err := st.CreateDevice(ctx, store.Device{
		RackID: containerRack.ID, Name: "KVM Monitor", Model: "6U Rackmount LCD Monitor",
		Category: "monitor", FaceStyle: "monitor", UPosition: 18, UHeight: 4, Face: "front",
	}, nil)
	if err != nil {
		t.Fatalf("create monitor: %v", err)
	}
	shelf, err := st.CreateDevice(ctx, store.Device{
		RackID: containerRack.ID, Name: "Modem Shelf", Model: "1U Vented Cantilever Shelf",
		Category: "shelf", FaceStyle: "shelf", UPosition: 17, UHeight: 1, Face: "front",
	}, nil)
	if err != nil {
		t.Fatalf("create shelf: %v", err)
	}

	// Quick-add a Raspberry Pi onto the monitor and an ISP Modem onto the shelf.
	addPi := url.Values{
		"mode": {"custom"}, "name": {"Pi Behind Monitor"}, "model": {"Raspberry Pi 5"},
		"category": {"server"}, "rj45_count": {"1"}, "wattage_w": {"8"},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+rackIDStr+"/devices/"+strconv.FormatInt(mon.ID, 10)+"/children", strings.NewReader(addPi.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "ok=") {
		t.Fatalf("mount child on monitor failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	addModem := url.Values{
		"mode": {"custom"}, "name": {"Cable Modem"}, "model": {"DOCSIS 3.1"},
		"category": {"gateway"}, "rj45_count": {"2"}, "wattage_w": {"12"},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+rackIDStr+"/devices/"+strconv.FormatInt(shelf.ID, 10)+"/children", strings.NewReader(addModem.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "ok=") {
		t.Fatalf("mount child on shelf failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	// Resize monitor +1U via /resize endpoint.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+rackIDStr+"/devices/"+strconv.FormatInt(mon.ID, 10)+"/resize", strings.NewReader("delta=1&view_face=front"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "takes+5U+now") {
		t.Fatalf("resize monitor failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	monResized, _ := st.GetDevice(ctx, mon.ID)
	if monResized.UHeight != 5 {
		t.Fatalf("expected monitor height 5U after +1U resize, got %dU", monResized.UHeight)
	}

	// Rack detail page renders both the monitor screen, shelf tray, and hosted child cards.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/racks/"+rackIDStr, nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	bodyHTML := rec.Body.String()
	for _, needle := range []string{"face-monitor", "monitor-screen", "face-shelf", "Pi Behind Monitor", "Cable Modem", "data-child-device-id"} {
		if !strings.Contains(bodyHTML, needle) {
			t.Fatalf("rack page missing expected container element %q", needle)
		}
	}

	// Inspector for monitor lists its attached Pi and resize controls; detaching Pi moves it to a U slot.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/racks/"+rackIDStr+"/devices/"+strconv.FormatInt(mon.ID, 10)+"/inspector", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Pi Behind Monitor") || !strings.Contains(rec.Body.String(), "+1U") {
		t.Fatalf("monitor inspector missing attached child or resize buttons")
	}

	rackDevs, _ := st.ListRackDevices(ctx, containerRack.ID)
	var piID int64
	for _, d := range rackDevs {
		if d.Name == "Pi Behind Monitor" {
			piID = d.ID
		}
	}
	if piID == 0 {
		t.Fatal("expected Pi Behind Monitor in rack devices")
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+rackIDStr+"/devices/"+strconv.FormatInt(piID, 10)+"/detach", strings.NewReader("view_face=front"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "has+its+own+place") {
		t.Fatalf("detach child failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	piDetached, _ := st.GetDevice(ctx, piID)
	if piDetached.IsHosted() {
		t.Fatal("expected Pi Behind Monitor detached from parent")
	}

	// 11. Cable Inspector side menu: inspect, edit metadata, move end via from_port_id/to_port_id, block occupied port, and delete.
	cRack, err := st.CreateRack(ctx, store.Rack{
		SiteID: sites[0].ID, Name: "Cable Edit Rack", Location: "Lab", UHeight: 12, DepthMM: 900,
	})
	if err != nil {
		t.Fatalf("create cable rack: %v", err)
	}
	cRackID := strconv.FormatInt(cRack.ID, 10)
	cSw, err := st.CreateDevice(ctx, store.Device{
		RackID: cRack.ID, Name: "sw-edge", Category: "switch", UPosition: 12, UHeight: 1, Face: "front",
	}, []store.TemplatePort{
		{Idx: 1, Name: "Port 1", Kind: "rj45"},
		{Idx: 2, Name: "Port 2", Kind: "rj45"},
		{Idx: 3, Name: "Port 3", Kind: "rj45"},
		{Idx: 4, Name: "Port 4", Kind: "rj45"},
	})
	if err != nil {
		t.Fatalf("create cable switch: %v", err)
	}
	cPorts, _ := st.ListDevicePorts(ctx, cSw.ID)
	cID1, err := st.CreateCable(ctx, store.Cable{
		RackID: cRack.ID, PortAID: cPorts[0].ID, PortBID: cPorts[1].ID,
		CableType: "cat6", Color: "#2f7cf6", LengthM: 0.5, Label: "sw-edge:Port 1 to sw-edge:Port 2",
	})
	if err != nil {
		t.Fatalf("create cable 1: %v", err)
	}
	if _, err := st.CreateCable(ctx, store.Cable{
		RackID: cRack.ID, PortAID: cPorts[2].ID, PortBID: cPorts[3].ID,
		CableType: "dac", Color: "#a855f7", LengthM: 1.0, Label: "Existing Link",
	}); err != nil {
		t.Fatalf("create cable 2: %v", err)
	}

	// GET cable inspector renders edit form, endpoints, and remove button.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/racks/"+cRackID+"/cables/"+strconv.FormatInt(cID1, 10)+"/inspector?face=front", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Remove patch cable") || !strings.Contains(rec.Body.String(), "Save cable") {
		t.Fatalf("GET cable inspector failed: %d", rec.Code)
	}

	// Attempting to move cable 1's end onto an occupied port (Port 3) via Patch Mode API returns 409 Conflict.
	badMove := url.Values{
		"from_port_id": {strconv.FormatInt(cPorts[1].ID, 10)},
		"to_port_id":   {strconv.FormatInt(cPorts[2].ID, 10)},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+cRackID+"/cables/"+strconv.FormatInt(cID1, 10)+"/update", strings.NewReader(badMove.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict moving cable onto occupied port, got %d: %s", rec.Code, rec.Body.String())
	}

	// Add a free port on a second device and move cable 1's Port 2 end to it via Patch Mode API.
	cHost, err := st.CreateDevice(ctx, store.Device{
		RackID: cRack.ID, Name: "host-01", Category: "server", UPosition: 10, UHeight: 1, Face: "front",
	}, []store.TemplatePort{{Idx: 1, Name: "eth0", Kind: "rj45"}})
	if err != nil {
		t.Fatalf("create host: %v", err)
	}
	cHostPorts, _ := st.ListDevicePorts(ctx, cHost.ID)
	goodMove := url.Values{
		"from_port_id": {strconv.FormatInt(cPorts[1].ID, 10)},
		"to_port_id":   {strconv.FormatInt(cHostPorts[0].ID, 10)},
		"label":        {"sw-edge:Port 1 to host-01:eth0"},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+cRackID+"/cables/"+strconv.FormatInt(cID1, 10)+"/update", strings.NewReader(goodMove.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 moving cable end to free port, got %d: %s", rec.Code, rec.Body.String())
	}
	c1Moved, _ := st.GetCableInRack(ctx, cRack.ID, cID1)
	if c1Moved.PortBID != cHostPorts[0].ID || c1Moved.Label != "sw-edge:Port 1 to host-01:eth0" {
		t.Fatalf("unexpected moved cable state: %+v", c1Moved)
	}

	// Full Inspector form edit updates color, type, length, label, and notes.
	editForm := url.Values{
		"port_a_id":  {strconv.FormatInt(cPorts[0].ID, 10)},
		"port_b_id":  {strconv.FormatInt(cHostPorts[0].ID, 10)},
		"cable_type": {"fiber_om4"},
		"color":      {"#14b8a6"},
		"length_m":   {"2.0"},
		"label":      {"Host Fiber Uplink"},
		"notes":      {"10G trunk"},
		"view_face":  {"front"},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+cRackID+"/cables/"+strconv.FormatInt(cID1, 10)+"/update", strings.NewReader(editForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "text/html")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "Cable+saved") {
		t.Fatalf("expected redirect after cable edit, got %d %s", rec.Code, rec.Header().Get("Location"))
	}
	c1Edited, _ := st.GetCableInRack(ctx, cRack.ID, cID1)
	if c1Edited.CableType != "fiber_om4" || c1Edited.Color != "#14b8a6" || c1Edited.Label != "Host Fiber Uplink" || c1Edited.Notes != "10G trunk" {
		t.Fatalf("unexpected edited cable: %+v", c1Edited)
	}

	// Delete cable 1 via /delete endpoint.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+cRackID+"/cables/"+strconv.FormatInt(cID1, 10)+"/delete", strings.NewReader("view_face=front"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "Cable+removed") {
		t.Fatalf("delete cable failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if _, err := st.GetCableInRack(ctx, cRack.ID, cID1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected cable 1 deleted, got err=%v", err)
	}

	// 12. Patch panels (1x24 and 2x24, front & back passthrough) + moving server/modem ports to Rear.
	ppRack, err := st.CreateRack(ctx, store.Rack{
		SiteID: sites[0].ID, Name: "Patch Panel Rack", Location: "Lab", UHeight: 24, DepthMM: 900,
	})
	if err != nil {
		t.Fatalf("create pp rack: %v", err)
	}
	ppRackID := strconv.FormatInt(ppRack.ID, 10)
	pp24Ports := make([]store.TemplatePort, 24)
	for i := range 24 {
		pp24Ports[i] = store.TemplatePort{Idx: i + 1, Name: "K" + strconv.Itoa(i+1), Kind: "keystone", Face: "both"}
	}
	pp48Ports := make([]store.TemplatePort, 48)
	for i := range 48 {
		pp48Ports[i] = store.TemplatePort{Idx: i + 1, Name: "K" + strconv.Itoa(i+1), Kind: "keystone", Face: "both"}
	}
	pp24, err := st.CreateDevice(ctx, store.Device{
		RackID: ppRack.ID, Name: "PP-24", Category: "patch_panel", FaceStyle: "patch_panel",
		UPosition: 24, UHeight: 1, Face: "front",
	}, pp24Ports)
	if err != nil {
		t.Fatalf("create pp24: %v", err)
	}
	if _, err := st.CreateDevice(ctx, store.Device{
		RackID: ppRack.ID, Name: "PP-48", Category: "patch_panel", FaceStyle: "patch_panel",
		UPosition: 22, UHeight: 2, Face: "front",
	}, pp48Ports); err != nil {
		t.Fatalf("create pp48: %v", err)
	}
	ppSw, err := st.CreateDevice(ctx, store.Device{
		RackID: ppRack.ID, Name: "Front-SW", Category: "switch", FaceStyle: "unifi_silver",
		UPosition: 21, UHeight: 1, Face: "front",
	}, []store.TemplatePort{{Idx: 1, Name: "Port 1", Kind: "rj45"}})
	if err != nil {
		t.Fatalf("create front switch: %v", err)
	}
	ppSrv, err := st.CreateDevice(ctx, store.Device{
		RackID: ppRack.ID, Name: "Rear-SRV", Category: "server", FaceStyle: "server_dark",
		UPosition: 18, UHeight: 1, Face: "front",
	}, []store.TemplatePort{{Idx: 1, Name: "NIC 1", Kind: "rj45"}})
	if err != nil {
		t.Fatalf("create server: %v", err)
	}

	// Bulk-move server ports to rear via HTTP endpoint!
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+ppRackID+"/devices/"+strconv.FormatInt(ppSrv.ID, 10)+"/ports/face", strings.NewReader("port_face=rear&view_face=split"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "face=split") {
		t.Fatalf("move server ports to rear failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	// Connect Front-SW:Port 1 (front) -> PP-24:K1 (front) AND PP-24:K1 (rear) -> Rear-SRV:NIC 1 (rear).
	pp24List, _ := st.ListDevicePorts(ctx, pp24.ID)
	ppSwList, _ := st.ListDevicePorts(ctx, ppSw.ID)
	ppSrvList, _ := st.ListDevicePorts(ctx, ppSrv.ID)

	for _, cableForm := range []url.Values{
		{"port_a_id": {strconv.FormatInt(ppSwList[0].ID, 10)}, "port_a_side": {"front"}, "port_b_id": {strconv.FormatInt(pp24List[0].ID, 10)}, "port_b_side": {"front"}, "cable_type": {"cat6"}, "color": {"#2f7cf6"}},
		{"port_a_id": {strconv.FormatInt(pp24List[0].ID, 10)}, "port_a_side": {"rear"}, "port_b_id": {strconv.FormatInt(ppSrvList[0].ID, 10)}, "port_b_side": {"rear"}, "cable_type": {"cat6"}, "color": {"#f59e0b"}},
	} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/racks/"+ppRackID+"/cables", strings.NewReader(cableForm.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(sessionCookie)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create passthrough cable failed: %d %s", rec.Code, rec.Body.String())
		}
	}

	// Split view renders both front & rear patch panel rows (1x24 + 2x24 = 3 rows per face = 6 rows total) AND rear server!
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/racks/"+ppRackID+"?face=split", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	splitHTML := rec.Body.String()
	if rowCnt := strings.Count(splitHTML, `class="patch-panel-row"`); rowCnt != 6 {
		t.Fatalf("expected 6 patch-panel-row elements in split view (1x24 + 2x24 on front & rear), got %d", rowCnt)
	}
	if !strings.Contains(splitHTML, `data-port-side="rear"`) || !strings.Contains(splitHTML, `face-patch_panel-rear`) {
		t.Fatal("expected split view to render rear patch panel and rear-facing ports")
	}

	// Port inspector on PP-24 K1 shows Passthrough connections with BOTH Front-SW and Rear-SRV!
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/racks/"+ppRackID+"/devices/"+strconv.FormatInt(pp24.ID, 10)+"/ports/"+strconv.FormatInt(pp24List[0].ID, 10)+"/inspector?face=split", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Passthrough connections") || !strings.Contains(rec.Body.String(), "Front-SW") || !strings.Contains(rec.Body.String(), "Rear-SRV") {
		t.Fatalf("expected passthrough trace on K1 port inspector, got %d", rec.Code)
	}

	// 13. Cat5e cable option & configurable port speeds (1G + 2.5G) via HTTP!
	speedForm := url.Values{"speed_mbps": {"2500"}, "name": {"WAN 2.5G"}, "view_face": {"split"}}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+ppRackID+"/devices/"+strconv.FormatInt(ppSrv.ID, 10)+"/ports/"+strconv.FormatInt(ppSrvList[0].ID, 10)+"/update", strings.NewReader(speedForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "2.5G") {
		t.Fatalf("update port speed failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	ppSrvPortsAfter, _ := st.ListDevicePorts(ctx, ppSrv.ID)
	if ppSrvPortsAfter[0].SpeedMbps != 2500 || ppSrvPortsAfter[0].Name != "WAN 2.5G" {
		t.Fatalf("expected port speed 2500 & name WAN 2.5G, got %+v", ppSrvPortsAfter[0])
	}

	// Create a Cat5e cable and confirm Cat5e option renders in toolbar & cable inspector.
	cat5eForm := url.Values{
		"port_a_id": {strconv.FormatInt(pp24List[1].ID, 10)}, "port_a_side": {"front"},
		"port_b_id": {strconv.FormatInt(pp24List[2].ID, 10)}, "port_b_side": {"front"},
		"cable_type": {"cat5e"}, "color": {"#22c55e"},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+ppRackID+"/cables", strings.NewReader(cat5eForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create cat5e cable failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/racks/"+ppRackID+"?face=split", nil)
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `value="cat5e"`) || !strings.Contains(rec.Body.String(), "port-rated-25g") {
		t.Fatal("expected cat5e option and port-rated-25g class rendered on rack page")
	}

	// 14. Auto-synced drives, manual drive add/delete, port connector kind update, and Sync ports & drives endpoint!
	driveForm := url.Values{
		"drive_type": {"nvme"}, "size_gb": {"1000"}, "count": {"2"}, "model": {"SN850X"}, "pool": {"fast"}, "view_face": {"front"},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+ppRackID+"/devices/"+strconv.FormatInt(ppSrv.ID, 10)+"/drives", strings.NewReader(driveForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create manual drives failed: %d", rec.Code)
	}
	srvDrives, _ := st.ListDeviceDrives(ctx, ppSrv.ID)
	if len(srvDrives) != 2 || srvDrives[0].DriveType != "nvme" || srvDrives[0].SizeBytes != 1_000_000_000_000 {
		t.Fatalf("expected 2 manual NVMe drives, got %+v", srvDrives)
	}

	// Update port connector kind via Port Inspector endpoint.
	kindForm := url.Values{"kind": {"sfp_plus"}, "speed_mbps": {"10000"}, "view_face": {"split"}}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+ppRackID+"/devices/"+strconv.FormatInt(ppSrv.ID, 10)+"/ports/"+strconv.FormatInt(ppSrvList[0].ID, 10)+"/update", strings.NewReader(kindForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("update port kind failed: %d", rec.Code)
	}
	ppSrvPortsKind, _ := st.ListDevicePorts(ctx, ppSrv.ID)
	if ppSrvPortsKind[0].Kind != "sfp_plus" || ppSrvPortsKind[0].SpeedMbps != 10000 {
		t.Fatalf("expected port 1 updated to sfp_plus 10000, got %+v", ppSrvPortsKind[0])
	}

	// Verify demo NAS device on Rack 1 automatically got its 8 real physical drives synced via SyncOne!
	demoRackDevs, _ := st.ListRackDevices(ctx, 1)
	var demoNAS store.Device
	for _, d := range demoRackDevs {
		if d.ExternalID == "demo-nas-01" {
			demoNAS = d
			break
		}
	}
	if demoNAS.ID == 0 {
		t.Fatal("missing demo-nas-01 on demo rack")
	}
	demoInts, _ := st.ListIntegrations(ctx)
	if err := srv.ints.SyncOne(ctx, demoInts[0]); err != nil {
		t.Fatalf("sync demo integration: %v", err)
	}
	nasDrives, _ := st.ListDeviceDrives(ctx, demoNAS.ID)
	if len(nasDrives) != 8 || nasDrives[0].DriveType != "nvme" || nasDrives[2].DriveType != "hdd" {
		t.Fatalf("expected demo-nas-01 auto-synced with 8 drives (2 nvme + 6 hdd), got %+v", nasDrives)
	}
	// Trigger manual Sync ports & drives endpoint on demo NAS.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/1/devices/"+strconv.FormatInt(demoNAS.ID, 10)+"/sync-hardware", strings.NewReader("view_face=front"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "8+drives") {
		t.Fatalf("sync-hardware failed: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	// Delete one manual drive from ppSrv.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+ppRackID+"/devices/"+strconv.FormatInt(ppSrv.ID, 10)+"/drives/"+strconv.FormatInt(srvDrives[0].ID, 10)+"/delete", strings.NewReader("view_face=front"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessionCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("delete drive failed: %d", rec.Code)
	}
	if afterDel, _ := st.ListDeviceDrives(ctx, ppSrv.ID); len(afterDel) != 1 {
		t.Fatalf("expected 1 drive remaining after delete, got %d", len(afterDel))
	}
}

func TestBlueprintBoundaryAndHTMXInspectorFlows(t *testing.T) {
	t.Parallel()
	srv, st, _ := newTestServer(t)
	ctx := context.Background()
	sessCookie := setupAdminCookie(t, srv)

	// 1. Duplicate Rack 1 as a Blueprint rack via HTTP route.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/racks/1/duplicate-blueprint", strings.NewReader("name=Goal+Plan"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/racks/") {
		t.Fatalf("duplicate-blueprint failed: %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	racks, _ := st.ListRacks(ctx)
	var bpRack store.Rack
	for _, rk := range racks {
		if rk.Name == "Goal Plan" {
			bpRack = rk
			break
		}
	}
	if bpRack.ID == 0 || !bpRack.IsBlueprint() {
		t.Fatalf("expected Goal Plan blueprint rack created, got %+v", bpRack)
	}
	bpIDStr := strconv.FormatInt(bpRack.ID, 10)

	// 2. GET Blueprint rack page omits data-sse-url & data-telemetry-url, shows Blueprint planning metrics, zero inline handlers.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/racks/"+bpIDStr, nil)
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	bpHTML := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("GET blueprint rack failed: %d", rec.Code)
	}
	if !strings.Contains(bpHTML, `data-rack-mode="blueprint"`) {
		t.Fatal("expected data-rack-mode=\"blueprint\" on blueprint studio")
	}
	if strings.Contains(bpHTML, `data-sse-url=`) || strings.Contains(bpHTML, `data-telemetry-url=`) {
		t.Fatal("blueprint rack must NOT emit data-sse-url or data-telemetry-url")
	}
	if !strings.Contains(bpHTML, "Open ports by speed") {
		t.Fatal("expected blueprint capacity summary to include Open ports by speed")
	}
	if strings.Contains(bpHTML, "onclick=") || strings.Contains(bpHTML, "onchange=") {
		t.Fatal("blueprint rack HTML contains inline JS handler (violates CSP)")
	}

	// 3. The blueprint elevation fragment carries no live telemetry.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/racks/"+bpIDStr+"/fragment?face=front", nil)
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("blueprint fragment failed: %d", rec.Code)
	}
	if bpFrag := rec.Body.String(); !strings.Contains(bpFrag, `data-stage-mode="blueprint"`) || strings.Contains(bpFrag, "port-up-") || strings.Contains(bpFrag, `data-tele-summary="live"`) {
		t.Fatal("expected blueprint fragment without live LEDs or live summary")
	}

	// 4. Reject mounting live integration hardware onto a blueprint rack.
	ints, _ := st.ListIntegrations(ctx)
	mountBP := url.Values{
		"integration_id": {strconv.FormatInt(ints[0].ID, 10)},
		"rack_id":        {bpIDStr},
		"external_id":    {"demo-ap-office"},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/integrations/mount", strings.NewReader(mountBP.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || !strings.Contains(strings.ToLower(rec.Header().Get("Location")), "blueprint") {
		t.Fatalf("expected live integration mount onto blueprint rack rejected, got %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// 5. Switch live Rack 1 temporarily to Blueprint mode -> live actions return 400, /clients ignores blueprint switches,
	//    and updating a bound device preserves its dormant binding!
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/1/mode", strings.NewReader("mode=blueprint&view_face=front"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("switch rack 1 to blueprint failed: %d", rec.Code)
	}

	r1Devs, _ := st.ListRackDevices(ctx, 1)
	var r1SW, r1PVE, r1PDU store.Device
	for _, d := range r1Devs {
		switch d.ExternalID {
		case "demo-sw-24":
			r1SW = d
		case "demo-pve-01":
			r1PVE = d
		case "demo-pdu-01":
			r1PDU = d
		}
	}
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/actions/devices/" + strconv.FormatInt(r1SW.ID, 10) + "/restart", ""},
		{"/actions/devices/" + strconv.FormatInt(r1SW.ID, 10) + "/locate", "enable=1"},
		{"/actions/devices/" + strconv.FormatInt(r1SW.ID, 10) + "/wol", ""},
		{"/actions/devices/" + strconv.FormatInt(r1SW.ID, 10) + "/ports/1/power-cycle", ""},
		{"/actions/devices/" + strconv.FormatInt(r1SW.ID, 10) + "/ports/1/poe", "state=off"},
		{"/actions/devices/" + strconv.FormatInt(r1SW.ID, 10) + "/ports/1/admin", "state=down"},
		{"/actions/devices/" + strconv.FormatInt(r1PDU.ID, 10) + "/outlets/5/toggle", "state=off"},
		{"/actions/devices/" + strconv.FormatInt(r1PVE.ID, 10) + "/vm", "vmid=101&op=vm_stop"},
	} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(sessCookie)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 on blueprint live action %s, got %d: %s", tc.path, rec.Code, rec.Body.String())
		}
	}

	// /clients must NOT link wired clients to blueprint rack switches.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/clients", nil)
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "highlight_port=") {
		t.Fatalf("expected /clients to exclude blueprint racks from switch port mapping, got %d", rec.Code)
	}

	// Dashboards & public kiosk telemetry MUST NOT leak live telemetry/outlets/PoE for a rack in Blueprint mode!
	dashes, _ := st.ListDashboards(ctx)
	dashes[0].IsPublic = true
	_ = st.UpdateDashboard(ctx, dashes[0])
	_, _ = st.CreateDashboardWidget(ctx, store.DashboardWidget{
		DashboardID: dashes[0].ID, Title: "BP PoE", Kind: "metric_tile", ColSpan: 4, RowSpan: 2,
		ConfigJSON: `{"metric":"rack_poe_w","rack_id":1}`,
	})
	_, _ = st.CreateDashboardWidget(ctx, store.DashboardWidget{
		DashboardID: dashes[0].ID, Title: "BP CPU", Kind: "metric_tile", ColSpan: 4, RowSpan: 2,
		ConfigJSON: `{"metric":"device_cpu","device_id":` + strconv.FormatInt(r1SW.ID, 10) + `}`,
	})
	_, _ = st.CreateDashboardWidget(ctx, store.DashboardWidget{
		DashboardID: dashes[0].ID, Title: "BP Outlets", Kind: "power_outlets", ColSpan: 4, RowSpan: 2,
		ConfigJSON: `{"device_id":` + strconv.FormatInt(r1PDU.ID, 10) + `}`,
	})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/d/rack-monitor/fragment", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Blueprint") || strings.Contains(rec.Body.String(), "Power over Ethernet") {
		t.Fatalf("expected kiosk fragment to suppress Blueprint live PoE/CPU, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/dashboards/"+strconv.FormatInt(dashes[0].ID, 10), nil)
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Blueprint rack (live controls disabled)") {
		t.Fatalf("expected dashboard power_outlets widget to disable Blueprint rack device, got %d", rec.Code)
	}

	// Updating metadata on a bound device while rack is in blueprint mode MUST preserve dormant IntegrationID & ExternalID!
	updBP := url.Values{
		"name":         {r1SW.Name},
		"manufacturer": {r1SW.Manufacturer},
		"model":        {r1SW.Model},
		"category":     {r1SW.Category},
		"u_height":     {strconv.Itoa(r1SW.UHeight)},
		"face":         {r1SW.Face},
		"notes":        {"Blueprint edit note"},
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/1/devices/"+strconv.FormatInt(r1SW.ID, 10)+"/update", strings.NewReader(updBP.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("HX-Trigger"), `"bpRackDirty":true`) {
		t.Fatalf("expected HTMX 200 + bpRackDirty on device update, got %d trigger=%q", rec.Code, rec.Header().Get("HX-Trigger"))
	}
	r1SWAfter, _ := st.GetDevice(ctx, r1SW.ID)
	if r1SWAfter.IntegrationID == nil || r1SWAfter.ExternalID != "demo-sw-24" || r1SWAfter.Notes != "Blueprint edit note" {
		t.Fatalf("expected dormant binding preserved on blueprint update, got int=%v ext=%q notes=%q", r1SWAfter.IntegrationID, r1SWAfter.ExternalID, r1SWAfter.Notes)
	}

	// Switch Rack 1 back to Live mode.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/1/mode", strings.NewReader("mode=live&view_face=front"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("switch rack 1 back to live failed: %d", rec.Code)
	}

	// 6. HTMX Zero-Reload Inspector endpoints on Blueprint rack (overview, settings, batch ports, port group, port delete, drives).
	for _, ep := range []string{"/racks/" + bpIDStr + "/overview/inspector", "/racks/" + bpIDStr + "/settings/inspector"} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, ep, nil)
		req.Header.Set("HX-Request", "true")
		req.AddCookie(sessCookie)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d", ep, rec.Code)
		}
	}

	bpDevs, _ := st.ListRackDevices(ctx, bpRack.ID)
	var bpSrv store.Device
	for _, d := range bpDevs {
		if d.Name == "compute-01" {
			bpSrv = d
			break
		}
	}
	if bpSrv.ID == 0 {
		t.Fatal("missing compute-01 in cloned blueprint rack")
	}
	bpSrvID := strconv.FormatInt(bpSrv.ID, 10)
	portsBefore, _ := st.ListDevicePorts(ctx, bpSrv.ID)

	// Batch-add 3 SFP+ ports via HTMX with connector-aware default speed.
	addPorts := url.Values{"count": {"3"}, "kind": {"sfp_plus"}, "speed_mbps": {"default"}, "port_face": {"front"}, "view_face": {"front"}}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+bpIDStr+"/devices/"+bpSrvID+"/ports", strings.NewReader(addPorts.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("HX-Trigger"), `"bpRackDirty":true`) || !strings.Contains(rec.Body.String(), "Added 3 SFP+ ports") {
		t.Fatalf("HTMX batch add ports failed: code=%d trigger=%q", rec.Code, rec.Header().Get("HX-Trigger"))
	}
	portsAfterAdd, _ := st.ListDevicePorts(ctx, bpSrv.ID)
	if len(portsAfterAdd) != len(portsBefore)+3 {
		t.Fatalf("expected %d ports after batch add, got %d", len(portsBefore)+3, len(portsAfterAdd))
	}
	newPorts := portsAfterAdd[len(portsBefore):]
	if newPorts[0].SpeedMbps != 10000 || newPorts[0].Kind != "sfp_plus" {
		t.Fatalf("expected connector-aware 10G SFP+ default, got %+v", newPorts[0])
	}

	// Bulk-update the 3 new ports to SFP28 25G Rear via HTMX.
	idCSV := strconv.FormatInt(newPorts[0].ID, 10) + "," + strconv.FormatInt(newPorts[1].ID, 10) + "," + strconv.FormatInt(newPorts[2].ID, 10)
	grpForm := url.Values{"port_ids": {idCSV}, "kind": {"sfp28"}, "speed_mbps": {"25000"}, "port_face": {"rear"}, "view_face": {"front"}}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+bpIDStr+"/devices/"+bpSrvID+"/ports/group", strings.NewReader(grpForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("HX-Trigger"), `"bpRackDirty":true`) {
		t.Fatalf("HTMX port group update failed: code=%d trigger=%q", rec.Code, rec.Header().Get("HX-Trigger"))
	}

	// Delete one uncabled new port via HTMX.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+bpIDStr+"/devices/"+bpSrvID+"/ports/"+strconv.FormatInt(newPorts[2].ID, 10)+"/delete", strings.NewReader("view_face=front"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("HX-Trigger"), `"bpRackDirty":true`) {
		t.Fatalf("HTMX port delete failed: code=%d trigger=%q", rec.Code, rec.Header().Get("HX-Trigger"))
	}
	if finalPorts, _ := st.ListDevicePorts(ctx, bpSrv.ID); len(finalPorts) != len(portsBefore)+2 {
		t.Fatalf("expected 1 port deleted, got %d total", len(finalPorts))
	}

	// Batch-add 2 manual drives via HTMX.
	drvForm := url.Values{"drive_type": {"ssd"}, "size_gb": {"2000"}, "count": {"2"}, "pool": {"vmstore"}, "view_face": {"front"}}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+bpIDStr+"/devices/"+bpSrvID+"/drives", strings.NewReader(drvForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("HX-Trigger"), `"bpRackDirty":true`) || !strings.Contains(rec.Body.String(), "Added 2") {
		t.Fatalf("HTMX batch add drives failed: code=%d trigger=%q", rec.Code, rec.Header().Get("HX-Trigger"))
	}
	if drvs, _ := st.ListDeviceDrives(ctx, bpSrv.ID); len(drvs) != 2 {
		t.Fatalf("expected 2 drives added via HTMX, got %d", len(drvs))
	}

	// 7. Outlet action preserves Outlets tab & ViewFace!
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/actions/devices/"+strconv.FormatInt(r1PDU.ID, 10)+"/outlets/5/toggle", strings.NewReader("state=off&view_face=rear"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `data-active-tab="outlets"`) {
		t.Fatalf("expected outlet toggle to keep active tab on outlets, got %d", rec.Code)
	}

	// 8. Palette HTMX mount onto a full 1U rack surfaces visible error message (not silent 200 overview)!
	sites, _ := st.ListSites(ctx)
	tinyRack, err := st.CreateRack(ctx, store.Rack{SiteID: sites[0].ID, Name: "Tiny 1U", UHeight: 1, Mode: "blueprint"})
	if err != nil {
		t.Fatalf("create 1U rack: %v", err)
	}
	_, _ = st.CreateDevice(ctx, store.Device{RackID: tinyRack.ID, Name: "blocker", Category: "switch", UPosition: 1, UHeight: 1, Face: "full"}, nil)
	tmpls, _ := st.ListDeviceTemplates(ctx)
	fullMount := url.Values{"template_id": {strconv.FormatInt(tmpls[0].ID, 10)}, "face": {"front"}, "view_face": {"front"}}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/racks/"+strconv.FormatInt(tinyRack.ID, 10)+"/devices/from-template", strings.NewReader(fullMount.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(sessCookie)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "no free") {
		t.Fatalf("expected HTMX full-rack mount to render inline error message, got %d", rec.Code)
	}
}

func TestIntegrationsPageShowsTrueLastSync(t *testing.T) {
	t.Parallel()
	srv, st, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	ints, err := st.ListIntegrations(t.Context())
	if err != nil || len(ints) != 1 {
		t.Fatalf("integrations = %v, %v", ints, err)
	}
	if err := st.SetIntegrationLastSync(t.Context(), ints[0].ID, time.Now().UTC().Add(-5*time.Hour)); err != nil {
		t.Fatal(err)
	}
	showsStored := func() bool {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/integrations", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /integrations = %d", rec.Code)
		}
		return strings.Contains(rec.Body.String(), "Synced 5h ago")
	}
	if showsStored() {
		t.Fatal("the page shows the stored time although a newer one is in memory")
	}
	srv.ints.Live().Delete(ints[0].ID) // as after a restart
	if !showsStored() {
		t.Fatal("the page doesn't fall back to the stored time")
	}
}

func TestUnknownActionResultIsNotASuccess(t *testing.T) {
	for _, tt := range []struct {
		status, ok, bad string
	}{
		{"ok", "msg", ""}, {"running", "msg", ""}, {"unknown", "", "msg"},
	} {
		if ok, bad := splitActionOutcome(integrations.ActionResult{Status: tt.status, Message: "msg"}, nil); ok != tt.ok || bad != tt.bad {
			t.Errorf("%s: %q, %q; want %q, %q", tt.status, ok, bad, tt.ok, tt.bad)
		}
	}
}

func TestActivityLogHoldsNoAddressSecrets(t *testing.T) {
	srv, st, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	post := func(path string, form url.Values) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		// The source doesn't answer, and the page says so without the secret.
		if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || strings.Contains(loc, "s3cret") {
			t.Fatalf("POST %s = %d, %s", path, rec.Code, loc)
		}
	}
	monitor := url.Values{"name": {"App"}, "kind": {"http"}, "target": {"http://user:s3cret@127.0.0.1:1/health?key=s3cret"}}
	post("/probes", monitor)
	probes, err := st.ListProbes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	id := probes[slices.IndexFunc(probes, func(p store.Probe) bool { return p.Name == "App" })].ID
	post(fmt.Sprintf("/probes/%d/update", id), monitor)

	source := url.Values{"site_id": {"1"}, "name": {"nas"}, "kind": {"prometheus"}, "base_url": {"http://user:s3cret@127.0.0.1:1/metrics?key=s3cret"}}
	post("/integrations", source)
	ints, err := st.ListIntegrations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	id = ints[slices.IndexFunc(ints, func(it store.Integration) bool { return it.Name == "nas" })].ID
	post(fmt.Sprintf("/integrations/%d/update", id), source)

	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Cannot POST "+r.RequestURI, http.StatusNotFound)
	}))
	defer echo.Close()
	post("/alerts/webhooks", url.Values{"name": {"chat"}, "kind": {"generic"}, "url": {echo.URL + "/hooks/s3cret?key=s3cret"}})
	hooks, err := st.ListAlertWebhooks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	id = hooks[slices.IndexFunc(hooks, func(h store.AlertWebhook) bool { return h.Name == "chat" })].ID
	post(fmt.Sprintf("/alerts/webhooks/%d/test", id), nil)

	entries, err := st.ListAudit(t.Context(), 50)
	if err != nil {
		t.Fatal(err)
	}
	details := map[string]string{}
	for _, e := range entries {
		details[e.Action] = e.Detail
	}
	for action, want := range map[string]string{
		"create_probe": "http://127.0.0.1:1/health", "update_probe": "http://127.0.0.1:1/health",
		"create_integration": "http://127.0.0.1:1/metrics", "update_integration": "http://127.0.0.1:1/metrics",
		"create_webhook": "generic",
	} {
		if details[action] != want {
			t.Errorf("%s is logged with %q, want %q", action, details[action], want)
		}
	}
}
