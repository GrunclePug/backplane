package store

import (
	"errors"
	"strings"
	"testing"
)

func TestGuestLink(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)
	site, err := st.CreateSite(ctx, "Lab", "lab", "")
	if err != nil {
		t.Fatal(err)
	}
	integration := func(name, kind string) int64 {
		t.Helper()
		it, err := st.CreateIntegration(ctx, Integration{SiteID: site.ID, Name: name, Kind: kind, BaseURL: "https://pve.example.com:8006", Enabled: true, PollIntervalSec: 30})
		if err != nil {
			t.Fatal(err)
		}
		return it.ID
	}
	pve, other, nas := integration("Lab", "proxmox"), integration("Attic", "proxmox"), integration("NAS", "truenas")
	rack, err := st.CreateRack(ctx, Rack{SiteID: site.ID, Name: "Closet", UHeight: 12, Mode: "live"})
	if err != nil {
		t.Fatal(err)
	}
	dev, err := st.CreateDevice(ctx, Device{RackID: rack.ID, Name: "box", Category: "server", UPosition: 1, UHeight: 1, Face: "front"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	machine := func(name string, guest *GuestRef) (ManagedHost, error) {
		return st.CreateManagedHost(ctx, ManagedHost{Name: name, Address: name + ".example.com", SSHUser: "ops", Enabled: true, Guest: guest})
	}

	harbor, err := machine("harbor", &GuestRef{pve, 101})
	if err != nil {
		t.Fatal(err)
	}
	if harbor.Guest == nil || *harbor.Guest != (GuestRef{pve, 101}) || harbor.DeviceID != nil {
		t.Fatalf("harbor is linked to %v and %v", harbor.Guest, harbor.DeviceID)
	}
	if h, err := st.GetManagedHostByGuest(ctx, GuestRef{pve, 101}); err != nil || h.ID != harbor.ID {
		t.Errorf("by guest: %+v, %v", h, err)
	}
	if _, err := st.GetManagedHostByGuest(ctx, GuestRef{other, 101}); !errors.Is(err, ErrNotFound) {
		t.Errorf("by a guest of another cluster: %v", err)
	}
	for name, guest := range map[string]GuestRef{"taken": {pve, 101}, "gone": {999, 101}, "nas": {nas, 101}, "zero": {pve, 0}} {
		if h, err := machine(name, &guest); err == nil {
			t.Errorf("%s: linked to %v", name, h.Guest)
		}
	}
	// The same number in another cluster is another guest.
	attic, err := machine("attic", &GuestRef{other, 101})
	if err != nil {
		t.Fatal(err)
	}

	harbor.DeviceID = &dev.ID
	if _, err := st.UpdateManagedHost(ctx, harbor); err == nil {
		t.Error("linked to a device and a guest at once")
	}
	if _, err := st.write.ExecContext(ctx, `UPDATE managed_hosts SET device_id = ? WHERE id = ?`, dev.ID, harbor.ID); err == nil {
		t.Error("the database allows a device and a guest at once")
	}
	harbor.Guest = nil
	if harbor, err = st.UpdateManagedHost(ctx, harbor); err != nil || harbor.Guest != nil || harbor.DeviceID == nil {
		t.Fatalf("moved to a device: %+v, %v", harbor, err)
	}
	harbor.DeviceID, harbor.Guest = nil, &GuestRef{pve, 102}
	if harbor, err = st.UpdateManagedHost(ctx, harbor); err != nil || harbor.Guest == nil || harbor.Guest.VMID != 102 {
		t.Fatalf("moved to a guest: %+v, %v", harbor, err)
	}
	if harbor, err = st.UpdateManagedHost(ctx, harbor); err != nil || harbor.Guest == nil {
		t.Fatalf("saved without a change: %+v, %v", harbor, err)
	}

	// Without its integration, a machine is linked to nothing, and can be linked again.
	if err := st.DeleteIntegration(ctx, other); err != nil {
		t.Fatal(err)
	}
	if attic, err = st.GetManagedHost(ctx, attic.ID); err != nil || attic.Guest != nil {
		t.Fatalf("after its integration was deleted: %+v, %v", attic, err)
	}
	attic.Guest = &GuestRef{pve, 101}
	if _, err := st.UpdateManagedHost(ctx, attic); err != nil {
		t.Fatal(err)
	}
}

func TestBackupKeepsGuestLinks(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)
	site, err := st.CreateSite(ctx, "Lab", "lab", "")
	if err != nil {
		t.Fatal(err)
	}
	// So that the integrations get other IDs when they are imported.
	for _, name := range []string{"First", "Lab"} {
		it, err := st.CreateIntegration(ctx, Integration{SiteID: site.ID, Name: name, Kind: "proxmox", BaseURL: "https://pve.example.com:8006", Enabled: true, PollIntervalSec: 30})
		if err != nil {
			t.Fatal(err)
		}
		if name == "First" {
			if err := st.DeleteIntegration(ctx, it.ID); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if _, err := st.CreateManagedHost(ctx, ManagedHost{Name: "harbor", Address: "harbor.example.com", SSHUser: "ops", Enabled: true, Guest: &GuestRef{it.ID, 101}}); err != nil {
			t.Fatal(err)
		}
	}
	bundle, err := st.ExportConfig(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateConfigBundle(bundle); err != nil {
		t.Fatal(err)
	}

	linked := func(st *Store) string {
		t.Helper()
		hosts, err := st.ListManagedHosts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, h := range hosts {
			text := h.Name + " no guest"
			if h.Guest != nil {
				it, err := st.GetIntegration(ctx, h.Guest.IntegrationID)
				if err != nil || h.Guest.VMID != 101 {
					t.Errorf("%s is linked to %+v: %v", h.Name, h.Guest, err)
				}
				text = h.Name + " in " + it.Name
			}
			out = append(out, text)
		}
		return strings.Join(out, ", ")
	}
	fresh := openTestStore(t)
	for _, mode := range []string{ImportModeMerge, ImportModeReplace} {
		if _, err := fresh.ImportConfig(ctx, bundle, mode); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if got := linked(fresh); got != "harbor in Lab" {
			t.Errorf("%s: %s", mode, got)
		}
	}
	// Merged into a Backplane where another machine is that guest already.
	merged := bundle
	merged.ManagedHosts = []BackupManagedHost{bundle.ManagedHosts[0]}
	merged.ManagedHosts[0].Name, merged.ManagedHosts[0].Address = "second", "second.example.com"
	if _, err := fresh.ImportConfig(ctx, merged, ImportModeMerge); err != nil {
		t.Fatal(err)
	}
	if got := linked(fresh); got != "harbor in Lab, second no guest" {
		t.Errorf("merged with another machine: %s", got)
	}

	for want, edit := range map[string]func(*BackupManagedHost){
		"unknown guest 101 of integration \"int-9\"": func(h *BackupManagedHost) { h.GuestIntegrationRef = "int-9" },
		"unknown guest 101 of integration \"\"":      func(h *BackupManagedHost) { h.GuestIntegrationRef = "" },
		"unknown guest 0 of integration":             func(h *BackupManagedHost) { h.GuestVMID = 0 },
	} {
		bad := bundle
		bad.ManagedHosts = []BackupManagedHost{bundle.ManagedHosts[0]}
		edit(&bad.ManagedHosts[0])
		if err := ValidateConfigBundle(bad); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %s", err, want)
		}
	}
	twice := bundle
	twice.ManagedHosts = []BackupManagedHost{bundle.ManagedHosts[0], merged.ManagedHosts[0]}
	if err := ValidateConfigBundle(twice); err == nil || !strings.Contains(err.Error(), "duplicate guest 101") {
		t.Errorf("one guest for two machines: %v", err)
	}
}
