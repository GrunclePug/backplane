package fleet

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/integrations"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

const (
	// dockerCmd lists the containers of a machine and changes nothing. Its last part runs as root,
	// because an account that may use Docker's socket could do anything on the machine. sudo compares
	// that part letter for letter with the rule in join.sh. It has a limit of its own, because
	// nothing on the machine ends a command when Backplane hangs up. The first two parts keep it quiet
	// where there is no Docker, and from starting a Docker that only runs when somebody needs it.
	dockerCmd = "test -x /usr/bin/docker || exit 127; systemctl is-active -q docker.service || exit 3; " +
		"sudo -n /usr/bin/timeout -k 5 15 /usr/bin/docker ps --all --format '" + integrations.DockerFormat + "'"
	dockerNotRunning = 3
	dockerTimedOut   = 124
	dockerKilled     = 137 // it took no notice of the timeout

	dockerPatience = 30 * time.Second
	dockerEvery    = 5*time.Minute - 10*time.Second // the schedule looks once a minute
)

// dockerHost is what is known about Docker on one machine. Like all live data, it stays in memory.
type dockerHost struct {
	target     bpssh.Target // the machine that said this. At a new address there may be another one.
	containers []store.LiveContainer
	problem    string // why there is no current list
	asked      time.Time
	asking     bool
	often      bool // it has containers to look after, so it's asked between the checks too
}

// set reports whether this is news. How long a container has been up isn't, or there would always be some.
func (d *dockerHost) set(containers []store.LiveContainer, problem string) (news bool) {
	same := problem == d.problem && slices.EqualFunc(containers, d.containers, func(a, b store.LiveContainer) bool {
		a.Since = b.Since
		return reflect.DeepEqual(a, b)
	})
	d.containers, d.problem = containers, problem
	return !same
}

// stale returns the last known containers as ones that aren't current any more.
func (d *dockerHost) stale() []store.LiveContainer {
	cs := slices.Clone(d.containers)
	for i := range cs {
		cs[i].Stale = true
	}
	return cs
}

// Docker returns the containers of a machine, and why the list isn't current if it should be. Both
// are empty without Docker.
func (c *Coordinator) Docker(h store.ManagedHost) (containers []store.LiveContainer, problem string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.docker[h.ID]
	if d.target != sshTarget(h) {
		return nil, ""
	}
	containers = slices.Clone(d.containers)
	for i := range containers {
		containers[i].Host = h.Name
	}
	return containers, d.problem
}

// pollDocker asks the machines for their containers: after every check, and every few minutes where
// Docker runs. It doesn't wait for the answers.
func (c *Coordinator) pollDocker(now time.Time, hosts []store.ManagedHostWithStatus) {
	var news []int64
	c.mu.Lock()
	maps.DeleteFunc(c.docker, func(id int64, _ dockerHost) bool {
		return !slices.ContainsFunc(hosts, func(h store.ManagedHostWithStatus) bool { return h.Host.ID == id })
	})
	for _, h := range hosts {
		d := c.docker[h.Host.ID]
		if target := sshTarget(h.Host); d.target != target {
			d = dockerHost{target: target}
		}
		switch {
		case h.Snapshot == nil || d.asking || c.shuttingDown:
		case !h.Snapshot.Reachable:
			if d.set(d.stale(), "") { // the machine has a bigger problem, and says so itself
				news = append(news, h.Host.ID)
			}
		case h.Snapshot.CheckedAt.After(d.asked) || d.often && c.cfg.FleetPollInterval > 0 && now.Sub(d.asked) >= dockerEvery:
			d.asked, d.asking = now, true
			c.wg.Go(func() { c.askDocker(c.bgCtx, h.Host) })
		}
		c.docker[h.Host.ID] = d
	}
	c.mu.Unlock()
	for _, id := range news {
		c.publishContainers(id)
	}
}

func (c *Coordinator) askDocker(ctx context.Context, h store.ManagedHost) {
	select {
	case c.readSem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	opts := c.readOpts()
	opts.ReadTimeout = dockerPatience
	res, err := c.dialer.Run(ctx, sshTarget(h), dockerCmd, opts)
	<-c.readSem
	if ctx.Err() != nil {
		return
	}
	var containers []store.LiveContainer
	if err == nil && res.StdoutTruncated {
		err = errors.New("the list of containers is too long")
	}
	if err == nil {
		containers, err = integrations.ParseDocker(res.Stdout)
	}

	c.mu.Lock()
	d := c.docker[h.ID]
	if d.target != sshTarget(h) { // deleted, or moved to another address
		c.mu.Unlock()
		return
	}
	d.asking = false
	problem := ""
	switch {
	case err == nil:
		d.often = true
	case isNotInstalledErr(res, err):
		d.often = false
	case refusedBySudo(res):
		d.often = false
		problem = "Backplane may not list the containers of this machine yet. To allow it, connect the machine again under Settings."
	case errors.Is(err, bpssh.ErrNotConnected): // this says nothing about Docker, and the next check says more
		containers, problem = d.stale(), d.problem
	case res.ExitCode == dockerNotRunning:
		if containers = d.stale(); len(containers) > 0 {
			problem = "Docker isn't running."
		}
	case res.ExitCode == dockerTimedOut || res.ExitCode == dockerKilled:
		d.often = true
		containers, problem = d.stale(), "Docker is running, but it doesn't answer."
	default:
		d.often = true
		containers, problem = d.stale(), "The containers can't be read: "+capRunes(formatSSHError(err, res), 300)
	}
	news := d.set(containers, problem)
	c.docker[h.ID] = d
	c.mu.Unlock()
	if news {
		c.publishContainers(h.ID)
	}
}

func (c *Coordinator) publishContainers(hostID int64) {
	detail := fmt.Sprintf("host:%d:containers", hostID)
	if c.broker != nil {
		c.broker.Publish("live", detail) // for racks and dashboards
	}
	c.publishFleet(detail)
}

// refusedBySudo tells a missing rule from a Docker that doesn't answer. sudo may also warn before it
// starts a command, so only its last word counts.
func refusedBySudo(res bpssh.ExecResult) bool {
	lines := strings.Split(strings.TrimSpace(res.Stderr), "\n")
	return res.ExitCode == 1 && strings.HasPrefix(lines[len(lines)-1], "sudo")
}
