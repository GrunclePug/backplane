package fleet

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/events"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

// fakeDialer answers for hosts that have arcus in /usr/local/bin only, unless arcusBin says otherwise.
type fakeDialer struct {
	arcusBin string
	fn       func(ctx context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error)
}

func (f *fakeDialer) Run(ctx context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
	if bin, _, _ := strings.Cut(cmd, " "); path.Base(bin) == "arcus" && bin != cmp.Or(f.arcusBin, ArcusBinaryLocal) {
		return notInstalled(bin)
	}
	return f.fn(ctx, target, cmd, opts)
}

func notInstalled(bin string) (bpssh.ExecResult, error) {
	return bpssh.ExecResult{ExitCode: 127, Stderr: "sh: 1: " + bin + ": not found"}, errors.New("exit status 127")
}

func openFleetTestEnv(t *testing.T, dialer bpssh.Dialer) (*store.Store, *Coordinator, store.Session, string) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	storetest.Create(t, path)
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u, err := st.CreateInitialUser(ctx, "admin", "password-123")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	sess1, _ := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	sessObj, err := st.GetSession(ctx, sess1)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}

	cfg := config.Config{
		SecureCookies:        true,
		FleetReadConcurrency: 2,
		HistoryRetention:     24 * time.Hour,
	}
	broker := events.NewBroker()
	t.Cleanup(broker.Close)
	coord := NewCoordinator(cfg, st, dialer, broker, nil)
	t.Cleanup(coord.Shutdown)
	return st, coord, sessObj, sess1
}

func waitJobTerminal(t *testing.T, st *store.Store, jobID int64) store.FleetJob {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for wait := time.Millisecond; time.Now().Before(deadline); wait = min(2*wait, 100*time.Millisecond) {
		j, err := st.GetFleetJob(context.Background(), jobID)
		if err != nil {
			t.Fatalf("GetFleetJob: %v", err)
		}
		if !j.IsActiveStatus() {
			return j
		}
		time.Sleep(wait)
	}
	t.Fatalf("timed out waiting for job %d", jobID)
	return store.FleetJob{}
}

func TestFleetFullWorkflow_StatusFetchMergePlanApplyAndReconcile(t *testing.T) {
	for _, arcusBin := range []string{ArcusBinaryPackage, ArcusBinaryLocal} {
		t.Run(arcusBin, func(t *testing.T) { testFleetFullWorkflow(t, arcusBin) })
	}
}

