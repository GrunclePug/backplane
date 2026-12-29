package fleet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

// due sets up a machine that waits for a restart and has nothing else to do.
func due(m *machine) { m.due, m.packages = true, 0 }

// addDue adds a machine that may restart at night and waits for one.
func (l *lab) addDue(name string, set func(*machine)) *machine {
	l.t.Helper()
	m := l.add(name, func(m *machine) {
		due(m)
		if set != nil {
			set(m)
		}
	})
	if err := l.st.SetHostAutoRestart(l.t.Context(), m.id, true); err != nil {
		l.t.Fatal(err)
	}
	return m
}

func (l *lab) wantAsked(m *machine, want string) {
	l.t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if got := l.offsets(m.asked); got != want {
		l.t.Errorf("%s was asked to restart at %q, want %q", m.name, got, want)
	}
}

// wantRestart compares the last restart of a machine with a status and a part of its reason.
func (l *lab) wantRestart(m *machine, status, reason string) {
	l.t.Helper()
	j := l.hostRuns(m).LastRestart
	if j == nil {
		l.t.Fatalf("%s has no restart on record", m.name)
	}
	if j.Status != status || !strings.Contains(j.ErrorText, reason) {
		l.t.Errorf("the restart of %s is %s: %q, want %s: %q", m.name, j.Status, j.ErrorText, status, reason)
	}
}

func (l *lab) host(m *machine) store.ManagedHost {
	l.t.Helper()
	h, err := l.st.GetManagedHost(l.t.Context(), m.id)
	if err != nil {
		l.t.Fatal(err)
	}
	return h
}

// tag gives a machine other tags, which can happen at any time.
func (l *lab) tag(m *machine, tags string) {
	l.t.Helper()
	h := l.host(m)
	h.Tags = tags
	if _, err := l.st.UpdateManagedHost(l.t.Context(), h); err != nil {
		l.t.Fatal(err)
	}
}

