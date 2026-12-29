package integrations

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// fakePihole answers like the API of Pi-hole 6. It has room for one session at a time.
type fakePihole struct {
	*httptest.Server
	mu       sync.Mutex
	password string // empty lets everyone in
	totp     bool   // password is the owner's own one, with 2FA
	refuses  bool   // it has no password and doesn't know the name it was asked by
	dns      string // the JSON of config.dns
	leases   string // the JSON of leases; empty makes the request fail
	session  string
	logins   int
	onLogin  func()
	other    []string // requests that only a client with write access would send
}

func newFakePihole(t *testing.T) *fakePihole {
	t.Helper()
	f := &fakePihole{
		password: "app-password",
		dns:      `{"hosts":["192.0.2.10 nas.lan nas"],"cnameRecords":["files.lan,nas.lan"],"domain":{"name":"lan","local":true}}`,
		leases:   `[{"expires":0,"name":"laptop","hwaddr":"02:00:5E:00:00:21","ip":"192.0.2.21","clientid":"*"}]`,
	}
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Close)
	return f
}

func (f *fakePihole) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	answer := func(status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}
	in := f.password == "" || f.session != "" && r.Header.Get("X-FTL-SID") == f.session
	switch r.Method + " " + r.URL.Path {
	case "POST /api/auth":
		f.logins++
		if f.onLogin != nil {
			f.onLogin()
			time.Sleep(50 * time.Millisecond) // for the client to notice
		}
		var body struct{ Password string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case f.password == "":
			answer(200, `{"session":{"valid":true,"totp":false,"sid":null,"validity":-1,"message":"no password set"}}`)
		case body.Password != f.password:
			answer(401, fmt.Sprintf(`{"session":{"valid":false,"totp":%t,"sid":null,"validity":-1,"message":"password incorrect"}}`, f.totp))
		case f.totp:
			answer(400, `{"error":{"key":"bad_request","message":"No 2FA token found in JSON payload","hint":null}}`)
		case f.session != "":
			answer(429, `{"error":{"key":"api_seats_exceeded","message":"API seats exceeded","hint":"increase webserver.api.max_sessions"}}`)
		default:
			f.session = fmt.Sprintf("sid-%d", f.logins)
			answer(200, `{"session":{"valid":true,"totp":false,"sid":"`+f.session+`","validity":1800,"message":"app-password correct"}}`)
		}
	case "GET /api/auth":
		if !in {
			answer(401, `{"session":{"valid":false,"totp":false,"sid":null,"validity":-1,"message":"no SID provided"}}`)
			return
		}
		answer(200, `{"session":{"valid":true,"totp":false,"sid":null,"validity":-1}}`)
	case "DELETE /api/auth":
		if in {
			f.session = ""
		}
		w.WriteHeader(http.StatusNoContent)
	case "GET /api/config/dns", "GET /api/dhcp/leases":
		switch {
		case f.refuses:
			answer(401, `{"error":{"key":"unauthorized","message":"Unauthorized","hint":"No password is set, so Pi-hole accepts requests for its own names only"}}`)
		case !in:
			answer(401, `{"error":{"key":"unauthorized","message":"Unauthorized","hint":null}}`)
		case strings.HasSuffix(r.URL.Path, "dns"):
			answer(200, `{"config":{"dns":`+f.dns+`},"took":0.003}`)
		case f.leases == "":
			answer(500, `{"error":{"key":"internal_error","message":"can't read the leases","hint":null}}`)
		default:
			answer(200, `{"leases":`+f.leases+`,"took":0.003}`)
		}
	default:
		f.other = append(f.other, r.Method+" "+r.URL.Path)
		answer(404, `{"error":{"key":"not_found","message":"Not found","hint":null}}`)
	}
}

func (f *fakePihole) integration() store.Integration {
	return store.Integration{ID: 7, SiteID: 1, Name: "DNS", Kind: "pihole", BaseURL: f.URL, APIKey: "app-password"}
}

