package server

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// cable plugs a cable between two ports, written as "device port" with a "/rear" for the back of a
// patch panel.
func (e *netEnv) cable(kind string, ends ...string) {
	e.Helper()
	c := store.Cable{CableType: kind}
	for i, end := range ends {
		name, port, _ := strings.Cut(end, " ")
		port, side, _ := strings.Cut(port, "/")
		if side == "" {
			side = "front"
		}
		d := e.devices[name]
		ports, err := e.st.ListDevicePorts(e.Context(), d.ID)
		if err != nil {
			e.Fatal(err)
		}
		at := slices.IndexFunc(ports, func(p store.DevicePort) bool { return p.Name == port })
		if at < 0 {
			e.Fatalf("no port %q on %q", port, name)
		}
		c.RackID = d.RackID
		if i == 0 {
			c.PortAID, c.PortASide = ports[at].ID, side
		} else {
			c.PortBID, c.PortBSide = ports[at].ID, side
		}
	}
	if _, err := e.st.CreateCable(e.Context(), c); err != nil {
		e.Fatalf("cable %q: %v", ends, err)
	}
}

func portNames(format string, n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf(format, i+1)
	}
	return names
}

// buildSite fills a made-up site: a UniFi network in one rack, an SNMP switch behind patch panels in
// another, and devices that stand in neither.
func (e *netEnv) buildSite() {
	e.Helper()
	unifi, garage := e.integration("unifi", "unifi"), e.integration("garage", "snmp")
	core, shed := e.rack("Core"), e.rack("Garage")
	e.mount(core, store.Device{Name: "gateway", Category: "gateway", Model: "UDM Pro", IntegrationID: &unifi, ExternalID: "gw"}, portNames("Port %d", 11)...)
	e.mount(core, store.Device{Name: "core", Category: "switch", Model: "USW Aggregation", IntegrationID: &unifi, ExternalID: "core"}, portNames("Port %d", 8)...)
	e.mount(core, store.Device{Name: "access", Category: "switch", Model: "USW Pro 24 PoE", IntegrationID: &unifi, ExternalID: "access"}, portNames("Port %d", 26)...)
	e.mount(core, store.Device{Name: "panel", Category: "patch_panel"}, portNames("%d", 24)...)
	e.mount(core, store.Device{Name: "nas", Category: "nas", Model: "4U storage", MAC: "02:00:5e:00:00:10"}, "eno1", "eno2")
	e.mount(core, store.Device{Name: "pve-1", Category: "server", Model: "2U server"}, "eno1", "eno2")
	e.mount(core, store.Device{Name: "pve-2", Category: "server", Model: "2U server"}, "eno1", "eno2")
	e.mount(core, store.Device{Name: "hass", Category: "server", Model: "Mini PC"}, "eth0")
	e.mount(core, store.Device{Name: "spare", Category: "server", Model: "1U server"}, "eth0")
	e.mount(shed, store.Device{Name: "garage-panel", Category: "patch_panel"}, portNames("%d", 12)...)
	e.mount(shed, store.Device{Name: "garage-switch", Category: "switch", Model: "CRS326", IntegrationID: &garage, ExternalID: "garage"}, portNames("ether%d", 8)...)
	e.mount(shed, store.Device{Name: "nvr", Category: "server", Model: "Camera recorder"}, "eth0")

	e.cable("dac", "gateway Port 11", "core Port 1")
	e.cable("dac", "core Port 2", "access Port 25")
	e.cable("dac", "core Port 3", "access Port 26")
	e.cable("dac", "core Port 4", "nas eno1")
	e.cable("dac", "core Port 5", "pve-1 eno1")
	e.cable("cat6", "access Port 5", "hass eth0")
	e.cable("cat6a", "access Port 1", "panel 1")
	e.cable("cat6a", "garage-panel 1", "garage-switch ether1")
	e.cable("cat6", "garage-switch ether5", "nvr eth0")

	port := func(dev, format string, idx, mbps int, vlan string) store.LivePort {
		p := store.LivePort{DeviceExternalID: dev, PortIdx: idx, Name: fmt.Sprintf(format, idx), State: "UP", SpeedMbps: mbps, VLAN: vlan, NativeNetwork: "Home"}
		if vlan == "20" {
			p.NativeNetwork = "Things"
		}
		if mbps == 0 {
			p.State = "DOWN"
		}
		return p
	}
	sees := func(p store.LivePort, name, mac, itsPort string) store.LivePort {
		p.LLDPNeighborName, p.LLDPNeighborMAC, p.LLDPNeighborPort = name, mac, itsPort
		return p
	}
	device := func(id, name, model, line, state string) store.LiveDevice {
		return store.LiveDevice{ExternalID: id, Name: name, Model: model, ProductLine: line, State: state}
	}
	link := func(a string, portA int, b string, portB, mbps int, source string) store.DiscoveredLink {
		return store.DiscoveredLink{DeviceAExtID: a, PortAIdx: portA, DeviceBExtID: b, PortBIdx: portB, SpeedMbps: mbps, Source: source}
	}
	live := e.srv.ints.Live()
	live.ReplaceSuccess(unifi, e.site, store.SnapshotPayload{
		Devices: []store.LiveDevice{
			device("gw", "gateway", "UDM Pro", "gateway", "online"), device("core", "core", "USW Aggregation", "switch", "online"),
			device("access", "access", "USW Pro 24 PoE", "switch", "online"), device("desk", "desk-switch", "USW Flex Mini", "switch", "online"),
			device("hall", "ap-hall", "U7 Pro", "ap", "online"), device("attic", "ap-attic", "U6 Lite", "ap", "offline"),
			{ExternalID: "ap", Name: "ap-garage", Model: "U6 Mesh", ProductLine: "ap", State: "online", MAC: "02:00:5e:00:00:20"},
		},
		Ports: []store.LivePort{
			port("gw", "Port %d", 11, 10000, "1"), port("core", "Port %d", 1, 10000, "1"), port("core", "Port %d", 2, 10000, "1"),
			port("core", "Port %d", 3, 10000, "1"), sees(port("core", "Port %d", 4, 10000, "1"), "", "02:00:5e:00:00:10", "eno1"),
			sees(port("core", "Port %d", 5, 10000, "1"), "pve-1.example.net", "", "eno1"), sees(port("core", "Port %d", 6, 10000, "1"), "pve-2.example.net", "", "eno1"),
			port("access", "Port %d", 25, 10000, "1"), port("access", "Port %d", 26, 10000, "1"),
			sees(port("access", "Port %d", 1, 1000, "1"), "garage-switch", "", "ether1"), port("access", "Port %d", 2, 2500, "1"),
			port("access", "Port %d", 3, 0, "1"), port("access", "Port %d", 4, 1000, "1"), port("access", "Port %d", 5, 1000, "20"),
			port("desk", "Port %d", 1, 1000, "1"),
		},
		Links: []store.DiscoveredLink{
			link("core", 1, "gw", 11, 10000, "uplink"), link("access", 25, "core", 2, 10000, "uplink"), link("access", 26, "core", 3, 10000, "lldp"),
			link("hall", 1, "access", 2, 2500, "uplink"), link("desk", 1, "access", 4, 1000, "uplink"), link("attic", 1, "access", 3, 0, "uplink"),
		},
	})
	live.ReplaceSuccess(garage, e.site, store.SnapshotPayload{
		Devices: []store.LiveDevice{device("garage", "garage-switch", "CRS326", "switch", "online")},
		Ports: []store.LivePort{
			sees(port("garage", "ether%d", 1, 1000, ""), "access", "", "Port 1"), port("garage", "ether%d", 2, 1000, ""),
			sees(port("garage", "ether%d", 3, 1000, ""), "ap-garage", "02:00:5e:00:00:20", "eth0"), port("garage", "ether%d", 5, 0, ""),
		},
	})
}

