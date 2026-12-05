package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

func (c *Coordinator) runInlineTendCheck(ctx context.Context, host store.ManagedHost, probeSudo bool) {
	unknownJob, uErr := c.store.FindLatestUnknownTendRun(ctx, host.ID)
	runID := ""
	if uErr == nil {
		runID = unknownJob.RunID
	}

	probeOrder := TendProbeOrder()
	var chosenBin string
	var res bpssh.ExecResult
	var runErr error
	allNotInstalled := true

	for _, candidate := range probeOrder {
		cmd, err := BuildTendCheckCmd(candidate, probeSudo && host.AllowRemoteApply, runID)
		if err != nil {
			return
		}
		res, runErr = c.dialer.Run(ctx, sshTarget(host), cmd, c.readOpts())
		if runErr == nil && !res.StdoutTruncated {
			chosenBin = candidate
			allNotInstalled = false
			break
		}
		if ctx.Err() != nil {
			return
		}
		if !isTendNotInstalledErrFor(candidate, res, runErr) {
			allNotInstalled = false
			break
		}
	}

	if chosenBin == "" {
		if ctx.Err() == nil && allNotInstalled {
			_ = c.store.UpdateManagedHostTendSnapshot(context.Background(), host.ID, host.ConfigVersion, store.TendSnapshotUpdate{})
		} else {
			// Fail closed: mark tend_lock_held=1 (unknown) on hosts known to have tend
			// so ClearHostReconcile cannot clear reconcile using a stale unlocked flag.
			_ = c.store.MarkManagedHostTendLockUnknown(context.Background(), host.ID, host.ConfigVersion)
		}
		return
	}

	chk, parseErr := ParseTendCheck(res.Stdout)
	if parseErr != nil {
		_ = c.store.MarkManagedHostTendLockUnknown(context.Background(), host.ID, host.ConfigVersion)
		return
	}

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

	t3Pending := chk.Advisories.T3RestartPending
	for _, svc := range chk.Advisories.ServicesPending {
		if svc.Name == "t3code" {
			t3Pending = true
			break
		}
	}

	upd := store.TendSnapshotUpdate{
		Version:          chk.TendVersion,
		TendBin:          chosenBin,
		OSBackend:        chk.OSBackend,
		Proxmox:          chk.Proxmox,
		PackagesCount:    chk.PackagesCount,
		PackagesMajor:    chk.PackagesMajor,
		AURCount:         aurTotal,
		AURFlagged:       aurFlagged,
		RebootRequired:   chk.Advisories.RebootRequired,
		T3RestartPending: t3Pending,
		ServicesPending:  len(chk.Advisories.ServicesPending),
		LockHeld:         chk.LockHeld,
		TendJSON:         res.Stdout,
	}
	if chk.SudoReady != nil {
		upd.SudoProbed = true
		upd.SudoReady = *chk.SudoReady
	}
	_ = c.store.UpdateManagedHostTendSnapshot(context.Background(), host.ID, host.ConfigVersion, upd)

	// Reconcile an outcome_unknown tend_run job only when tend reports
	// lock_held=false AND a supported-schema RunState with a recognized
	// terminal status.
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
			_ = c.store.ReconcileTendRunJob(context.Background(), unknownJob.ID, host.ID, recStatus, recErr, string(rawState))
		}
	}
}

// EnqueueTendRun schedules an unattended `tend run --non-interactive --json` job pinned to dotRev
// and optionally bound to a single-use claimed plain-apply previewJobID.
func (c *Coordinator) EnqueueTendRun(
	ctx context.Context,
	hostID int64,
	actor, sessionTokenHash, batchID, dotRev string,
	skipPackages bool,
	previewJobID int64,
) (store.FleetJob, error) {
	if c.dialer == nil {
		return store.FleetJob{}, ErrFleetNotConfigured
	}
	if !c.cfg.FleetMutationTransportAllowed() {
		return store.FleetJob{}, ErrInsecureTransport
	}
	if c.isHostBlocked(hostID) {
		return store.FleetJob{}, fmt.Errorf("%w: host mutations are blocked after a database finalization failure; restart backplane to reconcile", store.ErrConflict)
	}
	if err := c.reserveSlot(); err != nil {
		return store.FleetJob{}, err
	}
	runID := NewTendRunID()
	job, err := c.store.CreateTendRunJob(ctx, hostID, actor, sessionTokenHash, batchID, runID, dotRev, skipPackages, previewJobID,
		func(host store.ManagedHost, snap store.ManagedHostSnapshot, preview store.FleetJob) error {
			p, err := ParseArcusPreview(preview.PlanJSON)
			if err != nil {
				return fmt.Errorf("%w: invalid stored preview plan: %v", store.ErrConflict, err)
			}
			if p.PlanHash != preview.ResultPlanHash {
				return fmt.Errorf("%w: preview plan hash mismatch", store.ErrConflict)
			}
			if !p.Dot.Tracked || p.Dot.Dirty || p.Dot.Commit != dotRev {
				return fmt.Errorf("%w: preview dot commit does not match pinned revision %s", store.ErrConflict, shortSHA(dotRev))
			}
			if p.RequiresInteractive {
				return fmt.Errorf("%w: preview requires interactive execution; cannot bind --plan-hash", store.ErrConflict)
			}
			return nil
		})
	if err != nil {
		c.releaseSlot()
		return store.FleetJob{}, err
	}
	c.spawn(job)
	return job, nil
}

