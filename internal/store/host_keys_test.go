package store

import (
	"path/filepath"
	"testing"
)

const (
	hostKeyA = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"
	hostKeyB = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICAhIiMkJSYnKCkqKywtLi8wMTIzNDU2Nzg5Ojs8PT4/"
)

// The upgrade keeps existing machines, and the version before it can still use the database.
func TestUpgradeToHostKeys(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bp.db")
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	before := nightlyHost(t, st, "server")
	for _, q := range []string{`ALTER TABLE managed_hosts DROP COLUMN host_key`, `PRAGMA user_version = 15`} {
		if _, err := st.write.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if st, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	after := getHost(t, st, before.ID)
	if after.HostKey != "" || after.Name != "server" || !after.AllowRemoteApply || after.AutoUpdateSince == nil || after.ConfigVersion != before.ConfigVersion {
		t.Errorf("after the upgrade: %+v", after)
	}
	if _, err := st.GetManagedHostSnapshot(ctx, before.ID); err != nil {
		t.Errorf("the last check is gone: %v", err)
	}
	if _, err := st.write.ExecContext(ctx, `INSERT INTO managed_hosts (name, address, ssh_port, ssh_user) VALUES ('old', '192.0.2.3', 22, 'ops')`); err != nil {
		t.Errorf("a statement of the version before: %v", err)
	}
}

func TestSaveHostKey(t *testing.T) {
	st := openTestStore(t)
	h := nightlyHost(t, st, "server")
	save := func(version int64, key, want string) {
		t.Helper()
		if err := st.SaveHostKey(t.Context(), h.ID, version, key); err != nil {
			t.Fatal(err)
		}
		if got := getHost(t, st, h.ID); got.HostKey != want || got.ConfigVersion != h.ConfigVersion {
			t.Errorf("key %q, version %d", got.HostKey, got.ConfigVersion)
		}
	}
	save(h.ConfigVersion-1, hostKeyA, "") // checked before the settings changed
	save(h.ConfigVersion, hostKeyA, hostKeyA)
	save(h.ConfigVersion, hostKeyB, hostKeyA)

	h.Address = "192.0.2.44"
	if moved, err := st.UpdateManagedHost(t.Context(), h); err != nil || moved.HostKey != hostKeyA {
		t.Errorf("after a new address: %q, %v", moved.HostKey, err)
	}
}

func TestExportIncludesHostKeys(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)
	h := nightlyHost(t, st, "with")
	if err := st.SaveHostKey(ctx, h.ID, h.ConfigVersion, hostKeyA); err != nil {
		t.Fatal(err)
	}
	nightlyHost(t, st, "without")
	bundle, err := st.ExportConfig(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	to := openTestStore(t)
	if _, err := to.ImportConfig(ctx, bundle, ImportModeReplace); err != nil {
		t.Fatal(err)
	}
	hosts, err := to.ListManagedHosts(ctx)
	if err != nil || len(hosts) != 2 || hosts[0].HostKey != hostKeyA || hosts[1].HostKey != "" {
		t.Errorf("imported %+v, %v", hosts, err)
	}

	bundle.ManagedHosts[0].HostKey = "ssh-ed25519 nonsense"
	if _, err := to.ImportConfig(ctx, bundle, ImportModeReplace); err == nil {
		t.Error("a broken host key was imported")
	}
}
