package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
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
