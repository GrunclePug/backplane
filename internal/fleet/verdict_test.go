package fleet

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

func TestEvaluateHostVerdictsAndEligibility(t *testing.T) {
	sha := strings.Repeat("a", 40)
	shaUp := strings.Repeat("b", 40)
	now := time.Now().UTC()

	baseHost := store.ManagedHost{
		ID: 1, Name: "arch-01", Address: "192.0.2.10", SSHPort: 22, SSHUser: "ops",
		Enabled: true, AllowRemoteApply: true, AllowAutoApproveCleanAUR: true,
	}

	// 1. Clean host -> green / !UpdateEligible
	cleanSnap := &store.ManagedHostSnapshot{
		HostID: 1, Reachable: true, CheckedAt: now, DotTracked: true, DotRepoRoot: "/opt/dot",
		DotBranch: "master", DotCommit: sha, DotUpstreamCommit: sha, DotFetchedAt: &now,
		TendVersion: "0.3.0", TendBin: TendBinaryPackage, TendOSBackend: "pacman", TendSudoProbed: true, TendSudoReady: true,
		TendJSON: `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","lock_held":false}`,
	}
	vClean := EvaluateHost(store.ManagedHostWithStatus{Host: baseHost, Snapshot: cleanSnap}, nil, nil)
	if vClean.State != "clean" || vClean.Tone != "green" || vClean.UpdateEligible || vClean.UpdateMode != "full" {
		t.Fatalf("expected clean verdict, got %+v", vClean)
	}

	// 2. Ready host (packages + behind + safe arcus) -> blue / UpdateEligible
	readySnap := *cleanSnap
	readySnap.TendPackagesCount = 5
	readySnap.DotBehind = 2
	readySnap.DotUpstreamCommit = shaUp
	readySnap.PendingSteps = 3
	vReady := EvaluateHost(store.ManagedHostWithStatus{Host: baseHost, Snapshot: &readySnap}, nil, nil)
	if vReady.State != "ready" || vReady.Tone != "blue" || !vReady.UpdateEligible || vReady.PinnedDotRev != shaUp {
		t.Fatalf("expected ready verdict pinned to upstream, got %+v", vReady)
	}

	// 3. Dirty host with OS packages -> amber, and an update leaves the dotfiles alone
	dirtySnap := *cleanSnap
	dirtySnap.TendPackagesCount = 4
	dirtySnap.DotDirty = true
	dirtySnap.DotDirtyFiles = " M config/arcus/host.toml\n?? config/arcus/new.toml"
	dirtySnap.TendJSON = `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","packages_count":4,"dot":{"tracked":true,"dirty":true,"dirty_files":[" M config/arcus/host.toml","?? config/arcus/new.toml"]},"lock_held":false}`
	vDirty := EvaluateHost(store.ManagedHostWithStatus{Host: baseHost, Snapshot: &dirtySnap}, nil, nil)
	if vDirty.State != "dirty" || vDirty.Tone != "amber" || !vDirty.UpdateEligible || vDirty.UpdateMode != "os_only" || len(vDirty.DotDirtyFiles) != 2 || vDirty.PinnedDotRev != "" {
		t.Fatalf("expected dirty verdict with an OS-only update and dirty files, got %+v", vDirty)
	}
	if !strings.Contains(vDirty.DirtySSHCommand, "/opt/dot") {
		t.Fatalf("expected DirtySSHCommand using snapshot dot_repo_root, got %q", vDirty.DirtySSHCommand)
	}

	// 4. Unsupported Schema v1 host -> red / error / no update
	v1Snap := *cleanSnap
	v1Snap.TendVersion = "0.1.0"
	v1Snap.TendJSON = `{"schema_version":1,"tend_version":"0.1.0","lock_held":false}`
	vOld := EvaluateHost(store.ManagedHostWithStatus{Host: baseHost, Snapshot: &v1Snap}, nil, nil)
	if vOld.State != "error" || vOld.Tone != "red" || !vOld.TendSchemaUnsupported || vOld.UpdateMode != "" {
		t.Fatalf("expected Schema v1 error verdict, got %+v", vOld)
	}

	// 5. Review-class arcus plan (review_reasons present) -> amber / review
	reviewSnap := *cleanSnap
	reviewSnap.PendingSteps = 1
	reviewSnap.StatusJSON = `{"schema_version":1,"arcus_version":"0.22.0","os_backend":"arch","dot":{"tracked":true,"commit":"` + sha + `"},"plan":{"steps":[{"stage":7,"stage_name":"SystemFiles","root":true,"description":"install /etc/sudoers.d/x"}],"review_reasons":["sensitive path /etc/sudoers.d/x"]},"doctor":{"issues":0}}`
	vRev := EvaluateHost(store.ManagedHostWithStatus{Host: baseHost, Snapshot: &reviewSnap}, nil, nil)
	if vRev.State != "review" || vRev.Tone != "amber" || !vRev.ArcusHasReview || vRev.UpdateEligible {
		t.Fatalf("expected arcus review verdict, got %+v", vRev)
	}

	// 6. Doctor-only host -> amber / review with DoctorIssues & DoctorRepairable populated
	docSnap := *cleanSnap
	docSnap.DoctorIssues = 2
	docSnap.DoctorRepairable = 1
	vDoc := EvaluateHost(store.ManagedHostWithStatus{Host: baseHost, Snapshot: &docSnap}, nil, nil)
	if vDoc.State != "review" || vDoc.Label != "Needs review" || vDoc.Tone != "amber" || !vDoc.NeedsHumanAction || vDoc.DoctorIssues != 2 || vDoc.DoctorRepairable != 1 || vDoc.UpdateEligible || vDoc.UpdateMode != "full" {
		t.Fatalf("expected doctor-only review verdict, got %+v", vDoc)
	}

	// 7. Read-only host with routine updates -> amber / readonly (distinct from review)
	roHost := baseHost
	roHost.AllowRemoteApply = false
	vRO := EvaluateHost(store.ManagedHostWithStatus{Host: roHost, Snapshot: &readySnap}, nil, nil)
	if vRO.State != "readonly" || vRO.Label != "Read-only" || vRO.Tone != "amber" || vRO.NeedsHumanAction {
		t.Fatalf("expected readonly verdict, got %+v", vRO)
	}

	// 8. tend < 0.3 with safe arcus steps -> amber / review (not restart)
	oldTendSnap := *cleanSnap
	oldTendSnap.TendVersion = "0.2.2"
	oldTendSnap.PendingSteps = 2
	oldTendSnap.TendJSON = `{"schema_version":2,"tend_version":"0.2.2","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","lock_held":false}`
	vOldTend := EvaluateHost(store.ManagedHostWithStatus{Host: baseHost, Snapshot: &oldTendSnap}, nil, nil)
	if vOldTend.State != "review" || vOldTend.Label != "Needs review" || !vOldTend.NeedsHumanAction {
		t.Fatalf("expected tend<0.3 safe-arcus host to be review, got %+v", vOldTend)
	}
}

