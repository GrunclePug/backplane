package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestVacuumIntoAndSnapshots(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.db")
	backupDir := filepath.Join(dir, "backups")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open live store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed builtins: %v", err)
	}
	if err := st.SeedDemoData(ctx); err != nil {
		t.Fatalf("seed demo: %v", err)
	}
	if _, err := st.CreateInitialUser(ctx, "admin", "password123"); err != nil {
		t.Fatalf("create user: %v", err)
	}

	// Create 3 snapshots with keep=2; oldest should be pruned automatically.
	var last SnapshotInfo
	for range 3 {
		info, err := st.CreateSnapshot(ctx, backupDir, 2)
		if err != nil {
			t.Fatalf("create snapshot: %v", err)
		}
		if info.SizeBytes <= 0 {
			t.Fatalf("expected non-empty snapshot, got %d bytes", info.SizeBytes)
		}
		last = info
	}

	snaps, err := ListSnapshots(backupDir)
	if err != nil {
		t.Fatalf("list snapshots: %v", err)
	}
	if len(snaps) != 2 {
		t.Fatalf("expected retention keep=2 snapshots, got %d", len(snaps))
	}

	// Open the snapshot independently as a standalone SQLite database and verify contents + integrity.
	snapPath, err := ResolveSnapshotPath(backupDir, last.Name)
	if err != nil {
		t.Fatalf("resolve snapshot path: %v", err)
	}
	snapStore, err := Open(ctx, snapPath)
	if err != nil {
		t.Fatalf("open snapshot db: %v", err)
	}
	defer func() { _ = snapStore.Close() }()

	var integrity string
	if err := snapStore.read.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil {
		t.Fatalf("integrity check: %v", err)
	}
	if integrity != "ok" {
		t.Fatalf("expected integrity_check=ok, got %q", integrity)
	}
	users, err := snapStore.UserCount(ctx)
	if err != nil || users != 1 {
		t.Fatalf("expected 1 user in snapshot, got %d (err=%v)", users, err)
	}
	racks, err := snapStore.ListRacks(ctx)
	if err != nil || len(racks) != 1 {
		t.Fatalf("expected 1 rack in snapshot, got %d (err=%v)", len(racks), err)
	}

	// Path traversal and invalid snapshot names must be rejected.
	for _, bad := range []string{"../live.db", "sub/backplane-snapshot-1.db", "other.db", "", "backplane-snapshot-missing.db"} {
		if _, err := ResolveSnapshotPath(backupDir, bad); err == nil {
			t.Fatalf("expected ResolveSnapshotPath(%q) to fail", bad)
		}
	}

	// Symlinks inside backupDir must be rejected even with a valid filename.
	linkPath := filepath.Join(backupDir, "backplane-snapshot-symlink.db")
	if err := os.Symlink(dbPath, linkPath); err == nil {
		if _, err := ResolveSnapshotPath(backupDir, "backplane-snapshot-symlink.db"); err == nil {
			t.Fatal("expected symlink snapshot to be rejected")
		}
	}

	if err := DeleteSnapshot(backupDir, last.Name); err != nil {
		t.Fatalf("delete snapshot: %v", err)
	}
	remaining, err := ListSnapshots(backupDir)
	if err != nil {
		t.Fatalf("list after delete: %v", err)
	}
	if len(remaining) != 1 {
		t.Fatalf("expected 1 snapshot after delete, got %d", len(remaining))
	}
}

