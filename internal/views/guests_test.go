package views

import (
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestMachineGuestState(t *testing.T) {
	t.Parallel()
	lab := store.Integration{Name: "Lab", Kind: "proxmox", BaseURL: "https://pve.example.com:8006/"}
	ref := store.GuestRef{IntegrationID: 1, VMID: 101}
	live := func(kind, status string, stale bool) *store.LiveGuest {
		return &store.LiveGuest{GuestType: kind, VMID: 101, NodeName: "pve-01", Status: status, Stale: stale}
	}
	for _, c := range []struct {
		g                      MachineGuest
		kind, lamp, text, link string
	}{
		{MachineGuest{Live: live("qemu", "running", false)}, "Virtual machine", "ok", "Running on pve-01.", "https://pve.example.com:8006/#v1:0:=qemu%2F101"},
		{MachineGuest{Live: live("lxc", "stopped", false)}, "Container", "off", "Stopped on pve-01.", "https://pve.example.com:8006/#v1:0:=lxc%2F101"},
		{MachineGuest{Live: live("qemu", "paused", false)}, "Virtual machine", "wait", "Paused on pve-01.", "https://pve.example.com:8006/#v1:0:=qemu%2F101"},
		{MachineGuest{Live: live("qemu", "running", true)}, "Virtual machine", "off", "Lab doesn't answer. Last seen running on pve-01.", "https://pve.example.com:8006/#v1:0:=qemu%2F101"},
		{MachineGuest{Answered: true}, "Virtual machine", "wait", "Lab doesn't list ID 101. If it was removed, choose another one in the settings.", ""},
		{MachineGuest{}, "Virtual machine", "off", "No news from Lab.", ""},
	} {
		c.g.Ref, c.g.Integration = ref, lab
		if lamp, text := c.g.state(); lamp != c.lamp || text != c.text {
			t.Errorf("%s %q, want %s %q", lamp, text, c.lamp, c.text)
		}
		if got := c.g.kind(); got != c.kind {
			t.Errorf("%s: %s, want %s", c.text, got, c.kind)
		}
		if got := c.g.link(); got != c.link {
			t.Errorf("%s: %s, want %s", c.text, got, c.link)
		}
	}
	if got := (&MachineGuest{Live: live("qemu", "running", false), Integration: store.Integration{Kind: "demo"}}).link(); got != "" {
		t.Errorf("the demo has no page: %s", got)
	}
}

func TestParseRunsOn(t *testing.T) {
	t.Parallel()
	dev := int64(7)
	for _, want := range []store.ManagedHost{{}, {DeviceID: &dev}, {Guest: &store.GuestRef{IntegrationID: 3, VMID: 101}}} {
		got := store.ManagedHost{DeviceID: &dev, Guest: &store.GuestRef{}} // whatever was there before goes
		if !ParseRunsOn(RunsOn(want), &got) || RunsOn(got) != RunsOn(want) || (got.DeviceID == nil) != (want.DeviceID == nil) || (got.Guest == nil) != (want.Guest == nil) {
			t.Errorf("%q came back as %q", RunsOn(want), RunsOn(got))
		}
	}
	for _, bad := range []string{"device:", "device:x", "device:7 ", "device:07", "device:0", "guest:3", "guest:3:", "guest:3:101:1", "7"} {
		if ParseRunsOn(bad, &store.ManagedHost{}) {
			t.Errorf("%q was accepted", bad)
		}
	}
}
