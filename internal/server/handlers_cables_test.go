package server

import (
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestSuggestedCableTypes(t *testing.T) {
	srv, _, _ := newTestServer(t)
	links := srv.ints.Live().ListAllLinks()
	if len(links) == 0 {
		t.Fatal("the demo has no neighbour links")
	}
	lk := links[0]
	intID := lk.IntegrationID
	devs := []store.Device{
		{ID: 1, IntegrationID: &intID, ExternalID: lk.DeviceAExtID},
		{ID: 2, IntegrationID: &intID, ExternalID: lk.DeviceBExtID},
	}
	for _, tc := range []struct{ kindA, kindB, want string }{
		{"rj45", "rj45", "cat6a"}, // the demo links run at 10G, still copper
		{"sfp_plus", "rj45", "cat6a"},
		{"keystone", "sfp28", "cat6a"},
		{"sfp_plus", "sfp_plus", "dac"},
		{"qsfp", "sfp28", "dac"},
	} {
		got := srv.computeSuggestedRackCables(devs, map[int64][]store.DevicePort{
			1: {{ID: 1, PortIdx: lk.PortAIdx, Kind: tc.kindA}},
			2: {{ID: 2, PortIdx: lk.PortBIdx, Kind: tc.kindB}},
		}, nil)
		if len(got) != 1 || got[0].CableType != tc.want {
			t.Errorf("%s to %s: got %+v, want one %s", tc.kindA, tc.kindB, got, tc.want)
		}
	}
}
