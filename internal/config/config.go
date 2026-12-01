// Package config loads and validates runtime settings from flags and environment.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// Config holds all validated application settings.
type Config struct {
	Addr             string
	DBPath           string
	LogLevel         slog.Level
	SecureCookies    bool
	SessionTTL       time.Duration
	AdminUser        string
	AdminPassword    string
	PollInterval     time.Duration
	ProbeInterval    time.Duration
	ProbeTimeout     time.Duration
	HistoryRetention time.Duration
	DemoSeed         bool
}

// Load reads envFile (if present; missing is ignored) and environment variables,
// then validates the resulting configuration.
func Load(envFile string) (Config, error) {
	if envFile != "" {
		if err := godotenv.Load(envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return Config{}, fmt.Errorf("load env file %s: %w", envFile, err)
		}
	}

	cfg := Config{
		Addr:          envOr("BACKPLANE_ADDR", ":8080"),
		DBPath:        envOr("BACKPLANE_DB_PATH", "data/backplane.db"),
		AdminUser:     strings.TrimSpace(os.Getenv("BACKPLANE_ADMIN_USER")),
		AdminPassword: os.Getenv("BACKPLANE_ADMIN_PASSWORD"),
	}

	var err error
	if cfg.SecureCookies, err = envBool("BACKPLANE_SECURE_COOKIES", false); err != nil {
		return Config{}, err
	}
	if cfg.DemoSeed, err = envBool("BACKPLANE_DEMO_SEED", false); err != nil {
		return Config{}, err
	}
	if cfg.LogLevel, err = parseLogLevel(envOr("BACKPLANE_LOG_LEVEL", "info")); err != nil {
		return Config{}, err
	}
	if cfg.SessionTTL, err = envDuration("BACKPLANE_SESSION_TTL", 168*time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.PollInterval, err = envDuration("BACKPLANE_POLL_INTERVAL", 15*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ProbeInterval, err = envDuration("BACKPLANE_PROBE_INTERVAL", 30*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ProbeTimeout, err = envDuration("BACKPLANE_PROBE_TIMEOUT", 5*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.HistoryRetention, err = envDuration("BACKPLANE_HISTORY_RETENTION", 168*time.Hour); err != nil {
		return Config{}, err
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks bounds and pairing rules on Config.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Addr) == "" {
		return errors.New("BACKPLANE_ADDR must not be empty")
	}
	if strings.TrimSpace(c.DBPath) == "" {
		return errors.New("BACKPLANE_DB_PATH must not be empty")
	}
	if c.SessionTTL < 5*time.Minute {
		return errors.New("BACKPLANE_SESSION_TTL must be at least 5m")
	}
	if c.PollInterval < 2*time.Second {
		return errors.New("BACKPLANE_POLL_INTERVAL must be at least 2s")
	}
	if c.ProbeInterval < 2*time.Second {
		return errors.New("BACKPLANE_PROBE_INTERVAL must be at least 2s")
	}
	if c.ProbeTimeout < 500*time.Millisecond {
		return errors.New("BACKPLANE_PROBE_TIMEOUT must be at least 500ms")
	}
	if c.HistoryRetention < time.Hour {
		return errors.New("BACKPLANE_HISTORY_RETENTION must be at least 1h")
	}
	if (c.AdminUser == "") != (c.AdminPassword == "") {
		return errors.New("BACKPLANE_ADMIN_USER and BACKPLANE_ADMIN_PASSWORD must both be set or both empty")
	}
	if c.AdminPassword != "" && len(c.AdminPassword) < 8 {
		return errors.New("BACKPLANE_ADMIN_PASSWORD must be at least 8 characters")
	}
	return nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) (bool, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("invalid %s=%q: %w", key, v, err)
	}
	return b, nil
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: %w", key, v, err)
	}
	return d, nil
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("invalid BACKPLANE_LOG_LEVEL=%q (expected debug, info, warn, or error)", raw)
	}
}
