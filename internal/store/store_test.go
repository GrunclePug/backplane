package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SeedBuiltins(context.Background()); err != nil {
		t.Fatalf("seed builtins: %v", err)
	}
	return st
}

func TestPasswordSessionsAndInitialSetupRace(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	u, err := st.CreateInitialUser(ctx, "admin", "super-secret-pass")
	if err != nil {
		t.Fatalf("create initial user: %v", err)
	}
	// Second concurrent setup must fail with ErrSetupComplete.
	if _, err := st.CreateInitialUser(ctx, "attacker", "another-pass"); !errors.Is(err, ErrSetupComplete) {
		t.Fatalf("expected ErrSetupComplete, got %v", err)
	}

	if _, err := st.AuthenticateUser(ctx, "admin", "wrong-pass"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials, got %v", err)
	}
	if _, err := st.AuthenticateUser(ctx, "nonexistent", "wrong-pass"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials for unknown user, got %v", err)
	}
	authed, err := st.AuthenticateUser(ctx, "admin", "super-secret-pass")
	if err != nil || authed.ID != u.ID {
		t.Fatalf("authenticate failed: %v", err)
	}

	tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test-agent", "127.0.0.1")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	sess, err := st.GetSession(ctx, tok)
	if err != nil || sess.Username != "admin" {
		t.Fatalf("get session: %+v, err=%v", sess, err)
	}

	// ChangePassword requires correct current password and revokes old sessions.
	if err := st.ChangePassword(ctx, u.ID, "wrong-current", "brand-new-secret"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials on wrong current password, got %v", err)
	}
	if err := st.ChangePassword(ctx, u.ID, "super-secret-pass", "brand-new-secret"); err != nil {
		t.Fatalf("change password: %v", err)
	}
	if _, err := st.GetSession(ctx, tok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected session revoked after password change, got %v", err)
	}
	if _, err := st.AuthenticateUser(ctx, "admin", "brand-new-secret"); err != nil {
		t.Fatalf("authenticate new password: %v", err)
	}
}

func TestRackCollisionsShrinkAndOneCablePerPort(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	sites, _ := st.ListSites(ctx)
	rk, err := st.CreateRack(ctx, Rack{SiteID: sites[0].ID, Name: "Rack A", UHeight: 12})
	if err != nil {
		t.Fatalf("create rack: %v", err)
	}

	// Mount a 2U full-depth server at U5-U6 and a 1U switch at U10.
	d1, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "srv-1", UPosition: 5, UHeight: 2, Face: "full",
	}, []TemplatePort{{Idx: 1, Name: "NIC 1", Kind: "rj45"}, {Idx: 2, Name: "NIC 2", Kind: "rj45"}})
	if err != nil {
		t.Fatalf("mount d1: %v", err)
	}
	d2, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "sw-1", UPosition: 10, UHeight: 1, Face: "front",
	}, []TemplatePort{{Idx: 1, Name: "Port 1", Kind: "rj45"}, {Idx: 2, Name: "Port 2", Kind: "rj45"}})
	if err != nil {
		t.Fatalf("mount d2: %v", err)
	}

	// Shrinking rack below U10 must fail.
	rkTooShort := rk
	rkTooShort.UHeight = 8
	if err := st.UpdateRack(ctx, rkTooShort); err == nil {
		t.Fatal("expected error shrinking rack below mounted device at U10")
	}

	// Moving full-depth device preserves full face when requested face is "front".
	if err := st.MoveDeviceInRack(ctx, rk.ID, d1.ID, 6, "front"); err != nil {
		t.Fatalf("move d1 1U up (overlapping its own U6 slot): %v", err)
	}
	moved, _ := st.GetDevice(ctx, d1.ID)
	if moved.UPosition != 6 || moved.Face != "full" {
		t.Fatalf("expected U6 and face=full preserved, got U%d face=%s", moved.UPosition, moved.Face)
	}

	// 1-cable-per-port enforcement + hex color sanitization.
	p1, _ := st.ListDevicePorts(ctx, d1.ID)
	p2, _ := st.ListDevicePorts(ctx, d2.ID)
	c1ID, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: p1[0].ID, PortBID: p2[0].ID, Color: "not-a-color", Label: "link1",
	})
	if err != nil || c1ID <= 0 {
		t.Fatalf("create first cable: id=%d err=%v", c1ID, err)
	}
	cables, _ := st.ListRackCables(ctx, rk.ID)
	if len(cables) != 1 || cables[0].Color != "#2f7cf6" {
		t.Fatalf("expected invalid color sanitized to #2f7cf6, got %+v", cables)
	}
	if _, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: p1[0].ID, PortBID: p2[1].ID,
	}); !errors.Is(err, ErrPortOccupied) {
		t.Fatalf("expected ErrPortOccupied on second cable on same port, got %v", err)
	}

	// Rack summary distinguishes unknown PoE watts vs known PoE watts.
	sumUnknown := SummarizeRack(rk, []Device{d1, d2}, cables, map[int64]LiveDevice{
		d2.ID: {State: "online", PoETotalW: 0, PoEWattsKnown: false},
	})
	if sumUnknown.PoEWattsKnown {
		t.Fatal("expected PoEWattsKnown=false when no device reports known PoE watts")
	}
	sumKnown := SummarizeRack(rk, []Device{d1, d2}, cables, map[int64]LiveDevice{
		d2.ID: {State: "online", PoETotalW: 14.5, PoEWattsKnown: true, Stale: true},
	})
	if !sumKnown.PoEWattsKnown || sumKnown.LivePoEWatts != 14.5 || sumKnown.StaleCount != 1 {
		t.Fatalf("unexpected summary: %+v", sumKnown)
	}
}

