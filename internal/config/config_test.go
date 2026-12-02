package config

import (
	"path/filepath"
	"testing"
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
