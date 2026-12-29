package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

const testSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// machine is a pretend host. Its fields say how it behaves.
type machine struct {
	id   int64
	name string

	off       bool // nothing accepts a connection
	dropsRun  bool // answers checks, but is off by the time an update connects
	locked    bool // someone runs tend on it by hand
	arcusBusy bool
	noFetch   bool   // its dotfiles can't be fetched
	noTend    bool   // tend check fails
	noArcus   bool   // answers, but can't be checked at all
	bare      bool   // arcus isn't installed
	noTendBin bool   // tend isn't installed
	dirty     bool   // unsaved dotfiles
	profile   string // of arcus
	packages  int
	runState  string // the last run tend knows about, as JSON
	result    string // how an update ends, "completed" unless set
	lose      bool   // the connection breaks during an update

	checkTakes, runTakes time.Duration

	noRestarts bool          // its own file doesn't allow restarts
	due        bool          // an update left it in need of a restart
	busyWith   string        // what a restart would interrupt
	answer     string        // to "tend reboot" instead of the usual one; "-" breaks the connection
	stuck      bool          // says that it restarts, but doesn't
	downFor    time.Duration // how long a restart takes, a minute unless set
	configErr  string        // an error in tend's config
	asked      []time.Time   // to restart
	restarted  []time.Time

	docker  *bpssh.ExecResult // the answer about its containers, nil without Docker
	oldTend bool              // tend can't list containers yet

	checks, runs, runsDone []time.Time
	dockerAsked            []time.Time
	cmds                   []string
}

// lab runs the real scheduler against pretend machines, inside a synctest bubble: time only
// passes while everything waits, so a whole night takes a moment.
type lab struct {
	t        *testing.T
	st       *store.Store
	c        *Coordinator
	user     int64
	token    string // hash of an unlocked session
	updateAt time.Duration
	open     time.Time
	mu       sync.Mutex
	machines map[string]*machine // by address
}

// newLab is ready ten minutes before the window opens at the local time at.
func newLab(t *testing.T, at time.Duration) *lab {
	t.Helper()
	l := &lab{t: t, updateAt: at, machines: map[string]*machine{}, open: windowOn(time.Now().Local(), 1, at).Open}
	time.Sleep(time.Until(l.open) - 10*time.Minute)
	st, c, sess, _ := openFleetTestEnv(t, &fakeDialer{fn: l.run})
	l.st, l.user, l.token = st, sess.UserID, sess.TokenHash
	l.use(c)
	return l
}

func (l *lab) use(c *Coordinator) {
	c.cfg.FleetUpdateAt = l.updateAt
	c.cfg.FleetPollInterval = time.Hour
	c.answers = func(_ context.Context, h store.ManagedHost) bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return !l.machines[h.Address].off
	}
	l.c = c
}

// login starts a new session, because the last one is locked after a while.
func (l *lab) login() {
	l.t.Helper()
	raw, err := l.st.CreateSession(l.t.Context(), l.user, time.Hour, "", "")
	if err != nil {
		l.t.Fatal(err)
	}
	sess, err := l.st.GetSession(l.t.Context(), raw)
	if err != nil {
		l.t.Fatal(err)
	}
	l.token = sess.TokenHash
}

// add registers a machine that was checked a moment ago and has its switch on.
func (l *lab) add(name string, set func(*machine)) *machine {
	l.t.Helper()
	ctx := l.t.Context()
	m := &machine{name: name, packages: 3, checkTakes: time.Second, runTakes: 2 * time.Minute}
	addr := name + ".example.invalid"
	if set != nil {
		set(m)
	}
	h, err := l.st.CreateManagedHost(ctx, store.ManagedHost{Name: name, Address: addr, SSHUser: "ops", Enabled: true, AllowRemoteApply: true})
	if err != nil {
		l.t.Fatal(err)
	}
	m.id = h.ID
	l.mu.Lock()
	l.machines[addr] = m
	l.mu.Unlock()
	if err := l.st.SetHostAutoUpdate(ctx, h.ID, true); err != nil {
		l.t.Fatal(err)
	}
	j, err := l.c.EnqueueRefresh(ctx, h.ID, "admin", true)
	if err != nil {
		l.t.Fatal(err)
	}
	time.Sleep(m.checkTakes) // it can't end sooner, and every look at the job is a query
	waitJobTerminal(l.t, l.st, j.ID)
	return m
}

// start runs the scheduler until stop is called or the test ends.
func (l *lab) start() (stop func()) {
	ctx, cancel := context.WithCancel(l.t.Context())
	go l.c.Start(ctx)
	return cancel
}

// restart replaces the coordinator, as after a crash: what was in memory is gone.
func (l *lab) restart() {
	l.t.Helper()
	c := NewCoordinator(l.c.cfg, l.st, l.c.dialer, l.c.broker, nil)
	l.t.Cleanup(c.Shutdown)
	l.use(c)
	if err := c.RecoverOrphans(l.t.Context()); err != nil {
		l.t.Fatal(err)
	}
	l.start()
}

// at waits until d after the window opened and everything that was started has settled.
func (l *lab) at(d time.Duration) {
	l.t.Helper()
	if wait := time.Until(l.open.Add(d)); wait > 0 {
		time.Sleep(wait)
	} else if wait < 0 {
		l.t.Fatalf("%s after the window opened has already passed", d)
	}
	synctest.Wait()
}

// seen returns what has happened on a machine so far.
func (l *lab) seen(m *machine) machine {
	l.mu.Lock()
	defer l.mu.Unlock()
	return *m
}

func (l *lab) change(m *machine, fn func(*machine)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fn(m)
}

