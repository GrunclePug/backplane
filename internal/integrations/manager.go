package integrations

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/store"
)

// StateChangeFunc is called after a warmed-up integration poll commits a fresh snapshot,
// letting the monitor fire or resolve device/pool incidents.
type StateChangeFunc func(ctx context.Context, integration store.Integration, prev *IntegrationSnapshot, next IntegrationSnapshot)

type integrationWorker struct {
	id         int64
	generation uint64
	cfg        store.Integration
	client     *http.Client
	cancel     context.CancelFunc
	trigger    chan struct{}
}

// Manager supervises one polling worker goroutine per enabled integration, keeps live
// snapshots in memory, and dispatches audited control actions.
type Manager struct {
	store     *store.Store
	live      *LiveStore
	broker    *events.Broker
	logger    *slog.Logger
	interval  time.Duration
	providers map[string]Provider

	mu            sync.Mutex
	runCtx        context.Context
	nextGen       uint64
	workers       map[int64]*integrationWorker
	wg            sync.WaitGroup
	onStateChange StateChangeFunc
}

// NewManager constructs an integration Manager backed by an in-memory LiveStore.
func NewManager(st *store.Store, live *LiveStore, broker *events.Broker, logger *slog.Logger, defaultInterval time.Duration) *Manager {
	if defaultInterval < 2*time.Second {
		defaultInterval = 15 * time.Second
	}
	if live == nil {
		live = NewLiveStore()
	}
	return &Manager{
		store:    st,
		live:     live,
		broker:   broker,
		logger:   logger,
		interval: defaultInterval,
		providers: map[string]Provider{
			"unifi":      &UniFiProvider{},
			"proxmox":    &ProxmoxProvider{},
			"truenas":    &TrueNASProvider{},
			"prometheus": newPrometheusProvider(),
			"snmp":       newSNMPProvider(),
			"demo":       NewDemoProvider(),
		},
		workers: make(map[int64]*integrationWorker),
	}
}

// Live returns the in-memory live telemetry store managed by this Manager.
func (m *Manager) Live() *LiveStore {
	return m.live
}

// SetStateChangeHandler registers a post-warmup state transition observer for alerting.
func (m *Manager) SetStateChangeHandler(fn StateChangeFunc) {
	m.mu.Lock()
	m.onStateChange = fn
	m.mu.Unlock()
}

// Start launches supervised workers for all enabled integrations and blocks until ctx is canceled
// and all worker goroutines have exited cleanly.
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	m.runCtx = ctx
	m.mu.Unlock()

	m.reconcileWorkers(ctx)

	<-ctx.Done()

	m.mu.Lock()
	for id, w := range m.workers {
		w.cancel()
		closeClientIdle(w.client)
		delete(m.workers, id)
	}
	m.mu.Unlock()

	m.wg.Wait()
}

func (m *Manager) reconcileWorkers(ctx context.Context) {
	ints, err := m.store.ListIntegrations(ctx)
	if err != nil {
		m.logger.Error("list integrations for startup", "err", err)
		return
	}
	for _, it := range ints {
		if it.Enabled {
			m.startWorkerLockedCheck(it)
		}
	}
}

// ReloadIntegration stops any existing worker for id and starts a fresh one if enabled.
// Removes the integration's snapshot from LiveStore when deleted or disabled.
func (m *Manager) ReloadIntegration(ctx context.Context, id int64) {
	it, err := m.store.GetIntegration(ctx, id)
	if err != nil || !it.Enabled {
		m.stopWorker(id)
		m.live.Delete(id)
		if m.broker != nil {
			m.broker.Publish("live", fmt.Sprintf("integration:%d", id))
		}
		return
	}
	m.stopWorker(id)
	m.startWorkerLockedCheck(it)
}

