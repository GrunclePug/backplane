package fleet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

// FleetUpdateTarget describes one host of an update.
type FleetUpdateTarget struct {
	HostID int64
	Mode   string // "full" | "os_only"
	DotRev string
}

func newFleetBatchID() string {
	var raw [6]byte
	_, _ = rand.Read(raw[:])
	return fmt.Sprintf("upd-%s-%s", time.Now().UTC().Format("20060102T150405Z"), hex.EncodeToString(raw[:]))
}

func isControllerHost(h store.ManagedHost) bool {
	addr := strings.TrimSpace(strings.ToLower(h.Address))
	name := strings.TrimSpace(strings.ToLower(h.Name))
	if addr == "localhost" || addr == "127.0.0.1" || addr == "::1" {
		return true
	}
	if hn, err := os.Hostname(); err == nil {
		hn = strings.TrimSpace(strings.ToLower(hn))
		shortHN, _, _ := strings.Cut(hn, ".")
		if hn != "" && (addr == hn || name == hn || (shortHN != "" && (addr == shortHN || name == shortHN))) {
			return true
		}
	}
	if targetIP := net.ParseIP(addr); targetIP != nil {
		if targetIP.IsLoopback() {
			return true
		}
		if ifAddrs, err := net.InterfaceAddrs(); err == nil {
			for _, a := range ifAddrs {
				var ip net.IP
				switch v := a.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				if ip != nil && ip.Equal(targetIP) {
					return true
				}
			}
		}
	}
	for _, tag := range strings.Split(h.Tags, ",") {
		if strings.EqualFold(strings.TrimSpace(tag), "controller") {
			return true
		}
	}
	return false
}

// runInlineTendCheck stores the state of tend and reports whether it is now known: tend answered
// and no run of it is in progress, or it isn't installed.
func (c *Coordinator) runInlineTendCheck(ctx context.Context, host store.ManagedHost, probeSudo bool) bool {
	tend, err := c.askTend(ctx, host, probeSudo)
	if err == nil {
		return c.storeTend(host, tend)
	}
	if ctx.Err() == nil {
		// Fail closed: mark tend_lock_held as unknown on hosts known to have tend
		// so ClearHostReconcile cannot clear reconcile using a stale unlocked flag.
		_ = c.store.MarkManagedHostTendLockUnknown(context.Background(), host.ID, host.ConfigVersion)
	}
	return false
}

// tendAnswer is what `tend check` said about a host.
type tendAnswer struct {
	bin        string // empty when tend isn't installed
	res        bpssh.ExecResult
	chk        TendCheckReport
	unknownJob store.FleetJob // the run it was asked about, when the outcome of one is open
}

// askTend runs `tend check` on a host. It returns an error unless tend answered or is known to
// be missing.
func (c *Coordinator) askTend(ctx context.Context, host store.ManagedHost, probeSudo bool) (tendAnswer, error) {
	var a tendAnswer
	// Ask about one particular run only while its outcome is open. Otherwise tend reports its
	// latest run, which may have been started by hand.
	if host.NeedsReconcile {
		if j, err := c.store.FindLatestUnknownTendRun(ctx, host.ID); err == nil {
			a.unknownJob = j
		}
	}
	cachedBin := ""
	if snap, err := c.store.GetManagedHostSnapshot(ctx, host.ID); err == nil {
		cachedBin = snap.TendBin
	}
	for _, bin := range TendProbeOrderFor(cachedBin) {
		cmd, err := BuildTendCheckCmd(bin, probeSudo, a.unknownJob.RunID)
		if err != nil {
			return a, err
		}
		a.res, err = c.dialer.Run(ctx, sshTarget(host), cmd, c.readOpts())
		if isNotInstalledErr(a.res, err) {
			continue
		}
		if err == nil && a.res.StdoutTruncated {
			err = errors.New("tend check stdout exceeded 4 MiB limit")
		}
		if err == nil {
			a.chk, err = ParseTendCheck(a.res.Stdout)
		}
		if err != nil {
			return a, err
		}
		a.bin = bin
		return a, nil
	}
	return a, ctx.Err()
}

