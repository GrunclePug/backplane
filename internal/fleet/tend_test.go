package fleet

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

func TestTendCommandBuildersAndSanitization(t *testing.T) {
	commit := "2222222222222222222222222222222222222222"
	planHash := strings.Repeat("a", 64)

	cmd, err := BuildTendRunCmd("bp-123", commit, planHash, true, false)
	if err != nil {
		t.Fatalf("BuildTendRunCmd valid: %v", err)
	}
	for _, want := range []string{"/usr/local/bin/tend run --non-interactive --json", "--run-id", "--dot-rev", "--plan-hash", "--approve-clean"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("cmd %q missing %q", cmd, want)
		}
	}

	// skipPackages must omit --plan-hash and --approve-clean and pass --skip packages,aurlock.
	skipCmd, err := BuildTendRunCmd("bp-123", commit, planHash, true, true)
	if err != nil {
		t.Fatalf("BuildTendRunCmd skip: %v", err)
	}
	if !strings.Contains(skipCmd, "--skip packages,aurlock") || strings.Contains(skipCmd, "--plan-hash") || strings.Contains(skipCmd, "--approve-clean") {
		t.Fatalf("unexpected skipPackages cmd: %q", skipCmd)
	}

	// Reject bad operands (leading dash, traversal, short sha).
	if _, err := BuildTendDiffAURCmd("-evil", commit); err == nil {
		t.Fatal("expected rejection for leading-dash pkgbase")
	}
	if _, err := BuildTendApproveAURCmd("foo", "short", false, true); err == nil {
		t.Fatal("expected rejection for short commit")
	}
	if _, err := BuildTendCheckCmd(true, "../escape"); err == nil {
		t.Fatal("expected rejection for traversal run_id")
	}

	// StripControlChars removes ANSI escapes & control bytes while preserving newlines/tabs.
	cleaned := StripControlChars("\x1b[31m+evil\x1b[0m\x07\n\tok")
	if cleaned != "+evil\n\tok" {
		t.Fatalf("StripControlChars = %q, want %q", cleaned, "+evil\n\tok")
	}
}