func testFleetFullWorkflow(t *testing.T, arcusBin string) {
	ctx := context.Background()
	shaBefore := "1111111111111111111111111111111111111111"
	shaAfter := "2222222222222222222222222222222222222222"
	planHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	var currentCommit atomic.Value
	currentCommit.Store(shaBefore)
	var seenApplyCmd atomic.Value

	dialer := &fakeDialer{arcusBin: arcusBin, fn: func(_ context.Context, _ bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
		cur := currentCommit.Load().(string)
		switch {
		case strings.HasPrefix(cmd, arcusBin+" status -json"):
			probe := strings.Contains(cmd, "-probe-sudo")
			st := ArcusStatus{
				SchemaVersion: 1,
				ArcusVersion:  "0.21.0",
				OSBackend:     "pacman",
				StateDir:      "/home/ops/.local/state/arcus",
				SudoProbed:    probe,
				SudoReady:     probe,
				Dot:           DotStatus{Tracked: true, RepoRoot: "/home/ops/builds/dot", Branch: "master", Commit: cur, Dirty: false},
			}
			b, _ := json.Marshal(st)
			return bpssh.ExecResult{Stdout: string(b)}, nil
		case cmd == "/bin/sh -s" && strings.Contains(opts.Stdin, "fetch --prune"):
			logLine := "2222222 update config\n"
			if cur == shaAfter {
				logLine = ""
			}
			out := fmt.Sprintf("BRANCH=master\nLOCAL=%s\nUPSTREAM=%s\nDIRTY=0\n---LOG---\n%s", cur, shaAfter, logLine)
			return bpssh.ExecResult{Stdout: out}, nil
		case cmd == "/bin/sh -s" && strings.Contains(opts.Stdin, "merge --ff-only"):
			if !strings.Contains(opts.Stdin, "flock -n 9") {
				return bpssh.ExecResult{Stderr: "missing flock"}, errors.New("missing flock")
			}
			currentCommit.Store(shaAfter)
			out := fmt.Sprintf("BRANCH=master\nBEFORE=%s\nAFTER=%s\n", shaBefore, shaAfter)
			return bpssh.ExecResult{Stdout: out}, nil
		case strings.HasPrefix(cmd, arcusBin+" apply -n -json"):
			p := ArcusPreview{
				SchemaVersion: 1,
				Action:        "apply",
				PlanHash:      planHash,
				StepsHash:     planHash,
				Dot:           DotStatus{Tracked: true, RepoRoot: "/home/ops/builds/dot", Branch: "master", Commit: cur, Dirty: false},
				Steps:         []StepInfo{{Stage: 5, StageName: "System setup", Root: true, Op: "Restack", Description: "restack /etc"}},
			}
			b, _ := json.Marshal(p)
			return bpssh.ExecResult{Stdout: string(b)}, nil
		case strings.HasPrefix(cmd, arcusBin+" apply -non-interactive"):
			seenApplyCmd.Store(cmd)
			return bpssh.ExecResult{Stdout: "applied ok\n"}, nil
		default:
			return bpssh.ExecResult{Stderr: "unexpected cmd: " + cmd}, errors.New("unexpected cmd")
		}
	}}

	st, coord, sess, _ := openFleetTestEnv(t, dialer)
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name: "app-01", Address: "192.0.2.50", SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost: %v", err)
	}

	// 1. Check with probeSudo=true sets sudo_ready=true and dot_repo_root.
	jCheck, err := coord.EnqueueRefresh(ctx, host.ID, "admin", "", true)
	if err != nil {
		t.Fatalf("EnqueueRefresh: %v", err)
	}
	if res := waitJobTerminal(t, st, jCheck.ID); res.Status != "succeeded" {
		t.Fatalf("status job failed: %+v", res)
	}
	snap, _ := st.GetManagedHostSnapshot(ctx, host.ID)
	if !snap.SudoReady || snap.DotRepoRoot != "/home/ops/builds/dot" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// 2. The check fetched too, and discovered shaAfter.
	if snap.DotUpstreamCommit != shaAfter {
		t.Fatalf("upstream = %s, want %s", snap.DotUpstreamCommit, shaAfter)
	}

	// 3. Merge & Plan merges pinned shaAfter and produces an unconsumed preview matching the bumped mutation_seq!
	jMerge, err := coord.EnqueueMergePlan(ctx, host.ID, "admin", sess.TokenHash, "", shaAfter)
	if err != nil {
		t.Fatalf("EnqueueMergePlan: %v", err)
	}
	rMerge := waitJobTerminal(t, st, jMerge.ID)
	if rMerge.Status != "succeeded" || rMerge.ResultPlanHash != planHash {
		t.Fatalf("merge_plan failed: %+v", rMerge)
	}

	// 4. Apply by reviewed preview job ID succeeds, executes exact -non-interactive -plan-hash command,
	//    and follow-up status check preserves cached sudo_ready!
	jApply, err := coord.EnqueueApplyPreview(ctx, rMerge.ID, "admin", sess.TokenHash, "")
	if err != nil {
		t.Fatalf("EnqueueApplyPreview: %v", err)
	}
	rApply := waitJobTerminal(t, st, jApply.ID)
	if rApply.Status != "succeeded" {
		t.Fatalf("apply job failed: %+v", rApply)
	}
	if gotCmd, _ := seenApplyCmd.Load().(string); !strings.Contains(gotCmd, "-non-interactive -plan-hash '"+planHash+"'") {
		t.Fatalf("unexpected apply cmd: %q", gotCmd)
	}
	snapAfter, _ := st.GetManagedHostSnapshot(ctx, host.ID)
	if !snapAfter.SudoReady || snapAfter.DotCommit != shaAfter {
		t.Fatalf("expected follow-up snapshot to preserve sudo_ready and show shaAfter, got %+v", snapAfter)
	}
}