// storeTend stores the answer of tend and reports whether its state is now known.
func (c *Coordinator) storeTend(host store.ManagedHost, a tendAnswer) bool {
	if a.bin == "" {
		return c.store.UpdateManagedHostTendSnapshot(context.Background(), host.ID, host.ConfigVersion, store.TendSnapshotUpdate{}) == nil
	}
	chk, runID := a.chk, a.unknownJob.RunID

	aurTotal := 0
	aurFlagged := 0
	for _, p := range chk.AUROutdated {
		if p.Approved {
			continue
		}
		aurTotal++
		if len(p.Flags) > 0 {
			aurFlagged++
		}
	}

	upd := store.TendSnapshotUpdate{
		Version:         chk.TendVersion,
		TendBin:         a.bin,
		OSBackend:       chk.OSBackend,
		Proxmox:         chk.Proxmox,
		PackagesCount:   chk.PackagesCount,
		PackagesMajor:   chk.PackagesMajor,
		AURCount:        aurTotal,
		AURFlagged:      aurFlagged,
		RebootRequired:  chk.Advisories.RebootRequired,
		ServicesPending: len(chk.Advisories.ServicesPending),
		LockHeld:        chk.LockHeld,
		TendJSON:        a.res.Stdout,
	}
	if chk.SudoReady != nil {
		upd.SudoProbed = true
		upd.SudoReady = *chk.SudoReady
	}
	if chk.Dot != nil {
		upd.DotDirtySet = true
		upd.DotDirty = chk.Dot.Dirty
		upd.DotDirtyFiles = strings.Join(chk.Dot.DirtyFiles, "\n")
	}
	stored := c.store.UpdateManagedHostTendSnapshot(context.Background(), host.ID, host.ConfigVersion, upd) == nil

	// Reconcile an outcome_unknown tend_run job only when tend reports
	// lock_held=false AND a Schema v2 RunState with a recognized terminal status.
	if runID != "" && !chk.LockHeld && chk.RunState != nil && supportedTendSchema(chk.RunState.SchemaVersion) && chk.RunState.RunID == runID {
		switch chk.RunState.Status {
		case "completed", "failed", "blocked", "interrupted":
			rawState, _ := json.Marshal(chk.RunState)
			recStatus := "failed"
			recErr := "tend run finished with status " + chk.RunState.Status
			if chk.RunState.Status == "completed" {
				recStatus = "succeeded"
				recErr = ""
			}
			_ = c.store.ReconcileTendRunJob(context.Background(), a.unknownJob.ID, host.ID, recStatus, recErr, string(rawState))
		}
	}
	return stored && !chk.LockHeld
}

// EnqueueFleetUpdate creates a durable 2-hour batch authorization and schedules `tend run`
// across one or more hosts (per-host Update is a batch of 1). Non-controller hosts run in
// parallel (bounded by fleetMutConcurrency = 4) and the controller host runs last.
func (c *Coordinator) EnqueueFleetUpdate(
	ctx context.Context,
	targets []FleetUpdateTarget,
	actor, sessionTokenHash string,
) (batchID string, jobs []store.FleetJob, skipped []string, err error) {
	if c.dialer == nil {
		return "", nil, nil, ErrFleetNotConfigured
	}
	if !c.cfg.FleetMutationTransportAllowed() {
		return "", nil, nil, ErrInsecureTransport
	}
	if len(targets) == 0 {
		return "", nil, nil, fmt.Errorf("%w: no hosts selected for update", store.ErrConflict)
	}
	batchID = newFleetBatchID()
	if _, err := c.store.CreateFleetBatch(ctx, batchID, actor, sessionTokenHash, 2*time.Hour); err != nil {
		return "", nil, nil, err
	}
	return c.runBatch(ctx, batchID, targets, actor, sessionTokenHash)
}

// updateRuns reports whether a host has an update queued or running. One that Backplane lost
// contact with counts for an hour, or until a complete check has shown that it's over.
func updateRuns(h store.ManagedHostWithStatus, now time.Time) bool {
	if h.ActiveJob != nil && h.ActiveJob.Kind == "tend_run" {
		return true
	}
	lost := h.LatestUnknown
	if !h.Host.NeedsReconcile || lost == nil || lost.Kind != "tend_run" || lost.FinishedAt == nil || now.Sub(*lost.FinishedAt) >= contactLostFor {
		return false
	}
	return h.Snapshot == nil || h.Snapshot.CompleteAt == nil || h.Snapshot.CompleteAt.Before(*lost.FinishedAt)
}

// updating names a host whose update is queued or running: the one Backplane runs on, and any
// other. An update of the first may restart Backplane, which cuts off the others.
func (c *Coordinator) updating(ctx context.Context) (own, other string, err error) {
	hosts, err := c.store.ListManagedHostsWithStatus(ctx)
	if err != nil {
		return "", "", fmt.Errorf("list running updates: %w", err)
	}
	for _, h := range hosts {
		switch {
		case !updateRuns(h, time.Now()):
		case isControllerHost(h.Host):
			own = h.Host.Name
		default:
			other = h.Host.Name
		}
	}
	return own, other, nil
}