func TestTendRefreshReconcileAndAURCache(t *testing.T) {
	ctx := context.Background()
	dotSHA := "1111111111111111111111111111111111111111"
	aurCommit := "2222222222222222222222222222222222222222"
	var mu sync.Mutex
	adviseCalls := 0
	var seenTendRunCmd string
	failTendRunUncertain := false
	reconcileRunID := ""

	dialer := &fakeDialer{
		fn: func(ctx context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasPrefix(cmd, ArcusBinary+" status"):
				return bpssh.ExecResult{Stdout: `{"schema_version":1,"arcus_version":"0.4.0","os_backend":"arch","sudo_probed":true,"sudo_ready":true,"state_dir":"/home/tester/.local/state/arcus","dot":{"tracked":true,"repo_root":"/home/tester/builds/dot","branch":"master","commit":"` + dotSHA + `","dirty":false},"plan":{"steps":[]},"doctor":{"issues":0}}`}, nil
			case strings.HasPrefix(cmd, "/bin/sh -s"):
				return bpssh.ExecResult{Stdout: "BRANCH=master\nLOCAL=" + dotSHA + "\nUPSTREAM=" + dotSHA + "\nDIRTY=0\nAHEAD=0\nBEHIND=0\n---LOG---\n"}, nil
			case strings.HasPrefix(cmd, TendBinary+" check"):
				rs := "null"
				if reconcileRunID != "" && strings.Contains(cmd, reconcileRunID) {
					rs = `{"schema_version":1,"tend_version":"0.1.0","run_id":"` + reconcileRunID + `","status":"completed","stages":[]}`
				}
				return bpssh.ExecResult{Stdout: `{"schema_version":1,"tend_version":"0.1.0","os_backend":"pacman","proxmox":false,"sudo_ready":true,"packages_count":3,"packages_major":1,"aur_outdated":[{"pkgbase":"foo-bin","names":["foo-bin"],"installed_version":"1.0-1","aur_version":"1.1-1","installed_commit":"` + dotSHA + `","aur_commit":"` + aurCommit + `","approved":false,"flags":[{"group":"net","text":"curl in build()"}],"clean_bump":false}],"advisories":{"reboot_required":true,"t3_restart_pending":true,"t3_have_version":"0.1.12","t3_want_version":"0.1.13"},"lock_held":false,"run_state":` + rs + `}`}, nil
			case strings.HasPrefix(cmd, TendBinary+" advise-aur"):
				adviseCalls++
				return bpssh.ExecResult{Stdout: `{"schema_version":1,"pkgbase":"foo-bin","commit":"` + aurCommit + `","command":"claude","advice":"Looks safe."}`}, nil
			case strings.HasPrefix(cmd, TendBinary+" run"):
				seenTendRunCmd = cmd
				if failTendRunUncertain {
					return bpssh.ExecResult{StartUncertain: true, Stderr: "ssh dropped"}, errors.New("connection lost")
				}
				return bpssh.ExecResult{Stdout: `{"schema_version":1,"tend_version":"0.1.0","run_id":"ok","status":"completed","stages":[]}`}, nil
			default:
				return bpssh.ExecResult{Stderr: "unexpected: " + cmd}, errors.New("unexpected")
			}
		},
	}

	st, coord, sess, _ := openFleetTestEnv(t, dialer)

	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name:                     "arch-01",
		Address:                  "192.0.2.10",
		SSHPort:                  22,
		SSHUser:                  "tester",
		Enabled:                  true,
		AllowRemoteApply:         true,
		AllowAutoApproveCleanAUR: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify SSH target change resets BOTH AllowRemoteApply AND AllowAutoApproveCleanAUR!
	retargeted, err := st.UpdateManagedHost(ctx, store.ManagedHost{
		ID:                       host.ID,
		Name:                     host.Name,
		Address:                  "192.0.2.11",
		SSHPort:                  22,
		SSHUser:                  "tester",
		Enabled:                  true,
		AllowRemoteApply:         true,
		AllowAutoApproveCleanAUR: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if retargeted.AllowRemoteApply || retargeted.AllowAutoApproveCleanAUR {
		t.Fatalf("expected target change to reset both toggles, got %+v", retargeted)
	}

	// Re-enable both on new target.
	host, err = st.UpdateManagedHost(ctx, store.ManagedHost{
		ID:                       host.ID,
		Name:                     host.Name,
		Address:                  "192.0.2.11",
		SSHPort:                  22,
		SSHUser:                  "tester",
		Enabled:                  true,
		AllowRemoteApply:         true,
		AllowAutoApproveCleanAUR: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Refresh populates both arcus AND tend snapshot columns!
	job, err := coord.EnqueueRefresh(ctx, host.ID, "admin", "", true)
	if err != nil {
		t.Fatalf("EnqueueRefresh: %v", err)
	}
	waitJobTerminal(t, st, job.ID)

	snap, err := st.GetManagedHostSnapshot(ctx, host.ID)
	if err != nil {
		t.Fatal(err)
	}
	if snap.TendVersion != "0.1.0" || !snap.TendSudoReady || snap.TendPackagesCount != 3 || snap.TendPackagesMajor != 1 || snap.TendAURCount != 1 || snap.TendAURFlagged != 1 || !snap.TendRebootRequired || !snap.TendT3RestartPending {
		t.Fatalf("unexpected tend snapshot: %+v", snap)
	}

	// 2. DeduplicatePendingAUR surfaces foo-bin.
	allHosts, err := st.ListManagedHostsWithStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pending := DeduplicatePendingAUR(allHosts)
	if len(pending) != 1 || pending[0].PkgBase != "foo-bin" || len(pending[0].Flags) != 1 {
		t.Fatalf("unexpected DeduplicatePendingAUR: %+v", pending)
	}

	// 3. AI Second Opinion caches in SQLite so 2nd call makes 0 SSH calls.
	adv1, cached1, err := coord.FetchOrRunAURAdvise(ctx, host.ID, "foo-bin", aurCommit, false)
	if err != nil || cached1 || adv1.Advice != "Looks safe." {
		t.Fatalf("first advise: entry=%+v cached=%v err=%v", adv1, cached1, err)
	}
	adv2, cached2, err := coord.FetchOrRunAURAdvise(ctx, host.ID, "foo-bin", aurCommit, false)
	if err != nil || !cached2 || adv2.Advice != "Looks safe." {
		t.Fatalf("second advise should hit cache: entry=%+v cached=%v err=%v", adv2, cached2, err)
	}
	if adviseCalls != 1 {
		t.Fatalf("expected 1 SSH advise call, got %d", adviseCalls)
	}

	// 4. Simulate SSH disconnect mid tend_run -> outcome_unknown + needs_reconcile,
	// then next Refresh automatically reconciles via --run-id!
	mu.Lock()
	failTendRunUncertain = true
	mu.Unlock()
	tJob, err := coord.EnqueueTendRun(ctx, host.ID, "admin", sess.TokenHash, "", dotSHA, false, 0)
	if err != nil {
		t.Fatalf("EnqueueTendRun: %v", err)
	}
	waitJobTerminal(t, st, tJob.ID)

	gotTJob, _ := st.GetFleetJob(ctx, tJob.ID)
	if gotTJob.Status != "outcome_unknown" || gotTJob.RunID == "" {
		t.Fatalf("expected outcome_unknown with run_id, got %+v", gotTJob)
	}
	if !strings.Contains(seenTendRunCmd, "--approve-clean") {
		t.Fatalf("expected --approve-clean in cmd: %s", seenTendRunCmd)
	}
	gotHost, _ := st.GetManagedHost(ctx, host.ID)
	if !gotHost.NeedsReconcile {
		t.Fatal("expected host.NeedsReconcile=true after outcome_unknown tend_run")
	}

	// While tend.lock is held on the host, manual ClearHostReconcile MUST fail closed!
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version: "0.1.0", OSBackend: "pacman", SudoProbed: true, SudoReady: true, LockHeld: true,
	})
	if err := st.ClearHostReconcile(ctx, host.ID); err == nil {
		t.Fatal("expected ClearHostReconcile to refuse while tend_lock_held=true")
	}

	// Next Refresh queries tend check --run-id <runID> and reconciles automatically!
	mu.Lock()
	reconcileRunID = gotTJob.RunID
	mu.Unlock()
	rJob, err := coord.EnqueueRefresh(ctx, host.ID, "admin", "", true)
	if err != nil {
		t.Fatalf("reconcile refresh: %v", err)
	}
	waitJobTerminal(t, st, rJob.ID)

	recTJob, _ := st.GetFleetJob(ctx, tJob.ID)
	recHost, _ := st.GetManagedHost(ctx, host.ID)
	if recTJob.Status != "succeeded" || recHost.NeedsReconcile {
		t.Fatalf("expected reconciled succeeded + !NeedsReconcile, got job=%s needsRec=%v", recTJob.Status, recHost.NeedsReconcile)
	}
}

func TestParseTargetAURWithAtSignInPkgBase(t *testing.T) {
	sha := strings.Repeat("a", 40)
	pkg, commit, err := ParseTargetAUR("foo@bar@" + sha)
	if err != nil {
		t.Fatalf("ParseTargetAUR failed for pkgbase containing @: %v", err)
	}
	if pkg != "foo@bar" || commit != sha {
		t.Fatalf("got pkg=%q commit=%q", pkg, commit)
	}
}

func TestFailedTendCheckMarksLockHeldAndApproveErrorSurfacesPushFailure(t *testing.T) {
	ctx := context.Background()
	dotSHA := strings.Repeat("a", 40)
	aurSHA := strings.Repeat("b", 40)

	var tendCheckBadJSON bool
	var mu sync.Mutex

	dialer := &fakeDialer{
		fn: func(_ context.Context, _ bpssh.Target, command string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
			switch {
			case strings.HasPrefix(command, ArcusBinary+" status"):
				return bpssh.ExecResult{Stdout: `{"schema_version":1,"arcus_version":"0.4.0","os_backend":"arch","sudo_probed":true,"sudo_ready":true,"state_dir":"/home/tester/.local/state/arcus","dot":{"tracked":true,"repo_root":"/home/tester/builds/dot","branch":"master","commit":"` + dotSHA + `","dirty":false},"plan":{"steps":[]},"doctor":{"issues":0}}`}, nil
			case strings.HasPrefix(command, "/bin/sh -s"):
				return bpssh.ExecResult{Stdout: "BRANCH=master\nLOCAL=" + dotSHA + "\nUPSTREAM=" + dotSHA + "\nDIRTY=0\nAHEAD=0\nBEHIND=0\n---LOG---\n"}, nil
			case strings.HasPrefix(command, TendBinary+" check"):
				mu.Lock()
				bad := tendCheckBadJSON
				mu.Unlock()
				if bad {
					return bpssh.ExecResult{Stdout: `not-json`}, nil
				}
				return bpssh.ExecResult{Stdout: `{"schema_version":1,"tend_version":"0.1.0","os_backend":"pacman","sudo_ready":true,"lock_held":false,"packages_count":0,"aur_outdated":[]}`}, nil
			case strings.HasPrefix(command, TendBinary+" approve-aur"):
				return bpssh.ExecResult{
					ExitCode: 1,
					Stdout:   `{"schema_version":1,"pkgbase":"foo","commit":"` + aurSHA + `","status":"failed","approved":true,"install_state":"failed","install_error":"makepkg failed","approvals":{"status":"push_failed","message":"remote rejected"}}`,
				}, errors.New("exit status 1")
			default:
				return bpssh.ExecResult{ExitCode: 127}, errors.New("unexpected: " + command)
			}
		},
	}

	st, coord, sess, _ := openFleetTestEnv(t, dialer)
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name:             "arch-r2",
		Address:          "192.0.2.12",
		SSHUser:          "ops",
		SSHPort:          22,
		Enabled:          true,
		AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatalf("create host: %v", err)
	}

	// 1. Initial refresh succeeds with lock_held=false.
	r1, err := coord.EnqueueRefresh(ctx, host.ID, "admin", "", true)
	if err != nil {
		t.Fatal(err)
	}
	waitJobTerminal(t, st, r1.ID)

	// 2. Next refresh has arcus succeed but tend check returns invalid JSON ->
	// tend_lock_held MUST flip to true (unknown/fail-closed)!
	mu.Lock()
	tendCheckBadJSON = true
	mu.Unlock()
	r2, err := coord.EnqueueRefresh(ctx, host.ID, "admin", "", false)
	if err != nil {
		t.Fatal(err)
	}
	waitJobTerminal(t, st, r2.ID)
	snap, err := st.GetManagedHostSnapshot(ctx, host.ID)
	if err != nil || !snap.TendLockHeld {
		t.Fatalf("expected TendLockHeld=true after failed tend check, got snap=%+v err=%v", snap, err)
	}

	// 3. Failed approve-aur job still surfaces both install_error AND dot-push push_failed!
	mu.Lock()
	tendCheckBadJSON = false
	mu.Unlock()
	aJob, err := coord.EnqueueAURApprove(ctx, host.ID, "admin", sess.TokenHash, "foo", aurSHA, false, true)
	if err != nil {
		t.Fatal(err)
	}
	waitJobTerminal(t, st, aJob.ID)
	gotA, _ := st.GetFleetJob(ctx, aJob.ID)
	if gotA.Status != "failed" || !strings.Contains(gotA.ErrorText, "makepkg failed") || !strings.Contains(gotA.ErrorText, "push_failed") {
		t.Fatalf("expected failed approve job with both install_error and push_failed, got status=%s err=%q", gotA.Status, gotA.ErrorText)
	}

	// 4. Advancing Arcus checked_at on a tend host via UpsertManagedHostSnapshot
	//    invalidates cached tend_lock_held=0 until a fresh tend check succeeds,
	//    so ClearHostReconcile cannot clear using a stale unlocked observation.
	if err := st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:  "0.1.0",
		LockHeld: false,
		TendJSON: `{"schema_version":1,"tend_version":"0.1.0","lock_held":false}`,
	}); err != nil {
		t.Fatal(err)
	}
	unkJob, err := st.CreateFleetJob(ctx, store.FleetJob{
		HostID: host.ID,
		Kind:   "tend_run",
		Status: "running",
		Actor:  "admin",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteFleetJob(ctx, unkJob.ID, store.FleetJobCompletion{
		Status:    "outcome_unknown",
		ErrorText: "disconnected",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID:    host.ID,
		CheckedAt: time.Now().UTC().Add(time.Minute),
		Reachable: true,
		Busy:      false,
	}, host.ConfigVersion); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearHostReconcile(ctx, host.ID); err == nil {
		t.Fatal("expected ClearHostReconcile to fail closed when tend_lock_held was invalidated by Arcus refresh")
	}
	if err := st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, store.TendSnapshotUpdate{
		Version:  "0.1.0",
		LockHeld: false,
		TendJSON: `{"schema_version":1,"tend_version":"0.1.0","lock_held":false}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearHostReconcile(ctx, host.ID); err != nil {
		t.Fatalf("expected ClearHostReconcile to succeed after fresh tend check, got %v", err)
	}
}