func TestFleetDetachMarksOutcomeUnknownAndRequiresFreshReconcile(t *testing.T) {
	ctx := context.Background()
	planHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	sha := "3333333333333333333333333333333333333333"

	startedCh := make(chan struct{})
	var detachOnce sync.Once
	detachedCh := make(chan struct{})

	dialer := &fakeDialer{fn: func(_ context.Context, _ bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
		if strings.HasPrefix(cmd, ArcusBinaryLocal+" status -json") {
			st := ArcusStatus{
				SchemaVersion: 1, ArcusVersion: "0.21.0", SudoProbed: true, SudoReady: true,
				Dot: DotStatus{Tracked: true, RepoRoot: "/home/ops/dot", Branch: "master", Commit: sha},
			}
			b, _ := json.Marshal(st)
			return bpssh.ExecResult{Stdout: string(b)}, nil
		}
		if strings.HasPrefix(cmd, TendBinaryPackage+" ") || strings.HasPrefix(cmd, TendBinaryLocal+" ") || strings.Contains(opts.Stdin, "fetch --prune") {
			return bpssh.ExecResult{ExitCode: 127, Stderr: "not found"}, errors.New("exit status 127")
		}
		if opts.OnDetachReady != nil {
			opts.OnDetachReady(func() {
				detachOnce.Do(func() { close(detachedCh) })
			})
		}
		close(startedCh)
		<-detachedCh
		return bpssh.ExecResult{StartUncertain: true}, errors.New("detached locally")
	}}

	st, coord, sess, _ := openFleetTestEnv(t, dialer)
	host, _ := st.CreateManagedHost(ctx, store.ManagedHost{
		Name: "stuck-box", Address: "192.0.2.60", SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true,
	})
	_ = st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: host.ID, CheckedAt: time.Now().UTC().Add(-time.Minute), Reachable: true, SudoProbed: true, SudoReady: true, DotTracked: true, DotCommit: sha,
	}, host.ConfigVersion)
	previewJSON, _ := json.Marshal(ArcusPreview{
		SchemaVersion: 1, Action: "apply", PlanHash: planHash, StepsHash: planHash,
		Dot: DotStatus{Tracked: true, Commit: sha},
	})
	prev, _ := st.CreateFleetJob(ctx, store.FleetJob{
		HostID: host.ID, Kind: "preview", Action: "apply", Status: "running",
		HostConfigVersion: host.ConfigVersion, HostMutationSeq: host.MutationSeq,
	})
	_ = st.CompleteFleetJob(ctx, prev.ID, store.FleetJobCompletion{
		Status: "succeeded", ResultPlanHash: planHash, PlanJSON: string(previewJSON),
	})

	jApply, err := coord.EnqueueApplyPreview(ctx, prev.ID, "admin", sess.TokenHash, "")
	if err != nil {
		t.Fatalf("EnqueueApplyPreview: %v", err)
	}
	<-startedCh

	// CancelJob must refuse a running mutation.
	if err := coord.CancelJob(ctx, jApply.ID, "admin"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected CancelJob on running mutation to fail with ErrConflict, got %v", err)
	}
	// DetachJob severs the stuck mutation and transitions it to outcome_unknown + needs_reconcile=1!
	if err := coord.DetachJob(ctx, jApply.ID, "admin"); err != nil {
		t.Fatalf("DetachJob: %v", err)
	}
	finalJob := waitJobTerminal(t, st, jApply.ID)
	if finalJob.Status != "outcome_unknown" {
		t.Fatalf("expected outcome_unknown after detach, got %q", finalJob.Status)
	}
	hAfter, _ := st.GetManagedHost(ctx, host.ID)
	if !hAfter.NeedsReconcile {
		t.Fatal("expected NeedsReconcile=true after outcome_unknown")
	}

	// Clearing reconcile BEFORE running a fresh check must fail!
	if err := st.ClearHostReconcile(ctx, host.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ClearHostReconcile to fail without fresh post-unknown check, got %v", err)
	}

	// Run fresh check after outcome_unknown, then clear reconcile succeeds.
	time.Sleep(15 * time.Millisecond)
	jCheck, err := coord.EnqueueRefresh(ctx, host.ID, "admin", "", true)
	if err != nil {
		t.Fatalf("EnqueueRefresh: %v", err)
	}
	if r := waitJobTerminal(t, st, jCheck.ID); r.Status != "succeeded" {
		t.Fatalf("post-detach check failed: %+v", r)
	}
	if err := st.ClearHostReconcile(ctx, host.ID); err != nil {
		t.Fatalf("expected ClearHostReconcile to succeed after fresh check, got %v", err)
	}
}