func TestIPAMSiteScopedSortingNextFreeAndConflicts(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	sites, _ := st.ListSites(ctx)
	siteA := sites[0]
	siteB, err := st.CreateSite(ctx, "Remote Branch", "remote", "")
	if err != nil {
		t.Fatalf("create site B: %v", err)
	}

	netA, err := st.CreateNetwork(ctx, Network{
		SiteID: siteA.ID, Name: "Site A LAN", CIDR: "192.0.2.0/24", VLANID: 10, Gateway: "192.0.2.1",
	})
	if err != nil {
		t.Fatalf("create net A: %v", err)
	}
	netB, err := st.CreateNetwork(ctx, Network{
		SiteID: siteB.ID, Name: "Site B LAN", CIDR: "192.0.2.0/24", VLANID: 10, Gateway: "192.0.2.1",
	})
	if err != nil {
		t.Fatalf("create net B: %v", err)
	}

	// Insert out-of-order IPs to test numeric sorting (192.0.2.2 must precede 192.0.2.10).
	_ = st.UpsertIPAllocation(ctx, IPAllocation{NetworkID: netA.ID, IP: "192.0.2.10", Hostname: "nas", MAC: "02:00:5e:00:00:10", Status: "static"})
	_ = st.UpsertIPAllocation(ctx, IPAllocation{NetworkID: netA.ID, IP: "192.0.2.2", Hostname: "sw", MAC: "02:00:5e:00:00:02", Status: "static"})

	allocs, err := st.ListIPAllocations(ctx, netA.ID)
	if err != nil || len(allocs) != 2 || allocs[0].IP != "192.0.2.2" || allocs[1].IP != "192.0.2.10" {
		t.Fatalf("expected numeric sort [192.0.2.2, 192.0.2.10], got %+v", allocs)
	}

	// NextFreeIP skips gateway (.1) and allocated (.2) -> returns .3.
	nextIP, err := st.NextFreeIP(ctx, netA.ID)
	if err != nil || nextIP != "192.0.2.3" {
		t.Fatalf("expected next free IP 192.0.2.3, got %q err=%v", nextIP, err)
	}

	// FindSubnetBroadcast returns 192.0.2.255.
	if bcast, ok := st.FindSubnetBroadcast(ctx, "192.0.2.10"); !ok || bcast != "192.0.2.255" {
		t.Fatalf("expected broadcast 192.0.2.255, got %q ok=%v", bcast, ok)
	}

	// ReconcileIPAM scopes strictly by SiteID AND detects MAC conflicts on static entries without overwriting!
	seenAt := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	touched, err := st.ReconcileIPAM(ctx,
		nil,
		[]LiveClient{
			{SiteID: siteA.ID, IP: "192.0.2.10", Hostname: "rogue-host", MAC: "02:00:5e:00:00:ff", UpdatedAt: seenAt},
			{SiteID: siteB.ID, IP: "192.0.2.50", Hostname: "branch-ap", MAC: "02:00:5e:00:00:50", UpdatedAt: seenAt},
		},
		nil,
	)
	if err != nil || touched != 2 {
		t.Fatalf("reconcile expected touched=2, got %d err=%v", touched, err)
	}

	// Site A must NOT receive site B's 192.0.2.50, and 192.0.2.10 must preserve static MAC + record conflict!
	allocsA, _ := st.ListIPAllocations(ctx, netA.ID)
	if len(allocsA) != 2 {
		t.Fatalf("site A should not contain site B IPs, got %+v", allocsA)
	}
	nasRow := allocsA[1]
	if nasRow.MAC != "02:00:5e:00:00:10" || nasRow.Hostname != "nas" {
		t.Fatalf("static allocation should not be overwritten, got %+v", nasRow)
	}
	if nasRow.ConflictMAC != "02:00:5e:00:00:ff" || nasRow.ConflictHostname != "rogue-host" {
		t.Fatalf("expected conflict recorded, got %+v", nasRow)
	}

	// ClearIPConflict clears the banner.
	if err := st.ClearIPConflict(ctx, nasRow.ID); err != nil {
		t.Fatalf("clear conflict: %v", err)
	}
	cleared, _ := st.GetIPAllocation(ctx, nasRow.ID)
	if cleared.ConflictMAC != "" {
		t.Fatalf("expected conflict cleared, got %+v", cleared)
	}

	// Site B received its own 192.0.2.50.
	allocsB, _ := st.ListIPAllocations(ctx, netB.ID)
	if len(allocsB) != 1 || allocsB[0].IP != "192.0.2.50" {
		t.Fatalf("expected site B to have 192.0.2.50, got %+v", allocsB)
	}
}

func TestDashboardWidgetResizePreservesRowSpanAndSortOrder(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	d, err := st.CreateDashboard(ctx, Dashboard{Name: "Test Dash"})
	if err != nil {
		t.Fatalf("create dash: %v", err)
	}
	w1, _ := st.CreateDashboardWidget(ctx, DashboardWidget{DashboardID: d.ID, Title: "Rack", Kind: "rack_elevation", ColSpan: 6, RowSpan: 4})
	w2, _ := st.CreateDashboardWidget(ctx, DashboardWidget{DashboardID: d.ID, Title: "Ports", Kind: "device_ports", ColSpan: 6, RowSpan: 2})

	if err := st.ResizeDashboardWidget(ctx, d.ID, w2, 8); err != nil {
		t.Fatalf("resize widget: %v", err)
	}
	widgets, _ := st.ListDashboardWidgets(ctx, d.ID)
	if len(widgets) != 2 || widgets[0].ID != w1 || widgets[1].ID != w2 {
		t.Fatalf("widget resize should preserve order [w1, w2], got %+v", widgets)
	}
	if widgets[1].ColSpan != 8 || widgets[1].RowSpan != 2 {
		t.Fatalf("expected col_span=8 row_span=2 preserved, got %+v", widgets[1])
	}
}

func TestDemoSeedIdempotentAndSafe(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if err := st.SeedDemoData(ctx); err != nil {
		t.Fatalf("first seed: %v", err)
	}
	if err := st.SeedDemoData(ctx); err != nil {
		t.Fatalf("second seed: %v", err)
	}
	racks, _ := st.ListRacks(ctx)
	if len(racks) != 1 {
		t.Fatalf("expected 1 seeded rack, got %d", len(racks))
	}
	// Seeded demo dashboard must default to private (not published unasked).
	dashes, _ := st.ListDashboards(ctx)
	if len(dashes) != 1 || dashes[0].IsPublic {
		t.Fatalf("expected 1 private demo dashboard, got %+v", dashes)
	}
	// Seeded probes must be disabled so demo never generates unsolicited external traffic.
	probes, _ := st.ListProbes(ctx)
	for _, p := range probes {
		if p.Enabled {
			t.Fatalf("expected seeded probe %q to be disabled by default", p.Name)
		}
	}
	// Built-in switch wattages represent base chassis draw (not PoE output budgets like 450/720W).
	tmpls, _ := st.ListDeviceTemplates(ctx)
	for _, tmpl := range tmpls {
		if tmpl.Category == "switch" && tmpl.WattageW > 100 {
			t.Fatalf("switch template %q has inflated WattageW=%d (PoE double-count risk)", tmpl.Model, tmpl.WattageW)
		}
	}
}

