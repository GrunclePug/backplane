package store

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSummarizeRackLoad(t *testing.T) {
	pduA := Device{ID: 1, Category: "pdu", UPosition: 1, UHeight: 1}
	pduB := Device{ID: 2, Category: "pdu", UPosition: 2, UHeight: 1}
	ups := Device{ID: 3, Category: "ups", UPosition: 3, UHeight: 2}
	devs := []Device{pduA, pduB, ups}
	load := func(watts float64) LiveDevice { return LiveDevice{State: "online", LoadKnown: true, LoadW: watts} }

	for _, tc := range []struct {
		name  string
		mode  string
		live  map[int64]LiveDevice
		watts float64
		known bool
	}{
		{"nothing measures", "live", map[int64]LiveDevice{1: {State: "online"}}, 0, false},
		{"two PDUs add up", "live", map[int64]LiveDevice{1: load(120), 2: load(80)}, 200, true},
		{"an idle PDU is known", "live", map[int64]LiveDevice{1: load(0)}, 0, true},
		{"the UPS has the PDUs in its load", "live", map[int64]LiveDevice{1: load(120), 2: load(80), 3: load(230)}, 230, true},
		{"the UPS feeds only a part", "live", map[int64]LiveDevice{1: load(120), 2: load(80), 3: load(90)}, 200, true},
		{"a UPS filed as something else", "live", map[int64]LiveDevice{1: load(120), 2: {State: "online", Kind: "snmp_ups", LoadKnown: true, LoadW: 130}}, 130, true},
		{"an offline PDU measures nothing", "live", map[int64]LiveDevice{1: load(120), 2: {State: "offline", LoadKnown: true, LoadW: 80}}, 120, true},
		{"only a UPS", "live", map[int64]LiveDevice{3: load(90)}, 90, true},
		{"a blueprint has no live data", "blueprint", map[int64]LiveDevice{1: load(120)}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sum := SummarizeRack(Rack{UHeight: 12, Mode: tc.mode}, devs, nil, tc.live)
			if sum.LoadWatts != tc.watts || sum.LoadKnown != tc.known {
				t.Errorf("load = %.0f W (known: %v), want %.0f W (known: %v)", sum.LoadWatts, sum.LoadKnown, tc.watts, tc.known)
			}
			if sum.PoEWattsKnown {
				t.Error("the load counts as PoE")
			}
		})
	}
}

