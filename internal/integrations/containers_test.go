package integrations

import (
	"errors"
	"slices"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestPortTexts(t *testing.T) {
	tests := []struct {
		name  string
		ports []portRange
		want  []string
	}{
		{"none", nil, []string{}},
		{"IPv4 and IPv6 are one", []portRange{{"0.0.0.0", 443, 443, 1, "tcp"}, {"::", 443, 443, 1, "tcp"}}, []string{"443"}},
		{"another port inside", []portRange{{"", 8080, 80, 1, "tcp"}}, []string{"8080 → 80"}},
		{"UDP says so", []portRange{{"", 53, 53, 1, "udp"}, {"", 53, 53, 1, "tcp"}}, []string{"53", "53/udp"}},
		{"one address", []portRange{{"127.0.0.1", 5432, 5432, 1, "tcp"}, {"::1", 5432, 5432, 1, "tcp"}}, []string{"127.0.0.1:5432", "[::1]:5432"}},
		{"neighbours are a range", []portRange{{"", 6001, 7001, 1, "tcp"}, {"", 6000, 7000, 1, "tcp"}, {"", 6002, 7002, 3, "tcp"}}, []string{"6000-6004 → 7000-7004"}},
		{"neighbours that go elsewhere", []portRange{{"", 80, 8080, 1, "tcp"}, {"", 81, 8443, 1, "tcp"}}, []string{"80 → 8080", "81 → 8443"}},
		{"in the order of the host's ports", []portRange{{"", 9000, 9000, 1, "tcp"}, {"127.0.0.1", 22, 22, 1, "tcp"}, {"", 443, 443, 1, "udp"}}, []string{"127.0.0.1:22", "443/udp", "9000"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := portTexts(tt.ports); !slices.Equal(got, tt.want) {
				t.Fatalf("portTexts = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestContainersGoStaleWithTheirHost(t *testing.T) {
	live := NewLiveStore()
	poll := store.SnapshotPayload{
		Devices: []store.LiveDevice{{ExternalID: "nas-01", Kind: "truenas_host"}},
		Containers: []store.LiveContainer{
			{DeviceExternalID: "nas-01", Project: "web", Name: "proxy", State: "running"},
			{DeviceExternalID: "nas-01", Project: "photos", Name: "server", State: "running"},
		},
	}
	live.ReplaceSuccess(1, 1, poll)
	live.ReplaceSuccess(2, 1, store.SnapshotPayload{Containers: []store.LiveContainer{{DeviceExternalID: "other", Name: "elsewhere", State: "running"}}})

	live.MarkFailure(1, 1, errors.New("no answer"))
	id := int64(1)
	dev := store.Device{ID: 7, IntegrationID: &id, ExternalID: "nas-01"}
	got := live.LoadRackLiveState([]store.Device{dev}, nil).Containers[7]
	if len(got) != 2 || got[0].Name != "server" || got[0].ShownState() != "stale" || got[0].State != "running" {
		t.Fatalf("after a failed poll: %+v", got)
	}

	// An answer makes them current again, and what a page got earlier doesn't change under it.
	_, next := live.ReplaceSuccess(1, 1, poll)
	live.MarkFailure(1, 1, errors.New("no answer"))
	if c := next.Containers["nas-01"][0]; c.Stale {
		t.Fatalf("after an answer: %+v", c)
	}
	if all := live.ListContainers(); len(all) != 3 || all[0].Name != "elsewhere" || all[0].Host != "other" || all[0].Stale {
		t.Fatalf("all containers: %+v", all)
	}
}
