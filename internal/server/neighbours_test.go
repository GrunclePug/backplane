package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/store"
)

// netEnv is a site with racks and integrations whose live data the test writes itself.
type netEnv struct {
	*testing.T
	srv  *Server
	st   *store.Store
	site int64
	u    int
}

func newNetEnv(t *testing.T) *netEnv {
	t.Helper()
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, nil)
	site, err := st.CreateSite(t.Context(), "Home", "", "")
	if err != nil {
		t.Fatal(err)
	}
	return &netEnv{T: t, srv: srv, st: st, site: site.ID}
}

func (e *netEnv) rack(name string) store.Rack {
	e.Helper()
	r, err := e.st.CreateRack(e.Context(), store.Rack{SiteID: e.site, Name: name, UHeight: 24})
	if err != nil {
		e.Fatal(err)
	}
	return r
}

func (e *netEnv) integration(name, kind string) int64 {
	e.Helper()
	it, err := e.st.CreateIntegration(e.Context(), store.Integration{SiteID: e.site, Name: name, Kind: kind, BaseURL: "https://" + name + ".example.net", APIKey: "k", Enabled: true, PollIntervalSec: 15})
	if err != nil {
		e.Fatal(err)
	}
	return it.ID
}

// mount puts a device with RJ45 ports into the next free unit.
func (e *netEnv) mount(rack store.Rack, d store.Device, ports ...string) store.Device {
	e.Helper()
	e.u++
	d.RackID, d.UPosition, d.UHeight, d.Face = rack.ID, e.u, 1, "front"
	var tmpl []store.TemplatePort
	for i, name := range ports {
		tmpl = append(tmpl, store.TemplatePort{Idx: i + 1, Name: name, Kind: "rj45", SpeedMbps: 1000})
	}
	d, err := e.st.CreateDevice(e.Context(), d, tmpl)
	if err != nil {
		e.Fatal(err)
	}
	return d
}

func TestFindNeighbour(t *testing.T) {
	e := newNetEnv(t)
	rack := e.rack("Rack")
	unifi := e.integration("unifi", "unifi")
	e.mount(rack, store.Device{Name: "core.example.net", Category: "switch"})
	e.mount(rack, store.Device{Name: "nas", Category: "nas", MAC: "02-00-5E-00-00-10"})
	e.mount(rack, store.Device{Name: "pve.home.example", Category: "server"})
	e.mount(rack, store.Device{Name: "pve.lab.example", Category: "server"})
	e.mount(rack, store.Device{Name: "printer", MgmtIP: "192.0.2.5"})
	e.mount(rack, store.Device{Name: "twin", Category: "server"})
	e.mount(rack, store.Device{Name: "Twin", Category: "server"})
	e.mount(rack, store.Device{Name: "office", Category: "switch", MAC: "02:00:5e:00:00:20", IntegrationID: &unifi, ExternalID: "u1"})
	e.mount(rack, store.Device{Name: "spare", Category: "switch", MAC: "02:00:5e:00:00:20"})
	e.srv.ints.Live().ReplaceSuccess(unifi, e.site, store.SnapshotPayload{Devices: []store.LiveDevice{
		{ExternalID: "u1", Name: "Office switch", MAC: "02:00:5e:00:00:21"},
		{ExternalID: "u2", Name: "attic", MAC: "02:00:5e:00:00:30"},
		{ExternalID: "u3", Name: "cabin"},
		{ExternalID: "u4", Name: "shelf", MAC: "02:00:5e:00:00:40"},
		{ExternalID: "u5", Name: "shelf"},
		{ExternalID: "u6", Name: "den.example.net"},
	}})
	e.mount(rack, store.Device{Name: "den", Category: "switch", IntegrationID: &unifi, ExternalID: "u6"})
	e.mount(rack, store.Device{Name: "shelf", Category: "switch"})
	cabin, err := e.st.CreateSite(t.Context(), "Cabin", "", "")
	if err != nil {
		t.Fatal(err)
	}
	elsewhere, err := e.st.CreateRack(t.Context(), store.Rack{SiteID: cabin.ID, Name: "Cabin", UHeight: 24})
	if err != nil {
		t.Fatal(err)
	}
	e.mount(elsewhere, store.Device{Name: "cabin", Category: "switch", IntegrationID: &unifi, ExternalID: "u3"})
	n, err := e.srv.siteDevices(t.Context(), e.site)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ids  []string
		want string
	}{
		{[]string{"Core.example.net"}, "core.example.net"},
		{[]string{"core"}, "core.example.net"},
		{[]string{"core.example.org"}, ""}, // the same name in another domain
		{[]string{"nas.example.net"}, "nas"},
		{[]string{"den.example.net"}, "den"},
		{[]string{"den.example.org"}, ""},
		{[]string{"02:00:5e:00:00:10", "core"}, "nas"}, // the address decides
		{[]string{"02:00:5e:00:00:99", "core"}, "core.example.net"},
		{[]string{"pve"}, ""}, // two of them
		{[]string{"pve.lab.example"}, "pve.lab.example"},
		{[]string{"twin"}, ""},
		{[]string{"192.0.2.5"}, "printer"},
		{[]string{"192.0.2.6", ""}, ""},
		{[]string{"office switch"}, "office"},
		{[]string{"02:00:5e:00:00:21"}, "office"},
		{[]string{"02:00:5e:00:00:20"}, "spare"}, // office had this one before it was replaced
		{[]string{"attic"}, "attic"},
		{[]string{"cabin"}, ""},                          // stands in another site
		{[]string{"02:00:5e:00:00:40"}, "shelf (loose)"}, // two of that name, so neither is the one in the rack
	} {
		got := ""
		if d := n.find(tc.ids...); d != nil {
			got = d.rack.Name
			if d.rack.ID == 0 {
				got = d.live[0].Name
				if got == "shelf" {
					got += " (loose)"
				}
			}
		}
		if got != tc.want {
			t.Errorf("find(%q) = %q, want %q", tc.ids, got, tc.want)
		}
	}
}

