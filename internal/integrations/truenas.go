package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
)

// TrueNASProvider polls TrueNAS SCALE 25.04+/25.10+ over the WebSocket JSON-RPC 2.0 API (/api/current).
type TrueNASProvider struct{}

func truenasWSURL(baseURL string) (string, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return "", errors.New("truenas base URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid truenas URL %q: %w", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		return "", errors.New("truenas requires https:// or wss:// (plain HTTP/WS is refused because TrueNAS 25.04+ revokes plaintext API keys)")
	default:
		return "", fmt.Errorf("unsupported truenas URL scheme %q (use https:// or wss://)", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("truenas URL host is required")
	}
	path := strings.TrimRight(u.Path, "/")
	switch {
	case path == "", path == "/api/v2.0":
		u.Path = "/api/current"
	case strings.HasSuffix(path, "/api/current"), strings.Contains(path, "/api/v25"), strings.Contains(path, "/api/v26"):
		u.Path = path
	default:
		u.Path = path + "/api/current"
	}
	return u.String(), nil
}

type jsonRPCReq struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type jsonRPCResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *jsonRPCError   `json:"error"`
}

type jsonRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *jsonRPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

func truenasRPCCall(ctx context.Context, ws *wsConn, id int, method string, params any, out any) error {
	if params == nil {
		params = []any{}
	}
	reqBytes, err := json.Marshal(jsonRPCReq{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return fmt.Errorf("marshal truenas %s: %w", method, err)
	}
	if err := ws.WriteText(ctx, reqBytes); err != nil {
		return fmt.Errorf("send truenas %s: %w", method, err)
	}

	wantID := fmt.Sprintf("%d", id)
	for {
		raw, err := ws.ReadText(ctx)
		if err != nil {
			return fmt.Errorf("read truenas %s response: %w", method, err)
		}
		var resp jsonRPCResp
		if err := json.Unmarshal(raw, &resp); err != nil {
			return fmt.Errorf("decode truenas %s response: %w", method, err)
		}
		gotID := strings.TrimSpace(string(resp.ID))
		if gotID == "" || gotID == "null" {
			// Skip unsolicited JSON-RPC notifications.
			continue
		}
		if gotID != wantID {
			continue
		}
		if resp.Error != nil {
			return fmt.Errorf("truenas %s: %w", method, resp.Error)
		}
		if out != nil && len(resp.Result) > 0 && string(resp.Result) != "null" {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("decode truenas %s result: %w", method, err)
			}
		}
		return nil
	}
}

type tnSystemInfo struct {
	Hostname      string    `json:"hostname"`
	Version       string    `json:"version"`
	UptimeSeconds float64   `json:"uptime_seconds"`
	PhysMem       int64     `json:"physmem"`
	Cores         int       `json:"cores"`
	LoadAvg       []float64 `json:"loadavg"`
}

type tnPool struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Healthy   bool   `json:"healthy"`
	Allocated int64  `json:"allocated"`
	Size      int64  `json:"size"`
	Free      int64  `json:"free"`
}

type tnAlert struct {
	Level     string `json:"level"`
	Dismissed bool   `json:"dismissed"`
	Formatted string `json:"formatted"`
}