func TestNightlyRestart(t *testing.T) {
	night(t, "one after the other, after the updates", func(l *lab) {
		a, b := l.addDue("alpha", nil), l.addDue("beta", nil)
		slow := l.add("slow", func(m *machine) { m.runTakes = 20 * time.Minute })
		l.start()
		l.at(19 * time.Minute)
		l.wantAsked(a, "")
		l.at(time.Hour)
		l.wantRuns(slow, "1m0s")
		l.wantRestart(a, "succeeded", "")
		l.wantRestart(b, "succeeded", "")
		l.mu.Lock()
		defer l.mu.Unlock()
		if len(a.asked) != 1 || len(b.asked) != 1 || a.asked[0].Before(slow.runsDone[0]) {
			l.t.Fatalf("asked %s and %s, and the update ended at %s", l.offsets(a.asked), l.offsets(b.asked), l.offsets(slow.runsDone))
		}
		if gap := b.asked[0].Sub(a.restarted[0]); gap <= store.RestartSettles+time.Minute { // or a service that stays down is never noticed
			l.t.Errorf("beta was asked %s after alpha went down for a minute", gap)
		}
	})

	night(t, "only what is allowed and due", func(l *lab) {
		off := l.add("off", due) // its switch is off
		notDue := l.addDue("not-due", func(m *machine) { m.due = false })
		refuses := l.addDue("refuses", func(m *machine) { m.noRestarts = true })
		failed := l.addDue("failed", func(m *machine) { m.result, m.packages = "failed", 3 })
		broken := l.addDue("broken", func(m *machine) { m.configErr = "unknown key" })
		laptop := l.addDue("travel", nil)
		l.tag(laptop, "work-laptop")
		// Its owner updated it, and that failed.
		byHand := l.addDue("by-hand", func(m *machine) {
			m.runState = `{"schema_version":2,"status":"failed","started_at":"1999-12-31T20:00:00Z"}`
		})
		if err := l.st.SetHostAutoUpdate(l.t.Context(), byHand.id, false); err != nil {
			l.t.Fatal(err)
		}
		l.start()
		l.at(4 * time.Hour)
		for _, m := range []*machine{off, notDue, refuses, failed, broken, laptop, byHand} {
			l.wantAsked(m, "")
		}
	})

	night(t, "one that is off when the window opens is checked again", func(l *lab) {
		m := l.addDue("alpha", nil)
		if err := l.st.SetHostAutoUpdate(l.t.Context(), m.id, false); err != nil {
			l.t.Fatal(err)
		}
		l.change(m, func(m *machine) { m.off = true })
		l.c.cfg.FleetPollInterval = 0
		l.start()
		l.at(5 * time.Minute)
		l.change(m, func(m *machine) { m.off = false })
		l.at(30 * time.Minute)
		l.wantRestart(m, "succeeded", "")
	})

	night(t, "a busy one is asked again, and the others go on", func(l *lab) {
		busy := l.addDue("alpha", func(m *machine) { m.busyWith = "3 people" })
		free := l.addDue("beta", nil)
		l.start()
		l.at(20 * time.Minute)
		l.wantRestart(busy, "cancelled", "it was busy: players: 3 people")
		l.wantRestart(free, "succeeded", "")
		l.at(65 * time.Minute)
		l.change(busy, func(m *machine) { m.busyWith = "" })
		l.at(4 * time.Hour)
		l.wantRestart(busy, "succeeded", "")
		if n := len(l.seen(busy).asked); n != 4 {
			l.t.Errorf("asked %d times, want 4", n)
		}
	})

	night(t, "not in the last ten minutes, and again the next night", func(l *lab) {
		m := l.addDue("alpha", func(m *machine) { m.busyWith = "3 people" })
		l.start()
		l.at(5 * time.Hour)
		asked := l.seen(m).asked
		if last := asked[len(asked)-1].Sub(l.open); last >= nightlyWindow-10*time.Minute {
			l.t.Errorf("asked %s after the window opened", last)
		}
		if l.host(m).RestartProblem != "" {
			l.t.Error("a busy machine isn't a problem")
		}
		l.change(m, func(m *machine) { m.busyWith = "" })
		l.at(25 * time.Hour)
		l.wantRestart(m, "succeeded", "")
	})

	night(t, "one machine that is off or out of order doesn't hold up the rest", func(l *lab) {
		l.add("broken", func(m *machine) { m.configErr = "unknown key" })
		l.add("off", func(m *machine) { m.checkTakes = time.Second })
		m := l.addDue("zeta", nil)
		l.change(l.machines["off.example.invalid"], func(m *machine) { m.off = true })
		l.start()
		l.at(30 * time.Minute)
		l.wantRestart(m, "succeeded", "")
	})

	// What a check found half an hour ago may not hold any more.
	night(t, "an update by hand fails while a busy machine waits", func(l *lab) {
		m := l.addDue("alpha", func(m *machine) { m.busyWith = "3 people" })
		l.start()
		l.at(10 * time.Minute)
		l.wantRestart(m, "cancelled", "it was busy: players: 3 people")
		l.change(m, func(m *machine) {
			m.busyWith, m.runState = "", fmt.Sprintf(`{"schema_version":2,"status":"failed","started_at":%q}`, time.Now().Format(time.RFC3339))
		})
		l.at(4 * time.Hour)
		l.wantRestart(m, "cancelled", "its last update failed")
		if n := len(l.seen(m).asked); n != 1 {
			l.t.Errorf("asked %d times, want only before the update", n)
		}
	})

	night(t, "it becomes a laptop right before", func(l *lab) {
		m := l.addDue("alpha", func(m *machine) { m.busyWith = "3 people" })
		l.start()
		l.at(10 * time.Minute)
		l.change(m, func(m *machine) { m.busyWith, m.profile = "", "work-laptop" })
		l.at(4 * time.Hour)
		l.wantRestart(m, "cancelled", "it's a laptop")
		if n := len(l.seen(m).asked); n != 1 {
			l.t.Errorf("asked %d times, want only before the change", n)
		}
	})

	night(t, "no answer to the question", func(l *lab) {
		m := l.addDue("alpha", func(m *machine) { m.answer = "-" })
		l.start()
		l.at(30 * time.Minute)
		l.wantRestart(m, "succeeded", "")
		if n := len(l.seen(m).asked); n != 1 {
			l.t.Errorf("asked %d times, want once", n)
		}
	})

	night(t, "tend refuses", func(l *lab) {
		m := l.addDue("alpha", func(m *machine) { m.answer = `{"schema_version":2,"status":"blocked","error":"line 3: unknown key"}` })
		l.start()
		l.at(10 * time.Minute)
		l.wantRestart(m, "cancelled", "tend can't restart it: line 3: unknown key")
		l.wantIncident("restart", "")
	})
}

