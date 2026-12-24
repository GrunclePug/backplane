package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

// arcusHost is a machine with arcus at some paths and a sudo rule for some of them. It has no tend.
type arcusHost struct {
	t    *testing.T
	st   *store.Store
	c    *Coordinator
	sess store.Session
	host store.ManagedHost

	mu   sync.Mutex
	at   []string
	rule []string
	busy bool // another arcus runs, so this one says nothing about sudo
	ran  []string

	beforeConnect func(cmd string)
}

const arcusTestPlan = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

func newArcusHost(t *testing.T, at ...string) *arcusHost {
	t.Helper()
	h := &arcusHost{t: t, at: at, rule: at}
	h.st, h.c, h.sess, _ = openFleetTestEnv(t, h)
	var err error
	h.host, err = h.st.CreateManagedHost(t.Context(), store.ManagedHost{
		Name: "arch", Address: "192.0.2.70", SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *arcusHost) Run(_ context.Context, _ bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
	if h.beforeConnect != nil {
		h.beforeConnect(cmd)
	}
	if opts.OnDetachReady != nil {
		opts.OnDetachReady(func() {})
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	bin, args, _ := strings.Cut(cmd, " ")
	if !strings.HasSuffix(bin, "/arcus") {
		return notInstalled(bin)
	}
	h.ran = append(h.ran, cmd)
	if !slices.Contains(h.at, bin) {
		return notInstalled(bin)
	}
	ready := slices.Contains(h.rule, bin)
	dot := DotStatus{Tracked: true, Commit: testSHA}
	var out any
	switch {
	case strings.HasPrefix(args, "status -json"):
		probed := strings.HasSuffix(args, " -probe-sudo") && !h.busy
		out = ArcusStatus{SchemaVersion: 1, ArcusVersion: "0.23.4", Busy: h.busy, SudoProbed: probed, SudoReady: probed && ready, Dot: dot}
	case args == "apply -n -json":
		out = ArcusPreview{SchemaVersion: 1, Action: "apply", PlanHash: arcusTestPlan, StepsHash: arcusTestPlan, Dot: dot}
	case !ready:
		return bpssh.ExecResult{ExitCode: 1, Stderr: "arcus: a password is required"}, errors.New("exit status 1")
	}
	b, err := json.Marshal(out)
	return bpssh.ExecResult{Stdout: string(b)}, err
}

// move changes where arcus is and which paths the sudo rules name.
func (h *arcusHost) move(at, rule []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.at, h.rule = at, rule
}

func (h *arcusHost) setBusy(busy bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.busy = busy
}

// did runs a job to its end and compares its status and what it ran of arcus.
func (h *arcusHost) did(job store.FleetJob, err error, status string, want ...string) store.FleetJob {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
	job = waitJobTerminal(h.t, h.st, job.ID)
	h.mu.Lock()
	defer h.mu.Unlock()
	if job.Status != status || !slices.Equal(h.ran, want) {
		h.t.Errorf("%s %s (%s), it ran\n%s\nwant %s and\n%s", job.Kind, job.Status, job.ErrorText, strings.Join(h.ran, "\n"), status, strings.Join(want, "\n"))
	}
	h.ran = nil
	return job
}

func (h *arcusHost) check(probeSudo bool, want ...string) {
	h.t.Helper()
	job, err := h.c.EnqueueRefresh(h.t.Context(), h.host.ID, "admin", "", probeSudo)
	h.did(job, err, "succeeded", want...)
}

func (h *arcusHost) preview(want ...string) store.FleetJob {
	h.t.Helper()
	job, err := h.c.EnqueuePreview(h.t.Context(), h.host.ID, "admin", "", "apply", "", false)
	return h.did(job, err, "succeeded", want...)
}

func (h *arcusHost) apply(preview store.FleetJob, status string, want ...string) {
	h.t.Helper()
	job, err := h.c.EnqueueApplyPreview(h.t.Context(), preview.ID, "admin", h.sess.TokenHash, "")
	h.did(job, err, status, want...)
}

func (h *arcusHost) wantSnapshot(bin string, probed, ready bool) {
	h.t.Helper()
	s, err := h.st.GetManagedHostSnapshot(h.t.Context(), h.host.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	if s.ArcusBin != bin || s.SudoProbed != probed || s.SudoReady != ready {
		h.t.Errorf("arcus is at %q, sudo probed %v, ready %v; want %q, %v, %v", s.ArcusBin, s.SudoProbed, s.SudoReady, bin, probed, ready)
	}
}

const (
	argStatus  = " status -json"
	argProbe   = " status -json -probe-sudo"
	argPreview = " apply -n -json"
	argApply   = " apply -non-interactive -plan-hash '" + arcusTestPlan + "'"
)

func TestArcusIsFoundAndRemembered(t *testing.T) {
	const pkg, local = ArcusBinaryPackage, ArcusBinaryLocal
	for _, tc := range []struct {
		name  string
		at    []string
		found string
		first []string // what the first check runs
	}{
		{"package", []string{pkg}, pkg, []string{pkg + argProbe}},
		{"local", []string{local}, local, []string{pkg + argProbe, local + argProbe}},
		{"both", []string{pkg, local}, pkg, []string{pkg + argProbe}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newArcusHost(t, tc.at...)
			h.check(true, tc.first...)
			h.wantSnapshot(tc.found, true, true)
			h.check(false, tc.found+argStatus)
			h.wantSnapshot(tc.found, true, true)
			h.apply(h.preview(tc.found+argPreview), "succeeded", tc.found+argApply, tc.found+argStatus)
		})
	}

	t.Run("neither", func(t *testing.T) {
		h := newArcusHost(t)
		for range 2 {
			h.check(true, pkg+argProbe, local+argProbe)
			h.wantSnapshot("", false, false)
		}
	})
}

func TestArcusMovesToItsPackage(t *testing.T) {
	const pkg, local = ArcusBinaryPackage, ArcusBinaryLocal
	h := newArcusHost(t, local)
	h.check(true, pkg+argProbe, local+argProbe)

	// The package is installed, and the old copy is still there: Backplane stays with what works.
	h.move([]string{pkg, local}, []string{local})
	h.check(false, local+argStatus)
	h.wantSnapshot(local, true, true)
	old := h.preview(local + argPreview)

	// The old copy is gone. Nothing has checked the machine since, and everything looks again.
	h.move([]string{pkg}, []string{local})
	h.preview(local+argPreview, pkg+argPreview)
	h.apply(old, "failed", local+argApply, pkg+argApply)

	// A routine check finds it. The sudo rule that worked doesn't name the new path, so it's tested at once.
	h.check(false, local+argStatus, pkg+argStatus, local+argProbe, pkg+argProbe)
	h.wantSnapshot(pkg, true, false)
	h.check(false, pkg+argStatus)
	h.wantSnapshot(pkg, true, false)

	// Connecting the machine again adds the rule.
	h.move([]string{pkg}, []string{pkg})
	h.check(true, pkg+argProbe)
	h.wantSnapshot(pkg, true, true)
	h.apply(h.preview(pkg+argPreview), "succeeded", pkg+argApply, pkg+argStatus)
}

// A check between removing the old copy and installing the package doesn't forget where arcus was.
func TestArcusMovesWithAGap(t *testing.T) {
	const pkg, local = ArcusBinaryPackage, ArcusBinaryLocal
	h := newArcusHost(t, local)
	h.check(true, pkg+argProbe, local+argProbe)
	h.move(nil, []string{local})
	h.check(false, local+argStatus, pkg+argStatus)
	h.move([]string{pkg}, []string{local})
	h.check(false, local+argStatus, pkg+argStatus, local+argProbe, pkg+argProbe)
	h.wantSnapshot(pkg, true, false)
}

// A busy arcus can't test its sudo rule, so the move counts from the first check that can.
func TestArcusMovesWhileBusy(t *testing.T) {
	const pkg, local = ArcusBinaryPackage, ArcusBinaryLocal
	h := newArcusHost(t, local)
	h.check(true, pkg+argProbe, local+argProbe)
	h.move([]string{pkg}, []string{local})
	h.setBusy(true)
	h.check(false, local+argStatus, pkg+argStatus)
	h.wantSnapshot(local, true, true)
	h.setBusy(false)
	h.check(false, local+argStatus, pkg+argStatus, local+argProbe, pkg+argProbe)
	h.wantSnapshot(pkg, true, false)
}

// Between the two paths nothing runs, so there is nothing to detach from.
func TestArcusDetachBetweenPaths(t *testing.T) {
	const pkg, local = ArcusBinaryPackage, ArcusBinaryLocal
	h := newArcusHost(t, local)
	h.check(true, pkg+argProbe, local+argProbe)
	preview := h.preview(local + argPreview)
	h.move([]string{pkg}, []string{pkg})
	var detachErr error
	h.beforeConnect = func(cmd string) {
		if cmd != pkg+argApply {
			return
		}
		jobs, err := h.st.ListFleetJobs(t.Context(), h.host.ID, 1)
		if err != nil || len(jobs) != 1 {
			detachErr = err
			return
		}
		detachErr = h.c.DetachJob(t.Context(), jobs[0].ID, "admin")
	}
	h.apply(preview, "succeeded", local+argApply, pkg+argApply, local+argStatus, pkg+argStatus, local+argProbe, pkg+argProbe)
	if !errors.Is(detachErr, store.ErrConflict) {
		t.Errorf("detaching between the paths: %v", detachErr)
	}
}

// Without remote apply, a sudo rule isn't tested, and what was known about the old path is forgotten.
func TestArcusMovesWithoutRemoteApply(t *testing.T) {
	const pkg, local = ArcusBinaryPackage, ArcusBinaryLocal
	h := newArcusHost(t, local)
	h.check(true, pkg+argProbe, local+argProbe)
	h.wantSnapshot(local, true, true)
	h.host.AllowRemoteApply = false
	if _, err := h.st.UpdateManagedHost(t.Context(), h.host); err != nil {
		t.Fatal(err)
	}
	h.move([]string{pkg}, []string{local})
	h.check(false, local+argStatus, pkg+argStatus)
	h.wantSnapshot(pkg, false, false)
}
