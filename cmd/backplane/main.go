package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/monitor"
	"github.com/grunclepug/backplane/internal/server"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

// Version is set at release build time via -ldflags "-X main.Version=...".
var Version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		os.Exit(runMCP(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run is the whole program behind main. It returns the process exit status
// so deferred cleanup (store close, goroutine drain) always runs first.
func run(parent context.Context, args []string, stdout, stderr io.Writer) int {
	var (
		envFile      string
		showVersion  bool
		healthcheck  bool
		demoFlag     bool
		addrFlag     string
		dbFlag       string
		reset2FAUser string
	)
	fs := flag.NewFlagSet("backplane", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&envFile, "env", ".env", "path to optional .env file")
	fs.BoolVar(&showVersion, "version", false, "print version and exit")
	fs.BoolVar(&healthcheck, "healthcheck", false, "probe the running instance /healthz endpoint and exit 0 if healthy")
	fs.BoolVar(&demoFlag, "demo", false, "seed sample demo rack, simulator, and IPAM data on an empty database")
	fs.StringVar(&addrFlag, "addr", "", "override listen address (e.g. :8080)")
	fs.StringVar(&dbFlag, "db", "", "override SQLite database path")
	fs.StringVar(&reset2FAUser, "reset-2fa", "", "disable 2FA and revoke all sessions and API tokens of the named administrator, then exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if showVersion {
		_, _ = fmt.Fprintln(stdout, Version)
		return 0
	}
	if healthcheck {
		if err := runHealthcheck(envFile, addrFlag); err != nil {
			_, _ = fmt.Fprintf(stderr, "backplane: unhealthy: %v\n", err)
			return 1
		}
		return 0
	}

	cfg, err := config.Load(envFile)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "backplane: config error: %v\n", err)
		return 1
	}
	if demoFlag {
		cfg.DemoSeed = true
	}
	if addrFlag != "" {
		cfg.Addr = addrFlag
	}
	if dbFlag != "" {
		cfg.DBPath = dbFlag
	}
	if err := cfg.Validate(); err != nil {
		_, _ = fmt.Fprintf(stderr, "backplane: invalid config: %v\n", err)
		return 1
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	// stop cancels every background worker: on a signal (parent) or when the
	// HTTP listener fails.
	ctx, stop := context.WithCancel(parent)
	defer stop()

	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		logger.Error("open store", "err", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	if reset2FAUser != "" {
		if err := st.ResetUser2FA(ctx, reset2FAUser); err != nil {
			_, _ = fmt.Fprintf(stderr, "backplane: reset-2fa %q: %v\n", reset2FAUser, err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "backplane: 2FA disabled and all sessions and API tokens revoked for user %q\n", reset2FAUser)
		return 0
	}

	if err := st.SeedBuiltins(ctx); err != nil {
		logger.Error("seed builtin templates", "err", err)
		return 1
	}
	if cfg.DemoSeed {
		if err := st.SeedDemoData(ctx); err != nil {
			logger.Warn("seed demo data", "err", err)
		}
	}

	// Optional first-run admin bootstrap from env variables.
	if cfg.AdminUser != "" && cfg.AdminPassword != "" {
		if _, err := st.CreateInitialUser(ctx, cfg.AdminUser, cfg.AdminPassword); err == nil {
			logger.Info("bootstrapped initial admin user", "user", cfg.AdminUser)
		} else if !errors.Is(err, store.ErrSetupComplete) {
			logger.Error("bootstrap admin user", "err", err)
			return 1
		}
	}

	broker := events.NewBroker()
	live := integrations.NewLiveStore()
	intMgr := integrations.NewManager(st, live, broker, logger, cfg.PollInterval)
	probeRunner := monitor.NewRunner(st, broker, logger, cfg.ProbeInterval, cfg.HistoryRetention)
	intMgr.SetPollHandler(probeRunner.HandleIntegrationPoll)

	var sshDialer bpssh.Dialer
	if cfg.FleetConfigured() {
		client, err := bpssh.NewClient(cfg.SSHKeyPath, cfg.SSHKnownHosts, cfg.SSHDialTimeout)
		if err != nil {
			logger.Error("configure fleet ssh", "err", err)
			return 1
		}
		sshDialer = client
	}
	fleetCoord := fleet.NewCoordinator(cfg, st, sshDialer, broker, logger)
	if err := fleetCoord.RecoverOrphans(ctx); err != nil {
		logger.Error("recover orphaned fleet jobs", "err", err)
		return 1
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		intMgr.Start(ctx)
	}()
	go func() {
		defer wg.Done()
		probeRunner.Start(ctx)
	}()
	go func() {
		defer wg.Done()
		fleetCoord.Start(ctx)
	}()
	if backupDir := cfg.ResolvedBackupDir(); backupDir != "" && cfg.BackupInterval > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st.RunSnapshotLoop(ctx, backupDir, cfg.BackupInterval, cfg.BackupKeep, logger)
		}()
	}

	srv := server.New(cfg, st, intMgr, probeRunner, broker, logger, Version)
	srv.SetFleet(fleetCoord)
	wg.Add(1)
	go func() {
		defer wg.Done()
		srv.RunDaily(ctx)
	}()
	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      0, // SSE streams are long-lived
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("backplane listening", "addr", cfg.Addr, "version", Version, "db", cfg.DBPath, "demo", cfg.DemoSeed, "fleet_ssh", cfg.FleetConfigured())
		errCh <- httpSrv.ListenAndServe()
	}()

	code := 0
	select {
	case <-ctx.Done():
		logger.Info("shutting down gracefully")
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server failed", "err", err)
			code = 1
		}
	}

	// Stop admitting/starting queued fleet mutations and close SSE streams BEFORE httpSrv.Shutdown.
	fleetCoord.StopAdmission()
	broker.Close()
	stop()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Error("http shutdown", "err", err)
	}
	// Drain any already-running fleet mutations cleanly before closing SQLite.
	fleetCoord.Shutdown()
	wg.Wait()
	return code
}

func runHealthcheck(envFile, addrOverride string) error {
	addr := addrOverride
	if addr == "" {
		if cfg, err := config.Load(envFile); err == nil {
			addr = cfg.Addr
		} else {
			addr = os.Getenv("BACKPLANE_ADDR")
		}
	}
	u, err := config.HealthURL(addr)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(u)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned %s", u, resp.Status)
	}
	return nil
}
