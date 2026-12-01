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

func TestPasswordAndSessions(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	u, err := st.CreateUser(ctx, "admin", "super-secret-pass")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if _, err := st.AuthenticateUser(ctx, "admin", "wrong-pass"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials, got %v", err)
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

	// Revocation via logout.
	if err := st.DeleteSession(ctx, tok); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if _, err := st.GetSession(ctx, tok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}

	// Password update revokes active sessions.
	tok2, _ := st.CreateSession(ctx, u.ID, time.Hour, "agent", "127.0.0.1")
	if err := st.UpdatePassword(ctx, u.ID, "brand-new-secret"); err != nil {
		t.Fatalf("update password: %v", err)
	}
	if _, err := st.GetSession(ctx, tok2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected session revoked on password update, got %v", err)
	}
	if _, err := st.AuthenticateUser(ctx, "admin", "brand-new-secret"); err != nil {
		t.Fatalf("authenticate new password: %v", err)
	}
}

func TestRackUCollisionsAndMovement(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	sites, _ := st.ListSites(ctx)
	rk, err := st.CreateRack(ctx, Rack{SiteID: sites[0].ID, Name: "Rack A", UHeight: 12})
	if err != nil {
		t.Fatalf("create rack: %v", err)
	}

	// Mount a 2U front device at U5-U6.
	d1, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "srv-1", UPosition: 5, UHeight: 2, Face: "front",
	}, []TemplatePort{{Idx: 1, Name: "NIC 1", Kind: "rj45"}})
	if err != nil {
		t.Fatalf("mount d1: %v", err)
	}

	// Overlapping front device at U6 must fail with ErrUCollision.
	if _, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "overlap", UPosition: 6, UHeight: 1, Face: "front",
	}, nil); !errors.Is(err, ErrUCollision) {
		t.Fatalf("expected ErrUCollision on front overlap, got %v", err)
	}

	// Rear device at U5 does NOT collide with front-only device.
	if _, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "rear-pdu", UPosition: 5, UHeight: 1, Face: "rear",
	}, nil); err != nil {
		t.Fatalf("rear device should not collide with front device: %v", err)
	}

	// Full-depth device at U5 collides with both front and rear.
	if _, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "full-srv", UPosition: 5, UHeight: 1, Face: "full",
	}, nil); !errors.Is(err, ErrUCollision) {
		t.Fatalf("expected ErrUCollision for full-depth overlap, got %v", err)
	}

	// Out-of-bounds U must fail.
	if _, err := st.CreateDevice(ctx, Device{
		RackID: rk.ID, Name: "too-tall", UPosition: 12, UHeight: 2, Face: "front",
	}, nil); !errors.Is(err, ErrUCollision) {
		t.Fatalf("expected ErrUCollision out of bounds, got %v", err)
	}

	// Valid move succeeds.
	if err := st.MoveDevice(ctx, d1.ID, 8, "front"); err != nil {
		t.Fatalf("move d1 to U8: %v", err)
	}
	got, _ := st.GetDevice(ctx, d1.ID)
	if got.UPosition != 8 {
		t.Fatalf("expected U8, got U%d", got.UPosition)
	}
}

func TestIPAMAndReconcile(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	sites, _ := st.ListSites(ctx)
	netw, err := st.CreateNetwork(ctx, Network{
		SiteID: sites[0].ID, Name: "Lab", CIDR: "192.0.2.0/24", VLANID: 10, Gateway: "192.0.2.1",
	})
	if err != nil {
		t.Fatalf("create network: %v", err)
	}
	if netw.UsableCount != 254 {
		t.Fatalf("expected 254 usable IPs for /24, got %d", netw.UsableCount)
	}

	// Out-of-subnet IP must be rejected.
	if err := st.UpsertIPAllocation(ctx, IPAllocation{NetworkID: netw.ID, IP: "198.51.100.5"}); err == nil {
		t.Fatal("expected error for IP outside CIDR")
	}

	// Seed a live client in 192.0.2.0/24 and verify reconciliation imports it.
	it, _ := st.CreateIntegration(ctx, Integration{SiteID: sites[0].ID, Name: "Demo", Kind: "demo", Enabled: true})
	if err := st.ReplaceIntegrationSnapshot(ctx, it.ID, SnapshotPayload{
		Clients: []LiveClient{{
			IntegrationID: it.ID, ClientID: "c1", Name: "ap-lab", Hostname: "ap-lab",
			MAC: "02:00:5e:00:00:99", IP: "192.0.2.99", ConnectionType: "wired",
		}},
	}); err != nil {
		t.Fatalf("save snapshot: %v", err)
	}

	n, err := st.ReconcileIPAM(ctx)
	if err != nil || n < 1 {
		t.Fatalf("reconcile expected >=1, got n=%d err=%v", n, err)
	}
	allocs, _ := st.ListIPAllocations(ctx, netw.ID)
	found := false
	for _, a := range allocs {
		if a.IP == "192.0.2.99" && a.Hostname == "ap-lab" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected 192.0.2.99 reconciled, got %+v", allocs)
	}
}

func TestDemoSeedIdempotent(t *testing.T) {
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
	dashes, _ := st.ListDashboards(ctx)
	if len(dashes) != 1 || !dashes[0].IsPublic {
		t.Fatalf("expected 1 public kiosk dashboard, got %+v", dashes)
	}
}
