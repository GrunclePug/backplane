package server

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func tagged(tags string) func(*store.ManagedHostWithStatus) {
	return func(h *store.ManagedHostWithStatus) { h.Host.Tags = tags }
}

func onDevice(id int64) func(*store.ManagedHostWithStatus) {
	return func(h *store.ManagedHostWithStatus) { h.Host.DeviceID = &id }
}

func arcusProfile(name string) func(*store.ManagedHostWithStatus) {
	return snap(func(s *store.ManagedHostSnapshot) {
		s.StatusJSON = fmt.Sprintf(`{"schema_version":1,"profiles":[{"name":"laptop","on":false},{"name":"server","on":true},{"name":%q,"on":true}]}`, name)
	})
}

func TestUpdateButtons(t *testing.T) {
	show := func(d views.HomeData) string {
		var out []string
		for _, u := range d.Updates {
			out = append(out, fmt.Sprintf("%s %v %s", u.Title, u.HostIDs, u.Detail))
		}
		return strings.Join(out, " | ")
	}
	for _, tt := range []struct {
		name string
		in   homeInput
		want string
	}{
		{"no machines", input(), ""},
		{"servers only", input(box(1, "nas", nightly, packages(3)), box(2, "box")), "Update all [1 2] 3 updates on nas. Checks and updates box too."},
		{"safe leaves out laptops and desktops", input(
			box(1, "nas", nightly, packages(3)), box(2, "pc", tagged("Desktop, arch"), packages(4)), box(3, "travel", arcusProfile("laptop"), packages(5)), box(4, "idle")),
			"Update all [1 2 3 4] 12 updates on nas, pc and travel. Checks and updates idle too. | Update safe [1 4] Servers only. 3 updates on nas. Checks and updates idle too."},
		{"a tag wins over a profile", input(box(1, "attic", tagged("server"), arcusProfile("laptop"), packages(1)), box(2, "pc", arcusProfile("pc"))),
			"Update all [1 2] 1 update on attic. Checks and updates pc too. | Update safe [1] Servers only. 1 update on attic."},
		{"a word in a profile counts", input(box(1, "nas", arcusProfile("buildbox"), packages(1)), box(2, "office", arcusProfile("work-laptop"))),
			"Update all [1 2] 1 update on nas. Checks and updates office too. | Update safe [1] Servers only. 1 update on nas."},
		{"many have nothing new", input(box(1, "nas", packages(1)), box(2, "a"), box(3, "b"), box(4, "c")),
			"Update all [1 2 3 4] 1 update on nas. Checks and updates three others too."},
		{"nothing new", input(box(1, "nas"), box(2, "pc", tagged("pc"))),
			"Update all [1 2] Nothing new at the last check. | Update safe [1] Servers only. Nothing new at the last check."},
		{"no server at all", input(box(1, "pc", tagged("pc"), packages(1))),
			"Update all [1] 1 update on pc. | Update safe [] Servers only. None can be updated right now."},
		{"only what can run", input(box(1, "nas", packages(1), gone(time.Hour)), box(2, "pve", proxmox, packages(8)), box(3, "busy", job("tend_run", "running")), box(4, "lost", lostTouch, packages(1))),
			"Update all [] None can be updated right now."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := show(buildHome(tt.in)); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestPlaceHome(t *testing.T) {
	in := input(
		box(1, "harbor", packages(2)), // a guest, by its name
		box(2, "forge", onDevice(14), packages(1)),
		box(3, "travel", tagged("laptop")),
		box(4, "node", onDevice(13)),
		box(5, "pi", onDevice(17)),
		box(6, "draft", onDevice(20)), // on a planned rack
		box(7, "Attic"),               // on the device of the same name
		box(8, "Kiosk"),               // on a screen
		box(9, "attic-vm"),            // a guest of a device on a shelf
	)
	in.systems = []integrations.System{
		{IntegrationID: 7, Product: integrations.ProductTrueNAS, Name: "vault", Installed: "25.10.1", Asked: homeNow, Answered: homeNow},
		{IntegrationID: 8, Product: integrations.ProductProxmox, Name: "node", Installed: "9.1", Version: "9.2", Asked: homeNow, Answered: homeNow},
		{IntegrationID: 9, Product: integrations.ProductProxmox, Name: "elsewhere", Installed: "9.2", Asked: homeNow, Answered: homeNow},
		{IntegrationID: 9, Product: integrations.ProductProxmox, Name: "second", Installed: "9.2", Asked: homeNow, Answered: homeNow},
	}
	data := buildHome(in)
	nas, pve, two, shelf := int64(7), int64(8), int64(9), int64(16)
	placeHome(&data, homeRoom{
		hosts: in.hosts, systems: in.systems,
		racks: []store.Rack{
			{ID: 1, Name: "Closet", UHeight: 16, Mode: "live"},
			{ID: 2, Name: "Plan", UHeight: 4, Mode: "blueprint"},
			{ID: 3, Name: "Not connected", UHeight: 4, Mode: "live"},
			{ID: 4, Name: "Shed", UHeight: 3, Mode: "live"},
		},
		devices: []store.Device{
			{ID: 10, RackID: 1, Name: "kiosk", Category: "monitor", UPosition: 15, UHeight: 2, Face: "front"},
			{ID: 11, RackID: 1, Name: "switch", Category: "switch", UPosition: 14, UHeight: 1, Face: "front"},
			{ID: 12, RackID: 1, Name: "vault", Category: "nas", UPosition: 10, UHeight: 2, Face: "full", IntegrationID: &nas, ExternalID: "x"},
			{ID: 13, RackID: 1, Name: "node", Category: "server", UPosition: 9, UHeight: 1, Face: "front", IntegrationID: &pve, ExternalID: "node"},
			{ID: 14, RackID: 1, Name: "forge", Category: "server", UPosition: 8, UHeight: 1, Face: "front"},
			{ID: 15, RackID: 1, Name: "behind", Category: "pdu", UPosition: 7, UHeight: 1, Face: "rear"},
			{ID: 16, RackID: 1, Name: "shelf", Category: "shelf", UPosition: 1, UHeight: 2, Face: "front"},
			{ID: 17, RackID: 1, Name: "pi", Category: "server", ParentDeviceID: &shelf, UHeight: 1},
			{ID: 20, RackID: 2, Name: "draft", Category: "server", UPosition: 1, UHeight: 1, Face: "front"},
			{ID: 30, RackID: 3, Name: "later", Category: "server", UPosition: 1, UHeight: 1, Face: "front"},
			{ID: 41, RackID: 4, Name: "elsewhere", Category: "server", UPosition: 3, UHeight: 1, Face: "front", IntegrationID: &two, ExternalID: "second"},
			{ID: 42, RackID: 4, Name: "ap", Category: "ap", UPosition: 2, UHeight: 1, Face: "front", IntegrationID: &nas},
			{ID: 40, RackID: 4, Name: "attic", Category: "server", UPosition: 1, UHeight: 1, Face: "front"},
		},
		live: store.RackLiveState{
			Devices: map[int64]store.LiveDevice{11: {State: "offline"}, 12: {Kind: "truenas_host", State: "online"}, 13: {Name: "node", State: "online"}, 42: {State: "online", Stale: true}},
			Guests:  map[int64][]store.LiveGuest{13: {{Name: "Harbor"}, {Name: "unknown"}}, 17: {{Name: "attic-vm"}}},
			Pools:   map[int64][]store.LivePool{12: {{PoolName: "tank", Status: "DEGRADED"}}},
		},
	})
	var show func(u views.HomeUnit) string
	show = func(u views.HomeUnit) string {
		out := fmt.Sprintf("%s %d %s %s %s", u.Kind, u.Height, u.Name, u.Icon, u.Status)
		if u.Machine != nil {
			out += " +machine"
		}
		if u.System != nil {
			out += " +system"
		}
		for _, sub := range slices.Concat(u.Guests, u.Hosted) {
			out += " (" + show(sub) + ")"
		}
		return strings.Join(strings.Fields(out), " ")
	}
	var got []string
	for _, r := range data.Racks {
		got = append(got, r.Name)
		for _, u := range r.Units {
			got = append(got, show(u))
		}
	}
	got = append(got, "beside")
	for _, u := range data.Beside {
		got = append(got, show(u))
	}
	want := []string{
		"Closet",
		"monitor 2 Kiosk ok Up to date +machine",
		"switch 1 switch bad Offline",
		"gap 2",
		"nas 2 vault bad Storage pool tank has a problem +system",
		"server 1 node wait 9.1, 9.2 is out +machine +system (0 harbor wait 2 updates ready +machine)",
		"server 1 forge wait 1 update ready +machine",
		"gap 5",
		"shelf 2 shelf (server 1 pi ok Up to date +machine (0 attic-vm ok Up to date +machine))",
		"Shed",
		"server 1 second ok 9.2 +system",
		"ap 1 ap off State unknown",
		"server 1 Attic ok Up to date +machine",
		"beside",
		"0 travel ok Up to date +machine",
		"0 draft ok Up to date +machine",
		"0 elsewhere ok 9.2 +system",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var page strings.Builder
	if err := views.HomeLive(data).Render(t.Context(), &page); err != nil {
		t.Fatal(err)
	}
	for _, h := range in.hosts {
		if n := strings.Count(page.String(), fmt.Sprintf(`id="machine-%d"`, h.Host.ID)); n != 1 {
			t.Errorf("%s is drawn %d times", h.Host.Name, n)
		}
	}
}

func TestLately(t *testing.T) {
	ago := func(d time.Duration) *time.Time { return ptr(homeNow.Add(-d)) }
	in := input(box(1, "pc"), box(2, "nas"))
	in.runs = map[int64]store.HostRuns{
		1: {LastSucceeded: &store.FleetJob{StartedAt: ago(26 * time.Hour), FinishedAt: ago(25 * time.Hour)}, Last: &store.FleetJob{Status: "failed", FinishedAt: ago(2 * time.Hour)}},
		2: {LastSucceeded: &store.FleetJob{Actor: store.ActorSchedule, StartedAt: ago(4 * time.Hour), FinishedAt: ago(4*time.Hour - 6*time.Minute)}},
	}
	in.actions = []store.FleetJob{
		{Kind: "tend_approve_aur", Status: "succeeded", TargetRef: "demo@" + shaA, FinishedAt: ago(time.Hour)},
		{Kind: "tend_restart_service", Status: "succeeded", TargetRef: "media", HostName: "nas", FinishedAt: ago(15 * 24 * time.Hour)}, // too long ago
		{Kind: "tend_restart_service", Status: "failed", TargetRef: "media", HostName: "nas", FinishedAt: ago(time.Hour)},
	}
	var got []string
	for _, l := range buildHome(in).Lately {
		got = append(got, l.Text)
	}
	want := []string{"Approved demo", "The update of pc failed", "nas updated itself in 6 minutes", "pc updated in 60 minutes"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