func TestExportImportConfigRoundTripAndSecretRedaction(t *testing.T) {
	ctx := context.Background()
	src, err := Open(ctx, filepath.Join(t.TempDir(), "src.db"))
	if err != nil {
		t.Fatalf("open src: %v", err)
	}
	defer func() { _ = src.Close() }()

	if err := src.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed builtins: %v", err)
	}
	if err := src.SeedDemoData(ctx); err != nil {
		t.Fatalf("seed demo: %v", err)
	}
	if _, err := src.CreateInitialUser(ctx, "srcadmin", "srcpassword123"); err != nil {
		t.Fatalf("create user: %v", err)
	}

	sites, _ := src.ListSites(ctx)
	// Add an integration with secrets that must NEVER appear in the JSON export.
	unifiInt, err := src.CreateIntegration(ctx, Integration{
		SiteID:          sites[0].ID,
		Name:            "Lab UniFi",
		Kind:            "unifi",
		BaseURL:         "https://unifi.example.invalid",
		SiteRef:         "default",
		APIKey:          "SUPER_SECRET_UNIFI_KEY_999",
		LocalUsername:   "localadmin",
		LocalPassword:   "SUPER_SECRET_LOCAL_PASS_888",
		InsecureTLS:     true,
		Enabled:         true,
		PollIntervalSec: 20,
	})
	if err != nil {
		t.Fatalf("create unifi integration: %v", err)
	}

	// Add a custom template and a webhook with secret token.
	if _, err := src.CreateDeviceTemplate(ctx, DeviceTemplate{
		Manufacturer: "CustomLab",
		Model:        "Shelf-2U",
		Category:     "shelf",
		UHeight:      2,
		DepthMM:      450,
		WeightKG:     3.2,
		WattageW:     0,
		FaceStyle:    "shelf",
		Ports:        []TemplatePort{{Idx: 1, Name: "Eth 1", Kind: "rj45"}},
	}); err != nil {
		t.Fatalf("create custom template: %v", err)
	}
	if err := src.CreateAlertWebhook(ctx, "Discord", "discord", "https://discord.example.invalid/api/webhooks/123/SECRET_WEBHOOK_TOKEN"); err != nil {
		t.Fatalf("create webhook: %v", err)
	}

	// Set a secret dashboard access_token to verify it is stripped from JSON export.
	dashes, _ := src.ListDashboards(ctx)
	dashes[0].AccessToken = "SECRET_KIOSK_TOKEN_777"
	if err := src.UpdateDashboard(ctx, dashes[0]); err != nil {
		t.Fatalf("update dashboard token: %v", err)
	}
	// Inject a quick_links widget with a javascript: URL to confirm import sanitization.
	if _, err := src.CreateDashboardWidget(ctx, DashboardWidget{
		DashboardID: dashes[0].ID,
		Title:       "Links",
		Kind:        "quick_links",
		ColSpan:     4,
		RowSpan:     2,
		ConfigJSON:  `{"links":[{"label":"Safe","url":"https://example.invalid"},{"label":"Bad","url":"javascript:alert(1)"}]}`,
	}); err != nil {
		t.Fatalf("create quick_links widget: %v", err)
	}

	// Add a rack shelf with a hosted modem inside the seeded rack to verify container export/import round-trip.
	srcRacks, _ := src.ListRacks(ctx)
	shelfPos, err := src.FindFreeSlot(ctx, srcRacks[0].ID, 2, "front")
	if err != nil {
		t.Fatalf("find slot for backup shelf: %v", err)
	}
	bkShelf, err := src.CreateDevice(ctx, Device{
		RackID: srcRacks[0].ID, Name: "Backup Shelf", Category: "shelf", FaceStyle: "shelf",
		UPosition: shelfPos, UHeight: 2, Face: "front",
	}, nil)
	if err != nil {
		t.Fatalf("create backup shelf: %v", err)
	}
	if _, err := src.CreateDevice(ctx, Device{
		RackID: srcRacks[0].ID, ParentDeviceID: &bkShelf.ID, Name: "Hosted Modem",
		Model: "Cable Modem", Category: "gateway", FaceStyle: "server_dark",
	}, []TemplatePort{{Idx: 1, Name: "LAN", Kind: "rj45", Face: "rear", SpeedMbps: 2500}}); err != nil {
		t.Fatalf("create hosted modem for backup: %v", err)
	}

	// Verify passthrough patch panel with BOTH front and rear cables on K01 survives backup export/import.
	srcDevs, _ := src.ListRackDevices(ctx, srcRacks[0].ID)
	var srcPP, srcModem Device
	for _, d := range srcDevs {
		if d.Category == "patch_panel" {
			srcPP = d
		}
		if d.Name == "Hosted Modem" {
			srcModem = d
		}
	}
	if srcPP.ID > 0 && srcModem.ID > 0 {
		ppPorts, _ := src.ListDevicePorts(ctx, srcPP.ID)
		mPorts, _ := src.ListDevicePorts(ctx, srcModem.ID)
		if len(ppPorts) > 0 && len(mPorts) > 0 {
			if _, err := src.CreateCable(ctx, Cable{
				RackID: srcRacks[0].ID, PortAID: ppPorts[0].ID, PortASide: "rear",
				PortBID: mPorts[0].ID, PortBSide: "rear", CableType: "cat6", Color: "#f59e0b",
			}); err != nil {
				t.Fatalf("create rear cable to hosted modem for backup: %v", err)
			}
		}
		if _, err := src.CreateDeviceDrive(ctx, srcRacks[0].ID, srcModem.ID, DeviceDrive{
			Name: "nvme0n1", DriveType: "nvme", Model: "WD SN810", Interface: "NVMe", SizeBytes: 512_000_000_000, Source: "auto",
		}); err != nil {
			t.Fatalf("create drive for backup roundtrip: %v", err)
		}
	}

	bundle, err := src.ExportConfig(ctx, "0.7.0")
	if err != nil {
		t.Fatalf("export config: %v", err)
	}
	if bundle.FormatVersion != ConfigBundleVersion || !bundle.SecretsRedacted {
		t.Fatalf("unexpected bundle header: version=%d redacted=%v", bundle.FormatVersion, bundle.SecretsRedacted)
	}

	rawJSON, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		t.Fatalf("marshal bundle: %v", err)
	}
	jsonText := string(rawJSON)
	for _, secret := range []string{"SUPER_SECRET_UNIFI_KEY_999", "SUPER_SECRET_LOCAL_PASS_888", "SECRET_WEBHOOK_TOKEN", "SECRET_KIOSK_TOKEN_777", "srcpassword123"} {
		if strings.Contains(jsonText, secret) {
			t.Fatalf("JSON export leaked secret %q", secret)
		}
	}

	// Decode back from JSON to simulate real file upload.
	var decoded ConfigBundle
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("unmarshal exported bundle: %v", err)
	}

	// Import into a brand-new database with an existing user + webhook and dummy prior rack to shift IDs!
	dst, err := Open(ctx, filepath.Join(t.TempDir(), "dst.db"))
	if err != nil {
		t.Fatalf("open dst: %v", err)
	}
	defer func() { _ = dst.Close() }()

	if err := dst.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed dst builtins: %v", err)
	}
	if _, err := dst.CreateInitialUser(ctx, "dstadmin", "dstpassword123"); err != nil {
		t.Fatalf("create dst user: %v", err)
	}
	if err := dst.CreateAlertWebhook(ctx, "ExistingHook", "generic", "https://hooks.example.invalid/keep"); err != nil {
		t.Fatalf("create dst webhook: %v", err)
	}
	// Create and delete a dummy site/rack so autoincrement IDs in dst differ from src!
	tmpSite, _ := dst.CreateSite(ctx, "Temp", "temp", "")
	tmpRack, _ := dst.CreateRack(ctx, Rack{SiteID: tmpSite.ID, Name: "Old Rack", UHeight: 12})
	_ = dst.DeleteRack(ctx, tmpRack.ID)

	summary, err := dst.ImportConfig(ctx, decoded, ImportModeReplace)
	if err != nil {
		t.Fatalf("replace import failed: %v", err)
	}
	if summary.Racks != 1 || summary.Devices == 0 || summary.Cables == 0 || summary.Templates != 1 {
		t.Fatalf("unexpected import summary: %+v", summary)
	}
	if summary.RedactedIntegrations != 1 {
		t.Fatalf("expected 1 redacted non-demo integration, got %d", summary.RedactedIntegrations)
	}

	// Verify users and webhooks were preserved across replace import.
	if uCnt, _ := dst.UserCount(ctx); uCnt != 1 {
		t.Fatalf("expected dst user preserved, got %d", uCnt)
	}
	hooks, _ := dst.ListAlertWebhooks(ctx)
	if len(hooks) != 1 || hooks[0].Name != "ExistingHook" {
		t.Fatalf("expected dst webhook preserved, got %+v", hooks)
	}

	// Verify non-demo integration was imported disabled with empty credentials.
	dstInts, _ := dst.ListIntegrations(ctx)
	foundUnifi := false
	for _, it := range dstInts {
		if it.Name == unifiInt.Name {
			foundUnifi = true
			if it.Enabled || it.APIKey != "" || it.LocalPassword != "" {
				t.Fatalf("expected imported unifi integration disabled with empty secrets, got enabled=%v key=%q", it.Enabled, it.APIKey)
			}
		}
	}
	if !foundUnifi {
		t.Fatal("imported unifi integration not found")
	}

	// Verify dashboard widget rack_id was remapped to dst's new rack ID (not src's old ID!) and javascript: link sanitized.
	dstRacks, _ := dst.ListRacks(ctx)
	if len(dstRacks) != 1 {
		t.Fatalf("expected 1 rack in dst, got %d", len(dstRacks))
	}
	// Verify hosted child device reattached cleanly to its imported parent shelf.
	dstDevs, _ := dst.ListRackDevices(ctx, dstRacks[0].ID)
	var importedShelfID int64
	var importedModem *Device
	for i := range dstDevs {
		if dstDevs[i].Name == "Backup Shelf" {
			importedShelfID = dstDevs[i].ID
		}
		if dstDevs[i].Name == "Hosted Modem" {
			importedModem = &dstDevs[i]
		}
	}
	if importedShelfID == 0 || importedModem == nil || !importedModem.IsHosted() || *importedModem.ParentDeviceID != importedShelfID {
		t.Fatalf("expected Hosted Modem attached to imported Backup Shelf (%d), got %+v", importedShelfID, importedModem)
	}
	impModemPorts, _ := dst.ListDevicePorts(ctx, importedModem.ID)
	if len(impModemPorts) != 1 || impModemPorts[0].Face != "rear" || impModemPorts[0].SpeedMbps != 2500 {
		t.Fatalf("expected imported Hosted Modem port face=rear speed=2500, got %+v", impModemPorts)
	}
	impModemDrives, _ := dst.ListDeviceDrives(ctx, importedModem.ID)
	if len(impModemDrives) != 1 || impModemDrives[0].DriveType != "nvme" || impModemDrives[0].SizeBytes != 512_000_000_000 {
		t.Fatalf("expected imported Hosted Modem NVMe drive preserved, got %+v", impModemDrives)
	}
	dstDashes, _ := dst.ListDashboards(ctx)
	if len(dstDashes) != 1 {
		t.Fatalf("expected 1 dashboard in dst, got %d", len(dstDashes))
	}
	widgets, _ := dst.ListDashboardWidgets(ctx, dstDashes[0].ID)
	sawRemappedRack := false
	sawSanitizedLink := false
	for _, w := range widgets {
		if w.Kind == "rack_elevation" {
			var cfg map[string]any
			_ = json.Unmarshal([]byte(w.ConfigJSON), &cfg)
			if rid, ok := jsonInt64(cfg["rack_id"]); ok && rid == dstRacks[0].ID {
				sawRemappedRack = true
			}
		}
		if w.Kind == "quick_links" {
			if strings.Contains(w.ConfigJSON, "javascript:") {
				t.Fatalf("expected javascript: href sanitized on import, got %s", w.ConfigJSON)
			}
			sawSanitizedLink = true
		}
	}
	if !sawRemappedRack {
		t.Fatalf("expected rack_elevation widget rack_id remapped to %d", dstRacks[0].ID)
	}
	if !sawSanitizedLink {
		t.Fatal("expected quick_links widget present and sanitized")
	}

	// Merge mode should add a second copy of the rack without clobbering existing racks or integrations.
	mergeSum, err := dst.ImportConfig(ctx, decoded, ImportModeMerge)
	if err != nil {
		t.Fatalf("merge import failed: %v", err)
	}
	if mergeSum.Racks != 1 {
		t.Fatalf("expected merge to add 1 rack, got %+v", mergeSum)
	}
	racksAfterMerge, _ := dst.ListRacks(ctx)
	if len(racksAfterMerge) != 2 {
		t.Fatalf("expected 2 racks after merge, got %d", len(racksAfterMerge))
	}
}

