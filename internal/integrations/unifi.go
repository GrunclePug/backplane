package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

const unifiPageLimit = 200

// UniFiProvider talks to the official UniFi Network Integration API v1 (both UniFi OS
// consoles and self-hosted Network servers) with optional local classic-controller enrichment.
type UniFiProvider struct{}

func unifiBaseCandidates(baseURL string) []string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		return nil
	}
	if strings.Contains(b, "/integration/v1") {
		return []string{b}
	}
	return []string{
		b + "/proxy/network/integration/v1",
		b + "/integration/v1",
	}
}

func unifiRootURL(baseURL string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	for _, suffix := range []string{"/proxy/network/integration/v1", "/integration/v1"} {
		if idx := strings.Index(b, suffix); idx > 0 {
			return b[:idx]
		}
	}
	return b
}

func (u *UniFiProvider) doJSON(ctx context.Context, client *http.Client, cfg store.Integration, apiBase, method, path string, body any, out any) (int, error) {
	if apiBase == "" {
		return 0, errors.New("unifi base URL is required")
	}
	if client == nil {
		client = newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	}
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, fmt.Errorf("marshal unifi request: %w", err)
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiBase+path, reqBody)
	if err != nil {
		return 0, fmt.Errorf("create unifi request: %w", err)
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
		return 0, fmt.Errorf("unifi %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read unifi response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return resp.StatusCode, fmt.Errorf("unifi %s %s returned %d: %s", method, path, resp.StatusCode, msg)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode unifi %s: %w", path, err)
		}
	}
	return resp.StatusCode, nil
}

type unifiPageResp[T any] struct {
	Offset     int `json:"offset"`
	Limit      int `json:"limit"`
	Count      int `json:"count"`
	TotalCount int `json:"totalCount"`
	Data       []T `json:"data"`
}

