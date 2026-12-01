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
	if !strings.Contains(body, "Read-only display") || strings.Contains(body, "Power Cycle PoE") {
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

	// 8. Split Front+Rear view, click-to-mount slot picker, widget reorder, and embedded font asset.
	racks, _ := st.ListRacks(context.Background())
	rkID := strconv.FormatInt(racks[0].ID, 10)
	req = httptest.NewRequest(http.MethodGet, "/racks/"+rkID+"?face=split", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Front elevation") || !strings.Contains(rec.Body.String(), "Rear elevation") {
		t.Fatalf("expected both front and rear elevations in split view, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "port_a_id") || strings.Contains(rec.Body.String(), "@templ.Raw") {
		t.Fatalf("expected serialized cable JSON in data-cables attribute")
	}

	req = httptest.NewRequest(http.MethodGet, "/racks/"+rkID+"/slot/18?face=front", nil)
	req.AddCookie(sessCookie)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Mount at U18") {
		t.Fatalf("expected slot picker for U18, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/assets/fonts/ibm-plex-sans-400.woff2", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() < 1000 {
		t.Fatalf("expected embedded IBM Plex font, got %d len=%d", rec.Code, rec.Body.Len())
	}

	dashes, _ := st.ListDashboards(context.Background())
	widgetsBefore, _ := st.ListDashboardWidgets(context.Background(), dashes[0].ID)
	if len(widgetsBefore) >= 2 {
		moveForm := url.Values{"dir": {"up"}}
		req = httptest.NewRequest(http.MethodPost, "/dashboards/"+strconv.FormatInt(dashes[0].ID, 10)+"/widgets/"+strconv.FormatInt(widgetsBefore[1].ID, 10)+"/move", strings.NewReader(moveForm.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(sessCookie)
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("widget move failed: %d", rec.Code)
		}
		widgetsAfter, _ := st.ListDashboardWidgets(context.Background(), dashes[0].ID)
		if widgetsAfter[0].ID != widgetsBefore[1].ID {
			t.Fatalf("expected widget %d moved to first slot, got %d", widgetsBefore[1].ID, widgetsAfter[0].ID)
		}
	}

	// 9. Logout invalidates the session immediately.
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