func (l *lab) run(ctx context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
	l.mu.Lock()
	m := l.machines[target.Address]
	see := *m
	isRun := strings.Contains(cmd, " run --non-interactive")
	switch {
	case see.off || isRun && see.dropsRun:
	case isRun:
		m.runs, m.cmds = append(m.runs, time.Now()), append(m.cmds, cmd)
	case strings.HasPrefix(cmd, ArcusBinaryLocal+" status"):
		m.checks = append(m.checks, time.Now())
	case strings.HasSuffix(cmd, " containers --json"):
		m.dockerAsked = append(m.dockerAsked, time.Now())
	}
	isRestart := strings.HasSuffix(cmd, " reboot --json")
	if isRestart && !see.off {
		m.asked = append(m.asked, time.Now())
	}
	l.mu.Unlock()

	if see.off || isRun && see.dropsRun {
		return bpssh.ExecResult{}, fmt.Errorf("ssh dial: %w", bpssh.ErrNoAnswer)
	}
	fail := func(msg string) (bpssh.ExecResult, error) {
		return bpssh.ExecResult{ExitCode: 1, Stderr: msg}, errors.New("exit status 1")
	}
	reply := func(v any) (bpssh.ExecResult, error) {
		b, err := json.Marshal(v)
		return bpssh.ExecResult{Stdout: string(b)}, err
	}
	switch {
	case isRestart:
		status := "restarting"
		switch {
		case see.answer != "" && see.answer != "-":
			return bpssh.ExecResult{Stdout: see.answer, ExitCode: 1}, errors.New("exit status 1")
		case see.noRestarts:
			status = "off"
		case !see.due:
			status = "not_due"
		case see.busyWith != "":
			return bpssh.ExecResult{Stdout: `{"schema_version":2,"status":"busy","busy":[{"name":"players","reason":"` + see.busyWith + `"}]}`}, nil
		}
		if status == "restarting" && !see.stuck {
			go l.goDown(m)
		}
		if see.answer == "-" {
			return bpssh.ExecResult{StartUncertain: true}, errors.New("connection reset")
		}
		return bpssh.ExecResult{Stdout: `{"schema_version":2,"status":"` + status + `"}`}, nil
	case strings.HasSuffix(cmd, " containers --json"):
		answer := bpssh.ExecResult{Stdout: `{"schema_version":2,"status":"not_installed"}`}
		if see.docker != nil {
			answer = *see.docker
		}
		if answer.ExitCode != 0 {
			return answer, fmt.Errorf("exit status %d", answer.ExitCode)
		}
		return answer, nil
	case isRun:
		time.Sleep(see.runTakes)
		l.mu.Lock()
		m.runsDone = append(m.runsDone, time.Now())
		l.mu.Unlock()
		if see.lose {
			return bpssh.ExecResult{StartUncertain: true}, errors.New("connection reset")
		}
		rep := TendRunReport{SchemaVersion: 2, Status: "completed", Stages: []TendStageResult{{Stage: "packages", Outcome: "ok"}}}
		if see.result != "" {
			rep.Status, rep.Error = see.result, "pacman: conflicting files"
		} else {
			l.change(m, func(m *machine) { m.packages = 0 })
		}
		return reply(rep)
	case strings.HasPrefix(cmd, ArcusBinaryLocal+" status"):
		time.Sleep(see.checkTakes)
		if see.noArcus {
			return fail("arcus: bad config")
		}
		if see.bare {
			return bpssh.ExecResult{ExitCode: 127, Stderr: "sh: 1: " + ArcusBinaryLocal + ": not found"}, errors.New("exit status 127")
		}
		return reply(ArcusStatus{SchemaVersion: 1, ArcusVersion: "0.22.0", Busy: see.arcusBusy,
			Profiles: []ProfileInfo{{Name: see.profile, On: true}},
			Dot:      DotStatus{Tracked: true, RepoRoot: "/opt/dot", Branch: "master", Commit: testSHA, Dirty: see.dirty}})
	case strings.HasPrefix(cmd, "/bin/sh -s"):
		if see.noFetch {
			return fail("could not resolve host")
		}
		dirty := 0
		if see.dirty {
			dirty = 1
		}
		return bpssh.ExecResult{Stdout: fmt.Sprintf("BRANCH=master\nLOCAL=%s\nUPSTREAM=%s\nDIRTY=%d\n---LOG---\n", testSHA, testSHA, dirty)}, nil
	case strings.Contains(cmd, " check"):
		time.Sleep(see.checkTakes)
		if see.noTend {
			return fail("database is locked")
		}
		if see.noTendBin {
			return bpssh.ExecResult{ExitCode: 127}, errors.New("exit status 127")
		}
		chk := TendCheckReport{
			SchemaVersion: 2, TendVersion: "0.7.0", OSBackend: "pacman", PackagesCount: see.packages, LockHeld: see.locked,
			Features: TendFeatures{Packages: true, Dotfiles: true, Arcus: true, AUR: "aurlock"},
			Dot:      &TendDotStatus{Dirty: see.dirty},
		}
		chk.Advisories.RebootRequired = see.due
		if see.oldTend {
			chk.TendVersion = "0.6.3"
		}
		if see.bare {
			chk.OSBackend, chk.Features, chk.Dot = "apt", TendFeatures{Packages: true}, nil
		}
		chk.Features.Reboot = !see.noRestarts
		if see.configErr != "" { // then it looks at nothing else
			chk.ConfigError, chk.Features, chk.Advisories = see.configErr, TendFeatures{}, TendAdvisories{}
		}
		if strings.Contains(cmd, "--probe-sudo") {
			ready := true
			chk.SudoReady = &ready
		}
		if see.runState != "" {
			if err := json.Unmarshal([]byte(see.runState), &chk.RunState); err != nil {
				return bpssh.ExecResult{}, err
			}
		}
		return reply(chk)
	}
	if strings.Contains(cmd, "approve-aur") {
		return bpssh.ExecResult{Stdout: `{"schema_version":2,"tend_version":"0.3.2","pkgbase":"demo","commit":"` + testSHA +
			`","approved":true,"approvals":{"status":"pushed","pushed_sha":"` + testSHA + `"},"status":"completed"}`}, nil
	}
	return bpssh.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
}

// goDown restarts a machine.
func (l *lab) goDown(m *machine) {
	time.Sleep(5 * time.Second)
	var downFor time.Duration
	l.change(m, func(m *machine) {
		m.off, m.restarted = true, append(m.restarted, time.Now())
		if downFor = m.downFor; downFor == 0 {
			downFor = time.Minute
		}
	})
	select {
	case <-l.t.Context().Done():
	case <-time.After(downFor):
		l.change(m, func(m *machine) { m.off, m.due = false, false })
	}
}

// offsets turns moments into times after the window opened, by the minute.
func (l *lab) offsets(at []time.Time) string {
	var out []string
	for _, a := range at {
		out = append(out, a.Sub(l.open).Truncate(time.Minute).String())
	}
	return strings.Join(out, " ")
}

func (l *lab) wantRuns(m *machine, want string) {
	l.t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if got := l.offsets(m.runs); got != want {
		l.t.Errorf("%s was updated at %q, want %q (checks at %s)", m.name, got, want, l.offsets(m.checks))
	}
}

func (l *lab) hostRuns(m *machine) store.HostRuns {
	l.t.Helper()
	runs, err := l.st.ListHostRuns(l.t.Context())
	if err != nil {
		l.t.Fatal(err)
	}
	return runs[m.id]
}

func (l *lab) verdict(m *machine) HostVerdict {
	l.t.Helper()
	hosts, err := l.st.ListManagedHostsWithStatus(l.t.Context())
	if err != nil {
		l.t.Fatal(err)
	}
	for _, h := range hosts {
		if h.Host.ID == m.id {
			return EvaluateHost(h, nil, nil)
		}
	}
	l.t.Fatalf("%s is gone", m.name)
	return HostVerdict{}
}

// click updates machines the way a click on the page does.
func (l *lab) click(ms ...*machine) ([]store.FleetJob, error) {
	l.t.Helper()
	var targets []FleetUpdateTarget
	for _, m := range ms {
		v := l.verdict(m)
		targets = append(targets, FleetUpdateTarget{HostID: m.id, Mode: v.UpdateMode, DotRev: v.PinnedDotRev})
	}
	_, jobs, _, err := l.c.EnqueueFleetUpdate(l.t.Context(), targets, "admin", l.token)
	return jobs, err
}

