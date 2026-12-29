package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestCableRefusesPowerToEthernet(t *testing.T) {
	t.Parallel()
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

	// The same goes for the port at the end of a cable.
	rec = e.do(http.MethodPost, fmt.Sprintf("/racks/%d/devices/%d/ports/%s/update", rk.ID, dev.ID, id(1)), url.Values{"kind": {"rj45"}, "from": {"port"}}, "HX-Request")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "take the cable off PSU 1 before you change its connector") {
		t.Fatalf("change the connector: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSuggestedCableTypes(t *testing.T) {
	t.Parallel()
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
		got := srv.computeSuggestedRackCables(srv.netDevicesOf(devs, map[int64][]store.DevicePort{
			1: {{ID: 1, PortIdx: lk.PortAIdx, Kind: tc.kindA}},
			2: {{ID: 2, PortIdx: lk.PortBIdx, Kind: tc.kindB}},
		}), 0, nil)
		if tc.want == "" && len(got) == 0 {
			continue
		}
		if len(got) != 1 || got[0].CableType != tc.want {
			t.Errorf("%s to %s: got %+v, want %q", tc.kindA, tc.kindB, got, tc.want)
		}
	}
}