// planRun works out again what a queued update can do, now that nothing else runs on its host.
// A check may have come in since it was queued.
func (c *Coordinator) planRun(ctx context.Context, job store.FleetJob) error {
	hosts, err := c.store.ListManagedHostsWithStatus(ctx)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		if h.Host.ID != job.HostID {
			continue
		}
		h.ActiveJob = nil // the update itself
		v := EvaluateHost(h, nil, nil)
		if v.UpdateMode == "" {
			return fmt.Errorf("%w: %s", store.ErrConflict, v.UpdateBlocked)
		}
		return c.store.SetQueuedRunPlan(ctx, job.ID, v.UpdateMode, v.PinnedDotRev)
	}
	return store.ErrNotFound
}

// runBatch queues an update for each target under an authorization that already exists.
func (c *Coordinator) runBatch(
	ctx context.Context,
	batchID string,
	targets []FleetUpdateTarget,
	actor, sessionTokenHash string,
) (_ string, jobs []store.FleetJob, skipped []string, err error) {
	type admittedItem struct {
		job          store.FleetJob
		isController bool
	}
	var admitted []admittedItem
	single := len(targets) == 1

	// Two batches that start at the same moment must see each other's jobs.
	c.batchMu.Lock()
	defer c.batchMu.Unlock()
	own, other, err := c.updating(ctx)
	if err != nil {
		return "", nil, nil, err
	}

	for _, t := range targets {
		host, hErr := c.store.GetManagedHost(ctx, t.HostID)
		hostLabel := fmt.Sprintf("host #%d", t.HostID)
		if hErr == nil {
			hostLabel = host.Name
		}
		if c.isHostBlocked(t.HostID) {
			reason := fmt.Errorf("%w: host %s mutations are blocked after a database finalization failure; restart backplane to reconcile", store.ErrConflict, hostLabel)
			if single {
				return "", nil, nil, reason
			}
			skipped = append(skipped, hostLabel+": blocked pending restart")
			continue
		}
		isCtrl := hErr == nil && isControllerHost(host)
		conflict := ""
		if isCtrl && other != "" {
			conflict = "it runs Backplane and has to wait for the update of " + other
		} else if !isCtrl && own != "" {
			conflict = own + " runs Backplane and is updating, so this has to wait"
		}
		if conflict != "" {
			if single {
				return "", nil, nil, fmt.Errorf("%w: %s", store.ErrConflict, conflict)
			}
			skipped = append(skipped, hostLabel+": "+conflict)
			continue
		}
		if err := c.reserveSlot(); err != nil {
			if single || len(admitted) == 0 {
				return "", nil, skipped, err
			}
			skipped = append(skipped, hostLabel+": "+err.Error())
			continue
		}
		job, jErr := c.store.CreateTendRunJob(ctx, t.HostID, actor, sessionTokenHash, batchID, NewTendRunID(), t.DotRev, t.Mode)
		if jErr != nil {
			c.releaseSlot()
			if single {
				return "", nil, nil, jErr
			}
			skipped = append(skipped, hostLabel+": "+jErr.Error())
			continue
		}
		admitted = append(admitted, admittedItem{job: job, isController: isCtrl})
		jobs = append(jobs, job)
	}

	if len(admitted) == 0 {
		msg := "no eligible hosts could be queued"
		if len(skipped) > 0 {
			msg = strings.Join(skipped, "; ")
		}
		return "", nil, skipped, fmt.Errorf("%w: %s", store.ErrConflict, msg)
	}

	var primary, deferred []store.FleetJob
	for _, item := range admitted {
		if item.isController {
			deferred = append(deferred, item.job)
		} else {
			primary = append(primary, item.job)
		}
	}

	var primaryWG sync.WaitGroup
	var allWG sync.WaitGroup
	allWG.Add(len(primary) + len(deferred))
	primaryWG.Add(len(primary))

	for _, j := range primary {
		job := j
		c.publishFleet(fmt.Sprintf("host:%d:job:%d:queued", job.HostID, job.ID))
		go func() {
			defer c.releaseSlot()
			defer allWG.Done()
			defer primaryWG.Done()
			c.runJob(job)
		}()
	}

	if len(deferred) > 0 {
		for _, j := range deferred {
			c.publishFleet(fmt.Sprintf("host:%d:job:%d:queued", j.HostID, j.ID))
		}
		go func() {
			primaryWG.Wait()
			for _, j := range deferred {
				job := j
				go func() {
					defer c.releaseSlot()
					defer allWG.Done()
					c.runJob(job)
				}()
			}
		}()
	}

	go func() {
		allWG.Wait()
		select {
		case c.runEnded <- struct{}{}:
		default:
		}
	}()

	return batchID, jobs, skipped, nil
}