func TestSmartRackSwapAndReflow(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	sites, _ := st.ListSites(ctx)
	rk, err := st.CreateRack(ctx, Rack{
		SiteID: sites[0].ID, Name: "Swap Rack", Location: "Lab", UHeight: 27, DepthMM: 1000,
	})
	if err != nil {
		t.Fatalf("create rack: %v", err)
	}

	mkDev := func(name string, pos, h int) Device {
		t.Helper()
		d, err := st.CreateDevice(ctx, Device{
			RackID: rk.ID, Name: name, Category: "switch", UPosition: pos, UHeight: h, Face: "front",
		}, nil)
		if err != nil {
			t.Fatalf("create %s at U%d (%dU): %v", name, pos, h, err)
		}
		return d
	}
	assertPos := func(label string, want map[int64]int) {
		t.Helper()
		for id, exp := range want {
			d, err := st.GetDevice(ctx, id)
			if err != nil {
				t.Fatalf("%s: get device %d: %v", label, id, err)
			}
			if d.UPosition != exp {
				t.Fatalf("%s: %s at U%d, want U%d", label, d.Name, d.UPosition, exp)
			}
		}
	}

	patch := mkDev("patch", 27, 1)
	sw := mkDev("switch", 26, 1)
	udm := mkDev("udm", 25, 1)
	srv := mkDev("server", 23, 2) // contiguous stack: U27 patch, U26 sw, U25 udm, U23-24 srv

	// 1. 1U <-> 1U adjacent swap in stack.
	if err := st.SwapOrMoveDeviceInRack(ctx, rk.ID, sw.ID, udm.UPosition, udm.ID, "front"); err != nil {
		t.Fatalf("1U swap: %v", err)
	}
	assertPos("1U swap", map[int64]int{patch.ID: 27, udm.ID: 26, sw.ID: 25, srv.ID: 23})

	// Swap back to initial layout.
	if err := st.SwapOrMoveDeviceInRack(ctx, rk.ID, sw.ID, 26, udm.ID, "front"); err != nil {
		t.Fatalf("1U swap back: %v", err)
	}
	assertPos("1U swap back", map[int64]int{patch.ID: 27, sw.ID: 26, udm.ID: 25, srv.ID: 23})

	// 2. 2U (server, U23-24) dragged onto 1U (switch, U26) in same stack:
	//    server -> U25-26, udm shifts DOWN -> U24, switch -> U23 (snug, zero gaps).
	if err := st.SwapOrMoveDeviceInRack(ctx, rk.ID, srv.ID, 26, sw.ID, "front"); err != nil {
		t.Fatalf("2U onto 1U in stack: %v", err)
	}
	assertPos("2U onto 1U in stack", map[int64]int{patch.ID: 27, srv.ID: 25, udm.ID: 24, sw.ID: 23})

	// 3. 1U (switch, U23) dragged back onto 2U (server, U25-26):
	//    switch -> U26, udm shifts UP -> U25 (snug!), server -> U23-24.
	if err := st.SwapOrMoveDeviceInRack(ctx, rk.ID, sw.ID, 25, srv.ID, "front"); err != nil {
		t.Fatalf("1U onto 2U in stack: %v", err)
	}
	assertPos("1U onto 2U in stack", map[int64]int{patch.ID: 27, sw.ID: 26, udm.ID: 25, srv.ID: 23})

	// 4. Non-adjacent stacks: move server down to U10-11 (gap between U25 and U11), then swap onto switch (U26).
	if err := st.MoveDeviceInRack(ctx, rk.ID, srv.ID, 10, "front"); err != nil {
		t.Fatalf("move server to U10: %v", err)
	}
	// Dragging 2U server (U10-11) onto 1U switch (U26) -> server at U25-26, udm shifts DOWN to U24, switch at U11.
	if err := st.SwapOrMoveDeviceInRack(ctx, rk.ID, srv.ID, 26, sw.ID, "front"); err != nil {
		t.Fatalf("non-adjacent 2U onto 1U: %v", err)
	}
	assertPos("non-adjacent 2U onto 1U", map[int64]int{patch.ID: 27, srv.ID: 25, udm.ID: 24, sw.ID: 11})

	// Dragging 1U switch (U11) back onto 2U server (U25-26) -> switch at U26, udm shifts UP to U25 (snug!), server at U10-11.
	if err := st.SwapOrMoveDeviceInRack(ctx, rk.ID, sw.ID, 25, srv.ID, "front"); err != nil {
		t.Fatalf("non-adjacent 1U onto 2U: %v", err)
	}
	assertPos("non-adjacent 1U onto 2U", map[int64]int{patch.ID: 27, sw.ID: 26, udm.ID: 25, srv.ID: 10})

	// 5. Bottom-edge bounce: drag 2U server (U10-11) onto a 1U unit sitting right at U1 -> bounces cleanly to U1-2.
	bottom := mkDev("bottom-1u", 1, 1)
	if err := st.SwapOrMoveDeviceInRack(ctx, rk.ID, srv.ID, 1, bottom.ID, "front"); err != nil {
		t.Fatalf("2U onto bottom U1: %v", err)
	}
	assertPos("2U onto bottom U1", map[int64]int{srv.ID: 1, bottom.ID: 11})
}

