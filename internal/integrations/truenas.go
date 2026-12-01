package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// TrueNASProvider polls the TrueNAS REST API v2.0 for host info, ZFS pools, and alerts.
type TrueNASProvider struct{}

func (t *TrueNASProvider) doJSON(ctx context.Context, client *http.Client, cfg store.Integration, path string, out any) error {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return errors.New("TrueNAS base URL is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v2.0"+path, nil)
	if err != nil {
		return fmt.Errorf("create truenas request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(cfg.APIKey))
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("truenas GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read truenas response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("truenas GET %s returned %d", path, resp.StatusCode)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode truenas %s: %w", path, err)
		}
	}
	return nil
}

type tnSystemInfo struct {
	Hostname      string  `json:"hostname"`
	Version       string  `json:"version"`
	UptimeSeconds float64 `json:"uptime_seconds"`
	PhysMem       int64   `json:"physmem"`
}

type tnPool struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Healthy   bool   `json:"healthy"`
	Allocated int64  `json:"allocated"`
	Size      int64  `json:"size"`
}

type tnAlert struct {
	Level     string `json:"level"`
	Dismissed bool   `json:"dismissed"`
}

// Poll fetches TrueNAS host telemetry, ZFS pool health/usage, and active alert counts.
func (t *TrueNASProvider) Poll(ctx context.Context, cfg store.Integration) (store.SnapshotPayload, error) {
	client := newHTTPClient(cfg.InsecureTLS, 15*time.Second)

	var sys tnSystemInfo
	if err := t.doJSON(ctx, client, cfg, "/system/info", &sys); err != nil {
		return store.SnapshotPayload{}, err
	}

	var pools []tnPool
	_ = t.doJSON(ctx, client, cfg, "/pool", &pools)

	var alerts []tnAlert
	_ = t.doJSON(ctx, client, cfg, "/alert/list", &alerts)

	activeAlerts := 0
	for _, a := range alerts {
		if !a.Dismissed {
			activeAlerts++
		}
	}

	hostID := sys.Hostname
	if hostID == "" {
		hostID = "truenas"
	}
	state := "online"
	for _, pl := range pools {
		if !pl.Healthy || !strings.EqualFold(pl.Status, "ONLINE") {
			state = "degraded"
		}
	}

	var snap store.SnapshotPayload
	snap.Devices = append(snap.Devices, store.LiveDevice{
		IntegrationID: cfg.ID,
		ExternalID:    hostID,
		Name:          hostID,
		Model:         "TrueNAS",
		Kind:          "truenas_host",
		State:         state,
		Firmware:      sys.Version,
		UptimeSec:     int64(sys.UptimeSeconds),
	})

	for _, pl := range pools {
		snap.Pools = append(snap.Pools, store.LivePool{
			IntegrationID: cfg.ID,
			PoolName:      pl.Name,
			Status:        pl.Status,
			Healthy:       pl.Healthy,
			UsedBytes:     pl.Allocated,
			TotalBytes:    pl.Size,
			AlertsCount:   activeAlerts,
		})
	}
	return snap, nil
}

// ExecuteAction is intentionally read-only for TrueNAS to protect ZFS storage pools.
func (t *TrueNASProvider) ExecuteAction(_ context.Context, _ store.Integration, req ActionRequest) (string, error) {
	return "", fmt.Errorf("TrueNAS integration is read-only (action %q not supported)", req.Action)
}
