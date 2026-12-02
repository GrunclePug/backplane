package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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

// Runner schedules supervised background probe execution, history pruning, incident tracking,
// and checked webhook delivery.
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
	}
}

// CheckOne executes a single probe serialized per probe ID, applies flap damping,
// opens/resolves tracked incidents, dispatches checked webhooks, and publishes SSE events.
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
		recoveryMsg := fmt.Sprintf("recovered (%.1f ms)", res.RTTMS)
		resolved, err := r.store.ResolveIncident(ctx, sourceKey, recoveryMsg)
		if err != nil {
			r.logger.Warn("resolve probe incident", "probe", p.Name, "err", err)
		} else if resolved {
			title := fmt.Sprintf("Probe %s recovered", p.Name)
			msg := fmt.Sprintf("%s (%s) is back up (%.1f ms)", p.Target, p.Kind, res.RTTMS)
			r.dispatchWebhooks(ctx, "info", title, msg)
			if r.broker != nil {
				r.broker.Publish("alerts", sourceKey)
			}
		}
	} else if consec >= threshold {
		sev := "warning"
		if res.Status == "down" {
			sev = "critical"
		}
		title := fmt.Sprintf("Probe %s is %s", p.Name, res.Status)
		msg := fmt.Sprintf("%s (%s) -> %s (%d/%d failures)", p.Target, p.Kind, res.Status, consec, threshold)
		if res.Err != "" {
			msg += ": " + res.Err
		}
		created, _, err := r.store.OpenOrUpdateIncident(ctx, sourceKey, sev, "probe:"+p.Name, title, msg)
		if err != nil {
			r.logger.Warn("open probe incident", "probe", p.Name, "err", err)
		} else if created {
			r.dispatchWebhooks(ctx, sev, title, msg)
			if r.broker != nil {
				r.broker.Publish("alerts", sourceKey)
			}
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

// HandleIntegrationStateChange opens and resolves incidents when a warmed-up integration sees a
// device go offline or a TrueNAS ZFS pool degrade.
func (r *Runner) HandleIntegrationStateChange(ctx context.Context, it store.Integration, prev *integrations.IntegrationSnapshot, next integrations.IntegrationSnapshot) {
	if prev == nil || !prev.WarmedUp {
		return
	}

	alertsChanged := false

	// 1. Device online <-> offline transitions.
	for _, d := range next.Devices {
		old, existed := prev.DevicesByExt[d.ExternalID]
		if !existed {
			continue
		}
		key := fmt.Sprintf("integration:%d:device:%s", it.ID, d.ExternalID)
		if d.State == "offline" && old.State != "offline" {
			title := fmt.Sprintf("Device %s is offline", d.Name)
			msg := fmt.Sprintf("%s (%s via %s) went offline", d.Name, d.Model, it.Name)
			if created, _, err := r.store.OpenOrUpdateIncident(ctx, key, "critical", "integration:"+it.Name, title, msg); err == nil && created {
				r.dispatchWebhooks(ctx, "critical", title, msg)
				alertsChanged = true
			}
		} else if d.State == "online" {
			if resolved, err := r.store.ResolveIncident(ctx, key, "device back online"); err == nil && resolved {
				title := fmt.Sprintf("Device %s recovered", d.Name)
				msg := fmt.Sprintf("%s (%s via %s) is online again", d.Name, d.Model, it.Name)
				r.dispatchWebhooks(ctx, "info", title, msg)
				alertsChanged = true
			}
		}
	}

	// 2. ZFS storage pool health transitions.
	for _, pl := range next.Pools {
		key := fmt.Sprintf("integration:%d:pool:%s", it.ID, pl.PoolName)
		healthy := pl.Healthy && strings.EqualFold(pl.Status, "ONLINE")
		if !healthy {
			title := fmt.Sprintf("ZFS pool %s is %s", pl.PoolName, pl.Status)
			msg := fmt.Sprintf("Pool %s on %s reported status %s (healthy=%v)", pl.PoolName, it.Name, pl.Status, pl.Healthy)
			if created, _, err := r.store.OpenOrUpdateIncident(ctx, key, "critical", "truenas:"+it.Name, title, msg); err == nil && created {
				r.dispatchWebhooks(ctx, "critical", title, msg)
				alertsChanged = true
			}
		} else {
			if resolved, err := r.store.ResolveIncident(ctx, key, "pool healthy"); err == nil && resolved {
				title := fmt.Sprintf("ZFS pool %s recovered", pl.PoolName)
				msg := fmt.Sprintf("Pool %s on %s is ONLINE and healthy", pl.PoolName, it.Name)
				r.dispatchWebhooks(ctx, "info", title, msg)
				alertsChanged = true
			}
		}
	}

	if alertsChanged && r.broker != nil {
		r.broker.Publish("alerts", fmt.Sprintf("integration:%d", it.ID))
	}
}

// TestWebhook sends a verified test notification to h and returns any delivery or HTTP status error.
func (r *Runner) TestWebhook(ctx context.Context, h store.AlertWebhook) error {
	return r.sendWebhookOnce(ctx, h, "info", "Backplane Test Alert", fmt.Sprintf("Webhook %q is configured and reachable.", h.Name))
}

func (r *Runner) dispatchWebhooks(ctx context.Context, severity, title, message string) {
	hooks, err := r.store.ListAlertWebhooks(ctx)
	if err != nil {
		return
	}
	for _, h := range hooks {
		if !h.Enabled {
			continue
		}
		if err := r.sendWebhookWithRetry(ctx, h, severity, title, message); err != nil {
			r.logger.Warn("alert webhook delivery failed", "webhook", h.Name, "err", err)
		}
	}
}

func (r *Runner) sendWebhookWithRetry(ctx context.Context, h store.AlertWebhook, severity, title, message string) error {
	backoffs := []time.Duration{0, 500 * time.Millisecond, 1500 * time.Millisecond}
	var lastErr error
	for attempt, wait := range backoffs {
		if wait > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		if err := r.sendWebhookOnce(ctx, h, severity, title, message); err == nil {
			return nil
		} else {
			lastErr = err
			if attempt < len(backoffs)-1 {
				r.logger.Debug("retrying alert webhook", "webhook", h.Name, "attempt", attempt+1, "err", err)
			}
		}
	}
	return lastErr
}

func (r *Runner) sendWebhookOnce(ctx context.Context, h store.AlertWebhook, severity, title, message string) error {
	var payload any
	if h.Kind == "discord" {
		color := 0xf59e0b
		if severity == "critical" {
			color = 0xef4444
		} else if severity == "info" {
			color = 0x22c55e
		}
		payload = map[string]any{
			"embeds": []map[string]any{
				{
					"title":       title,
					"description": message,
					"color":       color,
					"timestamp":   time.Now().UTC().Format(time.RFC3339),
				},
			},
		}
	} else {
		payload = map[string]any{
			"severity":  severity,
			"title":     title,
			"message":   message,
			"timestamp": time.Now().UTC().Format(time.RFC3339),
		}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal webhook payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("build webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 160 {
			snippet = snippet[:160]
		}
		if snippet != "" {
			return fmt.Errorf("webhook returned HTTP %d: %s", resp.StatusCode, snippet)
		}
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}