func TestSmartRackResizeReflow(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	sites, _ := st.ListSites(ctx)
	rk, err := st.CreateRack(ctx, Rack{
		SiteID: sites[0].ID, Name: "Resize Rack", Location: "Lab", UHeight: 27, DepthMM: 1000,
	})
	if err != nil {
		t.Fatalf("create rack: %v", err)
	}

	mkDev := func(name string, pos, h int) Device {
		t.Helper()
		d, err := st.CreateDevice(ctx, Device{
			RackID: rk.ID, Name: name, Category: "server", UPosition: pos, UHeight: h, Face: "front",
		}, nil)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return d
	}
	assertState := func(label string, want map[int64][2]int) {
		t.Helper()
		for id, exp := range want {
			d, err := st.GetDevice(ctx, id)
			if err != nil {
				t.Fatalf("%s: get %d: %v", label, id, err)
			}
			if d.UPosition != exp[0] || d.UHeight != exp[1] {
				t.Fatalf("%s: %s at U%d (%dU), want U%d (%dU)", label, d.Name, d.UPosition, d.UHeight, exp[0], exp[1])
			}
		}
	}

	// Layout: U25 gw, U24 srv1, U23 srv2, gap U20-22, U18-19 pve, U14-17 nas.
	gw := mkDev("gw-01", 25, 1)
	srv1 := mkDev("srv-01", 24, 1)
	srv2 := mkDev("srv-02", 23, 1)
	pve := mkDev("pve-01", 18, 2)
	nas := mkDev("nas-01", 14, 4)

	// 1. Grow srv2 from 1U -> 3U in place: expands downward into U21-23 without colliding with U24/U25!
	srv2Cur, _ := st.GetDevice(ctx, srv2.ID)
	srv2Cur.UHeight = 3
	if err := st.UpdateDevice(ctx, srv2Cur); err != nil {
		t.Fatalf("grow srv2 1U->3U: %v", err)
	}
	assertState("grow srv2 1U->3U", map[int64][2]int{
		gw.ID: {25, 1}, srv1.ID: {24, 1}, srv2.ID: {21, 3}, pve.ID: {18, 2}, nas.ID: {14, 4},
	})

	// 2. Grow srv1 1U -> 2U: expands downward to U23-24, pushing srv2 down to U20-22 (no gap, touches pve at U19).
	srv1Cur, _ := st.GetDevice(ctx, srv1.ID)
	srv1Cur.UHeight = 2
	if err := st.UpdateDevice(ctx, srv1Cur); err != nil {
		t.Fatalf("grow srv1 1U->2U: %v", err)
	}
	assertState("grow srv1 1U->2U", map[int64][2]int{
		gw.ID: {25, 1}, srv1.ID: {23, 2}, srv2.ID: {20, 3}, pve.ID: {18, 2}, nas.ID: {14, 4},
	})

	// 3. Grow srv1 2U -> 4U: cascades past srv2 AND pushes pve & nas downward cleanly!
	srv1Cur, _ = st.GetDevice(ctx, srv1.ID)
	srv1Cur.UHeight = 4
	if err := st.UpdateDevice(ctx, srv1Cur); err != nil {
		t.Fatalf("grow srv1 2U->4U cascade: %v", err)
	}
	assertState("grow srv1 2U->4U cascade", map[int64][2]int{
		gw.ID: {25, 1}, srv1.ID: {21, 4}, srv2.ID: {18, 3}, pve.ID: {16, 2}, nas.ID: {12, 4},
	})

	// 4. Shrink srv1 4U -> 1U: pulls contiguous lower units (srv2, pve, nas) UP snugly!
	srv1Cur, _ = st.GetDevice(ctx, srv1.ID)
	srv1Cur.UHeight = 1
	if err := st.UpdateDevice(ctx, srv1Cur); err != nil {
		t.Fatalf("shrink srv1 4U->1U: %v", err)
	}
	assertState("shrink srv1 4U->1U", map[int64][2]int{
		gw.ID: {25, 1}, srv1.ID: {24, 1}, srv2.ID: {21, 3}, pve.ID: {19, 2}, nas.ID: {15, 4},
	})

	// 5. Bottom-edge grow: 1U unit at U1 grown to 3U bounces cleanly to U1-3.
	bot := mkDev("bottom-ups", 1, 1)
	botCur, _ := st.GetDevice(ctx, bot.ID)
	botCur.UHeight = 3
	if err := st.UpdateDevice(ctx, botCur); err != nil {
		t.Fatalf("grow bottom 1U->3U: %v", err)
	}
	assertState("grow bottom 1U->3U", map[int64][2]int{bot.ID: {1, 3}})
}

