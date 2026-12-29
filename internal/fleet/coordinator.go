package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/events"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

const (
	// MaxQueueDepth caps total in-flight (queued + running) fleet jobs admitted concurrently.
	MaxQueueDepth = 64
	// DefaultReadTimeout bounds SSH execution time for read-only status/fetch/preview jobs.
	DefaultReadTimeout = 60 * time.Second
	// fleetMutConcurrency is the fixed v1 parallel mutation cap across distinct hosts.
	fleetMutConcurrency = 4
)

var (
	// ErrFleetNotConfigured is returned when Backplane has no SSH key.
	ErrFleetNotConfigured = errors.New("fleet SSH is not configured (set BACKPLANE_SSH_KEY_PATH)")
	// ErrQueueFull is returned synchronously when the bounded in-memory queue is full.
	ErrQueueFull = errors.New("fleet job queue is full")
	// ErrShuttingDown is returned when the server is draining and no longer admitting jobs.
	ErrShuttingDown = errors.New("fleet coordinator is shutting down")
	// ErrInsecureTransport is returned when remote mutations are attempted without BACKPLANE_SECURE_COOKIES or dev override.
	ErrInsecureTransport = errors.New("remote fleet mutations require BACKPLANE_SECURE_COOKIES=true behind HTTPS (or explicit BACKPLANE_INSECURE_LOCAL_FLEET=true for local development)")
)

type runningHandle struct {
	isMutation bool
	cancelRead context.CancelFunc
	mu         sync.Mutex
	detach     func()
}

func (h *runningHandle) setDetach(fn func()) {
	h.mu.Lock()
	h.detach = fn
	h.mu.Unlock()
}

func (h *runningHandle) triggerDetach() bool {
	h.mu.Lock()
	fn := h.detach
	h.mu.Unlock()
	if fn == nil {
		return false
	}
	fn()
	return true
}

// Coordinator bounds concurrency, enforces per-host exclusivity and single-mutation serialization,
// re-checks security preconditions before execution, and drains in-flight mutations on shutdown.
type Coordinator struct {
	cfg    config.Config
	store  *store.Store
	dialer bpssh.Dialer
	broker *events.Broker
	logger *slog.Logger

	readTimeout      time.Duration
	keepaliveEvery   time.Duration
	keepaliveStall   time.Duration
	reconcileBackoff []time.Duration

	readSem chan struct{}
	mutSem  chan struct{}

	mu                sync.Mutex
	admitMu           sync.RWMutex
	batchMu           sync.Mutex // held while updates are being queued
	admitStopped      bool
	inFlight          int
	shuttingDown      bool
	hostSems          map[int64]chan struct{}
	hostBlocked       map[int64]bool
	running           map[int64]*runningHandle
	liveStages        map[int64]LiveStageProgress
	runEnded          chan struct{} // a batch of updates or a restart is done, so what follows happens at once
	reconcileWatching map[int64]bool
	wakeRetryAt       map[int64]time.Time // when a host whose last wake check failed may be tried again
	docker            map[int64]dockerHost
	following         map[int64]bool // the jobs of restarts that something waits for
	restart           restartTimes

	answers func(ctx context.Context, h store.ManagedHost) bool // whether the SSH port accepts a connection

	bgCtx         context.Context
	bgCancel      context.CancelFunc
	wg            sync.WaitGroup
	onBeforeStart func()      // optional test hook fired right before StartMutationJob/StartReadJob
	onStartErr    func(error) // optional test hook fired when StartMutationJob/StartReadJob returns an error
}

// NewCoordinator initializes a lightweight fleet job coordinator.
// A nil dialer is permitted and leaves Fleet SSH safely inert until configured.
func NewCoordinator(cfg config.Config, st *store.Store, dialer bpssh.Dialer, broker *events.Broker, logger *slog.Logger) *Coordinator {
	readConc := cfg.FleetReadConcurrency
	if readConc < 1 {
		readConc = 4
	}
	if logger == nil {
		logger = slog.Default()
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Coordinator{
		cfg:               cfg,
		store:             st,
		dialer:            dialer,
		broker:            broker,
		logger:            logger,
		readTimeout:       DefaultReadTimeout,
		reconcileBackoff:  []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 120 * time.Second},
		readSem:           make(chan struct{}, readConc),
		mutSem:            make(chan struct{}, fleetMutConcurrency),
		hostSems:          make(map[int64]chan struct{}),
		hostBlocked:       make(map[int64]bool),
		running:           make(map[int64]*runningHandle),
		liveStages:        make(map[int64]LiveStageProgress),
		runEnded:          make(chan struct{}, 1),
		reconcileWatching: make(map[int64]bool),
		wakeRetryAt:       make(map[int64]time.Time),
		docker:            make(map[int64]dockerHost),
		following:         make(map[int64]bool),
		restart:           defaultRestartTimes,
		answers:           answersTCP,
		bgCtx:             bgCtx,
		bgCancel:          bgCancel,
	}
}

// Configured reports whether an SSH dialer is attached.
func (c *Coordinator) Configured() bool {
	return c.dialer != nil
}

// RecoverOrphans marks any stale running/queued fleet jobs left over from a prior crash
// and schedules bounded background reconciliation for hosts with outcome_unknown tend runs.
func (c *Coordinator) RecoverOrphans(ctx context.Context) error {
	unknown, cancelled, err := c.store.RecoverOrphanedFleetJobs(ctx, c.dialer != nil)
	if err != nil {
		return err
	}
	if unknown > 0 || cancelled > 0 {
		c.logger.Warn("recovered orphaned fleet jobs on startup", "outcome_unknown", unknown, "cancelled", cancelled)
	}
	if c.dialer != nil {
		if hosts, err := c.store.ListManagedHosts(ctx); err == nil {
			for _, h := range hosts {
				if !h.Enabled || !h.NeedsReconcile || h.RackMode == "blueprint" {
					continue
				}
				if _, uErr := c.store.FindLatestUnknownTendRun(ctx, h.ID); uErr == nil {
					c.scheduleReconcileWatch(h.ID)
				}
			}
		}
	}
	return nil
}

// Start runs the minute-by-minute schedule (see tick) and periodic job pruning.
func (c *Coordinator) Start(ctx context.Context) {
	pruneTicker := time.NewTicker(6 * time.Hour)
	defer pruneTicker.Stop()
	minute := time.NewTicker(time.Minute)
	defer minute.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.bgCtx.Done():
			return
		case <-pruneTicker.C:
			if n, err := c.store.PruneFleetJobs(ctx, c.cfg.HistoryRetention, 500); err != nil {
				c.logger.Warn("prune fleet jobs", "err", err)
			} else if n > 0 {
				c.logger.Debug("pruned old fleet jobs", "count", n)
			}
		case now := <-minute.C:
			c.tick(ctx, now)
		case <-c.runEnded:
			c.tick(ctx, time.Now())
		}
	}
}

