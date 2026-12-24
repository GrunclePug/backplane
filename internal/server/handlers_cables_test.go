package server

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestCableRefusesPowerToEthernet(t *testing.T) {
	e := newHomeEnv(t, false, nil)
	ctx := t.Context()
	site, err := e.st.CreateSite(ctx, "Home", "", "")
	if err != nil {
		t.Fatal(err)
	}
	rk, err := e.st.CreateRack(ctx, store.Rack{SiteID: site.ID, Name: "Media", UHeight: 12, DepthMM: 900})
	if err != nil {
		t.Fatal(err)
	}
	dev, err := e.st.CreateDevice(ctx, store.Device{RackID: rk.ID, Name: "box", Category: "server", UPosition: 1, UHeight: 1}, []store.TemplatePort{
		{Idx: 1, Name: "LAN", Kind: "rj45"},
		{Idx: 2, Name: "PSU 1", Kind: "power"},
		{Idx: 3, Name: "PSU 2", Kind: "power"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ports, _ := e.st.ListDevicePorts(ctx, dev.ID)
	id := func(i int) string { return strconv.FormatInt(ports[i].ID, 10) }
	cables := fmt.Sprintf("/racks/%d/cables", rk.ID)

	rec := e.do(http.MethodPost, cables, url.Values{"port_a_id": {id(1)}, "port_b_id": {id(0)}, "cable_type": {"cat6"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "a power port only connects to another power port") {
		t.Fatalf("power to ethernet: %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, cables, url.Values{"port_a_id": {id(1)}, "port_b_id": {id(2)}, "cable_type": {"power"}})
	if rec.Code != http.StatusCreated {
		t.Fatalf("power to power: %d %s", rec.Code, rec.Body.String())
	}
	list, _ := e.st.ListRackCables(ctx, rk.ID)
	if len(list) != 1 {
		t.Fatalf("got %d cables, want 1", len(list))
	}

	// The cable editor says why, and keeps the cable as it was.
	update := fmt.Sprintf("%s/%d/update", cables, list[0].ID)
	rec = e.do(http.MethodPost, update, url.Values{"cable_type": {"cat6"}}, "HX-Request")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "power ports need a power cable") {
		t.Fatalf("edit the type: %d %s", rec.Code, rec.Body.String())
	}
	// Patch mode moves one end and shows the reply as it is.
	rec = e.do(http.MethodPost, update, url.Values{"from_port_id": {id(2)}, "to_port_id": {id(0)}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "a power port only connects to another power port") {
		t.Fatalf("move an end: %d %s", rec.Code, rec.Body.String())
	}
	if got, _ := e.st.GetCableInRack(ctx, rk.ID, list[0].ID); got.PortBID != ports[2].ID || got.CableType != "power" {
		t.Fatalf("a refused edit changed the cable: %+v", got)
	}
}

func TestSuggestedCableTypes(t *testing.T) {
	srv, _, _ := newTestServer(t)
	links := srv.ints.Live().ListAllLinks()
	if len(links) == 0 {
		t.Fatal("the demo has no neighbour links")
	}
	lk := links[0]
	intID := lk.IntegrationID
	devs := []store.Device{
		{ID: 1, IntegrationID: &intID, ExternalID: lk.DeviceAExtID},
		{ID: 2, IntegrationID: &intID, ExternalID: lk.DeviceBExtID},
	}
	for _, tc := range []struct{ kindA, kindB, want string }{
		{"rj45", "rj45", "cat6a"}, // the demo links run at 10G, still copper
		{"sfp_plus", "rj45", "cat6a"},
		{"keystone", "sfp28", "cat6a"},
		{"sfp_plus", "sfp_plus", "dac"},
		{"qsfp28", "sfp28", "dac"}, // as an import may spell it
		{"rj45", "Power", ""},
	} {
		got := srv.computeSuggestedRackCables(devs, map[int64][]store.DevicePort{
			1: {{ID: 1, PortIdx: lk.PortAIdx, Kind: tc.kindA}},
			2: {{ID: 2, PortIdx: lk.PortBIdx, Kind: tc.kindB}},
		}, nil)
		if tc.want == "" && len(got) == 0 {
			continue
		}
		if len(got) != 1 || got[0].CableType != tc.want {
			t.Errorf("%s to %s: got %+v, want %q", tc.kindA, tc.kindB, got, tc.want)
		}
	}
}

func TestDepthAndTransceiverWarnings(t *testing.T) {
	e := newHomeEnv(t, false, nil)
	ctx := t.Context()
	site, err := e.st.CreateSite(ctx, "Home", "", "")
	if err != nil {
		t.Fatal(err)
	}
	rk, err := e.st.CreateRack(ctx, store.Rack{SiteID: site.ID, Name: "Depth", UHeight: 12, DepthMM: 900})
	if err != nil {
		t.Fatal(err)
	}
	mount := func(name string, u, depth int, face, kind string) store.Device {
		t.Helper()
		d, err := e.st.CreateDevice(ctx, store.Device{RackID: rk.ID, Name: name, Category: "server", UPosition: u, UHeight: 1, DepthMM: depth, Face: face},
			[]store.TemplatePort{{Idx: 1, Name: "P1", Kind: kind}})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	srv, psu := mount("srv", 5, 680, "front", "sfp_plus"), mount("psu", 9, 300, "rear", "rj45")
	rack := fmt.Sprintf("/racks/%d", rk.ID)
	device := func(d store.Device) string { return fmt.Sprintf("%s/devices/%d", rack, d.ID) }
	const clash = "srv (680 mm) and psu behind it (300 mm) need 980 mm. The rack is 900 mm deep."

	// Moving behind the server works, and says that it doesn't fit.
	rec := e.do(http.MethodPost, device(psu)+"/move", url.Values{"u_position": {"4"}, "face": {"rear"}})
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("move to a free unit: %d %q", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, device(psu)+"/move", url.Values{"u_position": {"5"}, "face": {"rear"}})
	if rec.Code != http.StatusOK || rec.Body.String() != clash {
		t.Fatalf("move behind the server: %d %q", rec.Code, rec.Body.String())
	}
	// It still doesn't after a move to another unit of a deep device, and says so again.
	if rec := e.do(http.MethodPost, device(psu)+"/move", url.Values{"u_position": {"5"}, "face": {"rear"}}); rec.Body.String() != clash {
		t.Fatalf("a move that settles nothing: %d %q", rec.Code, rec.Body.String())
	}
	for _, page := range []string{device(psu) + "/inspector", device(srv) + "/inspector", rack + "/overview/inspector"} {
		if rec := e.do(http.MethodGet, page, nil); !strings.Contains(rec.Body.String(), clash) {
			t.Errorf("%s doesn't show the clash", page)
		}
	}

	// The open overview follows a move through the refresh of the rack.
	if rec := e.do(http.MethodGet, rack+"/fragment", nil); !strings.Contains(rec.Body.String(), `id="rack-depth-clashes" hx-swap-oob`) || !strings.Contains(rec.Body.String(), clash) {
		t.Error("the refresh of the rack doesn't bring the clash to the overview")
	}

	// Mounting behind a deep device, and swapping one in front of it.
	tmpl, err := e.st.CreateDeviceTemplate(ctx, store.DeviceTemplate{Manufacturer: "Test", Model: "Deep box", Category: "server", UHeight: 1, DepthMM: 400})
	if err != nil {
		t.Fatal(err)
	}
	rec = e.do(http.MethodPost, rack+"/devices/from-template", url.Values{"template_id": {strconv.FormatInt(tmpl.ID, 10)}, "name": {"box"}, "u_position": {"12"}, "face": {"rear"}})
	if rec.Code != http.StatusCreated || rec.Body.Len() != 0 {
		t.Fatalf("mount with room: %d %q", rec.Code, rec.Body.String())
	}
	light := mount("light", 12, 100, "front", "rj45")
	mount("long", 10, 700, "front", "rj45")
	rec = e.do(http.MethodPost, rack+"/devices/from-template", url.Values{"template_id": {strconv.FormatInt(tmpl.ID, 10)}, "name": {"box2"}, "u_position": {"10"}, "face": {"rear"}})
	if rec.Code != http.StatusCreated || rec.Body.String() != "long (700 mm) and box2 behind it (400 mm) need 1100 mm. The rack is 900 mm deep." {
		t.Fatalf("mount behind a deep device: %d %q", rec.Code, rec.Body.String())
	}
	devs, _ := e.st.ListRackDevices(ctx, rk.ID)
	long := devs[slices.IndexFunc(devs, func(d store.Device) bool { return d.Name == "long" })]
	rec = e.do(http.MethodPost, device(light)+"/move", url.Values{"swap_with": {strconv.FormatInt(long.ID, 10)}, "face": {"front"}})
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "long (700 mm) and box behind it (400 mm)") || strings.Contains(rec.Body.String(), "box2") {
		t.Fatalf("swap: %d %q", rec.Code, rec.Body.String())
	}

	// Correcting the depth settles it.
	rec = e.do(http.MethodPost, device(srv)+"/update", url.Values{"name": {"srv"}, "depth_mm": {"500"}}, "HX-Request")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "The rack is") {
		t.Fatalf("set the depth: %d, still shows the clash", rec.Code)
	}
	// Growing over the unit behind brings it back.
	if rec := e.do(http.MethodPost, device(srv)+"/update", url.Values{"name": {"srv"}, "depth_mm": {"680"}, "u_position": {"6"}}, "HX-Request"); strings.Contains(rec.Body.String(), "The rack is") {
		t.Fatal("a clash without a shared unit")
	}
	if rec := e.do(http.MethodPost, device(srv)+"/resize", url.Values{"delta": {"1"}}, "HX-Request"); !strings.Contains(rec.Body.String(), clash) {
		t.Fatalf("resize over the unit behind: %d, no warning", rec.Code)
	}

	// A neighbour that a resize pushes down into a clash is named too.
	below, deep := mount("below", 4, 700, "front", "rj45"), mount("deep", 3, 400, "rear", "rj45")
	rec = e.do(http.MethodPost, device(srv)+"/resize", url.Values{"delta": {"1"}}, "HX-Request")
	if pushed, _ := e.st.GetDevice(ctx, below.ID); pushed.UPosition != deep.UPosition {
		t.Fatalf("below is at U%d, want U%d", pushed.UPosition, deep.UPosition)
	}
	if !strings.Contains(rec.Body.String(), "below (700 mm) and deep behind it (400 mm)") {
		t.Error("the resize doesn't mention the neighbour it pushed into a clash")
	}

	// Copper into a cage works with a transceiver.
	port := func(d store.Device) string {
		ports, _ := e.st.ListDevicePorts(ctx, d.ID)
		return strconv.FormatInt(ports[0].ID, 10)
	}
	rec = e.do(http.MethodPost, rack+"/cables", url.Values{"port_a_id": {port(srv)}, "port_b_id": {port(psu)}, "cable_type": {"cat6a"}})
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), "needs an RJ45 transceiver") {
		t.Fatalf("copper to a cage: %d %q", rec.Code, rec.Body.String())
	}
	cables, _ := e.st.ListRackCables(ctx, rk.ID)
	// Moving the cage end to a jack drops the hint, moving it back brings it again.
	update := fmt.Sprintf("%s/cables/%d/update", rack, cables[0].ID)
	rec = e.do(http.MethodPost, update, url.Values{"from_port_id": {port(srv)}, "to_port_id": {port(light)}})
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("move to a jack: %d %q", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, update, url.Values{"from_port_id": {port(light)}, "to_port_id": {port(srv)}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "needs an RJ45 transceiver") {
		t.Fatalf("move to a cage: %d %q", rec.Code, rec.Body.String())
	}
	rec = e.do(http.MethodPost, update, url.Values{"from_port_id": {port(psu)}, "to_port_id": {port(light)}})
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("move the other end: %d %q, want no second hint", rec.Code, rec.Body.String())
	}
	if rec := e.do(http.MethodGet, fmt.Sprintf("%s/cables/%d/inspector", rack, cables[0].ID), nil); !strings.Contains(rec.Body.String(), "needs an RJ45 transceiver") {
		t.Error("the cable editor doesn't say what the cable needs")
	}
}
