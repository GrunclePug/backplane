package fleet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

const oneContainer = `{"schema_version":2,"tend_version":"0.7.0","status":"ok","containers":[` +
	`{"name":"web","image":"nginx","state":"running","status":"Up 3 days","ports":"0.0.0.0:80->80/tcp","project":""}]}`

// containers returns what is known about Docker on a machine, as "name state, name state; problem".
func (l *lab) containers(m *machine) string {
	l.t.Helper()
	h, err := l.st.GetManagedHost(l.t.Context(), m.id)
	if errors.Is(err, store.ErrNotFound) {
		h = store.ManagedHost{ID: m.id, Address: m.name + ".example.invalid", SSHPort: 22, SSHUser: "ops"}
	} else if err != nil {
		l.t.Fatal(err)
	}
	cs, problem := l.c.Docker(h)
	var out []string
	for _, c := range cs {
		if c.Host != m.name {
			l.t.Errorf("%s says it is on %q", c.Name, c.Host)
		}
		out = append(out, c.Name+" "+c.ShownState())
	}
	if problem != "" {
		problem = "; " + problem
	}
	return strings.Join(out, ", ") + problem
}

// asked returns how often a machine was asked for its containers so far.
func (l *lab) asked(m *machine) int { return len(l.seen(m).dockerAsked) }

func TestDockerIsAskedWhereItRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, 4*time.Hour)
		web := l.add("web", func(m *machine) { m.docker = &bpssh.ExecResult{Stdout: oneContainer} })
		plain := l.add("plain", nil)
		refuses := l.add("refuses", func(m *machine) { m.docker = refusedByRule })
		l.start()

		l.at(-8 * time.Minute)
		if got := l.containers(web); got != "web running" {
			t.Errorf("containers: %q", got)
		}
		if got := l.containers(plain); got != "" {
			t.Errorf("a machine without Docker has %q", got)
		}
		// Every five minutes with Docker, and otherwise only after a check.
		web0, plain0, refuses0 := l.asked(web), l.asked(plain), l.asked(refuses)
		l.at(-3*time.Minute + 30*time.Second)
		if n := l.asked(web) - web0; n != 1 {
			t.Errorf("asked %d times in five minutes, want once (%s)", n, l.offsets(l.seen(web).dockerAsked))
		}
		if n := l.asked(plain) - plain0; n != 0 {
			t.Errorf("a machine without Docker was asked %d times between checks", n)
		}
		if n := l.asked(refuses) - refuses0; n != 0 {
			t.Errorf("a machine that refuses was asked %d times between checks", n)
		}

		l.change(refuses, func(m *machine) { m.docker = &bpssh.ExecResult{Stdout: oneContainer} })
		if _, err := l.c.EnqueueRefresh(t.Context(), refuses.id, "admin", false); err != nil {
			t.Fatal(err)
		}
		l.at(-time.Minute)
		if got := l.containers(refuses); got != "web running" {
			t.Errorf("after a check, a machine that allows it now has %q", got)
		}
	})
}

// A machine whose tend can't list containers isn't asked. It says so until there is a newer one.
func TestDockerWithAnOldTend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, 4*time.Hour)
		m := l.add("web", func(m *machine) { m.docker, m.oldTend = up, true })
		none := l.add("none", func(m *machine) { m.docker, m.noTendBin = up, true })
		l.start()
		l.at(-8 * time.Minute)
		if got, n := l.containers(m), l.asked(m); got != "; "+tendTooOldForDocker || n != 0 {
			t.Errorf("containers: %q, asked %d times", got, n)
		}
		if got, n := l.containers(none), l.asked(none); got != "" || n != 0 {
			t.Errorf("without tend: %q, asked %d times", got, n)
		}
		for _, old := range []bool{false, true} { // an update, and going back
			l.change(m, func(m *machine) { m.oldTend = old })
			if _, err := l.c.EnqueueRefresh(t.Context(), m.id, "admin", false); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Minute)
			synctest.Wait()
			want := "web running"
			if old {
				want = "; " + tendTooOldForDocker
			}
			if got := l.containers(m); got != want {
				t.Errorf("old tend: %v, containers: %q", old, got)
			}
		}
	})
}

func TestDockerWithoutBackgroundChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, 4*time.Hour)
		web := l.add("web", func(m *machine) { m.docker = &bpssh.ExecResult{Stdout: oneContainer} })
		l.c.cfg.FleetPollInterval = 0
		l.start()
		l.at(-time.Minute)
		if n := l.asked(web); n != 1 {
			t.Errorf("asked %d times, want once for the only check", n)
		}
	})
}