// StopAdmission stops admitting new fleet jobs and cancels queued jobs and in-flight reads immediately.
// Call before httpSrv.Shutdown so queued mutations cannot start during HTTP drain.
func (c *Coordinator) StopAdmission() {
	c.mu.Lock()
	c.shuttingDown = true
	c.mu.Unlock()
	c.bgCancel()
	c.admitMu.Lock()
	c.admitStopped = true
	c.admitMu.Unlock()
}

// Shutdown stops admitting new jobs, cancels queued jobs and in-flight reads,
// and waits for any already-running mutations to finish draining.
func (c *Coordinator) Shutdown() {
	c.StopAdmission()
	c.wg.Wait()
}

func (c *Coordinator) reserveSlot() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shuttingDown {
		return ErrShuttingDown
	}
	if c.inFlight >= MaxQueueDepth {
		return ErrQueueFull
	}
	c.inFlight++
	// Register with wg while holding c.mu and !c.shuttingDown so Shutdown() can never miss an admitted job.
	c.wg.Add(1)
	return nil
}

func (c *Coordinator) releaseSlot() {
	c.mu.Lock()
	if c.inFlight > 0 {
		c.inFlight--
	}
	c.mu.Unlock()
	c.wg.Done()
}

func (c *Coordinator) isHostBlocked(hostID int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hostBlocked[hostID]
}

func (c *Coordinator) blockHostMutations(hostID int64) {
	c.mu.Lock()
	c.hostBlocked[hostID] = true
	c.mu.Unlock()
}

func (c *Coordinator) hostSem(hostID int64) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	sem, ok := c.hostSems[hostID]
	if !ok {
		sem = make(chan struct{}, 1)
		c.hostSems[hostID] = sem
	}
	return sem
}

func (c *Coordinator) isHostBusy(hostID int64) bool {
	return len(c.hostSem(hostID)) > 0
}

// acquire takes these locks one after the other and returns how to give them back. What only reads takes the
// one of its host first and then a slot, or a few reads that wait for one busy host would stop those of all
// others. A mutation takes a slot first, so that a host whose turn hasn't come can still be read.
func acquire(ctx context.Context, sems ...chan struct{}) (release func(), err error) {
	held := 0
	release = func() {
		for _, sem := range sems[:held] {
			<-sem
		}
	}
	for _, sem := range sems {
		select {
		case sem <- struct{}{}:
			held++
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		}
	}
	return release, nil
}

// pingSchedule has the schedule look at the fleet now instead of in the next minute.
func (c *Coordinator) pingSchedule() {
	select {
	case c.runEnded <- struct{}{}:
	default:
	}
}

func (c *Coordinator) publishFleet(detail string) {
	if c.broker != nil {
		c.broker.Publish("fleet", detail)
	}
}

// LiveStageForHost returns a copy of the current live stage progress for hostID, or nil if none.
func (c *Coordinator) LiveStageForHost(hostID int64) *LiveStageProgress {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.liveStages[hostID]
	if !ok {
		return nil
	}
	cp := p
	cp.Stages = append([]string(nil), p.Stages...)
	return &cp
}

// LiveStages returns a snapshot of all hosts with active stage progress.
func (c *Coordinator) LiveStages() map[int64]LiveStageProgress {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[int64]LiveStageProgress, len(c.liveStages))
	for k, p := range c.liveStages {
		cp := p
		cp.Stages = append([]string(nil), p.Stages...)
		out[k] = cp
	}
	return out
}

func (c *Coordinator) setLiveStage(hostID, jobID int64, stage string) {
	c.mu.Lock()
	cur := c.liveStages[hostID]
	if cur.JobID != jobID {
		cur = LiveStageProgress{JobID: jobID, HostID: hostID}
	}
	cur.Stage = stage
	cur.UpdatedAt = time.Now().UTC()
	seen := false
	for _, s := range cur.Stages {
		if s == stage {
			seen = true
			break
		}
	}
	if !seen {
		cur.Stages = append(cur.Stages, stage)
	}
	c.liveStages[hostID] = cur
	c.mu.Unlock()
	c.publishFleet(fmt.Sprintf("host:%d:job:%d:stage:%s", hostID, jobID, stage))
}

func (c *Coordinator) clearLiveStage(hostID, jobID int64) {
	c.mu.Lock()
	if cur, ok := c.liveStages[hostID]; ok && (jobID == 0 || cur.JobID == jobID) {
		delete(c.liveStages, hostID)
	}
	c.mu.Unlock()
}