// The machine's owner updates it by hand right after Backplane did, before Backplane has the result of its own update.
func TestNoRestartAfterAFailedUpdateByHand(t *testing.T) {
	night(t, "", func(l *lab) {
		m := l.addDue("alpha", nil)
		l.start()
		for len(l.seen(m).runs) == 0 {
			time.Sleep(time.Second)
		}
		l.change(m, func(m *machine) {
			m.runState = `{"schema_version":2,"status":"failed","started_at":"` + time.Now().Add(time.Second).UTC().Format(time.RFC3339) + `"}`
		})
		l.at(4 * time.Hour)
		l.wantRuns(m, "1m0s")
		l.wantAsked(m, "")
	})
}

// Before tend is asked, the machine is checked once more. That takes a while, and a lot can happen meanwhile.
func TestLastLookBeforeRestart(t *testing.T) {
	looking := func(l *lab, m *machine) {
		for r := l.hostRuns(m).LastRestart; r == nil || r.Status != "running"; r = l.hostRuns(m).LastRestart {
			time.Sleep(time.Second)
		}
		time.Sleep(10 * time.Second)
		l.wantAsked(m, "")
	}
	slow := func(m *machine) { m.checkTakes = 35 * time.Second }

	night(t, "the switch goes off", func(l *lab) {
		m := l.addDue("alpha", nil)
		l.change(m, slow)
		l.start()
		looking(l, m)
		if err := l.st.SetHostAutoRestart(l.t.Context(), m.id, false); err != nil {
			l.t.Fatal(err)
		}
		l.at(4 * time.Hour)
		l.wantAsked(m, "")
		l.wantRestart(m, "cancelled", "its nightly restarts were turned off")
	})

	night(t, "the night ends", func(l *lab) {
		m := l.addDue("alpha", nil)
		if err := l.st.SetHostAutoRestart(l.t.Context(), m.id, false); err != nil {
			l.t.Fatal(err)
		}
		l.start()
		l.at(nightlyWindow - l.c.restart.back - 90*time.Second)
		l.change(m, func(m *machine) { m.checkTakes = 50 * time.Second })
		if err := l.st.SetHostAutoRestart(l.t.Context(), m.id, true); err != nil {
			l.t.Fatal(err)
		}
		l.at(nightlyWindow)
		l.wantAsked(m, "")
		l.wantRestart(m, "cancelled", "the night was almost over")
	})

	night(t, "Backplane stops", func(l *lab) {
		m := l.addDue("alpha", nil)
		l.change(m, slow)
		stop := l.start()
		looking(l, m)
		stop()
		l.c.Shutdown()
		time.Sleep(time.Minute)
		l.wantAsked(m, "")
		l.wantRestart(m, "cancelled", "Backplane stopped")
		l.restart()
		l.at(4 * time.Hour)
		l.wantRestart(m, "succeeded", "")
		if n := len(l.seen(m).asked); n != 1 {
			l.t.Errorf("asked %d times, want once", n)
		}
	})
}