// EnqueueAURApprove schedules an audited `tend approve-aur` mutation job for (pkgbase, commit).
func (c *Coordinator) EnqueueAURApprove(
	ctx context.Context,
	hostID int64,
	actor, sessionTokenHash, pkgbase, commit string,
	network, install bool,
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
	action := "approve"
	if install {
		action = "install"
	}
	job, err := c.store.CreateTendActionJob(ctx, hostID, "tend_approve_aur", actor, sessionTokenHash, action, pkgbase+"@"+commit, network)
	if err != nil {
		c.releaseSlot()
		return store.FleetJob{}, err
	}
	c.spawn(job)
	return job, nil
}

// EnqueueRestartService schedules an audited `tend restart --json -- <service>`
// (or legacy `tend restart-t3 --json` on Schema v1 hosts) mutation job.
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

// EnqueueRestartT3 is a backward-compatible wrapper for restarting t3code.
func (c *Coordinator) EnqueueRestartT3(ctx context.Context, hostID int64, actor, sessionTokenHash string) (store.FleetJob, error) {
	return c.EnqueueRestartService(ctx, hostID, actor, sessionTokenHash, "t3code")
}

func (c *Coordinator) hostTendContext(ctx context.Context, hostID int64) (tendBin string, chk *TendCheckReport) {
	snap, err := c.store.GetManagedHostSnapshot(ctx, hostID)
	if err != nil {
		return TendBinaryPackage, nil
	}
	tendBin = ResolveTendBin(&snap)
	if snap.TendJSON != "" && snap.TendJSON != "{}" {
		if parsed, pErr := ParseTendCheck(snap.TendJSON); pErr == nil {
			chk = &parsed
		}
	}
	return tendBin, chk
}

