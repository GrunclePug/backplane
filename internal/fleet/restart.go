package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

// restartTimes are the time limits of nightly restarts.
type restartTimes struct {
	answer  time.Duration // for tend to say whether the host restarts; its checks can take over a minute
	every   time.Duration // between two looks whether the host is back
	stillUp time.Duration // tend restarts within seconds, so one that is still due after this never happened
	back    time.Duration // for the host to be back
	resumed time.Duration // to find out about a host after Backplane was away itself
}

var defaultRestartTimes = restartTimes{
	answer: 2 * time.Minute, every: 15 * time.Second, stillUp: 3 * time.Minute, back: 10 * time.Minute, resumed: 3 * time.Minute,
}

const (
	askAgainAfter  = 30 * time.Minute // a host that was busy
	updatePatience = 90 * time.Minute // how long restarts wait for the updates of other hosts
	ownTurn        = time.Hour        // before the window closes, when Backplane's own host no longer waits for the others
)

// TendRebootReport mirrors `tend reboot --json`.
type TendRebootReport struct {
	SchemaVersion int    `json:"schema_version"`
	Status        string `json:"status"` // restarting, not_due, busy, off, blocked
	Busy          []struct {
		Name   string `json:"name"`
		Reason string `json:"reason"`
	} `json:"busy,omitempty"`
	Error string `json:"error,omitempty"`
}

// BuildTendRebootCmd builds the remote command that restarts a machine if it is free.
func BuildTendRebootCmd(tendBin string) (string, error) {
	if err := store.ValidateTendBin(tendBin); err != nil {
		return "", err
	}
	return tendBin + " reboot --json", nil
}

// ParseTendReboot decodes `tend reboot --json` stdout.
func ParseTendReboot(stdout string) (TendRebootReport, error) {
	var rep TendRebootReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		return rep, fmt.Errorf("parse tend reboot json: %w", err)
	}
	if !supportedTendSchema(rep.SchemaVersion) {
		return rep, fmt.Errorf("unsupported tend reboot schema_version %d", rep.SchemaVersion)
	}
	clean := func(s string) string { return capRunes(StripControlChars(strings.TrimSpace(s)), 200) }
	rep.Error = clean(rep.Error)
	rep.Busy = rep.Busy[:min(len(rep.Busy), 10)]
	for i, b := range rep.Busy {
		rep.Busy[i].Name, rep.Busy[i].Reason = clean(b.Name), clean(b.Reason)
	}
	return rep, nil
}

// refusal says why a machine doesn't restart, or nothing if it does or may.
func (r TendRebootReport) refusal() string {
	switch r.Status {
	case "busy":
		var reasons []string
		for _, b := range r.Busy {
			reasons = append(reasons, strings.Trim(b.Name+": "+b.Reason, ": "))
		}
		return strings.TrimSuffix("it was busy: "+strings.Join(reasons, "; "), ": ")
	case "not_due":
		return "no restart was due any more"
	case "off":
		return "the machine doesn't allow it"
	case "blocked":
		return strings.TrimSuffix("tend can't restart it: "+r.Error, ": ")
	}
	return ""
}