// Poll connects to TrueNAS over wss:///api/current, authenticates, and reads host info, ZFS pools, and alerts.
func (t *TrueNASProvider) Poll(ctx context.Context, _ *http.Client, cfg store.Integration, prev *IntegrationSnapshot) (store.SnapshotPayload, error) {
	wsURL, err := truenasWSURL(cfg.BaseURL)
	if err != nil {
		return store.SnapshotPayload{}, err
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return store.SnapshotPayload{}, errors.New("truenas API key is required")
	}

	ws, err := dialWS(ctx, wsURL, cfg.InsecureTLS, true)
	if err != nil {
		return store.SnapshotPayload{}, err
	}
	defer func() { _ = ws.Close() }()

	reqID := 1
	if err := authenticateTrueNAS(ctx, ws, &reqID, strings.TrimSpace(cfg.Username), apiKey); err != nil {
		return store.SnapshotPayload{}, err
	}

	var sys tnSystemInfo
	reqID++
	if err := truenasRPCCall(ctx, ws, reqID, "system.info", []any{}, &sys); err != nil {
		return store.SnapshotPayload{}, err
	}

	var snap store.SnapshotPayload
	snap.Capabilities = []string{"jsonrpc_ws"}

	var pools []tnPool
	reqID++
	if err := truenasRPCCall(ctx, ws, reqID, "pool.query", []any{}, &pools); err != nil {
		snap.PartialErrors = append(snap.PartialErrors, fmt.Sprintf("pool.query: %v", err))
		if prev != nil {
			snap.Pools = append(snap.Pools, prev.Pools...)
		}
	}

	var alerts []tnAlert
	reqID++
	if err := truenasRPCCall(ctx, ws, reqID, "alert.list", []any{}, &alerts); err != nil {
		snap.PartialErrors = append(snap.PartialErrors, fmt.Sprintf("alert.list: %v", err))
	}

	activeAlerts := 0
	for _, a := range alerts {
		if !a.Dismissed {
			activeAlerts++
		}
	}

	hostID := strings.TrimSpace(sys.Hostname)
	if hostID == "" {
		hostID = "truenas"
	}
	state := "online"
	for _, pl := range pools {
		if !pl.Healthy || !strings.EqualFold(pl.Status, "ONLINE") {
			state = "degraded"
		}
	}

	cpuPct := 0.0
	if sys.Cores > 0 && len(sys.LoadAvg) > 0 {
		cpuPct = math.Min(100, math.Max(0, (sys.LoadAvg[0]/float64(sys.Cores))*100.0))
	}

	consoleURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if strings.HasPrefix(strings.ToLower(consoleURL), "wss://") {
		consoleURL = "https://" + consoleURL[6:]
	}
	snap.Devices = append(snap.Devices, store.LiveDevice{
		IntegrationID: cfg.ID,
		SiteID:        cfg.SiteID,
		ExternalID:    hostID,
		Name:          hostID,
		Model:         "TrueNAS",
		Kind:          "truenas_host",
		ProductLine:   "nas",
		ConsoleURL:    consoleURL,
		State:         state,
		Firmware:      sys.Version,
		UptimeSec:     int64(sys.UptimeSeconds),
		CPUPct:        math.Round(cpuPct*10) / 10,
		PartialError:  strings.Join(snap.PartialErrors, "; "),
	})

	if len(pools) > 0 {
		for _, pl := range pools {
			used := pl.Allocated
			if used == 0 && pl.Size > 0 && pl.Free > 0 && pl.Size >= pl.Free {
				used = pl.Size - pl.Free
			}
			snap.Pools = append(snap.Pools, store.LivePool{
				IntegrationID: cfg.ID,
				PoolName:      pl.Name,
				Status:        pl.Status,
				Healthy:       pl.Healthy,
				UsedBytes:     used,
				TotalBytes:    pl.Size,
				AlertsCount:   activeAlerts,
			})
		}
	}

	return snap, nil
}

func authenticateTrueNAS(ctx context.Context, ws *wsConn, reqID *int, username, apiKey string) error {
	if username != "" {
		var res struct {
			ResponseType string `json:"response_type"`
		}
		params := []any{
			map[string]any{
				"mechanism": "API_KEY_PLAIN",
				"username":  username,
				"api_key":   apiKey,
			},
		}
		err := truenasRPCCall(ctx, ws, *reqID, "auth.login_ex", params, &res)
		if err == nil {
			if strings.EqualFold(res.ResponseType, "SUCCESS") || res.ResponseType == "" {
				return nil
			}
			return fmt.Errorf("truenas auth.login_ex rejected (%s)", res.ResponseType)
		}
		// Fall back to legacy auth.login_with_api_key only when auth.login_ex is unavailable.
		var rpcErr *jsonRPCError
		if !errors.As(err, &rpcErr) || (rpcErr.Code != -32601 && !strings.Contains(strings.ToLower(rpcErr.Message), "not found")) {
			return err
		}
		*reqID++
	}

	var ok bool
	if err := truenasRPCCall(ctx, ws, *reqID, "auth.login_with_api_key", []any{apiKey}, &ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("truenas API key authentication rejected")
	}
	return nil
}

// ExecuteAction is intentionally read-only for TrueNAS to protect ZFS storage pools.
func (t *TrueNASProvider) ExecuteAction(_ context.Context, _ *http.Client, _ store.Integration, req ActionRequest) (ActionResult, error) {
	return ActionResult{Status: "error"}, fmt.Errorf("truenas integration is read-only (action %q not supported)", req.Action)
}