func (c *Coordinator) scheduleReconcileWatch(hostID int64) {
	if c.dialer == nil || len(c.reconcileBackoff) == 0 {
		return
	}
	c.mu.Lock()
	if c.shuttingDown || c.reconcileWatching[hostID] {
		c.mu.Unlock()
		return
	}
	c.reconcileWatching[hostID] = true
	delays := append([]time.Duration(nil), c.reconcileBackoff...)
	c.mu.Unlock()

	go func() {
		defer func() {
			c.mu.Lock()
			delete(c.reconcileWatching, hostID)
			c.mu.Unlock()
		}()
		for _, d := range delays {
			timer := time.NewTimer(d)
			select {
			case <-c.bgCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			host, err := c.store.GetManagedHost(c.bgCtx, hostID)
			if err != nil || !host.Enabled || !host.NeedsReconcile || host.RackMode == "blueprint" {
				return
			}
			if _, err := c.store.FindLatestUnknownTendRun(c.bgCtx, hostID); err != nil {
				return
			}
			if !c.isHostBusy(hostID) {
				if _, err := c.EnqueueRefresh(c.bgCtx, hostID, store.ActorReconciler, false); err != nil {
					if errors.Is(err, ErrShuttingDown) {
						return
					}
				}
			}
		}
	}()
}

// EnqueueRefresh schedules a full read-only check of a host: `arcus status`, a `git fetch` when it
// has a tracked dot repository, and `tend check`. probeSudo also tests the sudo rules of hosts that
// allow remote apply, which only checks someone asked for do, and one that finds arcus in another place.
func (c *Coordinator) EnqueueRefresh(ctx context.Context, hostID int64, actor string, probeSudo bool) (store.FleetJob, error) {
	if c.dialer == nil {
		return store.FleetJob{}, ErrFleetNotConfigured
	}
	host, err := c.store.GetManagedHost(ctx, hostID)
	if err != nil {
		return store.FleetJob{}, err
	}
	if !host.Enabled {
		return store.FleetJob{}, fmt.Errorf("%w: host %s is disabled", store.ErrConflict, host.Name)
	}
	if host.RackMode == "blueprint" {
		return store.FleetJob{}, fmt.Errorf("%w: host %s is linked to a Blueprint rack", store.ErrConflict, host.Name)
	}
	targetRef := ""
	if probeSudo && host.AllowRemoteApply {
		targetRef = "probe-sudo"
	}
	active, err := c.store.ListActiveFleetJobs(ctx)
	if err != nil {
		return store.FleetJob{}, err
	}
	for _, j := range active { // one that still waits sees everything a new one would
		if j.HostID == host.ID && j.Kind == "status" && j.Status == "queued" && (j.TargetRef == targetRef || targetRef == "") {
			return j, nil
		}
	}
	if err := c.reserveSlot(); err != nil {
		return store.FleetJob{}, err
	}
	job, err := c.store.CreateFleetJob(ctx, store.FleetJob{
		HostID:            host.ID,
		Kind:              "status",
		Actor:             actor,
		Status:            "queued",
		TargetRef:         targetRef,
		HostConfigVersion: host.ConfigVersion,
		HostMutationSeq:   host.MutationSeq,
	})
	if err != nil {
		c.releaseSlot()
		return store.FleetJob{}, err
	}
	c.spawn(job)
	return job, nil
}

// EnqueuePreview schedules a read-only `arcus apply|on|off|rollback -n -json` preview.
func (c *Coordinator) EnqueuePreview(ctx context.Context, hostID int64, actor, action, target string) (store.FleetJob, error) {
	if c.dialer == nil {
		return store.FleetJob{}, ErrFleetNotConfigured
	}
	if err := ValidateActionTarget(action, target); err != nil {
		return store.FleetJob{}, err
	}
	host, err := c.store.GetManagedHost(ctx, hostID)
	if err != nil {
		return store.FleetJob{}, err
	}
	if !host.Enabled {
		return store.FleetJob{}, fmt.Errorf("%w: host %s is disabled", store.ErrConflict, host.Name)
	}
	if host.RackMode == "blueprint" {
		return store.FleetJob{}, fmt.Errorf("%w: host %s is linked to a Blueprint rack", store.ErrConflict, host.Name)
	}
	if err := c.reserveSlot(); err != nil {
		return store.FleetJob{}, err
	}
	job, err := c.store.CreateFleetJob(ctx, store.FleetJob{
		HostID:            host.ID,
		Kind:              "preview",
		Actor:             actor,
		Status:            "queued",
		Action:            action,
		TargetRef:         target,
		HostConfigVersion: host.ConfigVersion,
		HostMutationSeq:   host.MutationSeq,
	})
	if err != nil {
		c.releaseSlot()
		return store.FleetJob{}, err
	}
	c.spawn(job)
	return job, nil
}

// EnqueueMergePlan atomically verifies all shared mutation preconditions and that pinnedSHA matches
// this host's latest succeeded fetch, then schedules `git merge --ff-only <pinnedSHA>` + `arcus apply -n -json`.
func (c *Coordinator) EnqueueMergePlan(ctx context.Context, hostID int64, actor, sessionTokenHash, pinnedSHA string) (store.FleetJob, error) {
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
	job, err := c.store.CreateMergePlanJob(ctx, hostID, actor, sessionTokenHash, pinnedSHA)
	if err != nil {
		c.releaseSlot()
		return store.FleetJob{}, err
	}
	c.spawn(job)
	return job, nil
}

// EnqueueApplyPreview atomically claims a reviewed preview/merge_plan job row and schedules its
// non-interactive `-plan-hash`-bound execution.
func (c *Coordinator) EnqueueApplyPreview(ctx context.Context, previewJobID int64, actor, sessionTokenHash string) (store.FleetJob, error) {
	if c.dialer == nil {
		return store.FleetJob{}, ErrFleetNotConfigured
	}
	if !c.cfg.FleetMutationTransportAllowed() {
		return store.FleetJob{}, ErrInsecureTransport
	}
	if err := c.reserveSlot(); err != nil {
		return store.FleetJob{}, err
	}
	job, err := c.store.ClaimPreviewForApply(ctx, previewJobID, actor, sessionTokenHash, func(host store.ManagedHost, snap store.ManagedHostSnapshot, preview store.FleetJob) error {
		if c.isHostBlocked(host.ID) {
			return fmt.Errorf("%w: host mutations are blocked after a database finalization failure; restart backplane to reconcile", store.ErrConflict)
		}
		return validatePreviewForRemoteApply(host, snap, preview)
	})
	if err != nil {
		c.releaseSlot()
		return store.FleetJob{}, err
	}
	c.spawn(job)
	return job, nil
}

func validatePreviewForRemoteApply(host store.ManagedHost, _ store.ManagedHostSnapshot, preview store.FleetJob) error {
	p, err := ParseArcusPreview(preview.PlanJSON)
	if err != nil {
		return fmt.Errorf("%w: invalid stored preview plan: %v", store.ErrConflict, err)
	}
	if p.PlanHash != preview.ResultPlanHash {
		return fmt.Errorf("%w: preview plan hash mismatch", store.ErrConflict)
	}
	if !p.Dot.Tracked || p.Dot.Dirty {
		return fmt.Errorf("%w: host %s dot repository must be tracked and clean to apply remotely", store.ErrConflict, host.Name)
	}
	if p.RequiresInteractive {
		return fmt.Errorf("%w: preview requires interactive execution (%s); run locally over ssh -t", store.ErrConflict, strings.Join(p.InteractiveReasons, "; "))
	}
	action := preview.Action
	targetRef := preview.TargetRef
	if preview.Kind == "merge_plan" {
		action = "apply"
		targetRef = ""
	} else if action == "" {
		action = "apply"
	}
	if _, err := BuildApplyArgs(action, targetRef, preview.ResultPlanHash); err != nil {
		return fmt.Errorf("%w: %v", store.ErrConflict, err)
	}
	return nil
}

// CancelledBy starts the error of a queued job that someone cancelled. Their name follows.
const CancelledBy = "cancelled by "

// CancelJob cancels a queued job (any kind) or a running read-only job.
// Running mutations cannot be cancelled; use DetachJob if a mutation is stuck.
func (c *Coordinator) CancelJob(ctx context.Context, jobID int64, actor string) error {
	job, err := c.store.GetFleetJob(ctx, jobID)
	if err != nil {
		return err
	}
	if job.Status == "queued" {
		ok, err := c.store.MarkFleetJobCancelled(ctx, jobID, CancelledBy+actor)
		if err != nil {
			return err
		}
		if ok {
			c.publishFleet(fmt.Sprintf("host:%d:job:%d:cancelled", job.HostID, job.ID))
			return nil
		}
		// Raced with queued -> running transition; reload below.
		job, err = c.store.GetFleetJob(ctx, jobID)
		if err != nil {
			return err
		}
	}
	if job.Status != "running" {
		return fmt.Errorf("%w: job %d is already %s", store.ErrConflict, jobID, job.Status)
	}
	if store.IsMutationKind(job.Kind) {
		return fmt.Errorf("%w: running mutations cannot be cancelled; use Detach if stuck", store.ErrConflict)
	}
	c.mu.Lock()
	h := c.running[jobID]
	c.mu.Unlock()
	if h != nil && h.cancelRead != nil {
		h.cancelRead()
		return nil
	}
	return fmt.Errorf("%w: job %d is not actively cancellable", store.ErrConflict, jobID)
}

// DetachJob locally closes the SSH connection of a running mutation without sending SIGKILL.
// The mutation transitions to outcome_unknown and marks its host needs_reconcile = 1.
func (c *Coordinator) DetachJob(ctx context.Context, jobID int64, actor string) error {
	job, err := c.store.GetFleetJob(ctx, jobID)
	if err != nil {
		return err
	}
	if job.Status != "running" || !store.IsMutationKind(job.Kind) {
		return fmt.Errorf("%w: only running mutation jobs can be detached", store.ErrConflict)
	}
	c.mu.Lock()
	h := c.running[jobID]
	c.mu.Unlock()
	if h == nil || !h.triggerDetach() {
		return fmt.Errorf("%w: mutation job %d has no detachable SSH connection", store.ErrConflict, jobID)
	}
	_, _ = c.store.RecordAudit(ctx, actor, "fleet_detach", "fleet_job", fmt.Sprintf("job-%d", jobID), fmt.Sprintf("detached running %s on %s", job.Kind, job.HostName), "ok")
	return nil
}

func (c *Coordinator) spawn(job store.FleetJob) {
	c.publishFleet(fmt.Sprintf("host:%d:job:%d:queued", job.HostID, job.ID))
	go func() {
		defer c.releaseSlot()
		c.runJob(job)
	}()
}

func (c *Coordinator) runJob(job store.FleetJob) {
	isMut := store.IsMutationKind(job.Kind)

	sems := []chan struct{}{c.hostSem(job.HostID), c.readSem}
	if isMut {
		sems = []chan struct{}{c.mutSem, c.hostSem(job.HostID)}
	}
	release, err := acquire(c.bgCtx, sems...)
	if err != nil {
		if changed, err := c.markQueuedTerminalDurable(job.ID, job.HostID, isMut, true, "cancelled during shutdown"); err == nil && changed {
			c.publishFleet(fmt.Sprintf("host:%d:job:%d:cancelled", job.HostID, job.ID))
		}
		return
	}
	defer release()

	// Re-check shutdown admission state AFTER acquiring semaphores (select is pseudo-random when both are ready),
	// holding admitMu.RLock across the queued->running DB transition so StopAdmission waits for any in-flight
	// transition to abort on bgCtx or finish before returning.
	c.admitMu.RLock()
	c.mu.Lock()
	stopped := c.admitStopped || c.shuttingDown || c.bgCtx.Err() != nil
	blocked := isMut && c.hostBlocked[job.HostID]
	c.mu.Unlock()
	if stopped {
		c.admitMu.RUnlock()
		if changed, err := c.markQueuedTerminalDurable(job.ID, job.HostID, isMut, true, "cancelled during shutdown"); err == nil && changed {
			c.publishFleet(fmt.Sprintf("host:%d:job:%d:cancelled", job.HostID, job.ID))
		}
		return
	}
	if blocked {
		c.admitMu.RUnlock()
		if changed, err := c.markQueuedTerminalDurable(
			job.ID, job.HostID, true, false,
			"host mutations are blocked after a previous database finalization failure",
		); err == nil && changed {
			c.publishFleet(fmt.Sprintf("host:%d:job:%d:failed", job.HostID, job.ID))
		}
		return
	}

	// Atomically verify preconditions and transition queued -> running in one BEGIN IMMEDIATE transaction.
	// Preserve jobID/hostID before the call because Start* returns a zero FleetJob on error.
	jobID, hostID := job.ID, job.HostID
	if c.onBeforeStart != nil {
		c.onBeforeStart()
	}
	var startedJob store.FleetJob
	var host store.ManagedHost
	if job.Kind == "tend_run" {
		err = c.planRun(c.bgCtx, job)
	}
	if err != nil {
		// Refused below.
	} else if isMut {
		startedJob, host, err = c.store.StartMutationJob(c.bgCtx, jobID)
	} else {
		startedJob, host, err = c.store.StartReadJob(c.bgCtx, jobID)
	}
	c.admitMu.RUnlock()
	if err != nil {
		if c.onStartErr != nil {
			c.onStartErr(err)
		}
		if errors.Is(err, context.Canceled) || c.bgCtx.Err() != nil {
			changed, cleanupErr := c.markQueuedTerminalDurable(jobID, hostID, isMut, true, "cancelled during shutdown")
			if cleanupErr == nil && changed {
				c.publishFleet(fmt.Sprintf("host:%d:job:%d:cancelled", hostID, jobID))
			} else if cleanupErr == nil {
				if cur, gErr := c.store.GetFleetJob(context.Background(), jobID); gErr == nil && cur.Status != "queued" {
					c.publishFleet(fmt.Sprintf("host:%d:job:%d:%s", hostID, jobID, cur.Status))
				}
			}
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			changed, cleanupErr := c.markQueuedTerminalDurable(jobID, hostID, isMut, false, "failed to start job: "+err.Error())
			if cleanupErr == nil && changed {
				c.publishFleet(fmt.Sprintf("host:%d:job:%d:failed", hostID, jobID))
			} else if cleanupErr == nil {
				if cur, gErr := c.store.GetFleetJob(context.Background(), jobID); gErr == nil && cur.Status != "queued" {
					c.publishFleet(fmt.Sprintf("host:%d:job:%d:%s", hostID, jobID, cur.Status))
				}
			}
		}
		return
	}
	job = startedJob
	c.publishFleet(fmt.Sprintf("host:%d:job:%d:running", job.HostID, job.ID))

	runCtx := c.bgCtx
	var cancelRead context.CancelFunc
	if !isMut {
		runCtx, cancelRead = context.WithCancel(c.bgCtx)
		defer cancelRead()
	}
	handle := &runningHandle{isMutation: isMut, cancelRead: cancelRead}
	c.mu.Lock()
	c.running[job.ID] = handle
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.running, job.ID)
		c.mu.Unlock()
	}()

	switch job.Kind {
	case "status":
		c.execStatus(runCtx, host, job)
	case "preview":
		c.execPreview(runCtx, host, job)
	case "merge_plan":
		c.execMergePlan(context.Background(), host, job, handle)
	case "apply", "on", "off", "rollback":
		c.execApply(context.Background(), host, job, handle)
	case "tend_run":
		c.execTendRun(context.Background(), host, job, handle)
	case store.RestartKind:
		c.execTendReboot(context.Background(), host, job, handle)
	case "tend_approve_aur":
		c.execTendApproveAUR(context.Background(), host, job, handle)
	case "tend_restart_service":
		c.execTendRestartService(context.Background(), host, job, handle)
	default:
		_ = c.store.CompleteFleetJob(context.Background(), job.ID, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: fmt.Sprintf("unknown job kind %q", job.Kind),
		})
	}
	c.publishFleet(fmt.Sprintf("host:%d:job:%d:done", job.HostID, job.ID))
}