// ReconcileAll aligns running integration workers and in-memory live snapshots with the database
// (e.g. after importing a configuration backup).
func (m *Manager) ReconcileAll(ctx context.Context) {
	ints, err := m.store.ListIntegrations(ctx)
	if err != nil {
		m.logger.Error("reconcile integrations", "err", err)
		return
	}
	enabledByID := make(map[int64]store.Integration, len(ints))
	keepLive := make(map[int64]bool, len(ints))
	for _, it := range ints {
		if it.Enabled {
			enabledByID[it.ID] = it
			keepLive[it.ID] = true
		}
	}

	m.mu.Lock()
	for id, w := range m.workers {
		if _, ok := enabledByID[id]; !ok {
			w.cancel()
			closeClientIdle(w.client)
			delete(m.workers, id)
		}
	}
	m.mu.Unlock()

	m.live.RetainOnly(keepLive)

	for _, it := range enabledByID {
		m.stopWorker(it.ID)
		m.startWorkerLockedCheck(it)
	}
	if m.broker != nil {
		m.broker.Publish("live", "reconciled")
	}
}

func (m *Manager) stopWorker(id int64) {
	m.mu.Lock()
	if w, ok := m.workers[id]; ok {
		w.cancel()
		closeClientIdle(w.client)
		delete(m.workers, id)
	}
	m.mu.Unlock()
}

func (m *Manager) startWorkerLockedCheck(it store.Integration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runCtx == nil || m.runCtx.Err() != nil {
		return
	}
	if old, ok := m.workers[it.ID]; ok {
		old.cancel()
		closeClientIdle(old.client)
		delete(m.workers, it.ID)
	}
	m.nextGen++
	gen := m.nextGen
	wCtx, cancel := context.WithCancel(m.runCtx)
	w := &integrationWorker{
		id:         it.ID,
		generation: gen,
		cfg:        it,
		client:     newHTTPClient(it.InsecureTLS, 15*time.Second),
		cancel:     cancel,
		trigger:    make(chan struct{}, 1),
	}
	m.workers[it.ID] = w
	m.wg.Add(1)
	go m.runWorker(wCtx, w)
}

func (m *Manager) runWorker(ctx context.Context, w *integrationWorker) {
	defer m.wg.Done()
	defer closeClientIdle(w.client)

	interval := time.Duration(w.cfg.PollIntervalSec) * time.Second
	if interval < 5*time.Second {
		interval = m.interval
	}

	// Run initial sync immediately so dashboard/racks warm up promptly on start.
	if err := m.syncWorkerOnce(ctx, w); err != nil && ctx.Err() == nil {
		m.logger.Warn("integration sync failed", "integration", w.cfg.Name, "kind", w.cfg.Kind, "err", err)
	}

	// If the provider supports real-time push events, launch a supervised watcher tied to ctx.
	if sub, ok := m.providers[w.cfg.Kind].(EventSubscriber); ok {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			sub.WatchEvents(ctx, w.client, w.cfg, func() {
				select {
				case w.trigger <- struct{}{}:
				default:
				}
			})
		}()
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.syncWorkerOnce(ctx, w); err != nil && ctx.Err() == nil {
				m.logger.Warn("integration sync failed", "integration", w.cfg.Name, "kind", w.cfg.Kind, "err", err)
			}
		case <-w.trigger:
			if err := m.syncWorkerOnce(ctx, w); err != nil && ctx.Err() == nil {
				m.logger.Warn("integration manual sync failed", "integration", w.cfg.Name, "kind", w.cfg.Kind, "err", err)
			}
		}
	}
}

func (m *Manager) isCurrentWorker(id int64, gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.workers[id]
	return ok && w.generation == gen
}