func (e *netEnv) topology() topology {
	e.Helper()
	n, err := e.srv.siteDevices(e.Context(), e.site)
	if err != nil {
		e.Fatal(err)
	}
	racks, err := e.st.ListRacks(e.Context())
	if err != nil {
		e.Fatal(err)
	}
	var cables []store.Cable
	for _, r := range racks {
		list, err := e.st.ListRackCables(e.Context(), r.ID)
		if err != nil {
			e.Fatal(err)
		}
		cables = append(cables, list...)
	}
	return e.srv.buildTopology(n, cables)
}

// describe writes a link as "device port to device port", with what is known about it.
func describe(l *topoLink) string {
	end := func(p netPort) string { return fmt.Sprintf("%s %d", p.d.name(), p.number) }
	if l.a.d.name() > l.b.d.name() {
		l.flip()
	}
	s := end(l.a) + " to " + end(l.b)
	for _, p := range l.via {
		s += " via " + end(p)
	}
	s = fmt.Sprintf("%s: %s %d", s, l.state(), l.mbps)
	if l.seen.IsZero() && !l.named.IsZero() {
		s += " on old ports"
	}
	return s
}

func TestTopology(t *testing.T) {
	e := newNetEnv(t)
	e.buildSite()
	topo := e.topology()
	var got []string
	for _, l := range topo.links {
		got = append(got, describe(l))
	}
	slices.Sort(got)
	want := []string{
		"access 1 to garage-switch 1 via panel 1 via garage-panel 1: live 1000",
		"access 2 to ap-hall 1: live 2500",
		"access 25 to core 2: live 10000",
		"access 26 to core 3: live 10000",
		"access 3 to ap-attic 1: down 0",
		"access 4 to desk-switch 1: live 1000",
		"access 5 to hass 1: unsure 1000",
		"ap-garage 0 to garage-switch 3: live 1000",
		"core 1 to gateway 11: live 10000",
		"core 4 to nas 1: live 10000",
		"core 5 to pve-1 1: live 10000",
		"core 6 to pve-2 1: undrawn 10000",
		"garage-switch 5 to nvr 1: down 0",
	}
	if !slices.Equal(got, want) {
		t.Errorf("links\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
	var loose []string
	data := drawTopology(topo)
	for _, n := range data.Loose {
		loose = append(loose, n.Name)
	}
	if !slices.Equal(loose, []string{"spare"}) { // the panels carry cables
		t.Errorf("not connected = %q, want only spare", loose)
	}
}

// The cables, the reports and the clients of one small network, merged. Devices have four ports.
func TestMergeLinks(t *testing.T) {
	cast := []store.Device{
		{Name: "sw", Category: "switch", RackID: 1}, {Name: "nas", Category: "nas", RackID: 1}, {Name: "panel", Category: "patch_panel", RackID: 1},
		{Name: "far-sw", Category: "switch", RackID: 2}, {Name: "nvr", Category: "server", RackID: 2}, {Name: "far-panel", Category: "patch_panel", RackID: 2},
	}
	link := func(a string, portA int, b string, portB int, source string) store.DiscoveredLink {
		return store.DiscoveredLink{DeviceAExtID: a, PortAIdx: portA, DeviceBExtID: b, PortBIdx: portB, SpeedMbps: 1000, Source: source}
	}
	old := func(l store.DiscoveredLink, hours int) store.DiscoveredLink {
		l.LastSeen = time.Now().Add(-time.Duration(hours) * time.Hour)
		return l
	}
	for _, tc := range []struct {
		name    string
		cables  []string // "sw1-panel1", with an r for the rear
		links   []store.DiscoveredLink
		clients []string // "nas1" is the NAS on port 1 of the switch
		offline string
		stale   bool
		ordered bool // the reports say too little to give the same in any order
		want    []string
	}{
		{name: "through a panel", cables: []string{"panel1r-nas1", "sw1-panel1"}, want: []string{"nas 1 to sw 1 via panel 1: unsure 0"}},
		{name: "through two panels", cables: []string{"sw1-panel1", "far-panel2-nvr1", "panel1r-far-panel2r"}, want: []string{"nvr 1 to sw 1 via far-panel 2 via panel 1: unsure 0"}},
		{name: "through the same panel twice", cables: []string{"far-panel1-nvr1", "panel2r-far-panel1r", "panel1r-panel2", "sw1-panel1"}, want: []string{"nvr 1 to sw 1 via far-panel 1 via panel 2 via panel 1: unsure 0"}},
		{name: "a cable that ends at a panel", cables: []string{"sw1-panel1"}, want: []string{"panel 1 to sw 1: unsure 0"}},
		{name: "a client behind panels in two racks", cables: []string{"sw1-panel1", "far-panel2-nvr1"}, clients: []string{"nvr1"}, want: []string{"nvr 1 to sw 1 via far-panel 2 via panel 1: live 0"}},
		{name: "a link without ports behind panels", cables: []string{"sw1-panel1", "far-panel2-far-sw1"}, links: []store.DiscoveredLink{link("sw", 0, "far-sw", 0, "uplink")}, want: []string{"far-sw 1 to sw 1 via far-panel 2 via panel 1: live 1000"}},
		{name: "a link without ports, and two cables it could be", cables: []string{"sw1-panel1", "sw2-panel2"}, links: []store.DiscoveredLink{link("sw", 0, "far-sw", 0, "uplink")}, want: []string{
			"far-sw 0 to sw 0: live 1000", "panel 1 to sw 1: unsure 0", "panel 2 to sw 2: unsure 0"}},
		{name: "links without ports, and one cable that each could be", cables: []string{"sw1-panel1"}, links: []store.DiscoveredLink{link("sw", 0, "far-sw", 0, "uplink"), link("nvr", 0, "sw", 0, "uplink")}, want: []string{
			"far-sw 0 to sw 0: live 1000", "nvr 0 to sw 0: live 1000", "panel 1 to sw 1: unsure 0"}},
		{name: "links without ports, and only one that has no cable yet", cables: []string{"sw1-panel1", "sw2-nas2"}, links: []store.DiscoveredLink{link("sw", 0, "far-sw", 0, "uplink"), link("nas", 0, "sw", 0, "uplink")}, want: []string{
			"far-sw 0 to sw 1 via panel 1: live 1000", "nas 2 to sw 2: live 1000"}},
		{name: "a link that is reported with and without ports, and one without", cables: []string{"sw1-panel1", "sw2-panel2"}, links: []store.DiscoveredLink{
			link("sw", 0, "far-sw", 0, "uplink"), link("sw", 1, "far-sw", 1, "uplink"), link("nvr", 0, "sw", 0, "uplink")}, want: []string{
			"far-sw 1 to sw 1 via panel 1: live 1000", "nvr 0 to sw 2 via panel 2: live 1000"}},
		{name: "a link that is first reported without its ports and speed", cables: []string{"sw1-nas1"}, links: []store.DiscoveredLink{
			{DeviceAExtID: "sw", DeviceBExtID: "nas", Source: "uplink"}, link("sw", 1, "nas", 1, "uplink")}, want: []string{"nas 1 to sw 1: live 1000"}},
		{name: "a port that the rack doesn't have", cables: []string{"sw1-nas4"}, links: []store.DiscoveredLink{link("sw", 1, "nas", 9, "lldp")}, want: []string{"nas 4 to sw 1: live 1000"}},
		{name: "a port that the rack doesn't have, next to one that it has", cables: []string{"sw2-panel1"}, links: []store.DiscoveredLink{link("nas", 3, "sw", 9, "lldp"), link("far-sw", 3, "sw", 2, "lldp")}, want: []string{
			"far-sw 3 to sw 2 via panel 1: live 1000", "nas 3 to sw 9: undrawn 1000"}},
		{name: "a second link on ports that the rack doesn't have", cables: []string{"sw1-nas1"}, links: []store.DiscoveredLink{link("sw", 9, "nas", 9, "lldp"), link("sw", 1, "nas", 1, "lldp")}, want: []string{"nas 1 to sw 1: live 1000", "nas 9 to sw 9: undrawn 1000"}},
		{name: "two links to a device outside the racks, and one cable that each could be", cables: []string{"sw1-panel1"}, links: []store.DiscoveredLink{link("sw", 0, "host", 1, "uplink"), link("sw", 0, "host", 2, "uplink")}, want: []string{
			"host 1 to sw 0: live 1000", "host 2 to sw 0: live 1000", "panel 1 to sw 1: unsure 0"}},
		{name: "a link that only has a cable at its other end, and one cable that it could be too", cables: []string{"sw1-panel1", "far-panel2-far-sw1"}, links: []store.DiscoveredLink{link("sw", 0, "far-sw", 0, "uplink"), link("nvr", 0, "sw", 0, "uplink")}, want: []string{
			"far-sw 1 to sw 0 via far-panel 2: live 1000", "nvr 0 to sw 0: live 1000", "panel 1 to sw 1: unsure 0"}},
		{name: "links that say less and less about their ports, and one cable", cables: []string{"sw1-panel1"}, links: []store.DiscoveredLink{link("nvr", 1, "sw", 0, "lldp"), link("far-sw", 0, "sw", 0, "uplink")}, want: []string{
			"far-sw 0 to sw 0: live 1000", "nvr 1 to sw 0: live 1000", "panel 1 to sw 1: unsure 0"}},
		{name: "two links on ports that the rack doesn't have", links: []store.DiscoveredLink{link("sw", 8, "nas", 8, "lldp"), link("sw", 9, "nas", 9, "lldp")}, want: []string{"nas 8 to sw 8: undrawn 1000", "nas 9 to sw 9: undrawn 1000"}},
		{name: "a link without ports over one cable", cables: []string{"sw1-nas1"}, links: []store.DiscoveredLink{link("sw", 0, "nas", 0, "uplink")}, want: []string{"nas 1 to sw 1: live 1000"}},
		{name: "a link without ports over two cables", cables: []string{"sw1-nas1", "sw2-nas2"}, links: []store.DiscoveredLink{link("sw", 0, "nas", 0, "uplink")}, want: []string{"nas 1 to sw 1: live 1000", "nas 2 to sw 2: live 1000"}},
		{name: "two links that each say only one port", ordered: true, links: []store.DiscoveredLink{link("sw", 1, "far-sw", 0, "lldp"), link("sw", 2, "far-sw", 0, "lldp"), link("sw", 0, "far-sw", 3, "lldp")}, want: []string{
			"far-sw 0 to sw 1: live 1000", "far-sw 0 to sw 2: live 1000"}},
		{name: "a cable drawn to the wrong port", cables: []string{"sw2-nas1"}, links: []store.DiscoveredLink{link("sw", 3, "nas", 1, "lldp")}, want: []string{"nas 1 to sw 2: unsure 0", "nas 1 to sw 3: undrawn 1000"}},
		{name: "a client on its cable", cables: []string{"sw1-nas2"}, clients: []string{"nas1", "nas1"}, want: []string{"nas 2 to sw 1: live 0"}},
		{name: "clients behind a switch", clients: []string{"nas1", "far-sw1", "nvr1"}, want: []string{"far-sw 0 to sw 1: live 0"}},
		{name: "clients behind something unknown", clients: []string{"nas1", "nvr1"}, want: []string{"nas 0 to sw 1: live 0", "nvr 0 to sw 1: live 0"}},
		{name: "one client on a port, with two addresses", clients: []string{"nas1", "nas1"}, want: []string{"nas 0 to sw 1: undrawn 0"}},
		{name: "a host outside the racks and its guest", clients: []string{"guest1", "host1"}, want: []string{"host 0 to sw 1: live 0"}},
		{name: "what runs on a server", cables: []string{"sw1-nvr1"}, clients: []string{"host1"}, want: []string{"nvr 1 to sw 1: unsure 0"}},
		{name: "a device that is off", links: []store.DiscoveredLink{link("sw", 0, "host", 0, "uplink")}, offline: "host", want: []string{"host 0 to sw 0: down 0"}},
		{name: "a controller that doesn't answer", cables: []string{"sw2-nas2"}, links: []store.DiscoveredLink{link("sw", 1, "far-sw", 1, "uplink")}, clients: []string{"nas2"}, stale: true, want: []string{
			"far-sw 1 to sw 1: unsure 0", "nas 2 to sw 2: unsure 0"}},
		{name: "a link from before", links: []store.DiscoveredLink{old(link("sw", 1, "nas", 1, "lldp"), 1)}, want: []string{"nas 1 to sw 1: unsure 0"}},
		{name: "a link from before that is still reported, but without its ports", links: []store.DiscoveredLink{old(link("sw", 1, "far-sw", 1, "uplink"), 1), link("far-sw", 0, "sw", 0, "uplink")}, want: []string{
			"far-sw 1 to sw 1: live 1000 on old ports"}},
		{name: "a link from before that is still reported, and its cable", cables: []string{"sw1-nas1"}, links: []store.DiscoveredLink{old(link("sw", 1, "nas", 1, "uplink"), 1), link("nas", 0, "sw", 0, "uplink")}, want: []string{
			"nas 1 to sw 1: live 1000"}},
		{name: "a link from before that is still reported with its ports", links: []store.DiscoveredLink{old(link("sw", 1, "nas", 1, "uplink"), 1), link("nas", 1, "sw", 1, "lldp")}, want: []string{"nas 1 to sw 1: undrawn 1000"}},
		{name: "a link from before on a port with something else now", links: []store.DiscoveredLink{old(link("sw", 1, "nas", 1, "uplink"), 1), link("sw", 1, "far-sw", 0, "lldp")}, want: []string{"far-sw 0 to sw 1: live 1000"}},
		{name: "links from before on one port", links: []store.DiscoveredLink{old(link("sw", 1, "nas", 1, "uplink"), 2), old(link("sw", 1, "far-sw", 1, "lldp"), 1)}, want: []string{"far-sw 1 to sw 1: unsure 0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := newConfiguredTestServer(t, config.Config{}, nil)
			one := int64(1)
			ports := map[int64][]store.DevicePort{}
			id := map[string]int64{}
			var devs []store.Device
			payload := store.SnapshotPayload{Links: tc.links, Guests: []store.LiveGuest{{Name: "guest"}}}
			for i, d := range cast {
				d.ID, d.IntegrationID, d.ExternalID = int64(i+1), &one, d.Name
				devs = append(devs, d)
				id[d.Name] = d.ID
				for p := range 4 {
					ports[d.ID] = append(ports[d.ID], store.DevicePort{ID: d.ID*10 + int64(p+1), PortIdx: p + 1, Name: fmt.Sprintf("Port %d", p+1), Kind: "rj45"})
				}
				payload.Devices = append(payload.Devices, store.LiveDevice{ExternalID: d.Name, Name: d.Name, State: "online"})
			}
			for _, name := range []string{"guest", "host"} {
				payload.Devices = append(payload.Devices, store.LiveDevice{ExternalID: name, Name: name, ProductLine: "server", State: "online"})
			}
			for i := range payload.Devices {
				if payload.Devices[i].Name == tc.offline {
					payload.Devices[i].State = "offline"
				}
			}
			for _, c := range tc.clients {
				payload.Clients = append(payload.Clients, store.LiveClient{Name: c[:len(c)-1], UplinkDeviceID: "sw", UplinkPortIdx: int(c[len(c)-1] - '0')})
			}
			live := srv.ints.Live()
			live.ReplaceSuccess(one, 1, payload)
			if tc.stale {
				live.MarkFailure(one, 1, errors.New("no answer"))
			}
			n := srv.netDevicesOf(devs, ports)
			for _, ld := range live.ListDevices(one) {
				if n.byKey[keyOf(ld)] == nil {
					srv.addLive(n, ld, true)
				}
			}

			var cables []store.Cable
			socket := func(s string) (port int64, side string) {
				s, rear := strings.CutSuffix(s, "r")
				if side = "front"; rear {
					side = "rear"
				}
				return id[s[:len(s)-1]]*10 + int64(s[len(s)-1]-'0'), side
			}
			for i, c := range tc.cables {
				cut := strings.IndexFunc(c, func(r rune) bool { return r >= '0' && r <= '9' }) + 1
				if c[cut] == 'r' {
					cut++
				}
				cable := store.Cable{ID: int64(i + 1), CableType: "cat6"}
				cable.PortAID, cable.PortASide = socket(c[:cut])
				cable.PortBID, cable.PortBSide = socket(c[cut+1:])
				cables = append(cables, cable)
			}
			for _, order := range []string{"as reported", "the other way round"} {
				var got []string
				for _, l := range srv.buildTopology(n, cables).links {
					got = append(got, describe(l))
				}
				slices.Sort(got)
				if !slices.Equal(got, tc.want) {
					t.Errorf("%s, links = %q\n want %q", order, got, tc.want)
				}
				if tc.ordered {
					break
				}
				slices.Reverse(payload.Links)
				live.ReplaceSuccess(one, 1, payload)
				if tc.stale {
					live.MarkFailure(one, 1, errors.New("no answer"))
				}
			}
		})
	}
}

// A server without saved network ports has its power supply on number 1, which is also what it calls its first port.
func TestMapLeavesPowerOut(t *testing.T) {
	srv, _, _ := newConfiguredTestServer(t, config.Config{}, nil)
	one := int64(1)
	devs := []store.Device{
		{ID: 1, Name: "sw", Category: "switch", RackID: 1, IntegrationID: &one, ExternalID: "sw"},
		{ID: 2, Name: "nas", Category: "nas", RackID: 1}, {ID: 3, Name: "pdu", Category: "pdu", RackID: 1},
	}
	srv.ints.Live().ReplaceSuccess(one, 1, store.SnapshotPayload{
		Devices: []store.LiveDevice{{ExternalID: "sw", Name: "sw", State: "online"}},
		Ports:   []store.LivePort{{DeviceExternalID: "sw", PortIdx: 3, Name: "Port 3", State: "UP", LLDPNeighborName: "nas", LLDPNeighborPort: "1"}},
	})
	n := srv.netDevicesOf(devs, map[int64][]store.DevicePort{
		1: {{ID: 13, PortIdx: 3, Name: "Port 3", Kind: "rj45"}},
		2: {{ID: 21, PortIdx: 1, Name: "PSU 1", Kind: "power"}},
		3: {{ID: 31, PortIdx: 1, Name: "Outlet 1", Kind: "power"}},
	})
	data := drawTopology(srv.buildTopology(n, []store.Cable{{ID: 1, PortAID: 21, PortBID: 31, CableType: "power"}}))
	if len(data.Links) != 1 || data.Links[0].A.Port != "Port 3" || data.Links[0].B.Port != "Port 1" || data.Links[0].B.PortURL != "" {
		t.Errorf("links = %+v", data.Links)
	}

	// With a cable to the port that someone added for it, that's the port.
	n = srv.netDevicesOf(devs, map[int64][]store.DevicePort{
		1: {{ID: 13, PortIdx: 3, Name: "Port 3", Kind: "rj45"}},
		2: {{ID: 21, PortIdx: 1, Name: "PSU 1", Kind: "power"}, {ID: 22, PortIdx: 2, Name: "LAN", Kind: "rj45"}},
	})
	links := srv.buildTopology(n, []store.Cable{{ID: 1, PortAID: 13, PortBID: 22, CableType: "cat6"}}).links
	if len(links) != 1 || describe(links[0]) != "nas 2 to sw 3: live 0" {
		t.Errorf("with a cable, %d links, the first %s", len(links), describe(links[0]))
	}
}

// Devices that share a name stay where they are, and a dead link isn't the way to the gateway.
func TestDrawTopology(t *testing.T) {
	d := func(name, role string) *netDevice {
		return &netDevice{rack: store.Device{ID: int64(len(name)), RackID: 1, Name: name, Category: role}}
	}
	gw, core, access, nas := d("g", "gateway"), d("co", "switch"), d("acc", "switch"), d("nas-", "nas")
	link := func(a, b *netDevice, down bool) *topoLink {
		return &topoLink{a: netPort{d: a}, b: netPort{d: b}, reported: true, down: down}
	}
	data := drawTopology(topology{
		devices: []*netDevice{gw, core, access, nas},
		links:   []*topoLink{link(gw, access, true), link(gw, core, false), link(core, access, false), link(access, nas, false)},
	})
	for _, n := range data.Nodes {
		if n.Name == "nas-" && (!strings.Contains(n.Trace, topoID(core)) || strings.Contains(n.Trace, views.TopoDown)) {
			t.Errorf("the way from the NAS is %q, want it over core and not over the dead link", n.Trace)
		}
	}

	e := newNetEnv(t)
	unifi := e.integration("unifi", "unifi")
	payload := store.SnapshotPayload{Devices: []store.LiveDevice{{ExternalID: "core", Name: "core", ProductLine: "switch"}}}
	for i := range 20 {
		id := fmt.Sprintf("ap-%d", i)
		payload.Devices = append(payload.Devices, store.LiveDevice{ExternalID: id, Name: "AP", ProductLine: "ap"})
		payload.Links = append(payload.Links, store.DiscoveredLink{DeviceAExtID: id, PortAIdx: 1, DeviceBExtID: "core", PortBIdx: i + 1, Source: "uplink"})
	}
	first := ""
	for range 30 {
		rand.Shuffle(len(payload.Devices), func(i, j int) {
			payload.Devices[i], payload.Devices[j] = payload.Devices[j], payload.Devices[i]
		})
		e.srv.ints.Live().ReplaceSuccess(unifi, e.site, payload)
		picture := fmt.Sprint(drawTopology(e.topology()).Nodes)
		if first == "" {
			first = picture
		} else if picture != first {
			t.Fatal("the same devices in another order give another picture")
		}
	}
}

// Any graph gets columns that lines can run between, without devices on top of each other.
func TestTopologyLayout(t *testing.T) {
	roles := []string{"gateway", "switch", "switch", "switch", "ap", "server", "nas", ""}
	for seed := range uint64(200) {
		r := rand.New(rand.NewPCG(seed, 0))
		var nodes []layoutNode
		for i := range 1 + r.IntN(40) {
			k := r.IntN(len(roles))
			nodes = append(nodes, layoutNode{role: roles[k], rank: k, name: fmt.Sprint(i)})
		}
		var edges [][2]int
		for range r.IntN(60) {
			a, b := r.IntN(len(nodes)), r.IntN(len(nodes))
			if a != b && !slices.Contains(edges, [2]int{a, b}) && !slices.Contains(edges, [2]int{b, a}) {
				edges = append(edges, [2]int{a, b})
			}
		}
		at, lanes, height := layoutTopology(nodes, edges)
		type span struct{ mid, half float64 }
		columns := map[int][]span{}
		for i, p := range at {
			if nodes[i].role == "gateway" && p.col != 0 {
				t.Fatalf("seed %d: gateway in column %d", seed, p.col)
			}
			columns[p.col] = append(columns[p.col], span{p.y, topoNodeHeight / 2})
		}
		for _, e := range edges {
			first, last := min(at[e[0]].col, at[e[1]].col), max(at[e[0]].col, at[e[1]].col)
			if want := max(last-first-1, 0); len(lanes[e]) != want {
				t.Fatalf("seed %d: a line from column %d to %d has %d lanes, want %d", seed, first, last, len(lanes[e]), want)
			}
			for k, y := range lanes[e] {
				columns[first+1+k] = append(columns[first+1+k], span{y, topoLaneHeight / 2})
			}
		}
		for col, spans := range columns {
			slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.mid, b.mid) })
			for i, sp := range spans {
				if sp.mid-sp.half < -1 || sp.mid+sp.half > height+1 {
					t.Fatalf("seed %d: something in column %d is outside the map", seed, col)
				}
				if i > 0 && sp.mid-sp.half < spans[i-1].mid+spans[i-1].half {
					t.Fatalf("seed %d: two things overlap in column %d", seed, col)
				}
			}
		}
		r.Shuffle(len(edges), func(i, j int) { edges[i], edges[j] = edges[j], edges[i] })
		again, _, _ := layoutTopology(nodes, edges)
		if !slices.Equal(at, again) {
			t.Fatalf("seed %d: the same site got another picture", seed)
		}
	}
}

