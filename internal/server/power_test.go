package server

import (
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func TestRackShowsItsMeasuredLoad(t *testing.T) {
	srv, st, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	ctx := t.Context()
	get := func(path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, rec.Code)
		}
		return rec.Body.String()
	}

	devs, _ := st.ListRackDevices(ctx, 1)
	var pdu store.Device
	for _, d := range devs {
		if d.ExternalID == "demo-pdu-01" {
			pdu = d
		}
	}
	ld := srv.ints.Live().LoadRackLiveState(devs, nil).Devices[pdu.ID]
	if !ld.LoadKnown || ld.LoadW < 100 {
		t.Fatalf("load of the demo PDU = %.1f W (known: %v)", ld.LoadW, ld.LoadKnown)
	}

	watts := fmt.Sprintf("%.0f W", ld.LoadW)
	if page := get("/racks/1"); !strings.Contains(page, "<strong>"+watts+"</strong> measured") {
		t.Errorf("the rack doesn't show %s", watts)
	}
	if page := get("/racks"); !strings.Contains(page, watts+" measured") {
		t.Errorf("the list of racks doesn't show %s", watts)
	}
	if page := get(fmt.Sprintf("/racks/1/devices/%d/inspector", pdu.ID)); !strings.Contains(page, fmt.Sprintf("<dd>%.1f W</dd>", ld.LoadW)) {
		t.Errorf("the PDU doesn't show its load of %.1f W", ld.LoadW)
	}

	rk, err := st.GetRack(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	rk.Mode = "blueprint"
	if err := st.UpdateRack(ctx, rk); err != nil {
		t.Fatal(err)
	}
	if page := get("/racks/1"); strings.Contains(page, "measured") {
		t.Error("a blueprint shows a measured load")
	}
}

func TestPlugInDevice(t *testing.T) {
	srv, st, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	ctx := t.Context()
	do := func(method, path, form string, htmx bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(form))
		if form != "" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if htmx {
			req.Header.Set("HX-Request", "true")
		}
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	devs := make(map[string]store.Device)
	all, _ := st.ListRackDevices(ctx, 1)
	for _, d := range all {
		devs[d.Name] = d
	}
	inspector := func(name string) string {
		t.Helper()
		rec := do(http.MethodGet, fmt.Sprintf("/racks/1/devices/%d/inspector", devs[name].ID), "", true)
		if rec.Code != http.StatusOK {
			t.Fatalf("inspector of %s: %d", name, rec.Code)
		}
		return html.UnescapeString(rec.Body.String())
	}
	has := func(page string, texts ...string) {
		t.Helper()
		for _, text := range texts {
			if !strings.Contains(page, text) {
				t.Errorf("missing %q", text)
			}
		}
	}

	const warning = "Both power supplies of pve-01 are on pdu-01. If it fails, pve-01 goes down."
	has(html.UnescapeString(do(http.MethodGet, "/racks/1", "", false).Body.String()), warning)
	has(inspector("pve-01"), warning, "pdu-01, Outlet 8", "PSU 2")
	has(inspector("nas-01"), "Fed by pdu-01 and ups-01")
	has(inspector("ups-01"), "Plugged in", "nas-01, PSU 2")
	pdu := inspector("pdu-01")
	has(pdu,
		"Feeds pve-01, PSU 1",
		"Turn outlet 6 (sw-core-24) on pdu-01 off and on again? sw-core-24 loses power for a moment.",
		"Turn outlet 6 (sw-core-24) on pdu-01 off? sw-core-24 loses power.",
		"Turn outlet 10 (nas-01) on pdu-01 off? nas-01 should keep running on PSU 2 (ups-01, Outlet 1).",
		"Turn outlet 12 (ISP ONT Modem) on pdu-01 off? What is plugged in loses power.",
	)
	if strings.Contains(pdu, "Plugged in") {
		t.Error("the PDU lists its outlets twice")
	}

	// Without the outlet of the other power supply, nothing is left to run on.
	rec := do(http.MethodPost, fmt.Sprintf("/actions/devices/%d/outlets/9/toggle", devs["pdu-01"].ID), "state=off", true)
	has(html.UnescapeString(rec.Body.String()), "Turn outlet 8 (pve-01 PSU 1) on pdu-01 off? pve-01 loses power.")
	has(inspector("pve-01"), "switched off", "PSU 2 of pve-01 is on an outlet that is switched off.")
	live := html.UnescapeString(do(http.MethodGet, "/racks/1/fragment", "", true).Body.String())
	has(live, "PSU 2 of pve-01 is on an outlet that is switched off.", "Turn outlet 8 (pve-01 PSU 1) on pdu-01 off? pve-01 loses power.")

	// With both off, pve-01 is simply off.
	do(http.MethodPost, fmt.Sprintf("/actions/devices/%d/outlets/8/toggle", devs["pdu-01"].ID), "state=off", true)
	if page := inspector("pve-01"); strings.Contains(page, "PSU 2 of pve-01") || strings.Contains(page, "Fed by") {
		t.Error("pve-01 is off but has a warning or a feed")
	}

	// Another power supply for compute-01, on the UPS.
	ports, _ := st.ListDevicePorts(ctx, devs["ups-01"].ID)
	path := fmt.Sprintf("/racks/1/devices/%d/power", devs["compute-01"].ID)
	rec = do(http.MethodPost, path, "port_id=0&outlet_id=", true)
	has(html.UnescapeString(rec.Body.String()), "choose an outlet of a PDU or UPS in this rack")
	rec = do(http.MethodPost, path, fmt.Sprintf("port_id=0&outlet_id=%d", ports[1].ID), true)
	has(html.UnescapeString(rec.Body.String()), "Plugged in compute-01", "Fed by pdu-01 and ups-01", "ups-01, Outlet 2")
	if rec = do(http.MethodPost, fmt.Sprintf("/racks/2/devices/%d/power", devs["compute-01"].ID), "outlet_id=1", true); rec.Code != http.StatusNotFound {
		t.Errorf("plugged in through another rack: %d", rec.Code)
	}
}