// A report that doesn't say whether tend is busy may not count as free.
func TestTendCheckWithoutLockState(t *testing.T) {
	for in, want := range map[string]bool{`,"lock_held":true`: true, `,"lock_held":false`: false, ``: true, `,"lock_held":null`: true} {
		rep, err := ParseTendCheck(`{"schema_version":2,"tend_version":"0.6.0","packages_count":3` + in + `}`)
		if err != nil || rep.LockHeld != want || rep.PackagesCount != 3 {
			t.Errorf("%q: held %v, %d packages, %v; want held %v", in, rep.LockHeld, rep.PackagesCount, err, want)
		}
	}
}

func TestParseTendStageMarkerAndResiduals(t *testing.T) {
	if st, ok := ParseTendStageMarker("==> [packages]"); !ok || st != "packages" {
		t.Fatalf("ParseTendStageMarker packages = %q %v", st, ok)
	}
	if st, ok := ParseTendStageMarker("==> [dot-pull]"); !ok || st != "dot-pull" {
		t.Fatalf("ParseTendStageMarker dot-pull = %q %v", st, ok)
	}
	if st, ok := ParseTendStageMarker("==> [packages] (apt)"); !ok || st != "packages" {
		t.Fatalf("ParseTendStageMarker packages with a tool = %q %v", st, ok)
	}
	// Makepkg lines must NOT match strict bracketed stage markers.
	for _, bad := range []string{"==> Making package: foo 1.0-1", "==> [BAD UPPER]", "random log line"} {
		if st, ok := ParseTendStageMarker(bad); ok {
			t.Fatalf("expected %q rejected, got %q", bad, st)
		}
	}

	residuals := TendRunResiduals(TendRunReport{
		Stages: []TendStageResult{
			{Stage: "packages", Outcome: "ok"},
			{Stage: "arcus", Outcome: "needs_review", Summary: "sensitive path /etc/sudoers.d/foo"},
		},
		Advisories: TendAdvisories{
			RebootRequired:  true,
			ServicesPending: []TendServicePending{{Name: "t3code", Unit: "t3code.service"}},
			DoctorIssues:    2,
		},
	})
	joined := strings.Join(residuals, " | ")
	for _, want := range []string{"arcus: sensitive path", "restart t3code", "reboot required", "2 doctor issue(s)"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("TendRunResiduals = %q missing %q", joined, want)
		}
	}
}