type unifiSite struct {
	ID                string `json:"id"`
	InternalReference string `json:"internalReference"`
	Name              string `json:"name"`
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
		Standard string   `json:"standard"`
		Type     int      `json:"type"`
		Enabled  bool     `json:"enabled"`
		State    string   `json:"state"`
		PowerW   *float64 `json:"powerWatts"`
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

func fetchAllUniFiPages[T any](ctx context.Context, u *UniFiProvider, client *http.Client, cfg store.Integration, apiBase, basePath string) ([]T, error) {
	var all []T
	offset := 0
	const maxPages = 25

	for range maxPages {
		sep := "?"
		if strings.Contains(basePath, "?") {
			sep = "&"
		}
		path := fmt.Sprintf("%s%slimit=%d&offset=%d", basePath, sep, unifiPageLimit, offset)
		var page unifiPageResp[T]
		if _, err := u.doJSON(ctx, client, cfg, apiBase, http.MethodGet, path, nil, &page); err != nil {
			return all, err
		}
		all = append(all, page.Data...)
		if len(page.Data) == 0 {
			break
		}
		offset += len(page.Data)
		if page.TotalCount > 0 && offset >= page.TotalCount {
			break
		}
		if len(page.Data) < unifiPageLimit {
			break
		}
	}
	return all, nil
}

func (u *UniFiProvider) resolveBaseAndSite(ctx context.Context, client *http.Client, cfg store.Integration) (apiBase string, siteID string, siteInternalRef string, err error) {
	candidates := unifiBaseCandidates(cfg.BaseURL)
	if len(candidates) == 0 {
		return "", "", "", errors.New("unifi base URL is required")
	}

	ref := strings.TrimSpace(cfg.SiteRef)
	needClassic := strings.TrimSpace(cfg.LocalUsername) != "" && strings.TrimSpace(cfg.LocalPassword) != ""

	var lastErr error
	for _, cand := range candidates {
		// If caller provided an explicit UUID and doesn't need classic enrichment, verify base with a lightweight /sites fetch or direct use.
		var page unifiPageResp[unifiSite]
		code, err := u.doJSON(ctx, client, cfg, cand, http.MethodGet, "/sites?limit=200", nil, &page)
		if err != nil {
			lastErr = err
			if code == http.StatusNotFound {
				continue
			}
			// If caller passed an explicit UUID and /sites failed with 403/405, allow using UUID directly on first candidate.
			if isUUID(ref) && !needClassic {
				return cand, ref, "default", nil
			}
			return "", "", "", err
		}

		apiBase = cand
		sites := page.Data
		if page.TotalCount > len(sites) && len(sites) == unifiPageLimit {
			if more, merr := fetchAllUniFiPages[unifiSite](ctx, u, client, cfg, cand, "/sites"); merr == nil {
				sites = more
			}
		}
		if len(sites) == 0 {
			if isUUID(ref) {
				return apiBase, ref, "default", nil
			}
			return "", "", "", errors.New("unifi controller returned no sites")
		}
		if ref == "" {
			ir := sites[0].InternalReference
			if ir == "" {
				ir = "default"
			}
			return apiBase, sites[0].ID, ir, nil
		}
		for _, s := range sites {
			if strings.EqualFold(s.ID, ref) || strings.EqualFold(s.InternalReference, ref) || strings.EqualFold(s.Name, ref) {
				ir := s.InternalReference
				if ir == "" {
					ir = "default"
				}
				return apiBase, s.ID, ir, nil
			}
		}
		if isUUID(ref) {
			return apiBase, ref, "default", nil
		}
		return "", "", "", fmt.Errorf("unifi site %q not found on controller", ref)
	}

	if lastErr != nil {
		return "", "", "", lastErr
	}
	return "", "", "", errors.New("failed to resolve UniFi API base URL")
}

// Poll fetches adopted devices, paginated clients, bounded-concurrent per-device port/stats details,
// and optional classic local controller enrichment from UniFi.
func (u *UniFiProvider) Poll(ctx context.Context, client *http.Client, cfg store.Integration, prev *IntegrationSnapshot) (store.SnapshotPayload, error) {
	if client == nil {
		client = newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	}
	apiBase, siteID, siteInternalRef, err := u.resolveBaseAndSite(ctx, client, cfg)
	if err != nil {
		return store.SnapshotPayload{}, err
	}
	escSite := url.PathEscape(siteID)

	devices, err := fetchAllUniFiPages[unifiDeviceSummary](ctx, u, client, cfg, apiBase, "/sites/"+escSite+"/devices")
	if err != nil {
		return store.SnapshotPayload{}, err
	}

	var snap store.SnapshotPayload
	snap.Capabilities = []string{"v1"}

	clients, cerr := fetchAllUniFiPages[unifiClient](ctx, u, client, cfg, apiBase, "/sites/"+escSite+"/clients")
	if cerr != nil {
		snap.PartialErrors = append(snap.PartialErrors, fmt.Sprintf("clients: %v", cerr))
	}

	type portClientKey struct {
		devID   string
		portIdx int
	}
	clientsByPort := make(map[portClientKey][]store.LiveClient)

	for _, c := range clients {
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
		lc := store.LiveClient{
			IntegrationID:  cfg.ID,
			SiteID:         cfg.SiteID,
			ClientID:       c.ID,
			Name:           name,
			Hostname:       c.Hostname,
			MAC:            strings.ToLower(c.MACAddress),
			IP:             c.IPAddress,
			ConnectionType: connType,
			UplinkDeviceID: c.UplinkDeviceID,
			UplinkPortIdx:  c.UplinkPortIdx,
		}
		snap.Clients = append(snap.Clients, lc)
		if c.UplinkDeviceID != "" && c.UplinkPortIdx > 0 {
			k := portClientKey{c.UplinkDeviceID, c.UplinkPortIdx}
			clientsByPort[k] = append(clientsByPort[k], lc)
		}
	}

	type devFetchResult struct {
		dev          store.LiveDevice
		ports        []store.LivePort
		partialError string
	}
	results := make([]devFetchResult, len(devices))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup

	for i, d := range devices {
		wg.Add(1)
		go func(idx int, d unifiDeviceSummary) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			escDev := url.PathEscape(d.ID)
			var detail unifiDeviceDetail
			var errs []string
			_, detErr := u.doJSON(ctx, client, cfg, apiBase, http.MethodGet, "/sites/"+escSite+"/devices/"+escDev, nil, &detail)
			if detErr != nil {
				errs = append(errs, fmt.Sprintf("device %s detail: %v", d.Name, detErr))
			}

			var stats unifiStats
			_, statErr := u.doJSON(ctx, client, cfg, apiBase, http.MethodGet, "/sites/"+escSite+"/devices/"+escDev+"/statistics/latest", nil, &stats)
			if statErr != nil {
				errs = append(errs, fmt.Sprintf("device %s stats: %v", d.Name, statErr))
			}

			var prevDev store.LiveDevice
			hasPrevDev := false
			if prev != nil {
				prevDev, hasPrevDev = prev.DevicesByExt[d.ID]
			}

			var ports []store.LivePort
			var poeTotal float64
			poeKnown := false

			if detErr == nil {
				for _, p := range detail.Interfaces.Ports {
					lp := store.LivePort{
						IntegrationID:    cfg.ID,
						DeviceExternalID: d.ID,
						PortIdx:          p.Idx,
						Name:             fmt.Sprintf("Port %d", p.Idx),
						Connector:        normalizeUniFiConnector(p.Connector),
						State:            strings.ToUpper(strings.TrimSpace(p.State)),
						SpeedMbps:        p.SpeedMbps,
						MaxSpeedMbps:     p.MaxSpeedMbps,
					}
					if lp.State == "" {
						lp.State = "DOWN"
					}
					if p.PoE != nil {
						lp.PoEEnabled = p.PoE.Enabled
						lp.PoEStandard = p.PoE.Standard
						if p.PoE.PowerW != nil {
							lp.PoEPowerW = *p.PoE.PowerW
							lp.PoEWattsKnown = true
							poeKnown = true
							poeTotal += *p.PoE.PowerW
						}
						lp.PoEActive = strings.EqualFold(p.PoE.State, "UP") || lp.PoEPowerW > 0
					}
					if clist := clientsByPort[portClientKey{d.ID, p.Idx}]; len(clist) > 0 {
						applyPortClients(&lp, clist)
					}
					ports = append(ports, lp)
				}
			} else if prev != nil {
				// Retain previous ports on partial detail failure instead of wiping port telemetry.
				for _, oldPort := range prev.PortsByDev[d.ID] {
					ports = append(ports, oldPort)
					if oldPort.PoEWattsKnown {
						poeKnown = true
						poeTotal += oldPort.PoEPowerW
					}
				}
			}

			var txBps, rxBps int64
			uptime := stats.UptimeSec
			cpuPct := stats.CPUUtilizationPct
			memPct := stats.MemoryUtilizationPct
			if statErr == nil {
				if stats.Uplink != nil {
					txBps = stats.Uplink.TxRateBps
					rxBps = stats.Uplink.RxRateBps
				}
			} else if hasPrevDev {
				uptime = prevDev.UptimeSec
				cpuPct = prevDev.CPUPct
				memPct = prevDev.MemPct
				txBps = prevDev.UplinkTxBps
				rxBps = prevDev.UplinkRxBps
			}

			partialMsg := strings.Join(errs, "; ")
			results[idx] = devFetchResult{
				dev: store.LiveDevice{
					IntegrationID: cfg.ID,
					SiteID:        cfg.SiteID,
					ExternalID:    d.ID,
					Name:          d.Name,
					Model:         d.Model,
					Kind:          "unifi_device",
					MAC:           strings.ToLower(d.MACAddress),
					IP:            d.IPAddress,
					State:         normalizeUniFiState(d.State),
					Firmware:      d.FirmwareVersion,
					UptimeSec:     uptime,
					CPUPct:        cpuPct,
					MemPct:        memPct,
					PoETotalW:     math.Round(poeTotal*10) / 10,
					PoEWattsKnown: poeKnown,
					UplinkTxBps:   txBps,
					UplinkRxBps:   rxBps,
					PartialError:  partialMsg,
				},
				ports:        ports,
				partialError: partialMsg,
			}
		}(i, d)
	}
	wg.Wait()

	for _, r := range results {
		if r.dev.ExternalID == "" {
			continue
		}
		snap.Devices = append(snap.Devices, r.dev)
		snap.Ports = append(snap.Ports, r.ports...)
		if r.partialError != "" {
			snap.PartialErrors = append(snap.PartialErrors, r.partialError)
		}
	}

	// Optional classic local-controller enrichment ONLY when explicit local credentials are provided.
	if strings.TrimSpace(cfg.LocalUsername) != "" && strings.TrimSpace(cfg.LocalPassword) != "" {
		if err := u.enrichFromClassic(ctx, client, cfg, siteInternalRef, &snap); err != nil {
			snap.PartialErrors = append(snap.PartialErrors, fmt.Sprintf("classic enrichment: %v", err))
		} else {
			snap.Capabilities = append(snap.Capabilities, "classic_enrichment")
		}
	}

	return snap, nil
}

