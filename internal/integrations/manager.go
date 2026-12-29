package integrations

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/store"
)

// PollFunc is called after every poll, failed ones included, with the snapshot it left
// behind, letting the monitor open and resolve incidents. snap.Failures is 0 after a
// successful poll.
type PollFunc func(ctx context.Context, integration store.Integration, snap IntegrationSnapshot)

type integrationWorker struct {
	id         int64
	generation uint64
	cfg        store.Integration
	client     *http.Client
	cancel     context.CancelFunc
	trigger    chan struct{}
	updates    *updateWatch // nil unless the provider reports updates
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

	mu         sync.Mutex
	runCtx     context.Context
	nextGen    uint64
	workers    map[int64]*integrationWorker
	hwSigByDev map[int64]string
	wg         sync.WaitGroup
	onPoll     PollFunc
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
			"pihole":     &PiholeProvider{},
			"demo":       NewDemoProvider(),
		},
		workers:    make(map[int64]*integrationWorker),
		hwSigByDev: make(map[int64]string),
	}
}

// Live returns the in-memory live telemetry store managed by this Manager.
func (m *Manager) Live() *LiveStore {
	return m.live
}

// SetPollHandler registers the observer that turns poll results into alerts.
func (m *Manager) SetPollHandler(fn PollFunc) {
	m.mu.Lock()
	m.onPoll = fn
	m.mu.Unlock()
}

func (m *Manager) reportPoll(ctx context.Context, it store.Integration, snap IntegrationSnapshot) {
	m.mu.Lock()
	handler := m.onPoll
	m.mu.Unlock()
	if handler != nil {
		handler(ctx, it, snap)
	}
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
		// The page shows the stored time once the live data is gone.
		if snap, ok := m.live.Snapshot(id); ok && !snap.LastSuccessAt.IsZero() {
			_ = m.store.SetIntegrationLastSync(ctx, id, snap.LastSuccessAt)
		}
		m.live.Delete(id)
		if m.broker != nil {
			m.broker.Publish("live", fmt.Sprintf("integration:%d", id))
		}
		return
	}
	m.restartWorker(it)
}

// restartWorker polls an integration with the settings it has now. If those lead somewhere else, what was read
// before says nothing about it.
func (m *Manager) restartWorker(it store.Integration) {
	m.mu.Lock()
	old := m.workers[it.ID]
	m.mu.Unlock()
	m.stopWorker(it.ID)
	if old != nil && (old.cfg.Kind != it.Kind || old.cfg.BaseURL != it.BaseURL || old.cfg.SiteRef != it.SiteRef) {
		m.live.Delete(it.ID)
	}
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
	clear(m.hwSigByDev)
	m.mu.Unlock()

	m.live.RetainOnly(keepLive)

	for _, it := range enabledByID {
		m.restartWorker(it)
	}
	if m.broker != nil {
		m.broker.Publish("live", "reconciled")
	}
}

func (m *Manager) stopWorker(id int64) {
	m.mu.Lock()
	w, ok := m.workers[id]
	if ok {
		w.cancel()
		closeClientIdle(w.client)
		delete(m.workers, id)
	}
	m.mu.Unlock()
	if ok && w.updates != nil && m.broker != nil {
		m.broker.Publish("fleet", fmt.Sprintf("integration:%d:updates", id)) // its systems left the home page
	}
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
		updates:    newUpdateWatch(wCtx, m.providers[it.Kind], it),
	}
	m.workers[it.ID] = w
	m.wg.Add(1)
	go m.runWorker(wCtx, w)
	if w.updates != nil {
		m.wg.Go(func() { m.watchUpdates(w) })
	}
}

