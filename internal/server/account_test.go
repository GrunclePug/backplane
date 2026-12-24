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
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func TestNewRecoveryCodesPage(t *testing.T) {
	srv, st, _ := newConfiguredTestServer(t, config.Config{}, nil)
	ctx := t.Context()
	u, err := st.CreateInitialUser(ctx, "admin", "password123")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	secret, err := st.StartTOTPEnrollment(ctx, u.ID, "password123", tok, "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	code := func(offset time.Duration) string {
		c, err := store.TOTPCode(secret, time.Now().UTC().Add(offset))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	tok, old, err := st.ConfirmTOTPEnrollment(ctx, u.ID, tok, code(-30*time.Second), time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/account/2fa/recovery", strings.NewReader(url.Values{"code": {code(0)}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || findCookie(rec.Result().Cookies(), sessionCookieName) == nil {
		t.Fatalf("new codes = %d, cache %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	for _, want := range []string{"data-recovery-codes", "You have 8 recovery codes left", "This device"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page doesn't say %q", want)
		}
	}
	if strings.Contains(body, old[0]) {
		t.Error("the page shows an old code")
	}
}

// What is shown only once must not get lost with the rest of the page, which then shows no settings
// rather than wrong ones.
func TestAccountPageShowsCodesWithoutSettings(t *testing.T) {
	srv, _, _ := newConfiguredTestServer(t, config.Config{}, nil)
	req := httptest.NewRequest(http.MethodPost, "/account/2fa/recovery", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxSessionKey, store.Session{UserID: 99, Username: "admin"}))
	rec := httptest.NewRecorder()
	srv.renderAccount(rec, req, "", "Saved", func(d *views.AccountViewData) { d.FreshRecoveryCodes = []string{"abcd-efgh"} })
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "abcd-efgh") || !strings.Contains(body, "could not be loaded") || strings.Contains(body, "idle_lock_minutes") {
		t.Errorf("page without settings = %d: %s", rec.Code, body)
	}
	rec = httptest.NewRecorder()
	srv.renderAccount(rec, req, "", "", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("a page with nothing to show = %d", rec.Code)
	}
}