func TestRackMonitorsShelvesAndHostedDevices(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	sites, _ := st.ListSites(ctx)
	rk, err := st.CreateRack(ctx, Rack{
		SiteID: sites[0].ID, Name: "Container Rack", Location: "Lab", UHeight: 24, DepthMM: 900,
	})
	if err != nil {
		t.Fatalf("create rack: %v", err)
	}

	// Verify built-in monitor & shelf templates were seeded.
	tmpls, err := st.ListDeviceTemplates(ctx)
	if err != nil {
		t.Fatalf("list templates: %v", err)
	}
	foundMonitorTmpl, foundShelf2U := false, false
	for _, tm := range tmpls {
		if tm.Category == "monitor" && tm.UHeight == 6 {
			foundMonitorTmpl = true
		}
		if tm.Category == "shelf" && tm.UHeight == 2 {
			foundShelf2U = true
		}
	}
	if !foundMonitorTmpl || !foundShelf2U {
		t.Fatalf("expected built-in 6U monitor (%v) and 2U shelf (%v) templates", foundMonitorTmpl, foundShelf2U)
	}

	// Mount a 6U monitor at U18-23, a 2U shelf at U16-17, and a 1U switch at U15.
	mon, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "rack-monitor", Category: "monitor", FaceStyle: "monitor",
		UPosition: 18, UHeight: 6, Face: "front", WattageW: 25, WeightKG: 5.4,
	}, nil)
	if err != nil {
		t.Fatalf("create monitor: %v", err)
	}
	shelf, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "modem-shelf", Category: "shelf", FaceStyle: "shelf",
		UPosition: 16, UHeight: 2, Face: "front", WattageW: 0, WeightKG: 3.1,
	}, nil)
	if err != nil {
		t.Fatalf("create shelf: %v", err)
	}
	sw, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "sw-01", Category: "switch", FaceStyle: "unifi_silver",
		UPosition: 15, UHeight: 1, Face: "front", WattageW: 30, WeightKG: 2.0,
	}, []TemplatePort{{Idx: 1, Name: "Port 1", Kind: "rj45"}, {Idx: 2, Name: "Port 2", Kind: "rj45"}})
	if err != nil {
		t.Fatalf("create switch: %v", err)
	}

	// Attach a Raspberry Pi to the monitor and an ISP Modem + Smart Plug onto the shelf.
	pi, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, ParentDeviceID: &mon.ID, Name: "rpi-01", Model: "Raspberry Pi 5",
		Category: "server", FaceStyle: "server_dark", WattageW: 8, WeightKG: 0.1,
	}, []TemplatePort{{Idx: 1, Name: "GbE", Kind: "rj45"}})
	if err != nil {
		t.Fatalf("create pi on monitor: %v", err)
	}
	modem, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, ParentDeviceID: &shelf.ID, Name: "isp-modem", Model: "Cable Modem",
		Category: "gateway", FaceStyle: "server_dark", WattageW: 12, WeightKG: 0.5,
	}, []TemplatePort{{Idx: 1, Name: "WAN", Kind: "rj45"}, {Idx: 2, Name: "LAN", Kind: "rj45"}})
	if err != nil {
		t.Fatalf("create modem on shelf: %v", err)
	}
	if !pi.IsHosted() || !modem.IsHosted() {
		t.Fatalf("expected pi and modem to report IsHosted=true")
	}

	// Nesting a shelf inside a monitor or inside a hosted child must be rejected.
	if _, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, ParentDeviceID: &mon.ID, Name: "bad-shelf", Category: "shelf",
	}, nil); err == nil {
		t.Fatal("expected error nesting shelf inside monitor")
	}
	if _, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, ParentDeviceID: &pi.ID, Name: "bad-nested", Category: "server",
	}, nil); err == nil {
		t.Fatal("expected error nesting device inside hosted child")
	}
	if _, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, ParentDeviceID: &sw.ID, Name: "bad-on-switch", Category: "server",
	}, nil); err == nil {
		t.Fatal("expected error hosting device on non-container switch")
	}

	// Verify rack summary rolls up hosted wattage/weight without double-counting U slots.
	devs, _ := st.ListRackDevices(ctx, rk.ID)
	sum := SummarizeRack(rk, devs, nil, nil)
	if sum.UsedU != 9 { // 6U monitor + 2U shelf + 1U switch
		t.Fatalf("expected UsedU=9 (no double-count for hosted children), got %d", sum.UsedU)
	}
	if sum.RatedWatts != 75 { // 25 + 0 + 30 + 8 + 12
		t.Fatalf("expected RatedWatts=75, got %d", sum.RatedWatts)
	}

	// Patch a cable directly between the hosted modem on the shelf and the top-level switch.
	modemPorts, _ := st.ListDevicePorts(ctx, modem.ID)
	swPorts, _ := st.ListDevicePorts(ctx, sw.ID)
	if _, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: modemPorts[1].ID, PortBID: swPorts[0].ID, CableType: "cat6", Color: "#2f7cf6",
	}); err != nil {
		t.Fatalf("create cable from hosted modem to switch: %v", err)
	}

	// Resize monitor 6U -> 7U: expands downward to U17-23, pushing shelf to U15-16 (syncing modem!) and switch to U14.
	monCur, _ := st.GetDevice(ctx, mon.ID)
	monCur.UHeight = 7
	if err := st.UpdateDevice(ctx, monCur); err != nil {
		t.Fatalf("grow monitor 6U->7U: %v", err)
	}
	monAfter, _ := st.GetDevice(ctx, mon.ID)
	piAfter, _ := st.GetDevice(ctx, pi.ID)
	shelfAfter, _ := st.GetDevice(ctx, shelf.ID)
	modemAfter, _ := st.GetDevice(ctx, modem.ID)
	swAfter, _ := st.GetDevice(ctx, sw.ID)
	if monAfter.UPosition != 17 || monAfter.UHeight != 7 {
		t.Fatalf("monitor expected U17 (7U), got U%d (%dU)", monAfter.UPosition, monAfter.UHeight)
	}
	if piAfter.UPosition != monAfter.UPosition || !piAfter.IsHosted() {
		t.Fatalf("pi should remain hosted and sync U%d, got U%d hosted=%v", monAfter.UPosition, piAfter.UPosition, piAfter.IsHosted())
	}
	if shelfAfter.UPosition != 15 || modemAfter.UPosition != 15 || swAfter.UPosition != 14 {
		t.Fatalf("expected shelf=U15 modem=U15 sw=U14, got shelf=U%d modem=U%d sw=U%d", shelfAfter.UPosition, modemAfter.UPosition, swAfter.UPosition)
	}

	// Resize shelf 2U -> 3U -> 1U and verify children stay attached and switch reflows.
	shelfAfter.UHeight = 3
	if err := st.UpdateDevice(ctx, shelfAfter); err != nil {
		t.Fatalf("grow shelf 2U->3U: %v", err)
	}
	swAfter, _ = st.GetDevice(ctx, sw.ID)
	if swAfter.UPosition != 13 {
		t.Fatalf("expected switch pushed to U13 after shelf 2U->3U, got U%d", swAfter.UPosition)
	}
	shelfAfter, _ = st.GetDevice(ctx, shelf.ID)
	shelfAfter.UHeight = 1
	if err := st.UpdateDevice(ctx, shelfAfter); err != nil {
		t.Fatalf("shrink shelf 3U->1U: %v", err)
	}
	swAfter, _ = st.GetDevice(ctx, sw.ID)
	if swAfter.UPosition != 15 {
		t.Fatalf("expected switch pulled up to U15 after shelf 3U->1U, got U%d", swAfter.UPosition)
	}

	// Swap shelf with switch: modem moves with shelf!
	if err := st.SwapOrMoveDeviceInRack(ctx, rk.ID, shelf.ID, swAfter.UPosition, sw.ID, "front"); err != nil {
		t.Fatalf("swap shelf with switch: %v", err)
	}
	shelfSwapped, _ := st.GetDevice(ctx, shelf.ID)
	modemSwapped, _ := st.GetDevice(ctx, modem.ID)
	if modemSwapped.UPosition != shelfSwapped.UPosition {
		t.Fatalf("expected modem U%d to follow swapped shelf U%d", modemSwapped.UPosition, shelfSwapped.UPosition)
	}

	// Attach an existing top-level rack device onto the shelf, then detach it back to a free U slot.
	mini, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "mini-pc", Category: "server", UPosition: 10, UHeight: 1, Face: "front",
	}, nil)
	if err != nil {
		t.Fatalf("create mini-pc: %v", err)
	}
	if err := st.AttachDeviceToParent(ctx, rk.ID, mini.ID, shelf.ID); err != nil {
		t.Fatalf("attach mini-pc to shelf: %v", err)
	}
	miniHosted, _ := st.GetDevice(ctx, mini.ID)
	if !miniHosted.IsHosted() || *miniHosted.ParentDeviceID != shelf.ID {
		t.Fatalf("expected mini-pc hosted on shelf %d, got parent=%v", shelf.ID, miniHosted.ParentDeviceID)
	}
	if err := st.DetachDeviceFromParent(ctx, rk.ID, mini.ID); err != nil {
		t.Fatalf("detach mini-pc: %v", err)
	}
	miniDetached, _ := st.GetDevice(ctx, mini.ID)
	if miniDetached.IsHosted() || miniDetached.UPosition < 1 {
		t.Fatalf("expected mini-pc detached to valid U slot, got hosted=%v U%d", miniDetached.IsHosted(), miniDetached.UPosition)
	}
}