func (m *Manager) runWorker(ctx context.Context, w *integrationWorker) {
	defer m.wg.Done()
	defer m.release(ctx, w.cfg.Kind, w.client)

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
	defer m.announceUpdates(w) // a poll can show that an answer about updates no longer counts
	prov, ok := m.providers[w.cfg.Kind]
	if !ok {
		err := fmt.Errorf("unknown provider %q", w.cfg.Kind)
		snap := m.live.MarkFailure(w.cfg.ID, w.cfg.SiteID, err)
		_ = m.store.SetIntegrationSyncStatus(ctx, w.cfg.ID, snap.LastSuccessAt, err.Error())
		m.reportPoll(ctx, w.cfg, snap)
		return err
	}

	pollCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var prevPtr *IntegrationSnapshot
	if prevSnap, ok := m.live.Snapshot(w.cfg.ID); ok {
		prevPtr = &prevSnap
	}

	payload, err := prov.Poll(pollCtx, w.client, w.cfg, prevPtr)
	err = safeReason(w.cfg, err)
	if !m.isCurrentWorker(w.cfg.ID, w.generation) {
		return nil // stale worker replaced or deleted mid-poll
	}
	if err != nil {
		snap := m.live.MarkFailure(w.cfg.ID, w.cfg.SiteID, err)
		_ = m.store.SetIntegrationSyncStatus(ctx, w.cfg.ID, snap.LastSuccessAt, err.Error())
		m.reportPoll(ctx, w.cfg, snap)
		if m.broker != nil {
			m.broker.Publish("live", fmt.Sprintf("integration:%d", w.cfg.ID))
		}
		return err
	}

	_, next := m.live.ReplaceSuccess(w.cfg.ID, w.cfg.SiteID, payload)
	m.reconcileIntegrationHardware(ctx, w.cfg.ID, next)
	syncStatusErr := ""
	if len(payload.PartialErrors) > 0 {
		syncStatusErr = "partial: " + strings.Join(payload.PartialErrors, "; ")
		if len(syncStatusErr) > 300 {
			syncStatusErr = syncStatusErr[:300]
		}
	}
	_ = m.store.SetIntegrationSyncStatus(ctx, w.cfg.ID, next.LastSuccessAt, syncStatusErr)

	m.reportPoll(ctx, w.cfg, next)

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
		snap := m.live.MarkFailure(it.ID, it.SiteID, err)
		_ = m.store.SetIntegrationSyncStatus(ctx, it.ID, snap.LastSuccessAt, err.Error())
		m.reportPoll(ctx, it, snap)
		return err
	}

	client, own := m.clientFor(it)
	if own {
		defer m.release(ctx, it.Kind, client)
	}
	pollCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var prevPtr *IntegrationSnapshot
	if prevSnap, ok := m.live.Snapshot(it.ID); ok {
		prevPtr = &prevSnap
	}

	payload, err := prov.Poll(pollCtx, client, it, prevPtr)
	err = safeReason(it, err)
	if err != nil {
		snap := m.live.MarkFailure(it.ID, it.SiteID, err)
		_ = m.store.SetIntegrationSyncStatus(ctx, it.ID, snap.LastSuccessAt, err.Error())
		m.reportPoll(ctx, it, snap)
		return err
	}
	_, next := m.live.ReplaceSuccess(it.ID, it.SiteID, payload)
	m.reconcileIntegrationHardware(ctx, it.ID, next)
	syncErr := ""
	if len(payload.PartialErrors) > 0 {
		syncErr = "partial: " + strings.Join(payload.PartialErrors, "; ")
	}
	_ = m.store.SetIntegrationSyncStatus(ctx, it.ID, next.LastSuccessAt, syncErr)

	m.reportPoll(ctx, it, next)
	if m.broker != nil {
		m.broker.Publish("live", fmt.Sprintf("integration:%d", it.ID))
	}
	return nil
}

// SyncBoundDeviceHardware reconciles a single live-bound device's persisted ports and drives
// immediately from the latest in-memory live snapshot (used on mount, re-bind, and manual sync).
func (m *Manager) SyncBoundDeviceHardware(ctx context.Context, dev store.Device, includePorts bool) (portsCount, drivesCount int, changed bool, err error) {
	if m.store == nil || dev.IntegrationID == nil || dev.ExternalID == "" {
		return 0, 0, false, nil
	}
	rk, rerr := m.store.GetRack(ctx, dev.RackID)
	if rerr != nil {
		return 0, 0, false, rerr
	}
	if rk.IsBlueprint() {
		return 0, 0, false, nil
	}
	intID := *dev.IntegrationID
	if err := m.store.AddLiveOutlets(ctx, dev.ID, m.live.ListOutletsForDevice(intID, dev.ExternalID)); err != nil {
		return 0, 0, false, err
	}
	var ports []store.LivePort
	if includePorts {
		if pm := m.live.ListPortsForDevice(intID, dev.ExternalID); len(pm) > 0 {
			ports = sortedPortsFromMap(pm)
		}
	}
	drives := m.live.ListDrivesForDevice(intID, dev.ExternalID)
	changed, err = m.store.SyncDeviceHardwareFromLive(ctx, dev.ID, ports, drives, includePorts)
	if err != nil {
		return 0, 0, false, err
	}
	sig := hardwareSignature(intID, dev.ExternalID, includePorts, ports, drives)
	m.mu.Lock()
	if m.hwSigByDev == nil {
		m.hwSigByDev = make(map[int64]string)
	}
	m.hwSigByDev[dev.ID] = sig
	m.mu.Unlock()
	return len(ports), len(drives), changed, nil
}

