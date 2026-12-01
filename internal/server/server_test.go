package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/monitor"
	"github.com/grunclepug/backplane/internal/store"
)

func newTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "srv.db"))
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
		DBPath:           ":memory:",
		SessionTTL:       24 * time.Hour,
		PollInterval:     15 * time.Second,
		ProbeInterval:    30 * time.Second,
		ProbeTimeout:     2 * time.Second,
		HistoryRetention: 24 * time.Hour,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	broker := events.NewBroker()
	intMgr := integrations.NewManager(st, broker, logger, cfg.PollInterval)
	intMgr.SyncAll(ctx, true)
	mon := monitor.NewRunner(st, broker, logger, cfg.HistoryRetention)
	return New(cfg, st, intMgr, mon, broker, logger, "test"), st
}

func TestAuthAndPublicKioskIsolation(t *testing.T) {
	srv, st := newTestServer(t)

	// 1. Before any user exists, /racks redirects to /setup.
	req := httptest.NewRequest(http.MethodGet, "/racks", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/setup" {
		t.Fatalf("expected redirect to /setup, got %d %s", rec.Code, rec.Header().Get("Location"))
	}

	// 2. Public kiosk dashboard works WITHOUT credentials even before login!
	req = httptest.NewRequest(http.MethodGet, "/d/rack-monitor", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for public kiosk /d/rack-monitor, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "KIOSK · READ-ONLY") || strings.Contains(body, "Power Cycle PoE") {
		t.Fatalf("kiosk response should be read-only without action buttons")
	}

	// 3. Complete initial setup.
	form := url.Values{
		"username":         {"admin"},
		"password":         {"secret1234"},
		"confirm_password": {"secret1234"},
	}
	req = httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/racks" {
		t.Fatalf("setup failed: %d %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != sessionCookieName || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %+v", cookies)
	}
	sessCookie := cookies[0]

	// 4. Authenticated /racks returns 200.
	req = httptest.NewRequest(http.MethodGet, "/racks", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Core Rack 01") {
		t.Fatalf("expected Core Rack 01 on /racks, got %d", rec.Code)
	}

	// 5. Private dashboard is hidden from public /d/{slug}; token-gated dashboard enforces ?token=.
	priv, err := st.CreateDashboard(context.Background(), store.Dashboard{Name: "Priv", Slug: "priv", IsPublic: false})
	if err != nil {
		t.Fatalf("create priv dash: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/d/"+priv.Slug, nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("private dashboard should return 404 on /d/, got %d", rec.Code)
	}

	tokDash, err := st.CreateDashboard(context.Background(), store.Dashboard{
		Name: "Wall", Slug: "wall", IsPublic: true, AccessToken: "kiosk-secret",
	})
	if err != nil {
		t.Fatalf("create tok dash: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/d/"+tokDash.Slug, nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("token dashboard without token should return 404, got %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/d/"+tokDash.Slug+"?token=kiosk-secret", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("token dashboard with valid token should return 200, got %d", rec.Code)
	}

	// 6. Cross-origin POST is rejected by CrossOriginProtection.
	req = httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.AddCookie(sessCookie)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-site POST, got %d", rec.Code)
	}

	// 7. Audited live control action works and records to audit_log.
	devs, _ := st.ListAllDevices(context.Background())
	var swID int64
	for _, d := range devs {
		if d.ExternalID == "demo-sw-24" {
			swID = d.ID
			break
		}
	}
	req = httptest.NewRequest(http.MethodPost, "/actions/devices/"+strconv.FormatInt(swID, 10)+"/ports/1/power-cycle", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Simulated PoE power cycle") {
		t.Fatalf("expected PoE power cycle confirmation, got %d: %s", rec.Code, rec.Body.String())
	}

	entries, _ := st.ListAudit(context.Background(), 20)
	foundAudit := false
	for _, e := range entries {
		if e.Action == "power_cycle_port" && e.Actor == "admin" && e.Status == "ok" {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("expected power_cycle_port audit entry, got %+v", entries)
	}

	// 8. Logout invalidates the session immediately.
	req = httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected redirect on logout, got %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/racks", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("expected revoked session to redirect to /login, got %d", rec.Code)
	}
}