func TestReportedLinks(t *testing.T) {
	sees := func(dev string, idx int, name, neighbour, itsPort string) store.LivePort {
		return store.LivePort{DeviceExternalID: dev, PortIdx: idx, Name: name, LLDPNeighborName: neighbour, LLDPNeighborPort: itsPort}
	}
	knows := func(a string, portA int, b string, portB int, source string) store.DiscoveredLink {
		return store.DiscoveredLink{DeviceAExtID: a, PortAIdx: portA, DeviceBExtID: b, PortBIdx: portB, Source: source}
	}
	for _, tc := range []struct {
		name   string
		ports  []store.LivePort
		second []store.LivePort // of device a, from another integration
		links  []store.DiscoveredLink
		want   []string
	}{
		{name: "by the names of the ports", ports: []store.LivePort{
			sees("a", 1, "Gi0/1", "b", "ether2"), sees("a", 2, "Gi0/2", "", ""), sees("b", 1, "ether1", "", ""), sees("b", 2, "ether2 (to a)", "a", "bridge/Gi0/1"),
		}, want: []string{"a1 b2"}},
		{name: "a name that two ports have", ports: []store.LivePort{
			sees("a", 1, "Trunk", "", ""), sees("a", 2, "Trunk", "b", "x"), sees("b", 3, "Gi0/3", "a", "Trunk"),
		}, want: []string{"a2 b3"}},
		{name: "one port left on both sides", ports: []store.LivePort{
			sees("a", 1, "Gi0/1", "b", "ether2"), sees("a", 2, "Gi0/2", "b", "?"), sees("b", 1, "ether1", "a", "?"), sees("b", 2, "ether2", "a", "?"),
		}, want: []string{"a1 b2", "a2 b1"}},
		{name: "two ports left on one side", ports: []store.LivePort{
			sees("a", 1, "Gi0/1", "b", "?"), sees("a", 2, "Gi0/2", "b", "?"), sees("b", 2, "ether2", "a", "?"),
		}, want: []string{"a1 b?", "a2 b?", "b2 a?"}},
		{name: "the other end sees something else", ports: []store.LivePort{
			sees("a", 1, "Gi0/1", "b", "ether1"), sees("b", 1, "ether1", "c", "eth0"), sees("c", 1, "eth0", "", ""),
		}, want: []string{"b1 c1"}},
		{name: "the other end sees another port", ports: []store.LivePort{
			sees("a", 1, "Gi0/1", "b", "ether1"), sees("a", 2, "Gi0/2", "", ""), sees("b", 1, "ether1", "a", "Gi0/2"),
		}, want: []string{"b1 a2"}},
		{name: "an uplink over a number in a name", links: []store.DiscoveredLink{
			knows("b", 1, "a", 10, "lldp"), knows("b", 1, "a", 11, "uplink"),
		}, want: []string{"b1 a11"}},
		{name: "two integrations that name ports differently", ports: []store.LivePort{
			sees("a", 1, "Port 1", "", ""), sees("b", 1, "ether1", "a", "Port 1"),
		}, second: []store.LivePort{
			sees("a", 7, "0/1", "b", "ether1"),
		}, want: []string{"b1 a1"}},
		{name: "two integrations that name ports alike", ports: []store.LivePort{
			sees("a", 1, "Port 1", "", ""), sees("b", 1, "ether1", "", ""),
		}, second: []store.LivePort{
			sees("a", 7, "Port 1", "b", "ether1"),
		}, want: []string{"a1 b1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := newConfiguredTestServer(t, config.Config{}, nil)
			one := int64(1)
			var devs []store.Device
			payload := store.SnapshotPayload{Ports: tc.ports, Links: tc.links}
			for i, name := range []string{"a", "b", "c"} {
				devs = append(devs, store.Device{ID: int64(i + 1), Name: name, IntegrationID: &one, ExternalID: name})
				payload.Devices = append(payload.Devices, store.LiveDevice{ExternalID: name, Name: name})
			}
			srv.ints.Live().ReplaceSuccess(one, 1, payload)
			srv.ints.Live().ReplaceSuccess(2, 1, store.SnapshotPayload{Devices: []store.LiveDevice{{ExternalID: "a", Name: "a"}}, Ports: tc.second})
			n := srv.netDevicesOf(devs, nil)
			for _, ld := range srv.ints.Live().ListDevices(2) {
				srv.addLive(n, ld, true)
			}
			var got []string
			for _, l := range srv.reportedLinks(n) {
				got = append(got, strings.ReplaceAll(fmt.Sprintf("%s%d %s%d", l.a.d.rack.Name, l.a.number, l.b.d.rack.Name, l.b.number), "0", "?"))
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("links = %q, want %q", got, tc.want)
			}
		})
	}
}