func TestBuildCopyableSSHCommandOmitsPlanHashWhenInteractive(t *testing.T) {
	host := store.ManagedHost{Name: "ws", Address: "192.0.2.77", SSHPort: 2222, SSHUser: "user"}
	hash := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

	cmdNonInt, err := BuildCopyableSSHCommand(host, "apply", "", hash, false, false)
	if err != nil {
		t.Fatalf("BuildCopyableSSHCommand non-interactive: %v", err)
	}
	if !strings.Contains(cmdNonInt, "-plan-hash "+hash) || !strings.Contains(cmdNonInt, "-p 2222") {
		t.Fatalf("expected -plan-hash and -p 2222, got %q", cmdNonInt)
	}

	cmdInt, err := BuildCopyableSSHCommand(host, "apply", "", hash, false, true)
	if err != nil {
		t.Fatalf("BuildCopyableSSHCommand interactive: %v", err)
	}
	if strings.Contains(cmdInt, "-plan-hash") {
		t.Fatalf("expected -plan-hash omitted when requiresInteractive=true, got %q", cmdInt)
	}

	// Force flag (-f) must be permitted for apply and rollback (only rejected for on).
	if cmdForce, err := BuildApplyArgs("apply", "", hash, true); err != nil || !strings.Contains(cmdForce, " -f") {
		t.Fatalf("expected apply -f allowed, got (%q, %v)", cmdForce, err)
	}
	if cmdRbForce, err := BuildPreviewArgs("rollback", "1111111111111111111111111111111111111111", true); err != nil || !strings.Contains(cmdRbForce, " -f ") {
		t.Fatalf("expected rollback -f allowed, got (%q, %v)", cmdRbForce, err)
	}
}