func (m *Manager) syncWorkerOnce(ctx context.Context, w *integrationWorker) error {
	prov, ok := m.providers[w.cfg.Kind]
	if !ok {
		err := fmt.Errorf("unknown provider %q", w.cfg.Kind)
		m.live.MarkFailure(w.cfg.ID, w.cfg.SiteID, err)
		_ = m.store.SetIntegrationSyncStatus(ctx, w.cfg.ID, err.Error())
		return err
	}

	pollCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var prevPtr *IntegrationSnapshot
	if prevSnap, ok := m.live.Snapshot(w.cfg.ID); ok {
		prevPtr = &prevSnap
	}

	payload, err := prov.Poll(pollCtx, w.client, w.cfg, prevPtr)
	if !m.isCurrentWorker(w.cfg.ID, w.generation) {
		return nil // stale worker replaced or deleted mid-poll
	}
	if err != nil {
		m.live.MarkFailure(w.cfg.ID, w.cfg.SiteID, err)
		_ = m.store.SetIntegrationSyncStatus(ctx, w.cfg.ID, err.Error())
		if m.broker != nil {
			m.broker.Publish("live", fmt.Sprintf("integration:%d", w.cfg.ID))
		}
		return err
	}

	prev, next := m.live.ReplaceSuccess(w.cfg.ID, w.cfg.SiteID, payload)
	syncStatusErr := ""
	if len(payload.PartialErrors) > 0 {
		syncStatusErr = "partial: " + strings.Join(payload.PartialErrors, "; ")
		if len(syncStatusErr) > 300 {
			syncStatusErr = syncStatusErr[:300]
		}
	}
	_ = m.store.SetIntegrationSyncStatus(ctx, w.cfg.ID, syncStatusErr)

	m.mu.Lock()
	handler := m.onStateChange
	m.mu.Unlock()
	if handler != nil && prev != nil && prev.WarmedUp {
		handler(ctx, w.cfg, prev, next)
	}

	if m.broker != nil {
		m.broker.Publish("live", fmt.Sprintf("integration:%d", w.cfg.ID))
	}
	return nil
}

// SyncNow nudges a single integration worker to poll immediately.
func (m *Manager) SyncNow(id int64) {
	m.mu.Lock()
	w, ok := m.workers[id]
	m.mu.Unlock()
	if ok {
		select {
		case w.trigger <- struct{}{}:
		default:
		}
	}
}

// SyncAllNow nudges all active workers to poll immediately.
func (m *Manager) SyncAllNow() {
	m.mu.Lock()
	list := make([]*integrationWorker, 0, len(m.workers))
	for _, w := range m.workers {
		list = append(list, w)
	}
	m.mu.Unlock()
	for _, w := range list {
		select {
		case w.trigger <- struct{}{}:
		default:
		}
	}
}

// SyncOne executes one synchronous poll of it (used in tests and explicit one-shot syncs).
func (m *Manager) SyncOne(ctx context.Context, it store.Integration) error {
	prov, ok := m.providers[it.Kind]
	if !ok {
		err := fmt.Errorf("unknown provider %q", it.Kind)
		m.live.MarkFailure(it.ID, it.SiteID, err)
		_ = m.store.SetIntegrationSyncStatus(ctx, it.ID, err.Error())
		return err
	}

	client := m.clientFor(it)
	pollCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var prevPtr *IntegrationSnapshot
	if prevSnap, ok := m.live.Snapshot(it.ID); ok {
		prevPtr = &prevSnap
	}

	payload, err := prov.Poll(pollCtx, client, it, prevPtr)
	if err != nil {
		m.live.MarkFailure(it.ID, it.SiteID, err)
		_ = m.store.SetIntegrationSyncStatus(ctx, it.ID, err.Error())
		return err
	}
	prev, next := m.live.ReplaceSuccess(it.ID, it.SiteID, payload)
	syncErr := ""
	if len(payload.PartialErrors) > 0 {
		syncErr = "partial: " + strings.Join(payload.PartialErrors, "; ")
	}
	_ = m.store.SetIntegrationSyncStatus(ctx, it.ID, syncErr)

	m.mu.Lock()
	handler := m.onStateChange
	m.mu.Unlock()
	if handler != nil && prev != nil && prev.WarmedUp {
		handler(ctx, it, prev, next)
	}
	if m.broker != nil {
		m.broker.Publish("live", fmt.Sprintf("integration:%d", it.ID))
	}
	return nil
}