// EnqueueAURApprove schedules an audited `tend approve-aur` mutation job for (pkgbase, commit).
func (c *Coordinator) EnqueueAURApprove(
	ctx context.Context,
	hostID int64,
	actor, sessionTokenHash, pkgbase, commit string,
	network bool,
) (store.FleetJob, error) {
	if c.dialer == nil {
		return store.FleetJob{}, ErrFleetNotConfigured
	}
	if !c.cfg.FleetMutationTransportAllowed() {
		return store.FleetJob{}, ErrInsecureTransport
	}
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		return store.FleetJob{}, err
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		return store.FleetJob{}, fmt.Errorf("invalid AUR commit: %w", err)
	}
	if c.isHostBlocked(hostID) {
		return store.FleetJob{}, fmt.Errorf("%w: host mutations are blocked after a database finalization failure; restart backplane to reconcile", store.ErrConflict)
	}
	if err := c.reserveSlot(); err != nil {
		return store.FleetJob{}, err
	}
	job, err := c.store.CreateTendActionJob(ctx, hostID, "tend_approve_aur", actor, sessionTokenHash, "approve", pkgbase+"@"+commit, network)
	if err != nil {
		c.releaseSlot()
		return store.FleetJob{}, err
	}
	c.spawn(job)
	return job, nil
}

// EnqueueRestartService schedules an audited `tend restart --json -- <service>` mutation job.
func (c *Coordinator) EnqueueRestartService(ctx context.Context, hostID int64, actor, sessionTokenHash, serviceName string) (store.FleetJob, error) {
	if c.dialer == nil {
		return store.FleetJob{}, ErrFleetNotConfigured
	}
	if !c.cfg.FleetMutationTransportAllowed() {
		return store.FleetJob{}, ErrInsecureTransport
	}
	if err := store.ValidateTendServiceName(serviceName); err != nil {
		return store.FleetJob{}, err
	}
	if c.isHostBlocked(hostID) {
		return store.FleetJob{}, fmt.Errorf("%w: host mutations are blocked after a database finalization failure; restart backplane to reconcile", store.ErrConflict)
	}
	if err := c.reserveSlot(); err != nil {
		return store.FleetJob{}, err
	}
	job, err := c.store.CreateTendActionJob(ctx, hostID, "tend_restart_service", actor, sessionTokenHash, "restart_service", serviceName, false)
	if err != nil {
		c.releaseSlot()
		return store.FleetJob{}, err
	}
	c.spawn(job)
	return job, nil
}

func (c *Coordinator) hostTendContext(ctx context.Context, hostID int64) (tendBin, tendVersion string, chk *TendCheckReport) {
	snap, err := c.store.GetManagedHostSnapshot(ctx, hostID)
	if err != nil {
		return TendBinaryPackage, "", nil
	}
	tendBin = ResolveTendBin(&snap)
	tendVersion = snap.TendVersion
	if snap.TendJSON != "" && snap.TendJSON != "{}" {
		if parsed, pErr := ParseTendCheck(snap.TendJSON); pErr == nil {
			chk = &parsed
		}
	}
	return tendBin, tendVersion, chk
}

// FetchAURDiff executes read-only `tend diff-aur --json` over SSH on hostID (serialized
// with the read semaphore then per-host lock to match runJob lock ordering).
func (c *Coordinator) FetchAURDiff(ctx context.Context, hostID int64, pkgbase, commit string) (TendAURDiffReport, error) {
	if c.dialer == nil {
		return TendAURDiffReport{}, ErrFleetNotConfigured
	}
	host, err := c.store.GetManagedHost(ctx, hostID)
	if err != nil {
		return TendAURDiffReport{}, err
	}
	if !host.Enabled || host.RackMode == "blueprint" {
		return TendAURDiffReport{}, fmt.Errorf("%w: host %s is unavailable", store.ErrConflict, host.Name)
	}
	tendBin, _, _ := c.hostTendContext(ctx, host.ID)
	cmd, err := BuildTendDiffAURCmd(tendBin, pkgbase, commit)
	if err != nil {
		return TendAURDiffReport{}, err
	}

	select {
	case c.readSem <- struct{}{}:
	case <-ctx.Done():
		return TendAURDiffReport{}, ctx.Err()
	}
	defer func() { <-c.readSem }()

	hostSem := c.hostSem(host.ID)
	select {
	case hostSem <- struct{}{}:
	case <-ctx.Done():
		return TendAURDiffReport{}, ctx.Err()
	}
	defer func() { <-hostSem }()

	res, runErr := c.dialer.Run(ctx, sshTarget(host), cmd, c.readOpts())
	if runErr != nil || res.StdoutTruncated {
		if res.StdoutTruncated {
			return TendAURDiffReport{}, errors.New("tend diff-aur output exceeded 4 MiB limit")
		}
		return TendAURDiffReport{}, errors.New(formatTendJSONError(runErr, res))
	}
	diff, err := ParseTendAURDiff(res.Stdout)
	if err == nil && (diff.PkgBase != pkgbase || diff.Commit != commit) {
		return TendAURDiffReport{}, fmt.Errorf("%s answered with a different change (%s at %s)", host.Name, diff.PkgBase, diff.Commit)
	}
	return diff, err
}