// incidents returns the open ones as "name: message", or only those of one kind.
func (l *lab) incidents(kind string) string {
	l.t.Helper()
	open, err := l.st.ListOpenIncidents(l.t.Context())
	if err != nil {
		l.t.Fatal(err)
	}
	var out []string
	for _, a := range open {
		if strings.HasSuffix(a.SourceKey, ":"+kind) {
			out = append(out, a.Source+": "+a.Message)
		}
	}
	return strings.Join(out, "\n")
}

func (l *lab) wantIncident(kind, want string) {
	l.t.Helper()
	if got := l.incidents(kind); want == "" && got != "" || !strings.HasPrefix(got, want) {
		l.t.Errorf("%s incidents = %q, want %q", kind, got, want)
	}
}

func night(t *testing.T, name string, fn func(l *lab)) {
	t.Helper()
	nightAt(t, name, 4*time.Hour, fn)
}

func nightAt(t *testing.T, name string, at time.Duration, fn func(l *lab)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) { fn(newLab(t, at)) })
	})
}

func TestNightlyUpdate(t *testing.T) {
	t.Parallel()
	night(t, "once a night, also with nothing to install", func(l *lab) {
		a := l.add("a", nil)
		b := l.add("b", func(m *machine) { m.packages = 0 }) // tend has steps of its own
		off := l.add("c", nil)
		if err := l.st.SetHostAutoUpdate(l.t.Context(), off.id, false); err != nil {
			l.t.Fatal(err)
		}
		stop := l.start()
		l.at(-time.Minute)
		l.wantRuns(a, "")
		l.at(nightlyWindow + time.Hour)
		l.wantRuns(a, "1m0s")
		l.wantRuns(b, "1m0s")
		l.wantRuns(off, "")
		l.wantIncident("update", "")
		if j := l.hostRuns(a).Last; j.Actor != store.ActorSchedule || j.Action != "full" || j.TargetRef != testSHA || j.Status != "succeeded" {
			l.t.Errorf("run = %+v", j)
		}
		stop()
		l.at(24*time.Hour - 10*time.Minute)
		l.start()
		l.at(24*time.Hour + 10*time.Minute)
		l.wantRuns(a, "1m0s 24h1m0s")
	})

	nightAt(t, "after midnight in the same window", 23*time.Hour+30*time.Minute, func(l *lab) {
		a := l.add("a", nil)
		b := l.add("b", nil)
		l.change(b, func(m *machine) { m.locked = true })
		l.start()
		l.at(50 * time.Minute)
		l.change(b, func(m *machine) { m.locked = false })
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(a, "1m0s")
		l.wantRuns(b, "56m0s")
		l.wantIncident("update", "")
	})

	night(t, "checks that fail or get only part are repeated every ten minutes", func(l *lab) {
		tend := l.add("tend", nil)
		fetch := l.add("fetch", nil)
		l.change(tend, func(m *machine) { m.noTend = true })
		l.change(fetch, func(m *machine) { m.noFetch = true })
		l.start()
		l.at(0)
		for _, m := range []*machine{tend, fetch} {
			l.change(m, func(m *machine) { m.checks = nil })
		}
		l.at(25 * time.Minute)
		for _, m := range []*machine{tend, fetch} {
			l.wantRuns(m, "")
			l.change(m, func(m *machine) { m.noTend, m.noFetch = false, false })
			if got := l.offsets(l.seen(m).checks); got != "0s 11m0s 22m0s" {
				l.t.Errorf("%s was checked at %q", m.name, got)
			}
		}
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(tend, "34m0s")
		l.wantRuns(fetch, "34m0s")
		l.wantIncident("update", "")
	})

	night(t, "a machine that is busy at first gets its turn later", func(l *lab) {
		tend := l.add("tend", nil)
		arcus := l.add("arcus", nil)
		l.change(tend, func(m *machine) { m.locked = true })
		l.change(arcus, func(m *machine) { m.arcusBusy = true })
		l.start()
		l.at(5 * time.Minute)
		for _, m := range []*machine{tend, arcus} {
			l.wantRuns(m, "")
			l.change(m, func(m *machine) { m.locked, m.arcusBusy = false, false })
		}
		l.at(30 * time.Minute)
		l.wantRuns(tend, "12m0s")
		l.wantRuns(arcus, "12m0s")
	})

	night(t, "a script that keeps checking a machine doesn't hold up its update", func(l *lab) {
		a := l.add("a", nil)
		l.change(a, func(m *machine) { m.checkTakes = 40 * time.Second })
		l.start()
		ctx, stop := context.WithCancel(l.t.Context())
		defer stop()
		go func() {
			for ctx.Err() == nil {
				j, err := l.c.EnqueueRefresh(ctx, a.id, "api:script", false)
				for err == nil && j.IsActiveStatus() {
					time.Sleep(time.Second)
					j, err = l.st.GetFleetJob(ctx, j.ID)
				}
			}
		}()
		l.at(10 * time.Minute)
		if len(l.seen(a).runs) != 1 {
			l.t.Errorf("%s was updated at %q in the first 10 minutes", a.name, l.offsets(l.seen(a).runs))
		}
		l.wantIncident("update", "")
	})

	night(t, "a job of a script doesn't stop the hourly check, nor the one after waking up", func(l *lab) {
		a := l.add("a", nil)
		b := l.add("b", func(m *machine) { m.off = true })
		for _, m := range []*machine{a, b} {
			if err := l.st.SetHostAutoUpdate(l.t.Context(), m.id, false); err != nil {
				l.t.Fatal(err)
			}
			if _, err := l.st.CreateFleetJob(l.t.Context(), store.FleetJob{HostID: m.id, Kind: "preview", Actor: "api:script", Status: "running"}); err != nil {
				l.t.Fatal(err)
			}
			l.change(m, func(m *machine) { m.checks = nil })
		}
		l.start()
		l.at(20 * time.Minute)
		l.change(b, func(m *machine) { m.off = false })
		l.at(25 * time.Minute)
		if len(l.seen(b).checks) != 1 {
			l.t.Errorf("b woke up and was checked at %q", l.offsets(l.seen(b).checks))
		}
		l.at(90 * time.Minute)
		if len(l.seen(a).checks) == 0 {
			l.t.Error("a wasn't checked for an hour and a half")
		}
	})

	night(t, "one that is busy when the dotfiles are tried again gets its turn too", func(l *lab) {
		a := l.add("a", nil)
		l.c.cfg.FleetPollInterval = 0
		l.change(a, func(m *machine) { m.noFetch = true })
		l.start()
		l.at(5 * time.Minute)
		l.change(a, func(m *machine) { m.noFetch, m.locked = false, true })
		l.at(15 * time.Minute)
		l.change(a, func(m *machine) { m.locked = false })
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(a, "23m0s")
		l.wantIncident("update", "")
	})

	night(t, "a machine that wakes up during the window is updated then", func(l *lab) {
		a := l.add("a", nil)
		l.change(a, func(m *machine) { m.off = true })
		l.start()
		l.at(35 * time.Minute)
		if v := l.verdict(a); v.UpdateBlocked != "it's off" {
			l.t.Errorf("blocked = %q", v.UpdateBlocked)
		}
		l.change(a, func(m *machine) { m.off = false })
		l.at(time.Hour)
		l.wantRuns(a, "36m0s")
		l.wantIncident("contact", "")
	})

	night(t, "a run that can't connect doesn't count", func(l *lab) {
		a := l.add("a", nil)
		l.change(a, func(m *machine) { m.dropsRun = true })
		l.start()
		l.at(time.Minute + 30*time.Second)
		r := l.hostRuns(a)
		if r.Last != nil || r.LastTry.IsZero() {
			l.t.Fatalf("runs = %+v", r)
		}
		l.wantIncident("update", "")
		l.at(20 * time.Minute)
		jobs, err := l.st.ListFleetJobs(l.t.Context(), a.id, 100)
		if err != nil {
			l.t.Fatal(err)
		}
		tries := 0
		for _, j := range jobs {
			if j.Kind == "tend_run" {
				tries++
				if j.Status != "cancelled" {
					l.t.Errorf("run is %s: %s", j.Status, j.ErrorText)
				}
			}
		}
		if tries != 2 {
			l.t.Errorf("%d attempts in 20 minutes, want 2", tries)
		}
		l.change(a, func(m *machine) { m.dropsRun = false })
		l.at(40 * time.Minute)
		l.wantRuns(a, "21m0s")
		l.wantIncident("update", "")
	})

	night(t, "unsaved dotfiles leave the packages", func(l *lab) {
		a := l.add("a", func(m *machine) { m.dirty = true })
		pc := l.add("pc", func(m *machine) { m.dirty = true })
		if err := l.st.SetHostAutoUpdate(l.t.Context(), pc.id, false); err != nil {
			l.t.Fatal(err)
		}
		if _, err := l.click(pc); err != nil {
			l.t.Fatal(err)
		}
		l.start()
		l.at(10 * time.Minute)
		l.wantRuns(a, "1m0s")
		for _, m := range []*machine{a, pc} {
			if cmds := l.seen(m).cmds; len(cmds) != 1 || !strings.Contains(cmds[0], "--only packages,post-checks") {
				l.t.Errorf("%s ran %q", m.name, cmds)
			}
			if j := l.hostRuns(m).LastSucceeded; j == nil || j.Action != "os_only" {
				l.t.Errorf("%s: last run = %+v", m.name, j)
			}
		}
	})

	night(t, "dotfiles that can't be fetched leave the packages after an hour", func(l *lab) {
		m := l.add("a", func(m *machine) { m.noFetch = true })
		l.start()
		l.at(55 * time.Minute)
		l.wantRuns(m, "")
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(m, "1h0m0s")
		if j := l.hostRuns(m).Last; j == nil || j.Action != "os_only" || j.TargetRef != "" {
			l.t.Errorf("ran %+v", j)
		}
		l.wantIncident("update", "")
	})

	night(t, "an update that began just before the window counts for tonight", func(l *lab) {
		m := l.add("a", nil)
		l.start()
		l.at(-time.Minute)
		if _, err := l.click(m); err != nil {
			l.t.Fatal(err)
		}
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(m, "-1m0s")
		l.wantIncident("update", "")
	})

	night(t, "an update by hand counts for tonight", func(l *lab) {
		m := l.add("a", nil)
		l.at(3 * time.Minute)
		l.change(m, func(m *machine) {
			m.runState = fmt.Sprintf(`{"schema_version":2,"run_id":"by-hand","status":"completed","finished_at":"%s","stages":[{"stage":"packages","outcome":"ok"}]}`,
				time.Now().UTC().Format(time.RFC3339))
		})
		l.start()
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(m, "")
		l.wantIncident("update", "")
	})

	night(t, "a retry leaves the incident open until it has worked", func(l *lab) {
		m := l.add("a", func(m *machine) { m.result = "failed" })
		l.start()
		l.at(5 * time.Minute)
		l.wantIncident("update", "a: The last update failed")
		l.change(m, func(m *machine) { m.result = "" })
		l.login()
		if _, err := l.click(m); err != nil {
			l.t.Fatal(err)
		}
		l.at(6*time.Minute + 30*time.Second)
		l.wantIncident("update", "a: The last update failed")
		l.at(9 * time.Minute)
		l.wantIncident("update", "")
	})

	night(t, "losing contact with the retry leaves it open too", func(l *lab) {
		m := l.add("a", func(m *machine) { m.result = "failed" })
		l.start()
		l.at(5 * time.Minute)
		l.change(m, func(m *machine) { m.lose = true })
		l.login()
		if _, err := l.click(m); err != nil {
			l.t.Fatal(err)
		}
		l.at(20 * time.Minute)
		if v := l.verdict(m); v.State != "reconcile" {
			l.t.Errorf("state = %s", v.State)
		}
		l.wantIncident("update", "a: The last update failed")
	})

	night(t, "a run that fails counts and is reported at once", func(l *lab) {
		a := l.add("a", func(m *machine) { m.result = "failed" })
		l.start()
		l.at(time.Minute + 30*time.Second)
		l.wantIncident("update", "")
		l.at(3*time.Minute + 30*time.Second)
		l.wantIncident("update", "a: The last update failed: pacman: conflicting files")
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(a, "1m0s")
		l.change(a, func(m *machine) { m.result = "" })
		if _, err := l.click(a); err == nil {
			l.t.Fatal("a session that has been idle for hours started an update")
		}
	})

	night(t, "a click during the window counts for tonight", func(l *lab) {
		a := l.add("a", nil)
		l.start()
		l.at(20 * time.Second)
		if _, err := l.click(a); err != nil {
			l.t.Fatal(err)
		}
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(a, "0s")
		l.wantIncident("update", "")
	})

	night(t, "the switch is checked again when a run starts", func(l *lab) {
		a := l.add("a", nil)
		l.c.onBeforeStart = func() {
			if h := l.verdict(a); h.State == "updating" {
				if err := l.st.SetHostAutoUpdate(context.Background(), a.id, false); err != nil {
					l.t.Error(err)
				}
			}
		}
		l.start()
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(a, "")
		l.wantIncident("update", "")
		jobs, _ := l.st.ListFleetJobs(l.t.Context(), a.id, 100)
		i := slices.IndexFunc(jobs, func(j store.FleetJob) bool { return j.Kind == "tend_run" })
		if i < 0 || jobs[i].Status != "failed" || jobs[i].StartedAt != nil || !strings.Contains(jobs[i].ErrorText, "nightly updates are off") {
			l.t.Errorf("jobs = %+v", jobs)
		}
	})

	night(t, "nothing runs without HTTPS", func(l *lab) {
		a := l.add("a", nil)
		l.c.cfg.SecureCookies = false
		l.start()
		l.at(20 * time.Minute)
		l.wantRuns(a, "")
	})
}

