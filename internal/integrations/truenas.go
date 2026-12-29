package integrations

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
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
		return "", errors.New("invalid truenas URL")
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

// truenasRPCCall calls method. The secrets are those in params: a refusal that repeats one isn't shown.
func truenasRPCCall(ctx context.Context, ws *wsConn, id int, method string, params any, out any, secrets ...string) error {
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
			var data struct {
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(resp.Error.Data, &data)
			// Only what may be shown: the traceback next to the reason always holds params.
			if store.Repeats(resp.Error.Message+data.Reason, secrets...) {
				resp.Error.Message, resp.Error.Data = hiddenAnswer, nil
			}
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
	Name         string `json:"name"`
	Status       string `json:"status"`
	StatusDetail string `json:"status_detail"`
	Healthy      bool   `json:"healthy"`
	Allocated    int64  `json:"allocated"`
	Size         int64  `json:"size"`
	Free         int64  `json:"free"`
}

type tnAlert struct {
	UUID      string `json:"uuid"`
	Klass     string `json:"klass"`
	Level     string `json:"level"`
	Dismissed bool   `json:"dismissed"`
	Formatted string `json:"formatted"`
}

// liveAlerts keeps the active alerts that need attention. Pool state is left out because
// the pool itself already reports it.
func liveAlerts(alerts []tnAlert) []store.LiveAlert {
	var out []store.LiveAlert
	for _, a := range alerts {
		if a.Dismissed || a.UUID == "" || a.Klass == "VolumeStatus" {
			continue
		}
		severity := ""
		switch strings.ToUpper(a.Level) {
		case "WARNING":
			severity = "warning"
		case "ERROR", "CRITICAL", "ALERT", "EMERGENCY":
			severity = "critical"
		default:
			continue
		}
		text := plainText(a.Formatted)
		if text == "" {
			text = a.Klass
		}
		out = append(out, store.LiveAlert{ID: a.UUID, Severity: severity, Text: text})
	}
	return out
}

var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

// plainText reduces TrueNAS's HTML alert text to one line of plain text.
func plainText(s string) string {
	s = html.UnescapeString(htmlTagRe.ReplaceAllString(s, " "))
	return strings.Join(strings.Fields(s), " ")
}

type tnDisk struct {
	Name         string    `json:"name"`
	DevName      string    `json:"devname"`
	Type         string    `json:"type"` // HDD, SSD, UNKNOWN
	Size         flexInt64 `json:"size"`
	Model        string    `json:"model"`
	Serial       string    `json:"serial"`
	Subsystem    string    `json:"subsystem"`
	Bus          string    `json:"bus"`
	RotationRate flexInt   `json:"rotationrate"`
	Pool         string    `json:"pool"`
}

type tnInterface struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"` // PHYSICAL, BRIDGE, LINK_AGGREGATION, VLAN
	Description string `json:"description"`
	State       struct {
		Name               string   `json:"name"`
		LinkState          string   `json:"link_state"`           // LINK_STATE_UP, LINK_STATE_DOWN
		LinkAddress        string   `json:"link_address"`         // MAC
		ActiveMediaType    string   `json:"active_media_type"`    // Ethernet
		ActiveMediaSubtype string   `json:"active_media_subtype"` // 1000baseT, 10Gbase-SR, ...
		SupportedMedia     []string `json:"supported_media"`
		Aliases            []struct {
			Type    string `json:"type"`
			Address string `json:"address"`
		} `json:"aliases"`
	} `json:"state"`
}

// tnApp is an app with its containers. The query asks for these fields only.
type tnApp struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	Workloads struct {
		Containers []struct {
			Service string `json:"service_name"`
			Image   string `json:"image"`
			State   string `json:"state"` // running, starting (or unhealthy), created, exited, crashed
			Ports   []struct {
				Container int    `json:"container_port"`
				Protocol  string `json:"protocol"`
				Host      []struct {
					Port int    `json:"host_port"`
					IP   string `json:"host_ip"`
				} `json:"host_ports"`
			} `json:"port_config"`
		} `json:"container_details"`
	} `json:"active_workloads"`
}

var tnAppQuery = []any{[]any{}, map[string]any{"select": []string{"name", "state", "active_workloads.container_details"}}}