// FetchAURDiff executes read-only `tend diff-aur --json` over SSH on hostID (serialized
// with the host lock and read semaphore).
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
	tendBin, _ := c.hostTendContext(ctx, host.ID)
	cmd, err := BuildTendDiffAURCmd(tendBin, pkgbase, commit)
	if err != nil {
		return TendAURDiffReport{}, err
	}

	hostSem := c.hostSem(host.ID)
	select {
	case hostSem <- struct{}{}:
	case <-ctx.Done():
		return TendAURDiffReport{}, ctx.Err()
	}
	defer func() { <-hostSem }()

	select {
	case c.readSem <- struct{}{}:
	case <-ctx.Done():
		return TendAURDiffReport{}, ctx.Err()
	}
	defer func() { <-c.readSem }()

	res, runErr := c.dialer.Run(ctx, sshTarget(host), cmd, c.readOpts())
	if runErr != nil || res.StdoutTruncated {
		if res.StdoutTruncated {
			return TendAURDiffReport{}, errors.New("tend diff-aur output exceeded 4 MiB limit")
		}
		return TendAURDiffReport{}, errors.New(formatTendJSONError(runErr, res))
	}
	return ParseTendAURDiff(res.Stdout)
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

	hostSem := c.hostSem(host.ID)
	select {
	case hostSem <- struct{}{}:
	case <-ctx.Done():
		return store.AURAICacheEntry{}, false, ctx.Err()
	}
	defer func() { <-hostSem }()

	select {
	case c.readSem <- struct{}{}:
	case <-ctx.Done():
		return store.AURAICacheEntry{}, false, ctx.Err()
	}
	defer func() { <-c.readSem }()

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
	skipPackages := job.Action == "no_packages"
	approveClean := job.ForceFlag && host.AllowAutoApproveCleanAUR && !skipPackages
	tendBin, chk := c.hostTendContext(ctx, host.ID)
	runOpts := TendRunOptions{
		SchemaVersion: 1,
		RunID:         job.RunID,
		DotRev:        job.TargetRef,
		PlanHash:      job.ExpectedPlanHash,
		ApproveClean:  approveClean,
		SkipPackages:  skipPackages,
	}
	if chk != nil {
		runOpts.SchemaVersion = chk.SchemaVersion
		runOpts.Features = chk.Features
	}
	cmd, err := BuildTendRunCmd(tendBin, runOpts)
	if err != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: err.Error(),
		})
		return
	}

	detail := fmt.Sprintf("mode=%s run=%s bin=%s", job.Action, job.RunID, tendBin)
	if job.TargetRef != "" {
		detail += " dot=" + shortSHA(job.TargetRef)
	}
	if job.ExpectedPlanHash != "" {
		detail += " plan=" + shortSHA(job.ExpectedPlanHash)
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

	res, runErr := c.dialer.Run(ctx, sshTarget(host), cmd, c.mutOpts(handle))
	handle.setDetach(nil)

	parsed, parseErr := ParseTendRun(res.Stdout)
	if runErr != nil {
		status := "failed"
		if res.StartUncertain {
			status = "outcome_unknown"
		}
		errText := formatSSHError(runErr, res)
		if parseErr == nil {
			errText = summarizeTendRunError(parsed, errText)
		}
		if status != "outcome_unknown" {
			c.refreshSnapshotQuietly(ctx, host)
		}
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:                status,
			PlanJSON:              CapJobLog(res.Stdout),
			StdoutLog:             CapJobLog(res.Stdout),
			StderrLog:             CapJobLog(res.Stderr),
			ErrorText:             errText,
			BumpMutationSeq:       true,
			MarkHostNeedsReconcil: status == "outcome_unknown",
		})
		_ = c.store.UpdateAudit(ctx, auditID, status, errText)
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
	c.refreshSnapshotQuietly(ctx, host)
	c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
		Status:          finalStatus,
		ResultPlanHash:  job.ExpectedPlanHash,
		DotCommitAfter:  job.TargetRef,
		PlanJSON:        CapJobLog(res.Stdout),
		StdoutLog:       CapJobLog(res.Stdout),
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
	install := job.Action == "install"
	tendBin, _ := c.hostTendContext(ctx, host.ID)
	cmd, err := BuildTendApproveAURCmd(tendBin, pkgbase, commit, job.ForceFlag, install)
	if err != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: err.Error(),
		})
		return
	}

	detail := fmt.Sprintf("aur %s@%s install=%v network=%v", pkgbase, shortSHA(commit), install, job.ForceFlag)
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
			if parsed.InstallError != "" {
				errParts = append(errParts, "install: "+parsed.InstallError)
			}
			if parsed.Approvals.Status == "push_failed" || parsed.Approvals.Status == "push_skipped" {
				errParts = append(errParts, "dot-push ("+parsed.Approvals.Status+"): "+parsed.Approvals.Message)
			}
		}
		errText := formatSSHError(runErr, res)
		if len(errParts) > 0 {
			errText = strings.Join(errParts, "; ")
		}
		if status != "outcome_unknown" {
			c.refreshSnapshotQuietly(ctx, host)
		}
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:                status,
			PlanJSON:              CapJobLog(res.Stdout),
			StdoutLog:             CapJobLog(res.Stdout),
			StderrLog:             CapJobLog(res.Stderr),
			ErrorText:             errText,
			BumpMutationSeq:       true,
			MarkHostNeedsReconcil: status == "outcome_unknown",
		})
		_ = c.store.UpdateAudit(ctx, auditID, status, errText)
		return
	}

	var notes []string
	finalStatus := "succeeded"
	if parseErr != nil {
		finalStatus = "failed"
		notes = append(notes, "parse tend approve-aur output: "+parseErr.Error())
	} else {
		if parsed.InstallError != "" {
			notes = append(notes, "install: "+parsed.InstallError)
		}
		if parsed.Approvals.Status == "push_failed" || parsed.Approvals.Status == "push_skipped" {
			notes = append(notes, "dot-push ("+parsed.Approvals.Status+"): "+parsed.Approvals.Message)
		}
	}
	errText := strings.Join(notes, "; ")
	c.refreshSnapshotQuietly(ctx, host)
	c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
		Status:          finalStatus,
		PlanJSON:        CapJobLog(res.Stdout),
		StdoutLog:       CapJobLog(res.Stdout),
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
}

func (c *Coordinator) execTendRestartService(ctx context.Context, host store.ManagedHost, job store.FleetJob, handle *runningHandle) {
	serviceName := strings.TrimSpace(job.TargetRef)
	if serviceName == "" {
		serviceName = "t3code"
	}
	tendBin, chk := c.hostTendContext(ctx, host.ID)
	schemaVer := 1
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