func TestFetchAndMergeScriptsRealPOSIXShellExecution(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock not installed")
	}

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	tmp := t.TempDir()
	remoteDir := filepath.Join(tmp, "remote.git")
	work1 := filepath.Join(tmp, "work1")
	work2 := filepath.Join(tmp, "work2")
	stateDir := filepath.Join(tmp, "state")

	runGit(tmp, "init", "--bare", remoteDir)
	runGit(tmp, "clone", remoteDir, work1)
	runGit(work1, "checkout", "-b", "master")
	_ = os.WriteFile(filepath.Join(work1, "a.txt"), []byte("v1\n"), 0o644)
	runGit(work1, "add", "a.txt")
	runGit(work1, "commit", "-m", "initial")
	runGit(work1, "push", "-u", "origin", "master")

	runGit(tmp, "clone", "-b", "master", remoteDir, work2)

	// Push a second commit from work1 so work2 is behind.
	_ = os.WriteFile(filepath.Join(work1, "a.txt"), []byte("v2\n"), 0o644)
	runGit(work1, "add", "a.txt")
	runGit(work1, "commit", "-m", "second commit")
	runGit(work1, "push", "origin", "master")
	wantSHA := runGit(work1, "rev-parse", "HEAD")

	// 1. Run BuildFetchScript via real /bin/sh -s.
	fetchScript, err := BuildFetchScript(work2)
	if err != nil {
		t.Fatalf("BuildFetchScript: %v", err)
	}
	shFetch := exec.Command("/bin/sh", "-s")
	shFetch.Stdin = strings.NewReader(fetchScript)
	fetchOut, err := shFetch.Output()
	if err != nil {
		t.Fatalf("real /bin/sh fetch failed: %v", err)
	}
	fr, err := ParseFetchOutput(string(fetchOut))
	if err != nil || fr.Branch != "master" || fr.UpstreamCommit != wantSHA || fr.Dirty || fr.Behind != 1 || fr.Ahead != 0 || len(fr.IncomingLog) != 1 {
		t.Fatalf("unexpected real fetch parse: %+v err=%v", fr, err)
	}

	// 2. Verify BuildMergeScript rejects a symlinked .lock without truncating its target!
	_ = os.MkdirAll(stateDir, 0o700)
	victim := filepath.Join(tmp, "victim.txt")
	_ = os.WriteFile(victim, []byte("precious"), 0o600)
	_ = os.Symlink(victim, filepath.Join(stateDir, ".lock"))
	mergeScript, err := BuildMergeScript(work2, stateDir, wantSHA, "master")
	if err != nil {
		t.Fatalf("BuildMergeScript: %v", err)
	}
	shSym := exec.Command("/bin/sh", "-s")
	shSym.Stdin = strings.NewReader(mergeScript)
	if out, err := shSym.CombinedOutput(); err == nil {
		t.Fatalf("expected symlink .lock to be rejected, output=%s", out)
	}
	if got, _ := os.ReadFile(victim); string(got) != "precious" {
		t.Fatalf("symlink target was modified/truncated: %q", string(got))
	}
	_ = os.Remove(filepath.Join(stateDir, ".lock"))

	// 3. Verify real /bin/sh -s merge succeeds and preserves non-empty existing .lock content (no O_TRUNC).
	_ = os.WriteFile(filepath.Join(stateDir, ".lock"), []byte("keep"), 0o600)
	shMerge := exec.Command("/bin/sh", "-s")
	shMerge.Stdin = strings.NewReader(mergeScript)
	mergeOut, err := shMerge.Output()
	if err != nil {
		t.Fatalf("real /bin/sh merge failed: %v", err)
	}
	beforeSHA, afterSHA, err := ParseMergeOutput(string(mergeOut))
	if err != nil || beforeSHA != fr.LocalCommit || afterSHA != wantSHA {
		t.Fatalf("unexpected merge output: before=%s after=%s err=%v", beforeSHA, afterSHA, err)
	}
	if lockBytes, _ := os.ReadFile(filepath.Join(stateDir, ".lock")); string(lockBytes) != "keep" {
		t.Fatalf("expected .lock file not to be truncated, got %q", string(lockBytes))
	}
	if head := runGit(work2, "rev-parse", "HEAD"); head != wantSHA {
		t.Fatalf("work2 HEAD = %s, want %s", head, wantSHA)
	}
}

func TestMergePlanFailsClosedWithoutBranchMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sshCalled := false
	dialer := &fakeDialer{fn: func(_ context.Context, _ bpssh.Target, _ string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
		sshCalled = true
		return bpssh.ExecResult{}, nil
	}}
	st, coord, _, _ := openFleetTestEnv(t, dialer)
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name: "branch-box", Address: "192.0.2.77", SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost: %v", err)
	}
	if err := st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotRepoRoot: "/srv/dot", StateDir: "/var/lib/arcus",
	}, host.ConfigVersion); err != nil {
		t.Fatalf("UpsertManagedHostSnapshot: %v", err)
	}
	sha := strings.Repeat("a", 40)
	job, err := st.CreateFleetJob(ctx, store.FleetJob{
		HostID: host.ID, Kind: "merge_plan", Action: "apply", TargetRef: sha, Status: "running",
		HostConfigVersion: host.ConfigVersion, HostMutationSeq: host.MutationSeq,
	})
	if err != nil {
		t.Fatalf("CreateFleetJob: %v", err)
	}
	// PlanJSON is empty, so expectedBranch cannot be extracted: execMergePlan must fail closed without calling SSH.
	coord.execMergePlan(ctx, host, job, &runningHandle{isMutation: true})
	if sshCalled {
		t.Fatal("expected execMergePlan to fail closed without invoking SSH when branch metadata is missing")
	}
	after, err := st.GetFleetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetFleetJob: %v", err)
	}
	if after.Status != "failed" || !strings.Contains(after.ErrorText, "branch metadata") {
		t.Fatalf("expected failed status mentioning branch metadata, got status=%q err=%q", after.Status, after.ErrorText)
	}
}