// signInCmd does nothing, so that it only shows whether the sign-in works.
const signInCmd = "true"

// SignIn tries whether Backplane can sign in to a machine with the values in host.
func (c *Coordinator) SignIn(ctx context.Context, host store.ManagedHost) error {
	if !c.Configured() {
		return ErrFleetNotConfigured
	}
	res, err := c.dialer.Run(ctx, sshTarget(host), signInCmd, c.readOpts())
	if errors.Is(err, bpssh.ErrHostKeyChanged) {
		return errors.New("another machine answers there")
	}
	if err != nil {
		return errors.New(formatSSHError(err, res))
	}
	return nil
}

func sshTarget(h store.ManagedHost) bpssh.Target {
	return bpssh.Target{Address: h.Address, Port: h.SSHPort, User: h.SSHUser, HostKey: h.HostKey}
}

func (c *Coordinator) readOpts() bpssh.ExecOptions {
	return bpssh.ExecOptions{
		ReadTimeout:    c.readTimeout,
		KeepaliveEvery: c.keepaliveEvery,
		KeepaliveStall: c.keepaliveStall,
	}
}

func (c *Coordinator) mutOpts(h *runningHandle) bpssh.ExecOptions {
	return bpssh.ExecOptions{
		Mutation:       true,
		KeepaliveEvery: c.keepaliveEvery,
		KeepaliveStall: c.keepaliveStall,
		OnDetachReady:  h.setDetach,
	}
}