// Only tend can be asked on a machine without arcus, so everything hangs on its answer.
func TestMachineWithoutArcus(t *testing.T) {
	t.Parallel()
	check := func(l *lab, m *machine) (store.FleetJob, store.ManagedHostSnapshot) {
		l.t.Helper()
		j, err := l.c.EnqueueRefresh(l.t.Context(), m.id, "admin", true)
		if err != nil {
			l.t.Fatal(err)
		}
		j = waitJobTerminal(l.t, l.st, j.ID)
		s, err := l.st.GetManagedHostSnapshot(l.t.Context(), m.id)
		if err != nil {
			l.t.Fatal(err)
		}
		return j, s
	}

	night(t, "updates itself at night", func(l *lab) {
		m := l.add("server", func(m *machine) { m.bare = true })
		if v := l.verdict(m); v.UpdateMode != "full" || v.PackagesCount != 3 {
			l.t.Fatalf("before the update: %+v", v)
		}
		l.start()
		l.at(30 * time.Minute)
		l.wantRuns(m, "1m0s")
		if v := l.verdict(m); v.State != "clean" || v.PackagesCount != 0 {
			l.t.Errorf("after the update: %s", v.State)
		}
		l.wantIncident("update", "")
	})

	night(t, "forgets an arcus that was removed", func(l *lab) {
		m := l.add("server", nil)
		if _, s := check(l, m); s.ArcusVersion == "" || !s.DotTracked {
			l.t.Fatalf("with arcus: %+v", s)
		}
		l.change(m, func(m *machine) { m.bare = true })
		if j, s := check(l, m); j.Status != "succeeded" || s.ArcusVersion != "" || s.DotTracked || s.StatusJSON != "{}" || s.CompleteAt == nil {
			l.t.Errorf("without arcus: %s, %+v", j.Status, s)
		}
	})

	night(t, "isn't checked unless tend answers", func(l *lab) {
		m := l.add("server", func(m *machine) { m.bare, m.noTend = true, true })
		j, s := check(l, m)
		if j.Status != "failed" || s.Reachable || !s.Answered || s.CompleteAt != nil || !strings.Contains(s.LastError, "database is locked") {
			l.t.Errorf("%s, %+v", j.Status, s)
		}
		if v := l.verdict(m); v.UpdateBlocked != "it can't be checked" {
			l.t.Errorf("blocked because %s", v.UpdateBlocked)
		}
	})

	night(t, "has neither arcus nor tend", func(l *lab) {
		m := l.add("server", func(m *machine) { m.bare, m.noTendBin = true, true })
		if j, s := check(l, m); j.Status != "succeeded" || !s.Reachable || s.CompleteAt != nil {
			l.t.Errorf("%s, %+v", j.Status, s)
		}
		if v := l.verdict(m); v.UpdateBlocked != "tend isn't installed" || v.State == "clean" {
			l.t.Errorf("%s, blocked because %s", v.State, v.UpdateBlocked)
		}
	})
}