func TestUpdateCableAndPortOccupancy(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	sites, _ := st.ListSites(ctx)
	rk, err := st.CreateRack(ctx, Rack{
		SiteID: sites[0].ID, Name: "Cable Rack", Location: "Lab", UHeight: 12, DepthMM: 900,
	})
	if err != nil {
		t.Fatalf("create rack: %v", err)
	}

	sw, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "sw-01", Category: "switch", UPosition: 12, UHeight: 1, Face: "front",
	}, []TemplatePort{
		{Idx: 1, Name: "Port 1", Kind: "rj45"},
		{Idx: 2, Name: "Port 2", Kind: "rj45"},
		{Idx: 3, Name: "Port 3", Kind: "rj45"},
		{Idx: 4, Name: "Port 4", Kind: "rj45"},
	})
	if err != nil {
		t.Fatalf("create switch: %v", err)
	}
	ports, _ := st.ListDevicePorts(ctx, sw.ID)

	// Create cable 1 (Port 1 <-> Port 2) and cable 2 (Port 3 <-> Port 4).
	c1ID, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: ports[0].ID, PortBID: ports[1].ID,
		CableType: "cat6", Color: "#2f7cf6", LengthM: 0.5, Label: "Uplink A",
	})
	if err != nil {
		t.Fatalf("create cable 1: %v", err)
	}
	if _, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: ports[2].ID, PortBID: ports[3].ID,
		CableType: "dac", Color: "#14b8a6", LengthM: 1.0, Label: "Uplink B",
	}); err != nil {
		t.Fatalf("create cable 2: %v", err)
	}

	// Connecting a second cable to an occupied port must fail with ErrPortOccupied.
	if _, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: ports[0].ID, PortBID: ports[2].ID,
	}); !errors.Is(err, ErrPortOccupied) {
		t.Fatalf("expected ErrPortOccupied on duplicate port cable, got %v", err)
	}

	// Edit cable 1 metadata in place (keeping Port 1 <-> Port 2).
	c1, err := st.GetCableInRack(ctx, rk.ID, c1ID)
	if err != nil {
		t.Fatalf("get cable 1: %v", err)
	}
	c1.CableType = "cat6a"
	c1.Color = "#22c55e"
	c1.LengthM = 1.5
	c1.Label = "Core Trunk"
	c1.Notes = "VLAN 10"
	if err := st.UpdateCable(ctx, c1); err != nil {
		t.Fatalf("update cable 1 metadata: %v", err)
	}
	c1After, err := st.GetCableInRack(ctx, rk.ID, c1ID)
	if err != nil {
		t.Fatalf("re-read cable 1: %v", err)
	}
	if c1After.CableType != "cat6a" || c1After.Color != "#22c55e" || c1After.LengthM != 1.5 || c1After.Label != "Core Trunk" || c1After.Notes != "VLAN 10" {
		t.Fatalf("unexpected updated cable: %+v", c1After)
	}

	// Moving cable 1's end onto Port 3 (occupied by cable 2) must fail with ErrPortOccupied.
	c1Bad := c1After
	c1Bad.PortBID = ports[2].ID
	if err := st.UpdateCable(ctx, c1Bad); !errors.Is(err, ErrPortOccupied) {
		t.Fatalf("expected ErrPortOccupied moving cable onto occupied port, got %v", err)
	}

	// Moving cable 1's end onto a newly freed port (after adding a 5th port on a second device) succeeds.
	srv, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "srv-01", Category: "server", UPosition: 10, UHeight: 1, Face: "front",
	}, []TemplatePort{{Idx: 1, Name: "NIC 1", Kind: "rj45"}})
	if err != nil {
		t.Fatalf("create server: %v", err)
	}
	srvPorts, _ := st.ListDevicePorts(ctx, srv.ID)
	c1Move := c1After
	c1Move.PortBID = srvPorts[0].ID
	if err := st.UpdateCable(ctx, c1Move); err != nil {
		t.Fatalf("move cable 1 end to srv NIC 1: %v", err)
	}
	c1Moved, _ := st.GetCableInRack(ctx, rk.ID, c1ID)
	if c1Moved.PortAID != ports[0].ID || c1Moved.PortBID != srvPorts[0].ID || c1Moved.DeviceBName != "srv-01" {
		t.Fatalf("unexpected moved cable endpoints: %+v", c1Moved)
	}

	// Moving onto itself must be rejected.
	c1Self := c1Moved
	c1Self.PortBID = c1Self.PortAID
	if err := st.UpdateCable(ctx, c1Self); err == nil {
		t.Fatal("expected error connecting port to itself")
	}
}

