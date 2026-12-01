package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/store"
)

// Runner schedules background probe execution, history pruning, and alert webhooks.
type Runner struct {
	store     *store.Store
	broker    *events.Broker
	logger    *slog.Logger
	retention time.Duration
	client    *http.Client

	mu        sync.Mutex
	lastRun   map[int64]time.Time
	lastPrune time.Time
}

// NewRunner constructs a probe Runner.
func NewRunner(st *store.Store, broker *events.Broker, logger *slog.Logger, retention time.Duration) *Runner {
	if retention < time.Hour {
		retention = 168 * time.Hour
	}
	return &Runner{
		store:     st,
		broker:    broker,
		logger:    logger,
		retention: retention,
		client:    &http.Client{Timeout: 10 * time.Second},
		lastRun:   make(map[int64]time.Time),
	}
}

// Start runs the background health check loop until ctx is canceled.
func (r *Runner) Start(ctx context.Context) {
	r.Tick(ctx, true)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.Tick(ctx, false)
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
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)

	for _, p := range probes {
		if !p.Enabled {
			continue
		}
		interval := time.Duration(max(p.IntervalSec, 5)) * time.Second
		r.mu.Lock()
		due := force || now.Sub(r.lastRun[p.ID]) >= interval
		if due {
			r.lastRun[p.ID] = now
		}
		r.mu.Unlock()
		if !due {
			continue
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(probe store.Probe) {
			defer wg.Done()
			defer func() { <-sem }()
			r.CheckOne(ctx, probe)
		}(p)
	}
	wg.Wait()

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

// CheckOne executes a single probe, persists the sample, fires webhooks on state transitions,
// and publishes an SSE refresh event.
func (r *Runner) CheckOne(ctx context.Context, p store.Probe) Result {
	res := RunProbe(ctx, p.Kind, p.Target, time.Duration(p.TimeoutMS)*time.Millisecond, p.ExpectedStatus)
	if err := r.store.RecordProbeResult(ctx, p.ID, res.Status, res.RTTMS, res.LossPct, res.Err); err != nil {
		r.logger.Error("record probe result", "probe", p.Name, "err", err)
		return res
	}

	// Alert on status transition (ignore initial unknown -> up).
	if p.LastStatus != res.Status && !(p.LastStatus == "unknown" && res.Status == "up") {
		sev := "warning"
		title := fmt.Sprintf("Probe %s is %s", p.Name, res.Status)
		if res.Status == "down" {
			sev = "critical"
		} else if res.Status == "up" {
			sev = "info"
			title = fmt.Sprintf("Probe %s recovered", p.Name)
		}
		msg := fmt.Sprintf("%s (%s) -> %s", p.Target, p.Kind, res.Status)
		if res.Err != "" {
			msg += ": " + res.Err
		} else {
			msg += fmt.Sprintf(" (%.1f ms)", res.RTTMS)
		}
		_, _ = r.store.RecordAlert(ctx, sev, "probe:"+p.Name, title, msg)
		r.dispatchWebhooks(ctx, sev, title, msg)
	}

	if r.broker != nil {
		r.broker.Publish("probes", fmt.Sprintf("probe:%d", p.ID))
	}
	return res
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
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(b))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := r.client.Do(req)
		if err != nil {
			r.logger.Warn("alert webhook failed", "webhook", h.Name, "err", err)
			continue
		}
		_ = resp.Body.Close()
	}
}
