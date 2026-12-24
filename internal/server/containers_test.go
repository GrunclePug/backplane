package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestContainersOfAHost(t *testing.T) {
	t.Parallel()
	srv, st, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	get := func(path string, cookies ...*http.Cookie) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	devices, err := st.ListRackDevices(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	device := func(externalID string) store.Device {
		i := slices.IndexFunc(devices, func(d store.Device) bool { return d.ExternalID == externalID })
		if i < 0 {
			t.Fatalf("no device %s", externalID)
		}
		return devices[i]
	}
	nas, pve := device("demo-nas-01"), device("demo-pve-01")

	nasPage := fmt.Sprintf("/racks/1/devices/%d/inspector", nas.ID)
	page := get(nasPage, cookie)
	for _, want := range []string{"4 of 5 running", "jellyfin/jellyfin:10.11", "Published: 8384, 22000, 22000/udp", "Not healthy yet", "Stopped"} {
		if !strings.Contains(page, want) {
			t.Errorf("the inspector lacks %q", want)
		}
	}
	if strings.Contains(get(fmt.Sprintf("/racks/1/devices/%d/inspector", pve.ID), cookie), ">Containers<") {
		t.Error("a host without containers lists them")
	}

	// On a wall, a tile gives names and states and keeps the rest to itself.
	dash, err := st.CreateDashboard(t.Context(), store.Dashboard{Name: "Wall", IsPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, config := range []string{"{}", fmt.Sprintf(`{"device_id":%d}`, nas.ID), fmt.Sprintf(`{"device_id":%d}`, pve.ID)} {
		if _, err := st.CreateDashboardWidget(t.Context(), store.DashboardWidget{DashboardID: dash.ID, Title: "Containers", Kind: "containers", ConfigJSON: config}); err != nil {
			t.Fatal(err)
		}
	}
	wall := get("/d/wall")
	if n := strings.Count(wall, "syncthing"); n != 2 {
		t.Errorf("%d of 2 tiles show the container", n)
	}
	if n := strings.Count(wall, "No containers found yet."); n != 1 {
		t.Errorf("%d tiles are empty, want the one of the host without containers", n)
	}
	for _, private := range []string{"syncthing/syncthing", "22000"} {
		if strings.Contains(wall, private) {
			t.Errorf("the wall shows %q", private)
		}
	}

	if err := st.SetRackMode(t.Context(), 1, "blueprint"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(get(nasPage, cookie), ">Containers<") {
		t.Error("a blueprint shows live containers")
	}
	if n := strings.Count(get("/d/wall"), "syncthing"); n != 1 {
		t.Errorf("%d tiles show the container of a blueprint's device, want only the one of every host", n)
	}
}