func TestPiholePoll(t *testing.T) {
	f := newFakePihole(t)
	f.dns = `{
		"hosts":["192.0.2.10 NAS.lan nas  # storage"," 2001:DB8::10\tnas.lan","not-an-address x","192.0.2.11"],
		"cnameRecords":["files.lan, photos.lan , nas.lan,3600","www.example.com,example.com.","broken"],
		"domain":{"name":"lan","local":true}}`
	f.leases = `[
		{"expires":4102444800,"name":"Laptop","hwaddr":"02:00:5E:00:00:21","ip":"192.0.2.21","clientid":"*"},
		{"expires":0,"name":"*","hwaddr":"02:00:5e:00:00:22","ip":"192.0.2.22","clientid":"*"},
		{"expires":0,"name":"v6","hwaddr":"1577058304","ip":"2001:db8::21","clientid":"00:01"},
		{"expires":1675671991,"name":"gone","hwaddr":"02:00:5e:00:00:23","ip":"192.0.2.23","clientid":"*"},
		{"expires":0,"name":"broken","hwaddr":"","ip":"","clientid":""}]`

	snap, err := (&PiholeProvider{}).Poll(t.Context(), f.Client(), f.integration(), nil)
	if err != nil || len(snap.PartialErrors) > 0 {
		t.Fatalf("poll: %v, %v", err, snap.PartialErrors)
	}
	wantRecords := []store.LiveDNSRecord{
		{Name: "nas.lan", Type: "A", Value: "192.0.2.10", Domain: "lan"},
		{Name: "nas", Type: "A", Value: "192.0.2.10", Domain: "lan"},
		{Name: "nas.lan", Type: "AAAA", Value: "2001:db8::10", Domain: "lan"},
		{Name: "files.lan", Type: "CNAME", Value: "nas.lan", Domain: "lan"},
		{Name: "photos.lan", Type: "CNAME", Value: "nas.lan", Domain: "lan"},
		{Name: "www.example.com", Type: "CNAME", Value: "example.com", Domain: "lan"},
	}
	if !slices.Equal(snap.DNSRecords, wantRecords) {
		t.Errorf("records = %+v\nwant %+v", snap.DNSRecords, wantRecords)
	}
	wantLeases := []store.LiveLease{
		{IP: "192.0.2.21", MAC: "02:00:5e:00:00:21", Hostname: "laptop", Expires: time.Unix(4102444800, 0)},
		{IP: "192.0.2.22", MAC: "02:00:5e:00:00:22"},
		{IP: "2001:db8::21", Hostname: "v6"},
	}
	if !slices.Equal(snap.Leases, wantLeases) {
		t.Errorf("leases = %+v\nwant %+v", snap.Leases, wantLeases)
	}
	if len(f.other) > 0 {
		t.Errorf("unexpected requests: %v", f.other)
	}
}

// The first releases of Pi-hole 6 give the domain as text.
func TestPiholeDomainAsText(t *testing.T) {
	f := newFakePihole(t)
	f.dns = `{"hosts":["192.0.2.10 nas"],"cnameRecords":[],"domain":"home.arpa"}`
	snap, err := (&PiholeProvider{}).Poll(t.Context(), f.Client(), f.integration(), nil)
	if err != nil || len(snap.DNSRecords) != 1 || snap.DNSRecords[0].Domain != "home.arpa" {
		t.Fatalf("records = %+v, %v", snap.DNSRecords, err)
	}
}

func TestPiholeSessionIsReused(t *testing.T) {
	f := newFakePihole(t)
	p, it := &PiholeProvider{}, f.integration()
	poll := func() error {
		snap, err := p.Poll(t.Context(), f.Client(), it, nil)
		if err == nil && len(snap.PartialErrors) > 0 {
			err = fmt.Errorf("partial: %v", snap.PartialErrors)
		}
		return err
	}
	for range 3 {
		if err := poll(); err != nil {
			t.Fatal(err)
		}
	}
	if f.logins != 1 {
		t.Fatalf("three polls logged in %d times", f.logins)
	}

	f.session = "" // it expired
	if err := poll(); err != nil {
		t.Fatalf("poll after the session expired: %v", err)
	}
	if f.logins != 2 {
		t.Fatalf("logins after the session expired = %d", f.logins)
	}

	f.password, f.session = "new-password", ""
	if err := poll(); err == nil || !strings.Contains(err.Error(), "password incorrect") {
		t.Fatalf("poll with an old password: %v", err)
	}
	it.APIKey = "new-password"
	if err := poll(); err != nil {
		t.Fatalf("poll with the new password: %v", err)
	}
}

// The owner can set a password later than it was entered here.
func TestPiholeGetsItsPasswordLater(t *testing.T) {
	f := newFakePihole(t)
	p, it := &PiholeProvider{}, f.integration()
	f.password = ""
	for _, f.password = range []string{"", "app-password"} {
		if _, err := p.Poll(t.Context(), f.Client(), it, nil); err != nil {
			t.Errorf("password %q on the Pi-hole: %v", f.password, err)
		}
	}
}

// The Pi-hole finishes a login that nobody waits for, so its session has to be known.
func TestPiholeLoginIsNotCutShort(t *testing.T) {
	f := newFakePihole(t)
	p := &PiholeProvider{}
	ctx, cancel := context.WithCancel(t.Context())
	f.onLogin = cancel
	if _, err := p.Poll(ctx, f.Client(), f.integration(), nil); err == nil {
		t.Error("the poll went on after it was cancelled")
	}
	if f.session == "" {
		t.Fatal("no session")
	}
	p.Logout(ctx, f.Client())
	if f.session != "" {
		t.Error("the session was left behind")
	}
}

