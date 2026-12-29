package server

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/fleet"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

// homeEnv is a signed-in server with machines on record.
type homeEnv struct {
	t      *testing.T
	srv    *Server
	st     *store.Store
	userID int64
	cookie *http.Cookie
}

func newHomeEnv(t *testing.T, https bool, dialer bpssh.Dialer) *homeEnv {
	t.Helper()
	if dialer == nil {
		dialer = &stubTendDialer{}
	}
	return newHomeEnvWith(t, config.Config{SecureCookies: https}, dialer)
}

func newHomeEnvWith(t *testing.T, cfg config.Config, dialer bpssh.Dialer) *homeEnv {
	t.Helper()
	srv, st, _ := newConfiguredTestServer(t, cfg, dialer)
	u, err := st.CreateInitialUser(t.Context(), "admin", "secretpassword123")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateSession(t.Context(), u.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	return &homeEnv{t: t, srv: srv, st: st, userID: u.ID, cookie: &http.Cookie{Name: sessionCookieName, Value: tok}}
}

// add stores a machine with the snapshot of m.
func (e *homeEnv) add(m store.ManagedHostWithStatus) store.ManagedHost {
	e.t.Helper()
	h, err := e.st.CreateManagedHost(e.t.Context(), m.Host)
	if err != nil {
		e.t.Fatal(err)
	}
	s := *m.Snapshot
	s.HostID, s.CheckedAt = h.ID, time.Now().UTC()
	if err := e.st.UpsertManagedHostSnapshot(e.t.Context(), s, h.ConfigVersion); err != nil {
		e.t.Fatal(err)
	}
	if err := e.st.UpdateManagedHostTendSnapshot(e.t.Context(), h.ID, h.ConfigVersion, store.TendSnapshotUpdate{
		Version: s.TendVersion, TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", Proxmox: s.TendProxmox,
		SudoProbed: s.TendSudoProbed, SudoReady: s.TendSudoReady, PackagesCount: s.TendPackagesCount, TendJSON: s.TendJSON,
		DotDirtySet: true, DotDirty: s.DotDirty, DotDirtyFiles: s.DotDirtyFiles,
	}); err != nil {
		e.t.Fatal(err)
	}
	return h
}

func (e *homeEnv) do(method, path string, form url.Values, header ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, h := range header {
		req.Header.Set(h, "true")
	}
	if e.cookie != nil {
		req.AddCookie(e.cookie)
	}
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec
}

// post sends a form and returns what the page is told, as "ok: text" or "err: text".
func (e *homeEnv) post(path string, form url.Values) string {
	e.t.Helper()
	rec := e.do(http.MethodPost, path, form)
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != http.StatusSeeOther {
		return fmt.Sprintf("%d: %s", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	for _, level := range []string{"ok", "err"} {
		if msg := loc.Query().Get(level); msg != "" {
			return level + ": " + msg
		}
	}
	return "went to " + loc.String()
}

// enable2FA asks for a code before every change to a machine, and returns a source of fresh ones.
func (e *homeEnv) enable2FA() func() string {
	e.t.Helper()
	ctx := e.t.Context()
	secret, err := e.st.StartTOTPEnrollment(ctx, e.userID, "secretpassword123", e.cookie.Value, "127.0.0.1", "test")
	if err != nil {
		e.t.Fatal(err)
	}
	step := -30 * time.Second // codes are single use, so each call takes the next one in the accepted window
	code := func() string {
		c, err := store.TOTPCode(secret, time.Now().UTC().Add(step))
		if err != nil {
			e.t.Fatal(err)
		}
		step += 30 * time.Second
		return c
	}
	raw, _, err := e.st.ConfirmTOTPEnrollment(ctx, e.userID, e.cookie.Value, code(), time.Hour, "test", "127.0.0.1")
	if err != nil {
		e.t.Fatal(err)
	}
	if raw != "" {
		e.cookie.Value = raw
	}
	if err := e.st.UpdateAuthPolicies(ctx, e.userID, store.AuthPolicyUpdate{TOTPOnLogin: true, TOTPOnUnlock: true, TOTPOnFleet: true, TOTPOnSensitive: true, IdleLockMinutes: 15}, ""); err != nil {
		e.t.Fatal(err)
	}
	return code
}

func (e *homeEnv) nightly(id int64) bool {
	e.t.Helper()
	h, err := e.st.GetManagedHost(e.t.Context(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return h.AutoUpdateSince != nil
}

func (e *homeEnv) audited(action string) int {
	e.t.Helper()
	entries, err := e.st.ListAudit(e.t.Context(), 100)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, a := range entries {
		if a.Action == action {
			n++
		}
	}
	return n
}

// updates returns the kind of update that was queued for each machine, by name.
func (e *homeEnv) updates() map[string]string {
	e.t.Helper()
	jobs, err := e.st.ListFleetJobs(e.t.Context(), 0, 100)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]string{}
	for _, j := range jobs {
		if j.Kind == "tend_run" {
			out[j.HostName] += j.Action
		}
	}
	return out
}

func TestNightlySwitch(t *testing.T) {
	t.Parallel()
	on, off := url.Values{"on": {"1"}}, url.Values{}
	path := func(h store.ManagedHost) string { return fmt.Sprintf("/fleet/hosts/%d/nightly", h.ID) }

	t.Run("on and off", func(t *testing.T) {
		e := newHomeEnv(t, true, nil)
		h := e.add(box(1, "nas"))
		if got := e.post(path(h), on); got != "ok: nas updates itself every night from now on" || !e.nightly(h.ID) {
			t.Fatalf("on: %q, nightly=%v", got, e.nightly(h.ID))
		}
		page := e.do(http.MethodGet, "/", nil).Body.String()
		if !strings.Contains(page, `aria-checked="true"`) || !strings.Contains(page, "Next nightly update") && !strings.Contains(page, "Tonight&#39;s updates") {
			t.Error("the page doesn't show the switch as on")
		}
		if got := e.post(path(h), off); got != "ok: nas waits for a click again" || e.nightly(h.ID) {
			t.Fatalf("off: %q, nightly=%v", got, e.nightly(h.ID))
		}
		if e.audited("fleet_nightly_on") != 1 || e.audited("fleet_nightly_off") != 1 {
			t.Error("the switch isn't in the audit log")
		}
	})

	t.Run("refusals", func(t *testing.T) {
		e := newHomeEnv(t, true, nil)
		guest, pve := e.add(box(1, "guest", readOnly)), e.add(box(2, "pve", proxmox))
		for _, tt := range []struct{ path, want string }{
			{path(guest), "err: Allow remote apply for guest first"},
			{path(pve), "err: Not for pve: it runs Proxmox VE, which is updated by hand"},
			{"/fleet/hosts/99/nightly", "404: 404 page not found"},
			{"/fleet/hosts/x/nightly", "404: 404 page not found"},
		} {
			if got := e.post(tt.path, on); got != tt.want {
				t.Errorf("POST %s = %q, want %q", tt.path, got, tt.want)
			}
		}
		if e.nightly(guest.ID) || e.nightly(pve.ID) || e.audited("fleet_nightly_on") != 0 {
			t.Error("a refused switch was turned on or audited as on")
		}
	})

	t.Run("without HTTPS it only turns off", func(t *testing.T) {
		e := newHomeEnv(t, false, nil)
		h := e.add(box(1, "nas"))
		if got := e.post(path(h), on); !strings.HasPrefix(got, "403: ") || e.nightly(h.ID) {
			t.Fatalf("on = %q", got)
		}
		if err := e.st.SetHostAutoUpdate(t.Context(), h.ID, true); err != nil {
			t.Fatal(err)
		}
		if got := e.post(path(h), off); !strings.HasPrefix(got, "ok: ") || e.nightly(h.ID) {
			t.Fatalf("off = %q", got)
		}
		if page := e.do(http.MethodGet, "/", nil).Body.String(); !strings.Contains(page, "serve it over HTTPS") {
			t.Error("the page doesn't say that HTTPS is needed")
		}
	})

	t.Run("a 2FA code is only needed to turn it on", func(t *testing.T) {
		e := newHomeEnv(t, true, nil)
		h, guest := e.add(box(1, "nas")), e.add(box(2, "guest", readOnly))
		code := e.enable2FA()
		if page := e.do(http.MethodGet, "/", nil).Body.String(); !strings.Contains(page, `hx-confirm="Update nas every night?"`) {
			t.Error("the switch doesn't ask for a code")
		}
		if got := e.post(path(h), on); got != "err: Enter your 6-digit 2FA code to confirm this action." || e.nightly(h.ID) {
			t.Fatalf("on without a code = %q", got)
		}
		if got := e.post(path(h), url.Values{"on": {"1"}, "totp_code": {"000000"}}); got != "err: Invalid 2FA verification code." || e.nightly(h.ID) {
			t.Fatalf("on with a wrong code = %q", got)
		}
		c := code()
		if got := e.post(path(guest), url.Values{"on": {"1"}, "totp_code": {c}}); got != "err: Allow remote apply for guest first" {
			t.Fatalf("read-only machine = %q", got)
		}
		if got := e.post(path(h), url.Values{"on": {"1"}, "totp_code": {c}}); !strings.HasPrefix(got, "ok: ") || !e.nightly(h.ID) {
			t.Fatalf("on with the code a refusal must not have used up = %q", got)
		}
		if got := e.post(path(h), off); !strings.HasPrefix(got, "ok: ") || e.nightly(h.ID) {
			t.Fatalf("off without a code = %q", got)
		}
	})
}

// The switch for restarts goes the same way as the one for updates, but leaves out more machines.
func TestNightlyRestartSwitch(t *testing.T) {
	t.Parallel()
	e := newHomeEnv(t, true, nil)
	post := func(h store.ManagedHost, on string) string {
		return e.post(fmt.Sprintf("/fleet/hosts/%d/restarts", h.ID), url.Values{"on": {on}})
	}
	restarts := func(h store.ManagedHost) bool {
		t.Helper()
		got, err := e.st.GetManagedHost(t.Context(), h.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.AutoRestart
	}
	nas := e.add(box(1, "nas"))
	if got := post(nas, "1"); got != "ok: nas restarts at night when an update needs it" || !restarts(nas) {
		t.Fatalf("on: %q", got)
	}
	if got := post(nas, ""); got != "ok: nas isn't restarted at night any more" || restarts(nas) {
		t.Fatalf("off: %q", got)
	}
	if e.audited("fleet_restarts_on") != 1 || e.audited("fleet_restarts_off") != 1 {
		t.Error("the switch isn't in the audit log")
	}

	// Proxmox VE may come later. The switch does nothing then, but it's there to be turned off.
	late := e.add(box(9, "late", proxmox))
	for _, on := range []bool{true, false} {
		if err := e.st.SetHostAutoRestart(t.Context(), late.ID, on); err != nil {
			t.Fatal(err)
		}
		for _, page := range []string{"/", fmt.Sprintf("/machines/%d", late.ID)} {
			html := e.do(http.MethodGet, page, nil).Body.String()
			if has := strings.Contains(html, fmt.Sprintf(`action="/fleet/hosts/%d/restarts"`, late.ID)); has != on {
				t.Errorf("%s has the switch of a Proxmox VE: %t, want %t", page, has, on)
			}
			if strings.Contains(html, fmt.Sprintf(`action="/fleet/hosts/%d/nightly"`, late.ID)) {
				t.Errorf("%s offers nightly updates for Proxmox VE", page)
			}
		}
	}

	for _, tt := range []struct {
		host store.ManagedHost
		want string
	}{
		{e.add(box(2, "guest", readOnly)), "err: Allow remote apply for guest first"},
		{e.add(box(3, "pve", proxmox)), "err: Not for pve: it runs Proxmox VE"},
		{e.add(box(4, "travel", tagged("laptop"))), "err: Not for travel: it's a laptop"},
		{e.add(box(5, "tower", tagged("home-desktop"))), "err: Not for tower: it's a desktop"},
	} {
		if got := post(tt.host, "1"); got != tt.want || restarts(tt.host) {
			t.Errorf("%s = %q, want %q", tt.host.Name, got, tt.want)
		}
	}
	if rack := e.add(box(6, "rack", tagged("server, desktop"))); !strings.HasPrefix(post(rack, "1"), "ok: ") {
		t.Error("the tag server doesn't overrule the others")
	}

	code := e.enable2FA()
	if got := post(nas, "1"); got != "err: Enter your 6-digit 2FA code to confirm this action." || restarts(nas) {
		t.Fatalf("on without a code = %q", got)
	}
	if got := e.post(fmt.Sprintf("/fleet/hosts/%d/restarts", nas.ID), url.Values{"on": {"1"}, "totp_code": {code()}}); !strings.HasPrefix(got, "ok: ") || !restarts(nas) {
		t.Fatalf("on with a code = %q", got)
	}
	if got := post(nas, ""); !strings.HasPrefix(got, "ok: ") || restarts(nas) {
		t.Fatalf("off without a code = %q", got)
	}
}

// The link in a notification is the address its webhook was added or last tested with.
func TestWebhookRemembersTheAddress(t *testing.T) {
	t.Parallel()
	e := newHomeEnv(t, true, nil)
	got := make(chan string, 1)
	chat := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- string(body)
	}))
	defer chat.Close()
	e.post("/alerts/webhooks", url.Values{"name": {"chat"}, "kind": {"generic"}, "url": {chat.URL}})
	home := func() (int64, string) {
		t.Helper()
		hooks, err := e.st.ListAlertWebhooks(t.Context())
		if err != nil || len(hooks) != 1 {
			t.Fatal(hooks, err)
		}
		return hooks[0].ID, hooks[0].HomeURL
	}
	id, url := home()
	if url != "https://example.com" {
		t.Errorf("after adding it: %q", url)
	}
	if err := e.st.SetWebhookHome(t.Context(), id, ""); err != nil { // as for one from before this was saved
		t.Fatal(err)
	}
	e.post(fmt.Sprintf("/alerts/webhooks/%d/test", id), nil)
	if _, url := home(); url != "https://example.com" {
		t.Errorf("after a test: %q", url)
	}
	select {
	case body := <-got:
		if !strings.Contains(body, "https://example.com") {
			t.Errorf("the test has no link: %s", body)
		}
	default:
		t.Error("the test didn't arrive")
	}
}

// While a check asks tend, nobody knows whether tend is busy. That is no fault, whoever asked for the
// check, and whatever waits behind it.
func TestRefreshBehindACheckOfAToken(t *testing.T) {
	t.Parallel()
	e := newHomeEnv(t, true, nil)
	pc := e.add(box(1, "pc", packages(2)))
	if err := e.st.MarkManagedHostTendUnknown(t.Context(), pc.ID, pc.ConfigVersion); err != nil {
		t.Fatal(err)
	}
	for _, j := range []store.FleetJob{{Actor: "api:script", Status: "running"}, {Actor: "admin", Status: "queued"}} {
		j.HostID, j.Kind = pc.ID, "status"
		if _, err := e.st.CreateFleetJob(t.Context(), j); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"/", fmt.Sprintf("/machines/%d", pc.ID)} {
		if page := e.do(http.MethodGet, path, nil).Body.String(); strings.Contains(page, "answer the last check") {
			t.Errorf("%s says that tend didn't answer", path)
		}
	}
	if got := e.post("/fleet/update", url.Values{"host_ids": {fmt.Sprint(pc.ID)}}); got != "ok: Updating pc" {
		t.Errorf("update = %q", got)
	}
}

func TestUpdateClick(t *testing.T) {
	t.Parallel()
	e := newHomeEnv(t, true, nil)
	pc, laptop := e.add(box(1, "pc", packages(2))), e.add(box(2, "laptop", dirty, packages(1)))
	guest, attic := e.add(box(3, "guest", readOnly, packages(1))), e.add(box(4, "attic", noSudo))
	travel := e.add(box(5, "travel", tagged("laptop"), packages(1)))
	ids := func(hosts ...store.ManagedHost) url.Values {
		f := url.Values{}
		for _, h := range hosts {
			f.Add("host_ids", fmt.Sprint(h.ID))
		}
		return f
	}

	for _, form := range []url.Values{nil, {"host_ids": {"", "x", "-1"}}} {
		if got := e.post("/fleet/update", form); got != "err: No machine was chosen" {
			t.Errorf("update of %v = %q", form, got)
		}
	}
	if got, want := e.post("/fleet/update", ids(guest, attic, store.ManagedHost{ID: 99})),
		"err: Can't update now. guest: remote apply is off; attic: tend's sudo rule is missing; machine 99 is gone"; got != want {
		t.Errorf("update of blocked machines = %q, want %q", got, want)
	}
	if got := e.updates(); len(got) != 0 {
		t.Fatalf("refused updates were queued: %v", got)
	}

	// Update safe leaves out a machine that became a laptop after the page was loaded.
	safe := ids(travel)
	safe.Set("safe", "1")
	if got, want := e.post("/fleet/update", safe), "err: Can't update now. travel: it's a laptop"; got != want || len(e.updates()) != 0 {
		t.Errorf("safe update of a laptop = %q, want %q, queued %v", got, want, e.updates())
	}

	// What an outdated or forged page asks for doesn't matter.
	form := ids(pc, laptop, guest, pc)
	form["mode"], form["dot_rev"], form["plan_hash"], form["preview_job_id"] = []string{"full"}, []string{shaB}, []string{strings.Repeat("c", 64)}, []string{"1"}
	if got, want := e.post("/fleet/update", form), "ok: Updating pc and laptop. Left out: guest: remote apply is off"; got != want {
		t.Errorf("update = %q, want %q", got, want)
	}
	if got := e.updates(); len(got) != 2 || got["pc"] != "full" || got["laptop"] != "os_only" {
		t.Errorf("queued updates = %v, want one full on pc and one of packages on laptop", got)
	}

	t.Run("only over HTTPS", func(t *testing.T) {
		e := newHomeEnv(t, false, nil)
		h := e.add(box(1, "pc", packages(2)))
		if got := e.post("/fleet/update", ids(h)); !strings.HasPrefix(got, "403: ") || len(e.updates()) != 0 {
			t.Errorf("update over HTTP = %q, queued %v", got, e.updates())
		}
	})

	t.Run("a 2FA code is asked for last", func(t *testing.T) {
		e := newHomeEnv(t, true, nil)
		h, attic := e.add(box(1, "pc", packages(2))), e.add(box(2, "attic", noSudo))
		c := e.enable2FA()()
		blocked := ids(attic)
		blocked.Set("totp_code", c)
		if got := e.post("/fleet/update", blocked); !strings.HasPrefix(got, "err: Can't update now.") {
			t.Errorf("blocked machine = %q", got)
		}
		if got := e.post("/fleet/update", ids(h)); got != "err: Enter your 6-digit 2FA code to confirm this action." || len(e.updates()) != 0 {
			t.Errorf("without a code = %q, queued %v", got, e.updates())
		}
		form := ids(h)
		form.Set("totp_code", c)
		if got := e.post("/fleet/update", form); got != "ok: Updating pc" {
			t.Errorf("with the code a refusal must not have used up = %q", got)
		}
	})
}

func TestHomeRefresh(t *testing.T) {
	t.Parallel()
	checks := func(e *homeEnv) (out []string) {
		jobs, err := e.st.ListFleetJobs(t.Context(), 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range jobs {
			if j.Kind == "status" {
				out = append(out, j.HostName+" "+j.TargetRef)
			}
		}
		slices.Sort(out)
		return out
	}
	e := newHomeEnv(t, false, nil) // looking needs no HTTPS
	e.add(box(1, "pc"))
	e.add(box(2, "guest", readOnly))
	e.add(box(3, "old", disabled))
	busy := e.add(box(4, "busy"))
	if _, err := e.st.CreateFleetJob(t.Context(), store.FleetJob{HostID: busy.ID, Kind: "tend_run", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	scripted := e.add(box(5, "scripted"))
	if _, err := e.st.CreateFleetJob(t.Context(), store.FleetJob{HostID: scripted.ID, Kind: "preview", Actor: "api:script", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if got := e.post("/home/refresh", nil); got != "went to /" {
		t.Errorf("refresh = %q", got)
	}
	if got, want := checks(e), []string{"guest ", "pc probe-sudo", "scripted probe-sudo"}; !slices.Equal(got, want) {
		t.Errorf("checked %q, want %q", got, want)
	}

	if _, err := e.st.LockSession(t.Context(), e.cookie.Value); err != nil {
		t.Fatal(err)
	}
	if got := e.post("/home/refresh", nil); !strings.HasPrefix(got, "423: ") || len(checks(e)) != 3 {
		t.Errorf("refresh while locked = %q, checks %q", got, checks(e))
	}
}

func TestHomeAndMachinePages(t *testing.T) {
	t.Parallel()
	e := newHomeEnv(t, true, nil)
	h := e.add(box(1, "pc", packages(2)))
	machine := fmt.Sprintf("/machines/%d", h.ID)

	if rec := e.do(http.MethodGet, "/fleet", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Errorf("GET /fleet = %d to %q, want a redirect home", rec.Code, rec.Header().Get("Location"))
	}
	for path, want := range map[string]string{
		"/":                   "2 updates on pc.",
		"/home/fragment":      "2 updates on pc.",
		machine:               "<title>pc",
		machine + "/fragment": "Check now",
	} {
		rec := e.do(http.MethodGet, path, nil)
		if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, want) || strings.HasSuffix(path, "/fragment") == strings.Contains(body, "<html") {
			t.Errorf("GET %s = %d, want a page or fragment with %q", path, rec.Code, want)
		}
	}
	for _, path := range []string{"/machines/99", "/machines/99/fragment", "/machines/x", "/nowhere"} {
		if rec := e.do(http.MethodGet, path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}

	if _, err := e.st.LockSession(t.Context(), e.cookie.Value); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/home/fragment", machine + "/fragment"} {
		if rec := e.do(http.MethodGet, path, nil, "HX-Request"); rec.Code != http.StatusLocked || strings.Contains(rec.Body.String(), "pc") {
			t.Errorf("GET %s while locked = %d: %s", path, rec.Code, rec.Body.String())
		}
	}
	if got := e.post("/fleet/update", url.Values{"host_ids": {"1"}}); !strings.HasPrefix(got, "423: ") {
		t.Errorf("update while locked = %q", got)
	}
	e.cookie = nil
	for _, path := range []string{"/", "/home/fragment", machine, machine + "/fragment"} {
		if rec := e.do(http.MethodGet, path, nil); rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "updates on") {
			t.Errorf("GET %s signed out = %d", path, rec.Code)
		}
	}
}

func TestMachinePageWithoutArcus(t *testing.T) {
	t.Parallel()
	e := newHomeEnv(t, true, nil)
	with := e.add(box(1, "pc", snap(func(s *store.ManagedHostSnapshot) { s.ArcusVersion = "0.23.0" })))
	without := e.add(box(2, "server", tendWith(`"packages":true`, ""), snap(func(s *store.ManagedHostSnapshot) {
		s.DotTracked, s.DotRepoRoot, s.DotCommit, s.StatusJSON = false, "", "", ""
	})))
	page := func(h store.ManagedHost, tab string) string {
		body := e.do(http.MethodGet, fmt.Sprintf("/machines/%d/fragment?tab=%s", h.ID, tab), nil).Body.String()
		return strings.ToLower(body)
	}
	if body := page(with, "modules"); !strings.Contains(body, `data-active-tab="modules"`) || !strings.Contains(body, "setup changes") {
		t.Error("the page of a machine with arcus lacks its sections")
	}
	body := page(without, "modules")
	if !strings.Contains(body, `data-active-tab="overview"`) || !strings.Contains(body, "everything is up to date.") {
		t.Error("the page of a machine without arcus doesn't open on its overview")
	}
	for _, word := range []string{"arcus", "setup changes", "dotfiles", "doctor", "modules"} {
		if strings.Contains(body, word) {
			t.Errorf("the page of a machine without arcus mentions %q", word)
		}
	}
}

// What a machine reports ends up on the page as text, wherever it is shown.
func TestHomeEscapesWhatMachinesReport(t *testing.T) {
	t.Parallel()
	const evil = `<img src=x onerror=alert(1)>`
	e := newHomeEnv(t, true, nil)
	hosts := []store.ManagedHost{
		e.add(box(1, "dirty", snap(func(s *store.ManagedHostSnapshot) { s.DotDirty, s.DotDirtyFiles = true, "?? "+evil }))),
		e.add(box(2, "aur", aur(
			aurJSON("flagged", shaA, `"flags":[{"group":"net","text":"`+evil+`"}]`),
			aurJSON("changed", shaB, `"clean_bump_reason":"`+evil+`"`)))),
		e.add(box(3, "service", services(`{"name":"syncthing","have_version":"`+evil+`","want_version":"2"},{"name":"`+evil+`"}`))),
		e.add(box(4, "config", tend(`,"config_error":"`+evil+`"`))),
		e.add(box(5, "review", review(1, evil))),
		e.add(box(6, "blocked", tend(`,"dot":{"tracked":true,"blocked":"`+evil+`"}`))),
		e.add(box(7, "refuses", snap(func(s *store.ManagedHostSnapshot) { s.Reachable, s.Answered, s.LastError = false, true, evil }))),
	}
	if _, err := e.st.OpenIncident(t.Context(), store.Incident{Key: "probe:1", Severity: "critical", Title: evil, Message: evil}); err != nil {
		t.Fatal(err)
	}
	paths := []string{"/", "/home/fragment"}
	for _, h := range hosts {
		paths = append(paths, fmt.Sprintf("/machines/%d", h.ID))
	}
	for _, path := range paths {
		if body := e.do(http.MethodGet, path, nil).Body.String(); strings.Contains(body, "<img") {
			t.Errorf("%s has markup from a machine in it", path)
		}
	}
	// Each of them really is on the page.
	if n := strings.Count(e.do(http.MethodGet, "/home/fragment", nil).Body.String(), "&lt;img"); n < 9 {
		t.Errorf("only %d hostile texts are shown", n)
	}
}

func TestDiffOfAnotherChangeIsRefused(t *testing.T) {
	t.Parallel()
	e := newHomeEnv(t, true, &stubTendDialer{})
	h := e.add(box(1, "pc"))
	body := e.do(http.MethodGet, fmt.Sprintf("/fleet/aur/diff?host_id=%d&pkgbase=other&commit=%s", h.ID, shaA), nil).Body.String()
	if strings.Contains(body, "/fleet/aur/approve") || !strings.Contains(body, "different change") || !strings.Contains(body, "Try again") {
		t.Errorf("diff = %s", body)
	}
}

// The number in the navigation is worked out without the page, and has to agree with it.
func TestBadgeCountsWhatThePageLists(t *testing.T) {
	t.Parallel()
	e := newHomeEnv(t, true, nil)
	badge := regexp.MustCompile(`id="bp-home-badge"[^>]*>\s*(\d*)`)
	check := func(want string) {
		t.Helper()
		data, err := e.srv.homeData(t.Context(), store.Session{})
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(waiting(data)); got != want {
			t.Errorf("the page lists %s, want %s: %+v", got, want, data.Asks)
		}
		for _, path := range []string{"/", "/settings", "/home/badge"} {
			got := badge.FindStringSubmatch(e.do(http.MethodGet, path, nil).Body.String())
			if got == nil || cmp.Or(got[1], "0") != want {
				t.Errorf("GET %s shows %q, want %s", path, got, want)
			}
		}
	}

	e.add(box(1, "pc"))
	check("0")
	e.add(box(2, "laptop", packages(3)))
	check("1")
	e.add(box(3, "nas", dirty))
	e.add(box(4, "attic", nightly, review(2, "touches sshd")))
	e.add(box(5, "studio", services(`{"name":"syncthing"}`)))
	check("3")
}

func TestBadgeIsNoActivity(t *testing.T) {
	t.Parallel()
	if r := httptest.NewRequest(http.MethodGet, "/home/badge", nil); !isPassiveBackgroundRequest(r) {
		t.Error("refreshing the badge would keep the session unlocked")
	}
}

func TestApproveOnlyWhatTheDiffShows(t *testing.T) {
	t.Parallel()
	commit := strings.Repeat("2", 40) // what the machine answers with
	for _, tt := range []struct {
		name, pkgbase, commit string
		truncated             bool
		want                  string
	}{
		{"the change that was read", "demo-aur", commit, false, "ok: Approving demo-aur"},
		{"a newer commit", "demo-aur", shaA, false, "err: Nothing was approved: pc answered with a different change (demo-aur at " + commit + ")"},
		{"another package", "other", commit, false, "err: Nothing was approved: pc answered with a different change (demo-aur at " + commit + ")"},
		{"a diff that was cut off", "demo-aur", commit, true, "err: Refusing remote approval: AUR diff is truncated or omits binary/oversized files. Review locally over SSH."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newHomeEnv(t, true, &stubTendDialer{truncated: tt.truncated})
			h := e.add(box(1, "pc"))
			got := e.post("/fleet/aur/approve", url.Values{"host_id": {fmt.Sprint(h.ID)}, "pkgbase": {tt.pkgbase}, "commit": {tt.commit}})
			if got != tt.want {
				t.Errorf("approve = %q, want %q", got, tt.want)
			}
			jobs, err := e.st.ListFleetJobs(context.Background(), h.ID, 50)
			if err != nil {
				t.Fatal(err)
			}
			queued := false
			for _, j := range jobs {
				queued = queued || j.Kind == "tend_approve_aur"
			}
			if queued != strings.HasPrefix(tt.want, "ok") {
				t.Errorf("an approval was queued: %v", queued)
			}
		})
	}
}