func (u *UniFiProvider) enrichFromClassic(ctx context.Context, client *http.Client, cfg store.Integration, siteInternalRef string, snap *store.SnapshotPayload) error {
	root := unifiRootURL(cfg.BaseURL)
	if root == "" {
		return errors.New("empty unifi root URL")
	}
	if siteInternalRef == "" {
		siteInternalRef = "default"
	}

	creds, err := json.Marshal(map[string]string{
		"username": cfg.LocalUsername,
		"password": cfg.LocalPassword,
	})
	if err != nil {
		return err
	}

	type classicAttempt struct {
		loginPath string
		apiPrefix string
	}
	attempts := []classicAttempt{
		{loginPath: "/api/auth/login", apiPrefix: "/proxy/network/api/s/"},
		{loginPath: "/api/login", apiPrefix: "/api/s/"},
	}

	var cookies []*http.Cookie
	var csrf string
	var apiPrefix string
	var loginErr error

	for _, a := range attempts {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, root+a.loginPath, bytes.NewReader(creds))
		if err != nil {
			loginErr = err
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			loginErr = err
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			loginErr = fmt.Errorf("%s returned 404", a.loginPath)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("classic login %s returned %d", a.loginPath, resp.StatusCode)
		}
		cookies = resp.Cookies()
		csrf = resp.Header.Get("X-Csrf-Token")
		apiPrefix = a.apiPrefix
		loginErr = nil
		break
	}
	if loginErr != nil {
		return loginErr
	}

	doClassicGET := func(path string, out any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		if csrf != "" {
			req.Header.Set("X-Csrf-Token", csrf)
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("classic GET %s returned %d", path, resp.StatusCode)
		}
		return json.Unmarshal(raw, out)
	}

	escSite := url.PathEscape(siteInternalRef)

	var statDev struct {
		Data []struct {
			MAC       string `json:"mac"`
			PortTable []struct {
				PortIdx  int     `json:"port_idx"`
				Name     string  `json:"name"`
				PoEPower string  `json:"poe_power"`
				PoEMode  string  `json:"poe_mode"`
				TxRate   float64 `json:"tx_bytes-r"`
				RxRate   float64 `json:"rx_bytes-r"`
			} `json:"port_table"`
		} `json:"data"`
	}
	if err := doClassicGET(apiPrefix+escSite+"/stat/device", &statDev); err != nil {
		return err
	}

	var statSta struct {
		Data []struct {
			MAC      string `json:"mac"`
			Hostname string `json:"hostname"`
			Name     string `json:"name"`
			IP       string `json:"ip"`
			SwMAC    string `json:"sw_mac"`
			SwPort   int    `json:"sw_port"`
			VLAN     int    `json:"vlan"`
			IsWired  bool   `json:"is_wired"`
		} `json:"data"`
	}
	_ = doClassicGET(apiPrefix+escSite+"/stat/sta", &statSta)

	// Map device MAC -> ExternalID.
	devExtByMAC := make(map[string]string, len(snap.Devices))
	devIdxByExt := make(map[string]int, len(snap.Devices))
	for i, d := range snap.Devices {
		devExtByMAC[strings.ToLower(d.MAC)] = d.ExternalID
		devIdxByExt[d.ExternalID] = i
	}

	type portKey struct {
		extID   string
		portIdx int
	}
	portIdxPos := make(map[portKey]int, len(snap.Ports))
	for i, p := range snap.Ports {
		portIdxPos[portKey{p.DeviceExternalID, p.PortIdx}] = i
	}

	// Apply per-port PoE watts, custom names, and throughput rates.
	for _, cd := range statDev.Data {
		extID, ok := devExtByMAC[strings.ToLower(cd.MAC)]
		if !ok {
			continue
		}
		var devPoE float64
		hasPoE := false
		for _, pt := range cd.PortTable {
			pos, found := portIdxPos[portKey{extID, pt.PortIdx}]
			if !found {
				continue
			}
			lp := &snap.Ports[pos]
			if strings.TrimSpace(pt.Name) != "" {
				lp.Name = strings.TrimSpace(pt.Name)
			}
			if pt.TxRate > 0 {
				lp.TxBps = int64(pt.TxRate * 8)
			}
			if pt.RxRate > 0 {
				lp.RxBps = int64(pt.RxRate * 8)
			}
			if strings.TrimSpace(pt.PoEPower) != "" {
				if w, err := strconv.ParseFloat(strings.TrimSpace(pt.PoEPower), 64); err == nil {
					lp.PoEPowerW = math.Round(w*10) / 10
					lp.PoEWattsKnown = true
					if w > 0 {
						lp.PoEActive = true
					}
					devPoE += w
					hasPoE = true
				}
			}
		}
		if hasPoE {
			dIdx := devIdxByExt[extID]
			snap.Devices[dIdx].PoETotalW = math.Round(devPoE*10) / 10
			snap.Devices[dIdx].PoEWattsKnown = true
		}
	}

	// Apply wired client-to-switch-port mapping from stat/sta.
	classicClientsByPort := make(map[portKey][]store.LiveClient)
	for _, st := range statSta.Data {
		if !st.IsWired || st.SwMAC == "" || st.SwPort <= 0 {
			continue
		}
		extID, ok := devExtByMAC[strings.ToLower(st.SwMAC)]
		if !ok {
			continue
		}
		name := st.Name
		if name == "" {
			name = st.Hostname
		}
		if name == "" {
			name = st.MAC
		}
		vlan := ""
		if st.VLAN > 0 {
			vlan = strconv.Itoa(st.VLAN)
		}
		k := portKey{extID, st.SwPort}
		classicClientsByPort[k] = append(classicClientsByPort[k], store.LiveClient{
			IntegrationID:  cfg.ID,
			SiteID:         cfg.SiteID,
			ClientID:       strings.ToLower(st.MAC),
			Name:           name,
			Hostname:       st.Hostname,
			MAC:            strings.ToLower(st.MAC),
			IP:             st.IP,
			ConnectionType: "wired",
			UplinkDeviceID: extID,
			UplinkPortIdx:  st.SwPort,
			VLAN:           vlan,
		})
	}
	for k, clist := range classicClientsByPort {
		if pos, ok := portIdxPos[k]; ok {
			applyPortClients(&snap.Ports[pos], clist)
			if snap.Ports[pos].VLAN == "" && clist[0].VLAN != "" {
				snap.Ports[pos].VLAN = clist[0].VLAN
			}
		}
	}

	return nil
}