// InvalidateHardwareCache clears the cached hardware signature for deviceID so the next poll re-checks SQLite.
func (m *Manager) InvalidateHardwareCache(deviceID int64) {
	m.mu.Lock()
	delete(m.hwSigByDev, deviceID)
	m.mu.Unlock()
}

func (m *Manager) reconcileIntegrationHardware(ctx context.Context, integrationID int64, snap IntegrationSnapshot) {
	if m.store == nil {
		return
	}
	bound, err := m.store.ListBoundDevicesByIntegration(ctx, integrationID)
	if err != nil || len(bound) == 0 {
		return
	}
	for _, dev := range bound {
		if err := m.store.AddLiveOutlets(ctx, dev.ID, snap.OutletsByDev[dev.ExternalID]); err != nil && m.logger != nil {
			m.logger.Warn("adding live outlets failed", "device", dev.Name, "err", err)
		}
		ld, hasLD := snap.DevicesByExt[dev.ExternalID]
		syncPorts := dev.Category == "server" || dev.Category == "nas" || (hasLD && (ld.ProductLine == "server" || ld.ProductLine == "nas"))
		var ports []store.LivePort
		if syncPorts {
			if pm := snap.PortsByDev[dev.ExternalID]; len(pm) > 0 {
				ports = sortedPortsFromMap(pm)
			}
		}
		drives := snap.DrivesByDev[dev.ExternalID]
		if len(ports) == 0 && len(drives) == 0 {
			continue
		}
		sig := hardwareSignature(integrationID, dev.ExternalID, syncPorts, ports, drives)
		m.mu.Lock()
		same := m.hwSigByDev[dev.ID] == sig
		m.mu.Unlock()
		if same {
			continue
		}
		changed, syncErr := m.store.SyncDeviceHardwareFromLive(ctx, dev.ID, ports, drives, syncPorts)
		if syncErr != nil {
			if m.logger != nil {
				m.logger.Warn("auto-sync device hardware failed", "device", dev.Name, "err", syncErr)
			}
			continue
		}
		m.mu.Lock()
		if m.hwSigByDev == nil {
			m.hwSigByDev = make(map[int64]string)
		}
		m.hwSigByDev[dev.ID] = sig
		m.mu.Unlock()
		if changed && m.logger != nil {
			m.logger.Info("auto-synced device hardware from live integration", "device", dev.Name, "ports", len(ports), "drives", len(drives))
		}
	}
}

func sortedPortsFromMap(pm map[int]store.LivePort) []store.LivePort {
	out := make([]store.LivePort, 0, len(pm))
	for _, p := range pm {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b store.LivePort) int {
		return cmp.Compare(a.PortIdx, b.PortIdx)
	})
	return out
}

func hardwareSignature(intID int64, extID string, syncPorts bool, ports []store.LivePort, drives []store.LiveDrive) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d|%s|%t|", intID, extID, syncPorts)
	for _, p := range ports {
		fmt.Fprintf(&b, "P:%d:%s:%s:%d:%t;", p.PortIdx, p.Name, store.ConnectorToPortKind(p.Connector), max(p.MaxSpeedMbps, p.SpeedMbps), p.PoEEnabled || p.PoEActive)
	}
	for _, d := range drives {
		fmt.Fprintf(&b, "D:%d:%s:%s:%s:%s:%s:%d:%d:%s;", d.SlotIdx, d.Name, d.DriveType, d.Model, d.Serial, d.Interface, d.SizeBytes, d.RPM, d.Pool)
	}
	return b.String()
}

