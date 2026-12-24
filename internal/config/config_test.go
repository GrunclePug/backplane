package config

import (
	"path/filepath"
	"testing"
	"time"
)

func TestLoadDefaultsAndStrictBool(t *testing.T) {
	t.Setenv("BACKPLANE_DEMO_SEED", "")
	t.Setenv("BACKPLANE_SECURE_COOKIES", "")

	cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("load default config: %v", err)
	}
	if cfg.DemoSeed {
		t.Fatal("expected DemoSeed default to be false")
	}
	if cfg.SecureCookies {
		t.Fatal("expected SecureCookies default to be false")
	}

	t.Setenv("BACKPLANE_DEMO_SEED", "maybe")
	if _, err := Load(filepath.Join(t.TempDir(), "nonexistent.env")); err == nil {
		t.Fatal("expected strict error on invalid boolean BACKPLANE_DEMO_SEED=maybe")
	}
}

func TestBackupConfigDefaultsAndBounds(t *testing.T) {
	t.Setenv("BACKPLANE_DB_PATH", "/var/lib/backplane/backplane.db")
	t.Setenv("BACKPLANE_BACKUP_DIR", "")
	t.Setenv("BACKPLANE_BACKUP_INTERVAL", "")
	t.Setenv("BACKPLANE_BACKUP_KEEP", "")

	cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.BackupKeep != 7 {
		t.Fatalf("expected BackupKeep=7, got %d", cfg.BackupKeep)
	}
	if got := cfg.ResolvedBackupDir(); got != "/var/lib/backplane/backups" {
		t.Fatalf("unexpected ResolvedBackupDir: %q", got)
	}

	// Zero interval disables automatic snapshots cleanly.
	t.Setenv("BACKPLANE_BACKUP_INTERVAL", "0")
	if _, err := Load(filepath.Join(t.TempDir(), "nonexistent.env")); err != nil {
		t.Fatalf("expected interval=0 to be valid, got: %v", err)
	}

	// Below 5m should fail validation.
	t.Setenv("BACKPLANE_BACKUP_INTERVAL", "1m")
	if _, err := Load(filepath.Join(t.TempDir(), "nonexistent.env")); err == nil {
		t.Fatal("expected error for BACKPLANE_BACKUP_INTERVAL=1m")
	}

	t.Setenv("BACKPLANE_BACKUP_INTERVAL", "24h")
	t.Setenv("BACKPLANE_BACKUP_KEEP", "0")
	if _, err := Load(filepath.Join(t.TempDir(), "nonexistent.env")); err == nil {
		t.Fatal("expected error for BACKPLANE_BACKUP_KEEP=0")
	}
}

func TestHealthURL(t *testing.T) {
	cases := map[string]string{
		"":                "http://127.0.0.1:8080/healthz",
		":8080":           "http://127.0.0.1:8080/healthz",
		"0.0.0.0:10003":   "http://127.0.0.1:10003/healthz",
		"127.0.0.1:9090":  "http://127.0.0.1:9090/healthz",
		"[::]:10003":      "http://[::1]:10003/healthz",
		"[::1]:8080":      "http://[::1]:8080/healthz",
		"192.0.2.10:8080": "http://192.0.2.10:8080/healthz",
	}
	for in, want := range cases {
		got, err := HealthURL(in)
		if err != nil || got != want {
			t.Fatalf("HealthURL(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	if _, err := HealthURL("not-a-host-port"); err == nil {
		t.Fatal("expected error for invalid listen address")
	}
}

func TestFleetSSHConfigValidation(t *testing.T) {
	t.Setenv("BACKPLANE_SSH_KEY_PATH", "")
	t.Setenv("BACKPLANE_SSH_KNOWN_HOSTS", "")
	t.Setenv("BACKPLANE_SSH_DIAL_TIMEOUT", "")
	t.Setenv("BACKPLANE_FLEET_POLL_INTERVAL", "")
	t.Setenv("BACKPLANE_FLEET_READ_CONCURRENCY", "")
	t.Setenv("BACKPLANE_FLEET_UPDATE_AT", "")
	t.Setenv("BACKPLANE_INSECURE_LOCAL_FLEET", "")

	cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("load default fleet config: %v", err)
	}
	if cfg.FleetConfigured() {
		t.Fatal("expected FleetConfigured=false when SSH key path is empty")
	}
	if cfg.FleetMutationTransportAllowed() {
		t.Fatal("expected FleetMutationTransportAllowed=false by default")
	}
	if cfg.FleetReadConcurrency != 4 || cfg.FleetPollInterval != time.Hour || cfg.FleetUpdateAt != 4*time.Hour {
		t.Fatalf("unexpected defaults: concurrency=%d poll=%v update at=%v", cfg.FleetReadConcurrency, cfg.FleetPollInterval, cfg.FleetUpdateAt)
	}

	// Setting key path without known_hosts must fail closed.
	t.Setenv("BACKPLANE_SSH_KEY_PATH", "/ssh/id_ed25519")
	if _, err := Load(filepath.Join(t.TempDir(), "nonexistent.env")); err == nil {
		t.Fatal("expected error when BACKPLANE_SSH_KEY_PATH is set without BACKPLANE_SSH_KNOWN_HOSTS")
	}

	t.Setenv("BACKPLANE_SSH_KNOWN_HOSTS", "/ssh/known_hosts")
	cfg, err = Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("expected valid SSH config, got: %v", err)
	}
	if !cfg.FleetConfigured() {
		t.Fatal("expected FleetConfigured=true when both key and known_hosts are set")
	}

	t.Setenv("BACKPLANE_FLEET_POLL_INTERVAL", "30s")
	if _, err := Load(filepath.Join(t.TempDir(), "nonexistent.env")); err == nil {
		t.Fatal("expected error when BACKPLANE_FLEET_POLL_INTERVAL is below 1m")
	}
	t.Setenv("BACKPLANE_FLEET_POLL_INTERVAL", "5m")
	t.Setenv("BACKPLANE_INSECURE_LOCAL_FLEET", "true")
	cfg, err = Load(filepath.Join(t.TempDir(), "nonexistent.env"))
	if err != nil {
		t.Fatalf("expected valid poll interval and dev override, got: %v", err)
	}
	if !cfg.FleetMutationTransportAllowed() {
		t.Fatal("expected FleetMutationTransportAllowed=true with BACKPLANE_INSECURE_LOCAL_FLEET=true")
	}
}

func TestFleetUpdateAt(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"00:00": 0,
		"02:30": 2*time.Hour + 30*time.Minute,
		"23:59": 23*time.Hour + 59*time.Minute,
	} {
		t.Setenv("BACKPLANE_FLEET_UPDATE_AT", in)
		cfg, err := Load(filepath.Join(t.TempDir(), "nonexistent.env"))
		if err != nil || cfg.FleetUpdateAt != want {
			t.Errorf("%q: got %v, %v, want %v", in, cfg.FleetUpdateAt, err, want)
		}
	}
	for _, in := range []string{"4", "24:00", "04:60", "4am"} {
		t.Setenv("BACKPLANE_FLEET_UPDATE_AT", in)
		if _, err := Load(filepath.Join(t.TempDir(), "nonexistent.env")); err == nil {
			t.Errorf("%q: expected an error", in)
		}
	}
}