// runArcus runs arcus on a host and returns the path it was at: lastBin, where the last check found
// it, or the other one when it isn't there. The path is empty when arcus isn't installed.
func (c *Coordinator) runArcus(ctx context.Context, host store.ManagedHost, lastBin, args string, opts bpssh.ExecOptions) (bin string, res bpssh.ExecResult, err error) {
	return c.runAtEither(ctx, host, ArcusProbeOrderFor(lastBin), args, opts)
}

// runTend is the same for a command that starts with the path of tend.
func (c *Coordinator) runTend(ctx context.Context, host store.ManagedHost, cmd string, opts bpssh.ExecOptions) (bin string, res bpssh.ExecResult, err error) {
	lastBin, args, _ := strings.Cut(cmd, " ")
	return c.runAtEither(ctx, host, TendProbeOrderFor(lastBin), args, opts)
}

// runAtEither tries the second path only where the shell finds no program at the first one. Nothing
// has run then, so a change can't happen twice.
func (c *Coordinator) runAtEither(ctx context.Context, host store.ManagedHost, bins [2]string, args string, opts bpssh.ExecOptions) (bin string, res bpssh.ExecResult, err error) {
	for _, bin := range bins {
		res, err = c.dialer.Run(ctx, sshTarget(host), bin+" "+args, opts)
		if !isNotInstalledErr(res, err) {
			return bin, res, err
		}
		if opts.OnDetachReady != nil {
			opts.OnDetachReady(nil) // that connection is closed
		}
	}
	return "", res, err
}

func (c *Coordinator) execStatus(ctx context.Context, host store.ManagedHost, job store.FleetJob) {
	st, res, err := c.check(ctx, host, job.TargetRef == "probe-sudo" && host.AllowRemoteApply)
	comp := store.FleetJobCompletion{
		Status:         "succeeded",
		ResultPlanHash: st.Plan.PlanHash,
		DotCommitAfter: st.Dot.Commit,
		StdoutLog:      CapJobLog(res.Stdout),
		StderrLog:      CapJobLog(res.Stderr),
	}
	switch {
	case ctx.Err() != nil: // also after arcus has answered, because tend hasn't then
		comp.Status, comp.ErrorText = "cancelled", "cancelled"
	case err != nil:
		comp.Status, comp.ErrorText = "failed", formatSSHError(err, res)
		c.markUnreachable(host, comp.ErrorText, !errors.Is(err, bpssh.ErrNoAnswer))
	}
	_ = c.store.CompleteFleetJob(context.Background(), job.ID, comp)
}

// markUnreachable records a failed check. answered tells a host that can't be checked from
// one that is off.
func (c *Coordinator) markUnreachable(host store.ManagedHost, reason string, answered bool) {
	_ = c.store.UpsertManagedHostSnapshot(context.Background(), store.ManagedHostSnapshot{
		HostID:    host.ID,
		CheckedAt: time.Now().UTC(),
		LastError: reason,
		Answered:  answered,
	}, host.ConfigVersion)
}