// FetchOrRunAURAdvise returns a cached SQLite AI second opinion for (pkgbase, commit) or runs
// read-only `tend advise-aur --json` on hostID with a 150s timeout and caches the result.
func (c *Coordinator) FetchOrRunAURAdvise(ctx context.Context, hostID int64, pkgbase, commit string, forceRefresh bool) (store.AURAICacheEntry, bool, error) {
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		return store.AURAICacheEntry{}, false, err
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		return store.AURAICacheEntry{}, false, fmt.Errorf("invalid AUR commit: %w", err)
	}
	if !forceRefresh {
		if cached, err := c.store.GetAURAICache(ctx, pkgbase, commit); err == nil {
			return cached, true, nil
		}
	}
	if c.dialer == nil {
		return store.AURAICacheEntry{}, false, ErrFleetNotConfigured
	}
	host, err := c.store.GetManagedHost(ctx, hostID)
	if err != nil {
		return store.AURAICacheEntry{}, false, err
	}
	if !host.Enabled || host.RackMode == "blueprint" || !host.AllowRemoteApply {
		return store.AURAICacheEntry{}, false, fmt.Errorf("%w: host %s must be enabled and opted in for remote actions to run AI review", store.ErrConflict, host.Name)
	}
	snap, sErr := c.store.GetManagedHostSnapshot(ctx, host.ID)
	if sErr != nil || snap.TendOSBackend != "pacman" || snap.TendVersion == "" {
		return store.AURAICacheEntry{}, false, fmt.Errorf("%w: host %s is not an Arch Linux host with tend detected", store.ErrConflict, host.Name)
	}
	tendBin := ResolveTendBin(&snap)
	cmd, err := BuildTendAdviseAURCmd(tendBin, pkgbase, commit)
	if err != nil {
		return store.AURAICacheEntry{}, false, err
	}

	select {
	case c.readSem <- struct{}{}:
	case <-ctx.Done():
		return store.AURAICacheEntry{}, false, ctx.Err()
	}
	defer func() { <-c.readSem }()

	hostSem := c.hostSem(host.ID)
	select {
	case hostSem <- struct{}{}:
	case <-ctx.Done():
		return store.AURAICacheEntry{}, false, ctx.Err()
	}
	defer func() { <-hostSem }()

	advCtx, cancel := context.WithTimeout(ctx, DefaultAdviseTimeout)
	defer cancel()
	opts := bpssh.ExecOptions{
		ReadTimeout:    DefaultAdviseTimeout,
		KeepaliveEvery: c.keepaliveEvery,
		KeepaliveStall: c.keepaliveStall,
	}
	res, runErr := c.dialer.Run(advCtx, sshTarget(host), cmd, opts)
	if runErr != nil || res.StdoutTruncated {
		if res.StdoutTruncated {
			return store.AURAICacheEntry{}, false, errors.New("tend advise-aur output exceeded 4 MiB limit")
		}
		return store.AURAICacheEntry{}, false, errors.New(formatTendJSONError(runErr, res))
	}
	rep, err := ParseTendAURAdvise(res.Stdout)
	if err != nil {
		return store.AURAICacheEntry{}, false, err
	}
	entry := store.AURAICacheEntry{
		PkgBase:   pkgbase,
		CommitSHA: commit,
		Command:   rep.Command,
		Advice:    rep.Advice,
	}
	_ = c.store.PutAURAICache(context.Background(), entry)
	if stored, err := c.store.GetAURAICache(context.Background(), pkgbase, commit); err == nil {
		entry = stored
	}
	return entry, false, nil
}

