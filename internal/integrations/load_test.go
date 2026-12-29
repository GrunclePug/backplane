package integrations

import (
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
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

// With a worker, the poll after a switch comes later than the page that shows the result.
func TestSwitchedOutletShowsBeforeTheNextPoll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	storetest.Create(t, path)
	st, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.SeedBuiltins(t.Context()); err != nil {
		t.Fatal(err)
	}
	sites, err := st.ListSites(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	it, err := st.CreateIntegration(t.Context(), store.Integration{SiteID: sites[0].ID, Name: "Demo", Kind: "demo", BaseURL: "sim://local", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(st, nil, nil, slog.New(slog.DiscardHandler), 0)
	if err := m.SyncOne(t.Context(), it); err != nil {
		t.Fatal(err)
	}
	m.workers[it.ID] = &integrationWorker{trigger: make(chan struct{}, 1)} // never polls
	for _, tc := range []struct {
		action string
		on     bool
	}{{"toggle_outlet", false}, {"toggle_outlet", true}, {"power_cycle_outlet", false}} {
		if _, err := m.ExecuteAction(t.Context(), "admin", it.ID, "pdu-01", ActionRequest{Action: tc.action, ExternalID: "demo-pdu-01", OutletIdx: 9, Enable: tc.on}); err != nil {
			t.Fatal(err)
		}
		for _, o := range m.Live().ListOutletsForDevice(it.ID, "demo-pdu-01") {
			if want := tc.on || o.Index != 9; o.RelayState != want {
				t.Errorf("after %s %v, outlet %d is on: %v, want %v", tc.action, tc.on, o.Index, o.RelayState, want)
			}
		}
	}
}

func TestStalePollDoesNotUndoASwitch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		live := NewLiveStore()
		poll := func(relays ...bool) (on [2]bool) {
			live.ReplaceSuccess(1, 1, store.SnapshotPayload{
				Devices: []store.LiveDevice{{ExternalID: "pdu"}},
				Outlets: []store.LiveOutlet{{DeviceExternalID: "pdu", Index: 1, RelayState: relays[0]}, {DeviceExternalID: "pdu", Index: 2, RelayState: relays[1]}},
			})
			for i, o := range live.ListOutletsForDevice(1, "pdu") {
				on[i] = o.RelayState
			}
			return on
		}
		poll(true, true)
		live.SetOutlet(1, "pdu", 2, false)
		if got := poll(true, true); got != [2]bool{true, false} {
			t.Errorf("a poll that read the outlets before the switch: %v", got)
		}
		time.Sleep(outletOffHold)
		if got := poll(true, true); got != [2]bool{true, true} {
			t.Errorf("once the switch is old: %v", got)
		}

		live.SetOutlet(1, "pdu", 2, false)
		live.SetOutlet(1, "pdu", 2, true)
		if got := poll(true, true); got != [2]bool{true, true} {
			t.Errorf("switched off and on again: %v", got)
		}
		if got := poll(true, false); got != [2]bool{true, false} {
			t.Errorf("a poll says that the outlet didn't go on: %v", got)
		}

		// While polls fail, what is known about the outlet is as old as the switch.
		live.MarkFailure(1, 1, errors.New("no answer"))
		time.Sleep(time.Hour)
		live.SetOutlet(1, "pdu", 1, false)
		live.MarkFailure(1, 1, errors.New("no answer"))
		if o := live.ListOutletsForDevice(1, "pdu"); !o[0].LastSeen.Equal(time.Now()) || !o[1].LastSeen.Equal(time.Now().Add(-time.Hour)) {
			t.Errorf("switched between failed polls: %+v", o)
		}
	})
}