// A switch stands one step after the one it hangs on, and the rest after the last switch they use.
func TestTopologyColumns(t *testing.T) {
	names := []string{"gateway", "core", "access", "far", "nas", "phone", "island", "lonely"}
	roles := []string{"gateway", "switch", "switch", "switch", "nas", "", "switch", "server"}
	var nodes []layoutNode
	for i, role := range roles {
		nodes = append(nodes, layoutNode{role: role, name: names[i]})
	}
	at, _, _ := layoutTopology(nodes, [][2]int{{0, 1}, {1, 2}, {0, 2}, {2, 3}, {4, 1}, {4, 2}, {3, 5}, {6, 7}})
	var got []int
	for _, p := range at {
		got = append(got, p.col)
	}
	if want := []int{0, 1, 1, 2, 2, 3, 1, 2}; !slices.Equal(got, want) {
		t.Errorf("columns of %v = %v, want %v", names, got, want)
	}
}

// What hangs on a switch stands together, in the order of the switches.
func TestTopologyKeepsGroupsTogether(t *testing.T) {
	nodes := []layoutNode{{role: "gateway"}, {role: "switch", name: "a"}, {role: "switch", name: "b"}}
	edges := [][2]int{{0, 1}, {0, 2}}
	for i := range 6 {
		nodes = append(nodes, layoutNode{role: "server", rank: 1, name: fmt.Sprint(i)})
		edges = append(edges, [2]int{2 - i%2, 3 + i})
	}
	at, _, _ := layoutTopology(nodes, edges)
	for i := 3; i < len(nodes); i += 2 {
		for k := 4; k < len(nodes); k += 2 {
			if (at[i].y < at[k].y) != (at[2].y < at[1].y) {
				t.Fatalf("lines cross: %v", at)
			}
		}
	}
}