func (c *Coordinator) execTendRun(ctx context.Context, host store.ManagedHost, job store.FleetJob, handle *runningHandle) {
	defer c.clearLiveStage(host.ID, job.ID)

	mode := job.Action
	if mode == "" {
		mode = "full"
	}
	osOnly := mode == "os_only"
	approveClean := job.ForceFlag && host.AllowAutoApproveCleanAUR && !osOnly
	tendBin, tendVersion, chk := c.hostTendContext(ctx, host.ID)
	runOpts := TendRunOptions{
		SchemaVersion:  0,
		TendVersion:    tendVersion,
		RunID:          job.RunID,
		Mode:           mode,
		DotRev:         job.TargetRef,
		ApproveClean:   approveClean,
		ApplySafeArcus: !osOnly,
	}
	if chk != nil {
		runOpts.SchemaVersion = chk.SchemaVersion
		runOpts.Features = chk.Features
		if chk.TendVersion != "" {
			runOpts.TendVersion = chk.TendVersion
		}
	}
	cmd, err := BuildTendRunCmd(tendBin, runOpts)
	if err != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: err.Error(),
		})
		return
	}

	detail := fmt.Sprintf("mode=%s run=%s bin=%s", mode, job.RunID, tendBin)
	if job.TargetRef != "" {
		detail += " dot=" + shortSHA(job.TargetRef)
	}
	if runOpts.ApplySafeArcus && TendVersionSupportsSafeArcus(runOpts.TendVersion) {
		detail += " safe-arcus=true"
	}
	if approveClean {
		detail += " approve-clean=true"
	}
	auditID, auditErr := c.store.RecordAudit(ctx, job.Actor, "fleet_tend_run", "managed_host", host.Name, detail, "running")
	if auditErr != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: "failed to record audit intent before dispatch: " + auditErr.Error(),
		})
		return
	}

	opts := c.mutOpts(handle)
	opts.OnStderrLine = func(line string) {
		if stage, ok := ParseTendStageMarker(line); ok {
			c.setLiveStage(host.ID, job.ID, stage)
		}
	}

	res, runErr := c.dialer.Run(ctx, sshTarget(host), cmd, opts)
	handle.setDetach(nil)

	parsed, parseErr := ParseTendRun(res.Stdout)
	dotAfter := ""
	aurPushedSHA := ""
	if parseErr == nil {
		if parsed.Approvals.PushedSHA != "" && store.ValidateHexSHA(parsed.Approvals.PushedSHA, 40) == nil {
			aurPushedSHA = parsed.Approvals.PushedSHA
		}
		if aurPushedSHA != "" {
			dotAfter = aurPushedSHA
		} else if job.TargetRef != "" {
			for _, st := range parsed.Stages {
				if st.Stage == "dot-pull" && (st.Outcome == "ok" || st.Outcome == "up_to_date") {
					dotAfter = job.TargetRef
					break
				}
			}
		}
	}
	stdoutLog := ""
	if parseErr != nil {
		stdoutLog = CapJobLog(res.Stdout)
	}

	if errors.Is(runErr, bpssh.ErrNotConnected) {
		// Nothing reached the host, so this wasn't an update that failed.
		errText := formatSSHError(runErr, res)
		c.markUnreachable(host, errText, !errors.Is(runErr, bpssh.ErrNoAnswer))
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{Status: "cancelled", ErrorText: errText})
		_ = c.store.UpdateAudit(ctx, auditID, "cancelled", errText)
		return
	}
	if runErr != nil {
		status := "failed"
		if res.StartUncertain {
			status = "outcome_unknown"
		}
		errText := formatSSHError(runErr, res)
		if parseErr == nil {
			errText = summarizeTendRunError(parsed, errText)
		}
		if aurPushedSHA != "" {
			_ = c.store.UpdateManagedHostDotPushedSHA(context.Background(), host.ID, host.ConfigVersion, aurPushedSHA, time.Now().UTC())
		}
		if status != "outcome_unknown" {
			c.refreshSnapshotQuietly(ctx, host)
		}
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:                status,
			DotCommitAfter:        dotAfter,
			AURPushedSHA:          aurPushedSHA,
			PlanJSON:              CapJobLog(res.Stdout),
			StdoutLog:             stdoutLog,
			StderrLog:             CapJobLog(res.Stderr),
			ErrorText:             errText,
			BumpMutationSeq:       true,
			MarkHostNeedsReconcil: status == "outcome_unknown",
		})
		_ = c.store.UpdateAudit(ctx, auditID, status, errText)
		if status == "outcome_unknown" {
			c.scheduleReconcileWatch(host.ID)
		}
		if aurPushedSHA != "" {
			c.refreshPeers(host.ID)
		}
		return
	}

	finalStatus := "succeeded"
	errText := ""
	if parseErr != nil {
		finalStatus = "failed"
		errText = "parse tend run output: " + parseErr.Error()
	} else if parsed.Status == "failed" || parsed.Status == "blocked" || parsed.Status == "interrupted" {
		finalStatus = "failed"
		errText = summarizeTendRunError(parsed, "tend run "+parsed.Status)
	}
	if aurPushedSHA != "" {
		_ = c.store.UpdateManagedHostDotPushedSHA(context.Background(), host.ID, host.ConfigVersion, aurPushedSHA, time.Now().UTC())
	}
	c.refreshSnapshotQuietly(ctx, host)
	c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
		Status:          finalStatus,
		DotCommitAfter:  dotAfter,
		AURPushedSHA:    aurPushedSHA,
		PlanJSON:        CapJobLog(res.Stdout),
		StdoutLog:       stdoutLog,
		StderrLog:       CapJobLog(res.Stderr),
		ErrorText:       errText,
		BumpMutationSeq: true,
	})
	auditState := "ok"
	auditDetail := detail
	if finalStatus != "succeeded" {
		auditState = "failed"
		if errText != "" {
			auditDetail = errText
		}
	}
	_ = c.store.UpdateAudit(ctx, auditID, auditState, auditDetail)
	if aurPushedSHA != "" {
		c.refreshPeers(host.ID)
	}
}