func applyPortClients(lp *store.LivePort, clist []store.LiveClient) {
	if len(clist) == 0 {
		return
	}
	lp.ConnectedClients = clist
	first := clist[0]
	label := first.Name
	if label == "" {
		label = first.Hostname
	}
	if len(clist) > 1 {
		label = fmt.Sprintf("%s (+%d)", label, len(clist)-1)
	}
	lp.ConnectedClientName = label
	lp.ConnectedClientIP = first.IP
	lp.ConnectedClientMAC = strings.ToLower(first.MAC)
}

// ExecuteAction runs UniFi v1 port power-cycle or device restart actions.
func (u *UniFiProvider) ExecuteAction(ctx context.Context, client *http.Client, cfg store.Integration, req ActionRequest) (ActionResult, error) {
	if client == nil {
		client = newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	}
	apiBase, siteID, _, err := u.resolveBaseAndSite(ctx, client, cfg)
	if err != nil {
		return ActionResult{Status: "error"}, err
	}
	escSite := url.PathEscape(siteID)
	escDev := url.PathEscape(req.ExternalID)

	switch req.Action {
	case "power_cycle_port":
		if req.ExternalID == "" || req.PortIdx < 1 {
			return ActionResult{Status: "error"}, errors.New("device ID and port index are required for PoE power cycle")
		}
		path := fmt.Sprintf("/sites/%s/devices/%s/interfaces/ports/%d/actions", escSite, escDev, req.PortIdx)
		if _, err := u.doJSON(ctx, client, cfg, apiBase, http.MethodPost, path, map[string]string{"action": "POWER_CYCLE"}, nil); err != nil {
			return ActionResult{Status: "error"}, err
		}
		return ActionResult{
			Status:  "ok",
			Message: fmt.Sprintf("PoE power cycle triggered on port %d", req.PortIdx),
		}, nil

	case "restart_device":
		if req.ExternalID == "" {
			return ActionResult{Status: "error"}, errors.New("device ID is required for restart")
		}
		path := fmt.Sprintf("/sites/%s/devices/%s/actions", escSite, escDev)
		if _, err := u.doJSON(ctx, client, cfg, apiBase, http.MethodPost, path, map[string]string{"action": "RESTART"}, nil); err != nil {
			return ActionResult{Status: "error"}, err
		}
		return ActionResult{
			Status:  "ok",
			Message: "Device restart triggered via UniFi API",
		}, nil

	default:
		return ActionResult{Status: "error"}, fmt.Errorf("unsupported UniFi action %q", req.Action)
	}
}

func normalizeUniFiConnector(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "SFPPLUS", "SFP+", "SFP_PLUS":
		return "SFP+"
	case "SFP28":
		return "SFP28"
	case "QSFP", "QSFP28", "QSFPPLUS", "QSFP+":
		return "QSFP"
	case "SFP":
		return "SFP"
	case "", "RJ45":
		return "RJ45"
	default:
		return strings.ToUpper(strings.TrimSpace(s))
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

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}