// TestConnection performs a read-only test poll against cfg without altering LiveStore.
func (m *Manager) TestConnection(ctx context.Context, cfg store.Integration) (store.SnapshotPayload, error) {
	prov, ok := m.providers[cfg.Kind]
	if !ok {
		return store.SnapshotPayload{}, fmt.Errorf("unknown provider %q", cfg.Kind)
	}
	client := newHTTPClient(cfg.InsecureTLS, 12*time.Second)
	defer closeClientIdle(client)

	testCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	return prov.Poll(testCtx, client, cfg, nil)
}

func (m *Manager) clientFor(it store.Integration) *http.Client {
	m.mu.Lock()
	if w, ok := m.workers[it.ID]; ok && w.client != nil {
		c := w.client
		m.mu.Unlock()
		return c
	}
	m.mu.Unlock()
	return newHTTPClient(it.InsecureTLS, 15*time.Second)
}

// ExecuteAction records durable audit intent BEFORE dispatching any infrastructure action,
// executes it via the bound provider (or Wake-on-LAN), and updates the audit row with the verified result.
func (m *Manager) ExecuteAction(ctx context.Context, actor string, integrationID int64, targetName string, req ActionRequest) (ActionResult, error) {
	if req.Action == "wol" {
		auditID, err := m.store.RecordAudit(ctx, actor, "wol", "device", targetName, fmt.Sprintf("dispatching Wake-on-LAN to %s", req.MAC), "pending")
		if err != nil {
			return ActionResult{Status: "error"}, fmt.Errorf("record audit intent: %w", err)
		}
		if err := SendWOL(req.MAC, req.BroadcastAddrs...); err != nil {
			_ = m.store.UpdateAudit(ctx, auditID, "error", err.Error())
			return ActionResult{Status: "error", Message: err.Error()}, err
		}
		msg := fmt.Sprintf("Wake-on-LAN magic packet sent to %s", req.MAC)
		_ = m.store.UpdateAudit(ctx, auditID, "ok", msg)
		return ActionResult{Status: "ok", Message: msg}, nil
	}

	it, err := m.store.GetIntegration(ctx, integrationID)
	if err != nil {
		return ActionResult{Status: "error"}, fmt.Errorf("load integration %d: %w", integrationID, err)
	}
	prov, ok := m.providers[it.Kind]
	if !ok {
		return ActionResult{Status: "error"}, fmt.Errorf("unsupported provider %q", it.Kind)
	}

	intentDetail := fmt.Sprintf("dispatching %s on %s", req.Action, targetName)
	auditID, err := m.store.RecordAudit(ctx, actor, req.Action, it.Kind, targetName, intentDetail, "pending")
	if err != nil {
		return ActionResult{Status: "error"}, fmt.Errorf("record audit intent: %w", err)
	}

	actCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	client := m.clientFor(it)
	res, err := prov.ExecuteAction(actCtx, client, it, req)
	if err != nil {
		detail := err.Error()
		if res.Message != "" {
			detail = res.Message
		}
		_ = m.store.UpdateAudit(ctx, auditID, "error", detail)
		return ActionResult{Status: "error", Message: detail, TaskID: res.TaskID}, err
	}

	status := res.Status
	if status == "" {
		status = "ok"
	}
	_ = m.store.UpdateAudit(ctx, auditID, status, res.Message)

	// Refresh live state asynchronously if worker is running, or synchronously if not (e.g. unit tests).
	m.mu.Lock()
	_, hasWorker := m.workers[it.ID]
	m.mu.Unlock()
	if hasWorker {
		m.SyncNow(it.ID)
	} else {
		_ = m.SyncOne(ctx, it)
	}
	return res, nil
}
