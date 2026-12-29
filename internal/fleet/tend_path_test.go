package fleet

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

// tendHost is a machine with tend at one path and no arcus.
type tendHost struct {
	mu  sync.Mutex
	at  string // empty without tend
	ran []string
	// broken is how every command but the check ends, unless it's nil.
	broken *bpssh.ExecResult
}

func (h *tendHost) Run(_ context.Context, _ bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	bin, args, _ := strings.Cut(cmd, " ")
	name, _, _ := strings.Cut(args, " ")
	if strings.HasSuffix(bin, "/tend") && name != "check" {
		h.ran = append(h.ran, bin+" "+name)
	}
	if bin != h.at {
		return notInstalled(bin)
	}
	if name != "check" && h.broken != nil {
		return *h.broken, errors.New("the connection broke")
	}
	return bpssh.ExecResult{Stdout: map[string]string{
		"check":       `{"schema_version":2,"tend_version":"0.7.0","os_backend":"pacman","sudo_ready":true,"lock_held":false,"features":{"packages":true,"aur":"aurlock"}}`,
		"run":         `{"schema_version":2,"status":"completed","stages":[{"stage":"packages","outcome":"ok"}]}`,
		"restart":     `{"schema_version":2,"service":"web","status":"completed"}`,
		"approve-aur": `{"schema_version":2,"pkgbase":"demo","commit":"` + testSHA + `","approved":true,"approvals":{"status":"none"},"status":"completed"}`,
		"diff-aur":    `{"schema_version":2,"pkgbase":"demo","commit":"` + testSHA + `"}`,
		"advise-aur":  `{"schema_version":2,"pkgbase":"demo","commit":"` + testSHA + `","command":"ask","advice":"looks fine"}`,
		"containers":  oneContainer,
	}[name]}, nil
}

// set changes the machine and returns what it ran since the last call.
func (h *tendHost) set(at string, broken *bpssh.ExecResult) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	ran := h.ran
	h.at, h.broken, h.ran = at, broken, nil
	return ran
}

// Between two checks tend can move, for example when a package replaces the one from GitHub.
func TestTendIsFoundAfterItMoved(t *testing.T) {
	const pkg, local = TendBinaryPackage, TendBinaryLocal
	finished := func(st *store.Store, job store.FleetJob, err error) error {
		if err != nil {
			return err
		}
		if job = waitJobTerminal(t, st, job.ID); job.Status != "succeeded" {
			return errors.New(job.Status + ": " + job.ErrorText)
		}
		return nil
	}
	for name, do := range map[string]func(*store.Store, *Coordinator, store.Session, store.ManagedHost) error{
		"run": func(st *store.Store, c *Coordinator, sess store.Session, h store.ManagedHost) error {
			_, jobs, skipped, err := c.EnqueueFleetUpdate(t.Context(), []FleetUpdateTarget{{HostID: h.ID, Mode: "full"}}, "admin", sess.TokenHash)
			if err != nil || len(jobs) != 1 {
				return errors.Join(err, errors.New("skipped: "+strings.Join(skipped, ", ")))
			}
			return finished(st, jobs[0], nil)
		},
		"restart": func(st *store.Store, c *Coordinator, sess store.Session, h store.ManagedHost) error {
			job, err := c.EnqueueRestartService(t.Context(), h.ID, "admin", sess.TokenHash, "web")
			return finished(st, job, err)
		},
		"approve-aur": func(st *store.Store, c *Coordinator, sess store.Session, h store.ManagedHost) error {
			job, err := c.EnqueueAURApprove(t.Context(), h.ID, "admin", sess.TokenHash, "demo", testSHA, false)
			return finished(st, job, err)
		},
		"diff-aur": func(_ *store.Store, c *Coordinator, _ store.Session, h store.ManagedHost) error {
			_, err := c.FetchAURDiff(t.Context(), h.ID, "demo", testSHA)
			return err
		},
		"advise-aur": func(_ *store.Store, c *Coordinator, _ store.Session, h store.ManagedHost) error {
			_, _, err := c.FetchOrRunAURAdvise(t.Context(), h.ID, "demo", testSHA, true)
			return err
		},
		"containers": func(_ *store.Store, c *Coordinator, _ store.Session, h store.ManagedHost) error {
			c.docker[h.ID] = dockerHost{target: sshTarget(h)}
			c.askDocker(t.Context(), h, local)
			if got, problem := c.Docker(h); len(got) != 1 || problem != "" {
				return errors.New("no containers: " + problem)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := &tendHost{at: local}
			st, c, sess, _ := openFleetTestEnv(t, m)
			host, err := st.CreateManagedHost(t.Context(), store.ManagedHost{
				Name: "arch", Address: "192.0.2.71", SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			check := func() {
				t.Helper()
				job, err := c.EnqueueRefresh(t.Context(), host.ID, "admin", true)
				if err := finished(st, job, err); err != nil {
					t.Fatal(err)
				}
			}
			want := func(ok bool, ran ...string) {
				t.Helper()
				err := do(st, c, sess, host)
				got := m.set(local, nil)
				if (err == nil) != ok || !slices.Equal(got, ran) {
					t.Errorf("%v, it ran %q, want %q", err, got, ran)
				}
			}

			check()
			m.set(pkg, nil)
			want(true, local+" "+name, pkg+" "+name)

			// Only a missing program sends it to the other path, because everything else may have run.
			check()
			m.set(local, &bpssh.ExecResult{ExitCode: 1, StartUncertain: true})
			want(false, local+" "+name)
		})
	}
}

// arcus has answered then, but nobody knows how tend is.
func TestCheckCancelledBeforeTendAnswers(t *testing.T) {
	asked := make(chan struct{})
	dialer := &fakeDialer{fn: func(ctx context.Context, _ bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
		if strings.Contains(cmd, "/arcus status") {
			return bpssh.ExecResult{Stdout: `{"schema_version":1,"arcus_version":"0.23.0"}`}, nil
		}
		close(asked)
		<-ctx.Done()
		return bpssh.ExecResult{}, ctx.Err()
	}}
	st, c, _, _ := openFleetTestEnv(t, dialer)
	host, err := st.CreateManagedHost(t.Context(), store.ManagedHost{Name: "arch", Address: "192.0.2.72", SSHPort: 22, SSHUser: "ops", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	job, err := c.EnqueueRefresh(t.Context(), host.ID, "admin", false)
	if err != nil {
		t.Fatal(err)
	}
	<-asked
	if err := c.CancelJob(t.Context(), job.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if job = waitJobTerminal(t, st, job.ID); job.Status != "cancelled" {
		t.Errorf("the check %s (%s)", job.Status, job.ErrorText)
	}
}