// testPower is a rack with two PDUs, a UPS and two devices to plug in. "pve.1>a.2" is a cable from power supply 1 of
// pve to outlet 2 of a, and "pve.3" is a power supply that isn't plugged in. The outlets of the PDUs report that
// they are on, except the one in off, which can also be a PDU that is offline ("b") or
// missing from the live data ("no b").
func testPower(off string, plugs ...string) (PowerMap, map[string]Device) {
	integration := int64(1)
	devs := map[string]Device{
		"a":   {ID: 1, Name: "a", Category: "pdu", IntegrationID: &integration, ExternalID: "a"},
		"b":   {ID: 2, Name: "b", Category: "pdu", IntegrationID: &integration, ExternalID: "b"},
		"ups": {ID: 3, Name: "ups", Category: "ups"},
		"pve": {ID: 4, Name: "pve", Category: "server"},
		"sw":  {ID: 5, Name: "sw", Category: "switch"},
	}
	portID := func(plug string) int64 {
		name, idx, _ := strings.Cut(plug, ".")
		n, _ := strconv.ParseInt(idx, 10, 64)
		return devs[name].ID*10 + n
	}
	var cables []Cable
	seen := make(map[int64]bool)
	ports := make(map[int64][]DevicePort)
	add := func(plug string) {
		if id := portID(plug); !seen[id] {
			seen[id] = true
			ports[id/10] = append(ports[id/10], DevicePort{ID: id, DeviceID: id / 10, PortIdx: int(id % 10), Name: plug, Kind: "power"})
		}
	}
	for _, source := range []string{"a", "b", "ups"} {
		for i := 1; i <= 4; i++ {
			add(fmt.Sprintf("%s.%d", source, i))
		}
	}
	for i, plug := range plugs {
		from, to, cabled := strings.Cut(plug, ">")
		add(from)
		if cabled {
			add(to)
			cables = append(cables, Cable{ID: int64(i + 1), PortAID: portID(from), PortBID: portID(to), CableType: "power"})
		}
	}
	list := slices.SortedFunc(maps.Values(devs), func(x, y Device) int { return cmp.Compare(x.ID, y.ID) })
	live := RackLiveState{Devices: make(map[int64]LiveDevice), Outlets: make(map[int64][]LiveOutlet)}
	is := func(what string) bool { return slices.Contains(strings.Split(off, ", "), what) }
	for _, name := range []string{"a", "b"} {
		id := devs[name].ID
		live.Devices[id] = LiveDevice{State: "online"}
		if is(name) {
			live.Devices[id] = LiveDevice{State: "offline"}
		}
		if is(name + " is lost") {
			live.Devices[id] = LiveDevice{State: "connection_interrupted"}
		}
		if is(name + " updates") {
			live.Devices[id] = LiveDevice{State: "adopting"}
		}
		if is("no " + name) {
			delete(live.Devices, id)
		}
		if is(name + " was never read") {
			live.Devices[id] = LiveDevice{State: "online", OutletsUnread: true}
			continue
		}
		for i := 1; i <= 4; i++ {
			outlet := fmt.Sprintf("%s.%d", name, i)
			o := LiveOutlet{Index: i, RelayState: !is(outlet) && !is(outlet+" was")}
			if is(name+" is unread") || is(outlet+" was") {
				o.LastSeen = time.Now().Add(-time.Hour)
			}
			live.Outlets[id] = append(live.Outlets[id], o)
		}
	}
	live.Devices[devs["sw"].ID] = LiveDevice{State: "offline"} // says nothing about its power
	return NewPowerMap(list, ports, cables, live), devs
}

