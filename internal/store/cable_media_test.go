package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCableMismatch(t *testing.T) {
	for _, tc := range []struct {
		name, kindA, kindB, cable string
		fits                      bool
	}{
		{"copper", "rj45", "keystone", "cat6", true},
		{"dac between cages", "sfp_plus", "sfp28", "dac", true},
		{"copper into a cage with a transceiver", "sfp_plus", "keystone", "cat6a", true},
		{"fiber into rj45 with a converter", "rj45", "sfp", "fiber_om4", true},
		{"console over cat5e", "console", "rj45", "cat5e", true},
		{"power", "power", "power", "power", true},
		{"power with an unnamed cable", "power", "power", "other", true},
		{"power with an imported type", "power", "power", "c13_c14", true},
		{"power to ethernet", "power", "rj45", "cat6", false},
		{"ethernet to power, other cable", "keystone", "POWER", "other", false},
		{"power to console", "console", "power", "power", false},
		{"power cable between ethernet ports", "rj45", "rj45", "power", false},
		{"cat6 between outlets", "power", "power", "cat6", false},
		{"fiber between outlets", "power", "power", " Fiber_OS2 ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := cableMismatch(tc.kindA, tc.kindB, tc.cable)
			if (got == "") != tc.fits {
				t.Errorf("cableMismatch(%q, %q, %q) = %q, want fits=%v", tc.kindA, tc.kindB, tc.cable, got, tc.fits)
			}
			if swapped := cableMismatch(tc.kindB, tc.kindA, tc.cable); swapped != got {
				t.Errorf("the order of the ends matters: %q and %q", got, swapped)
			}
		})
	}
}

