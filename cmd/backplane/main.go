package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
	var (
		envFile      string
		showVersion  bool
		healthcheck  bool
		demoFlag     bool
		addrFlag     string
		dbFlag       string
		reset2FAUser string
	)
	flag.StringVar(&envFile, "env", ".env", "path to optional .env file")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.BoolVar(&healthcheck, "healthcheck", false, "probe the running instance /healthz endpoint and exit 0 if healthy")
	flag.BoolVar(&demoFlag, "demo", false, "seed sample demo rack, simulator, and IPAM data on an empty database")
	flag.StringVar(&addrFlag, "addr", "", "override listen address (e.g. :8080)")
	flag.StringVar(&dbFlag, "db", "", "override SQLite database path")
	flag.StringVar(&reset2FAUser, "reset-2fa", "", "disable 2FA and revoke all sessions for the named administrator, then exit")
	flag.Parse()

	if showVersion {
		fmt.Println(Version)
		return
	}
	if healthcheck {
		if err := runHealthcheck(envFile, addrFlag); err != nil {
			fmt.Fprintf(os.Stderr, "backplane: unhealthy: %v\n", err)
			os.Exit(1)
		}
		return
	}

	cfg, err := config.Load(envFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "backplane: config error: %v\n", err)
		os.Exit(1)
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
		fmt.Fprintf(os.Stderr, "backplane: invalid config: %v\n", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		logger.Error("open store", "err", err)
		os.Exit(1)
	}
	defer func() { _ = st.Close() }()

	if reset2FAUser != "" {
		if err := st.ResetUser2FA(ctx, reset2FAUser); err != nil {
			fmt.Fprintf(os.Stderr, "backplane: reset-2fa %q: %v\n", reset2FAUser, err)
			os.Exit(1)
		}
		fmt.Printf("backplane: 2FA disabled and all sessions revoked for user %q\n", reset2FAUser)
		return
	}

	if err := st.SeedBuiltins(ctx); err != nil {
		logger.Error("seed builtin templates", "err", err)
		os.Exit(1)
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
			os.Exit(1)
		}
	}

	broker := events.NewBroker()
	live := integrations.NewLiveStore()
	intMgr := integrations.NewManager(st, live, broker, logger, cfg.PollInterval)
	probeRunner := monitor.NewRunner(st, broker, logger, cfg.ProbeInterval, cfg.HistoryRetention)
	intMgr.SetStateChangeHandler(probeRunner.HandleIntegrationStateChange)

	var sshDialer bpssh.Dialer
	if cfg.FleetConfigured() {
		client, err := bpssh.NewClient(cfg.SSHKeyPath, cfg.SSHKnownHosts, cfg.SSHDialTimeout)
		if err != nil {
			logger.Error("configure fleet ssh", "err", err)
			os.Exit(1)
		}
		sshDialer = client
	}
	fleetCoord := fleet.NewCoordinator(cfg, st, sshDialer, broker, logger)
	if err := fleetCoord.RecoverOrphans(ctx); err != nil {
		logger.Error("recover orphaned fleet jobs", "err", err)
		os.Exit(1)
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

	select {
	case <-ctx.Done():
		logger.Info("shutting down gracefully")
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server failed", "err", err)
			stop()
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