// The key that known_hosts vouched for is the only one that counts from then on.
func TestCheckSavesHostKey(t *testing.T) {
	const key = "ssh-ed25519 AAAA"
	var asked []string
	st, c, _, _ := openFleetTestEnv(t, &fakeDialer{fn: func(_ context.Context, target bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
		asked = append(asked, target.HostKey)
		return bpssh.ExecResult{ExitCode: 127, HostKey: key}, errors.New("exit status 127")
	}})
	h, err := st.CreateManagedHost(t.Context(), store.ManagedHost{Name: "a", Address: "192.0.2.7", SSHUser: "ops", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"", key} {
		asked = nil
		j, err := c.EnqueueRefresh(t.Context(), h.ID, "admin", false)
		if err != nil {
			t.Fatal(err)
		}
		waitJobTerminal(t, st, j.ID)
		if len(asked) == 0 || asked[0] != want {
			t.Errorf("connected with %q, want %q first", asked, want)
		}
	}
	if h, err = st.GetManagedHost(t.Context(), h.ID); err != nil || h.HostKey != key || h.ConfigVersion != 1 {
		t.Errorf("saved %q, version %d, %v", h.HostKey, h.ConfigVersion, err)
	}
}

func TestNightlyUpdateAfterRestart(t *testing.T) {
	t.Parallel()
	night(t, "a finished run isn't repeated", func(l *lab) {
		a := l.add("a", nil)
		stop := l.start()
		l.at(10 * time.Minute)
		stop()
		l.c.Shutdown()
		l.restart()
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(a, "1m0s")
		l.wantIncident("update", "")
	})

	// queue leaves a scheduled run behind like a coordinator that crashed.
	queue := func(l *lab, m *machine, runID string) store.FleetJob {
		l.t.Helper()
		ctx := l.t.Context()
		b, err := l.st.CreateScheduledBatch(ctx, "batch-"+runID, l.open.Add(nightlyWindow))
		if err != nil {
			l.t.Fatal(err)
		}
		j, err := l.st.CreateTendRunJob(ctx, m.id, b.Actor, "", b.ID, runID, testSHA, "full")
		if err != nil {
			l.t.Fatal(err)
		}
		return j
	}

	night(t, "a run that was still queued starts over", func(l *lab) {
		a := l.add("a", nil)
		l.at(5 * time.Minute)
		queue(l, a, "run-1")
		l.restart()
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(a, "15m0s")
	})

	night(t, "a run that was cut off is settled, not repeated", func(l *lab) {
		a := l.add("a", nil)
		l.at(5 * time.Minute)
		j := queue(l, a, "run-1")
		if _, _, err := l.st.StartMutationJob(l.t.Context(), j.ID); err != nil {
			l.t.Fatal(err)
		}
		done := time.Now().Add(time.Second).UTC().Format(time.RFC3339)
		l.change(a, func(m *machine) {
			m.runState = `{"schema_version":2,"run_id":"run-1","status":"completed","finished_at":"` + done + `","stages":[{"stage":"packages","outcome":"ok"}]}`
		})
		l.restart()
		if v := l.verdict(a); v.State != "reconcile" {
			l.t.Errorf("state = %s", v.State)
		}
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(a, "")
		l.wantIncident("update", "")
		if r := l.hostRuns(a); r.LastSucceeded == nil || r.LastSucceeded.ID != j.ID {
			l.t.Errorf("runs = %+v", r)
		}
	})
}

// The machine Backplane runs on may restart it, which would cut off every other update.
func TestOwnMachineUpdatesAlone(t *testing.T) {
	t.Parallel()
	night(t, "while others are checked, wake up or update", func(l *lab) {
		own := l.add("own", nil)
		h, err := l.st.GetManagedHost(l.t.Context(), own.id)
		if err != nil {
			l.t.Fatal(err)
		}
		h.Tags = "controller"
		if _, err := l.st.UpdateManagedHost(l.t.Context(), h); err != nil {
			l.t.Fatal(err)
		}
		slow := l.add("slow", nil)
		late := l.add("late", nil)
		l.change(own, func(m *machine) { m.runTakes = 30 * time.Minute })
		l.change(slow, func(m *machine) { m.checkTakes = 80 * time.Second })
		l.change(late, func(m *machine) { m.off = true })
		l.start()
		l.at(15 * time.Minute)
		l.change(late, func(m *machine) { m.off = false })
		l.at(nightlyWindow + 10*time.Minute)
		o, s, w := l.seen(own), l.seen(slow), l.seen(late)
		if len(o.runs) != 1 || len(s.runs) != 1 || len(w.runs) != 1 {
			l.t.Fatalf("own %v, slow %v, late %v", o.runs, s.runs, w.runs)
		}
		if o.runs[0].Before(s.runsDone[0]) {
			l.t.Errorf("own started at %s, before slow was done at %s", l.offsets(o.runs), l.offsets(s.runsDone))
		}
		if w.runs[0].Before(o.runsDone[0]) {
			l.t.Errorf("late started at %s, before own was done at %s", l.offsets(w.runs), l.offsets(o.runsDone))
		}
	})

	night(t, "while another one updates out of contact", func(l *lab) {
		own, pc := l.add("own", nil), l.add("pc", func(m *machine) { m.lose = true })
		h, err := l.st.GetManagedHost(l.t.Context(), own.id)
		if err != nil {
			l.t.Fatal(err)
		}
		h.Tags = "controller"
		if _, err := l.st.UpdateManagedHost(l.t.Context(), h); err != nil {
			l.t.Fatal(err)
		}
		l.start()
		l.at(2 * time.Minute)
		l.change(pc, func(m *machine) { m.locked = true })
		l.at(30 * time.Minute)
		l.wantRuns(own, "")
		l.change(pc, func(m *machine) { m.locked = false })
		l.at(nightlyWindow + 10*time.Minute)
		if n := len(l.seen(own).runs); n != 1 {
			l.t.Errorf("own was updated %d times", n)
		}
	})
}

func TestUpdateByClick(t *testing.T) {
	t.Parallel()
	night(t, "of a machine that has just been turned off", func(l *lab) {
		a := l.add("a", nil)
		if err := l.st.SetHostAutoUpdate(l.t.Context(), a.id, false); err != nil {
			l.t.Fatal(err)
		}
		l.change(a, func(m *machine) { m.off = true })
		l.start()
		jobs, err := l.click(a)
		if err != nil {
			l.t.Fatal(err)
		}
		l.at(-5 * time.Minute)
		if j, _ := l.st.GetFleetJob(l.t.Context(), jobs[0].ID); j.Status != "cancelled" {
			l.t.Errorf("run is %s: %s", j.Status, j.ErrorText)
		}
		if v := l.verdict(a); v.UpdateBlocked != "it's off" {
			l.t.Errorf("blocked = %q", v.UpdateBlocked)
		}
		l.at(2 * time.Hour)
		l.wantIncident("update", "")
		l.wantIncident("contact", "") // it is expected to be off
	})

	for name, tt := range map[string]struct {
		change func(*machine)
		mode   string // of the update that runs, if any
	}{
		"and tend stops answering":          {func(m *machine) { m.noTend = true }, ""},
		"and the dotfiles can't be fetched": {func(m *machine) { m.noFetch = true }, "os_only"},
	} {
		night(t, "while the machine is being checked, "+name, func(l *lab) {
			m := l.add("a", nil)
			l.change(m, func(m *machine) { tt.change(m); m.checkTakes = 10 * time.Second })
			if _, err := l.c.EnqueueRefresh(l.t.Context(), m.id, store.ActorPoller, false); err != nil {
				l.t.Fatal(err)
			}
			time.Sleep(5 * time.Second)
			if _, err := l.click(m); err != nil {
				l.t.Fatal(err)
			}
			l.at(0)
			mode := ""
			if j := l.hostRuns(m).Last; j != nil {
				mode = j.Action
			}
			if mode != tt.mode {
				l.t.Errorf("ran %q, want %q", mode, tt.mode)
			}
		})
	}

	night(t, "while Backplane's own machine updates", func(l *lab) {
		own, pc := l.add("own", nil), l.add("pc", nil)
		h, err := l.st.GetManagedHost(l.t.Context(), own.id)
		if err != nil {
			l.t.Fatal(err)
		}
		h.Tags = "controller"
		if _, err := l.st.UpdateManagedHost(l.t.Context(), h); err != nil {
			l.t.Fatal(err)
		}
		if _, err := l.click(own); err != nil {
			l.t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		if _, err := l.click(pc); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "own runs Backplane and is updating") {
			l.t.Errorf("click on pc: %v", err)
		}
		time.Sleep(3 * time.Minute)
		if _, err := l.click(pc); err != nil {
			l.t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		if _, err := l.click(own); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "wait for the update of pc") {
			l.t.Errorf("click on own: %v", err)
		}
	})

	night(t, "while Backplane's own machine updates out of contact", func(l *lab) {
		own, pc := l.add("own", func(m *machine) { m.lose = true }), l.add("pc", nil)
		h, err := l.st.GetManagedHost(l.t.Context(), own.id)
		if err != nil {
			l.t.Fatal(err)
		}
		h.Tags = "controller"
		if _, err := l.st.UpdateManagedHost(l.t.Context(), h); err != nil {
			l.t.Fatal(err)
		}
		if _, err := l.click(own); err != nil {
			l.t.Fatal(err)
		}
		l.change(own, func(m *machine) { m.locked = true })
		refused := func(when string) {
			l.t.Helper()
			if _, err := l.click(pc); !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "own runs Backplane and is updating") {
				l.t.Errorf("click on pc %s: %v", when, err)
			}
		}
		time.Sleep(own.runTakes + time.Second)
		if v := l.verdict(own); v.State != "reconcile" {
			l.t.Fatalf("state = %s", v.State)
		}
		refused("right after contact was lost")
		time.Sleep(5 * time.Minute)
		refused("after a check that found it running")
		l.change(own, func(m *machine) { m.checkTakes = 30 * time.Second })
		if _, err := l.c.EnqueueRefresh(l.t.Context(), own.id, store.ActorPoller, false); err != nil {
			l.t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		refused("during a check")
		time.Sleep(time.Hour)
		l.login()
		if _, err := l.click(pc); err != nil {
			l.t.Errorf("click on pc an hour later: %v", err)
		}
	})

	night(t, "once Backplane's own machine turns out to be done", func(l *lab) {
		own, pc := l.add("own", func(m *machine) { m.lose = true }), l.add("pc", nil)
		h, err := l.st.GetManagedHost(l.t.Context(), own.id)
		if err != nil {
			l.t.Fatal(err)
		}
		h.Tags = "controller"
		if _, err := l.st.UpdateManagedHost(l.t.Context(), h); err != nil {
			l.t.Fatal(err)
		}
		if _, err := l.click(own); err != nil {
			l.t.Fatal(err)
		}
		time.Sleep(own.runTakes + 5*time.Minute)
		if _, err := l.click(pc); err != nil {
			l.t.Errorf("click on pc: %v", err)
		}
	})

	night(t, "while the machine is being checked", func(l *lab) {
		a := l.add("a", nil)
		l.change(a, func(m *machine) { m.checkTakes = 30 * time.Second })
		if _, err := l.c.EnqueueRefresh(l.t.Context(), a.id, store.ActorPoller, false); err != nil {
			l.t.Fatal(err)
		}
		begin := time.Now()
		for _, wait := range []time.Duration{10 * time.Second, 30 * time.Second} { // arcus status, tend check
			time.Sleep(wait)
			if v := l.verdict(a); v.UpdateMode != "full" || v.State != "ready" {
				l.t.Errorf("%s into the check: mode %q, state %q, blocked by %q", time.Since(begin), v.UpdateMode, v.State, v.UpdateBlocked)
			}
		}
		if _, err := l.click(a); err != nil {
			l.t.Fatal(err)
		}
		if v := l.verdict(a); v.State != "updating" {
			l.t.Errorf("state = %s", v.State)
		}
		time.Sleep(5 * time.Minute)
		if runs := l.seen(a).runs; len(runs) != 1 || runs[0].Sub(begin) < time.Minute || l.hostRuns(a).LastSucceeded == nil {
			l.t.Errorf("runs = %v, begin %v, %+v", runs, begin, l.hostRuns(a))
		}
	})
}

func TestBackgroundChecks(t *testing.T) {
	t.Parallel()
	night(t, "every hour, and soon after a machine wakes up", func(l *lab) {
		a := l.add("a", nil)
		pc := l.add("pc", nil)
		broken := l.add("broken", nil)
		for _, m := range []*machine{a, pc, broken} {
			if err := l.st.SetHostAutoUpdate(l.t.Context(), m.id, false); err != nil {
				l.t.Fatal(err)
			}
			l.change(m, func(m *machine) { m.checks = nil })
		}
		l.change(pc, func(m *machine) { m.off = true })
		l.start()
		l.at(80 * time.Minute)
		l.change(pc, func(m *machine) { m.off = false })
		l.change(broken, func(m *machine) { m.noArcus = true })
		l.at(140 * time.Minute)
		if got := l.offsets(l.seen(a).checks); got != "50m0s 1h51m0s" {
			l.t.Errorf("a was checked at %q", got)
		}
		if got := l.offsets(l.seen(pc).checks); got != "1h20m0s" {
			l.t.Errorf("pc was checked at %q", got)
		}
		// It accepts connections all the time, so only the pause keeps it from being checked every minute.
		if got := l.offsets(l.seen(broken).checks); got != "50m0s 1h51m0s 1h52m0s 2h2m0s 2h12m0s" {
			l.t.Errorf("broken was checked at %q", got)
		}
	})

	night(t, "at once where an approval has to arrive", func(l *lab) {
		a := l.add("a", nil)
		b := l.add("b", nil)
		off := l.add("off", nil)
		l.change(off, func(m *machine) { m.off = true })
		j, err := l.c.EnqueueRefresh(l.t.Context(), off.id, "admin", false)
		if err != nil {
			l.t.Fatal(err)
		}
		waitJobTerminal(l.t, l.st, j.ID)
		l.change(b, func(m *machine) { m.checks = nil })
		if _, err := l.c.EnqueueAURApprove(l.t.Context(), a.id, "admin", l.token, "demo", testSHA, false); err != nil {
			l.t.Fatal(err)
		}
		l.at(0)
		if n := len(l.seen(b).checks); n != 1 {
			l.t.Errorf("b was checked %d times", n)
		}
		jobs, _ := l.st.ListFleetJobs(l.t.Context(), off.id, 100)
		if n := len(jobs); n != 2 {
			l.t.Errorf("a machine that is off got %d checks, want the 2 from before", n)
		}
	})
}

func TestProblems(t *testing.T) {
	t.Parallel()
	night(t, "a missed window is reported until an update has run", func(l *lab) {
		a := l.add("a", nil)
		l.change(a, func(m *machine) { m.off = true })
		l.start()
		l.at(nightlyWindow - time.Minute)
		l.wantIncident("update", "")
		l.at(nightlyWindow + time.Minute + time.Second)
		l.wantIncident("update", "a: No nightly update ran on "+l.open.Format("Mon 2 Jan")+". Right now it's off.")
		l.change(a, func(m *machine) { m.off = false })
		l.at(nightlyWindow + 10*time.Minute)
		l.wantRuns(a, "") // waits for the next window or a click
		l.wantIncident("update", "a: No nightly update ran on "+l.open.Format("Mon 2 Jan")+".")

		l.login()
		if _, err := l.click(a); err != nil {
			l.t.Fatal(err)
		}
		time.Sleep(a.runTakes + 10*time.Second)
		l.wantIncident("update", "")
	})

	night(t, "an update by hand ends it too, if it had the packages", func(l *lab) {
		a := l.add("a", func(m *machine) { m.result = "failed" })
		l.start()
		l.at(5 * time.Minute)
		l.wantIncident("update", "a: The last update failed")
		state := func(outcome string) string {
			return `{"schema_version":2,"run_id":"by-hand","status":"completed","finished_at":"` + time.Now().UTC().Format(time.RFC3339) +
				`","stages":[{"stage":"packages","outcome":"` + outcome + `"}]}`
		}
		l.change(a, func(m *machine) { m.runState = state("skipped") })
		l.at(70 * time.Minute)
		l.wantIncident("update", "a: The last update failed")
		l.change(a, func(m *machine) { m.runState = state("ok") })
		l.at(140 * time.Minute)
		l.wantIncident("update", "")
	})

	night(t, "turning the switch on reports nothing from before", func(l *lab) {
		a := l.add("a", nil)
		if err := l.st.SetHostAutoUpdate(l.t.Context(), a.id, false); err != nil {
			l.t.Fatal(err)
		}
		l.at(nightlyWindow + 10*time.Minute)
		if err := l.st.SetHostAutoUpdate(l.t.Context(), a.id, true); err != nil {
			l.t.Fatal(err)
		}
		l.start()
		l.at(nightlyWindow + 20*time.Minute)
		l.wantIncident("update", "")
		l.wantRuns(a, "")
	})

	night(t, "lost contact is reported after an hour, only if the machine updates itself", func(l *lab) {
		a := l.add("a", nil)
		pc := l.add("pc", nil)
		if err := l.st.SetHostAutoUpdate(l.t.Context(), pc.id, false); err != nil {
			l.t.Fatal(err)
		}
		l.change(a, func(m *machine) { m.off = true })
		l.change(pc, func(m *machine) { m.off = true })
		l.start()
		l.at(59 * time.Minute)
		l.wantIncident("contact", "")
		l.at(62 * time.Minute)
		if got := l.incidents("contact"); got != "a: No contact since "+l.open.Format("Mon 2 Jan 15:04")+"." {
			l.t.Errorf("contact incidents = %q", got)
		}
		l.change(a, func(m *machine) { m.off = false })
		l.at(65 * time.Minute)
		l.wantIncident("contact", "")
	})

	night(t, "a machine that is back but can't be checked is reported as that", func(l *lab) {
		a := l.add("a", func(m *machine) { m.off = false })
		l.change(a, func(m *machine) { m.off = true })
		l.start()
		l.at(62 * time.Minute)
		l.wantIncident("contact", "a: No contact since ")
		l.change(a, func(m *machine) { m.off, m.noArcus = false, true })
		l.at(65 * time.Minute)
		l.wantIncident("contact", "")
		l.at(130 * time.Minute)
		l.wantIncident("contact", "a: It answers, but every check has failed since ")
		if got := l.incidents("contact"); !strings.Contains(got, "arcus: bad config") {
			l.t.Errorf("incident = %q", got)
		}
	})

	night(t, "an unknown result is reported after an hour", func(l *lab) {
		a := l.add("a", func(m *machine) { m.lose = true })
		l.start()
		l.at(50 * time.Minute)
		l.wantIncident("update", "")
		if v := l.verdict(a); v.State != "reconcile" {
			l.t.Errorf("state = %s", v.State)
		}
		l.at(65 * time.Minute)
		l.wantIncident("update", "a: Contact was lost during the last update")
		l.wantRuns(a, "1m0s")
		if err := l.st.ClearHostReconcile(l.t.Context(), a.id); err != nil {
			l.t.Fatal(err)
		}
		l.at(70 * time.Minute)
		l.wantIncident("update", "")
	})
}

func TestWindow(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no time zone database")
	}
	at := func(s string) time.Time {
		tm, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	for _, tc := range []struct {
		name, now string
		at        time.Duration
		open      string // of the newest window
		isOpen    bool
		closed    string // opening of the last one that has closed
	}{
		{"before", "2026-07-02 03:59", 4 * time.Hour, "2026-07-01 04:00", false, "2026-07-01 04:00"},
		{"opening", "2026-07-02 04:00", 4 * time.Hour, "2026-07-02 04:00", true, "2026-07-01 04:00"},
		{"last minute", "2026-07-02 06:59", 4 * time.Hour, "2026-07-02 04:00", true, "2026-07-01 04:00"},
		{"closed", "2026-07-02 07:00", 4 * time.Hour, "2026-07-02 04:00", false, "2026-07-02 04:00"},
		{"evening before midnight", "2026-07-01 23:30", 23 * time.Hour, "2026-07-01 23:00", true, "2026-06-30 23:00"},
		{"evening after midnight", "2026-07-02 01:59", 23 * time.Hour, "2026-07-01 23:00", true, "2026-06-30 23:00"},
		{"evening closed", "2026-07-02 02:00", 23 * time.Hour, "2026-07-01 23:00", false, "2026-07-01 23:00"},
		{"new year", "2027-01-01 00:10", 23*time.Hour + 30*time.Minute, "2026-12-31 23:30", true, "2026-12-30 23:30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Coordinator{}
			c.cfg.FleetUpdateAt = tc.at
			now := at(tc.now)
			w := lastWindow(now, tc.at)
			if !w.Open.Equal(at(tc.open)) || now.Before(w.Close) != tc.isOpen {
				t.Errorf("window %v to %v", w.Open, w.Close)
			}
			if closed := c.lastClosedWindow(now); !closed.Open.Equal(at(tc.closed)) {
				t.Errorf("last closed window opened %v, want %s", closed.Open, tc.closed)
			}
		})
	}

	// Minute by minute across both clock changes, also for times that don't exist or come twice.
	for _, day := range []string{"2026-03-28 12:00", "2026-10-24 12:00"} {
		for _, updateAt := range []time.Duration{0, 90 * time.Minute, 2 * time.Hour, 2*time.Hour + 30*time.Minute, 4 * time.Hour, 23 * time.Hour} {
			opened := map[time.Time]int{}
			from := at(day)
			for m := range 48 * 60 {
				now := from.Add(time.Duration(m) * time.Minute)
				if w := lastWindow(now, updateAt); now.Before(w.Close) {
					opened[w.Open]++
				}
			}
			for open, minutes := range opened {
				if len(opened) != 2 || minutes != int(nightlyWindow/time.Minute) {
					t.Errorf("%s at %s: window from %v is open for %d minutes, %d windows", day, updateAt, open, minutes, len(opened))
				}
			}
		}
	}
}

