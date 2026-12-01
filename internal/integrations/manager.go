package integrations

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/store"
)

// Manager schedules background polling for configured integrations and dispatches live control actions.
type Manager struct {
	store     *store.Store
	broker    *events.Broker
	logger    *slog.Logger
	interval  time.Duration
	providers map[string]Provider

	mu       sync.Mutex
	lastPoll map[int64]time.Time
}

// NewManager constructs an integration Manager with all built-in providers registered.
func NewManager(st *store.Store, broker *events.Broker, logger *slog.Logger, defaultInterval time.Duration) *Manager {
	if defaultInterval < 2*time.Second {
		defaultInterval = 15 * time.Second
	}
	return &Manager{
		store:    st,
		broker:   broker,
		logger:   logger,
		interval: defaultInterval,
		providers: map[string]Provider{
			"unifi":   &UniFiProvider{},
			"proxmox": &ProxmoxProvider{},
			"truenas": &TrueNASProvider{},
			"demo":    NewDemoProvider(),
		},
		lastPoll: make(map[int64]time.Time),
	}
}

// Start runs the background polling loop until ctx is canceled.
func (m *Manager) Start(ctx context.Context) {
	m.SyncAll(ctx, true)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.SyncAll(ctx, false)
		}
	}
}

// SyncAll polls every enabled integration that is due (or all when force is true).
func (m *Manager) SyncAll(ctx context.Context, force bool) {
	ints, err := m.store.ListIntegrations(ctx)
	if err != nil {
		m.logger.Error("list integrations for poll", "err", err)
		return
	}
	now := time.Now()
	for _, it := range ints {
		if !it.Enabled {
			continue
		}
		interval := time.Duration(it.PollIntervalSec) * time.Second
		if interval < 5*time.Second {
			interval = m.interval
		}
		m.mu.Lock()
		due := force || now.Sub(m.lastPoll[it.ID]) >= interval
		if due {
			m.lastPoll[it.ID] = now
		}
		m.mu.Unlock()
		if !due {
			continue
		}
		if err := m.SyncOne(ctx, it); err != nil {
			m.logger.Warn("integration sync failed", "integration", it.Name, "kind", it.Kind, "err", err)
		}
	}
}

// SyncOne immediately polls a single integration and persists its normalized snapshot.
func (m *Manager) SyncOne(ctx context.Context, it store.Integration) error {
	prov, ok := m.providers[it.Kind]
	if !ok {
		err := fmt.Errorf("unknown provider %q", it.Kind)
		_ = m.store.SetIntegrationSyncStatus(ctx, it.ID, err.Error())
		return err
	}
	pollCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	snap, err := prov.Poll(pollCtx, it)
	if err != nil {
		_ = m.store.SetIntegrationSyncStatus(ctx, it.ID, err.Error())
		return err
	}
	if err := m.store.ReplaceIntegrationSnapshot(ctx, it.ID, snap); err != nil {
		return err
	}
	if m.broker != nil {
		m.broker.Publish("live", fmt.Sprintf("integration:%d", it.ID))
	}
	return nil
}

// ExecuteAction runs an audited live control action against a device's bound integration or Wake-on-LAN.
func (m *Manager) ExecuteAction(ctx context.Context, actor string, integrationID int64, targetName string, req ActionRequest) (string, error) {
	if req.Action == "wol" {
		if err := SendWOL(req.MAC, ""); err != nil {
			_ = m.store.RecordAudit(ctx, actor, "wol", "device", targetName, err.Error(), "error")
			return "", err
		}
		msg := fmt.Sprintf("Wake-on-LAN magic packet sent to %s", req.MAC)
		_ = m.store.RecordAudit(ctx, actor, "wol", "device", targetName, msg, "ok")
		return msg, nil
	}

	it, err := m.store.GetIntegration(ctx, integrationID)
	if err != nil {
		return "", fmt.Errorf("load integration %d: %w", integrationID, err)
	}
	prov, ok := m.providers[it.Kind]
	if !ok {
		return "", fmt.Errorf("unsupported provider %q", it.Kind)
	}

	actCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	msg, err := prov.ExecuteAction(actCtx, it, req)
	if err != nil {
		_ = m.store.RecordAudit(ctx, actor, req.Action, it.Kind, targetName, err.Error(), "error")
		return "", err
	}
	_ = m.store.RecordAudit(ctx, actor, req.Action, it.Kind, targetName, msg, "ok")
	// Refresh snapshot immediately so UI/kiosk views show updated state.
	_ = m.SyncOne(ctx, it)
	return msg, nil
}
