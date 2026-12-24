package views

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestCablesJSONIncludesDeviceIDsAndSides(t *testing.T) {
	raw := CablesJSON([]store.Cable{
		{
			ID:          11,
			PortAID:     101,
			PortASide:   "front",
			PortBID:     209,
			PortBSide:   "",
			DeviceAID:   10,
			DeviceAName: "patch-01",
			PortAName:   "Port 1",
			DeviceBID:   20,
			DeviceBName: "gw-core-01",
			PortBName:   "Port 9",
			CableType:   "cat6",
			Color:       "#2f7cf6",
			Label:       "WAN Patch",
		},
		{
			ID:          12,
			PortAID:     101,
			PortASide:   "rear",
			PortBID:     301,
			PortBSide:   "rear",
			DeviceAID:   10,
			DeviceAName: "patch-01",
			PortAName:   "Port 1",
			DeviceBID:   30,
			DeviceBName: "isp-modem",
			PortBName:   "Port 1",
			CableType:   "cat5e",
			Color:       "#f59e0b",
			Label:       "Modem Feed",
		},
	})

	var items []CableOverlayItem
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		t.Fatalf("unmarshal CablesJSON: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	if items[0].DeviceAID != 10 || items[0].DeviceBID != 20 || items[0].PortASide != "front" || items[0].PortBSide != "front" {
		t.Fatalf("unexpected front item: %+v", items[0])
	}
	if items[1].DeviceAID != 10 || items[1].DeviceBID != 30 || items[1].PortASide != "rear" || items[1].PortBSide != "rear" || items[1].CableType != "cat5e" {
		t.Fatalf("unexpected rear item: %+v", items[1])
	}
}

func TestGroupConsecutivePortsRespectsContiguityAndCustomNames(t *testing.T) {
	ports := []store.DevicePort{
		{ID: 1, PortIdx: 1, Name: "Port 1", Kind: "rj45", SpeedMbps: 1000, Face: "front"},
		{ID: 2, PortIdx: 2, Name: "Port 2", Kind: "rj45", SpeedMbps: 1000, Face: "front"},
		// Gap at PortIdx 3..4: must NOT merge with 1..2 into "Ports 1–6".
		{ID: 5, PortIdx: 5, Name: "Port 5", Kind: "rj45", SpeedMbps: 1000, Face: "front"},
		{ID: 6, PortIdx: 6, Name: "Port 6", Kind: "rj45", SpeedMbps: 1000, Face: "front"},
		// Distinct custom port names at adjacent indices: must NOT merge into "Ports 7–8".
		{ID: 7, PortIdx: 7, Name: "WAN", Kind: "rj45", SpeedMbps: 2500, Face: "front"},
		{ID: 8, PortIdx: 8, Name: "LAN", Kind: "rj45", SpeedMbps: 2500, Face: "front"},
		// Non-consecutive numeric suffix in names (eth0, eth10) at adjacent indices: must NOT merge.
		{ID: 9, PortIdx: 9, Name: "eth0", Kind: "rj45", SpeedMbps: 1000, Face: "rear"},
		{ID: 10, PortIdx: 10, Name: "eth10", Kind: "rj45", SpeedMbps: 1000, Face: "rear"},
		// Built-in tiered switch names with speed suffixes (e.g. "Port 11 (2.5G)", "Port 12 (2.5G)"): MUST merge!
		{ID: 11, PortIdx: 11, Name: "Port 11 (2.5G)", Kind: "rj45", SpeedMbps: 2500, Face: "front"},
		{ID: 12, PortIdx: 12, Name: "Port 12 (2.5G)", Kind: "rj45", SpeedMbps: 2500, Face: "front"},
	}
	groups := GroupConsecutivePorts(ports, map[int64]bool{2: true})
	if len(groups) != 7 {
		t.Fatalf("expected 7 groups (1-2, 5-6, WAN, LAN, eth0, eth10, 11-12), got %d: %+v", len(groups), groups)
	}
	if groups[4].Label() != "eth0" || groups[5].Label() != "eth10" {
		t.Fatalf("expected eth0 and eth10 kept separate, got %q and %q", groups[4].Label(), groups[5].Label())
	}
	if groups[6].Label() != "Ports 11–12" || len(groups[6].Ports) != 2 {
		t.Fatalf("expected Port 11/12 (2.5G) grouped together, got %+v", groups[6])
	}
	if groups[0].Label() != "Ports 1–2" || groups[0].CabledCount != 1 {
		t.Fatalf("unexpected group 0: %+v", groups[0])
	}
	if groups[1].Label() != "Ports 5–6" {
		t.Fatalf("unexpected group 1: %+v", groups[1])
	}
	if groups[2].Label() != "WAN" || groups[3].Label() != "LAN" {
		t.Fatalf("expected WAN and LAN kept separate, got %q and %q", groups[2].Label(), groups[3].Label())
	}
	if !IsPresetPortSpeed(50000) || IsPresetPortSpeed(20000) {
		t.Fatal("unexpected IsPresetPortSpeed result for 50G/20G")
	}
}

func TestCableTypeOptionsKeepAnUnknownType(t *testing.T) {
	if got := cableTypeOptions("cat6"); len(got) != 10 || !slices.Contains(got, "cat6") {
		t.Errorf("options for cat6 = %v", got)
	}
	if got := cableTypeOptions("c13_c14"); got[len(got)-1] != "c13_c14" {
		t.Errorf("options for an imported type = %v, want it kept", got)
	}
}