// restartNightly asks the next host to restart that needs it. It works that out again every minute from
// the last restart of each host on record, so it needs no list of its own. Only one host restarts at a
// time, after the updates of this night, and the one Backplane runs on goes last. Hosts that have to be
// checked first are added to stale.
func (c *Coordinator) restartNightly(ctx context.Context, now time.Time, hosts []store.ManagedHostWithStatus, runs map[int64]store.HostRuns, approved map[string]bool, stale map[int64]store.ManagedHost) {
	w := lastWindow(now, c.cfg.FleetUpdateAt)
	if !now.Before(w.Close.Add(-c.restart.back)) || !c.cfg.FleetMutationTransportAllowed() {
		return
	}
	for _, h := range hosts {
		r := runs[h.Host.ID]
		last := restartTonight(r, w)
		switch {
		case h.ActiveJob.Changing() || updateRuns(h, now) || h.Host.RestartFailed(),
			last != nil && last.Status == "failed" && last.StartedAt != nil,
			last != nil && last.Status == "succeeded" && isControllerHost(h.Host),
			now.Sub(w.Open) < updatePatience && updateToCome(h, r, w, approved):
			return
		}
	}
	var next, own *store.ManagedHostWithStatus
	var asked time.Time // when next was last asked this night
	othersWait := false
	for _, h := range hosts {
		r, snap := runs[h.Host.ID], h.Snapshot
		last := restartTonight(r, w)
		if !h.Host.AutoRestart || h.Host.NeedsReconcile || snap == nil || !snap.Reachable ||
			last != nil && last.Status == "succeeded" || !lastUpdateFine(h, r, w) {
			continue
		}
		isOwn := isControllerHost(h.Host)
		if snap.CompleteAt == nil || snap.CompleteAt.Before(w.Open) {
			othersWait = othersWait || !isOwn
			if !h.Occupied() && now.Sub(snap.CheckedAt) >= retryEvery {
				stale[h.Host.ID] = h.Host
			}
			continue
		}
		v := EvaluateHost(h, approved, nil)
		if !v.RebootRequired || !v.Features.Reboot || v.TendProxmox {
			continue
		}
		var at time.Time
		if last != nil {
			at = last.CreatedAt
		}
		switch ready := !h.Occupied() && now.Sub(at) >= askAgainAfter; {
		case isOwn && ready:
			own = &h
		case isOwn:
		case ready && (next == nil || at.Before(asked)):
			next, asked, othersWait = &h, at, true
		default:
			othersWait = true
		}
	}
	if next == nil && own != nil && (!othersWait || !now.Before(w.Close.Add(-ownTurn))) {
		next = own
	}
	if next == nil {
		return
	}
	batch, err := c.store.CreateScheduledBatch(ctx, newFleetBatchID(), w.Close)
	if err != nil {
		c.logger.Error("nightly restart", "err", err)
		return
	}
	if err := c.reserveSlot(); err != nil {
		return
	}
	job, err := c.store.CreateRestartJob(ctx, next.Host, batch.ID)
	if err != nil {
		c.releaseSlot()
		c.logger.Warn("nightly restart", "host", next.Host.Name, "err", err)
		return
	}
	c.logger.Info("nightly restart", "host", next.Host.Name)
	c.publishFleet(fmt.Sprintf("host:%d:job:%d:queued", job.HostID, job.ID))
	c.followRestart(job.ID, func() { c.runJob(job) })
}

// restartTonight returns the last restart of a host if it was asked for in this window.
func restartTonight(r store.HostRuns, w Window) *store.FleetJob {
	if r.LastRestart == nil || r.LastRestart.CreatedAt.Before(w.Open) {
		return nil
	}
	return r.LastRestart
}

// updateToCome reports whether a host still gets its update this night. One that can't be reached or
// updated doesn't hold up the others.
func updateToCome(h store.ManagedHostWithStatus, r store.HostRuns, w Window, approved map[string]bool) bool {
	s := h.Snapshot
	if h.Host.AutoUpdateSince == nil || h.Host.NeedsReconcile || RanSince(h, r, w.Open) {
		return false
	}
	return s == nil || s.Reachable && (s.CompleteAt == nil || s.CompleteAt.Before(w.Open) || EvaluateHost(h, approved, nil).UpdateMode != "")
}

// lastUpdateFine reports whether nothing about the updates of a host speaks against a restart: the last
// one worked, and one that updates itself at night has done so in this one.
func lastUpdateFine(h store.ManagedHostWithStatus, r store.HostRuns, w Window) bool {
	done := lastCompleted(h, r)
	if h.Host.AutoUpdateSince != nil && done.Before(w.Open) {
		return false
	}
	last := r.Last
	return last == nil || last.Status == "succeeded" || last.StartedAt != nil && done.After(*last.StartedAt)
}

