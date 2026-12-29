package monitor

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
)

const (
	// pollFailureThreshold is how many polls in a row must fail before a source counts as
	// unreachable, so one slow answer doesn't raise an alert.
	pollFailureThreshold = 3
	// alertRetention is how long resolved incidents stay listed.
	alertRetention = 90 * 24 * time.Hour
	// auditRetention is how long the activity log goes back. It is long because the log is the
	// only record of who changed what.
	auditRetention = 365 * 24 * time.Hour
)

// Runner schedules supervised background probe execution, history pruning, incident tracking,
// and webhook delivery.
type Runner struct {
	store           *store.Store
	broker          *events.Broker
	logger          *slog.Logger
	defaultInterval time.Duration
	retention       time.Duration
	client          *http.Client

	mu        sync.Mutex
	lastRun   map[int64]time.Time
	inFlight  map[int64]struct{}
	lastPrune time.Time

	triggerCh chan int64
	deliverCh chan struct{}
	wg        sync.WaitGroup
}

// NewRunner constructs a probe Runner honoring defaultInterval and retention.
func NewRunner(st *store.Store, broker *events.Broker, logger *slog.Logger, defaultInterval, retention time.Duration) *Runner {
	if defaultInterval < 5*time.Second {
		defaultInterval = 30 * time.Second
	}
	if retention < time.Hour {
		retention = 168 * time.Hour
	}
	return &Runner{
		store:           st,
		broker:          broker,
		logger:          logger,
		defaultInterval: defaultInterval,
		retention:       retention,
		client:          &http.Client{Timeout: 10 * time.Second},
		lastRun:         make(map[int64]time.Time),
		inFlight:        make(map[int64]struct{}),
		triggerCh:       make(chan int64, 64),
		deliverCh:       make(chan struct{}, 1),
	}
}

// TriggerCheck queues an on-demand probe check onto the supervised Runner loop.
func (r *Runner) TriggerCheck(probeID int64) {
	if probeID <= 0 {
		return
	}
	select {
	case r.triggerCh <- probeID:
	default:
		r.logger.Warn("probe trigger queue full, skipping duplicate check", "probe_id", probeID)
	}
}

// Start runs the supervised background health check loop until ctx is canceled and all active checks exit.
func (r *Runner) Start(ctx context.Context) {
	if err := r.store.ResolveOrphanIncidents(ctx); err != nil {
		r.logger.Warn("resolve orphan incidents", "err", err)
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.deliverLoop(ctx)
	}()
	r.Tick(ctx, true)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			r.wg.Wait()
			return
		case <-ticker.C:
			r.Tick(ctx, false)
		case probeID := <-r.triggerCh:
			r.wg.Add(1)
			go func(id int64) {
				defer r.wg.Done()
				p, err := r.store.GetProbe(ctx, id)
				if err != nil || p.BlueprintRack {
					return
				}
				r.CheckOne(ctx, p)
			}(probeID)
		}
	}
}

// Tick evaluates all enabled probes that are due (or all when force is true).
func (r *Runner) Tick(ctx context.Context, force bool) {
	probes, err := r.store.ListProbes(ctx)
	if err != nil {
		r.logger.Error("list probes", "err", err)
		return
	}

	now := time.Now()
	var tickWG sync.WaitGroup
	sem := make(chan struct{}, 8)

probeLoop:
	for _, p := range probes {
		if !p.Enabled || p.BlueprintRack {
			continue
		}
		interval := time.Duration(p.IntervalSec) * time.Second
		if interval < 5*time.Second {
			interval = r.defaultInterval
		}
		r.mu.Lock()
		_, busy := r.inFlight[p.ID]
		due := !busy && (force || now.Sub(r.lastRun[p.ID]) >= interval)
		if due {
			r.lastRun[p.ID] = now
		}
		r.mu.Unlock()
		if !due {
			continue
		}

		tickWG.Add(1)
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			tickWG.Done()
			break probeLoop
		}
		go func(probe store.Probe) {
			defer tickWG.Done()
			defer func() { <-sem }()
			r.CheckOne(ctx, probe)
		}(p)
	}
	tickWG.Wait()

	r.mu.Lock()
	shouldPrune := now.Sub(r.lastPrune) >= time.Hour
	if shouldPrune {
		r.lastPrune = now
	}
	r.mu.Unlock()
	if shouldPrune {
		if err := r.store.PruneProbeResults(ctx, r.retention); err != nil {
			r.logger.Warn("prune probe history", "err", err)
		}
		if err := r.store.PruneAlerts(ctx, now.Add(-alertRetention)); err != nil {
			r.logger.Warn("prune resolved alerts", "err", err)
		}
		if err := r.store.PruneAudit(ctx, now.Add(-auditRetention)); err != nil {
			r.logger.Warn("prune activity log", "err", err)
		}
	}
}