// whyNoApps explains an empty list of apps. TrueNAS also answers with one while its Docker is down.
func whyNoApps(ctx context.Context, ws *wsConn, reqID int) error {
	var docker struct {
		Status string `json:"status"`
	}
	if err := truenasRPCCall(ctx, ws, reqID, "docker.status", []any{}, &docker); err != nil {
		return err
	}
	switch docker.Status {
	case "RUNNING", "UNCONFIGURED": // nothing is installed, or apps aren't set up
		return nil
	}
	return fmt.Errorf("the status of Docker is %s", docker.Status)
}

// cannotReadApps reports whether TrueNAS keeps its apps from this key, or is too old to have any.
func cannotReadApps(err error) bool {
	var rpc *jsonRPCError
	if !errors.As(err, &rpc) {
		return false
	}
	var data struct {
		Name string `json:"errname"`
	}
	_ = json.Unmarshal(rpc.Data, &data)
	return rpc.Code == -32601 || data.Name == "EACCES"
}

func appContainers(hostID string, apps []tnApp) []store.LiveContainer {
	var out []store.LiveContainer
	for _, app := range apps {
		if app.State == "STOPPED" && len(app.Workloads.Containers) == 0 { // stopping an app removes its containers
			out = append(out, store.LiveContainer{DeviceExternalID: hostID, Name: app.Name, Project: app.Name, State: "exited"})
		}
		for _, c := range app.Workloads.Containers {
			var ports []portRange
			for _, p := range c.Ports {
				for _, h := range p.Host {
					ports = append(ports, portRange{ip: h.IP, host: h.Port, container: p.Container, count: 1, protocol: p.Protocol})
				}
			}
			out = append(out, store.LiveContainer{
				DeviceExternalID: hostID, Name: cmp.Or(c.Service, app.Name), Project: app.Name,
				Image: c.Image, State: c.State, Ports: portTexts(ports),
			})
		}
	}
	return out
}