func TestMountedDeviceKeepsItsPowerPorts(t *testing.T) {
	srv, st, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	ctx := t.Context()
	racks, err := st.ListRacks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ints, err := st.ListIntegrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDeviceTemplate(ctx, store.DeviceTemplate{
		Manufacturer: "Acme", Model: "Twin", Category: "server", UHeight: 1,
		Ports: []store.TemplatePort{{Idx: 1, Name: "NIC 1", Kind: "rj45"}, {Idx: 2, Name: "PSU 1", Kind: "power"}, {Idx: 3, Name: "PSU 2", Kind: "power"}},
	}); err != nil {
		t.Fatal(err)
	}
	port := func(dev string, idx int) store.LivePort {
		return store.LivePort{DeviceExternalID: dev, PortIdx: idx, Name: fmt.Sprintf("eth%d", idx), Connector: "RJ45", State: "UP"}
	}
	srv.ints.Live().ReplaceSuccess(ints[0].ID, racks[0].SiteID, store.SnapshotPayload{
		Devices: []store.LiveDevice{
			{ExternalID: "pdu", Name: "pdu-02", Model: "USP PDU Pro", ProductLine: "network", State: "online"},
			{ExternalID: "twin", Name: "twin-01", Model: "Twin", ProductLine: "server", State: "online"},
		},
		Ports: []store.LivePort{port("pdu", 21), port("twin", 1), port("twin", 2), port("twin", 3)},
	})

	for _, tc := range []struct {
		dev          string
		ports, power int
	}{
		{"pdu", 21, 20},
		{"twin", 5, 2},
	} {
		form := url.Values{"rack_id": {strconv.FormatInt(racks[0].ID, 10)}, "integration_id": {strconv.FormatInt(ints[0].ID, 10)}, "external_id": {tc.dev}}
		req := httptest.NewRequest(http.MethodPost, "/integrations/mount", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		devs, _ := st.ListRackDevices(ctx, racks[0].ID)
		i := slices.IndexFunc(devs, func(d store.Device) bool { return d.ExternalID == tc.dev })
		if i < 0 {
			t.Fatalf("%s isn't mounted: %d %s", tc.dev, rec.Code, rec.Header().Get("Location"))
		}
		ports, _ := st.ListDevicePorts(ctx, devs[i].ID)
		power := 0
		for _, p := range ports {
			if p.Kind == "power" {
				power++
			}
		}
		if len(ports) != tc.ports || power != tc.power {
			t.Errorf("%s has %d ports, %d of them for power, want %d and %d", tc.dev, len(ports), power, tc.ports, tc.power)
		}
	}
}

func TestOutletOnASilentPDUIsNoBackup(t *testing.T) {
	srv, st, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	ctx := t.Context()
	devs, _ := st.ListRackDevices(ctx, 1)
	byName := make(map[string]store.Device)
	for _, d := range devs {
		byName[d.Name] = d
	}
	// pdu-02 is known to an integration of its own, and it is offline.
	sites, _ := st.ListSites(ctx)
	it, err := st.CreateIntegration(ctx, store.Integration{SiteID: sites[0].ID, Name: "Other", Kind: "demo", BaseURL: "sim://local", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	report := func(state string, outlets ...store.LiveOutlet) {
		srv.ints.Live().ReplaceSuccess(it.ID, sites[0].ID, store.SnapshotPayload{
			Devices: []store.LiveDevice{{ExternalID: "pdu-02", Name: "pdu-02", State: state, OutletsUnread: len(outlets) == 0}},
			Outlets: outlets,
		})
	}
	outlet := func(on bool, seen time.Time) store.LiveOutlet {
		return store.LiveOutlet{DeviceExternalID: "pdu-02", Index: 1, RelayState: on, LastSeen: seen}
	}
	report("offline", outlet(true, time.Time{}))
	pdu, err := st.CreateDevice(ctx, store.Device{
		RackID: 1, Name: "pdu-02", Category: "pdu", UPosition: 12, UHeight: 1, IntegrationID: &it.ID, ExternalID: "pdu-02",
	}, []store.TemplatePort{{Idx: 1, Name: "Outlet 1", Kind: "power"}})
	if err != nil {
		t.Fatal(err)
	}
	outlets, _ := st.ListDevicePorts(ctx, pdu.ID)
	if err := st.PlugIn(ctx, 1, byName["compute-01"].ID, 0, outlets[0].ID); err != nil {
		t.Fatal(err)
	}

	inspector := func(name string) string { return fmt.Sprintf("/racks/1/devices/%d/inspector", byName[name].ID) }
	check := func(pages map[string]string) {
		t.Helper()
		for path, want := range pages {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			page := strings.Join(strings.Fields(html.UnescapeString(rec.Body.String())), " ")
			if !strings.Contains(page, want) {
				t.Errorf("%s: missing %q", path, want)
			}
			if strings.Contains(page, "Fed by") {
				t.Errorf("%s: counts a silent PDU as a feed", path)
			}
		}
	}
	check(map[string]string{
		inspector("pdu-01"):     "off? compute-01 may lose power: PSU 2 is on pdu-02, which doesn't answer.",
		inspector("compute-01"): "PSU 2 of compute-01 is on pdu-02, which doesn't answer.",
	})

	// It is there, but its outlets are from an earlier poll. That one was on then says nothing about now.
	now := time.Now()
	seen := now.Add(-50 * time.Hour)
	report("online", outlet(true, seen))
	byName["pdu-02"] = pdu
	check(map[string]string{
		inspector("pdu-01"):     "off? compute-01 may lose power: PSU 2 is on pdu-02, and nothing says now whether that outlet is on.",
		inspector("compute-01"): "PSU 2 of compute-01 is on pdu-02, which doesn't say now whether that outlet is on.",
		inspector("pdu-02"):     "pdu-02 doesn't say now which outlets are on. It last did " + views.Clock(seen, now) + ".",
	})
	check(map[string]string{inspector("compute-01"): "On when last seen " + views.Clock(seen, now)})
	report("online", outlet(true, now.Add(-time.Hour)), store.LiveOutlet{DeviceExternalID: "pdu-02", Index: 2, LastSeen: seen})
	check(map[string]string{inspector("pdu-02"): "It last did " + views.Clock(seen, now) + "."}) // outlet 1 was switched since
	report("online", outlet(false, seen))
	check(map[string]string{inspector("compute-01"): "PSU 2 of compute-01 is on an outlet that was switched off, and nothing says now whether it still is."})
	check(map[string]string{inspector("compute-01"): "pdu-02, Outlet 1 </div><div class=\"text-xs text-warn\">Off when last seen " + views.Clock(seen, now)})

	// Nobody has read the outlets yet, so nobody knows either.
	report("online")
	check(map[string]string{
		inspector("pdu-01"):     "off? compute-01 may lose power: PSU 2 is on pdu-02, and nothing says now whether that outlet is on.",
		inspector("compute-01"): "PSU 2 of compute-01 is on pdu-02, which doesn't say now whether that outlet is on.",
	})
	check(map[string]string{inspector("compute-01"): "Nothing says whether it's on"})
}

// The buttons of an outlet follow the switch for changes to machines, like those of a virtual machine.
func TestOutlet2FA(t *testing.T) {
	for _, asks := range []bool{false, true} {
		t.Run(fmt.Sprintf("switch %t", asks), func(t *testing.T) {
			e := newHomeEnv(t, true, nil)
			e.demoLab()
			devices, err := e.st.ListAllDevices(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			pdu := devices[slices.IndexFunc(devices, func(d store.Device) bool { return d.ExternalID == "demo-pdu-01" })]
			code := e.enable2FA()
			if !asks {
				if err := e.st.UpdateAuthPolicies(t.Context(), e.userID, store.AuthPolicyUpdate{TOTPOnLogin: true, TOTPOnUnlock: true, TOTPOnSensitive: true, IdleLockMinutes: 15}, code()); err != nil {
					t.Fatal(err)
				}
			}
			outlets := fmt.Sprintf(`hx-post="/actions/devices/%d/outlets/`, pdu.ID)
			for _, path := range []string{fmt.Sprintf("/racks/%d/devices/%d/inspector", pdu.RackID, pdu.ID), fmt.Sprintf("/racks/%d/fragment?face=front", pdu.RackID)} {
				forms := strings.Split(e.page(path), outlets)[1:]
				if len(forms) == 0 {
					t.Errorf("%s has no outlets", path)
				}
				for _, form := range forms {
					if tag, _, _ := strings.Cut(form, ">"); !strings.Contains(tag, fmt.Sprintf(`data-confirm-totp="%t"`, asks)) {
						t.Errorf("%s: a button doesn't say %t: %s", path, asks, tag)
					}
				}
			}
			for action, path := range map[string]string{"power_cycle_outlet": "power-cycle", "toggle_outlet": "toggle"} {
				path = fmt.Sprintf("/actions/devices/%d/outlets/10/%s", pdu.ID, path)
				form := url.Values{"state": {"off"}}
				if asks {
					for _, wrong := range []string{"", "000000"} {
						form.Set("totp_code", wrong)
						rec := e.do(http.MethodPost, path, form, "HX-Request")
						if told := rec.Header().Get("HX-Trigger"); rec.Code != http.StatusNoContent || !strings.Contains(told, "2FA") || !strings.Contains(told, `"isError":true`) {
							t.Errorf("%s with code %q: %d %s", path, wrong, rec.Code, told)
						}
					}
					if n := e.audited(action); n != 0 {
						t.Errorf("%s: %d went out without a code", path, n)
					}
					form.Set("totp_code", code())
				}
				e.do(http.MethodPost, path, form, "HX-Request")
				if n := e.audited(action); n != 1 {
					t.Errorf("%s: %d went out, want 1", path, n)
				}
			}
		})
	}
}

func TestDashboardCountsNetworkPortsOnly(t *testing.T) {
	srv, st, _ := newTestServer(t)
	devs, _ := st.ListRackDevices(t.Context(), 1)
	for _, d := range devs {
		want := map[string]int{"sw-core-24": 26, "pdu-01": 24}[d.Name]
		if want == 0 {
			continue
		}
		data := srv.resolveWidget(t.Context(), store.DashboardWidget{Kind: "device_ports", ConfigJSON: fmt.Sprintf(`{"device_id":%d}`, d.ID)})
		if len(data.PortList) != want {
			t.Errorf("%s: %d ports, want %d", d.Name, len(data.PortList), want)
		}
	}
}

func TestTemplateNamesItsPowerPorts(t *testing.T) {
	for category, want := range map[string]string{"server": "PSU 2", "nas": "PSU 2", "pdu": "Outlet 2", "ups": "Outlet 2"} {
		req := httptest.NewRequest(http.MethodPost, "/templates", strings.NewReader(url.Values{"category": {category}, "rj45_count": {"1"}, "power_count": {"2"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if err := req.ParseForm(); err != nil {
			t.Fatal(err)
		}
		ports := buildTemplatePortsFromForm(req)
		if len(ports) != 3 || ports[2].Name != want || ports[2].Kind != "power" {
			t.Errorf("%s: ports = %+v, want the last one to be %s", category, ports, want)
		}
	}
}
