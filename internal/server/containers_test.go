package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/fleet"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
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

// The containers of a machine show up wherever the machine does.
func TestContainersOfAMachine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dialer := &stubDialer{fn: func(_ context.Context, target bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
			if cmd != fleet.TendBinaryPackage+" containers --json" {
				return bpssh.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
			}
			if target.Address == "new.invalid" {
				return bpssh.ExecResult{Stdout: `{"schema_version":2,"status":"not_allowed"}`}, nil
			}
			name, _, _ := strings.Cut(target.Address, ".")
			return bpssh.ExecResult{Stdout: fmt.Sprintf(`{"schema_version":2,"status":"ok","containers":[{"name":"%s-app","image":"private/image","state":"running","status":"Up 3 days","ports":"0.0.0.0:4711->80/tcp"}]}`, name)}, nil
		}}
		e := newHomeEnvWith(t, config.Config{SecureCookies: true, FleetPollInterval: 24 * time.Hour}, dialer)
		site, err := e.st.CreateSite(t.Context(), "Lab", "lab", "")
		if err != nil {
			t.Fatal(err)
		}
		rack, err := e.st.CreateRack(t.Context(), store.Rack{SiteID: site.ID, Name: "Rack", UHeight: 12})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := e.st.CreateRack(t.Context(), store.Rack{SiteID: site.ID, Name: "Plan", UHeight: 12, Mode: "blueprint"})
		if err != nil {
			t.Fatal(err)
		}
		device := func(rackID int64, name string, u int) store.Device {
			d, err := e.st.CreateDevice(t.Context(), store.Device{RackID: rackID, Name: name, Category: "server", UPosition: u, UHeight: 1, Face: "front"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			return d
		}
		linked, named, other, planned := device(rack.ID, "Tower", 1), device(rack.ID, "Named", 2), device(rack.ID, "other", 3), device(plan.ID, "named", 1)
		machine := func(name string, deviceID *int64) store.ManagedHost {
			return e.add(store.ManagedHostWithStatus{
				Host:     store.ManagedHost{Name: name, Address: name + ".invalid", SSHUser: "ops", Enabled: true, DeviceID: deviceID},
				Snapshot: &store.ManagedHostSnapshot{Reachable: true, TendVersion: "0.7.0"},
			})
		}
		first := machine("linked", &linked.ID)
		machine("named", nil)
		machine("guest", nil)
		refused := machine("new", nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go e.srv.fleet.Start(ctx)
		time.Sleep(61 * time.Second)
		synctest.Wait()

		apps := func(page string) string {
			var out []string
			for _, name := range []string{"linked", "named", "guest"} {
				if strings.Contains(page, name+"-app") {
					out = append(out, name)
				}
			}
			return strings.Join(out, " ")
		}
		get := func(path string) string {
			t.Helper()
			rec := e.do(http.MethodGet, path, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
			}
			return rec.Body.String()
		}
		for d, want := range map[*store.Device]string{&linked: "linked", &named: "named", &other: "", &planned: ""} {
			if got := apps(get(fmt.Sprintf("/racks/%d/devices/%d/inspector", d.RackID, d.ID))); got != want {
				t.Errorf("%s in rack %d has the containers of %q, want %q", d.Name, d.RackID, got, want)
			}
		}
		page := get(fmt.Sprintf("/machines/%d", first.ID))
		for _, want := range []string{"linked-app", "private/image", "Published: 4711 → 80", "Up 3 days"} {
			if !strings.Contains(page, want) {
				t.Errorf("the page of the machine lacks %q", want)
			}
		}
		if page := get(fmt.Sprintf("/machines/%d", refused.ID)); !strings.Contains(page, "connect the machine again under Settings") {
			t.Error("a machine that refuses doesn't say what to do")
		}

		dash, err := e.st.CreateDashboard(t.Context(), store.Dashboard{Name: "Wall", IsPublic: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.CreateDashboardWidget(t.Context(), store.DashboardWidget{DashboardID: dash.ID, Title: "Containers", Kind: "containers"}); err != nil {
			t.Fatal(err)
		}
		e.cookie = nil
		wall := get("/d/wall")
		if got := apps(wall); got != "linked named guest" {
			t.Errorf("the wall shows the containers of %q", got)
		}
		if strings.Contains(wall, "private/image") || strings.Contains(wall, "4711") || strings.Contains(wall, "invalid") {
			t.Error("the wall shows an image, a port or an address")
		}
	})
}

// Containers don't run on in a virtual machine that is stopped, and a wall hears about a new name.
func TestContainersOfAStoppedGuest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var asked atomic.Int32
		dialer := &stubDialer{fn: func(context.Context, bpssh.Target, string, bpssh.ExecOptions) (bpssh.ExecResult, error) {
			if asked.Add(1) > 1 {
				return bpssh.ExecResult{Stdout: `{"schema_version":2,"status":"no_answer"}`}, nil
			}
			return bpssh.ExecResult{Stdout: `{"schema_version":2,"status":"ok","containers":[{"name":"shop","image":"shop","state":"running","status":"Up 3 days"}]}`}, nil
		}}
		e := newHomeEnvWith(t, config.Config{SecureCookies: true, FleetPollInterval: 24 * time.Hour}, dialer)
		demo, node := e.demoLab()
		h := e.add(store.ManagedHostWithStatus{
			Host: store.ManagedHost{Name: "harbor", Address: "harbor.invalid", SSHUser: "ops", Enabled: true,
				Guest: &store.GuestRef{IntegrationID: demo.ID, VMID: 101}},
			Snapshot: &store.ManagedHostSnapshot{Reachable: true, TendVersion: "0.7.0"},
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go e.srv.fleet.Start(ctx)
		time.Sleep(61 * time.Second)
		synctest.Wait()

		pages := []string{fmt.Sprintf("/machines/%d", h.ID), fmt.Sprintf("/racks/%d/devices/%d/inspector", node.RackID, node.ID)}
		for _, path := range pages {
			if page := e.page(path); !strings.Contains(page, "Up 3 days") {
				t.Errorf("%s doesn't show the container", path)
			}
		}
		stopped := func() {
			t.Helper()
			if cs, problem := e.srv.machineContainers(h); len(cs) != 1 || !cs[0].Stale || problem != "" {
				t.Errorf("in a stopped virtual machine: %+v, %q", cs, problem)
			}
		}
		e.srv.ints.Live().ReplaceSuccess(demo.ID, demo.SiteID, store.SnapshotPayload{
			Guests: []store.LiveGuest{{IntegrationID: demo.ID, NodeName: "pve-01", VMID: 101, Name: "apps-01", Status: "stopped"}},
		})
		stopped()
		if page := e.page(pages[0]); strings.Contains(page, "Up 3 days") || !strings.Contains(page, "ot seen lately") {
			t.Error("the page of the machine shows a container that runs in a stopped virtual machine")
		}
		time.Sleep(6 * time.Minute) // Docker is asked again, and doesn't answer
		synctest.Wait()
		if _, problem := e.srv.fleet.Docker(h); problem == "" {
			t.Error("Docker wasn't asked again")
		}
		stopped()

		ch, stop, err := e.srv.broker.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		e.post(fmt.Sprintf("/fleet/hosts/%d/update", h.ID), url.Values{"name": {"port"}, "address": {h.Address}, "ssh_user": {h.SSHUser}, "enabled": {"1"}})
		live := false
		for len(ch) > 0 {
			live = live || (<-ch).Topic == "live"
		}
		if !live {
			t.Error("nobody tells the walls about the new name")
		}
	})
}

func TestMachinesOn(t *testing.T) {
	one, two := int64(1), int64(2)
	hosts := []store.ManagedHost{{Name: "linked", DeviceID: &one}, {Name: "Tower"}, {Name: "elsewhere", DeviceID: &two}, {Name: "apps"},
		{Name: "vm", Guest: &store.GuestRef{IntegrationID: 1, VMID: 100}}, {Name: "web"}}
	guests := []store.LiveGuest{{Name: "Apps", Status: "running"}, {Name: "elsewhere", Status: "running"}}
	for _, tt := range []struct {
		name   string
		device store.Device
		guests []store.LiveGuest
		want   string
	}{
		{"a link counts more than the name", store.Device{ID: 1, Name: "tower"}, nil, "linked"},
		{"the same name", store.Device{ID: 3, Name: "tower"}, nil, "Tower"},
		{"the name of a machine linked to another device", store.Device{ID: 3, Name: "elsewhere"}, nil, ""},
		{"guests", store.Device{ID: 3, Name: "node"}, guests, "apps"},
		{"guests of a linked machine", store.Device{ID: 1, Name: "node"}, guests, "linked apps"},
		{"a linked guest of another name", store.Device{ID: 3, Name: "node"}, []store.LiveGuest{{IntegrationID: 1, VMID: 100, Name: "web", Status: "running"}}, "vm"},
		{"a guest of the same name in another cluster", store.Device{ID: 3, Name: "node"}, []store.LiveGuest{{IntegrationID: 2, VMID: 100, Name: "vm", Status: "running"}}, ""},
		{"a device named like a machine that is a guest", store.Device{ID: 3, Name: "vm"}, nil, ""},
		{"a stopped copy", store.Device{ID: 3, Name: "node"}, []store.LiveGuest{{Name: "apps", Status: "stopped"}}, ""},
	} {
		var got []string
		for _, h := range machinesOn(tt.device, tt.guests, hosts) {
			got = append(got, h.Name)
		}
		if strings.Join(got, " ") != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}
