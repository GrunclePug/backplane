package fleet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

const (
	nightlyWindow  = 3 * time.Hour
	fetchPatience  = time.Hour        // after that, a night without the dotfiles updates the packages alone
	retryEvery     = 10 * time.Minute // between failed checks, and between attempts to start a run
	contactLostFor = time.Hour
)

// Window is one night's chance to update.
type Window struct{ Open, Close time.Time }

// lastWindow returns the newest window that has opened by now. It opens at the local time at.
func lastWindow(now time.Time, at time.Duration) Window {
	w := windowOn(now, 0, at)
	if w.Open.After(now) {
		w = windowOn(now, -1, at)
	}
	return w
}

func windowOn(now time.Time, days int, at time.Duration) Window {
	y, m, d := now.Date()
	open := time.Date(y, m, d+days, int(at/time.Hour), int(at%time.Hour/time.Minute), 0, 0, now.Location())
	return Window{Open: open, Close: open.Add(nightlyWindow)}
}

// NextUpdate returns when the next nightly window opens, or the one that is open now.
func (c *Coordinator) NextUpdate(now time.Time) Window {
	now = now.Local()
	if w := lastWindow(now, c.cfg.FleetUpdateAt); now.Before(w.Close) {
		return w
	}
	if w := windowOn(now, 0, c.cfg.FleetUpdateAt); w.Open.After(now) {
		return w
	}
	return windowOn(now, 1, c.cfg.FleetUpdateAt)
}

// tick does everything that happens without being asked for: routine checks, nightly updates and
// restarts, looking at containers, and working out which hosts have a problem. It runs once a minute and
// keeps no plan of its own, so a restart changes nothing.
func (c *Coordinator) tick(ctx context.Context, now time.Time) {
	if c.dialer == nil {
		return
	}
	now = now.Local()
	hosts, err := c.store.ListManagedHostsWithStatus(ctx)
	if err != nil {
		c.logger.Warn("fleet schedule: list hosts", "err", err)
		return
	}
	runs, err := c.store.ListHostRuns(ctx)
	if err != nil {
		c.logger.Warn("fleet schedule: list runs", "err", err)
		return
	}
	approved, err := c.store.ListApprovedAURCommits(ctx)
	if err != nil {
		c.logger.Warn("fleet schedule: list approvals", "err", err)
		return
	}
	c.resumeRestarts(hosts)
	hosts = managedLive(hosts)

	c.syncProblems(ctx, now, hosts, runs, approved)
	stale, started := c.updateNightly(ctx, now, hosts, runs, approved)
	if !started {
		c.restartNightly(ctx, now, hosts, runs, approved, stale)
	}
	if c.cfg.FleetPollInterval > 0 {
		for _, h := range hosts {
			if !h.Occupied() && (h.Snapshot == nil || now.Sub(h.Snapshot.CheckedAt) >= c.cfg.FleetPollInterval) {
				stale[h.Host.ID] = h.Host
			}
		}
		c.addWoken(ctx, now, hosts, stale)
	}
	for _, h := range stale {
		c.refreshInBackground(ctx, h)
	}
	c.pollDocker(now, hosts)
}

func managedLive(hosts []store.ManagedHostWithStatus) []store.ManagedHostWithStatus {
	var out []store.ManagedHostWithStatus
	for _, h := range hosts {
		if h.Host.Enabled && h.Host.RackMode != "blueprint" {
			out = append(out, h)
		}
	}
	return out
}

func (c *Coordinator) refreshInBackground(ctx context.Context, h store.ManagedHost) {
	if _, err := c.EnqueueRefresh(ctx, h.ID, store.ActorPoller, false); err != nil && !errors.Is(err, ErrShuttingDown) {
		c.logger.Warn("background check", "host", h.Name, "err", err)
	}
}

// addWoken adds the hosts to stale that couldn't be checked and accept connections now. One
// whose check then fails is left alone for a while.
func (c *Coordinator) addWoken(ctx context.Context, now time.Time, hosts []store.ManagedHostWithStatus, stale map[int64]store.ManagedHost) {
	var wg sync.WaitGroup
	for _, h := range hosts {
		if h.Occupied() || h.Snapshot == nil || h.Snapshot.Reachable {
			continue
		}
		c.mu.Lock()
		wait := now.Before(c.wakeRetryAt[h.Host.ID])
		c.mu.Unlock()
		if wait {
			continue
		}
		wg.Go(func() {
			if !c.answers(ctx, h.Host) {
				return
			}
			c.mu.Lock()
			c.wakeRetryAt[h.Host.ID] = now.Add(retryEvery)
			stale[h.Host.ID] = h.Host
			c.mu.Unlock()
		})
	}
	wg.Wait()
}

