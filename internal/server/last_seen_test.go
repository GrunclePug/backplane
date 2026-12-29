package server

import (
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// Where a port was connected earlier only counts as long as nothing newer says otherwise.
func TestNeighboursFromBefore(t *testing.T) {
	before := time.Now().Add(-time.Hour)
	for _, tc := range []struct{ name, old, now, want string }{
		// "the nas" cases: it reports a port that the rack doesn't have.
		{"nothing newer", "far Port 2", "", "far 2 to sw 1: unsure 1000"},
		{"the other end still sees it", "far Port 2", "sw Port 1", "far 2 to sw 1: live 1000"},
		{"the other end still sees it, but not on which port", "far Port 2", "sw ", "far 2 to sw 1: live 1000 on old ports"},
		{"only the other end knows its port", "far ", "sw ", "far 2 to sw 1: live 1000 on old ports"},
		{"the other end sees another device", "far Port 2", "nas ", "far 2 to nas 0: live 1000"},
		{"both ports are from before", "far ", "", "far 0 to sw 1: unsure 1000"},
		{"the nas says that it is on the port", "far ", "sw ", "far 2 to sw 0: live 1000, nas 0 to sw 1: live 1000"},
		{"something else is on the port", "nas eno1", "sw Port 1", "far 2 to sw 1: live 1000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newNetEnv(t)
			unifi, snmp := e.integration("unifi", "unifi"), e.integration("far", "snmp")
			// In two racks, so that a missing cable doesn't matter.
			e.mount(e.rack("Here"), store.Device{Name: "sw", Category: "switch", IntegrationID: &unifi, ExternalID: "sw"}, portNames("Port %d", 4)...)
			there := e.rack("There")
			e.mount(there, store.Device{Name: "far", Category: "switch", IntegrationID: &snmp, ExternalID: "far"}, portNames("Port %d", 4)...)
			e.mount(e.rack("Elsewhere"), store.Device{Name: "nas", Category: "nas"}, "eno1")
			port := func(dev string, idx int, sees string, seen time.Time) store.SnapshotPayload {
				name, its, _ := strings.Cut(sees, " ")
				return store.SnapshotPayload{
					Devices: []store.LiveDevice{{ExternalID: dev, Name: dev, State: "online"}},
					Ports: []store.LivePort{{DeviceExternalID: dev, PortIdx: idx, Name: fmt.Sprintf("Port %d", idx), State: "UP", SpeedMbps: 1000,
						LLDPNeighborName: name, LLDPNeighborPort: its, NeighborSeen: seen}},
				}
			}
			e.srv.ints.Live().ReplaceSuccess(unifi, e.site, port("sw", 1, tc.old, before))
			e.srv.ints.Live().ReplaceSuccess(snmp, e.site, port("far", 2, tc.now, time.Time{}))
			if strings.HasPrefix(tc.name, "the nas") {
				e.srv.ints.Live().ReplaceSuccess(e.integration("nas", "snmp"), e.site, port("nas", 7, "sw Port 1", time.Time{}))
			}
			var got []string
			for _, l := range e.topology().links {
				got = append(got, describe(l))
			}
			n, err := e.srv.siteDevices(t.Context(), e.site)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range e.srv.reportedLinks(n) {
				old := strings.Contains(tc.want, "old ports") || strings.Contains(tc.want, "unsure")
				if l.a.number > 0 && l.b.number > 0 && l.portsSeen().IsZero() == old {
					t.Errorf("a cable between these ports would be suggested as last seen %v", l.portsSeen())
				}
			}
			if slices.Sort(got); strings.Join(got, ", ") != tc.want {
				t.Errorf("got %s, want %s", strings.Join(got, ", "), tc.want)
			}
		})
	}
}

// A cable is only as sure as the older of its ports, whichever report names them first.
func TestOlderPortDatesTheCable(t *testing.T) {
	before := time.Now().Add(-time.Hour)
	x, y := &netDevice{}, &netDevice{}
	now, old := netLink{a: netPort{x, 1}, b: netPort{y, 0}}, netLink{a: netPort{x, 0}, b: netPort{y, 2}, seen: before}
	for _, reports := range [][]netLink{{now, old}, {old, now}} {
		l := &topoLink{a: netPort{d: x}, b: netPort{d: y}}
		for _, r := range reports {
			l.name(r)
		}
		if l.a.number != 1 || l.b.number != 2 || !l.named.Equal(before) {
			t.Errorf("ports %d and %d from %v, want 1 and 2 from %v", l.a.number, l.b.number, l.named, before)
		}
	}

	e := newNetEnv(t)
	unifi, snmp, rack := e.integration("unifi", "unifi"), e.integration("far", "snmp"), e.rack("Rack")
	e.mount(rack, store.Device{Name: "sw", Category: "switch", IntegrationID: &unifi, ExternalID: "sw"}, portNames("Port %d", 4)...)
	e.mount(rack, store.Device{Name: "far", Category: "switch", IntegrationID: &snmp, ExternalID: "far"}, portNames("Port %d", 4)...)
	report := func(id int64, dev, sees string, port int, seen time.Time) {
		e.srv.ints.Live().ReplaceSuccess(id, e.site, store.SnapshotPayload{
			Devices: []store.LiveDevice{{ExternalID: dev, Name: dev, State: "online"}},
			Ports:   []store.LivePort{{DeviceExternalID: dev, PortIdx: port, Name: fmt.Sprintf("Port %d", port), State: "UP", LLDPNeighborName: sees, NeighborSeen: seen}},
		})
	}
	report(unifi, "sw", "far", 1, before)
	report(snmp, "far", "sw", 2, time.Time{})
	n, err := e.srv.siteDevices(t.Context(), e.site)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.srv.computeSuggestedRackCables(n, rack.ID, nil); len(got) != 1 || !got[0].Seen.Equal(before) {
		t.Errorf("suggested cables = %+v, want one from %v", got, before)
	}
}

