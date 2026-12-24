package store

import (
	"fmt"
	"path/filepath"
	"testing"
)

const (
	hostKeyA = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"
	hostKeyB = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICAhIiMkJSYnKCkqKywtLi8wMTIzNDU2Nzg5Ojs8PT4/"
)

// The upgrade keeps existing machines, and the version before it can still use the database.
func TestUpgradeToHostKeys(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bp.db")
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	before := nightlyHost(t, st, "server")
	stepBack(t, st, 15)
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
	t.Parallel()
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
	t.Parallel()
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

// Until this upgrade, Backplane started arcus from /usr/local/bin only, so that's where it was.
func TestUpgradeToArcusPath(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bp.db")
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{} // by the version of arcus
	for i, version := range []string{"", "0.23.4"} {
		h, err := st.CreateManagedHost(ctx, ManagedHost{Name: "host" + version, Address: fmt.Sprintf("192.0.2.%d", i+1), SSHUser: "ops", Enabled: true, AllowRemoteApply: true})
		if err != nil {
			t.Fatal(err)
		}
		ids[version] = h.ID
		if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{HostID: h.ID, Reachable: true, ArcusVersion: version, SudoProbed: version != "", SudoReady: version != ""}, h.ConfigVersion); err != nil {
			t.Fatal(err)
		}
	}
	stepBack(t, st, 16)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if st, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for version, want := range map[string]string{"": "", "0.23.4": "/usr/local/bin/arcus"} {
		s, err := st.GetManagedHostSnapshot(ctx, ids[version])
		if err != nil || s.ArcusBin != want || s.SudoReady != (version != "") {
			t.Errorf("with arcus %q: it is at %q, sudo ready %v, %v", version, s.ArcusBin, s.SudoReady, err)
		}
	}
	// The next check finds it there, and what is known about its sudo rule stays.
	if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{HostID: ids["0.23.4"], Reachable: true, ArcusVersion: "0.23.4", ArcusBin: "/usr/local/bin/arcus"}, 0); err != nil {
		t.Fatal(err)
	}
	if s, _ := st.GetManagedHostSnapshot(ctx, ids["0.23.4"]); !s.SudoProbed || !s.SudoReady {
		t.Errorf("the check after the upgrade forgot the sudo rule: %+v", s)
	}
}
