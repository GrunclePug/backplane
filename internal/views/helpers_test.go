package views

import (
	"encoding/json"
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