func answersTCP(ctx context.Context, h store.ManagedHost) bool {
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(h.Address, strconv.Itoa(h.SSHPort)))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// refreshPeers checks the other hosts that share the dotfiles after an approval was pushed.
// Until then an update would pin the commit from before it.
func (c *Coordinator) refreshPeers(hostID int64) {
	hosts, err := c.store.ListManagedHostsWithStatus(c.bgCtx)
	if err != nil {
		return
	}
	for _, h := range managedLive(hosts) {
		if h.Host.ID != hostID && h.Snapshot != nil && h.Snapshot.Reachable && h.Snapshot.DotTracked {
			c.refreshInBackground(c.bgCtx, h.Host)
		}
	}
}

// updateNightly starts the update of every host whose switch is on and that hasn't had one
// since the window opened. Hosts have to be checked first, because their last check may be an
// hour old and an update needs the current state of the dotfiles: those are returned, with whether
// something has started.
func (c *Coordinator) updateNightly(ctx context.Context, now time.Time, hosts []store.ManagedHostWithStatus, runs map[int64]store.HostRuns, approved map[string]bool) (stale map[int64]store.ManagedHost, started bool) {
	stale = make(map[int64]store.ManagedHost)
	w := lastWindow(now, c.cfg.FleetUpdateAt)
	if !now.Before(w.Close) || !c.cfg.FleetMutationTransportAllowed() {
		return stale, false
	}
	// The machine Backplane runs on may restart it, which would cut off every other update. It
	// waits until the others are done, and nothing starts while it is updating.
	othersBusy := false
	for _, h := range hosts {
		if h.ActiveJob.Changing() && h.ActiveJob.Kind == store.RestartKind {
			return stale, false // nothing else changes until that host is back
		}
		if updateRuns(h, now) {
			if isControllerHost(h.Host) {
				return stale, false
			}
			othersBusy = true
		}
	}
	var ready []FleetUpdateTarget
	var own *FleetUpdateTarget
	for _, h := range hosts {
		r := runs[h.Host.ID]
		if h.Host.AutoUpdateSince == nil || h.Host.NeedsReconcile || RanSince(h, r, w.Open) {
			continue
		}
		isOwn := isControllerHost(h.Host)
		if h.Occupied() {
			othersBusy = othersBusy || !isOwn
			continue
		}
		snap, v := h.Snapshot, EvaluateHost(h, approved, nil)
		if snap == nil || snap.CompleteAt == nil || snap.CompleteAt.Before(w.Open) || snap.Busy || snap.TendLockHeld || snap.TendUnknown ||
			v.UpdateMode != "full" && snap.DotFetchError != "" && now.Sub(w.Open) < fetchPatience {
			if snap == nil || snap.CheckedAt.Before(w.Open) || now.Sub(snap.CheckedAt) >= retryEvery {
				stale[h.Host.ID] = h.Host
				othersBusy = othersBusy || !isOwn
			}
			continue
		}
		if !r.LastTry.Before(w.Open) && now.Sub(r.LastTry) < retryEvery {
			continue // refused at the start or never connected
		}
		if v.UpdateMode == "" {
			continue
		}
		t := FleetUpdateTarget{HostID: h.Host.ID, Mode: v.UpdateMode, DotRev: v.PinnedDotRev}
		if isOwn {
			own = &t
		} else {
			ready = append(ready, t)
		}
	}
	if len(ready) == 0 && !othersBusy && own != nil {
		ready = append(ready, *own)
	}
	if len(ready) == 0 {
		return stale, false
	}
	batch, err := c.store.CreateScheduledBatch(ctx, newFleetBatchID(), w.Close)
	if err != nil {
		c.logger.Error("nightly update", "err", err)
		return stale, false
	}
	_, jobs, skipped, err := c.runBatch(ctx, batch.ID, ready, batch.Actor, "")
	if err != nil || len(skipped) > 0 {
		c.logger.Warn("nightly update", "started", len(jobs), "skipped", skipped, "err", err)
		return stale, false
	}
	c.logger.Info("nightly update", "started", len(jobs))
	return stale, true
}

const incidentPrefix = "fleet:"

