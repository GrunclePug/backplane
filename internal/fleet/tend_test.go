package fleet

import (
	"context"
	"encoding/json"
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

	// Schema v1 must be refused by BuildTendRunCmd and BuildTendRestartServiceCmd (K3).
	if _, err := BuildTendRunCmd(TendBinaryLocal, TendRunOptions{
		SchemaVersion: 1,
		RunID:         "bp-123",
		DotRev:        commit,
		Features:      TendFeatures{Packages: true, Dotfiles: true, Arcus: true},
	}); err == nil {
		t.Fatal("expected BuildTendRunCmd to reject Schema v1")
	}
	if _, err := BuildTendRestartServiceCmd(TendBinaryLocal, 1, "t3code"); err == nil {
		t.Fatal("expected BuildTendRestartServiceCmd to reject Schema v1")
	}

	// Schema v2 full run on tend 0.3.0+ with ApplySafeArcus passes --apply-safe-arcus.
	v3Cmd, err := BuildTendRunCmd(TendBinaryPackage, TendRunOptions{
		SchemaVersion:  2,
		TendVersion:    "0.3.0",
		RunID:          "bp-123",
		Mode:           "full",
		DotRev:         commit,
		ApproveClean:   true,
		ApplySafeArcus: true,
		Features:       TendFeatures{Packages: true, Dotfiles: true, Arcus: true, AUR: "aurlock"},
	})
	if err != nil {
		t.Fatalf("BuildTendRunCmd v0.3.0 valid: %v", err)
	}
	for _, want := range []string{"/usr/bin/tend run --non-interactive --json", "--run-id", "--dot-rev", "--apply-safe-arcus", "--approve-clean"} {
		if !strings.Contains(v3Cmd, want) {
			t.Errorf("cmd %q missing %q", v3Cmd, want)
		}
	}

	// Schema v2 on tend 0.2.x omits --apply-safe-arcus to avoid unknown-flag errors during upgrade rollout.
	v2OldCmd, err := BuildTendRunCmd(TendBinaryPackage, TendRunOptions{
		SchemaVersion:  2,
		TendVersion:    "0.2.2",
		RunID:          "bp-124",
		Mode:           "full",
		DotRev:         commit,
		ApplySafeArcus: true,
		Features:       TendFeatures{Packages: true, Dotfiles: true, Arcus: true},
	})
	if err != nil {
		t.Fatalf("BuildTendRunCmd v0.2.2 valid: %v", err)
	}
	if strings.Contains(v2OldCmd, "--apply-safe-arcus") {
		t.Fatalf("v0.2.2 must not receive --apply-safe-arcus: %q", v2OldCmd)
	}

	// os_only mode emits --only packages,post-checks and omits dot-rev/plan-hash/approve-clean.
	osOnlyCmd, err := BuildTendRunCmd(TendBinaryPackage, TendRunOptions{
		SchemaVersion: 2,
		TendVersion:   "0.3.0",
		RunID:         "bp-456",
		Mode:          "os_only",
		DotRev:        commit,
		PlanHash:      planHash,
		ApproveClean:  true,
		Features:      TendFeatures{Packages: true, Dotfiles: true, Arcus: true, AUR: "aurlock"},
	})
	if err != nil {
		t.Fatalf("BuildTendRunCmd os_only: %v", err)
	}
	if !strings.Contains(osOnlyCmd, "--only packages,post-checks") ||
		strings.Contains(osOnlyCmd, "--dot-rev") || strings.Contains(osOnlyCmd, "--plan-hash") || strings.Contains(osOnlyCmd, "--approve-clean") {
		t.Fatalf("unexpected os_only cmd: %q", osOnlyCmd)
	}

	// Schema v2 respects features (no dotfiles/arcus/aurlock => omits --dot-rev/--plan-hash/--approve-clean).
	v2MinCmd, err := BuildTendRunCmd(TendBinaryPackage, TendRunOptions{
		SchemaVersion: 2,
		TendVersion:   "0.3.0",
		RunID:         "bp-456",
		PlanHash:      planHash,
		ApproveClean:  true,
		Features:      TendFeatures{Packages: true},
	})
	if err != nil {
		t.Fatalf("BuildTendRunCmd v2 minimal: %v", err)
	}
	if !strings.HasPrefix(v2MinCmd, "/usr/bin/tend run --non-interactive --json") ||
		strings.Contains(v2MinCmd, "--dot-rev") || strings.Contains(v2MinCmd, "--plan-hash") || strings.Contains(v2MinCmd, "--approve-clean") {
		t.Fatalf("unexpected v2 minimal cmd: %q", v2MinCmd)
	}

	// Restart service command builder: Schema v2.
	rV2, err := BuildTendRestartServiceCmd(TendBinaryPackage, 2, "caddy-user")
	if err != nil || !strings.HasPrefix(rV2, "/usr/bin/tend restart --json -- ") || !strings.Contains(rV2, "caddy-user") {
		t.Fatalf("v2 restart cmd = %q err=%v", rV2, err)
	}

	// Reject non-allowlisted tend binary paths.
	if _, err := BuildTendCheckCmd("/tmp/tend", true, ""); err == nil {
		t.Fatal("expected rejection for non-allowlisted tend bin")
	}
	if _, err := BuildTendRunCmd("tend", TendRunOptions{SchemaVersion: 2, RunID: "bp-1"}); err == nil {
		t.Fatal("expected rejection for bare tend bin")
	}

	// Reject bad operands (leading dash, traversal, short sha, bad service name).
	if _, err := BuildTendDiffAURCmd(TendBinaryPackage, "-evil", commit); err == nil {
		t.Fatal("expected rejection for leading-dash pkgbase")
	}
	if _, err := BuildTendApproveAURCmd(TendBinaryPackage, "foo", "short", false, true); err == nil {
		t.Fatal("expected rejection for short commit")
	}
	if _, err := BuildTendCheckCmd(TendBinaryPackage, true, "../escape"); err == nil {
		t.Fatal("expected rejection for traversal run_id")
	}
	if _, err := BuildTendRestartServiceCmd(TendBinaryPackage, 2, "../evil"); err == nil {
		t.Fatal("expected rejection for invalid service name")
	}

	// StripControlChars removes ANSI escapes & control bytes while preserving newlines/tabs.
	cleaned := StripControlChars("\x1b[31m+evil\x1b[0m\x07\n\tok")
	if cleaned != "+evil\n\tok" {
		t.Fatalf("StripControlChars = %q, want %q", cleaned, "+evil\n\tok")
	}

	// diff-aur and advise-aur pass through aurlock's Schema v1 JSON directly (while remaining forward-compatible with v2).
	if rep, err := ParseTendAURDiff(`{"schema_version":1,"pkgbase":"foo-bin","commit":"` + commit + `","diff":"+pkgver=1.1"}`); err != nil || rep.PkgBase != "foo-bin" {
		t.Fatalf("ParseTendAURDiff schema v1 failed: rep=%+v err=%v", rep, err)
	}
	if _, err := ParseTendAURDiff(`{"schema_version":3,"pkgbase":"foo-bin"}`); err == nil {
		t.Fatal("expected ParseTendAURDiff to reject schema_version 3")
	}
	if rep, err := ParseTendAURAdvise(`{"schema_version":1,"pkgbase":"foo-bin","commit":"` + commit + `","command":"claude","advice":"ok"}`); err != nil || rep.Advice != "ok" {
		t.Fatalf("ParseTendAURAdvise schema v1 failed: rep=%+v err=%v", rep, err)
	}
	if _, err := ParseTendAURAdvise(`{"schema_version":3,"pkgbase":"foo-bin"}`); err == nil {
		t.Fatal("expected ParseTendAURAdvise to reject schema_version 3")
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
			case strings.HasPrefix(cmd, TendBinaryPackage+" check"):
				return bpssh.ExecResult{ExitCode: 127, Stderr: "/usr/bin/tend: No such file or directory"}, errors.New("exit status 127")
			case strings.HasPrefix(cmd, TendBinaryLocal+" check"):
				rs := "null"
				if reconcileRunID != "" && strings.Contains(cmd, reconcileRunID) {
					rs = `{"schema_version":2,"tend_version":"0.3.0","run_id":"` + reconcileRunID + `","status":"completed","stages":[]}`
				}
				return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","proxmox":false,"sudo_ready":true,"packages_count":3,"packages_major":1,"aur_outdated":[{"pkgbase":"foo-bin","names":["foo-bin"],"installed_version":"1.0-1","aur_version":"1.1-1","installed_commit":"` + dotSHA + `","aur_commit":"` + aurCommit + `","approved":false,"flags":[{"group":"net","text":"curl in build()"}],"clean_bump":false}],"advisories":{"reboot_required":true,"services_pending":[{"name":"t3code","unit":"t3code.service","have_version":"0.1.12","want_version":"0.1.13"}]},"lock_held":false,"run_state":` + rs + `}`}, nil
			case strings.HasPrefix(cmd, TendBinaryLocal+" advise-aur"):
				adviseCalls++
				return bpssh.ExecResult{Stdout: `{"schema_version":1,"pkgbase":"foo-bin","commit":"` + aurCommit + `","command":"claude","advice":"Looks safe."}`}, nil
			case strings.HasPrefix(cmd, TendBinaryLocal+" run"):
				seenTendRunCmd = cmd
				if failTendRunUncertain {
					return bpssh.ExecResult{StartUncertain: true, Stderr: "ssh dropped"}, errors.New("connection lost")
				}
				return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.3.0","run_id":"ok","status":"completed","stages":[]}`}, nil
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
	if snap.TendVersion != "0.3.0" || snap.TendBin != TendBinaryLocal || !snap.TendSudoReady || snap.TendPackagesCount != 3 || snap.TendPackagesMajor != 1 || snap.TendAURCount != 1 || snap.TendAURFlagged != 1 || !snap.TendRebootRequired || snap.TendServicesPending != 1 {
		t.Fatalf("unexpected tend snapshot: %+v", snap)
	}
	// Verify K4: Refresh does NOT create synthetic fetch job rows!
	jobsAfterRefresh, _ := st.ListFleetJobs(ctx, host.ID, 20)
	for _, j := range jobsAfterRefresh {
		if j.Kind == "fetch" {
			t.Fatalf("expected zero synthetic fetch job rows after Refresh, found %+v", j)
		}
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
	tJob, err := coord.EnqueueTendRun(ctx, host.ID, "admin", sess.TokenHash, "", dotSHA, "full", 0)
	if err != nil {
		t.Fatalf("EnqueueTendRun: %v", err)
	}
	waitJobTerminal(t, st, tJob.ID)

	gotTJob, _ := st.GetFleetJob(ctx, tJob.ID)
	if gotTJob.Status != "outcome_unknown" || gotTJob.RunID == "" {
		t.Fatalf("expected outcome_unknown with run_id, got %+v", gotTJob)
	}
	if !strings.Contains(seenTendRunCmd, "--approve-clean") || !strings.Contains(seenTendRunCmd, "--apply-safe-arcus") {
		t.Fatalf("expected --approve-clean and --apply-safe-arcus in cmd: %s", seenTendRunCmd)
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
			case strings.HasPrefix(command, TendBinaryPackage+" check"):
				return bpssh.ExecResult{ExitCode: 127, Stderr: "/usr/bin/tend: not found"}, errors.New("exit status 127")
			case strings.HasPrefix(command, TendBinaryLocal+" check"):
				mu.Lock()
				bad := tendCheckBadJSON
				mu.Unlock()
				if bad {
					return bpssh.ExecResult{Stdout: `not-json`}, nil
				}
				return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","sudo_ready":true,"lock_held":false,"packages_count":0,"aur_outdated":[]}`}, nil
			case strings.HasPrefix(command, TendBinaryLocal+" approve-aur"):
				return bpssh.ExecResult{
					ExitCode: 1,
					Stdout:   `{"schema_version":2,"pkgbase":"foo","commit":"` + aurSHA + `","status":"failed","approved":true,"install_state":"failed","install_error":"makepkg failed","approvals":{"status":"push_failed","message":"remote rejected"}}`,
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
	//    Use an isolated host so step 3's trailing refreshSnapshotQuietly cannot race with direct store writes.
	host2, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name:             "arch-r2-iso",
		Address:          "192.0.2.13",
		SSHUser:          "ops",
		SSHPort:          22,
		Enabled:          true,
		AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatalf("create host2: %v", err)
	}
	if err := st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID:    host2.ID,
		CheckedAt: time.Now().UTC(),
		Reachable: true,
	}, host2.ConfigVersion); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateManagedHostTendSnapshot(ctx, host2.ID, host2.ConfigVersion, store.TendSnapshotUpdate{
		Version:  "0.1.0",
		TendBin:  TendBinaryLocal,
		LockHeld: false,
		TendJSON: `{"schema_version":1,"tend_version":"0.1.0","lock_held":false}`,
	}); err != nil {
		t.Fatal(err)
	}
	unkJob, err := st.CreateFleetJob(ctx, store.FleetJob{
		HostID: host2.ID,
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
		HostID:    host2.ID,
		CheckedAt: time.Now().UTC().Add(time.Minute),
		Reachable: true,
		Busy:      false,
	}, host2.ConfigVersion); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearHostReconcile(ctx, host2.ID); err == nil {
		t.Fatal("expected ClearHostReconcile to fail closed when tend_lock_held was invalidated by Arcus refresh")
	}
	if err := st.UpdateManagedHostTendSnapshot(ctx, host2.ID, host2.ConfigVersion, store.TendSnapshotUpdate{
		Version:  "0.1.0",
		TendBin:  TendBinaryLocal,
		LockHeld: false,
		TendJSON: `{"schema_version":1,"tend_version":"0.1.0","lock_held":false}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearHostReconcile(ctx, host2.ID); err != nil {
		t.Fatalf("expected ClearHostReconcile to succeed after fresh tend check, got %v", err)
	}

	// 5. Migrating tend_bin from /usr/local/bin/tend -> /usr/bin/tend without a fresh sudo probe
	//    must invalidate stale TendSudoReady so old sudoers cannot authorize the new binary path.
	if err := st.UpdateManagedHostTendSnapshot(ctx, host2.ID, host2.ConfigVersion, store.TendSnapshotUpdate{
		Version:    "0.1.0",
		TendBin:    TendBinaryLocal,
		SudoProbed: true,
		SudoReady:  true,
		TendJSON:   `{"schema_version":1,"tend_version":"0.1.0","lock_held":false}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateManagedHostTendSnapshot(ctx, host2.ID, host2.ConfigVersion, store.TendSnapshotUpdate{
		Version:  "0.2.0",
		TendBin:  TendBinaryPackage,
		TendJSON: `{"schema_version":2,"tend_version":"0.2.0","lock_held":false}`,
	}); err != nil {
		t.Fatal(err)
	}
	migratedSnap, err := st.GetManagedHostSnapshot(ctx, host2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if migratedSnap.TendBin != TendBinaryPackage || migratedSnap.TendSudoProbed || migratedSnap.TendSudoReady {
		t.Fatalf("expected tend_bin migration to invalidate cached sudo readiness, got %+v", migratedSnap)
	}
}

func TestTendV2PackageBinaryAndGenericServiceRestart(t *testing.T) {
	ctx := context.Background()
	dotSHA := strings.Repeat("c", 40)
	var mu sync.Mutex
	var cmds []string

	dialer := &fakeDialer{
		fn: func(_ context.Context, _ bpssh.Target, command string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
			mu.Lock()
			cmds = append(cmds, command)
			mu.Unlock()
			switch {
			case strings.HasPrefix(command, ArcusBinary+" status"):
				return bpssh.ExecResult{Stdout: `{"schema_version":1,"arcus_version":"0.21.0","os_backend":"arch","sudo_probed":true,"sudo_ready":true,"state_dir":"/home/tester/.local/state/arcus","dot":{"tracked":true,"repo_root":"/home/tester/builds/dot","branch":"master","commit":"` + dotSHA + `","dirty":false},"plan":{"steps":[]},"doctor":{"issues":0}}`}, nil
			case strings.HasPrefix(command, "/bin/sh -s"):
				return bpssh.ExecResult{Stdout: "BRANCH=master\nLOCAL=" + dotSHA + "\nUPSTREAM=" + dotSHA + "\nDIRTY=0\nAHEAD=0\nBEHIND=0\n---LOG---\n"}, nil
			case strings.HasPrefix(command, TendBinaryPackage+" check"):
				return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.2.0","tend_bin":"/tmp/ignored-untrusted","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","proxmox":false,"sudo_ready":true,"packages_count":2,"packages_major":0,"aur_outdated":[],"steps":["rustup","claude"],"advisories":{"reboot_required":false,"services_pending":[{"name":"t3code","unit":"t3code.service","have_version":"0.1.12","want_version":"0.1.13"},{"name":"caddy","unit":"caddy.service","reason":"binary updated"}],"dual_binary_warning":"both /usr/bin/tend and /usr/local/bin/tend exist"},"lock_held":false}`}, nil
			case strings.HasPrefix(command, TendBinaryPackage+" restart --json -- "):
				return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.2.0","service":"caddy","unit":"caddy.service","status":"completed","message":"restarted caddy (caddy.service)"}`}, nil
			default:
				return bpssh.ExecResult{ExitCode: 127}, errors.New("unexpected: " + command)
			}
		},
	}

	st, coord, sess, _ := openFleetTestEnv(t, dialer)
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name:             "arch-v2",
		Address:          "192.0.2.30",
		SSHPort:          22,
		SSHUser:          "tester",
		Enabled:          true,
		AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	rJob, err := coord.EnqueueRefresh(ctx, host.ID, "admin", "", true)
	if err != nil {
		t.Fatal(err)
	}
	waitJobTerminal(t, st, rJob.ID)

	snap, err := st.GetManagedHostSnapshot(ctx, host.ID)
	if err != nil {
		t.Fatal(err)
	}
	// TendBin MUST be the exact invoked allowlisted path (/usr/bin/tend), never the untrusted JSON field.
	if snap.TendBin != TendBinaryPackage || snap.TendVersion != "0.2.0" || snap.TendServicesPending != 2 {
		t.Fatalf("unexpected v2 snapshot: %+v", snap)
	}

	svcJob, err := coord.EnqueueRestartService(ctx, host.ID, "admin", sess.TokenHash, "caddy")
	if err != nil {
		t.Fatalf("EnqueueRestartService: %v", err)
	}
	waitJobTerminal(t, st, svcJob.ID)
	gotSvc, _ := st.GetFleetJob(ctx, svcJob.ID)
	if gotSvc.Status != "succeeded" {
		t.Fatalf("expected restart service succeeded, got %+v", gotSvc)
	}
	mu.Lock()
	defer mu.Unlock()
	foundRestart := false
	for _, c := range cmds {
		if strings.HasPrefix(c, "/usr/bin/tend restart --json -- ") && strings.Contains(c, "caddy") {
			foundRestart = true
		}
	}
	if !foundRestart {
		t.Fatalf("expected /usr/bin/tend restart --json -- caddy in cmds: %v", cmds)
	}
}

func TestDeduplicatePendingAURApprovedInDotAndWillAutoApprove(t *testing.T) {
	cFlag := strings.Repeat("a", 40)
	cCleanAuto := strings.Repeat("b", 40)
	cCleanOff := strings.Repeat("c", 40)
	cApproved := strings.Repeat("d", 40)

	mkTendJSON := func(pkgs []TendAURPending) string {
		raw, err := json.Marshal(TendCheckReport{
			SchemaVersion: 2,
			TendVersion:   "0.2.1",
			OSBackend:     "pacman",
			AUROutdated:   pkgs,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	hosts := []store.ManagedHostWithStatus{
		{
			Host: store.ManagedHost{ID: 1, Name: "arch-a", Enabled: true, AllowRemoteApply: true, AllowAutoApproveCleanAUR: true},
			Snapshot: &store.ManagedHostSnapshot{
				Reachable:   true,
				TendVersion: "0.2.1",
				TendJSON: mkTendJSON([]TendAURPending{
					{PkgBase: "flagged-pkg", AURCommit: cFlag, AURVer: "2-1", Flags: []TendFlag{{Group: "where", Text: "SKIP"}}},
					{PkgBase: "auto-clean-pkg", AURCommit: cCleanAuto, AURVer: "2-1", CleanBump: true},
					{PkgBase: "off-clean-pkg", AURCommit: cCleanOff, AURVer: "2-1", CleanBump: true},
					{PkgBase: "done-pkg", AURCommit: cApproved, AURVer: "2-1", Flags: []TendFlag{{Group: "where", Text: "SKIP"}}},
				}),
			},
		},
		{
			Host: store.ManagedHost{ID: 2, Name: "arch-b", Enabled: true, AllowRemoteApply: true, AllowAutoApproveCleanAUR: false},
			Snapshot: &store.ManagedHostSnapshot{
				Reachable:   true,
				TendVersion: "0.2.1",
				TendJSON: mkTendJSON([]TendAURPending{
					{PkgBase: "off-clean-pkg", AURCommit: cCleanOff, AURVer: "2-1", CleanBump: true},
					{PkgBase: "done-pkg", AURCommit: cApproved, AURVer: "2-1", Approved: true, Flags: []TendFlag{{Group: "where", Text: "SKIP"}}},
				}),
			},
		},
	}

	got := DeduplicatePendingAURWithApprovals(hosts, map[string]bool{"done-pkg@" + cApproved: true})
	if len(got) != 4 {
		t.Fatalf("got %d items, want 4: %+v", len(got), got)
	}
	byPkg := map[string]PendingAURItem{}
	for _, it := range got {
		byPkg[it.PkgBase] = it
	}
	if !byPkg["flagged-pkg"].NeedsManualReview() || byPkg["flagged-pkg"].WillAutoApprove || byPkg["flagged-pkg"].ApprovedInDot {
		t.Fatalf("flagged-pkg should need manual review: %+v", byPkg["flagged-pkg"])
	}
	if !byPkg["auto-clean-pkg"].WillAutoApprove || byPkg["auto-clean-pkg"].NeedsManualReview() {
		t.Fatalf("auto-clean-pkg should auto-approve: %+v", byPkg["auto-clean-pkg"])
	}
	if byPkg["off-clean-pkg"].WillAutoApprove || !byPkg["off-clean-pkg"].NeedsManualReview() || len(byPkg["off-clean-pkg"].AutoApproveDisabledHosts) != 1 || byPkg["off-clean-pkg"].AutoApproveDisabledHosts[0] != "arch-b" {
		t.Fatalf("off-clean-pkg should require review due to arch-b auto-approve off: %+v", byPkg["off-clean-pkg"])
	}
	if !byPkg["done-pkg"].ApprovedInDot || byPkg["done-pkg"].NeedsManualReview() || len(byPkg["done-pkg"].HostNames) != 2 {
		t.Fatalf("done-pkg should be marked ApprovedInDot across both un-installed hosts: %+v", byPkg["done-pkg"])
	}
	// Verify ordering: flagged -> clean-with-auto-off -> auto-approve -> approved-in-dot.
	wantOrder := []string{"flagged-pkg", "off-clean-pkg", "auto-clean-pkg", "done-pkg"}
	for i, w := range wantOrder {
		if got[i].PkgBase != w {
			t.Fatalf("order[%d] = %q, want %q", i, got[i].PkgBase, w)
		}
	}
}

func TestFormatTendJSONErrorSurfacesStdoutError(t *testing.T) {
	msg := formatTendJSONError(errors.New("Process exited with status 1"), bpssh.ExecResult{
		Stdout: `{"error":"aurlock: sh: line 1: claude: command not found","schema_version":2,"status":"blocked"}`,
	})
	if !strings.Contains(msg, "claude: command not found") {
		t.Fatalf("formatTendJSONError = %q, want claude error from stdout JSON", msg)
	}
	fallback := formatTendJSONError(errors.New("Process exited with status 1"), bpssh.ExecResult{Stderr: "ssh error"})
	if !strings.Contains(fallback, "ssh error") {
		t.Fatalf("fallback = %q, want stderr", fallback)
	}
}

func TestCleanBumpReasonSanitizedAndMergedAcrossHosts(t *testing.T) {
	c1 := strings.Repeat("e", 40)
	mkTendJSON := func(pkgs []TendAURPending) string {
		b, _ := json.Marshal(TendCheckReport{
			SchemaVersion: 2,
			TendVersion:   "0.3.0",
			Features:      TendFeatures{Packages: true, Dotfiles: true, Arcus: true, AUR: "aurlock"},
			OSBackend:     "pacman",
			AUROutdated:   pkgs,
		})
		return string(b)
	}
	hosts := []store.ManagedHostWithStatus{
		{
			Host: store.ManagedHost{ID: 1, Name: "arch-a", Enabled: true, AllowRemoteApply: true, AllowAutoApproveCleanAUR: true},
			Snapshot: &store.ManagedHostSnapshot{
				Reachable:   true,
				TendVersion: "0.3.0",
				TendJSON: mkTendJSON([]TendAURPending{
					{PkgBase: "reason-pkg", AURCommit: c1, AURVer: "2-1", CleanBump: true},
				}),
			},
		},
		{
			Host: store.ManagedHost{ID: 2, Name: "arch-b", Enabled: true, AllowRemoteApply: true, AllowAutoApproveCleanAUR: true},
			Snapshot: &store.ManagedHostSnapshot{
				Reachable:   true,
				TendVersion: "0.3.0",
				TendJSON: mkTendJSON([]TendAURPending{
					{PkgBase: "reason-pkg", AURCommit: c1, AURVer: "2-1", CleanBump: false, CleanBumpReason: "\x1b[31mcandidate version is not newer than installed version\x1b[0m"},
				}),
			},
		},
	}
	got := DeduplicatePendingAURWithApprovals(hosts, nil)
	if len(got) != 1 || got[0].CleanBump {
		t.Fatalf("expected merged item to be non-clean, got %+v", got)
	}
	if got[0].CleanBumpReason != "candidate version is not newer than installed version" {
		t.Fatalf("CleanBumpReason = %q, want sanitized reason", got[0].CleanBumpReason)
	}
	diffRep, err := ParseTendAURDiff(`{"schema_version":1,"pkgbase":"reason-pkg","commit":"` + c1 + `","clean_bump":false,"clean_bump_reason":"\u001b[31mPKGBUILD:46: unsupported expression\u001b[0m","diff":"+pkgver=2"}`)
	if err != nil {
		t.Fatalf("ParseTendAURDiff: %v", err)
	}
	if diffRep.CleanBumpReason != "PKGBUILD:46: unsupported expression" {
		t.Fatalf("diff CleanBumpReason = %q", diffRep.CleanBumpReason)
	}
	runRep, err := ParseTendRun(`{"schema_version":2,"tend_version":"0.3.0","run_id":"r1","status":"completed","needs_approval":[{"pkgbase":"reason-pkg","aur_commit":"` + c1 + `","clean_bump":false,"clean_bump_reason":"\u001b[31mPKGBUILD:12: bad\u001b[0m"}]}`)
	if err != nil {
		t.Fatalf("ParseTendRun: %v", err)
	}
	if len(runRep.NeedsApproval) != 1 || runRep.NeedsApproval[0].CleanBumpReason != "PKGBUILD:12: bad" {
		t.Fatalf("run NeedsApproval CleanBumpReason = %+v", runRep.NeedsApproval)
	}

	// Distinct flags of equal length across hosts must be unioned (not dropped).
	unionHosts := []store.ManagedHostWithStatus{
		{
			Host: store.ManagedHost{ID: 1, Name: "arch-a", Enabled: true, AllowRemoteApply: true},
			Snapshot: &store.ManagedHostSnapshot{
				Reachable: true, TendVersion: "0.3.0",
				TendJSON: mkTendJSON([]TendAURPending{
					{PkgBase: "union-pkg", AURCommit: c1, AURVer: "2-1", Flags: []TendFlag{{Group: "who", Text: "maintainer changed"}}},
				}),
			},
		},
		{
			Host: store.ManagedHost{ID: 2, Name: "arch-b", Enabled: true, AllowRemoteApply: true},
			Snapshot: &store.ManagedHostSnapshot{
				Reachable: true, TendVersion: "0.3.0",
				TendJSON: mkTendJSON([]TendAURPending{
					{PkgBase: "union-pkg", AURCommit: c1, AURVer: "2-1", Flags: []TendFlag{{Group: "who", Text: "\x1b[31mhistory rewritten\x1b[0m"}}},
				}),
			},
		},
	}
	unioned := DeduplicatePendingAURWithApprovals(unionHosts, nil)
	if len(unioned) != 1 || len(unioned[0].Flags) != 2 || unioned[0].Flags[1].Text != "history rewritten" {
		t.Fatalf("expected union of 2 sanitized flags across hosts, got %+v", unioned)
	}
}