// An SNMP switch names its neighbours as they name themselves, and a controller lists only links
// between its own devices.
func TestSuggestedCablesFindNeighboursByName(t *testing.T) {
	e := newNetEnv(t)
	rack := e.rack("Rack")
	core, access, unifi := e.integration("core", "snmp"), e.integration("access", "snmp"), e.integration("unifi", "unifi")
	e.mount(rack, store.Device{Name: "core", Category: "switch", IntegrationID: &core, ExternalID: "core.example.net"}, "Port 1", "Port 2", "Port 3", "Port 4", "Port 5", "Port 6")
	e.mount(rack, store.Device{Name: "rack-switch-2", Category: "switch", IntegrationID: &access, ExternalID: "access"}, "Port 1", "Port 2", "Port 3")
	e.mount(rack, store.Device{Name: "office", Category: "switch", IntegrationID: &unifi, ExternalID: "u1"}, "Port 1", "Port 2")
	e.mount(rack, store.Device{Name: "nas", Category: "nas", MAC: "02-00-5E-00-00-10"}, "eth0")
	e.mount(rack, store.Device{Name: "pve", Category: "server"}, "eno1", "eno2")
	e.mount(rack, store.Device{Name: "twin", Category: "server"}, "eth0")
	e.mount(rack, store.Device{Name: "Twin", Category: "server"}, "eth0")
	e.mount(rack, store.Device{Name: "desk", Category: "switch", IntegrationID: &unifi, ExternalID: "u2"}, "Port 1", "Port 2")
	e.mount(rack, store.Device{Name: "attic", Category: "switch"}, "Port 1")
	e.mount(e.rack("Attic"), store.Device{Name: "attic switch", Category: "switch", MAC: "02:00:5e:00:00:30"}, "Port 1")

	port := func(dev string, idx int, name, neighbour, mac, neighbourPort string) store.LivePort {
		return store.LivePort{DeviceExternalID: dev, PortIdx: idx, Name: name, State: "UP", SpeedMbps: 1000,
			LLDPNeighborName: neighbour, LLDPNeighborMAC: mac, LLDPNeighborPort: neighbourPort}
	}
	link := func(dev string, idx int, neighbour string, neighbourIdx int) store.DiscoveredLink {
		return store.DiscoveredLink{DeviceAExtID: dev, PortAIdx: idx, DeviceBExtID: neighbour, PortBIdx: neighbourIdx, SpeedMbps: 1000, Source: "lldp"}
	}
	live := e.srv.ints.Live()
	live.ReplaceSuccess(core, e.site, store.SnapshotPayload{
		Devices: []store.LiveDevice{{ExternalID: "core.example.net", Name: "core.example.net", State: "online"}},
		Ports: []store.LivePort{
			port("core.example.net", 1, "Gi0/1", "access", "", "2"), // has no port of that name
			port("core.example.net", 2, "Gi0/2", "access", "", "Gi0/1"),
			port("core.example.net", 3, "Gi0/3", "", "02:00:5e:00:00:10", "eth0"),
			port("core.example.net", 4, "Gi0/4", "printer", "", "1"),
			port("core.example.net", 5, "Gi0/5", "twin", "", "eth0"),
			port("core.example.net", 6, "Gi0/6", "attic", "02:00:5e:00:00:30", "Port 1"), // the one in the other rack
		},
		Links: []store.DiscoveredLink{
			link("core.example.net", 1, "access", 2),
			link("core.example.net", 2, "access", 1),
			link("core.example.net", 3, "02:00:5e:00:00:10", 0),
			link("core.example.net", 4, "printer", 1),
			link("core.example.net", 5, "twin", 1),
		},
	})
	live.ReplaceSuccess(access, e.site, store.SnapshotPayload{
		Devices: []store.LiveDevice{{ExternalID: "access", Name: "access", State: "online"}},
		Ports: []store.LivePort{
			port("access", 1, "mgmt", "", "", ""),
			port("access", 2, "Gi0/1 (uplink)", "core.example.net", "", "Gi0/2"),
		},
		Links: []store.DiscoveredLink{link("access", 2, "core.example.net", 2)},
	})
	live.ReplaceSuccess(unifi, e.site, store.SnapshotPayload{
		Devices: []store.LiveDevice{{ExternalID: "u1", Name: "office", State: "online"}, {ExternalID: "u2", Name: "desk", State: "online"}},
		Ports: []store.LivePort{
			port("u1", 1, "Port 1", "pve.example.net", "02:00:5e:00:00:20", "eno2"),
			port("u1", 2, "Port 2", "desk", "", "Port 1"), // the controller knows better, below
			port("u2", 2, "Port 2", "office", "", "Port 2"),
		},
		Links: []store.DiscoveredLink{link("u1", 2, "u2", 2)},
	})

	data, err := e.srv.loadRackViewData(context.Background(), rack.ID, "front", false, false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range data.SuggestedCables {
		got = append(got, c.DeviceAName+" "+c.PortAName+" to "+c.DeviceBName+" "+c.PortBName)
	}
	want := []string{"office Port 2 to desk Port 2", "office Port 1 to pve eno2", "rack-switch-2 Port 2 to core Port 2", "core Port 3 to nas eth0"}
	if !slices.Equal(got, want) {
		t.Errorf("suggested cables\n got %q\nwant %q", got, want)
	}
}