var (
	up            = &bpssh.ExecResult{Stdout: oneContainer}
	refusedByRule = says("not_allowed")
	hanging       = says("no_answer")
)

func says(status string) *bpssh.ExecResult {
	return &bpssh.ExecResult{Stdout: fmt.Sprintf(`{"schema_version":2,"tend_version":"0.7.0","status":%q}`, status)}
}

func TestDockerTrouble(t *testing.T) {
	const refused = "; Backplane may not list the containers of this machine yet. To allow it, connect the machine again under Settings."
	for _, tt := range []struct {
		name        string
		answer      *bpssh.ExecResult
		off         bool
		want, fresh string // with and without containers from before
	}{
		{"Docker doesn't accept", &bpssh.ExecResult{ExitCode: 1, Stdout: `{"schema_version":2,"status":"blocked","error":"Cannot connect to the Docker daemon"}`}, false,
			"web stale; The containers can't be read: Cannot connect to the Docker daemon",
			"; The containers can't be read: Cannot connect to the Docker daemon"},
		{"Docker hangs", hanging, false, "web stale; Docker is running, but it doesn't answer.", "; Docker is running, but it doesn't answer."},
		{"Docker stopped", says("not_running"), false, "web stale; Docker isn't running.", ""},
		{"Docker is gone", nil, false, "", ""},
		{"tend is gone", &bpssh.ExecResult{ExitCode: 127, Stderr: "sh: 1: /usr/bin/tend: not found"}, false, "", ""},
		{"the key may not", &bpssh.ExecResult{ExitCode: 126, Stderr: "tend gate: this SSH key may not run that command"}, false,
			"web stale; The containers can't be read: exit status 126: tend gate: this SSH key may not run that command",
			"; The containers can't be read: exit status 126: tend gate: this SSH key may not run that command"},
		{"an answer from the future", says("asleep"), false,
			"web stale; The containers can't be read: unexpected answer from tend", "; The containers can't be read: unexpected answer from tend"},
		{"no list in the answer", says("ok"), false,
			"web stale; The containers can't be read: unexpected answer from tend", "; The containers can't be read: unexpected answer from tend"},
		{"an answer of another kind", &bpssh.ExecResult{Stdout: strings.Replace(oneContainer, `"schema_version":2`, `"schema_version":3`, 1)}, false,
			"web stale; The containers can't be read: unexpected answer from tend", "; The containers can't be read: unexpected answer from tend"},
		{"fine, but it failed", &bpssh.ExecResult{ExitCode: 1, Stdout: oneContainer}, false,
			"web stale; The containers can't be read: unexpected answer from tend", "; The containers can't be read: unexpected answer from tend"},
		{"no permission", refusedByRule, false, refused, refused},
		{"machine is off", up, true, "web stale", ""},
		{"no list", &bpssh.ExecResult{Stdout: "Welcome!"}, false,
			"web stale; The containers can't be read: unexpected answer from tend: invalid character 'W' looking for beginning of value",
			"; The containers can't be read: unexpected answer from tend: invalid character 'W' looking for beginning of value"},
		{"cut off", &bpssh.ExecResult{Stdout: oneContainer, StdoutTruncated: true}, false,
			"web stale; The containers can't be read: the list of containers is too long", "; The containers can't be read: the list of containers is too long"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLab(t, 4*time.Hour)
				before := l.add("before", func(m *machine) { m.docker = up })
				fresh := l.add("fresh", nil)
				trouble := func(m *machine) { m.docker, m.off = tt.answer, tt.off }
				l.change(fresh, trouble)
				l.start()
				l.at(-8 * time.Minute)
				if got := l.containers(before); got != "web running" {
					t.Fatalf("containers: %q", got)
				}
				l.change(before, trouble)
				l.at(-2 * time.Minute)
				if got := l.containers(before); got != tt.want {
					t.Errorf("containers: %q, want %q", got, tt.want)
				}
				if got := l.containers(fresh); got != tt.fresh {
					t.Errorf("without any from before: %q, want %q", got, tt.fresh)
				}

				back := func(m *machine) { m.docker, m.off = up, false }
				l.change(before, back)
				l.change(fresh, back)
				l.at(2 * time.Hour) // there was a check
				if got := l.containers(before) + ", " + l.containers(fresh); got != "web running, web running" {
					t.Errorf("when all is well again: %q", got)
				}
			})
		})
	}
}