func TestCablesRefusePowerToData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t)

	sites, _ := st.ListSites(ctx)
	rk, err := st.CreateRack(ctx, Rack{SiteID: sites[0].ID, Name: "Media", UHeight: 12, DepthMM: 900})
	if err != nil {
		t.Fatalf("create rack: %v", err)
	}
	dev, err := st.CreateDevice(ctx, Device{RackID: rk.ID, Name: "box", Category: "server", UPosition: 1, UHeight: 1}, []TemplatePort{
		{Idx: 1, Name: "LAN 1", Kind: "rj45"},
		{Idx: 2, Name: "LAN 2", Kind: "rj45"},
		{Idx: 3, Name: "PSU 1", Kind: "power"},
		{Idx: 4, Name: "PSU 2", Kind: "power"},
		{Idx: 5, Name: "PSU 3", Kind: "power"},
	})
	if err != nil {
		t.Fatalf("create device: %v", err)
	}
	ports, _ := st.ListDevicePorts(ctx, dev.ID)
	lan1, lan2, psu1, psu2, psu3 := ports[0].ID, ports[1].ID, ports[2].ID, ports[3].ID, ports[4].ID

	if _, err := st.CreateCable(ctx, Cable{RackID: rk.ID, PortAID: psu1, PortBID: lan1, CableType: "cat6"}); !errors.Is(err, ErrCableMismatch) {
		t.Fatalf("power to ethernet: got %v, want ErrCableMismatch", err)
	}

	// Without a type, the ports decide.
	id, err := st.CreateCable(ctx, Cable{RackID: rk.ID, PortAID: psu1, PortBID: psu2})
	if err != nil {
		t.Fatalf("power to power: %v", err)
	}
	power, _ := st.GetCableInRack(ctx, rk.ID, id)
	if power.CableType != "power" {
		t.Fatalf("default cable between power ports = %q, want power", power.CableType)
	}
	bad := power
	bad.PortBID = lan1
	if err := st.UpdateCable(ctx, bad); !errors.Is(err, ErrCableMismatch) {
		t.Fatalf("move a power cable to ethernet: got %v, want ErrCableMismatch", err)
	}
	bad = power
	bad.CableType = "cat6"
	if err := st.UpdateCable(ctx, bad); !errors.Is(err, ErrCableMismatch) {
		t.Fatalf("turn a power cable into cat6: got %v, want ErrCableMismatch", err)
	}

	// A cable from before the check: everything about it can be edited, moved and repaired, but not made worse.
	if _, err := st.write.ExecContext(ctx, `UPDATE cables SET cable_type = 'cat6' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	old, _ := st.GetCableInRack(ctx, rk.ID, id)
	old.Label = "Relabelled"
	if err := st.UpdateCable(ctx, old); err != nil {
		t.Fatalf("relabel an old mismatched cable: %v", err)
	}
	old.PortBID = psu3
	if err := st.UpdateCable(ctx, old); err != nil {
		t.Fatalf("move an old mismatched cable to another outlet: %v", err)
	}
	worse := old
	worse.PortBID = lan1
	if err := st.UpdateCable(ctx, worse); !errors.Is(err, ErrCableMismatch) {
		t.Fatalf("give an old cable a new problem: got %v, want ErrCableMismatch", err)
	}

	// It also survives a copy and a backup.
	bp, err := st.DuplicateRackAsBlueprint(ctx, rk.ID, "Copy")
	if err != nil {
		t.Fatalf("copy the rack: %v", err)
	}
	if cables, _ := st.ListRackCables(ctx, bp.ID); len(cables) != 1 || cables[0].CableType != "cat6" {
		t.Fatalf("copied cables = %+v, want the old one", cables)
	}
	bundle, err := st.ExportConfig(ctx, "test")
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if sum, err := openTestStore(t).ImportConfig(ctx, bundle, ImportModeReplace); err != nil || sum.Cables != 2 {
		t.Fatalf("import: %+v, %v, want 2 cables", sum, err)
	}

	// Power to Ethernet is repaired one end at a time, as patch mode does it.
	if _, err := st.write.ExecContext(ctx, `UPDATE cables SET port_a_id = ?, port_b_id = ?, cable_type = 'cat6' WHERE id = ?`, psu1, lan1, id); err != nil {
		t.Fatal(err)
	}
	mixed, _ := st.GetCableInRack(ctx, rk.ID, id)
	mixed.Label = "Relabelled"
	if err := st.UpdateCable(ctx, mixed); err != nil {
		t.Fatalf("relabel an old power to ethernet cable: %v", err)
	}
	mixed.PortBID = psu2
	if err := st.UpdateCable(ctx, mixed); err != nil {
		t.Fatalf("move its data end to an outlet: %v", err)
	}
	mixed.CableType = "power"
	if err := st.UpdateCable(ctx, mixed); err != nil {
		t.Fatalf("then set its type: %v", err)
	}
	mixed.CableType = "cat6"
	if err := st.UpdateCable(ctx, mixed); !errors.Is(err, ErrCableMismatch) {
		t.Fatalf("break the repaired cable again: got %v, want ErrCableMismatch", err)
	}

	fixed := old
	fixed.PortAID, fixed.PortBID = lan1, lan2
	if err := st.UpdateCable(ctx, fixed); err != nil {
		t.Fatalf("repair an old cable: %v", err)
	}
	if got, _ := st.GetCableInRack(ctx, rk.ID, id); got.PortAID != lan1 || got.PortBID != lan2 || got.Label != "Relabelled" {
		t.Fatalf("unexpected repaired cable: %+v", got)
	}
}

func TestPortWithCableKeepsPowerAndDataApart(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	sites, _ := st.ListSites(ctx)
	rk, err := st.CreateRack(ctx, Rack{SiteID: sites[0].ID, Name: "Media", UHeight: 12, DepthMM: 900})
	if err != nil {
		t.Fatal(err)
	}
	dev, err := st.CreateDevice(ctx, Device{RackID: rk.ID, Name: "box", Category: "server", UPosition: 1, UHeight: 1}, []TemplatePort{
		{Idx: 1, Name: "LAN 1", Kind: "rj45"},
		{Idx: 2, Name: "LAN 2", Kind: "rj45"},
		{Idx: 3, Name: "LAN 3", Kind: "rj45"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ports, _ := st.ListDevicePorts(ctx, dev.ID)
	lan1, lan2, lan3 := ports[0].ID, ports[1].ID, ports[2].ID
	id, err := st.CreateCable(ctx, Cable{RackID: rk.ID, PortAID: lan1, PortBID: lan2, CableType: "cat6"})
	if err != nil {
		t.Fatal(err)
	}
	setKind := func(port int64, kind string) error {
		return st.UpdateDevicePortSpec(ctx, rk.ID, dev.ID, port, "", kind, "", -1)
	}
	kinds := func() [3]string {
		ps, _ := st.ListDevicePorts(ctx, dev.ID)
		return [3]string{ps[0].Kind, ps[1].Kind, ps[2].Kind}
	}
	data := [3]string{"rj45", "rj45", "rj45"}

	if err := setKind(lan1, "power"); !errors.Is(err, ErrCableMismatch) {
		t.Errorf("one end to power: got %v, want ErrCableMismatch", err)
	}
	if err := setKind(lan2, "power"); !errors.Is(err, ErrCableMismatch) {
		t.Errorf("the other end to power: got %v, want ErrCableMismatch", err)
	}
	if err := st.UpdateDevicePortSpec(ctx, rk.ID, dev.ID, lan1, "Renamed", "power", "", -1); err == nil || !strings.Contains(err.Error(), "off LAN 1 before") {
		t.Errorf("rename it too: got %v, want the name it keeps", err)
	}
	// Both ends at once leaves a Cat6 cable between two power ports.
	if err := st.UpdateDevicePortsGroup(ctx, rk.ID, dev.ID, []int64{lan3, lan1, lan2}, "power", -1, ""); !errors.Is(err, ErrCableMismatch) {
		t.Errorf("a group to power: got %v, want ErrCableMismatch", err)
	}
	if got := kinds(); got != data {
		t.Errorf("a refused change was kept: %v", got)
	}

	if err := setKind(lan3, "power"); err != nil {
		t.Errorf("a port without a cable: %v", err)
	}
	if err := setKind(lan1, "sfp_plus"); err != nil {
		t.Errorf("another data connector: %v", err)
	}

	// A cable from before the check can be repaired at either port, one step at a time.
	if _, err := st.write.ExecContext(ctx, `UPDATE cables SET port_b_id = ? WHERE id = ?`, lan3, id); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateDevicePortSpec(ctx, rk.ID, dev.ID, lan3, "PSU 1", "", "", -1); err != nil {
		t.Errorf("rename the port of an old cable: %v", err)
	}
	if err := setKind(lan1, "power"); err != nil {
		t.Errorf("repair an old cable at its data end: %v", err)
	}
	if err := setKind(lan1, "rj45"); !errors.Is(err, ErrCableMismatch) {
		t.Errorf("break it again: got %v, want ErrCableMismatch", err)
	}
}