func TestNextUpdate(t *testing.T) {
	c := &Coordinator{}
	c.cfg.FleetUpdateAt = 23 * time.Hour
	day := time.Date(2026, 7, 1, 0, 0, 0, 0, time.Local)
	for _, tc := range []struct{ now, open time.Duration }{
		{time.Hour, -time.Hour}, // still open from yesterday
		{2 * time.Hour, 23 * time.Hour},
		{23 * time.Hour, 23 * time.Hour},
		{26 * time.Hour, 47 * time.Hour},
	} {
		if w := c.NextUpdate(day.Add(tc.now)); !w.Open.Equal(day.Add(tc.open)) {
			t.Errorf("at %s the next window opens %v, want %v", tc.now, w.Open, day.Add(tc.open))
		}
	}
}

// While an update runs on one machine, whatever else wants to look at that one waits, and only that.
func TestReadsOfABusyMachineDontStopOthers(t *testing.T) {
	night(t, "", func(l *lab) {
		busy, other := l.add("alpha", func(m *machine) { m.runTakes = time.Hour }), l.add("beta", nil)
		l.start()
		l.at(5 * time.Hour)
		l.login()
		if _, err := l.click(busy); err != nil {
			l.t.Fatal(err)
		}
		time.Sleep(time.Second)
		ctx, cancel := context.WithCancel(l.t.Context())
		defer cancel()
		for range 2 * cap(l.c.readSem) {
			go func() { _, _ = l.c.FetchAURDiff(ctx, busy.id, "demo", testSHA) }()
		}
		waiting := map[int64]bool{}
		check := func(m *machine, probe bool) int64 {
			job, err := l.c.EnqueueRefresh(l.t.Context(), m.id, "admin", probe)
			if err != nil {
				l.t.Fatal(err)
			}
			return job.ID
		}
		for range 4 {
			waiting[check(busy, false)] = true
		}
		// Only one that also tests the sudo rules is worth another one, and that one does for all.
		waiting[check(busy, true)] = true
		waiting[check(busy, false)] = true
		waiting[check(busy, true)] = true
		if len(waiting) != 2 {
			l.t.Errorf("%d checks wait for the busy machine, want 2", len(waiting))
		}
		job := check(other, false)
		time.Sleep(10 * time.Second)
		if j, err := l.st.GetFleetJob(l.t.Context(), job); err != nil || j.Status != "succeeded" {
			l.t.Errorf("the check of the other machine is %s, %v", j.Status, err)
		}
		cancel()
		time.Sleep(time.Hour)
		for id := range waiting {
			if j, err := l.st.GetFleetJob(l.t.Context(), id); err != nil || j.Status != "succeeded" {
				l.t.Errorf("a check of the busy machine is %s, %v", j.Status, err)
			}
		}
	})
}
