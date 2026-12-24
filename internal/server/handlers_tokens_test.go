package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestAPITokenPage(t *testing.T) {
	e := newAPIEnv(t)
	raw, err := e.st.CreateSession(t.Context(), e.user.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	post := func(path string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: raw})
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	form := func(name, scope, days, credential string) url.Values {
		return url.Values{"name": {name}, "scope": {scope}, "days": {days}, "credential": {credential}}
	}
	for _, bad := range []url.Values{
		form("script", "read", "90", "wrong"), form("script", "read", "90", ""), form("script", "admin", "90", apiPassword),
		form("script", "read", "3650", apiPassword), form("script", "read", "0", apiPassword), form("a b", "read", "90", apiPassword),
	} {
		if rec := post("/account/tokens", bad); rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "?err=") {
			t.Errorf("%v = %d to %q", bad, rec.Code, rec.Header().Get("Location"))
		}
		e.srv.passwordLimiter.Reset(fmt.Sprintf("user:%d", e.user.ID))
	}
	if tokens, err := e.st.ListAPITokens(t.Context(), e.user.ID); err != nil || len(tokens) != 0 {
		t.Fatalf("refused forms left %v, %v", tokens, err)
	}

	rec := post("/account/tokens", form("script", "read", "90", apiPassword))
	m := regexp.MustCompile(`data-api-token>(bp_[0-9a-f]{64})<`).FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || m == nil {
		t.Fatalf("new token = %d, cache %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if code, _ := e.call(t, m[1], "GET", "/api/v1/racks"); code != http.StatusOK {
		t.Errorf("the new token = %d", code)
	}
	req := httptest.NewRequest(http.MethodGet, "/account", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: raw})
	page := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(page, req)
	if body := page.Body.String(); strings.Contains(body, "bp_") || !strings.Contains(body, "Last used today at") {
		t.Error("the page must list the token with its last use, without showing it again")
	}
	if rec := post("/account/tokens/revoke", url.Values{"id": {"1"}}); !strings.Contains(rec.Header().Get("Location"), "?ok=") {
		t.Errorf("revoke = %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	if code, _ := e.call(t, m[1], "GET", "/api/v1/racks"); code != http.StatusUnauthorized {
		t.Errorf("the revoked token = %d", code)
	}
	entries, err := e.st.ListAudit(t.Context(), 20)
	if err != nil {
		t.Fatal(err)
	}
	var log []string
	for _, a := range entries {
		if a.TargetType == "api_token" && a.Status == "ok" {
			log = append(log, a.Actor+" "+a.Action+" "+a.TargetName)
		}
		if strings.Contains(fmt.Sprint(a), m[1]) {
			t.Error("the audit log holds the token")
		}
	}
	if got := strings.Join(log, ", "); got != "admin revoke_api_token script, admin create_api_token script" {
		t.Errorf("audit log = %s", got)
	}

	// Like for the PIN, guessing the password here is limited. A name that is taken is no wrong guess.
	post("/account/tokens", form("script", "read", "90", apiPassword))
	for range 6 {
		if rec := post("/account/tokens", form("script", "read", "90", apiPassword)); !strings.Contains(rec.Header().Get("Location"), "already") {
			t.Errorf("a name that is taken = %d to %q", rec.Code, rec.Header().Get("Location"))
		}
	}
	for range 5 {
		post("/account/tokens", form("script", "read", "90", "wrong"))
	}
	if rec := post("/account/tokens", form("script", "read", "90", apiPassword)); rec.Code != http.StatusSeeOther || rec.Header().Get("Retry-After") == "" {
		t.Errorf("after five wrong passwords = %d", rec.Code)
	}
}