func TestPatchPanelFrontAndRearAndPortSides(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	sites, _ := st.ListSites(ctx)
	rk, err := st.CreateRack(ctx, Rack{
		SiteID: sites[0].ID, Name: "Split Cable Rack", Location: "Lab", UHeight: 24, DepthMM: 900,
	})
	if err != nil {
		t.Fatalf("create rack: %v", err)
	}

	// Mount a 24-port patch panel, front switch, server, and shelf hosting a modem.
	pp, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "pp-24", Category: "patch_panel", FaceStyle: "patch_panel",
		UPosition: 24, UHeight: 1, Face: "front",
	}, makePatchPanelPorts(24))
	if err != nil {
		t.Fatalf("create patch panel: %v", err)
	}
	sw, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "sw-front", Category: "switch", FaceStyle: "unifi_silver",
		UPosition: 23, UHeight: 1, Face: "front",
	}, makeSwitchPorts(8, false, 0, ""))
	if err != nil {
		t.Fatalf("create switch: %v", err)
	}
	srv, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "srv-rear", Category: "server", FaceStyle: "server_dark",
		UPosition: 20, UHeight: 1, Face: "front",
	}, makeServerPorts(2, 0, false))
	if err != nil {
		t.Fatalf("create server: %v", err)
	}
	shelf, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "modem-shelf", Category: "shelf", FaceStyle: "shelf",
		UPosition: 18, UHeight: 1, Face: "front",
	}, nil)
	if err != nil {
		t.Fatalf("create shelf: %v", err)
	}
	modem, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, ParentDeviceID: &shelf.ID, Name: "isp-modem", Category: "gateway", FaceStyle: "server_dark",
	}, []TemplatePort{{Idx: 1, Name: "WAN", Kind: "rj45"}, {Idx: 2, Name: "LAN", Kind: "rj45"}})
	if err != nil {
		t.Fatalf("create modem: %v", err)
	}

	// Patch panel ports default to face="both".
	ppPorts, _ := st.ListDevicePorts(ctx, pp.ID)
	if len(ppPorts) != 24 || ppPorts[0].Face != "both" || ppPorts[23].Face != "both" {
		t.Fatalf("expected 24 both-sided patch panel ports, got len=%d face0=%q", len(ppPorts), ppPorts[0].Face)
	}

	// Move server ports (bulk) and modem LAN port (single) to the rear!
	if err := st.SetAllDevicePortsFace(ctx, rk.ID, srv.ID, "rear"); err != nil {
		t.Fatalf("move server ports to rear: %v", err)
	}
	srvPorts, _ := st.ListDevicePorts(ctx, srv.ID)
	if srvPorts[0].Face != "rear" || srvPorts[1].Face != "rear" {
		t.Fatalf("expected all server ports on rear, got %q %q", srvPorts[0].Face, srvPorts[1].Face)
	}
	modemPorts, _ := st.ListDevicePorts(ctx, modem.ID)
	if err := st.UpdateDevicePortFace(ctx, rk.ID, modem.ID, modemPorts[1].ID, "rear"); err != nil {
		t.Fatalf("move modem LAN port to rear: %v", err)
	}

	// Patch Switch Port 1 (front) <-> Patch Panel K01 (front) AND Patch Panel K01 (rear) <-> Server NIC 1 (rear)!
	swPorts, _ := st.ListDevicePorts(ctx, sw.ID)
	if _, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: swPorts[0].ID, PortASide: "front", PortBID: ppPorts[0].ID, PortBSide: "front",
		CableType: "cat6", Color: "#2f7cf6", Label: "Front Switch -> K01",
	}); err != nil {
		t.Fatalf("create front patch cable: %v", err)
	}
	if _, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: ppPorts[0].ID, PortASide: "rear", PortBID: srvPorts[0].ID, PortBSide: "rear",
		CableType: "cat6", Color: "#f59e0b", Label: "Rear K01 -> Server",
	}); err != nil {
		t.Fatalf("create rear patch cable on same keystone: %v", err)
	}
	// Patch Panel K02 (rear) <-> Hosted Modem LAN (rear)!
	if _, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: ppPorts[1].ID, PortASide: "rear", PortBID: modemPorts[1].ID, PortBSide: "rear",
		CableType: "cat6", Color: "#14b8a6", Label: "Rear K02 -> Modem",
	}); err != nil {
		t.Fatalf("create rear patch cable to hosted modem: %v", err)
	}

	// Second cable on K01 Front or K01 Rear must be rejected with ErrPortOccupied!
	if _, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: swPorts[1].ID, PortASide: "front", PortBID: ppPorts[0].ID, PortBSide: "front",
	}); !errors.Is(err, ErrPortOccupied) {
		t.Fatalf("expected ErrPortOccupied on K01 front, got %v", err)
	}
	if _, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: srvPorts[1].ID, PortASide: "rear", PortBID: ppPorts[0].ID, PortBSide: "rear",
	}); !errors.Is(err, ErrPortOccupied) {
		t.Fatalf("expected ErrPortOccupied on K01 rear, got %v", err)
	}

	// Downgrading K01 from both -> front while BOTH sides are cabled must fail safely.
	if err := st.UpdateDevicePortFace(ctx, rk.ID, pp.ID, ppPorts[0].ID, "front"); err == nil {
		t.Fatal("expected error switching dual-cabled keystone to single-sided")
	}

	// Update port speeds, kinds, and labels (e.g. modem 1G + 2.5G ports) and verify persistence.
	if err := st.UpdateDevicePortSpec(ctx, rk.ID, modem.ID, modemPorts[0].ID, "LAN 1", "rj45", "", 1000); err != nil {
		t.Fatalf("set modem port 1 speed to 1G: %v", err)
	}
	if err := st.UpdateDevicePortSpec(ctx, rk.ID, modem.ID, modemPorts[1].ID, "LAN 2.5G", "sfp_plus", "", 2500); err != nil {
		t.Fatalf("set modem port 2 speed to 2.5G: %v", err)
	}
	modemPortsAfter, _ := st.ListDevicePorts(ctx, modem.ID)
	if modemPortsAfter[0].SpeedMbps != 1000 || modemPortsAfter[0].Name != "LAN 1" || modemPortsAfter[1].SpeedMbps != 2500 || modemPortsAfter[1].Name != "LAN 2.5G" || modemPortsAfter[1].Kind != "sfp_plus" {
		t.Fatalf("unexpected modem port specs after update: %+v", modemPortsAfter)
	}
}

