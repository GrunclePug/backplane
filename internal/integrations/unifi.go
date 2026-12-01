package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// UniFiProvider talks to the official UniFi Network Integration API v1.
type UniFiProvider struct{}

func unifiAPIBase(baseURL string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		return ""
	}
	if strings.Contains(b, "/integration/v1") {
		return b
	}
	return b + "/proxy/network/integration/v1"
}

func (u *UniFiProvider) doJSON(ctx context.Context, client *http.Client, cfg store.Integration, method, path string, body any, out any) error {
	base := unifiAPIBase(cfg.BaseURL)
	if base == "" {
		return errors.New("UniFi base URL is required")
	}
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal unifi request: %w", err)
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reqBody)
	if err != nil {
		return fmt.Errorf("create unifi request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("X-API-Key", cfg.APIKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("unifi %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("read unifi response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return fmt.Errorf("unifi %s %s returned %d: %s", method, path, resp.StatusCode, msg)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode unifi %s: %w", path, err)
		}
	}
	return nil
}

type unifiListResp[T any] struct {
	Data []T `json:"data"`
}

type unifiSite struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type unifiDeviceSummary struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Model           string `json:"model"`
	MACAddress      string `json:"macAddress"`
	IPAddress       string `json:"ipAddress"`
	State           string `json:"state"`
	FirmwareVersion string `json:"firmwareVersion"`
}

type unifiDeviceDetail struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Model           string `json:"model"`
	MACAddress      string `json:"macAddress"`
	IPAddress       string `json:"ipAddress"`
	State           string `json:"state"`
	FirmwareVersion string `json:"firmwareVersion"`
	Interfaces      struct {
		Ports []unifiPort `json:"ports"`
	} `json:"interfaces"`
}

type unifiPort struct {
	Idx          int    `json:"idx"`
	State        string `json:"state"`
	Connector    string `json:"connector"`
	MaxSpeedMbps int    `json:"maxSpeedMbps"`
	SpeedMbps    int    `json:"speedMbps"`
	PoE          *struct {
		Standard string  `json:"standard"`
		Type     int     `json:"type"`
		Enabled  bool    `json:"enabled"`
		State    string  `json:"state"`
		PowerW   float64 `json:"powerWatts"`
	} `json:"poe"`
}

type unifiStats struct {
	UptimeSec            int64   `json:"uptimeSec"`
	CPUUtilizationPct    float64 `json:"cpuUtilizationPct"`
	MemoryUtilizationPct float64 `json:"memoryUtilizationPct"`
	Uplink               *struct {
		TxRateBps int64 `json:"txRateBps"`
		RxRateBps int64 `json:"rxRateBps"`
	} `json:"uplink"`
}

type unifiClient struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Hostname       string `json:"hostname"`
	Type           string `json:"type"` // WIRED, WIRELESS
	MACAddress     string `json:"macAddress"`
	IPAddress      string `json:"ipAddress"`
	UplinkDeviceID string `json:"uplinkDeviceId"`
	UplinkPortIdx  int    `json:"uplinkPortIdx"`
}

func (u *UniFiProvider) resolveSiteID(ctx context.Context, client *http.Client, cfg store.Integration) (string, error) {
	if strings.TrimSpace(cfg.SiteRef) != "" {
		return strings.TrimSpace(cfg.SiteRef), nil
	}
	var resp unifiListResp[unifiSite]
	if err := u.doJSON(ctx, client, cfg, http.MethodGet, "/sites?limit=50", nil, &resp); err != nil {
		return "", err
	}
	if len(resp.Data) == 0 {
		return "", errors.New("UniFi controller returned no sites")
	}
	return resp.Data[0].ID, nil
}

