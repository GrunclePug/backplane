package fleet

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/grunclepug/backplane/internal/integrations"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

const (
	tendTooOldForDocker = "To list the containers of this machine, Backplane needs tend 0.7.0 or newer there. If Docker runs on it, connect the machine again under Settings."

	dockerPatience = 40 * time.Second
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
	maps.DeleteFunc(c.docker, func(id int64, d dockerHost) bool {
		gone := !slices.ContainsFunc(hosts, func(h store.ManagedHostWithStatus) bool { return h.Host.ID == id })
		if gone && len(d.containers) > 0 {
			news = append(news, id)
		}
		return gone
	})
	for _, h := range hosts {
		d := c.docker[h.Host.ID]
		if target := sshTarget(h.Host); d.target != target {
			if len(d.containers) > 0 {
				news = append(news, h.Host.ID)
			}
			d = dockerHost{target: target}
		}
		switch {
		case h.Snapshot == nil || d.asking || c.shuttingDown:
		case !h.Snapshot.Reachable:
			if d.set(d.stale(), "") { // the machine has a bigger problem, and says so itself
				news = append(news, h.Host.ID)
			}
		case !TendVersionSupportsContainers(h.Snapshot.TendVersion):
			problem := ""
			if h.Snapshot.TendVersion != "" {
				problem = tendTooOldForDocker
			}
			if d.often = false; d.set(nil, problem) {
				news = append(news, h.Host.ID)
			}
		case h.Snapshot.CheckedAt.After(d.asked) || d.often && c.cfg.FleetPollInterval > 0 && now.Sub(d.asked) >= dockerEvery:
			d.asked, d.asking = now, true
			c.wg.Go(func() { c.askDocker(c.bgCtx, h.Host, ResolveTendBin(h.Snapshot)) })
		}
		c.docker[h.Host.ID] = d
	}
	c.mu.Unlock()
	for _, id := range news {
		c.publishContainers(id)
	}
}

// askDocker has tend list the containers. An account that may use Docker's socket could do anything on
// the machine, so tend reads one fixed list as root and gives it back. It never starts Docker.
func (c *Coordinator) askDocker(ctx context.Context, h store.ManagedHost, tendBin string) {
	select {
	case c.readSem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	opts := c.readOpts()
	opts.ReadTimeout = dockerPatience
	var res bpssh.ExecResult
	cmd, err := BuildTendContainersCmd(tendBin)
	if err == nil {
		res, err = c.dialer.Run(ctx, sshTarget(h), cmd, opts)
	}
	<-c.readSem
	if ctx.Err() != nil {
		return
	}
	rep, containers, err := readContainers(res, err)

	c.mu.Lock()
	d := c.docker[h.ID]
	if d.target != sshTarget(h) { // deleted, or moved to another address
		c.mu.Unlock()
		return
	}
	d.asking = false
	problem := ""
	switch {
	case errors.Is(err, bpssh.ErrNotConnected): // this says nothing about Docker, and the next check says more
		containers, problem = d.stale(), d.problem
	case isNotInstalledErr(res, err) || rep.Status == "not_installed":
		d.often = false
	case rep.Status == "not_allowed":
		d.often = false
		problem = "Backplane may not list the containers of this machine yet. To allow it, connect the machine again under Settings."
	case rep.Status == "not_running":
		if containers = d.stale(); len(containers) > 0 {
			problem = "Docker isn't running."
		}
	case rep.Status == "no_answer":
		d.often = true
		containers, problem = d.stale(), "Docker is running, but it doesn't answer."
	case err != nil:
		d.often = true
		containers, problem = d.stale(), "The containers can't be read: "+capRunes(StripControlChars(err.Error()), 300)
	default:
		d.often = true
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

// readContainers takes tend's answer apart. tend also prints one when it fails.
func readContainers(res bpssh.ExecResult, err error) (TendContainersReport, []store.LiveContainer, error) {
	var rep TendContainersReport
	if errors.Is(err, bpssh.ErrNotConnected) {
		return rep, nil, err
	}
	if res.StdoutTruncated {
		return rep, nil, errors.New("the list of containers is too long")
	}
	if jsonErr := json.Unmarshal([]byte(res.Stdout), &rep); jsonErr != nil {
		if err != nil {
			return TendContainersReport{}, nil, errors.New(formatSSHError(err, res))
		}
		return TendContainersReport{}, nil, fmt.Errorf("unexpected answer from tend: %w", jsonErr)
	}
	if !supportedTendSchema(rep.SchemaVersion) || rep.Status == "ok" && (err != nil || rep.Containers == nil) {
		return TendContainersReport{}, nil, errors.New("unexpected answer from tend")
	}
	switch rep.Status {
	case "not_installed", "not_running", "not_allowed", "no_answer":
		return rep, nil, nil
	case "ok":
		containers, err := integrations.DockerContainers(rep.Containers)
		return rep, containers, err
	}
	return rep, nil, errors.New(cmp.Or(rep.Error, "unexpected answer from tend"))
}