func TestPowerRisks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plugs []string
		off   string // an outlet that is off, or what is wrong with a PDU
		want  string // device, unplugged, off, silent, source
	}{
		{"nothing plugged in", []string{"pve.1", "pve.2"}, "", ""},
		{"one power supply", []string{"pve.1>a.2"}, "", ""},
		{"two PDUs", []string{"pve.1>a.2", "pve.2>b.2"}, "", ""},
		{"a PDU and a UPS", []string{"pve.1>a.2", "pve.2>ups.1"}, "", ""},
		{"both on one PDU", []string{"pve.1>a.2", "pve.2>a.3"}, "", "pve [] [] [] a"},
		{"one isn't plugged in", []string{"pve.1>a.2", "pve.2"}, "", "pve [pve.2] [] [] "},
		{"the third isn't plugged in", []string{"pve.1>a.2", "pve.2>b.2", "pve.3"}, "", "pve [pve.3] [] [] "},
		{"one is off", []string{"pve.1>a.2", "pve.2>b.2"}, "b.2", "pve [] [pve.2] [] "},
		{"the only plug is off", []string{"pve.1>a.2", "pve.2"}, "a.2", ""},
		{"one PDU doesn't answer", []string{"pve.1>a.2", "pve.2>b.2"}, "b", "pve [] [] [pve.2] "},
		{"one PDU isn't in the live data", []string{"pve.1>a.2", "pve.2>b.2"}, "no b", "pve [] [] [pve.2] "},
		{"one PDU is in a state that nobody knows", []string{"pve.1>a.2", "pve.2>b.2"}, "b is lost", "pve [] [] [pve.2] "},
		{"one PDU doesn't say what is on", []string{"pve.1>a.2", "pve.2>b.2"}, "b is unread", "pve [] [] [pve.2] "},
		{"one was off when the PDU last said so", []string{"pve.1>a.2", "pve.2>b.2"}, "b.2 was", "pve [] [pve.2?] [] "},
		{"one PDU has never said what is on", []string{"pve.1>a.2", "pve.2>b.2"}, "b was never read", "pve [] [] [pve.2] "},
		{"none of the PDUs says what is on", []string{"pve.1>a.2", "pve.2>b.2"}, "a is unread, b was never read", ""},
		{"one PDU doesn't answer and the other doesn't say what is on", []string{"pve.1>a.2", "pve.2>b.2"}, "a is unread, b", "pve [] [] [pve.1 pve.2] "},
		{"none of the PDUs answers", []string{"pve.1>a.2", "pve.2>b.2"}, "a, b", ""},
		{"the only PDU doesn't say what is on", []string{"pve.1>b.2", "pve.2>b.3"}, "b is unread", "pve [] [] [pve.1 pve.2] b"},
		{"one PDU updates its firmware", []string{"pve.1>a.2", "pve.2>b.2"}, "b updates", ""},
		{"the only PDU doesn't answer", []string{"pve.1>b.2", "pve.2>b.3"}, "b", "pve [] [] [pve.1 pve.2] b"},
		{"the PDU of the only plug doesn't answer", []string{"pve.1>b.2", "pve.2"}, "b", "pve [pve.2] [] [pve.1] "},
		{"PDUs aren't checked", []string{"a.1>ups.1", "b.1>ups.2"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := testPower(tc.off, tc.plugs...)
			var got []string
			for _, r := range m.Risks() {
				source := ""
				if r.Source != nil {
					source = r.Source.Name
				}
				var silent []string
				for _, s := range r.Silent {
					silent = append(silent, s.Port.Name)
				}
				for _, name := range r.WasOff {
					r.Off = append(r.Off, name+"?")
				}
				got = append(got, fmt.Sprint(r.Device.Name, " ", r.Unplugged, " ", r.Off, " ", silent, " ", source))
			}
			if strings.Join(got, ", ") != tc.want {
				t.Errorf("risks = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPluggedInto(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plugs []string
		off   string // an outlet that is off, or what is wrong with a PDU
		want  string // what is plugged into a.2 > its other power supplies
	}{
		{"nothing is known", nil, "", "nothing"},
		{"a single power supply", []string{"sw.1>a.2"}, "", "sw.1 >"},
		{"cabled the other way round", []string{"a.2>sw.1"}, "", "sw.1 >"},
		{"another power supply", []string{"pve.1>a.2", "pve.2>b.2"}, "", "pve.1 > pve.2"},
		{"the other one on the same PDU", []string{"pve.1>a.2", "pve.2>a.3"}, "", "pve.1 > pve.2"},
		{"the other one isn't plugged in", []string{"pve.1>a.2", "pve.2"}, "", "pve.1 >"},
		{"the other one is off", []string{"pve.1>a.2", "pve.2>b.2", "pve.3>ups.1"}, "b.2", "pve.1 > pve.3"},
		{"the PDU of the other one doesn't answer", []string{"pve.1>a.2", "pve.2>b.2"}, "b", "pve.1 > pve.2?"},
		{"the PDU of the other one isn't in the live data", []string{"pve.1>a.2", "pve.2>b.2"}, "no b", "pve.1 > pve.2?"},
		{"the PDU of the other one is in a state that nobody knows", []string{"pve.1>a.2", "pve.2>b.2"}, "b is lost", "pve.1 > pve.2?"},
		{"the PDU of the other one doesn't say what is on", []string{"pve.1>a.2", "pve.2>b.2"}, "b is unread", "pve.1 > pve.2?"},
		{"the PDU of the other one has never said what is on", []string{"pve.1>a.2", "pve.2>b.2"}, "b was never read", "pve.1 > pve.2?"},
		{"the other one was off when the PDU last said so", []string{"pve.1>a.2", "pve.2>b.2"}, "b.2 was", "pve.1 >"},
		{"a cable between two PDUs has no direction", []string{"b.1>a.2"}, "", "nothing"},
		{"a cable between two devices is no outlet", []string{"sw.1>pve.1", "pve.2>a.2"}, "", "pve.2 >"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, devs := testPower(tc.off, tc.plugs...)
			got := "nothing"
			if plug, others, ok := m.PluggedInto(devs["a"].ID, 2); ok {
				got = plug.Port.Name + " >"
				for _, s := range others {
					got += " " + s.Port.Name
					if s.Silent {
						got += "?"
					}
				}
			}
			if got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestDeviceThatDoesNotAnswerIsNoSilentSource(t *testing.T) {
	m, devs := testPower("", "sw.1>a.1")
	if s := m.Supplies(devs["a"].ID)[0]; s.CableID == 0 || s.Silent {
		t.Errorf("outlet of sw = %+v", s)
	}
}

func TestFreeOutlets(t *testing.T) {
	m, _ := testPower("", "pve.1>a.2", "ups.4>b.1")
	var got []string
	for _, o := range m.FreeOutlets() {
		got = append(got, o.Port.Name)
	}
	if want := "a.1 a.3 a.4 b.2 b.3 b.4 ups.1 ups.2 ups.3"; strings.Join(got, " ") != want {
		t.Errorf("free outlets = %v, want %s", got, want)
	}
}

func TestPlugIn(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := t.Context()
	sites, err := s.ListSites(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rack, err := s.CreateRack(ctx, Rack{SiteID: sites[0].ID, Name: "Rack", UHeight: 12})
	if err != nil {
		t.Fatal(err)
	}
	rackID := rack.ID
	add := func(name, category string, u int, ports []TemplatePort) (Device, []DevicePort) {
		t.Helper()
		d, err := s.CreateDevice(ctx, Device{RackID: rackID, Name: name, Category: category, UPosition: u, UHeight: 1}, ports)
		if err != nil {
			t.Fatal(err)
		}
		saved, err := s.ListDevicePorts(ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		return d, saved
	}
	pdu, outlets := add("pdu", "pdu", 1, append(makePDUPorts(3), TemplatePort{Idx: 4, Name: "Mgmt", Kind: "rj45"}))
	pve, nics := add("pve", "server", 2, makeServerPorts(2, 0, false))
	other, _ := add("other", "server", 3, nil)
	elsewhere, err := s.CreateRack(ctx, Rack{SiteID: sites[0].ID, Name: "Elsewhere", UHeight: 12})
	if err != nil {
		t.Fatal(err)
	}
	far, err := s.CreateDevice(ctx, Device{RackID: elsewhere.ID, Name: "far", Category: "server", UPosition: 1, UHeight: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name                 string
		device, port, outlet int64
	}{
		{"no outlet chosen", pve.ID, 0, 0},
		{"a data port of the PDU", pve.ID, 0, outlets[3].ID},
		{"a port of another server", pve.ID, 0, nics[0].ID},
		{"a PDU into itself", pdu.ID, 0, outlets[0].ID},
		{"a network port as the power supply", pve.ID, nics[0].ID, outlets[0].ID},
		{"the port of another device", other.ID, nics[0].ID, outlets[0].ID},
		{"a device in another rack", far.ID, 0, outlets[0].ID},
	} {
		if err := s.PlugIn(ctx, rackID, tc.device, tc.port, tc.outlet); err == nil {
			t.Errorf("%s: plugged in", tc.name)
		}
	}
	if err := s.PlugIn(ctx, elsewhere.ID, far.ID, 0, outlets[0].ID); err == nil {
		t.Error("plugged into an outlet in another rack")
	}
	if ports, _ := s.ListDevicePorts(ctx, pve.ID); len(ports) != 2 {
		t.Fatalf("a refused plug left a power supply behind: %+v", ports)
	}

	if err := s.PlugIn(ctx, rackID, pve.ID, 0, outlets[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := s.PlugIn(ctx, rackID, other.ID, 0, outlets[0].ID); err == nil {
		t.Error("two plugs in one outlet")
	}
	if err := s.PlugIn(ctx, rackID, pve.ID, 0, outlets[1].ID); err != nil {
		t.Fatal(err)
	}
	ports, _ := s.ListDevicePorts(ctx, pve.ID)
	if len(ports) != 4 || ports[2].Name != "PSU 1" || ports[3].Name != "PSU 2" || ports[3].Kind != "power" || ports[3].Face != "rear" {
		t.Fatalf("ports = %+v", ports)
	}

	// A network card that is added later gets its index, and the power supply keeps its cable.
	live := []LivePort{{PortIdx: 1, Name: "eth0"}, {PortIdx: 2, Name: "eth1"}, {PortIdx: 3, Name: "eth2"}}
	if err := s.PlugIn(ctx, rackID, pve.ID, 0, outlets[2].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncDeviceHardwareFromLive(ctx, pve.ID, live, nil, true); err != nil {
		t.Fatal(err)
	}
	ports, _ = s.ListDevicePorts(ctx, pve.ID)
	var names []string
	for _, p := range ports {
		names = append(names, fmt.Sprint(p.PortIdx, " ", p.Name, " ", p.Face))
	}
	// More power supplies than network ports don't pull the new one to the rear.
	if got := strings.Join(names, ", "); got != "1 eth0 front, 2 eth1 front, 3 eth2 front, 4 PSU 2 rear, 5 PSU 3 rear, 6 PSU 1 rear" {
		t.Errorf("ports after the sync = %s", got)
	}
	if cables, _ := s.ListRackCables(ctx, rackID); len(cables) != 3 {
		t.Errorf("cables = %+v", cables)
	}
}

func TestAddLiveOutlets(t *testing.T) {
	t.Parallel()
	s := openTestStore(t)
	ctx := t.Context()
	sites, err := s.ListSites(ctx)
	if err != nil {
		t.Fatal(err)
	}
	live := []LiveOutlet{{Index: 1}, {Index: 5}, {Index: 6}}
	mgmt := []TemplatePort{{Idx: 1, Name: "Mgmt", Kind: "rj45"}}
	for _, tc := range []struct {
		name, mode, category string
		ports                []TemplatePort
		want                 string
	}{
		{"mounted from its live ports", "live", "pdu", mgmt, "1 Mgmt, 5 Outlet 5, 6 Outlet 6"},
		{"has its outlets", "live", "pdu", makePDUPorts(2), "1 Outlet 1, 2 Outlet 2"},
		{"a blueprint", "blueprint", "pdu", mgmt, "1 Mgmt"},
		{"a server", "live", "server", mgmt, "1 Mgmt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rack, err := s.CreateRack(ctx, Rack{SiteID: sites[0].ID, Name: tc.name, UHeight: 12, Mode: tc.mode})
			if err != nil {
				t.Fatal(err)
			}
			d, err := s.CreateDevice(ctx, Device{RackID: rack.ID, Name: "d", Category: tc.category, UPosition: 1, UHeight: 1}, tc.ports)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := s.AddLiveOutlets(ctx, d.ID, live); err != nil {
					t.Fatal(err)
				}
			}
			ports, _ := s.ListDevicePorts(ctx, d.ID)
			var got []string
			for _, p := range ports {
				got = append(got, fmt.Sprint(p.PortIdx, " ", p.Name))
			}
			if strings.Join(got, ", ") != tc.want {
				t.Errorf("ports = %v, want %s", got, tc.want)
			}
		})
	}
}

func TestPowerPortHasNoLivePort(t *testing.T) {
	live := map[int]LivePort{7: {Name: "eth7"}}
	if lp, ok := (DevicePort{PortIdx: 7, Kind: "power"}).Live(live); ok {
		t.Errorf("a power supply shows %s", lp.Name)
	}
	if _, ok := (DevicePort{PortIdx: 7, Kind: "rj45"}).Live(live); !ok {
		t.Error("a network port lost its live data")
	}
}