func TestExportLeavesSecretsInAddressesOut(t *testing.T) {
	ctx := t.Context()
	open := func() *Store {
		st, err := Open(ctx, filepath.Join(t.TempDir(), "test.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st
	}
	src := open()
	site, err := src.CreateSite(ctx, "Lab", "lab", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.CreateIntegration(ctx, Integration{SiteID: site.ID, Name: "nas", Kind: "prometheus", BaseURL: "http://user:s3cret@192.0.2.1:9100/metrics?key=s3cret"}); err != nil {
		t.Fatal(err)
	}
	rack, err := src.CreateRack(ctx, Rack{SiteID: site.ID, Name: "Rack", UHeight: 12})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.CreateDevice(ctx, Device{RackID: rack.ID, Name: "nas", UPosition: 1, UHeight: 1, Face: "front", MgmtURL: "https://user:s3cret@192.0.2.1/?view=disks#pool"}, nil); err != nil {
		t.Fatal(err)
	}
	dash, err := src.CreateDashboard(ctx, Dashboard{Name: "Lab"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.CreateDashboardWidget(ctx, DashboardWidget{
		DashboardID: dash.ID, Title: "Links", Kind: "quick_links", ColSpan: 4, RowSpan: 2,
		ConfigJSON: `{"links":[{"label":"nas","url":"http://user:s3cret@192.0.2.1/?view=disks"}]}`,
	}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []Probe{
		{Name: "plain", Kind: "http", Target: "192.0.2.1:8080/health"},
		{Name: "port", Kind: "tcp", Target: "192.0.2.1:22"},
		{Name: "secret", Kind: "http", Target: "http://user:s3cret@192.0.2.1/health?key=s3cret"},
		{Name: "secret", Kind: "http", Target: "http://user:s3cret@192.0.2.1/health?key=other"},
		{Name: "unclear", Kind: "http", Target: "http://user:s3/cret@192.0.2.1/"},
	} {
		p.Enabled = true
		if _, err := src.CreateProbe(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	bundle, err := src.ExportConfig(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "s3") {
		t.Errorf("the setup file holds a part of a password or key: %s", raw)
	}
	if got := bundle.Integrations[0].BaseURL; got != "http://192.0.2.1:9100/metrics" {
		t.Errorf("integration address = %q", got)
	}
	if got := bundle.Racks[0].Devices[0].MgmtURL; got != "https://192.0.2.1/?view=disks#pool" {
		t.Errorf("device link = %q", got)
	}
	if got := string(bundle.Dashboards[0].Widgets[0].Config); !strings.Contains(got, "http://192.0.2.1/?view=disks") {
		t.Errorf("dashboard links = %s", got)
	}
	if err := ValidateConfigBundle(bundle); err != nil {
		t.Fatalf("the setup file can't be read back: %v", err)
	}

	// Where the monitors are already, merging adds none, although the file has other addresses.
	if sum, err := src.ImportConfig(ctx, bundle, ImportModeMerge); err != nil || sum.Probes != 0 {
		t.Errorf("merge into the source added %d monitors, %v; want none", sum.Probes, err)
	}

	dst := open()
	sum, err := dst.ImportConfig(ctx, bundle, ImportModeMerge)
	if err != nil || sum.Probes != 5 || sum.RedactedProbes != 3 {
		t.Fatalf("import = %+v, %v; want 5 monitors, 3 of them incomplete", sum, err)
	}
	if sum, err := dst.ImportConfig(ctx, bundle, ImportModeMerge); err != nil || sum.Probes != 0 {
		t.Errorf("the second merge added %d monitors, %v; want none", sum.Probes, err)
	}
	probes, err := dst.ListProbes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// With one of the two that look alike in the file gone, merging brings that one back.
	i := slices.IndexFunc(probes, func(p Probe) bool { return p.Name == "secret" })
	if err := dst.DeleteProbe(ctx, probes[i].ID); err != nil {
		t.Fatal(err)
	}
	if sum, err := dst.ImportConfig(ctx, bundle, ImportModeMerge); err != nil || sum.Probes != 1 {
		t.Errorf("the third merge added %d monitors, %v; want 1", sum.Probes, err)
	}
	if probes, err = dst.ListProbes(ctx); err != nil || len(probes) != 5 {
		t.Fatalf("monitors = %v, %v; want 5", probes, err)
	}
	want := map[string]Probe{
		"plain":   {Target: "192.0.2.1:8080/health", Enabled: true},
		"port":    {Target: "192.0.2.1:22", Enabled: true},
		"secret":  {Target: "http://192.0.2.1/health"},
		"unclear": {Target: "unclear"},
	}
	for _, p := range probes {
		if w := want[p.Name]; p.Target != w.Target || p.Enabled != w.Enabled || (p.LastError == "") != w.Enabled {
			t.Errorf("%s came back as %q, on %v, note %q", p.Name, p.Target, p.Enabled, p.LastError)
		}
	}
}

func TestValidateConfigBundleRejectsInvalidBundles(t *testing.T) {
	cases := []struct {
		name   string
		bundle ConfigBundle
	}{
		{
			name:   "wrong format version",
			bundle: ConfigBundle{FormatVersion: 99},
		},
		{
			name: "device U collision",
			bundle: ConfigBundle{
				FormatVersion: 1,
				Sites:         []BackupSite{{Name: "Lab", Slug: "lab"}},
				Racks: []BackupRack{{
					Ref:      "r1",
					SiteSlug: "lab",
					Name:     "R1",
					UHeight:  12,
					Devices: []BackupDevice{
						{Ref: "d1", Name: "A", UPosition: 2, UHeight: 2, Face: "front"},
						{Ref: "d2", Name: "B", UPosition: 3, UHeight: 1, Face: "full"},
					},
				}},
			},
		},
		{
			name: "double cable on same port",
			bundle: ConfigBundle{
				FormatVersion: 1,
				Sites:         []BackupSite{{Name: "Lab", Slug: "lab"}},
				Racks: []BackupRack{{
					Ref:      "r1",
					SiteSlug: "lab",
					Name:     "R1",
					UHeight:  12,
					Devices: []BackupDevice{
						{Ref: "d1", Name: "SW", UPosition: 1, UHeight: 1, Face: "front", Ports: []BackupPort{{PortIdx: 1, Name: "P1", Kind: "rj45"}, {PortIdx: 2, Name: "P2", Kind: "rj45"}}},
						{Ref: "d2", Name: "SRV", UPosition: 2, UHeight: 1, Face: "front", Ports: []BackupPort{{PortIdx: 1, Name: "NIC1", Kind: "rj45"}}},
					},
					Cables: []BackupCable{
						{DeviceARef: "d1", PortAIdx: 1, DeviceBRef: "d2", PortBIdx: 1},
						{DeviceARef: "d1", PortAIdx: 2, DeviceBRef: "d2", PortBIdx: 1},
					},
				}},
			},
		},
		{
			name: "ip outside network cidr",
			bundle: ConfigBundle{
				FormatVersion: 1,
				Sites:         []BackupSite{{Name: "Lab", Slug: "lab"}},
				Networks: []BackupNetwork{{
					SiteSlug: "lab",
					Name:     "Mgmt",
					CIDR:     "192.0.2.0/24",
					Allocations: []BackupAllocation{
						{IP: "198.51.100.5", Status: "static"},
					},
				}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateConfigBundle(tc.bundle); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestBackupRoundTripsBlueprintRackMode(t *testing.T) {
	ctx := context.Background()
	src, err := Open(ctx, filepath.Join(t.TempDir(), "bp-src.db"))
	if err != nil {
		t.Fatalf("open src: %v", err)
	}
	defer func() { _ = src.Close() }()
	if err := src.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed builtins: %v", err)
	}

	sites, _ := src.ListSites(ctx)
	if _, err := src.CreateRack(ctx, Rack{SiteID: sites[0].ID, Name: "Prod Rack", UHeight: 24, Mode: "live"}); err != nil {
		t.Fatalf("create live rack: %v", err)
	}
	if _, err := src.CreateRack(ctx, Rack{SiteID: sites[0].ID, Name: "Goal Rack", UHeight: 27, Mode: "blueprint"}); err != nil {
		t.Fatalf("create blueprint rack: %v", err)
	}

	bundle, err := src.ExportConfig(ctx, "0.11.0")
	if err != nil {
		t.Fatalf("export config: %v", err)
	}
	raw, err := json.Marshal(bundle)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded ConfigBundle
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	dst, err := Open(ctx, filepath.Join(t.TempDir(), "bp-dst.db"))
	if err != nil {
		t.Fatalf("open dst: %v", err)
	}
	defer func() { _ = dst.Close() }()
	if err := dst.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed dst builtins: %v", err)
	}
	if _, err := dst.ImportConfig(ctx, decoded, ImportModeReplace); err != nil {
		t.Fatalf("import config: %v", err)
	}

	racks, err := dst.ListRacks(ctx)
	if err != nil || len(racks) != 2 {
		t.Fatalf("expected 2 racks after import, got %d err=%v", len(racks), err)
	}
	modes := map[string]string{}
	for _, r := range racks {
		modes[r.Name] = r.Mode
	}
	if modes["Prod Rack"] != "live" || modes["Goal Rack"] != "blueprint" {
		t.Fatalf("expected Prod Rack=live and Goal Rack=blueprint after round-trip, got %+v", modes)
	}
}

func TestMissingProbes(t *testing.T) {
	const short = "http://192.0.2.1/health"
	shortened := BackupProbe{Name: "API", Kind: "http", Target: short, TargetRedacted: true}
	plain := BackupProbe{Name: "API", Kind: "http", Target: short}
	probe := func(target string) Probe { return Probe{Name: "API", Kind: "http", Target: target} }
	for name, tc := range map[string]struct {
		file    []BackupProbe
		present []Probe
		want    int
	}{
		"new setup":                    {[]BackupProbe{shortened, shortened, plain}, nil, 3},
		"own setup":                    {[]BackupProbe{shortened, shortened, plain}, []Probe{probe(short + "?key=a"), probe(short + "?key=b"), probe(short)}, 0},
		"own setup, plain one first":   {[]BackupProbe{shortened, plain}, []Probe{probe(short), probe(short + "?key=a")}, 0},
		"imported before":              {[]BackupProbe{shortened, plain}, []Probe{probe(short), probe(short)}, 0},
		"only the plain one is there":  {[]BackupProbe{shortened, plain}, []Probe{probe(short)}, 1},
		"one of two alike is there":    {[]BackupProbe{shortened, shortened}, []Probe{probe(short + "?key=a")}, 1},
		"another name isn't a match":   {[]BackupProbe{plain}, []Probe{{Name: "Web", Kind: "http", Target: short}}, 1},
		"another query isn't the same": {[]BackupProbe{plain}, []Probe{probe(short + "?key=a")}, 1},
	} {
		if got := missingProbes(tc.file, tc.present); len(got) != tc.want {
			t.Errorf("%s: %d missing, want %d", name, len(got), tc.want)
		}
	}
}