// check stores what arcus says about a host and, unless another run holds it, adds the state of
// its dotfiles upstream and of tend while the host slot is still held. A failed part is recorded
// on the snapshot without failing the check. The check counts as complete once tend has
// answered: without the dotfiles, packages can still be updated.
//
// A host without arcus is checked with tend alone. There, a tend that doesn't answer fails the
// check, because nothing else shows that the host works. An error stores nothing.
func (c *Coordinator) check(ctx context.Context, host store.ManagedHost, probeSudo bool) (ArcusStatus, bpssh.ExecResult, error) {
	started := time.Now()
	last, _ := c.store.GetManagedHostSnapshot(ctx, host.ID) // empty before the first check
	arcusBin, res, err := c.runArcus(ctx, host, last.ArcusBin, BuildStatusArgs(probeSudo), c.readOpts())
	if host.HostKey == "" && res.HostKey != "" {
		// known_hosts vouched for it. From now on, only this key counts.
		if err := c.store.SaveHostKey(context.Background(), host.ID, host.ConfigVersion, res.HostKey); err != nil {
			c.logger.Warn("save host key", "host", host.Name, "err", err)
		}
		host.HostKey = res.HostKey
	}
	if arcusBin == "" {
		tend, err := c.askTend(ctx, host, probeSudo)
		if err != nil {
			return ArcusStatus{}, tend.res, err
		}
		_ = c.store.UpsertManagedHostSnapshot(context.Background(), snapshotFromStatus(host.ID, "", ArcusStatus{}, ""), host.ConfigVersion)
		if c.storeTend(host, tend) && tend.bin != "" {
			c.markComplete(host, started)
		}
		return ArcusStatus{}, tend.res, nil
	}
	if err == nil && res.StdoutTruncated {
		err = errors.New("arcus status stdout exceeded 4 MiB limit")
	}
	if err != nil {
		return ArcusStatus{}, res, err
	}
	st, err := ParseArcusStatus(res.Stdout)
	if err != nil {
		return ArcusStatus{}, res, err
	}
	if last.SudoProbed && arcusBin != last.ArcusBin && !st.Busy && host.AllowRemoteApply && !probeSudo {
		// Sudo rules name the path of arcus, so what the last test said doesn't count any more.
		return c.check(ctx, host, true)
	}
	_ = c.store.UpsertManagedHostSnapshot(context.Background(), snapshotFromStatus(host.ID, arcusBin, st, res.Stdout), host.ConfigVersion)
	if st.Busy {
		return st, res, nil
	}
	// tend is asked first, because it says how to ask about the dotfiles. Its answer is stored last,
	// because it knows which local changes in them don't get in the way.
	tend, tendErr := c.askTend(ctx, host, probeSudo)
	if st.Dot.Tracked && strings.TrimSpace(st.Dot.RepoRoot) != "" && ctx.Err() == nil {
		c.runInlineDotFetch(ctx, host, st.Dot.RepoRoot, tend)
	}
	if ctx.Err() == nil && c.recordTend(ctx, host, tend, tendErr) && ctx.Err() == nil {
		c.markComplete(host, started)
	}
	return st, res, nil
}

func (c *Coordinator) markComplete(host store.ManagedHost, started time.Time) {
	if err := c.store.MarkHostCheckComplete(context.Background(), host.ID, host.ConfigVersion, started); err != nil {
		c.logger.Warn("record complete check", "host", host.Name, "err", err)
	}
}

func (c *Coordinator) runInlineDotFetch(ctx context.Context, host store.ManagedHost, dotRepoRoot string, tend tendAnswer) {
	parsed, err := c.fetchDot(ctx, host, dotRepoRoot, tend)
	if err != nil {
		if ctx.Err() == nil {
			_ = c.store.UpdateManagedHostDotFetch(context.Background(), host.ID, host.ConfigVersion, "", "", "", false, "", 0, 0, "", err.Error(), time.Now().UTC())
		}
		return
	}
	incomingJSON := ""
	if len(parsed.IncomingLog) > 0 {
		if b, mErr := json.Marshal(parsed.IncomingLog); mErr == nil {
			incomingJSON = string(b)
		}
	}
	_ = c.store.UpdateManagedHostDotFetch(
		context.Background(), host.ID, host.ConfigVersion,
		parsed.Branch, parsed.LocalCommit, parsed.UpstreamCommit,
		parsed.Dirty, strings.Join(parsed.DirtyFiles, "\n"),
		parsed.Behind, parsed.Ahead, incomingJSON, "", time.Now().UTC(),
	)
}

// fetchDot compares the dotfiles of a host with their upstream: with tend where it can, otherwise with
// a script. A machine that lets Backplane's key start nothing but `tend gate` refuses the script.
func (c *Coordinator) fetchDot(ctx context.Context, host store.ManagedHost, dotRepoRoot string, tend tendAnswer) (FetchResult, error) {
	var res bpssh.ExecResult
	var runErr error
	parse := ParseFetchOutput
	if tend.chk.Features.DotFetch {
		cmd, err := BuildTendDotFetchCmd(tend.bin)
		if err != nil {
			return FetchResult{}, err
		}
		parse = ParseTendDotFetch
		res, runErr = c.dialer.Run(ctx, sshTarget(host), cmd, c.readOpts())
	} else {
		script, err := BuildFetchScript(dotRepoRoot)
		if err != nil {
			return FetchResult{}, err
		}
		res, runErr = bpssh.RunShell(ctx, c.dialer, sshTarget(host), script, c.readOpts())
		if runErr != nil && strings.HasPrefix(res.Stderr, "tend gate: ") {
			switch {
			case tend.bin == "":
				return FetchResult{}, errors.New("tend didn't answer, and only it can compare the dotfiles here")
			case tend.chk.ConfigError != "":
				return FetchResult{}, errors.New("tend can't compare the dotfiles here: " + tend.chk.ConfigError)
			}
			return FetchResult{}, errors.New("tend can't compare the dotfiles here: set `dotfiles` in its config.toml")
		}
	}
	switch {
	case res.StdoutTruncated:
		return FetchResult{}, errors.New("fetch output exceeded 4 MiB limit")
	case runErr != nil:
		return FetchResult{}, errors.New(formatTendJSONError(runErr, res))
	}
	return parse(res.Stdout)
}

func snapshotFromStatus(hostID int64, arcusBin string, st ArcusStatus, rawJSON string) store.ManagedHostSnapshot {
	lastErr := ""
	if st.Plan.Error != "" {
		lastErr = st.Plan.Error
	} else if st.Plan.HoldError != "" {
		lastErr = st.Plan.HoldError
	} else if st.Doctor.Error != "" {
		lastErr = st.Doctor.Error
	}
	// Strip potentially large diffs from the cached status snapshot (diffs live in preview fleet_jobs).
	trimmedJSON := rawJSON
	if len(st.Plan.Diffs) > 0 {
		copySt := st
		copySt.Plan.Diffs = nil
		if b, err := json.Marshal(copySt); err == nil {
			trimmedJSON = string(b)
		}
	}
	return store.ManagedHostSnapshot{
		HostID:              hostID,
		CheckedAt:           time.Now().UTC(),
		Reachable:           true,
		Busy:                st.Busy,
		SudoProbed:          st.SudoProbed,
		SudoReady:           st.SudoReady,
		ArcusVersion:        st.ArcusVersion,
		ArcusBin:            arcusBin,
		OSBackend:           st.OSBackend,
		StateDir:            st.StateDir,
		DotTracked:          st.Dot.Tracked,
		DotRepoRoot:         st.Dot.RepoRoot,
		DotBranch:           st.Dot.Branch,
		DotCommit:           st.Dot.Commit,
		DotDirty:            st.Dot.Dirty,
		DotDirtyFiles:       strings.Join(st.Dot.DirtyFiles, "\n"),
		PendingSteps:        len(st.Plan.Steps),
		PendingPlanHash:     st.Plan.PlanHash,
		RequiresInteractive: st.Plan.RequiresInteractive,
		DoctorIssues:        st.Doctor.Issues,
		DoctorRepairable:    st.Doctor.Repairable,
		LastError:           lastErr,
		StatusJSON:          trimmedJSON,
	}
}