// Poll fetches adopted devices, per-port status/PoE, device statistics, and clients from UniFi v1.
func (u *UniFiProvider) Poll(ctx context.Context, cfg store.Integration) (store.SnapshotPayload, error) {
	client := newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	siteID, err := u.resolveSiteID(ctx, client, cfg)
	if err != nil {
		return store.SnapshotPayload{}, err
	}
	escSite := url.PathEscape(siteID)

	var devResp unifiListResp[unifiDeviceSummary]
	if err := u.doJSON(ctx, client, cfg, http.MethodGet, "/sites/"+escSite+"/devices?limit=200", nil, &devResp); err != nil {
		return store.SnapshotPayload{}, err
	}

	// Clients are best-effort so device telemetry still lands if client pagination fails.
	var clientResp unifiListResp[unifiClient]
	_ = u.doJSON(ctx, client, cfg, http.MethodGet, "/sites/"+escSite+"/clients?limit=500", nil, &clientResp)

	type portClientKey struct {
		devID   string
		portIdx int
	}
	clientByPort := make(map[portClientKey]unifiClient)
	var snap store.SnapshotPayload

	for _, c := range clientResp.Data {
		name := c.Name
		if name == "" {
			name = c.Hostname
		}
		if name == "" {
			name = c.MACAddress
		}
		connType := "wired"
		if strings.EqualFold(c.Type, "WIRELESS") {
			connType = "wireless"
		}
		snap.Clients = append(snap.Clients, store.LiveClient{
			IntegrationID:  cfg.ID,
			ClientID:       c.ID,
			Name:           name,
			Hostname:       c.Hostname,
			MAC:            strings.ToLower(c.MACAddress),
			IP:             c.IPAddress,
			ConnectionType: connType,
			UplinkDeviceID: c.UplinkDeviceID,
			UplinkPortIdx:  c.UplinkPortIdx,
		})
		if c.UplinkDeviceID != "" && c.UplinkPortIdx > 0 {
			clientByPort[portClientKey{c.UplinkDeviceID, c.UplinkPortIdx}] = c
		}
	}

	for _, d := range devResp.Data {
		escDev := url.PathEscape(d.ID)
		var detail unifiDeviceDetail
		_ = u.doJSON(ctx, client, cfg, http.MethodGet, "/sites/"+escSite+"/devices/"+escDev, nil, &detail)

		var stats unifiStats
		_ = u.doJSON(ctx, client, cfg, http.MethodGet, "/sites/"+escSite+"/devices/"+escDev+"/statistics/latest", nil, &stats)

		var poeTotal float64
		for _, p := range detail.Interfaces.Ports {
			lp := store.LivePort{
				IntegrationID:    cfg.ID,
				DeviceExternalID: d.ID,
				PortIdx:          p.Idx,
				Name:             fmt.Sprintf("Port %d", p.Idx),
				Connector:        strings.ToUpper(p.Connector),
				State:            strings.ToUpper(p.State),
				SpeedMbps:        p.SpeedMbps,
				MaxSpeedMbps:     p.MaxSpeedMbps,
			}
			if lp.Connector == "" {
				lp.Connector = "RJ45"
			}
			if lp.State == "" {
				lp.State = "DOWN"
			}
			if p.PoE != nil {
				lp.PoEEnabled = p.PoE.Enabled
				lp.PoEActive = strings.EqualFold(p.PoE.State, "UP") || p.PoE.PowerW > 0
				lp.PoEPowerW = p.PoE.PowerW
				lp.PoEStandard = p.PoE.Standard
				poeTotal += p.PoE.PowerW
			}
			if c, ok := clientByPort[portClientKey{d.ID, p.Idx}]; ok {
				lp.ConnectedClientName = c.Name
				if lp.ConnectedClientName == "" {
					lp.ConnectedClientName = c.Hostname
				}
				lp.ConnectedClientIP = c.IPAddress
				lp.ConnectedClientMAC = strings.ToLower(c.MACAddress)
			}
			snap.Ports = append(snap.Ports, lp)
		}

		var txBps, rxBps int64
		if stats.Uplink != nil {
			txBps = stats.Uplink.TxRateBps
			rxBps = stats.Uplink.RxRateBps
		}

		snap.Devices = append(snap.Devices, store.LiveDevice{
			IntegrationID: cfg.ID,
			ExternalID:    d.ID,
			Name:          d.Name,
			Model:         d.Model,
			Kind:          "unifi_device",
			MAC:           strings.ToLower(d.MACAddress),
			IP:            d.IPAddress,
			State:         normalizeUniFiState(d.State),
			Firmware:      d.FirmwareVersion,
			UptimeSec:     stats.UptimeSec,
			CPUPct:        stats.CPUUtilizationPct,
			MemPct:        stats.MemoryUtilizationPct,
			PoETotalW:     poeTotal,
			UplinkTxBps:   txBps,
			UplinkRxBps:   rxBps,
		})
	}

	return snap, nil
}

// ExecuteAction runs UniFi v1 port power-cycle or device restart actions.
func (u *UniFiProvider) ExecuteAction(ctx context.Context, cfg store.Integration, req ActionRequest) (string, error) {
	client := newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	siteID, err := u.resolveSiteID(ctx, client, cfg)
	if err != nil {
		return "", err
	}
	escSite := url.PathEscape(siteID)
	escDev := url.PathEscape(req.ExternalID)

	switch req.Action {
	case "power_cycle_port":
		if req.ExternalID == "" || req.PortIdx < 1 {
			return "", errors.New("device ID and port index are required for PoE power cycle")
		}
		path := fmt.Sprintf("/sites/%s/devices/%s/interfaces/ports/%d/actions", escSite, escDev, req.PortIdx)
		if err := u.doJSON(ctx, client, cfg, http.MethodPost, path, map[string]string{"action": "POWER_CYCLE"}, nil); err != nil {
			return "", err
		}
		return fmt.Sprintf("PoE power cycle triggered on port %d", req.PortIdx), nil

	case "restart_device":
		if req.ExternalID == "" {
			return "", errors.New("device ID is required for restart")
		}
		path := fmt.Sprintf("/sites/%s/devices/%s/actions", escSite, escDev)
		if err := u.doJSON(ctx, client, cfg, http.MethodPost, path, map[string]string{"action": "RESTART"}, nil); err != nil {
			return "", err
		}
		return "Device restart triggered via UniFi API", nil

	default:
		return "", fmt.Errorf("unsupported UniFi action %q", req.Action)
	}
}

func normalizeUniFiState(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "ONLINE", "CONNECTED":
		return "online"
	case "OFFLINE", "DISCONNECTED":
		return "offline"
	case "ADOPTING", "PROVISIONING", "UPDATING":
		return "adopting"
	default:
		if s == "" {
			return "unknown"
		}
		return strings.ToLower(s)
	}
}