func TestPiholeErrors(t *testing.T) {
	tests := []struct {
		name   string
		change func(f *fakePihole, it *store.Integration)
		want   string // empty for success
	}{
		{"no password on either side", func(f *fakePihole, it *store.Integration) { f.password, it.APIKey = "", "" }, ""},
		{"password that Pi-hole doesn't have", func(f *fakePihole, it *store.Integration) { f.password = "" }, ""},
		{"address of the web interface", func(f *fakePihole, it *store.Integration) { it.BaseURL += "/admin/" }, ""},
		{"address of the page with the app password", func(f *fakePihole, it *store.Integration) { it.BaseURL += "/admin/settings/api" }, ""},
		{"missing password", func(f *fakePihole, it *store.Integration) { it.APIKey = "" }, "add an app password"},
		{"wrong password", func(f *fakePihole, it *store.Integration) { it.APIKey = "wrong-secret" }, "password incorrect"},
		{"wrong password with 2FA", func(f *fakePihole, it *store.Integration) { f.totp, it.APIKey = true, "wrong-secret" }, "needs an app password here"},
		{"name that a Pi-hole without a password doesn't know", func(f *fakePihole, it *store.Integration) { f.refuses, it.APIKey = true, "" }, "accepts requests for its own names only"},
		{"own password with 2FA", func(f *fakePihole, it *store.Integration) { f.totp = true }, "use an app password"},
		{"no free session", func(f *fakePihole, it *store.Integration) { f.session = "taken" }, "increase webserver.api.max_sessions"},
		{"another kind of server", func(f *fakePihole, it *store.Integration) { it.BaseURL += "/elsewhere" }, "/elsewhere/api/auth returned 404"},
		{"answer without settings", func(f *fakePihole, it *store.Integration) { f.dns = "null" }, "Pi-hole 6 or newer is needed"},
		{"address with another scheme", func(f *fakePihole, it *store.Integration) { it.BaseURL = "ftp://user:wrong-secret@192.0.2.53" }, "only https:// and http:// work"},
		{"broken address", func(f *fakePihole, it *store.Integration) { it.BaseURL = "http://user:wrong-secret@192.0.2.53:x" }, "isn't a valid URL"},
		{"nobody there", func(f *fakePihole, it *store.Integration) { f.Close() }, "connection refused"},
		{"no address", func(f *fakePihole, it *store.Integration) { it.BaseURL = " " }, "address of the Pi-hole is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakePihole(t)
			it := f.integration()
			tt.change(f, &it)
			_, err := (&PiholeProvider{}).Poll(t.Context(), f.Client(), it, nil)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want one with %q", err, tt.want)
			}
			for _, secret := range []string{"app-password", "wrong-secret"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("the error gives away a password: %v", err)
				}
			}
		})
	}
}

// Pi-hole can send visitors from http to https like this. The password must not go over http then.
func TestPiholeRedirectedLogin(t *testing.T) {
	f := newFakePihole(t)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); len(body) > 0 {
			t.Errorf("sent over http: %s", body)
		}
		http.Redirect(w, r, f.URL+"/pihole"+r.URL.Path, http.StatusPermanentRedirect)
	}))
	defer redirect.Close()
	it := f.integration()
	it.BaseURL = redirect.URL
	_, err := (&PiholeProvider{}).Poll(t.Context(), newHTTPClient(false, time.Second), it, nil)
	if err == nil || !strings.Contains(err.Error(), "leads to "+f.URL+"/pihole, so") || f.logins != 0 {
		t.Fatalf("error = %v after %d logins", err, f.logins)
	}
}

// Every Pi-hole calls itself pi.hole, so with two of them that name can lead to the other one.
func TestPiholeRedirectToItsOwnName(t *testing.T) {
	for to, want := range map[string]string{
		"https://pi.hole": "https://127.0.0.1", "https://pi.hole:8443": "https://127.0.0.1:8443", "https://dns.example.com": "https://dns.example.com",
	} {
		redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, to+r.URL.Path, http.StatusPermanentRedirect)
		}))
		defer redirect.Close()
		_, err := (&PiholeProvider{}).Poll(t.Context(), redirect.Client(), store.Integration{BaseURL: redirect.URL, APIKey: "x"}, nil)
		if err == nil || !strings.Contains(err.Error(), "leads to "+want+", so") {
			t.Errorf("redirected to %s: %v, want %s", to, err, want)
		}
	}
}

