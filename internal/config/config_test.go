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