func TestInterruptedStartCancelsRealJobID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "shutdown-lock.db")
	storetest.Create(t, dbPath)
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	u, err := st.CreateInitialUser(ctx, "admin", "password-123")
	if err != nil {
		t.Fatalf("CreateInitialUser: %v", err)
	}
	s1, _ := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	sess, _ := st.GetSession(ctx, s1)

	var sshCalled atomic.Bool
	dialer := &fakeDialer{fn: func(_ context.Context, _ bpssh.Target, _ string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
		sshCalled.Store(true)
		return bpssh.ExecResult{}, nil
	}}
	coord := NewCoordinator(config.Config{SecureCookies: true, FleetReadConcurrency: 2}, st, dialer, events.NewBroker(), nil)

	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name: "lock-box", Address: "192.0.2.88", SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost: %v", err)
	}
	_ = st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, SudoProbed: true, SudoReady: true, DotTracked: true, DotCommit: strings.Repeat("a", 40),
	}, host.ConfigVersion)

	queuedJob, err := st.CreateFleetJob(ctx, store.FleetJob{
		HostID:            host.ID,
		Kind:              "apply",
		Action:            "apply",
		Status:            "queued",
		SessionTokenHash:  sess.TokenHash,
		HostConfigVersion: host.ConfigVersion,
		HostMutationSeq:   host.MutationSeq,
		ExpectedPlanHash:  strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatalf("CreateFleetJob: %v", err)
	}

	// Hold an external SQLite write lock so StartMutationJob blocks inside BEGIN IMMEDIATE.
	lockDB, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatalf("sql.Open lockDB: %v", err)
	}
	defer func() { _ = lockDB.Close() }()
	lockTx, err := lockDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("lockDB.BeginTx: %v", err)
	}

	enteringStart := make(chan struct{})
	startErrCh := make(chan error, 1)
	coord.onBeforeStart = func() {
		close(enteringStart)
	}
	coord.onStartErr = func(err error) {
		startErrCh <- err
	}

	if err := coord.reserveSlot(); err != nil {
		t.Fatalf("reserveSlot: %v", err)
	}
	coord.spawn(queuedJob)

	// Wait deterministically until the worker has passed the pre-start shutdown check and is entering
	// StartMutationJob against the held SQLite write lock, then abort via StopAdmission and verify
	// StartMutationJob itself returned an error before the error branch cancelled the real job ID.
	<-enteringStart
	coord.StopAdmission()
	_ = lockTx.Rollback()
	coord.Shutdown()

	select {
	case sErr := <-startErrCh:
		if !errors.Is(sErr, context.Canceled) {
			t.Fatalf("expected StartMutationJob to fail with context.Canceled, got %v", sErr)
		}
	default:
		t.Fatal("expected StartMutationJob error branch to execute")
	}

	if sshCalled.Load() {
		t.Fatal("queued mutation must not invoke SSH after StopAdmission aborted StartMutationJob")
	}
	got, err := st.GetFleetJob(ctx, queuedJob.ID)
	if err != nil {
		t.Fatalf("GetFleetJob: %v", err)
	}
	if got.Status != "cancelled" {
		t.Fatalf("expected interrupted start to cancel real job ID %d, got status=%q err=%q", queuedJob.ID, got.Status, got.ErrorText)
	}
}