func TestPiholeWithoutLeasesIsPartial(t *testing.T) {
	f := newFakePihole(t)
	f.leases = ""
	before := []store.LiveLease{{IP: "192.0.2.21"}}
	snap, err := (&PiholeProvider{}).Poll(t.Context(), f.Client(), f.integration(), &IntegrationSnapshot{Leases: before})
	if err != nil || len(snap.DNSRecords) != 3 {
		t.Fatalf("records = %+v, %v", snap.DNSRecords, err)
	}
	if len(snap.PartialErrors) != 1 || !strings.Contains(snap.PartialErrors[0], "can't read the leases") {
		t.Errorf("partial errors = %v", snap.PartialErrors)
	}
	if !slices.Equal(snap.Leases, before) {
		t.Errorf("leases = %+v, want the ones from before", snap.Leases)
	}
}

func TestPiholeErrorText(t *testing.T) {
	for _, tt := range []struct {
		status    int
		raw, want string
	}{
		{502, "<html>", "/api/auth returned 502: Bad Gateway"},
		{404, "<html>", "/api/auth isn't there: Pi-hole 6 or newer is needed"},
		{500, `{"error":{"message":"` + strings.Repeat("x", 5000) + `"}}`, "/api/auth returned 500: " + strings.Repeat("x", 200) + "…"},
	} {
		if got := piholeError("/api/auth", tt.status, []byte(tt.raw)).Error(); got != tt.want {
			t.Errorf("%d: %q, want %q", tt.status, got, tt.want)
		}
	}
}

// Pi-hole has room for few sessions, so a test gives its own back, also when it was cut short.
func TestPiholeTestConnectionLogsOut(t *testing.T) {
	f := newFakePihole(t)
	m := NewManager(nil, nil, nil, nil, 0)
	for range 2 {
		if _, err := m.TestConnection(t.Context(), f.integration()); err != nil {
			t.Fatal(err)
		}
	}
	if f.session != "" || f.logins != 2 {
		t.Fatalf("session %q left behind after %d logins", f.session, f.logins)
	}

	p, it := &PiholeProvider{}, f.integration()
	ctx, cancel := context.WithCancel(t.Context())
	if _, err := p.Poll(ctx, f.Client(), it, nil); err != nil {
		t.Fatal(err)
	}
	cancel()
	p.Logout(ctx, f.Client())
	if f.session != "" {
		t.Fatal("no logout after the caller was gone")
	}
}

// A worker gives its session back when it stops: after a change, when the integration is switched
// off, and when backplane ends.
func TestPiholeWorkerLogsOut(t *testing.T) {
	f := newFakePihole(t)
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "backplane.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	site, err := st.CreateSite(t.Context(), "Home", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	it := f.integration()
	it.SiteID, it.Enabled, it.PollIntervalSec = site.ID, true, 3600
	if it, err = st.CreateIntegration(t.Context(), it); err != nil {
		t.Fatal(err)
	}
	loggedIn := func(want bool) {
		t.Helper()
		for range 500 {
			f.mu.Lock()
			got := f.session != ""
			f.mu.Unlock()
			if got == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("logged in = %v, want %v", !want, want)
	}

	m := NewManager(st, nil, nil, slog.New(slog.DiscardHandler), 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); m.Start(ctx) }()
	loggedIn(true)
	// A sync by hand has a session of its own, and here there is only room for that of the worker.
	if err := m.SyncOne(t.Context(), it); err == nil || !strings.Contains(err.Error(), "seats exceeded") {
		t.Errorf("a sync next to the worker: %v", err)
	}

	it.Enabled = false
	if err := st.UpdateIntegration(t.Context(), it); err != nil {
		t.Fatal(err)
	}
	m.ReloadIntegration(t.Context(), it.ID)
	loggedIn(false)
	if names, leases := m.Live().LocalNames(site.ID), m.Live().ListLeases(site.ID); len(names) > 0 || len(leases) > 0 {
		t.Errorf("a switched off Pi-hole still has %v and %v", names, leases)
	}

	it.Enabled = true
	if err := st.UpdateIntegration(t.Context(), it); err != nil {
		t.Fatal(err)
	}
	m.ReloadIntegration(t.Context(), it.ID)
	loggedIn(true)
	cancel()
	<-done
	if f.session != "" {
		t.Error("backplane ended without logging out")
	}

	// Without a worker, a single sync has its own session.
	if err := m.SyncOne(t.Context(), it); err != nil || f.session != "" {
		t.Errorf("a single sync: %v, session %q", err, f.session)
	}
	if n := len(m.providers["pihole"].(*PiholeProvider).sessions); n > 0 {
		t.Errorf("%d sessions are still kept", n)
	}
}

func TestPiholeIsReadOnly(t *testing.T) {
	f := newFakePihole(t)
	res, err := (&PiholeProvider{}).ExecuteAction(t.Context(), f.Client(), f.integration(), ActionRequest{Action: "add_record"})
	if err == nil || res.Status != "error" || f.logins != 0 || len(f.other) > 0 {
		t.Fatalf("action = %+v, %v; requests %v", res, err, f.other)
	}
}