func TestTopologyPage(t *testing.T) {
	e := newNetEnv(t)
	cookie := setupAdminCookie(t, e.srv)
	page := func(url string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", url, rec.Code)
		}
		return rec.Body.String()
	}
	if body := page("/topology"); !strings.Contains(body, "Nothing is connected yet") {
		t.Error("an empty site doesn't say what the map needs")
	}
	e.buildSite()
	body := page("/topology")
	for _, want := range []string{
		"2 × 10G",
		"1G VLAN 20",
		"through panel 1 and garage-panel 1",
		"Seen live, no cable drawn",
		fmt.Sprintf(`href="/racks/%d?highlight_device=%d"`, e.devices["nas"].RackID, e.devices["nas"].ID),
		"?highlight_port=",
		"Not on the map",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page doesn't have %q", want)
		}
	}
	if fragment := page("/topology/fragment"); !strings.Contains(body, fragment) {
		t.Error("a refresh gives another picture")
	}

	// A device that is only on the rear is shown from there.
	pdu := e.mount(e.rack("Rear"), store.Device{Name: "pdu", Face: "rear"})
	if body := page(fmt.Sprintf("/racks/%d?highlight_device=%d", pdu.RackID, pdu.ID)); !strings.Contains(body, `data-view-face="rear"`) {
		t.Error("a device on the rear is looked for on the front")
	}
	if body := page(fmt.Sprintf("/racks/%d?highlight_device=%d", e.devices["nas"].RackID, e.devices["nas"].ID)); !strings.Contains(body, `data-view-face="front"`) {
		t.Error("a device on the front isn't shown from there")
	}
}