// syncProblems opens and resolves the incidents of the fleet from what is on record.
func (c *Coordinator) syncProblems(ctx context.Context, now time.Time, hosts []store.ManagedHostWithStatus, runs map[int64]store.HostRuns, approved map[string]bool) {
	var want []store.Incident
	closed := c.lastClosedWindow(now)
	undecided := map[string]bool{} // it shows soon whether a running or cut off update fixes the last one
	for _, h := range hosts {
		key := fmt.Sprintf("%s%d:update", incidentPrefix, h.Host.ID)
		undecided[key] = h.ActiveJob.Changing() || h.Host.NeedsReconcile
		if msg := updateProblem(now, h, runs[h.Host.ID], closed, approved); msg != "" {
			want = append(want, store.Incident{
				Key: key, Severity: "warning", Source: h.Host.Name,
				Title: h.Host.Name + " wasn't updated", Message: msg,
			})
		}
		if s := h.Snapshot; h.Host.AutoUpdateSince != nil && s != nil && s.UnreachableSince != nil && now.Sub(*s.UnreachableSince) >= contactLostFor {
			since := s.UnreachableSince.Local().Format("Mon 2 Jan 15:04")
			inc := store.Incident{
				Key: fmt.Sprintf("%s%d:contact", incidentPrefix, h.Host.ID), Severity: "critical", Source: h.Host.Name,
				Title: "Can't reach " + h.Host.Name, Message: "No contact since " + since + ".",
			}
			if s.Answered {
				inc.Title = "Can't check " + h.Host.Name
				inc.Message = fmt.Sprintf("It answers, but every check has failed since %s: %s", since, capRunes(s.LastError, 300))
			}
			want = append(want, inc)
		}
	}
	changed, err := c.store.SyncIncidents(ctx, incidentPrefix, want, func(key string) bool {
		return !undecided[key] && !store.IsRestartIncident(key)
	}, false)
	if err != nil {
		c.logger.Warn("sync fleet incidents", "err", err)
		return
	}
	// The job that failed opens these.
	ended, err := c.store.SyncRestartIncidents(ctx)
	if err != nil {
		c.logger.Warn("sync restart incidents", "err", err)
	}
	if (changed || ended) && c.broker != nil {
		c.broker.Publish("alerts", "fleet")
		c.publishFleet("incidents")
	}
}

// LastClosed returns the newest nightly window that is over.
func (c *Coordinator) LastClosed(now time.Time) Window { return c.lastClosedWindow(now.Local()) }

func (c *Coordinator) lastClosedWindow(now time.Time) Window {
	w := lastWindow(now, c.cfg.FleetUpdateAt)
	if now.Before(w.Close) {
		w = windowOn(w.Open, -1, c.cfg.FleetUpdateAt)
	}
	return w
}

// updateProblem says why a host needs a look at its updates: the last one failed, or the last
// window closed without one. A completed update ends both, also one started by hand.
func updateProblem(now time.Time, h store.ManagedHostWithStatus, r store.HostRuns, closed Window, approved map[string]bool) string {
	done := lastCompleted(h, r)
	if last := r.Last; last != nil && last.FinishedAt != nil && done.Before(*last.StartedAt) {
		switch {
		case last.Status == "failed":
			return "The last update failed: " + capRunes(last.ErrorText, 300)
		case last.Status == "outcome_unknown" && h.Host.NeedsReconcile && now.Sub(*last.FinishedAt) >= contactLostFor:
			return "Contact was lost during the last update, and its result is still unknown."
		}
	}
	since := h.Host.AutoUpdateSince
	if since == nil || !since.Before(closed.Open) || RanSince(h, r, closed.Open) {
		return ""
	}
	// Name a cause only if it still holds, and isn't something that passes by itself.
	why := ""
	if !h.ActiveJob.Changing() {
		if v := EvaluateHost(h, approved, nil); v.UpdateMode == "" {
			why = " Right now " + v.UpdateBlocked + "."
		}
	}
	return fmt.Sprintf("No nightly update ran on %s.%s", closed.Open.Format("Mon 2 Jan"), why)
}

// RanSince reports whether an update has been running on a host at or after at, whatever its
// result. One started by hand on the host counts when it completed.
func RanSince(h store.ManagedHostWithStatus, r store.HostRuns, at time.Time) bool {
	if j := r.Last; j != nil && (j.FinishedAt == nil || !j.FinishedAt.Before(at)) {
		return true
	}
	return !lastCompleted(h, r).Before(at)
}

// lastCompleted returns when a host last finished an update, counting those started by hand.
func lastCompleted(h store.ManagedHostWithStatus, r store.HostRuns) time.Time {
	var at time.Time
	if j := r.LastSucceeded; j != nil && j.FinishedAt != nil {
		at = *j.FinishedAt
	}
	if h.Snapshot == nil {
		return at
	}
	chk, err := ParseTendCheck(h.Snapshot.TendJSON)
	if err != nil || chk.RunState == nil {
		return at
	}
	rs := chk.RunState
	if rs.Status != "completed" || rs.FinishedAt == nil || !rs.FinishedAt.After(at) || chk.Features.Packages && !rs.ranStage("packages") {
		return at
	}
	return *rs.FinishedAt
}

func (r TendRunReport) ranStage(name string) bool {
	for _, st := range r.Stages {
		if st.Stage == name {
			return st.Outcome != "skipped"
		}
	}
	return false
}