func (c *Coordinator) execPreview(ctx context.Context, host store.ManagedHost, job store.FleetJob) {
	action := job.Action
	if action == "" {
		action = "apply"
	}
	args, err := BuildPreviewArgs(action, job.TargetRef)
	if err != nil {
		_ = c.store.CompleteFleetJob(context.Background(), job.ID, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: err.Error(),
		})
		return
	}
	snap, _ := c.store.GetManagedHostSnapshot(ctx, host.ID)
	_, res, runErr := c.runArcus(ctx, host, snap.ArcusBin, args, c.readOpts())
	if runErr != nil || res.StdoutTruncated {
		status := "failed"
		errText := formatSSHError(runErr, res)
		if res.StdoutTruncated {
			errText = "preview stdout exceeded 4 MiB limit"
		}
		if ctx.Err() != nil {
			status = "cancelled"
			errText = "cancelled"
		}
		_ = c.store.CompleteFleetJob(context.Background(), job.ID, store.FleetJobCompletion{
			Status:    status,
			StdoutLog: CapJobLog(res.Stdout),
			StderrLog: CapJobLog(res.Stderr),
			ErrorText: errText,
		})
		return
	}
	preview, err := ParseArcusPreview(res.Stdout)
	if err != nil {
		_ = c.store.CompleteFleetJob(context.Background(), job.ID, store.FleetJobCompletion{
			Status:    "failed",
			StdoutLog: CapJobLog(res.Stdout),
			StderrLog: CapJobLog(res.Stderr),
			ErrorText: err.Error(),
		})
		return
	}
	_ = c.store.CompleteFleetJob(context.Background(), job.ID, store.FleetJobCompletion{
		Status:          "succeeded",
		ResultPlanHash:  preview.PlanHash,
		DotCommitBefore: preview.Dot.Commit,
		DotCommitAfter:  preview.Dot.Commit,
		PlanJSON:        res.Stdout,
		StdoutLog:       CapJobLog(res.Stdout),
		StderrLog:       CapJobLog(res.Stderr),
	})
}

func (c *Coordinator) execMergePlan(ctx context.Context, host store.ManagedHost, job store.FleetJob, handle *runningHandle) {
	pinnedSHA := job.TargetRef
	snap, err := c.store.GetManagedHostSnapshot(ctx, host.ID)
	if err != nil || !snap.DotTracked || strings.TrimSpace(snap.DotRepoRoot) == "" || strings.TrimSpace(snap.StateDir) == "" {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: "host snapshot missing dot_repo_root or state_dir; check it first",
		})
		return
	}
	expectedBranch := ""
	if job.PlanJSON != "" {
		var fr FetchResult
		if json.Unmarshal([]byte(job.PlanJSON), &fr) == nil {
			expectedBranch = strings.TrimSpace(fr.Branch)
		}
	}
	if expectedBranch == "" {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: "merge_plan job missing expected git branch metadata; run Fetch again",
		})
		return
	}
	script, err := BuildMergeScript(snap.DotRepoRoot, snap.StateDir, pinnedSHA, expectedBranch)
	if err != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: err.Error(),
		})
		return
	}

	auditID, auditErr := c.store.RecordAudit(ctx, job.Actor, "fleet_merge_plan", "managed_host", host.Name, fmt.Sprintf("merge --ff-only %s", shortSHA(pinnedSHA)), "running")
	if auditErr != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: "failed to record audit intent before dispatch: " + auditErr.Error(),
		})
		return
	}

	mergeRes, mergeErr := bpssh.RunShell(ctx, c.dialer, sshTarget(host), script, c.mutOpts(handle))
	// Clear detach handle as soon as Phase 1 finishes so DetachJob cannot invoke a closed SSH handle during Phase 2.
	handle.setDetach(nil)
	if mergeErr != nil {
		status := "failed"
		if mergeRes.StartUncertain {
			status = "outcome_unknown"
		}
		errText := formatSSHError(mergeErr, mergeRes)
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:                status,
			StdoutLog:             CapJobLog(mergeRes.Stdout),
			StderrLog:             CapJobLog(mergeRes.Stderr),
			ErrorText:             errText,
			BumpMutationSeq:       true,
			MarkHostNeedsReconcil: status == "outcome_unknown",
		})
		_ = c.store.UpdateAudit(ctx, auditID, status, errText)
		return
	}
	beforeSHA, afterSHA, parseErr := ParseMergeOutput(mergeRes.Stdout)
	if parseErr != nil || afterSHA != pinnedSHA {
		errText := "merge verification failed"
		if parseErr != nil {
			errText = parseErr.Error()
		}
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:          "failed",
			DotCommitBefore: beforeSHA,
			DotCommitAfter:  afterSHA,
			StdoutLog:       CapJobLog(mergeRes.Stdout),
			StderrLog:       CapJobLog(mergeRes.Stderr),
			ErrorText:       errText,
			BumpMutationSeq: true,
		})
		_ = c.store.UpdateAudit(ctx, auditID, "failed", errText)
		return
	}

	// Merge succeeded and flock is released! Now run `arcus apply -n -json` and verify dot commit == pinnedSHA.
	planArgs, _ := BuildPreviewArgs("apply", "")
	_, planRes, planErr := c.runArcus(ctx, host, snap.ArcusBin, planArgs, c.readOpts())
	if planErr != nil || planRes.StdoutTruncated {
		errText := "dot merged to " + shortSHA(pinnedSHA) + ", but apply preview failed: " + formatSSHError(planErr, planRes)
		if planRes.StdoutTruncated {
			errText = "dot merged, but apply preview stdout exceeded 4 MiB limit"
		}
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:          "failed",
			DotCommitBefore: beforeSHA,
			DotCommitAfter:  afterSHA,
			StdoutLog:       CapJobLog(mergeRes.Stdout + "\n" + planRes.Stdout),
			StderrLog:       CapJobLog(mergeRes.Stderr + "\n" + planRes.Stderr),
			ErrorText:       errText,
			BumpMutationSeq: true,
		})
		_ = c.store.UpdateAudit(ctx, auditID, "failed", errText)
		return
	}
	preview, err := ParseArcusPreview(planRes.Stdout)
	if err != nil || !preview.Dot.Tracked || preview.Dot.Dirty || preview.Dot.Commit != pinnedSHA {
		errText := "post-merge preview failed dot commit/cleanliness verification"
		if err != nil {
			errText = err.Error()
		}
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:          "failed",
			DotCommitBefore: beforeSHA,
			DotCommitAfter:  afterSHA,
			StdoutLog:       CapJobLog(planRes.Stdout),
			StderrLog:       CapJobLog(mergeRes.Stderr + "\n" + planRes.Stderr),
			ErrorText:       errText,
			BumpMutationSeq: true,
		})
		_ = c.store.UpdateAudit(ctx, auditID, "failed", errText)
		return
	}

	// Refresh host snapshot before marking the job complete so the UI poller
	// sees the updated dot/tend state atomically when activeJobs drops to 0.
	c.refreshSnapshotQuietly(ctx, host)

	// Complete merge_plan: bump host.mutation_seq (invalidating older previews) AND sync this job's
	// host_mutation_seq to the new sequence so this fresh preview can be applied cleanly!
	c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
		Status:             "succeeded",
		ResultPlanHash:     preview.PlanHash,
		DotCommitBefore:    beforeSHA,
		DotCommitAfter:     afterSHA,
		PlanJSON:           planRes.Stdout,
		StdoutLog:          CapJobLog(planRes.Stdout),
		StderrLog:          CapJobLog(mergeRes.Stderr + "\n" + planRes.Stderr),
		BumpMutationSeq:    true,
		SyncJobMutationSeq: true,
	})
	_ = c.store.UpdateAudit(ctx, auditID, "ok", fmt.Sprintf("%s -> %s (%d steps)", shortSHA(beforeSHA), shortSHA(afterSHA), len(preview.Steps)))
}

