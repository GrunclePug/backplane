package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/store"
)

// With 2FA required, a stolen session must not be able to take the database, which holds
// the 2FA secret, or to give itself more remote access.
func TestSensitiveActionsNeed2FACode(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, nil)
	u, err := st.CreateInitialUser(ctx, "admin", "password123")
	if err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	post := func(path string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if c := findCookie(rec.Result().Cookies(), sessionCookieName); c != nil {
			cookie = c
		}
		return rec
	}
	post("/login", url.Values{"username": {"admin"}, "password": {"password123"}})
	post("/account/2fa/start", url.Values{"current_password": {"password123"}})
	secret, err := st.GetPendingTOTPEnrollment(ctx, u.ID, cookie.Value)
	if err != nil {
		t.Fatal(err)
	}
	// Codes are single use, so every step takes the next one from the accepted window.
	step := -30 * time.Second
	code := func() string {
		t.Helper()
		c, err := store.TOTPCode(secret, time.Now().UTC().Add(step))
		if err != nil {
			t.Fatal(err)
		}
		step += 30 * time.Second
		return c
	}
	post("/account/2fa/confirm", url.Values{"code": {code()}})
	if err := st.UpdateAuthPolicies(ctx, u.ID, store.AuthPolicyUpdate{TOTPOnLogin: true, TOTPOnUnlock: true, TOTPOnFleet: true, TOTPOnSensitive: true, IdleLockMinutes: 15}, ""); err != nil {
		t.Fatal(err)
	}

	if rec := post("/backups/snapshots", nil); !strings.Contains(rec.Header().Get("Location"), "ok=") {
		t.Fatalf("create snapshot: %s", rec.Header().Get("Location"))
	}
	snaps, err := store.ListSnapshots(srv.cfg.ResolvedBackupDir())
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots = %v, %v", snaps, err)
	}
	for _, path := range []string{"/backups/sqlite", "/backups/snapshots/" + snaps[0].Name + "/download"} {
		for _, form := range []url.Values{nil, {"totp_code": {"000000"}}} {
			if rec := post(path, form); rec.Code != http.StatusSeeOther || strings.Contains(rec.Body.String(), "SQLite format 3") {
				t.Fatalf("POST %s with %v = %d, want a refusal", path, form, rec.Code)
			}
		}
	}
	if rec := post("/backups/sqlite", url.Values{"totp_code": {code()}}); rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "SQLite format 3") {
		t.Fatalf("download with a valid code = %d", rec.Code)
	}

	host := func(extra url.Values) url.Values {
		f := url.Values{"name": {"node"}, "address": {"node.example.invalid"}, "ssh_user": {"ops"}, "enabled": {"1"}}
		for k, v := range extra {
			f[k] = v
		}
		return f
	}
	hosts := func() []store.ManagedHost {
		t.Helper()
		hs, err := st.ListManagedHosts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return hs
	}
	post("/fleet/hosts", host(url.Values{"allow_remote_apply": {"1"}}))
	if n := len(hosts()); n != 0 {
		t.Fatalf("a host with remote apply was added without a code (%d hosts)", n)
	}
	post("/fleet/hosts", host(nil)) // read-only needs no code
	if hs := hosts(); len(hs) != 1 || hs[0].AllowRemoteApply {
		t.Fatalf("read-only host: %+v", hs)
	}
	update := fmt.Sprintf("/fleet/hosts/%d/update", hosts()[0].ID)
	grant := url.Values{"allow_remote_apply": {"1"}, "allow_auto_approve_clean_aur": {"1"}}
	post(update, host(grant))
	if h := hosts()[0]; h.AllowRemoteApply || h.AllowAutoApproveCleanAUR {
		t.Fatalf("remote access was widened without a code: %+v", h)
	}
	grant.Set("totp_code", code())
	post(update, host(grant))
	if h := hosts()[0]; !h.AllowRemoteApply || !h.AllowAutoApproveCleanAUR {
		t.Fatalf("a valid code was refused: %+v", h)
	}
	post(update, host(url.Values{"allow_remote_apply": {"1"}})) // narrowing needs no code
	if h := hosts()[0]; !h.AllowRemoteApply || h.AllowAutoApproveCleanAUR {
		t.Fatalf("turning a permission off: %+v", h)
	}
}

// Saving a device while its source has no data must not unlink it.
func TestDeviceSettingsKeepSilentSource(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, nil)
	u, err := st.CreateInitialUser(ctx, "admin", "password123")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	site, err := st.CreateSite(ctx, "Lab", "lab", "")
	if err != nil {
		t.Fatal(err)
	}
	it, err := st.CreateIntegration(ctx, store.Integration{SiteID: site.ID, Name: "h", Kind: "prometheus", BaseURL: "http://192.0.2.9:9100", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rack, err := st.CreateRack(ctx, store.Rack{SiteID: site.ID, Name: "R", UHeight: 24})
	if err != nil {
		t.Fatal(err)
	}
	dev, err := st.CreateDevice(ctx, store.Device{RackID: rack.ID, Name: "srv", Category: "server", UPosition: 5, UHeight: 1, Face: "front", IntegrationID: &it.ID, ExternalID: "host-a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/racks/%d/devices/%d/inspector?tab=settings", rack.ID, dev.ID), nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if want := fmt.Sprintf(`<option value="%d|host-a" selected>`, it.ID); !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("settings form doesn't keep the current source selected (want %s):\n%s", want, rec.Body.String())
	}
}

// After a switch is replaced or relinked, the address saved on the device is the old one's.
func TestControllerActionsUseTheLiveAddress(t *testing.T) {
	srv, st, _ := newTestServer(t)
	devices, err := st.ListAllDevices(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, dev := range devices {
		ld, ok := srv.liveDeviceForMounted(dev)
		if !ok || ld.MAC == "" {
			continue
		}
		dev.MAC = "02:00:00:00:00:01"
		if got := srv.actionMAC(dev); got != ld.MAC {
			t.Errorf("action on %s goes to %s, want the live address %s", dev.Name, got, ld.MAC)
		}
		dev.ExternalID = "gone"
		if got := srv.actionMAC(dev); got != dev.MAC {
			t.Errorf("without live data, action goes to %q, want the saved address", got)
		}
		return
	}
	t.Fatal("no linked live device in the demo data")
}