// Poll connects to TrueNAS over wss:///api/current, authenticates, and reads host info,
// ZFS pools, alerts, physical drives (disk.query), physical NICs (interface.query), and the
// containers of its apps (app.query).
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
		if prev != nil {
			snap.Alerts = append(snap.Alerts, prev.Alerts...)
		}
	} else {
		snap.Alerts = liveAlerts(alerts)
	}

	hostID := strings.TrimSpace(sys.Hostname)
	if hostID == "" {
		hostID = "truenas"
	}

	poolHealthy := make(map[string]bool, len(pools))
	state := "online"
	for _, pl := range pools {
		ok := pl.Healthy && strings.EqualFold(pl.Status, "ONLINE")
		poolHealthy[pl.Name] = ok
		if !ok {
			state = "degraded"
		}
	}

	// Best-effort physical disk inventory via disk.query.
	var disks []tnDisk
	reqID++
	if err := truenasRPCCall(ctx, ws, reqID, "disk.query", []any{}, &disks); err == nil {
		var liveDrives []store.LiveDrive
		for _, dk := range disks {
			devName := strings.TrimSpace(dk.Name)
			if devName == "" {
				devName = strings.TrimSpace(dk.DevName)
			}
			if !isPhysicalDiskName(devName) || int64(dk.Size) <= 0 {
				continue
			}
			rpm := max(0, int(dk.RotationRate))
			busHint := strings.TrimSpace(dk.Bus + " " + dk.Subsystem)
			dt := classifyDriveType(devName, dk.Type, busHint, dk.Model, rpm, -1)
			iface := classifyDriveInterface(devName, busHint, dk.Model)
			if iface == "" && dt == "nvme" {
				iface = "NVMe"
			}
			health := "healthy"
			if dk.Pool != "" {
				if ok, exists := poolHealthy[dk.Pool]; exists && !ok {
					health = "degraded"
				}
			}
			liveDrives = append(liveDrives, store.LiveDrive{
				IntegrationID:    cfg.ID,
				DeviceExternalID: hostID,
				Name:             devName,
				DriveType:        dt,
				Model:            strings.TrimSpace(dk.Model),
				Serial:           strings.TrimSpace(dk.Serial),
				Interface:        iface,
				SizeBytes:        int64(dk.Size),
				RPM:              rpm,
				Health:           health,
				Pool:             strings.TrimSpace(dk.Pool),
			})
		}
		sortLiveDrives(liveDrives)
		snap.Drives = append(snap.Drives, liveDrives...)
	} else if prev != nil {
		snap.Drives = append(snap.Drives, prev.DrivesByDev[hostID]...)
	}

	// Best-effort physical NIC inventory via interface.query.
	var primaryMAC, primaryIP string
	var ifaces []tnInterface
	reqID++
	if err := truenasRPCCall(ctx, ws, reqID, "interface.query", []any{}, &ifaces); err == nil {
		var phys []tnInterface
		for _, nif := range ifaces {
			name := strings.TrimSpace(nif.Name)
			if name == "" {
				name = strings.TrimSpace(nif.ID)
			}
			for _, al := range nif.State.Aliases {
				if primaryIP == "" && strings.EqualFold(al.Type, "INET") {
					if ip := firstUsableIP(al.Address); ip != "" {
						primaryIP = ip
					}
				}
			}
			if nif.Type != "" && !strings.EqualFold(nif.Type, "PHYSICAL") {
				continue
			}
			if name == "" || isVirtualInterface(name) {
				continue
			}
			nif.Name = name
			phys = append(phys, nif)
		}
		slices.SortFunc(phys, func(a, b tnInterface) int {
			return naturalCompare(a.Name, b.Name)
		})
		for idx, nif := range phys {
			up := strings.EqualFold(nif.State.LinkState, "LINK_STATE_UP")
			pState := "DOWN"
			if up {
				pState = "UP"
			}
			mac := strings.ToLower(strings.TrimSpace(nif.State.LinkAddress))
			if mac == "00:00:00:00:00:00" {
				mac = ""
			}
			if mac != "" && (primaryMAC == "" || up) {
				primaryMAC = mac
			}
			speedMbps, maxSpeedMbps, conn := parseMediaSubtype(nif.State.ActiveMediaSubtype, nif.State.SupportedMedia)
			if !up {
				speedMbps = 0
			}
			snap.Ports = append(snap.Ports, store.LivePort{
				IntegrationID:    cfg.ID,
				DeviceExternalID: hostID,
				PortIdx:          idx + 1,
				NameIsID:         true,
				Name:             nif.Name,
				Connector:        conn,
				State:            pState,
				SpeedMbps:        speedMbps,
				MaxSpeedMbps:     maxSpeedMbps,
			})
		}
	} else if prev != nil {
		if pm := prev.PortsByDev[hostID]; len(pm) > 0 {
			for _, p := range pm {
				snap.Ports = append(snap.Ports, p)
			}
		}
	}

	// The containers of its apps. A key that may not see them isn't a fault.
	var apps []tnApp
	reqID++
	err = truenasRPCCall(ctx, ws, reqID, "app.query", tnAppQuery, &apps)
	if err == nil && len(apps) == 0 {
		reqID++
		err = whyNoApps(ctx, ws, reqID)
	}
	containers := appContainers(hostID, apps)
	if err == nil {
		err = checkCount(containers)
	}
	if err == nil {
		snap.Containers = containers
	} else if !cannotReadApps(err) {
		snap.PartialErrors = append(snap.PartialErrors, fmt.Sprintf("containers of apps: %v", err))
		if prev != nil {
			for _, c := range prev.Containers[hostID] {
				c.Stale = true
				snap.Containers = append(snap.Containers, c)
			}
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
	if len(snap.Ports) > 0 {
		snap.Capabilities = append(snap.Capabilities, "interfaces")
	}
	if len(snap.Drives) > 0 {
		snap.Capabilities = append(snap.Capabilities, "drives")
	}
	if len(snap.Containers) > 0 {
		snap.Capabilities = append(snap.Capabilities, "containers")
	}
	snap.Devices = append(snap.Devices, store.LiveDevice{
		IntegrationID: cfg.ID,
		SiteID:        cfg.SiteID,
		ExternalID:    hostID,
		Name:          hostID,
		Model:         "TrueNAS",
		Kind:          "truenas_host",
		ProductLine:   "nas",
		MAC:           primaryMAC,
		IP:            primaryIP,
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
				Detail:        plainText(pl.StatusDetail),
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
		err := truenasRPCCall(ctx, ws, *reqID, "auth.login_ex", params, &res, apiKey)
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
	if err := truenasRPCCall(ctx, ws, *reqID, "auth.login_with_api_key", []any{apiKey}, &ok, apiKey); err != nil {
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