func (c *Coordinator) execApply(ctx context.Context, host store.ManagedHost, job store.FleetJob, handle *runningHandle) {
	action := job.Action
	if action == "" {
		action = job.Kind
	}
	args, err := BuildApplyArgs(action, job.TargetRef, job.ExpectedPlanHash)
	if err != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: err.Error(),
		})
		return
	}

	detail := fmt.Sprintf("%s %s plan=%s", action, job.TargetRef, shortSHA(job.ExpectedPlanHash))
	auditID, auditErr := c.store.RecordAudit(ctx, job.Actor, "fleet_"+action, "managed_host", host.Name, strings.TrimSpace(detail), "running")
	if auditErr != nil {
		c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
			Status:    "failed",
			ErrorText: "failed to record audit intent before dispatch: " + auditErr.Error(),
		})
		return
	}

	snap, _ := c.store.GetManagedHostSnapshot(ctx, host.ID)
	_, res, runErr := c.runArcus(ctx, host, snap.ArcusBin, args, c.mutOpts(handle))
	handle.setDetach(nil)
	if runErr != nil {
		status := "failed"
		if res.StartUncertain {
			status = "outcome_unknown"
		}
		errText := formatSSHError(runErr, res)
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

	// Follow-up status -json refresh before marking job complete (probeSudo=false preserves cached sudo_ready).
	c.refreshSnapshotQuietly(ctx, host)

	c.completeJobDurable(job.ID, host.ID, true, store.FleetJobCompletion{
		Status:          "succeeded",
		ResultPlanHash:  job.ExpectedPlanHash,
		DotCommitAfter:  job.DotCommitBefore,
		StdoutLog:       CapJobLog(res.Stdout),
		StderrLog:       CapJobLog(res.Stderr),
		BumpMutationSeq: true,
	})
	_ = c.store.UpdateAudit(ctx, auditID, "ok", strings.TrimSpace(detail))
}

func (c *Coordinator) completeJobDurable(jobID, hostID int64, isMut bool, comp store.FleetJobCompletion) bool {
	var err error
	delay := 50 * time.Millisecond
	for attempt := range 5 {
		err = c.store.CompleteFleetJob(context.Background(), jobID, comp)
		if err == nil {
			return true
		}
		c.logger.Warn("retrying fleet job completion write", "job_id", jobID, "attempt", attempt+1, "err", err)
		if attempt < 4 {
			time.Sleep(delay)
			delay *= 2
		}
	}
	c.logger.Error("failed to persist fleet job completion after retries", "job_id", jobID, "host_id", hostID, "err", err)
	if isMut {
		// Fail closed: block subsequent mutations on this host in memory until restart/orphan recovery.
		c.blockHostMutations(hostID)
	}
	return false
}

func (c *Coordinator) markQueuedTerminalDurable(jobID, hostID int64, isMut, cancel bool, reason string) (bool, error) {
	var (
		changed bool
		err     error
	)
	delay := 50 * time.Millisecond
	for attempt := range 5 {
		if cancel {
			changed, err = c.store.MarkFleetJobCancelled(context.Background(), jobID, reason)
		} else {
			changed, err = c.store.MarkFleetJobFailedIfQueued(context.Background(), jobID, reason)
		}
		if err == nil {
			return changed, nil
		}
		c.logger.Warn("retrying queued fleet job cleanup write", "job_id", jobID, "cancel", cancel, "attempt", attempt+1, "err", err)
		if attempt < 4 {
			time.Sleep(delay)
			delay *= 2
		}
	}
	c.logger.Error("failed to persist queued fleet job cleanup after retries", "job_id", jobID, "host_id", hostID, "cancel", cancel, "err", err)
	if isMut {
		c.blockHostMutations(hostID)
	}
	return false, err
}

func (c *Coordinator) refreshSnapshotQuietly(ctx context.Context, host store.ManagedHost) {
	if ctx.Err() != nil {
		return
	}
	// Give post-run refresh a full 60s budget so tend check (which runs up to 50s)
	// never gets cut off mid-flight and leaves it unknown whether tend is busy.
	rCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, _, _ = c.check(rCtx, host, false)
}

func formatSSHError(err error, res bpssh.ExecResult) string {
	stderr := strings.TrimSpace(res.Stderr)
	if stderr != "" {
		if len(stderr) > 600 {
			stderr = stderr[:600] + "..."
		}
		if err != nil {
			return fmt.Sprintf("%v: %s", err, stderr)
		}
		return stderr
	}
	if err != nil {
		return err.Error()
	}
	return "command failed"
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