// What an integration couldn't be asked for again says when it was last seen.
func TestPagesDateWhatIsOld(t *testing.T) {
	e := newNetEnv(t)
	cookie := setupAdminCookie(t, e.srv)
	page := func(path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, rec.Code)
		}
		return strings.Join(strings.Fields(html.UnescapeString(rec.Body.String())), " ")
	}
	unifi := e.integration("unifi", "unifi")
	rack := e.rack("Rack")
	sw := e.mount(rack, store.Device{Name: "sw", Category: "switch", IntegrationID: &unifi, ExternalID: "sw"}, portNames("Port %d", 4)...)
	e.mount(rack, store.Device{Name: "far", Category: "switch", IntegrationID: &unifi, ExternalID: "far"}, portNames("Port %d", 4)...)
	e.mount(rack, store.Device{Name: "nas", Category: "nas"}, "eno1")
	ports, err := e.st.ListDevicePorts(t.Context(), sw.ID)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	seen := now.Add(-50 * time.Hour)
	when := views.Clock(seen, now)
	client := func(name string, port int, last, onPort time.Time) store.LiveClient {
		return store.LiveClient{ClientID: name, Name: name, MAC: "02:00:5e:00:00:1" + fmt.Sprint(port), ConnectionType: "wired", UplinkDeviceID: "sw", UplinkPortIdx: port, UptimeSec: 7200, CanBlock: true, CanReconnect: true, LastSeen: last, PortSeen: onPort}
	}
	show := func(seen time.Time) {
		clients := []store.LiveClient{client("nas", 2, time.Time{}, seen), client("printer", 3, seen, time.Time{})}
		port := func(idx int, on ...store.LiveClient) store.LivePort {
			p := store.LivePort{DeviceExternalID: "sw", PortIdx: idx, Name: fmt.Sprintf("Port %d", idx), State: "UP", ConnectedClients: on}
			if len(on) > 0 {
				p.ConnectedClientName = on[0].Name
			}
			return p
		}
		one := port(1)
		one.LLDPNeighborName, one.LLDPNeighborPort, one.NeighborSeen = "far", "Port 1", seen
		e.srv.ints.Live().ReplaceSuccess(unifi, e.site, store.SnapshotPayload{
			Devices: []store.LiveDevice{{ExternalID: "sw", Name: "sw", State: "online"}, {ExternalID: "far", Name: "far", State: "online"}},
			Links:   []store.DiscoveredLink{{DeviceAExtID: "far", PortAIdx: 1, DeviceBExtID: "sw", PortBIdx: 1, Source: "uplink", LastSeen: seen}},
			Ports:   []store.LivePort{one, port(2, clients[0]), port(3, clients[1])},
			Clients: clients,
		})
	}
	inspector := fmt.Sprintf("/racks/%d/devices/%d/ports/%%d/inspector", rack.ID, sw.ID)
	pages := map[string]struct {
		count int // how often the date is on it
		text  []string
	}{
		"/clients":      {2, []string{"Port last seen " + when, ">Last seen " + when}},
		"/integrations": {2, []string{"port 2 last seen " + when, ">last seen " + when}},
		"/topology/fragment?site=" + fmt.Sprint(e.site):       {2, []string{"Not confirmed", ">Last seen " + when}},
		fmt.Sprintf("/racks/%d/overview/inspector", rack.ID):  {1, []string{"Suggested cables"}},
		fmt.Sprintf(inspector, ports[0].ID):                   {1, nil},
		fmt.Sprintf(inspector, ports[1].ID):                   {1, nil},
		fmt.Sprintf(inspector, ports[2].ID):                   {1, nil},
		fmt.Sprintf("/racks/%d/fragment?face=front", rack.ID): {3, []string{`far (Port 1), last seen ` + when, "nas, last seen " + when, "printer, last seen " + when}},
	}
	show(seen)
	for path, want := range pages {
		body := page(path)
		if n := strings.Count(body, "ast seen "+when); n != want.count {
			t.Errorf("%s: dated %d times, want %d", path, n, want.count)
		}
		for _, text := range want.text {
			if !strings.Contains(body, text) {
				t.Errorf("%s: missing %q", path, text)
			}
		}
	}
	// Blocking the printer needs the account that doesn't work, and nobody knows for how long it's connected.
	if body := page("/clients"); strings.Count(body, "/block") != 1 || strings.Count(body, "/reconnect") != 1 || strings.Count(body, "2h 0m") != 1 {
		t.Errorf("the client that was seen earlier looks like it is there: %d block, %d reconnect, %d times", strings.Count(body, "/block"), strings.Count(body, "/reconnect"), strings.Count(body, "2h 0m"))
	}
	show(time.Time{})
	for path := range pages {
		if strings.Contains(page(path), "ast seen "+when) {
			t.Errorf("%s: dates what was just seen", path)
		}
	}
}