func TestUnsavedReportIsLeftOver(t *testing.T) {
	rep, err := ParseTendRun(`{"schema_version":2,"status":"completed","run_state_error":"write run.json: no space left on device\u001b[31m"}`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tend couldn't save its report of this update on the machine: write run.json: no space left on device"}
	if got := TendRunResiduals(rep); !slices.Equal(got, want) {
		t.Errorf("left over = %q, want %q", got, want)
	}
}

func TestParseFetchOutputWithDirtyFiles(t *testing.T) {
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	out := "BRANCH=master\nLOCAL=" + sha1 + "\nUPSTREAM=" + sha2 + "\nDIRTY=1\nAHEAD=0\nBEHIND=1\n---DIRTY---\n M config/arcus/a.toml\n?? config/arcus/b.toml\n---LOG---\n2222222 bump\n"
	res, err := ParseFetchOutput(out)
	if err != nil {
		t.Fatalf("ParseFetchOutput: %v", err)
	}
	if !res.Dirty || len(res.DirtyFiles) != 2 || res.Behind != 1 || len(res.IncomingLog) != 1 {
		t.Fatalf("unexpected ParseFetchOutput: %+v", res)
	}
}

func TestEnqueueFleetUpdateParallelAndControllerLast(t *testing.T) {
	ctx := context.Background()
	sha := strings.Repeat("a", 40)
	var mu sync.Mutex
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var startedOrder []string
	var finishedNonCtrl atomic.Int32
	var ctrlSawNonCtrlDone bool
	bothRun := make(chan struct{})

	dialer := &fakeDialer{
		fn: func(_ context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
			if strings.Contains(cmd, " run --non-interactive") {
				if opts.OnStderrLine != nil {
					opts.OnStderrLine("==> [packages]")
				}
				if target.Address == "127.0.0.1" {
					mu.Lock()
					startedOrder = append(startedOrder, target.Address)
					ctrlSawNonCtrlDone = finishedNonCtrl.Load() == 2
					mu.Unlock()
				} else {
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					mu.Lock()
					startedOrder = append(startedOrder, target.Address)
					mu.Unlock()
					if cur == 2 {
						close(bothRun)
					}
					select { // however slowly the other one starts
					case <-bothRun:
					case <-time.After(10 * time.Second):
					}
					time.Sleep(80 * time.Millisecond)
					inFlight.Add(-1)
					finishedNonCtrl.Add(1)
				}
				return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.3.0","run_id":"ok","status":"completed","stages":[{"stage":"packages","outcome":"ok"}]}`}, nil
			}
			if strings.HasPrefix(cmd, ArcusBinaryLocal+" status") {
				return bpssh.ExecResult{Stdout: `{"schema_version":1,"arcus_version":"0.22.0","os_backend":"arch","dot":{"tracked":true,"repo_root":"/opt/dot","branch":"master","commit":"` + sha + `","dirty":false},"plan":{"steps":[]},"doctor":{"issues":0}}`}, nil
			}
			if strings.HasPrefix(cmd, "/bin/sh -s") {
				return bpssh.ExecResult{Stdout: "BRANCH=master\nLOCAL=" + sha + "\nUPSTREAM=" + sha + "\nDIRTY=0\nAHEAD=0\nBEHIND=0\n---DIRTY---\n---LOG---\n"}, nil
			}
			return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","sudo_ready":true,"lock_held":false}`}, nil
		},
	}

	st, coord, sess, _ := openFleetTestEnv(t, dialer)
	v2JSON := `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","lock_held":false}`

	mkHost := func(name, addr string) store.ManagedHost {
		h, err := st.CreateManagedHost(ctx, store.ManagedHost{
			Name: name, Address: addr, SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
			HostID: h.ID, Reachable: true, DotTracked: true, DotRepoRoot: "/opt/dot", DotBranch: "master", DotCommit: sha,
		}, h.ConfigVersion)
		_ = st.UpdateManagedHostTendSnapshot(ctx, h.ID, h.ConfigVersion, store.TendSnapshotUpdate{
			Version: "0.3.0", TendBin: TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, LockHeld: false, TendJSON: v2JSON,
		})
		return h
	}

	ctrl := mkHost("ctrl", "127.0.0.1")
	w1 := mkHost("worker-1", "192.0.2.31")
	w2 := mkHost("worker-2", "192.0.2.32")

	_, jobs, skipped, err := coord.EnqueueFleetUpdate(ctx, []FleetUpdateTarget{
		{HostID: ctrl.ID, Mode: "full", DotRev: sha},
		{HostID: w1.ID, Mode: "full", DotRev: sha},
		{HostID: w2.ID, Mode: "full", DotRev: sha},
	}, "admin", sess.TokenHash)
	if err != nil || len(jobs) != 3 || len(skipped) != 0 {
		t.Fatalf("EnqueueFleetUpdate: jobs=%d skipped=%v err=%v", len(jobs), skipped, err)
	}
	for _, j := range jobs {
		waitJobTerminal(t, st, j.ID)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected non-controller workers to run in parallel, maxInFlight=%d", maxInFlight.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if !ctrlSawNonCtrlDone || len(startedOrder) != 3 || startedOrder[2] != "127.0.0.1" {
		t.Fatalf("expected controller host to run last after workers finished, order=%v ctrlSawDone=%v", startedOrder, ctrlSawNonCtrlDone)
	}
}