// followRestart runs one part of a restart in the background, in a slot that is already reserved.
// Nobody else picks the job up meanwhile, and what comes next starts right after it.
func (c *Coordinator) followRestart(jobID int64, part func()) {
	c.mu.Lock()
	c.following[jobID] = true
	c.mu.Unlock()
	go func() {
		defer c.releaseSlot()
		defer c.pingSchedule()
		part()
		c.mu.Lock()
		delete(c.following, jobID)
		c.mu.Unlock()
	}()
}

// resumeRestarts goes on waiting for hosts whose restart nobody follows any more, because Backplane was
// gone in between or couldn't save the result. It never sends a restart again.
func (c *Coordinator) resumeRestarts(hosts []store.ManagedHostWithStatus) {
	for _, h := range hosts {
		job := h.ActiveJob
		if job == nil || job.Kind != store.RestartKind || job.Status != "running" {
			continue
		}
		c.mu.Lock()
		followed := c.following[job.ID]
		c.mu.Unlock()
		if followed || c.reserveSlot() != nil {
			continue
		}
		c.followRestart(job.ID, func() {
			sem := c.hostSem(job.HostID)
			select {
			case sem <- struct{}{}:
			case <-c.bgCtx.Done():
				return
			}
			defer func() { <-sem }()
			// It may have ended since it was listed.
			if cur, err := c.store.GetFleetJob(c.bgCtx, job.ID); err != nil || cur.Status != "running" {
				return
			}
			c.logger.Info("still waiting for a host to be back", "host", h.Host.Name)
			asked, until := *job.StartedAt, time.Now().Add(c.restart.resumed)
			if full := asked.Add(c.restart.back); full.After(until) {
				until = full
			}
			c.awaitRestart(*job, asked, until)
			c.publishFleet(fmt.Sprintf("host:%d:job:%d:done", job.HostID, job.ID))
		})
	}
}

// execTendReboot asks a host to restart and waits until it is back. Only a clear no ends the job
// without waiting: after a lost connection or an answer that makes no sense, the host may be restarting.
func (c *Coordinator) execTendReboot(ctx context.Context, host store.ManagedHost, job store.FleetJob, handle *runningHandle) {
	// tend's answer is kept, because it says whether a refusal passes by itself.
	cancel := func(reason string, rep TendRebootReport) {
		answer, _ := json.Marshal(rep)
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{Status: "cancelled", ErrorText: reason, PlanJSON: string(answer)})
	}
	tendBin, _, _ := c.hostTendContext(ctx, host.ID)
	cmd, err := BuildTendRebootCmd(tendBin)
	if err != nil {
		cancel(err.Error(), TendRebootReport{})
		return
	}
	auditID, err := c.store.RecordAudit(ctx, job.Actor, "fleet_tend_reboot", "managed_host", host.Name, "bin="+tendBin, "running")
	if err != nil {
		cancel("failed to record audit intent before dispatch: "+err.Error(), TendRebootReport{})
		return
	}
	giveUp := time.AfterFunc(c.restart.answer, func() { handle.triggerDetach() })
	res, runErr := c.dialer.Run(ctx, sshTarget(host), cmd, c.mutOpts(handle))
	giveUp.Stop()
	handle.setDetach(nil)

	rep, parseErr := ParseTendReboot(res.Stdout)
	if parseErr != nil && (res.ExitCode == 126 || res.ExitCode == 127) { // the key may not do this, or tend is gone
		rep, parseErr = TendRebootReport{SchemaVersion: 2, Status: "blocked", Error: capRunes(StripControlChars(formatSSHError(runErr, res)), 200)}, nil
	}
	reason := ""
	if errors.Is(runErr, bpssh.ErrNotConnected) {
		reason = "it couldn't be reached: " + formatSSHError(runErr, res)
	} else if parseErr == nil {
		reason = rep.refusal()
	}
	if reason != "" {
		_ = c.store.UpdateAudit(ctx, auditID, "cancelled", reason)
		if errors.Is(runErr, bpssh.ErrNotConnected) {
			c.markUnreachable(host, formatSSHError(runErr, res), !errors.Is(runErr, bpssh.ErrNoAnswer))
		} else {
			// Otherwise a host that needs no restart any more would be asked all night.
			c.refreshSnapshotQuietly(ctx, host)
		}
		cancel(reason, rep)
		return
	}
	detail := "restarting"
	if rep.Status != "restarting" {
		detail = "no clear answer, so it may be restarting"
	}
	_ = c.store.UpdateAudit(ctx, auditID, "ok", detail)
	c.awaitRestart(job, time.Now(), time.Now().Add(c.restart.back))
}

