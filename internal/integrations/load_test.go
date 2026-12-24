package integrations

import (
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestPDULoadIsTheSumOfItsMeteredOutlets(t *testing.T) {
	live := NewLiveStore()
	live.ReplaceSuccess(1, 1, store.SnapshotPayload{
		Devices: []store.LiveDevice{{ExternalID: "pdu"}, {ExternalID: "plug"}, {ExternalID: "ups", LoadKnown: true, LoadW: 300}, {ExternalID: "switch"}},
		Outlets: []store.LiveOutlet{
			{DeviceExternalID: "pdu", Index: 2, HasMetering: true, PowerW: 40.5},
			{DeviceExternalID: "pdu", Index: 1, HasMetering: true, PowerW: 100},
			{DeviceExternalID: "pdu", Index: 3},
			{DeviceExternalID: "plug", Index: 1, RelayState: true},
		},
	})
	intID := int64(1)
	devs := []store.Device{
		{ID: 1, IntegrationID: &intID, ExternalID: "pdu"},
		{ID: 2, IntegrationID: &intID, ExternalID: "plug"},
		{ID: 3, IntegrationID: &intID, ExternalID: "ups"},
		{ID: 4, IntegrationID: &intID, ExternalID: "switch"},
	}
	got := live.LoadRackLiveState(devs, nil).Devices
	for id, want := range map[int64]struct {
		watts float64
		known bool
	}{
		1: {140.5, true},
		2: {0, false}, // a plug that only switches
		3: {300, true},
		4: {0, false},
	} {
		if d := got[id]; d.LoadW != want.watts || d.LoadKnown != want.known {
			t.Errorf("%s: load = %.1f W (known: %v), want %.1f W (known: %v)", d.ExternalID, d.LoadW, d.LoadKnown, want.watts, want.known)
		}
	}
}