// TestConnection performs a read-only test poll against cfg without altering LiveStore.
func (m *Manager) TestConnection(ctx context.Context, cfg store.Integration) (store.SnapshotPayload, error) {
	prov, ok := m.providers[cfg.Kind]
	if !ok {
		return store.SnapshotPayload{}, fmt.Errorf("unknown provider %q", cfg.Kind)
	}
	if cfg.Kind == "unifi" {
		// A kept session would hide credentials that stopped working, so a test logs in itself.
		prov = &UniFiProvider{}
	}
	client := newHTTPClient(cfg.InsecureTLS, 12*time.Second)
	defer m.release(ctx, cfg.Kind, client)

	testCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	payload, err := prov.Poll(testCtx, client, cfg, nil)
	return payload, safeReason(cfg, err)
}

// safeReason is why a source failed, without anything that could be a part of a password in its
// address. Every error of a provider passes through here before it is shown, stored or logged.
func safeReason(it store.Integration, err error) error {
	raw := strings.TrimSpace(it.BaseURL)
	if err == nil || raw == "" {
		return err
	}
	if !strings.Contains(raw, "://") {
		switch it.Kind {
		case "prometheus": // adds it on its own
			raw = "http://" + raw
		case "pihole": // so does this one
			raw = "https://" + raw
		case "unifi", "proxmox", "truenas":
			return errors.New("the address has to start with https://")
		default: // SNMP takes a bare host and refuses anything else
			return err
		}
	}
	return store.SafeReason(raw, err)
}

// refusal is what a system says about a request that it refused. If the answer repeats how the request
// signed in, as a proxy with a page for debugging does, it is left out. That is looked for before the text
// is cut to length, which could leave a part of a key.
func refusal(resp *http.Response, body []byte) string {
	req, text := resp.Request, strings.TrimSpace(string(body))
	text = text[:min(len(text), 4096)] // far more than is shown
	// "Basic KEY==" and "PVEAPIToken=USER!NAME=KEY"
	auth := strings.TrimRight(req.Header.Get("Authorization"), "=")
	_, password, _ := req.BasicAuth() // of an address with a sign-in
	secrets := []string{req.Header.Get("X-API-Key"), req.Header.Get("X-Csrf-Token"), auth[strings.LastIndexAny(auth, " =")+1:], password}
	for _, c := range req.Cookies() {
		if len(c.Value) >= 8 { // a load balancer adds short ones, which are no secret
			secrets = append(secrets, c.Value)
		}
	}
	if repeats(text+html.UnescapeString(text), secrets...) {
		return hiddenAnswer
	}
	return shorten(text)
}

const hiddenAnswer = "the answer isn't shown, because it repeats the key or password"

// repeats reports whether text holds one of the secrets. Eight characters in a row are enough, because
// a page may cut a long one short or escape some of its characters. A shorter one counts as a whole.
func repeats(text string, secrets ...string) bool {
	for _, secret := range secrets {
		n := min(len(secret), 8)
		for i := 0; n > 0 && i+n <= len(secret); i++ {
			if strings.Contains(text, secret[i:i+n]) {
				return true
			}
		}
	}
	return false
}

// clientFor returns the client of the integration's worker. Without a worker, or if the client
// has a session that ends with the worker, it returns a new one that the caller has to release.
func (m *Manager) clientFor(it store.Integration) (client *http.Client, own bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, keepsSession := m.providers[it.Kind].(SessionKeeper)
	if w, ok := m.workers[it.ID]; ok && w.client != nil && !keepsSession {
		return w.client, false
	}
	return newHTTPClient(it.InsecureTLS, 15*time.Second), true
}

// release ends the session that a client may have and closes its idle connections.
func (m *Manager) release(ctx context.Context, kind string, client *http.Client) {
	if keeper, ok := m.providers[kind].(SessionKeeper); ok {
		keeper.Logout(ctx, client)
	}
	closeClientIdle(client)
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

	client, own := m.clientFor(it)
	if own {
		defer m.release(ctx, it.Kind, client)
	}
	res, err := prov.ExecuteAction(actCtx, client, it, req)
	err = safeReason(it, err)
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
	// A power cycle is only accepted by now: the outlet still goes off, and comes back when the controller gets to it.
	if (req.Action == "toggle_outlet" || req.Action == "power_cycle_outlet") && status == "ok" {
		m.live.SetOutlet(it.ID, req.ExternalID, req.OutletIdx, req.Action == "toggle_outlet" && req.Enable)
	}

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
