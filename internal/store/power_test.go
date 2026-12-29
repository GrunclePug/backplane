package store

import "testing"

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