func TestRestartGoesWrong(t *testing.T) {
	night(t, "it doesn't come back", func(l *lab) {
		a := l.addDue("alpha", func(m *machine) { m.downFor = 100 * time.Hour })
		b := l.addDue("beta", nil)
		l.start()
		l.at(30 * time.Minute)
		l.wantRestart(a, "failed", "It isn't back after 10 minutes: ssh dial: not connected: no answer.")
		l.wantIncident("restart", "alpha: It isn't back after 10 minutes: ssh dial: not connected: no answer.")
		l.at(26 * time.Hour)
		l.wantAsked(b, "")
		if n := len(l.seen(a).asked); n != 1 {
			l.t.Errorf("asked %d times, want once", n)
		}
		// Its owner brings it back, which a check finds out. While tend works, it can't tell.
		l.change(a, func(m *machine) { m.off, m.due, m.locked = false, false, true })
		l.at(28 * time.Hour)
		l.wantIncident("restart", "alpha: ")
		l.change(a, func(m *machine) { m.locked = false })
		l.at(30 * time.Hour)
		l.wantIncident("restart", "")
		l.at(49 * time.Hour)
		l.wantRestart(b, "succeeded", "")
	})

	night(t, "it never goes down", func(l *lab) {
		a := l.addDue("alpha", func(m *machine) { m.stuck = true })
		b := l.addDue("beta", nil)
		l.start()
		l.at(30 * time.Minute)
		l.wantRestart(a, "failed", "It answers, but still needs a restart.")
		l.at(3 * time.Hour)
		l.wantAsked(b, "")
		if err := l.st.SetHostAutoRestart(l.t.Context(), a.id, false); err != nil {
			l.t.Fatal(err)
		}
		l.at(26 * time.Hour)
		l.wantIncident("restart", "")
		l.wantRestart(b, "succeeded", "")
	})

	night(t, "turning the machine off in Backplane frees the others", func(l *lab) {
		a := l.addDue("alpha", func(m *machine) { m.downFor = 100 * time.Hour })
		b := l.addDue("beta", nil)
		l.start()
		l.at(30 * time.Minute)
		h := l.host(a)
		h.Enabled = false
		if _, err := l.st.UpdateManagedHost(l.t.Context(), h); err != nil {
			l.t.Fatal(err)
		}
		l.at(4 * time.Hour)
		l.wantAsked(b, "") // but not in the same night
		l.at(26 * time.Hour)
		l.wantRestart(b, "succeeded", "")
	})

	night(t, "it still says so when the switch goes off meanwhile", func(l *lab) {
		a := l.addDue("alpha", func(m *machine) { m.downFor = 100 * time.Hour })
		b := l.addDue("beta", nil)
		l.start()
		for len(l.seen(a).restarted) == 0 {
			time.Sleep(time.Second)
		}
		if err := l.st.SetHostAutoRestart(l.t.Context(), a.id, false); err != nil {
			l.t.Fatal(err)
		}
		for l.hostRuns(a).LastRestart.Status == "running" {
			time.Sleep(time.Second)
		}
		alerts, err := l.st.ListAlerts(l.t.Context(), 1)
		if err != nil || len(alerts) != 1 || !strings.HasPrefix(alerts[0].Message, "It isn't back after 10 minutes: ") {
			l.t.Errorf("no alert: %+v, %v", alerts, err)
		}
		if err := l.st.DeleteManagedHost(l.t.Context(), a.id); err != nil {
			l.t.Fatal(err)
		}
		l.at(4 * time.Hour)
		l.wantIncident("restart", "")
		l.wantAsked(b, "")
	})

	night(t, "deleting the machine doesn't free the others the same night", func(l *lab) {
		a := l.addDue("alpha", func(m *machine) { m.downFor = 100 * time.Hour })
		b := l.addDue("beta", nil)
		l.start()
		l.at(30 * time.Minute)
		if err := l.st.DeleteManagedHost(l.t.Context(), a.id); err != nil {
			l.t.Fatal(err)
		}
		l.at(4 * time.Hour)
		l.wantAsked(b, "")
		l.wantIncident("restart", "")
		l.at(26 * time.Hour)
		l.wantRestart(b, "succeeded", "")
	})

	night(t, "the time for an answer ends between two connections", func(l *lab) {
		m := l.addDue("alpha", nil)
		tries := 0
		l.c.dialer = &fakeDialer{fn: func(ctx context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
			if !strings.HasSuffix(cmd, " reboot --json") {
				return l.run(ctx, target, cmd, opts)
			}
			if tries++; tries == 1 { // tend has moved
				time.Sleep(l.c.restart.answer - time.Second)
				return bpssh.ExecResult{ExitCode: 127}, errors.New("exit status 127")
			}
			time.Sleep(2 * time.Second)
			closed := make(chan struct{})
			opts.OnDetachReady(sync.OnceFunc(func() { close(closed) }))
			select {
			case <-closed:
			case <-time.After(time.Minute):
				l.t.Error("it waits for an answer without end")
			}
			return bpssh.ExecResult{StartUncertain: true}, errors.New("detached")
		}}
		l.start()
		l.at(time.Hour)
		if tries != 2 {
			l.t.Errorf("%d tries, want 2", tries)
		}
		l.wantRestart(m, "failed", "It answers, but still needs a restart")
	})

	night(t, "an error in tend's config doesn't pass for good news", func(l *lab) {
		a := l.addDue("alpha", nil)
		l.start()
		for len(l.seen(a).restarted) == 0 {
			time.Sleep(time.Second)
		}
		l.change(a, func(m *machine) { m.configErr = "unknown key" })
		for l.hostRuns(a).LastRestart.Status == "running" {
			time.Sleep(time.Second)
		}
		if snap, err := l.st.GetManagedHostSnapshot(l.t.Context(), a.id); err != nil || !snap.Reachable {
			l.t.Errorf("it answers, but counts as unreachable: %v", err)
		}
		l.at(30 * time.Minute)
		l.wantRestart(a, "failed", "tend can't say whether it still needs a restart: unknown key")
		l.at(3 * time.Hour)
		l.wantIncident("restart", "alpha: It isn't back")
	})
}