// CheckOne executes a single probe serialized per probe ID, applies flap damping,
// opens/resolves tracked incidents, and publishes SSE events.
func (r *Runner) CheckOne(ctx context.Context, p store.Probe) Result {
	r.mu.Lock()
	if _, busy := r.inFlight[p.ID]; busy {
		r.mu.Unlock()
		return Result{Status: p.LastStatus}
	}
	r.inFlight[p.ID] = struct{}{}
	r.lastRun[p.ID] = time.Now()
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.inFlight, p.ID)
		r.mu.Unlock()
	}()

	// Refresh latest state from DB so consecutive_failures and rack mode are accurate.
	if fresh, err := r.store.GetProbe(ctx, p.ID); err == nil {
		p = fresh
	}
	if !p.Enabled || p.BlueprintRack {
		return Result{Status: p.LastStatus}
	}

	res := RunProbe(ctx, p.Kind, p.Target, time.Duration(p.TimeoutMS)*time.Millisecond, p.ExpectedStatus, p.InsecureTLS)

	consec := 0
	if res.Status != "up" {
		consec = p.ConsecutiveFailures + 1
	}

	if err := r.store.RecordProbeResult(ctx, p.ID, res.Status, res.RTTMS, res.LossPct, res.Err, consec); err != nil {
		r.logger.Error("record probe result", "probe", p.Name, "err", err)
		return res
	}

	sourceKey := "probe:" + strconv.FormatInt(p.ID, 10)
	threshold := max(p.FailThreshold, 1)

	if res.Status == "up" {
		resolved, err := r.store.ResolveIncident(ctx, sourceKey,
			p.Name+" is back",
			fmt.Sprintf("%s answered in %.1f ms.", p.ShownTarget(), res.RTTMS))
		if err != nil {
			r.logger.Warn("resolve probe incident", "probe", p.Name, "err", err)
		} else if resolved {
			r.incidentsChanged(sourceKey)
		}
	} else if consec >= threshold && !r.restarting(ctx) {
		sev, title := "warning", p.Name+" doesn't always answer"
		if res.Status == "down" {
			sev, title = "critical", p.Name+" is down"
		}
		msg := p.ShownTarget()
		if res.Err != "" {
			msg += ": " + res.Err
		} else if res.LossPct > 0 {
			msg += fmt.Sprintf(": %.0f%% of the tries get no answer", res.LossPct)
		}
		notified, err := r.store.OpenIncident(ctx, store.Incident{
			Key: sourceKey, Severity: sev, Source: "probe:" + p.Name,
			Title: title, Message: msg,
		})
		if err != nil {
			r.logger.Warn("open probe incident", "probe", p.Name, "err", err)
		} else if notified {
			r.incidentsChanged(sourceKey)
		}
	}

	if r.broker != nil {
		r.broker.Publish("probes", sourceKey)
		if p.DeviceID != nil && *p.DeviceID > 0 {
			r.broker.Publish("live", fmt.Sprintf("device:%d", *p.DeviceID))
		}
	}
	return res
}