// A check that finds a machine unreachable is enough to stop calling its containers current.
func TestDockerOfAnUnreachableMachine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, 4*time.Hour)
		m := l.add("web", func(m *machine) { m.docker = up })
		hangs := l.add("hangs", func(m *machine) { m.docker = hanging })
		l.start()
		l.at(-8 * time.Minute)
		n := l.asked(m)
		for _, m := range []*machine{m, hangs} {
			l.change(m, func(m *machine) { m.off = true })
			if _, err := l.c.EnqueueRefresh(t.Context(), m.id, "admin", false); err != nil {
				t.Fatal(err)
			}
		}
		l.at(-6 * time.Minute)
		if got := l.containers(m); got != "web stale" || l.asked(m) != n {
			t.Errorf("containers: %q, asked %d more times", got, l.asked(m)-n)
		}
		if got := l.containers(hangs); got != "" {
			t.Errorf("a machine that is off still says %q", got)
		}
	})
}

func TestDockerNews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, 4*time.Hour)
		m := l.add("web", func(m *machine) { m.docker = up })
		ch, stop, err := l.c.broker.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		news := func() (topics string) {
			synctest.Wait()
			for {
				select {
				case ev := <-ch:
					if strings.HasSuffix(ev.Payload, ":containers") {
						topics += ev.Topic + " "
					}
				default:
					return topics
				}
			}
		}
		l.start()
		l.at(-8 * time.Minute)
		if got := news(); got != "live fleet " {
			t.Errorf("the first list is announced as %q", got)
		}
		l.change(m, func(m *machine) {
			m.docker = &bpssh.ExecResult{Stdout: strings.Replace(oneContainer, "3 days", "4 days", 1)}
		})
		l.at(-2 * time.Minute)
		if got := news(); got != "" {
			t.Errorf("nothing happened, and it is announced as %q", got)
		}
		l.change(m, func(m *machine) {
			m.docker = &bpssh.ExecResult{Stdout: strings.Replace(oneContainer, "3 days", "3 days (unhealthy)", 1)}
		})
		l.at(4 * time.Minute)
		if got := news(); got != "live fleet " {
			t.Errorf("a sick container is announced as %q", got)
		}
		if err := l.st.DeleteManagedHost(t.Context(), m.id); err != nil {
			t.Fatal(err)
		}
		l.at(6 * time.Minute)
		if got := news(); got != "live fleet " {
			t.Errorf("the end of a machine is announced as %q", got)
		}
	})
}

// slowDocker answers later than the next poll is due.
type slowDocker struct {
	bpssh.Dialer
	takes time.Duration
}

func (d slowDocker) Run(ctx context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
	res, err := d.Dialer.Run(ctx, target, cmd, opts)
	if strings.HasSuffix(cmd, " containers --json") {
		if opts.ReadTimeout != dockerPatience {
			return res, fmt.Errorf("the limit is %s", opts.ReadTimeout)
		}
		time.Sleep(d.takes)
	}
	return res, err
}

func TestDockerIsAskedOnceAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, 4*time.Hour)
		m := l.add("web", func(m *machine) { m.docker = up })
		l.c.dialer = slowDocker{l.c.dialer, 7 * time.Minute}
		l.start()
		l.at(-time.Minute)
		if got := l.containers(m); got != "web running" {
			t.Errorf("after the first answer: %q", got)
		}
		l.at(4 * time.Minute) // the second one is still on its way, and a third would be due
		if n := l.asked(m); n != 2 {
			t.Errorf("asked %d times, want 2 (%s)", n, l.offsets(l.seen(m).dockerAsked))
		}
	})
}

func TestDockerForgetsMachines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, 4*time.Hour)
		moved, deleted := l.add("moved", func(m *machine) { m.docker = up }), l.add("deleted", func(m *machine) { m.docker = up })
		l.start()
		l.at(-8 * time.Minute)
		if got := l.containers(moved) + ", " + l.containers(deleted); got != "web running, web running" {
			t.Fatalf("containers: %q", got)
		}
		h, err := l.st.GetManagedHost(t.Context(), moved.id)
		if err != nil {
			t.Fatal(err)
		}
		l.mu.Lock()
		l.machines["other.example.invalid"] = &machine{off: true}
		l.mu.Unlock()
		h.Address = "other.example.invalid"
		if _, err := l.st.UpdateManagedHost(t.Context(), h); err != nil {
			t.Fatal(err)
		}
		if got, _ := l.c.Docker(h); len(got) != 0 {
			t.Errorf("under its new address, the machine still has %v", got)
		}
		if err := l.st.DeleteManagedHost(t.Context(), deleted.id); err != nil {
			t.Fatal(err)
		}
		l.at(-6 * time.Minute)
		if got, _ := l.c.Docker(h); len(got) != 0 {
			t.Errorf("the machine at the new address has %v", got)
		}
		if got := l.containers(deleted); got != "" {
			t.Errorf("a deleted machine still has %q", got)
		}
	})
}