func TestRestartOfOwnMachine(t *testing.T) {
	night(t, "it goes last, and the job survives", func(l *lab) {
		own := l.addDue("alpha", nil)
		l.tag(own, "controller")
		other := l.addDue("beta", nil)
		stop := l.start()
		for l.hostRuns(own).LastRestart == nil {
			time.Sleep(10 * time.Second)
		}
		l.wantRestart(other, "succeeded", "")
		for len(l.seen(own).restarted) == 0 {
			time.Sleep(time.Second)
		}
		stop()
		l.c.Shutdown() // systemd stops it with the machine
		time.Sleep(50 * time.Second)
		l.wantRestart(own, "running", "")
		l.restart()
		time.Sleep(5 * time.Minute)
		l.wantRestart(own, "succeeded", "")
		if n := len(l.seen(own).asked); n != 1 {
			l.t.Errorf("asked %d times, want once", n)
		}
		if l.host(own).NeedsReconcile {
			l.t.Error("the machine has to be settled by hand")
		}
	})

	night(t, "Backplane comes back much later", func(l *lab) {
		m := l.addDue("alpha", nil)
		stop := l.start()
		for len(l.seen(m).restarted) == 0 {
			time.Sleep(time.Second)
		}
		stop()
		l.c.Shutdown()
		time.Sleep(40 * time.Minute)
		l.restart()
		time.Sleep(3 * time.Minute)
		l.wantRestart(m, "failed", "It was only back after 37 minutes.")
		l.at(4 * time.Hour)
		l.wantIncident("restart", "") // a later check found nothing wrong
		if n := len(l.seen(m).asked); n != 1 {
			l.t.Errorf("asked %d times, want once", n)
		}
	})

	night(t, "a busy machine doesn't keep it from its restart", func(l *lab) {
		own := l.addDue("alpha", nil)
		l.tag(own, "controller")
		busy := l.addDue("beta", func(m *machine) { m.busyWith = "3 people" })
		l.start()
		l.at(nightlyWindow - ownTurn - time.Minute)
		l.wantAsked(own, "")
		l.at(4 * time.Hour)
		l.wantRestart(own, "succeeded", "")
		l.mu.Lock()
		defer l.mu.Unlock()
		if last := busy.asked[len(busy.asked)-1]; last.After(own.asked[0]) {
			l.t.Errorf("beta was asked at %s, after Backplane's own machine at %s", l.offsets(busy.asked), l.offsets(own.asked))
		}
	})
}

func TestNothingChangesDuringRestart(t *testing.T) {
	night(t, "", func(l *lab) {
		a := l.addDue("alpha", func(m *machine) { m.downFor = 5 * time.Minute })
		b := l.add("beta", nil)
		if err := l.st.SetHostAutoUpdate(l.t.Context(), b.id, false); err != nil {
			l.t.Fatal(err)
		}
		l.start()
		for len(l.seen(a).restarted) == 0 {
			time.Sleep(time.Second)
		}
		l.login()
		if _, err := l.click(b); err == nil || !strings.Contains(err.Error(), "alpha is restarting, so nothing else can change until it's back") {
			l.t.Errorf("the update of beta started: %v", err)
		}
		time.Sleep(10 * time.Minute)
		if _, err := l.click(b); err != nil {
			l.t.Errorf("after the restart: %v", err)
		}
	})
}
