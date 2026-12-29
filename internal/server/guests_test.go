package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// demoLab fills the server with the demo rack and its node pve-01, where apps-01 is guest 101.
func (e *homeEnv) demoLab() (demo store.Integration, node store.Device) {
	e.t.Helper()
	ctx := e.t.Context()
	if err := errors.Join(e.st.SeedBuiltins(ctx), e.st.SeedDemoData(ctx)); err != nil {
		e.t.Fatal(err)
	}
	ints, err := e.st.ListIntegrations(ctx)
	if err != nil || len(ints) != 1 {
		e.t.Fatalf("demo integrations = %+v, %v", ints, err)
	}
	if err := e.srv.ints.SyncOne(ctx, ints[0]); err != nil {
		e.t.Fatal(err)
	}
	devices, err := e.st.ListAllDevices(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, d := range devices {
		if d.ExternalID == "demo-pve-01" {
			return ints[0], d
		}
	}
	e.t.Fatal("the demo rack has no pve-01")
	return
}

func (e *homeEnv) page(path string) string {
	e.t.Helper()
	rec := e.do(http.MethodGet, path, nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func TestMachineLinkedToGuest(t *testing.T) {
	e := newHomeEnv(t, true, nil)
	demo, node := e.demoLab()
	h := e.add(box(1, "harbor", packages(2)))
	second := e.add(box(2, "second"))
	machine := fmt.Sprintf("/machines/%d", h.ID)
	rack := fmt.Sprintf("/racks/%d/devices/%d/inspector", node.RackID, node.ID)
	power := fmt.Sprintf("/actions/machines/%d/vm", h.ID)
	guest := func(vmid int) string { return fmt.Sprintf("guest:%d:%d", demo.ID, vmid) }
	save := func(h store.ManagedHost, runsOn ...string) string {
		t.Helper()
		form := url.Values{"name": {h.Name}, "address": {h.Address}, "ssh_user": {h.SSHUser}, "enabled": {"1"}, "allow_remote_apply": {"1"}}
		if runsOn != nil {
			form["runs_on"] = runsOn
		}
		return e.post(fmt.Sprintf("/fleet/hosts/%d/update", h.ID), form)
	}
	linked := func() string {
		t.Helper()
		got, err := e.st.GetManagedHost(t.Context(), h.ID)
		if err != nil {
			t.Fatal(err)
		}
		return views.RunsOn(got)
	}
	want := func(what, got, want string) {
		t.Helper()
		if !strings.Contains(got, want) {
			if strings.HasPrefix(got, "<!doctype") {
				got = "the page"
			}
			t.Errorf("%s: %q isn't in %s", what, want, got)
		}
	}
	not := func(what, got, unwanted string) {
		t.Helper()
		if strings.Contains(got, unwanted) {
			t.Errorf("%s: has %q", what, unwanted)
		}
	}

	want("choice", e.page(machine+"?tab=settings"), fmt.Sprintf(`<option value="%s">apps-01 (101) on pve-01</option>`, guest(101)))
	not("unlinked", e.page(machine), "data-machine-guest")
	want("power without a link", e.post(power, url.Values{"op": {"vm_stop"}, "runs_on": {guest(101)}}), "err: harbor isn't linked")
	for _, bad := range []string{guest(999), guest(0), "guest:999:101", "guest:1", "device:", "device:1x", "rack:1"} {
		want(bad, save(h, bad), "err: ")
	}
	if got := linked(); got != "" {
		t.Fatalf("linked to %s by a bad form", got)
	}

	want("link", save(h, guest(101)), "ok: Saved host harbor")
	want("already linked", save(second, guest(101)), "err: conflict: harbor is linked to this virtual machine already")
	not("choice of another machine", e.page(fmt.Sprintf("/machines/%d?tab=settings", second.ID)), "apps-01 (101)")
	want("selected", e.page(machine+"?tab=settings"), fmt.Sprintf(`<option value="%s" selected>`, guest(101)))
	want("a form without the choice", save(h), "ok: ")
	if got := linked(); got != guest(101) {
		t.Fatalf("linked to %q, want %q", got, guest(101))
	}
	want("machine page", e.page(machine), "Running on pve-01.")
	want("rack", e.page(rack), fmt.Sprintf(`href="%s"`, machine))
	home := e.page("/")
	inRack, beside, _ := strings.Cut(home, `class="desk"`)
	want("home page", inRack, `id="machine-1"`)
	not("beside the racks", beside, `id="machine-1"`)

	want("unknown operation", e.post(power, url.Values{"op": {"vm_destroy"}, "runs_on": {guest(101)}}), "400: ")
	for _, other := range []string{guest(100), "guest:999:101", ""} {
		want("not what the page showed", e.post(power, url.Values{"op": {"vm_stop"}, "runs_on": {other}}), "err: harbor is linked to another virtual machine now")
	}
	running, err := e.st.CreateFleetJob(t.Context(), store.FleetJob{HostID: h.ID, Kind: "tend_run", Action: "full", Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	busy := "harbor is being changed right now"
	stop := url.Values{"op": {"vm_shutdown"}, "runs_on": {guest(101)}}
	want("during an update", e.post(power, stop), "err: "+busy)
	inspector := e.do(http.MethodPost, fmt.Sprintf("/actions/devices/%d/vm", node.ID), url.Values{"op": {"vm_shutdown"}, "vmid": {"101"}, "runs_on": {guest(101)}})
	want("in the rack during an update", inspector.Body.String(), busy)
	for _, old := range []string{"guest:999:101", ""} {
		want("a rack page from before the device got another cluster", e.post(fmt.Sprintf("/actions/devices/%d/vm", node.ID), url.Values{"op": {"vm_stop"}, "vmid": {"101"}, "runs_on": {old}}), "err: This device has changed.")
	}
	if err := e.st.CompleteFleetJob(t.Context(), running.ID, store.FleetJobCompletion{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}

	want("link the second", save(second, guest(100)), "ok: ")
	lost, err := e.st.CreateFleetJob(t.Context(), store.FleetJob{HostID: second.ID, Kind: "tend_run", Action: "full", Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.CompleteFleetJob(t.Context(), lost.ID, store.FleetJobCompletion{Status: "outcome_unknown"}); err != nil {
		t.Fatal(err)
	}
	want("after contact was lost", e.post(fmt.Sprintf("/actions/machines/%d/vm", second.ID), url.Values{"op": {"vm_shutdown"}, "runs_on": {guest(100)}}), "err: The last change on second may still be running.")
	if n := e.audited("vm_shutdown"); n != 0 {
		t.Errorf("%d of them went out", n)
	}

	want("stop", e.post(power, stop), "ok: Simulated VM 101 gracefully shut down")
	if n := e.audited("vm_shutdown"); n != 1 {
		t.Errorf("audited %d times, want 1", n)
	}
	for what, path := range map[string]string{"machine": machine, "home": "/", "rack": rack} {
		want(what+" when it's stopped", e.page(path), "Stopped in Proxmox VE")
	}
	want("update when it's stopped", e.page(machine), "Can&#39;t update now: It&#39;s stopped in Proxmox VE.")
	want("update when it's stopped", e.post("/fleet/update", url.Values{"host_ids": {fmt.Sprint(h.ID)}}), "err: Can't update now. harbor: it's stopped in Proxmox VE")

	// Proxmox VE stops answering: what was known stays, marked as old.
	e.srv.ints.Live().MarkFailure(demo.ID, demo.SiteID, errors.New("no answer"))
	want("silent", e.page(machine), demo.Name+" doesn&#39;t answer. Last seen stopped on pve-01.")
	not("silent", e.page("/"), "Stopped in Proxmox VE")
	// It hasn't answered yet, as after a restart of Backplane. The link outlasts a save.
	e.srv.ints.Live().Delete(demo.ID)
	want("no news", e.page(machine), "No news from "+demo.Name)
	want("still selected", e.page(machine+"?tab=settings"), fmt.Sprintf(`<option value="%s" selected>ID 101 in`, guest(101)))
	want("save without news", save(h, guest(101)), "ok: ")
	want("power without news", e.post(power, url.Values{"op": {"vm_start"}, "runs_on": {guest(101)}}), "err: Proxmox VE doesn't list")
	// It answers, and the virtual machine is gone.
	e.srv.ints.Live().ReplaceSuccess(demo.ID, demo.SiteID, store.SnapshotPayload{})
	want("removed there", e.page(machine), demo.Name+" doesn&#39;t list ID 101.")

	if err := e.st.DeleteIntegration(t.Context(), demo.ID); err != nil {
		t.Fatal(err)
	}
	not("integration removed", e.page(machine), "data-machine-guest")
	want("save after that", save(h, ""), "ok: ")
	e.page("/")
}

// The buttons that turn a virtual machine on and off follow the switch for changes to machines.
func TestGuestPower2FA(t *testing.T) {
	for _, asks := range []bool{false, true} {
		t.Run(fmt.Sprintf("switch %t", asks), func(t *testing.T) {
			e := newHomeEnv(t, true, nil)
			demo, node := e.demoLab()
			m := box(1, "harbor")
			m.Host.Guest = &store.GuestRef{IntegrationID: demo.ID, VMID: 101}
			h := e.add(m)
			code := e.enable2FA()
			if !asks {
				if err := e.st.UpdateAuthPolicies(t.Context(), e.userID, store.AuthPolicyUpdate{TOTPOnLogin: true, TOTPOnSensitive: true, IdleLockMinutes: 15}, code()); err != nil {
					t.Fatal(err)
				}
			}
			for page, power := range map[string]string{
				fmt.Sprintf("/machines/%d", h.ID):                                   fmt.Sprintf("/actions/machines/%d/vm", h.ID),
				fmt.Sprintf("/racks/%d/devices/%d/inspector", node.RackID, node.ID): fmt.Sprintf("/actions/devices/%d/vm", node.ID),
			} {
				body := e.page(page)
				if n := strings.Count(body, fmt.Sprintf(`data-confirm-totp="%t" hx-post="%s"`, asks, power)); n == 0 || n != strings.Count(body, `hx-post="`+power+`"`) {
					t.Errorf("%s: %d buttons say %t", page, n, asks)
				}
				before := e.audited("vm_reboot")
				form := url.Values{"op": {"vm_reboot"}, "vmid": {"101"}, "runs_on": {views.RunsOn(h)}}
				if asks {
					for _, wrong := range []string{"", "000000"} {
						form.Set("totp_code", wrong)
						rec := e.do(http.MethodPost, power, form, "HX-Request")
						if told := rec.Header().Get("HX-Trigger"); rec.Code != http.StatusNoContent || !strings.Contains(told, "2FA") || !strings.Contains(told, `"isError":true`) {
							t.Errorf("%s with code %q: %d %s", power, wrong, rec.Code, told)
						}
					}
					if n := e.audited("vm_reboot") - before; n != 0 {
						t.Errorf("%s: %d went out without a code", power, n)
					}
					form.Set("totp_code", code())
				}
				e.do(http.MethodPost, power, form, "HX-Request")
				if n := e.audited("vm_reboot") - before; n != 1 {
					t.Errorf("%s: %d went out, want 1", power, n)
				}
			}
		})
	}
}

// The number in the navigation and the API are worked out without the home page, and have to agree with it.
func TestStoppedGuestOutsideTheHomePage(t *testing.T) {
	e := newHomeEnv(t, true, nil)
	demo, _ := e.demoLab()
	m := box(1, "harbor", packages(2))
	m.Host.Guest = &store.GuestRef{IntegrationID: demo.ID, VMID: 101}
	h := e.add(m)
	check := func(waits int, summary string) {
		t.Helper()
		if got := e.srv.waiting(httptest.NewRequest(http.MethodGet, "/", nil)); got != waits {
			t.Errorf("the navigation counts %d, want %d", got, waits)
		}
		data, err := e.srv.homeData(t.Context(), store.Session{})
		if err != nil || waiting(data) != waits {
			t.Errorf("the home page lists %d, %v; want %d", waiting(data), err, waits)
		}
		machines, err := e.srv.loadAPIMachines(t.Context())
		if err != nil || len(machines) != 1 || machines[0].Summary != summary {
			t.Errorf("machines of the API: %+v, %v; want %q", machines, err, summary)
		}
	}
	check(1, "2 updates ready")
	e.post(fmt.Sprintf("/actions/machines/%d/vm", h.ID), url.Values{"op": {"vm_shutdown"}, "runs_on": {views.RunsOn(h)}})
	check(0, "Stopped in Proxmox VE")
}

func TestUnlinkGuest(t *testing.T) {
	e := newHomeEnv(t, true, nil)
	demo, node := e.demoLab()
	m := box(1, "harbor")
	m.Host.Guest = &store.GuestRef{IntegrationID: demo.ID, VMID: 101}
	h := e.add(m)
	form := url.Values{"name": {h.Name}, "address": {h.Address}, "ssh_user": {h.SSHUser}, "enabled": {"1"}}
	for _, to := range []string{fmt.Sprintf("device:%d", node.ID), ""} {
		form.Set("runs_on", to)
		if got := e.post(fmt.Sprintf("/fleet/hosts/%d/update", h.ID), form); !strings.HasPrefix(got, "ok: ") {
			t.Fatalf("%q: %s", to, got)
		}
		got, err := e.st.GetManagedHost(t.Context(), h.ID)
		if err != nil || views.RunsOn(got) != to {
			t.Errorf("linked to %q, %v; want %q", views.RunsOn(got), err, to)
		}
	}
}

func TestPlaceLinkedGuests(t *testing.T) {
	guest := func(integration int64, vmid int) func(*store.ManagedHostWithStatus) {
		return host(func(h *store.ManagedHost) { h.Guest = &store.GuestRef{IntegrationID: integration, VMID: vmid} })
	}
	in := input(
		box(1, "harbor", guest(8, 101)),
		box(2, "web", guest(8, 102)), // has the name of a device, and runs somewhere else
		box(3, "dns"),                // by its name
		box(4, "old-dns", guest(8, 103)),
		box(5, "far", guest(9, 101)), // same number in another cluster
	)
	data := buildHome(in)
	pve := int64(8)
	placeHome(&data, homeRoom{
		hosts: in.hosts, racks: []store.Rack{{ID: 1, Name: "Closet", UHeight: 2, Mode: "live"}},
		devices: []store.Device{
			{ID: 10, RackID: 1, Name: "web", Category: "server", UPosition: 2, UHeight: 1, Face: "front", IntegrationID: &pve, ExternalID: "web"},
			{ID: 11, RackID: 1, Name: "node", Category: "server", UPosition: 1, UHeight: 1, Face: "front", IntegrationID: &pve, ExternalID: "node"},
		},
		live: store.RackLiveState{Guests: map[int64][]store.LiveGuest{11: {
			{IntegrationID: 8, VMID: 101, Name: "vm-harbor"}, {IntegrationID: 8, VMID: 102, Name: "nginx"},
			{IntegrationID: 8, VMID: 103, Name: "dns"}, {IntegrationID: 8, VMID: 104, Name: "DNS"},
		}}},
	})
	names := func(units []views.HomeUnit) string {
		var out []string
		for _, u := range units {
			text := u.Name
			if u.Machine != nil {
				text += "*"
			}
			for _, g := range u.Guests {
				text += " " + g.Name
			}
			out = append(out, text)
		}
		return strings.Join(out, ", ")
	}
	if got, want := names(data.Racks[0].Units), "web, node harbor web old-dns dns"; got != want {
		t.Errorf("in the rack: %s, want %s", got, want)
	}
	if got, want := names(data.Beside), "far*"; got != want {
		t.Errorf("beside: %s, want %s", got, want)
	}
}

func TestLineOfStoppedGuest(t *testing.T) {
	for _, tt := range []struct {
		name, icon, status string
		m                  store.ManagedHostWithStatus
		guest              store.LiveGuest
	}{
		{"running", "ok", "Up to date", box(1, "vm"), store.LiveGuest{Status: "running"}},
		{"stopped", "off", "Stopped in Proxmox VE", box(1, "vm", gone(time.Hour)), store.LiveGuest{Status: "stopped"}},
		{"stopped since the last check", "off", "Stopped in Proxmox VE", box(1, "vm"), store.LiveGuest{Status: "stopped"}},
		{"should be on", "bad", "Stopped in Proxmox VE", box(1, "vm", nightly), store.LiveGuest{Status: "stopped"}},
		{"paused", "off", "Paused in Proxmox VE", box(1, "vm"), store.LiveGuest{Status: "paused"}},
		{"node is off", "ok", "Up to date", box(1, "vm"), store.LiveGuest{Status: "unknown"}},
		{"old news", "ok", "Up to date", box(1, "vm"), store.LiveGuest{Status: "stopped", Stale: true}},
		{"turned off here", "off", "Turned off in Backplane", box(1, "vm", disabled), store.LiveGuest{Status: "stopped"}},
	} {
		in := input(tt.m)
		in.guests = map[int64]store.LiveGuest{1: tt.guest}
		in.systems = []integrations.System{}
		m := buildHome(in).Machines[0]
		if m.Icon != tt.icon || m.Status != tt.status {
			t.Errorf("%s: %s %q, want %s %q", tt.name, m.Icon, m.Status, tt.icon, tt.status)
		}
		if want := tt.icon == "ok"; m.CanUpdate != want {
			t.Errorf("%s: can update %t, want %t", tt.name, m.CanUpdate, want)
		}
	}
}