// awaitRestart checks a host that was asked to restart until it is back, and ends the job with the
// result. It gives up at until. When Backplane stops, the job stays as it is, and resumeRestarts takes
// it up again later.
func (c *Coordinator) awaitRestart(job store.FleetJob, asked, until time.Time) {
	ctx := c.bgCtx
	end := func(comp store.FleetJobCompletion) {
		comp.ErrorText, comp.BumpMutationSeq = comp.RestartProblem, true
		if comp.Status == "failed" {
			c.logger.Error("nightly restart", "host", job.HostName, "problem", comp.RestartProblem)
		}
		c.completeJobDurable(job.ID, job.HostID, true, comp)
		if comp.RestartProblem != "" && c.broker != nil {
			c.broker.Publish("alerts", "fleet")
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(c.restart.every):
		}
		// Every edit of the host makes checks with its older version worthless.
		host, err := c.store.GetManagedHost(ctx, job.HostID)
		if err != nil {
			if ctx.Err() == nil {
				c.logger.Warn("wait for a restart", "host", job.HostName, "err", err)
			}
			continue
		}
		took := time.Since(asked) // a check that began in time counts, however long it takes
		due, err := c.checkRestarted(ctx, host)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err == nil && !due && took <= c.restart.back:
			end(store.FleetJobCompletion{Status: "succeeded"})
			return
		case err == nil && !due:
			end(store.FleetJobCompletion{Status: "failed", RestartProblem: fmt.Sprintf("It was only back after %d minutes.", int(took.Minutes()))})
			return
		case err == nil && took >= c.restart.stillUp:
			end(store.FleetJobCompletion{Status: "failed", RestartProblem: "It answers, but still needs a restart."})
			return
		case err != nil && !time.Now().Before(until):
			c.markUnreachable(host, err.Error(), !errors.Is(err, bpssh.ErrNoAnswer))
			end(store.FleetJobCompletion{
				Status:         "failed",
				RestartProblem: fmt.Sprintf("It isn't back after %d minutes: %s.", int(time.Since(asked).Minutes()), strings.TrimSuffix(capRunes(err.Error(), 300), ".")),
			})
			return
		}
	}
}

// checkRestarted checks a host completely and reports whether it still needs a restart.
func (c *Coordinator) checkRestarted(ctx context.Context, host store.ManagedHost) (due bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	started := time.Now()
	if _, res, err := c.check(ctx, host, false); err != nil {
		return false, sshError{err, formatSSHError(err, res)}
	}
	snap, err := c.store.GetManagedHostSnapshot(ctx, host.ID)
	if err != nil {
		return false, err
	}
	chk, err := ParseTendCheck(snap.TendJSON)
	switch {
	case snap.CompleteAt == nil || snap.CompleteAt.Before(started) || err != nil:
		return false, errors.New("it answers, but the check didn't get everything it asked for")
	case chk.ConfigError != "":
		return false, errors.New("it answers, but tend can't say whether it still needs a restart: " + chk.ConfigError)
	}
	return chk.Advisories.RebootRequired, nil
}

// sshError is the error of a command with the text that is shown for it.
type sshError struct {
	error
	text string
}

func (e sshError) Error() string { return e.text }
func (e sshError) Unwrap() error { return e.error }