func TestSyncDeviceHardwareFromLivePortsAndDrives(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "hw.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = st.Close() }()

	site, _ := st.CreateSite(ctx, "Lab", "lab", "")
	rk, _ := st.CreateRack(ctx, Rack{SiteID: site.ID, Name: "R1", UHeight: 24})
	sw, _ := st.CreateDevice(ctx, Device{RackID: rk.ID, Name: "sw", Category: "switch", UPosition: 20, UHeight: 1, Face: "front"}, []TemplatePort{
		{Idx: 1, Name: "Port 1", Kind: "rj45"},
	})
	// Mount server with 5 generic template ports (simulating template before live sync) and move them all to rear.
	srv, err := st.CreateDevice(ctx, Device{RackID: rk.ID, Name: "srv-1", Category: "server", UPosition: 10, UHeight: 2, Face: "front"}, []TemplatePort{
		{Idx: 1, Name: "NIC 1", Kind: "rj45", Face: "rear"},
		{Idx: 2, Name: "NIC 2", Kind: "rj45", Face: "rear"},
		{Idx: 3, Name: "NIC 3", Kind: "rj45", Face: "rear"},
		{Idx: 4, Name: "NIC 4", Kind: "rj45", Face: "rear"},
		{Idx: 5, Name: "NIC 5", Kind: "rj45", Face: "rear"},
	})
	if err != nil {
		t.Fatalf("create server: %v", err)
	}
	srvPortsBefore, _ := st.ListDevicePorts(ctx, srv.ID)
	swPorts, _ := st.ListDevicePorts(ctx, sw.ID)
	// Cable port 1 so we verify sync preserves port ID, face, and cable!
	if _, err := st.CreateCable(ctx, Cable{
		RackID: rk.ID, PortAID: srvPortsBefore[0].ID, PortASide: "rear",
		PortBID: swPorts[0].ID, PortBSide: "front", CableType: "cat6", Color: "#2f7cf6",
	}); err != nil {
		t.Fatalf("create cable: %v", err)
	}

	// Add one manual drive to verify auto-sync preserves manual drives cleanly.
	if _, err := st.CreateDeviceDrive(ctx, rk.ID, srv.ID, DeviceDrive{
		Name: "backup-usb", DriveType: "hdd", SizeBytes: 4_000_000_000_000, Source: "manual",
	}); err != nil {
		t.Fatalf("create manual drive: %v", err)
	}

	// Live hardware discovers only 2 physical NICs (eno1 1G RJ45 + ix0 10G SFP+) and 3 drives (1 NVMe + 2 HDD).
	livePorts := []LivePort{
		{PortIdx: 1, Name: "eno1", Connector: "RJ45", State: "UP", SpeedMbps: 1000, MaxSpeedMbps: 1000},
		{PortIdx: 2, Name: "ix0", Connector: "SFP+", State: "UP", SpeedMbps: 10000, MaxSpeedMbps: 10000},
	}
	liveDrives := []LiveDrive{
		{SlotIdx: 1, Name: "nvme0n1", DriveType: "nvme", Model: "WD SN810", Interface: "NVMe", SizeBytes: 512_000_000_000},
		{SlotIdx: 2, Name: "sda", DriveType: "hdd", Model: "Exos 16TB", Interface: "SATA", SizeBytes: 16_000_000_000_000, RPM: 7200, Pool: "tank"},
		{SlotIdx: 3, Name: "sdb", DriveType: "hdd", Model: "Exos 16TB", Interface: "SATA", SizeBytes: 16_000_000_000_000, RPM: 7200, Pool: "tank"},
	}

	changed, err := st.SyncDeviceHardwareFromLive(ctx, srv.ID, livePorts, liveDrives, true)
	if err != nil || !changed {
		t.Fatalf("expected changed=true sync, got changed=%v err=%v", changed, err)
	}

	// Ports 3..5 (uncabled phantoms) pruned; port 1 kept same ID + rear face + cable; port 2 updated to ix0 SFP+ 10G rear.
	portsAfter, _ := st.ListDevicePorts(ctx, srv.ID)
	if len(portsAfter) != 2 {
		t.Fatalf("expected 2 reconciled ports, got %d: %+v", len(portsAfter), portsAfter)
	}
	if portsAfter[0].ID != srvPortsBefore[0].ID || portsAfter[0].Name != "eno1" || portsAfter[0].Face != "rear" || portsAfter[0].SpeedMbps != 1000 {
		t.Fatalf("unexpected port 1 after sync: %+v", portsAfter[0])
	}
	if portsAfter[1].Name != "ix0" || portsAfter[1].Kind != "sfp_plus" || portsAfter[1].SpeedMbps != 10000 || portsAfter[1].Face != "rear" {
		t.Fatalf("unexpected port 2 after sync: %+v", portsAfter[1])
	}
	cablesAfter, _ := st.ListRackCables(ctx, rk.ID)
	if len(cablesAfter) != 1 || cablesAfter[0].PortAID != srvPortsBefore[0].ID {
		t.Fatalf("expected existing cable preserved across sync, got %+v", cablesAfter)
	}

	// Drives: 3 auto drives + 1 preserved manual drive at slot 4.
	drivesAfter, _ := st.ListDeviceDrives(ctx, srv.ID)
	if len(drivesAfter) != 4 {
		t.Fatalf("expected 4 drives (3 auto + 1 manual), got %d: %+v", len(drivesAfter), drivesAfter)
	}
	if drivesAfter[0].DriveType != "nvme" || drivesAfter[1].DriveType != "hdd" || drivesAfter[3].Source != "manual" || drivesAfter[3].Name != "backup-usb" {
		t.Fatalf("unexpected drives after sync: %+v", drivesAfter)
	}

	// Second identical sync MUST be a no-op (changed=false).
	changed2, err := st.SyncDeviceHardwareFromLive(ctx, srv.ID, livePorts, liveDrives, true)
	if err != nil || changed2 {
		t.Fatalf("expected second identical sync to be no-op, got changed=%v err=%v", changed2, err)
	}

	// Adding a 3rd NIC (25G SFP28) must inherit the device's prevailing "rear" face!
	livePorts = append(livePorts, LivePort{PortIdx: 3, Name: "enp5s0", Connector: "SFP28", MaxSpeedMbps: 25000})
	changed3, err := st.SyncDeviceHardwareFromLive(ctx, srv.ID, livePorts, liveDrives, true)
	if err != nil || !changed3 {
		t.Fatalf("expected 3rd port addition changed=true, got changed=%v err=%v", changed3, err)
	}
	portsFinal, _ := st.ListDevicePorts(ctx, srv.ID)
	if len(portsFinal) != 3 || portsFinal[2].Kind != "sfp28" || portsFinal[2].SpeedMbps != 25000 || portsFinal[2].Face != "rear" {
		t.Fatalf("expected new 3rd NIC inherited rear face + sfp28 25G, got %+v", portsFinal)
	}
}

func TestSeedBuiltinsRefreshesBuiltinTemplatesWithoutTouchingCustom(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Simulate an older DB where EFG had stale ports_json and USP PDU Pro had stale face_style="pdu".
	if _, err := st.db.ExecContext(ctx,
		`UPDATE device_templates SET ports_json = '[]' WHERE manufacturer = 'Ubiquiti' AND model = 'EFG (Enterprise Fortress Gateway)'`,
	); err != nil {
		t.Fatalf("stale EFG setup: %v", err)
	}
	if _, err := st.db.ExecContext(ctx,
		`UPDATE device_templates SET face_style = 'pdu' WHERE manufacturer = 'Ubiquiti' AND model = 'USP PDU Pro'`,
	); err != nil {
		t.Fatalf("stale PDU setup: %v", err)
	}
	// Create a user custom template (is_builtin = 0) that must stay untouched.
	customTmpl, err := st.CreateDeviceTemplate(ctx, DeviceTemplate{
		Manufacturer: "CustomLab", Model: "Custom Switch 12", Category: "switch",
		UHeight: 1, DepthMM: 200, WeightKG: 1.5, WattageW: 15, FaceStyle: "server_dark",
		Ports: []TemplatePort{{Idx: 1, Name: "Port 1", Kind: "rj45"}},
	})
	if err != nil || customTmpl.ID <= 0 {
		t.Fatalf("create custom template: id=%d err=%v", customTmpl.ID, err)
	}

	if err := st.SeedBuiltins(ctx); err != nil {
		t.Fatalf("re-seed builtins: %v", err)
	}

	templates, err := st.ListDeviceTemplates(ctx)
	if err != nil {
		t.Fatalf("list templates: %v", err)
	}
	byModel := make(map[string]DeviceTemplate, len(templates))
	for _, tmpl := range templates {
		byModel[tmpl.Model] = tmpl
	}

	efg := byModel["EFG (Enterprise Fortress Gateway)"]
	if len(efg.Ports) != 6 || efg.Ports[0].Kind != "rj45" || efg.Ports[2].Kind != "sfp_plus" || efg.Ports[4].Kind != "sfp28" {
		t.Fatalf("expected EFG refreshed to 2x2.5G + 2x10G SFP+ + 2x25G SFP28, got %+v", efg.Ports)
	}
	pdu := byModel["USP PDU Pro"]
	if pdu.FaceStyle != "unifi_silver" || len(pdu.Ports) != 24 || pdu.Ports[23].Face != "rear" {
		t.Fatalf("expected USP PDU Pro refreshed to unifi_silver + 24 ports (port 24 rear), got face=%s len=%d", pdu.FaceStyle, len(pdu.Ports))
	}
	lite8 := byModel["USW Lite 8 PoE"]
	if len(lite8.Ports) != 8 || !lite8.Ports[3].PoE || lite8.Ports[4].PoE {
		t.Fatalf("expected USW Lite 8 PoE builtin with 4 PoE+ and 4 non-PoE, got %+v", lite8.Ports)
	}
	custom := byModel["Custom Switch 12"]
	if custom.ID != customTmpl.ID || len(custom.Ports) != 1 {
		t.Fatalf("expected custom template untouched, got %+v", custom)
	}
}
