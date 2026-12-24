package store

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A cable belongs to the interface it's plugged into, whatever else appears or disappears.
func TestCablesFollowInterfaceNames(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "ports.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	site, err := st.CreateSite(ctx, "Lab", "lab", "")
	if err != nil {
		t.Fatal(err)
	}
	rack, err := st.CreateRack(ctx, Rack{SiteID: site.ID, Name: "R", UHeight: 24})
	if err != nil {
		t.Fatal(err)
	}
	sw, err := st.CreateDevice(ctx, Device{RackID: rack.ID, Name: "sw", Category: "switch", UPosition: 20, UHeight: 1, Face: "front"},
		[]TemplatePort{{Idx: 1, Name: "P1", Kind: "rj45"}})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := st.CreateDevice(ctx, Device{RackID: rack.ID, Name: "srv", Category: "server", UPosition: 5, UHeight: 1, Face: "front"},
		[]TemplatePort{{Idx: 1, Name: "LAN 1", Kind: "rj45"}, {Idx: 2, Name: "PSU", Kind: "power"}})
	if err != nil {
		t.Fatal(err)
	}
	ports, err := st.ListDevicePorts(ctx, srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	swPorts, err := st.ListDevicePorts(ctx, sw.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateCable(ctx, Cable{RackID: rack.ID, PortAID: ports[0].ID, PortASide: "front", PortBID: swPorts[0].ID, PortBSide: "front", CableType: "cat6"}); err != nil {
		t.Fatal(err)
	}

	steps := []struct {
		name  string
		live  []string
		cable string // interface the cable must be on
		ports int
	}{
		{"first sync adopts the template port", []string{"enp3s0"}, "enp3s0", 2},
		{"a new interface sorts before it", []string{"enp2s0", "enp3s0"}, "enp3s0", 3},
		{"and another", []string{"enp1s0", "enp2s0", "enp3s0"}, "enp3s0", 4},
		{"the cabled interface disappears", []string{"enp1s0", "enp2s0"}, "enp3s0", 4},
		{"and returns", []string{"enp1s0", "enp2s0", "enp3s0"}, "enp3s0", 4},
		{"every interface is renamed", []string{"lan0", "lan1", "lan2"}, "lan2", 4},
	}
	for _, s := range steps {
		var live []LivePort
		for i, name := range s.live {
			live = append(live, LivePort{PortIdx: i + 1, Name: name, NameIsID: true, Connector: "RJ45"})
		}
		if _, err := st.SyncDeviceHardwareFromLive(ctx, srv.ID, live, nil, true); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if changed, err := st.SyncDeviceHardwareFromLive(ctx, srv.ID, live, nil, true); err != nil || changed {
			t.Fatalf("%s: syncing the same ports again changed = %v, %v", s.name, changed, err)
		}
		var cable string
		if err := st.read.QueryRowContext(ctx, `SELECT p.name FROM cables c JOIN device_ports p ON p.id = c.port_a_id`).Scan(&cable); err != nil {
			t.Fatal(err)
		}
		got, err := st.ListDevicePorts(ctx, srv.ID)
		if err != nil {
			t.Fatal(err)
		}
		if cable != s.cable || len(got) != s.ports {
			t.Fatalf("%s: cable on %s with %d ports, want %s with %d: %+v", s.name, cable, len(got), s.cable, s.ports, got)
		}
		byIdx := make(map[int]string)
		for _, p := range got {
			byIdx[p.PortIdx] = p.Name
		}
		for i, name := range s.live {
			if byIdx[i+1] != name {
				t.Fatalf("%s: port %d is %q, want %q", s.name, i+1, byIdx[i+1], name)
			}
		}
	}
}

func TestUpgradeKeepsCopyOfDatabase(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bp.db")
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + preUpgradeSuffix); !os.IsNotExist(err) {
		t.Fatalf("a new database was copied: %v", err)
	}
	// Step back to the previous schema.
	for _, q := range []string{`DROP TABLE alert_deliveries`, `ALTER TABLE alert_webhooks DROP COLUMN last_error`, `PRAGMA user_version = 13`} {
		if _, err := st.write.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.CreateSite(ctx, "Kept", "kept", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if st, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path + preUpgradeSuffix)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("copy has mode %v", info.Mode().Perm())
	}
	// Opening the copy upgrades it in turn, which proves that it was a complete database.
	old, err := Open(ctx, path+preUpgradeSuffix)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	sites, err := old.ListSites(ctx)
	if err != nil || len(sites) == 0 || sites[len(sites)-1].Name != "Kept" {
		t.Fatalf("copy has sites %+v, %v", sites, err)
	}
}

func TestSnapshotScheduleSurvivesRestarts(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(t.Context(), filepath.Join(dir, "bp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	backups := filepath.Join(dir, "backups")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Each call stands for one start of Backplane.
	run := func(want int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		st.RunSnapshotLoop(ctx, backups, time.Hour, 7, logger)
		snaps, err := ListSnapshots(backups)
		if err != nil || len(snaps) != want {
			t.Fatalf("snapshots = %d, %v; want %d", len(snaps), err, want)
		}
	}
	run(1) // none yet
	run(1) // still fresh
	snaps, err := ListSnapshots(backups)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(backups, snaps[0].Name), old, old); err != nil {
		t.Fatal(err)
	}
	run(2) // overdue
}

func TestExportNeverOpensTokenDashboards(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "bp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for _, d := range []Dashboard{
		{Name: "Open", Slug: "open", IsPublic: true, RefreshSec: 10, Columns: 12},
		{Name: "Token", Slug: "token", IsPublic: true, AccessToken: "secret-token-1", RefreshSec: 10, Columns: 12},
	} {
		if _, err := st.CreateDashboard(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	bundle, err := st.ExportConfig(ctx, "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportConfig(ctx, bundle, ImportModeReplace); err != nil {
		t.Fatal(err)
	}
	dashes, err := st.ListDashboards(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dashes {
		if want := d.Slug == "open"; d.IsPublic != want {
			t.Errorf("after a restore, %s is public = %v, want %v", d.Name, d.IsPublic, want)
		}
	}
}