func (c *Coordinator) execTendApproveAUR(ctx context.Context, host store.ManagedHost, job store.FleetJob, handle *runningHandle) {
	pkgbase, commit, err := ParseTargetAUR(job.TargetRef)
	if err != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: err.Error(),
		})
		return
	}
	tendBin, _, _ := c.hostTendContext(ctx, host.ID)
	cmd, err := BuildTendApproveAURCmd(tendBin, pkgbase, commit, job.ForceFlag)
	if err != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: err.Error(),
		})
		return
	}

	detail := fmt.Sprintf("aur %s@%s network=%v", pkgbase, shortSHA(commit), job.ForceFlag)
	auditID, auditErr := c.store.RecordAudit(ctx, job.Actor, "fleet_tend_approve_aur", "managed_host", host.Name, detail, "running")
	if auditErr != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: "failed to record audit intent before dispatch: " + auditErr.Error(),
		})
		return
	}

	res, runErr := c.dialer.Run(ctx, sshTarget(host), cmd, c.mutOpts(handle))
	handle.setDetach(nil)

	parsed, parseErr := ParseTendAURApprove(res.Stdout)
	aurPushedSHA := ""
	if parseErr == nil && parsed.Approvals.PushedSHA != "" && store.ValidateHexSHA(parsed.Approvals.PushedSHA, 40) == nil {
		aurPushedSHA = parsed.Approvals.PushedSHA
	}
	stdoutLog := ""
	if parseErr != nil {
		stdoutLog = CapJobLog(res.Stdout)
	}

	if runErr != nil {
		status := "failed"
		if res.StartUncertain {
			status = "outcome_unknown"
		}
		var errParts []string
		if parseErr == nil {
			if parsed.Error != "" {
				errParts = append(errParts, parsed.Error)
			}
			if parsed.Approvals.Status == "push_failed" || parsed.Approvals.Status == "push_skipped" {
				errParts = append(errParts, "dot-push ("+parsed.Approvals.Status+"): "+parsed.Approvals.Message)
			}
		}
		errText := formatSSHError(runErr, res)
		if len(errParts) > 0 {
			errText = strings.Join(errParts, "; ")
		}
		if aurPushedSHA != "" {
			_ = c.store.UpdateManagedHostDotPushedSHA(context.Background(), host.ID, host.ConfigVersion, aurPushedSHA, time.Now().UTC())
		}
		if status != "outcome_unknown" {
			c.refreshSnapshotQuietly(ctx, host)
		}
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:                status,
			DotCommitAfter:        aurPushedSHA,
			AURPushedSHA:          aurPushedSHA,
			PlanJSON:              CapJobLog(res.Stdout),
			StdoutLog:             stdoutLog,
			StderrLog:             CapJobLog(res.Stderr),
			ErrorText:             errText,
			BumpMutationSeq:       true,
			MarkHostNeedsReconcil: status == "outcome_unknown",
		})
		_ = c.store.UpdateAudit(ctx, auditID, status, errText)
		if aurPushedSHA != "" {
			c.refreshPeers(host.ID)
		}
		return
	}

	var notes []string
	finalStatus := "succeeded"
	if parseErr != nil {
		finalStatus = "failed"
		notes = append(notes, "parse tend approve-aur output: "+parseErr.Error())
	} else {
		if parsed.Approvals.Status == "push_failed" || parsed.Approvals.Status == "push_skipped" {
			notes = append(notes, "dot-push ("+parsed.Approvals.Status+"): "+parsed.Approvals.Message)
		}
	}
	errText := strings.Join(notes, "; ")
	if aurPushedSHA != "" {
		_ = c.store.UpdateManagedHostDotPushedSHA(context.Background(), host.ID, host.ConfigVersion, aurPushedSHA, time.Now().UTC())
	}
	c.refreshSnapshotQuietly(ctx, host)
	c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
		Status:          finalStatus,
		DotCommitAfter:  aurPushedSHA,
		AURPushedSHA:    aurPushedSHA,
		PlanJSON:        CapJobLog(res.Stdout),
		StdoutLog:       stdoutLog,
		StderrLog:       CapJobLog(res.Stderr),
		ErrorText:       errText,
		BumpMutationSeq: true,
	})
	auditState := "ok"
	auditDetail := detail
	if finalStatus != "succeeded" {
		auditState = "failed"
		if errText != "" {
			auditDetail = errText
		}
	}
	_ = c.store.UpdateAudit(ctx, auditID, auditState, auditDetail)
	if aurPushedSHA != "" {
		c.refreshPeers(host.ID)
	}
}

