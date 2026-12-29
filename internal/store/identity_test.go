package store

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

// A cable belongs to the interface it's plugged into, whatever else appears or disappears.
func TestCablesFollowInterfaceNames(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, err := Open(ctx, migratedDB(t))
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

// undoMigration takes back what a migration did.
var undoMigration = map[int][]string{
	15: {
		`ALTER TABLE managed_hosts DROP COLUMN auto_update_since`,
		`ALTER TABLE fleet_batches DROP COLUMN scheduled`,
		`ALTER TABLE managed_host_snapshots DROP COLUMN complete_at`,
		`ALTER TABLE managed_host_snapshots DROP COLUMN tend_silent_since`,
		`ALTER TABLE managed_host_snapshots DROP COLUMN unreachable_since`,
		`ALTER TABLE managed_host_snapshots DROP COLUMN answered`,
	},
	16: {`ALTER TABLE managed_hosts DROP COLUMN host_key`},
	17: {`ALTER TABLE managed_host_snapshots DROP COLUMN arcus_bin`},
	18: {
		`UPDATE managed_host_snapshots SET tend_lock_held = 2 WHERE tend_unknown = 1`,
		`ALTER TABLE managed_host_snapshots DROP COLUMN tend_unknown`,
		`ALTER TABLE managed_host_snapshots ADD COLUMN tend_t3_restart_pending INTEGER NOT NULL DEFAULT 0`,
	},
	19: {`DROP TABLE api_tokens`},
	20: {
		`DROP INDEX idx_managed_hosts_guest`,
		`ALTER TABLE managed_hosts DROP COLUMN guest_integration_id`,
		`ALTER TABLE managed_hosts DROP COLUMN guest_vmid`,
	},
	21: {
		`ALTER TABLE managed_hosts DROP COLUMN auto_restart`,
		`ALTER TABLE managed_hosts DROP COLUMN restart_problem`,
		`ALTER TABLE managed_host_snapshots DROP COLUMN restart_due_since`,
		`ALTER TABLE alert_webhooks DROP COLUMN home_url`,
		`DROP TABLE told_decisions`,
		`ALTER TABLE alert_webhooks DROP COLUMN told_at`,
	},
}

// stepBack gives the database the schema it had at an earlier version.
func stepBack(t *testing.T, st *Store, version int) {
	t.Helper()
	var current int
	if err := st.write.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&current); err != nil {
		t.Fatal(err)
	}
	for ; current > version; current-- {
		undo, ok := undoMigration[current]
		if !ok {
			t.Fatalf("undoMigration has nothing for version %d", current)
		}
		for _, q := range append(undo, fmt.Sprintf("PRAGMA user_version = %d", current-1)) {
			if _, err := st.write.ExecContext(t.Context(), q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
}

func TestUpgradeKeepsCopyOfDatabase(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bp.db")
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + preUpgradeSuffix); !os.IsNotExist(err) {
		t.Fatalf("a new database was copied: %v", err)
	}
	stepBack(t, st, 14)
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
	t.Parallel()
	// Time only passes while everything waits, so a slow machine can't cut a snapshot short.
	synctest.Test(t, func(t *testing.T) {
		st, err := Open(t.Context(), migratedDB(t))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		backups := filepath.Join(t.TempDir(), "backups")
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
		// Files are dated by the real clock.
		setAge := func(age time.Duration) {
			t.Helper()
			snaps, err := ListSnapshots(backups)
			if err != nil {
				t.Fatal(err)
			}
			at := time.Now().Add(-age)
			if err := os.Chtimes(filepath.Join(backups, snaps[0].Name), at, at); err != nil {
				t.Fatal(err)
			}
		}
		run(1) // none yet
		setAge(time.Minute)
		run(1) // still fresh
		setAge(2 * time.Hour)
		run(2) // overdue
	})
}

func TestExportNeverOpensTokenDashboards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, err := Open(ctx, migratedDB(t))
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

// Merging a backup into the database it came from makes copies of its racks. Only one device
// may stay linked to a live device, while a full restore keeps the links as they were.
func TestMergeImportKeepsOneLiveLink(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, err := Open(ctx, migratedDB(t))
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
	it, err := st.CreateIntegration(ctx, Integration{SiteID: site.ID, Kind: "proxmox", Name: "pve", BaseURL: "https://pve.lan:8006", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDevice(ctx, Device{RackID: rack.ID, Name: "srv", Category: "server", UPosition: 5, UHeight: 1, Face: "front",
		IntegrationID: &it.ID, ExternalID: "node-1"}, nil); err != nil {
		t.Fatal(err)
	}
	bundle, err := st.ExportConfig(ctx, "x")
	if err != nil {
		t.Fatal(err)
	}
	links := func() (devices, linked int) {
		t.Helper()
		if err := st.read.QueryRowContext(ctx,
			`SELECT COUNT(*), COALESCE(SUM(integration_id IS NOT NULL AND external_id = 'node-1'), 0) FROM devices`,
		).Scan(&devices, &linked); err != nil {
			t.Fatal(err)
		}
		return devices, linked
	}

	sum, err := st.ImportConfig(ctx, bundle, ImportModeMerge)
	if err != nil {
		t.Fatal(err)
	}
	if d, l := links(); d != 2 || l != 1 || sum.UnlinkedDevices != 1 {
		t.Errorf("merge: %d devices, %d linked, %d reported unlinked; want 2, 1, 1", d, l, sum.UnlinkedDevices)
	}
	if sum, err = st.ImportConfig(ctx, bundle, ImportModeReplace); err != nil {
		t.Fatal(err)
	}
	if d, l := links(); d != 1 || l != 1 || sum.UnlinkedDevices != 0 {
		t.Errorf("replace: %d devices, %d linked, %d reported unlinked; want 1, 1, 0", d, l, sum.UnlinkedDevices)
	}
}

// Locking the screen doesn't stop an update batch, but revoking its session does.
func TestRevokingSessionCancelsItsQueuedJobs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, err := Open(ctx, migratedDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	u, err := st.CreateInitialUser(ctx, "admin", "password-123")
	if err != nil {
		t.Fatal(err)
	}
	host, err := st.CreateManagedHost(ctx, ManagedHost{Name: "app-01", Address: "app-01.lan", SSHUser: "ops", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	session := func() (raw, hash string) {
		t.Helper()
		raw, err := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		return raw, hashToken(raw)
	}
	job := func(hash, status string) int64 {
		t.Helper()
		j, err := st.CreateFleetJob(ctx, FleetJob{HostID: host.ID, Kind: "tend_run", Actor: "admin", Status: status, SessionTokenHash: hash, BatchID: "upd-1"})
		if err != nil {
			t.Fatal(err)
		}
		return j.ID
	}
	want := func(id int64, status string) {
		t.Helper()
		if j, err := st.GetFleetJob(ctx, id); err != nil || j.Status != status {
			t.Errorf("job %d is %q (%v), want %q", id, j.Status, err, status)
		}
	}

	mine, mineHash := session()
	_, lost := session()
	_, other := session()
	running, queued, otherQueued, mineQueued := job(lost, "running"), job(lost, "queued"), job(other, "queued"), job(mineHash, "queued")

	if ok, err := st.RevokeUserSession(ctx, u.ID, lost); err != nil || !ok {
		t.Fatalf("revoke: %v, %v", ok, err)
	}
	want(running, "running")
	want(queued, "cancelled")
	want(otherQueued, "queued")

	if n, err := st.RevokeOtherSessions(ctx, u.ID, mine); err != nil || n != 1 {
		t.Fatalf("revoke others: %d, %v", n, err)
	}
	want(otherQueued, "cancelled")
	want(mineQueued, "queued")
}
