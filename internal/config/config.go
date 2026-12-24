// Package config loads and validates runtime settings from flags and environment.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// Config holds all validated application settings.
type Config struct {
	Addr                 string
	DBPath               string
	LogLevel             slog.Level
	SecureCookies        bool
	InsecureLocalFleet   bool
	SessionTTL           time.Duration
	AdminUser            string
	AdminPassword        string
	PollInterval         time.Duration
	ProbeInterval        time.Duration
	ProbeTimeout         time.Duration
	HistoryRetention     time.Duration
	DemoSeed             bool
	BackupDir            string
	BackupInterval       time.Duration
	BackupKeep           int
	SSHKeyPath           string
	SSHKnownHosts        string
	SSHDialTimeout       time.Duration
	FleetPollInterval    time.Duration
	FleetUpdateAt        time.Duration // when the nightly window opens, counted from local midnight
	FleetReadConcurrency int
	TrustedProxies       []netip.Prefix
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
		BackupDir:     strings.TrimSpace(os.Getenv("BACKPLANE_BACKUP_DIR")),
		SSHKeyPath:    strings.TrimSpace(os.Getenv("BACKPLANE_SSH_KEY_PATH")),
		SSHKnownHosts: strings.TrimSpace(os.Getenv("BACKPLANE_SSH_KNOWN_HOSTS")),
	}

	var err error
	if cfg.SecureCookies, err = envBool("BACKPLANE_SECURE_COOKIES", false); err != nil {
		return Config{}, err
	}
	if cfg.InsecureLocalFleet, err = envBool("BACKPLANE_INSECURE_LOCAL_FLEET", false); err != nil {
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
	if cfg.BackupInterval, err = envDuration("BACKPLANE_BACKUP_INTERVAL", 24*time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.BackupKeep, err = envInt("BACKPLANE_BACKUP_KEEP", 7); err != nil {
		return Config{}, err
	}
	if cfg.SSHDialTimeout, err = envDuration("BACKPLANE_SSH_DIAL_TIMEOUT", 10*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.FleetPollInterval, err = envDuration("BACKPLANE_FLEET_POLL_INTERVAL", time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.FleetUpdateAt, err = envClock("BACKPLANE_FLEET_UPDATE_AT", 4*time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.FleetReadConcurrency, err = envInt("BACKPLANE_FLEET_READ_CONCURRENCY", 4); err != nil {
		return Config{}, err
	}
	if cfg.TrustedProxies, err = parseTrustedProxies(os.Getenv("BACKPLANE_TRUSTED_PROXIES")); err != nil {
		return Config{}, err
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// FleetConfigured reports whether SSH credentials are configured for remote arcus operations.
func (c Config) FleetConfigured() bool {
	return strings.TrimSpace(c.SSHKeyPath) != "" && strings.TrimSpace(c.SSHKnownHosts) != ""
}

// FleetMutationTransportAllowed reports whether session cookies are protected by HTTPS
// (BACKPLANE_SECURE_COOKIES=true) or the explicit dev override BACKPLANE_INSECURE_LOCAL_FLEET=true is set.
func (c Config) FleetMutationTransportAllowed() bool {
	return c.SecureCookies || c.InsecureLocalFleet
}

// HealthURL converts a configured listen address (e.g. ":8080", "0.0.0.0:10003",
// "[::]:8080", "127.0.0.1:8080") into a loopback HTTP /healthz URL.
func HealthURL(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = ":8080"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if port == "" {
		return "", fmt.Errorf("listen address %q missing port", addr)
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz", nil
}

// ResolvedBackupDir returns the directory used for local SQLite snapshots.
// When BACKPLANE_BACKUP_DIR is empty, file-backed databases store snapshots in <db-dir>/backups.
func (c Config) ResolvedBackupDir() string {
	if strings.TrimSpace(c.BackupDir) != "" {
		return filepath.Clean(strings.TrimSpace(c.BackupDir))
	}
	if c.DBPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(c.DBPath), "backups")
}

// Validate checks bounds and pairing rules on Config.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Addr) == "" {
		return errors.New("BACKPLANE_ADDR must not be empty")
	}
	if strings.TrimSpace(c.DBPath) == "" {
		return errors.New("BACKPLANE_DB_PATH must not be empty")
	}
	if c.DBPath == ":memory:" || strings.HasPrefix(c.DBPath, "file:") {
		return errors.New("BACKPLANE_DB_PATH must be a plain file path, not :memory: or a file: URI")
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
	if c.BackupInterval < 0 || (c.BackupInterval > 0 && c.BackupInterval < 5*time.Minute) {
		return errors.New("BACKPLANE_BACKUP_INTERVAL must be 0 (disabled) or at least 5m")
	}
	if c.BackupKeep < 1 || c.BackupKeep > 365 {
		return errors.New("BACKPLANE_BACKUP_KEEP must be between 1 and 365")
	}
	if (c.AdminUser == "") != (c.AdminPassword == "") {
		return errors.New("BACKPLANE_ADMIN_USER and BACKPLANE_ADMIN_PASSWORD must both be set or both empty")
	}
	if c.AdminPassword != "" && len(c.AdminPassword) < 8 {
		return errors.New("BACKPLANE_ADMIN_PASSWORD must be at least 8 characters")
	}
	if strings.TrimSpace(c.SSHKeyPath) != "" && strings.TrimSpace(c.SSHKnownHosts) == "" {
		return errors.New("BACKPLANE_SSH_KNOWN_HOSTS is required when BACKPLANE_SSH_KEY_PATH is set")
	}
	if c.SSHDialTimeout < time.Second {
		return errors.New("BACKPLANE_SSH_DIAL_TIMEOUT must be at least 1s")
	}
	if c.FleetPollInterval < 0 || (c.FleetPollInterval > 0 && c.FleetPollInterval < time.Minute) {
		return errors.New("BACKPLANE_FLEET_POLL_INTERVAL must be 0 (disabled) or at least 1m")
	}
	if c.FleetReadConcurrency < 1 || c.FleetReadConcurrency > 32 {
		return errors.New("BACKPLANE_FLEET_READ_CONCURRENCY must be between 1 and 32")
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

func envClock(key string, fallback time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback, nil
	}
	t, err := time.Parse("15:04", v)
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: use a 24-hour time such as 04:00", key, v)
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

func envInt(key string, fallback int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: %w", key, v, err)
	}
	return n, nil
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

func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]netip.Prefix, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.Contains(p, "/") {
			pref, err := netip.ParsePrefix(p)
			if err != nil {
				return nil, fmt.Errorf("invalid BACKPLANE_TRUSTED_PROXIES CIDR %q: %w", p, err)
			}
			out = append(out, pref)
			continue
		}
		addr, err := netip.ParseAddr(p)
		if err != nil {
			return nil, fmt.Errorf("invalid BACKPLANE_TRUSTED_PROXIES IP %q: %w", p, err)
		}
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}