func (c *Coordinator) execTendRestartService(ctx context.Context, host store.ManagedHost, job store.FleetJob, handle *runningHandle) {
	serviceName := strings.TrimSpace(job.TargetRef)
	if serviceName == "" {
		serviceName = "t3code"
	}
	tendBin, _, chk := c.hostTendContext(ctx, host.ID)
	schemaVer := 0
	if chk != nil {
		schemaVer = chk.SchemaVersion
	}
	cmd, err := BuildTendRestartServiceCmd(tendBin, schemaVer, serviceName)
	if err != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: err.Error(),
		})
		return
	}

	auditAction := "fleet_tend_restart_service"
	auditDetail := fmt.Sprintf("service=%s bin=%s", serviceName, tendBin)
	auditID, auditErr := c.store.RecordAudit(ctx, job.Actor, auditAction, "managed_host", host.Name, auditDetail, "running")
	if auditErr != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: "failed to record audit intent before dispatch: " + auditErr.Error(),
		})
		return
	}
	res, runErr := c.dialer.Run(ctx, sshTarget(host), cmd, c.mutOpts(handle))
	handle.setDetach(nil)

	parsed, parseErr := ParseTendRestart(res.Stdout)
	if runErr != nil {
		status := "failed"
		if res.StartUncertain {
			status = "outcome_unknown"
		}
		errText := formatSSHError(runErr, res)
		if parseErr == nil && parsed.Error != "" {
			errText = parsed.Error
		}
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:                status,
			StdoutLog:             CapJobLog(res.Stdout),
			StderrLog:             CapJobLog(res.Stderr),
			ErrorText:             errText,
			BumpMutationSeq:       true,
			MarkHostNeedsReconcil: status == "outcome_unknown",
		})
		_ = c.store.UpdateAudit(ctx, auditID, status, errText)
		return
	}
	if res.StdoutTruncated || parseErr != nil {
		errText := "tend restart output exceeded 4 MiB limit"
		if !res.StdoutTruncated {
			errText = "parse tend restart output: " + parseErr.Error()
		}
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:          "failed",
			StdoutLog:       CapJobLog(res.Stdout),
			StderrLog:       CapJobLog(res.Stderr),
			ErrorText:       errText,
			BumpMutationSeq: true,
		})
		_ = c.store.UpdateAudit(ctx, auditID, "failed", errText)
		return
	}
	if parsed.Status != "completed" || (schemaVer >= 2 && parsed.Service != serviceName) {
		errText := parsed.Error
		if errText == "" {
			if parsed.Status != "completed" {
				errText = "tend restart returned status " + parsed.Status
			} else {
				errText = fmt.Sprintf("tend restart returned unexpected service %q (expected %q)", parsed.Service, serviceName)
			}
		}
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:          "failed",
			StdoutLog:       CapJobLog(res.Stdout),
			StderrLog:       CapJobLog(res.Stderr),
			ErrorText:       errText,
			BumpMutationSeq: true,
		})
		_ = c.store.UpdateAudit(ctx, auditID, "failed", errText)
		return
	}
	c.refreshSnapshotQuietly(ctx, host)
	c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
		Status:          "succeeded",
		StdoutLog:       CapJobLog(res.Stdout),
		StderrLog:       CapJobLog(res.Stderr),
		BumpMutationSeq: true,
	})
	okMsg := "restarted " + serviceName
	if parsed.Message != "" {
		okMsg = parsed.Message
	}
	_ = c.store.UpdateAudit(ctx, auditID, "ok", okMsg)
}

// formatTendJSONError extracts a structured {"error":"..."} message emitted on
// stdout by `tend --json` subcommands before falling back to stderr/exit text.
func formatTendJSONError(runErr error, res bpssh.ExecResult) string {
	var payload struct {
		Error string `json:"error"`
	}
	if strings.TrimSpace(res.Stdout) != "" && json.Unmarshal([]byte(res.Stdout), &payload) == nil {
		if msg := capRunes(StripControlChars(strings.TrimSpace(payload.Error)), 300); msg != "" {
			return msg
		}
	}
	return formatSSHError(runErr, res)
}

func summarizeTendRunError(rep TendRunReport, fallback string) string {
	var parts []string
	if e := StripControlChars(strings.TrimSpace(rep.Error)); e != "" {
		parts = append(parts, capRunes(e, 240))
	}
	for _, st := range rep.Stages {
		if st.Outcome == "failed" || st.Outcome == "blocked" {
			parts = append(parts, fmt.Sprintf("%s (%s): %s", st.Stage, st.Outcome, st.Summary))
		}
	}
	if len(parts) > 0 {
		return strings.Join(parts, "; ")
	}
	return fallback
}