func TestFleetUnifiedRefreshUpdatesDotFreshnessAndEnablesMergePlan(t *testing.T) {
	ctx := context.Background()
	shaBefore := "1111111111111111111111111111111111111111"
	shaAfter := "2222222222222222222222222222222222222222"
	planHash := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

	var failFetch atomic.Bool
	var currentCommit atomic.Value
	currentCommit.Store(shaBefore)

	dialer := &fakeDialer{fn: func(_ context.Context, _ bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
		cur := currentCommit.Load().(string)
		switch {
		case strings.HasPrefix(cmd, ArcusBinaryLocal+" status -json"):
			probe := strings.Contains(cmd, "-probe-sudo")
			st := ArcusStatus{
				SchemaVersion: 1,
				ArcusVersion:  "0.21.0",
				OSBackend:     "pacman",
				StateDir:      "/home/ops/.local/state/arcus",
				SudoProbed:    probe,
				SudoReady:     probe,
				Dot:           DotStatus{Tracked: true, RepoRoot: "/home/ops/builds/dot", Branch: "master", Commit: cur, Dirty: false},
			}
			b, _ := json.Marshal(st)
			return bpssh.ExecResult{Stdout: string(b)}, nil
		case cmd == "/bin/sh -s" && strings.Contains(opts.Stdin, "fetch --prune"):
			if failFetch.Load() {
				return bpssh.ExecResult{Stderr: "fatal: could not resolve host github.com"}, errors.New("exit status 128")
			}
			out := fmt.Sprintf("BRANCH=master\nLOCAL=%s\nUPSTREAM=%s\nDIRTY=0\nAHEAD=0\nBEHIND=2\n---LOG---\n2222222 second update\n1999999 first update\n", cur, shaAfter)
			return bpssh.ExecResult{Stdout: out}, nil
		case cmd == "/bin/sh -s" && strings.Contains(opts.Stdin, "merge --ff-only"):
			currentCommit.Store(shaAfter)
			return bpssh.ExecResult{Stdout: fmt.Sprintf("BRANCH=master\nBEFORE=%s\nAFTER=%s\n", shaBefore, shaAfter)}, nil
		case strings.HasPrefix(cmd, ArcusBinaryLocal+" apply -n -json"):
			b, _ := json.Marshal(ArcusPreview{
				SchemaVersion: 1, Action: "apply", PlanHash: planHash, StepsHash: planHash,
				Dot: DotStatus{Tracked: true, RepoRoot: "/home/ops/builds/dot", Branch: "master", Commit: cur},
			})
			return bpssh.ExecResult{Stdout: string(b)}, nil
		default:
			return bpssh.ExecResult{Stderr: "unexpected cmd: " + cmd}, errors.New("unexpected cmd")
		}
	}}

	st, coord, sess, _ := openFleetTestEnv(t, dialer)
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{
		Name: "refresh-box", Address: "192.0.2.55", SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost: %v", err)
	}

	// 1. Single EnqueueRefresh runs arcus status AND inline git fetch, populating snapshot behind count and recording a fetch job!
	jRef, err := coord.EnqueueRefresh(ctx, host.ID, "admin", "", true)
	if err != nil {
		t.Fatalf("EnqueueRefresh: %v", err)
	}
	if r := waitJobTerminal(t, st, jRef.ID); r.Status != "succeeded" {
		t.Fatalf("refresh job failed: %+v", r)
	}
	snap, err := st.GetManagedHostSnapshot(ctx, host.ID)
	if err != nil {
		t.Fatalf("GetManagedHostSnapshot: %v", err)
	}
	if !snap.Reachable || !snap.SudoReady || snap.DotBehind != 2 || snap.DotUpstreamCommit != shaAfter || snap.DotFetchedAt == nil || snap.DotFetchError != "" {
		t.Fatalf("expected snapshot populated with behind=2 and fetched_at, got %+v", snap)
	}

	// 2. Merge & Plan works immediately after unified Refresh (no separate Fetch needed).
	jMerge, err := coord.EnqueueMergePlan(ctx, host.ID, "admin", sess.TokenHash, "", shaAfter)
	if err != nil {
		t.Fatalf("EnqueueMergePlan after unified Refresh: %v", err)
	}
	if r := waitJobTerminal(t, st, jMerge.ID); r.Status != "succeeded" || r.ResultPlanHash != planHash {
		t.Fatalf("merge_plan failed: %+v", r)
	}

	// 3. When inline git fetch fails (offline remote), Refresh still succeeds on arcus status and surfaces DotFetchError!
	failFetch.Store(true)
	jRef2, err := coord.EnqueueRefresh(ctx, host.ID, "admin", "", true)
	if err != nil {
		t.Fatalf("EnqueueRefresh (fetch fail): %v", err)
	}
	if r := waitJobTerminal(t, st, jRef2.ID); r.Status != "succeeded" {
		t.Fatalf("expected Refresh status job to succeed despite fetch error, got %+v", r)
	}
	snap2, _ := st.GetManagedHostSnapshot(ctx, host.ID)
	if !snap2.Reachable || !strings.Contains(snap2.DotFetchError, "could not resolve host") {
		t.Fatalf("expected reachable snapshot with DotFetchError populated, got %+v", snap2)
	}
}