// incidentsChanged wakes webhook delivery and refreshes open pages.
func (r *Runner) incidentsChanged(source string) {
	select {
	case r.deliverCh <- struct{}{}:
	default:
	}
	if r.broker != nil {
		r.broker.Publish("alerts", source)
	}
}

// HandleIntegrationPoll makes an integration's open incidents match what its latest poll
// found. It looks at the current state rather than at transitions, so a problem that began
// while Backplane was down or restarting is reported too.
func (r *Runner) HandleIntegrationPoll(ctx context.Context, it store.Integration, snap integrations.IntegrationSnapshot) {
	if snap.Failures > 0 && snap.Failures < pollFailureThreshold {
		return
	}
	prefix := fmt.Sprintf("integration:%d:", it.ID)
	pollKey := prefix + "poll"

	var want []store.Incident
	over := func(string) bool { return false }
	if snap.Failures > 0 {
		// Nothing is known about the source's devices now, so their incidents stay as they are.
		msg := snap.LastError
		if !snap.LastSuccessAt.IsZero() {
			msg = fmt.Sprintf("Last answered %s UTC. %s", snap.LastSuccessAt.UTC().Format("2006-01-02 15:04"), msg)
		}
		want = []store.Incident{{
			Key: pollKey, Severity: "critical", Source: "integration:" + it.Name,
			Title: fmt.Sprintf("Can't reach %s", it.Name), Message: msg,
		}}
	} else {
		var healthy map[string]bool
		want, healthy = snapshotIncidents(it, prefix, snap)
		partial := len(snap.PartialErrors) > 0
		over = func(key string) bool {
			return !partial || key == pollKey || healthy[key] || strings.HasPrefix(key, prefix+"alert:")
		}
	}

	if len(want) > 0 && r.restarting(ctx) {
		return
	}
	changed, err := r.store.SyncIncidents(ctx, prefix, want, over)
	if err != nil {
		if ctx.Err() == nil {
			r.logger.Warn("sync integration incidents", "integration", it.Name, "err", err)
		}
		return
	}
	if changed {
		r.incidentsChanged(strings.TrimSuffix(prefix, ":"))
	}
}

// restarting reports whether a machine restarts right now because Backplane asked it to. What it runs is
// gone for a moment then, and so may be what depends on it, so that is no news.
func (r *Runner) restarting(ctx context.Context) bool {
	yes, err := r.store.RestartRunning(ctx)
	if err != nil && ctx.Err() == nil {
		r.logger.Warn("look for a restart", "err", err)
	}
	return yes
}

// snapshotIncidents returns the problems in snap, and the keys of everything it saw
// working.
func snapshotIncidents(it store.Integration, prefix string, snap integrations.IntegrationSnapshot) (problems []store.Incident, healthy map[string]bool) {
	healthy = make(map[string]bool)
	add := func(key, severity, title, message string) {
		problems = append(problems, store.Incident{
			Key: key, Severity: severity, Source: "integration:" + it.Name, Title: title, Message: message,
		})
	}
	for _, d := range snap.Devices {
		key := prefix + "device:" + d.ExternalID
		if d.State != "offline" {
			healthy[key] = true
			continue
		}
		add(key, "critical", d.Name+" is offline", "Reported by "+it.Name)
	}
	for _, pl := range snap.Pools {
		key := prefix + "pool:" + pl.PoolName
		if pl.OK() {
			healthy[key] = true
			continue
		}
		title := fmt.Sprintf("Storage pool %s is %s", pl.PoolName, strings.ToLower(pl.Status))
		if strings.EqualFold(pl.Status, "ONLINE") {
			title = fmt.Sprintf("Storage pool %s has errors", pl.PoolName)
		}
		message := pl.Detail
		if message == "" {
			message = "Reported by " + it.Name
		}
		add(key, "critical", title, message)
	}
	for _, a := range snap.Alerts {
		add(prefix+"alert:"+a.ID, a.Severity, "Alert from "+it.Name, a.Text)
	}
	return problems, healthy
}
