package integrations

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

const unifiPageLimit = 200

// UniFiProvider talks to the official UniFi Network Integration API v1 (both UniFi OS
// consoles and self-hosted Network servers) with optional local classic-controller enrichment
// and real-time WebSocket push notifications.
type UniFiProvider struct {
	mu     sync.Mutex
	logins map[int64]*classicLogin // by integration ID
}

// classicLogin keeps an integration's controller session between polls and actions.
type classicLogin struct {
	mu      sync.Mutex // held during a login, so callers that need one at the same time share it
	session *classicSession
}

// errUnauthorized marks a request the controller turned down for lack of a valid session.
var errUnauthorized = errors.New("HTTP 401")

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

func unifiConsoleDeviceURL(baseURL, siteInternalRef, mac string) string {
	root := unifiRootURL(baseURL)
	if root == "" {
		return ""
	}
	site := strings.TrimSpace(siteInternalRef)
	if site == "" {
		site = "default"
	}
	if mac != "" {
		return fmt.Sprintf("%s/network/%s/devices", root, url.PathEscape(site))
	}
	return fmt.Sprintf("%s/network/%s", root, url.PathEscape(site))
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
		return 0, fmt.Errorf("create unifi request: %w", store.WithoutURL(err))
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
		return 0, fmt.Errorf("unifi %s %s: %w", method, path, store.WithoutURL(err))
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read unifi response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("unifi %s %s returned %d: %s", method, path, resp.StatusCode, refusal(resp, raw))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode unifi %s: %w", path, err)
		}
	}
	return resp.StatusCode, nil
}

// flexFloat decodes JSON numbers or stringified numbers (common in UniFi classic API fields).
type flexFloat float64

func (f *flexFloat) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" || s == `""` {
		*f = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		*f = 0
		return nil
	}
	*f = flexFloat(v)
	return nil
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
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Model           string   `json:"model"`
	MACAddress      string   `json:"macAddress"`
	IPAddress       string   `json:"ipAddress"`
	State           string   `json:"state"`
	FirmwareVersion string   `json:"firmwareVersion"`
	Features        []string `json:"features"`
}

type unifiDeviceDetail struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Model           string `json:"model"`
	MACAddress      string `json:"macAddress"`
	IPAddress       string `json:"ipAddress"`
	State           string `json:"state"`
	FirmwareVersion string `json:"firmwareVersion"`
	Uplink          *struct {
		DeviceID string `json:"deviceId"`
	} `json:"uplink"`
	Interfaces struct {
		Ports  []unifiPort  `json:"ports"`
		Radios []unifiRadio `json:"radios"`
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

type unifiRadio struct {
	WlanStandard string  `json:"wlanStandard"`
	FrequencyGHz float64 `json:"frequencyGHz"`
	ChannelWidth int     `json:"channelWidthMHz"`
	Channel      int     `json:"channel"`
	TxPowerDBm   int     `json:"txPowerDbm"`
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

type unifiV1Network struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	VLANID  int    `json:"vlanId"`
	IPv4    *struct {
		HostIPAddress string `json:"hostIpAddress"`
		PrefixLength  int    `json:"prefixLength"`
		Subnet        string `json:"subnet"`
	} `json:"ipv4Configuration"`
}

type unifiV1WAN struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type unifiV1WLAN struct {
	ID                    string `json:"id"`
	Name                  string `json:"name"`
	Enabled               bool   `json:"enabled"`
	SecurityConfiguration any    `json:"securityConfiguration"`
	BroadcastingFreqGHz   []any  `json:"broadcastingFrequenciesGHz"`
	Network               *struct {
		Type      string `json:"type"`
		NetworkID string `json:"networkId"`
	} `json:"network"`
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
	needClassic := hasUniFiLocalCreds(cfg)

	var lastErr error
	for _, cand := range candidates {
		var page unifiPageResp[unifiSite]
		code, err := u.doJSON(ctx, client, cfg, cand, http.MethodGet, "/sites?limit=200", nil, &page)
		if err != nil {
			lastErr = err
			if code == http.StatusNotFound {
				continue
			}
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

func hasUniFiLocalCreds(cfg store.Integration) bool {
	return strings.TrimSpace(cfg.LocalUsername) != "" && strings.TrimSpace(cfg.LocalPassword) != ""
}

// Poll fetches adopted devices, paginated clients, networks/VLANs, WANs, Wi-Fi broadcasts,
// bounded-concurrent per-device port/radio/stats details, and optional classic local controller enrichment.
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
	snap.Capabilities = []string{"v1", "client_control"}

	clients, cerr := fetchAllUniFiPages[unifiClient](ctx, u, client, cfg, apiBase, "/sites/"+escSite+"/clients")
	if cerr != nil {
		snap.PartialErrors = append(snap.PartialErrors, fmt.Sprintf("clients: %v", cerr))
	}

	// Best-effort v1 networks, WANs, and Wi-Fi broadcasts (older controllers may return 404).
	if v1Nets, nerr := fetchAllUniFiPages[unifiV1Network](ctx, u, client, cfg, apiBase, "/sites/"+escSite+"/networks"); nerr == nil {
		for _, n := range v1Nets {
			ln := store.LiveNetwork{
				IntegrationID: cfg.ID,
				SiteID:        cfg.SiteID,
				ExternalID:    n.ID,
				Name:          n.Name,
				VLANID:        n.VLANID,
				Enabled:       n.Enabled,
			}
			if n.IPv4 != nil {
				if n.IPv4.Subnet != "" {
					ln.CIDR = n.IPv4.Subnet
				} else if n.IPv4.HostIPAddress != "" && n.IPv4.PrefixLength > 0 {
					if addr, err := netip.ParseAddr(n.IPv4.HostIPAddress); err == nil {
						p := netip.PrefixFrom(addr, n.IPv4.PrefixLength)
						ln.CIDR = p.Masked().String()
						ln.Gateway = addr.String()
					}
				}
			}
			snap.Networks = append(snap.Networks, ln)
		}
		if len(v1Nets) > 0 {
			snap.Capabilities = append(snap.Capabilities, "ipam_networks")
		}
	}

	if v1WANs, werr := fetchAllUniFiPages[unifiV1WAN](ctx, u, client, cfg, apiBase, "/sites/"+escSite+"/wans"); werr == nil {
		for _, w := range v1WANs {
			snap.WANs = append(snap.WANs, store.LiveWAN{
				IntegrationID: cfg.ID,
				SiteID:        cfg.SiteID,
				Name:          w.Name,
				Interface:     w.ID,
				Status:        "up",
			})
		}
	}

	if v1WLANs, werr := fetchAllUniFiPages[unifiV1WLAN](ctx, u, client, cfg, apiBase, "/sites/"+escSite+"/wifi/broadcasts"); werr == nil {
		for _, w := range v1WLANs {
			var bands []string
			for _, f := range w.BroadcastingFreqGHz {
				bands = append(bands, fmt.Sprintf("%v GHz", f))
			}
			sec := ""
			if m, ok := w.SecurityConfiguration.(map[string]any); ok {
				if t, ok := m["type"].(string); ok {
					sec = t
				}
			}
			snap.WLANs = append(snap.WLANs, store.LiveWLAN{
				IntegrationID: cfg.ID,
				SiteID:        cfg.SiteID,
				ID:            w.ID,
				Name:          w.Name,
				Enabled:       w.Enabled,
				Security:      sec,
				Bands:         strings.Join(bands, " / "),
			})
		}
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
			CanReconnect:   true,
			CanBlock:       true,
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
		radios       []store.LiveRadio
		uplink       store.DiscoveredLink // to the device it is connected through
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
			// The API names the device but not the ports. Those come with a local account, below.
			uplink := store.DiscoveredLink{IntegrationID: cfg.ID, DeviceAExtID: d.ID, Source: "uplink"}
			if detErr == nil && detail.Uplink != nil {
				uplink.DeviceBExtID = detail.Uplink.DeviceID
			} else if detErr != nil && prev != nil {
				for _, lk := range prev.Links {
					if lk.DeviceAExtID == d.ID && lk.Source == "uplink" && lk.PortAIdx == 0 {
						uplink = lk
						uplink.LastSeen = cmp.Or(lk.LastSeen, prev.LastSuccessAt)
					}
				}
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
			var radios []store.LiveRadio
			var poeTotal float64
			poeKnown := false
			hasPoEPort := false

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
						if p.PoE.Enabled {
							hasPoEPort = true
						}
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
				for _, rad := range detail.Interfaces.Radios {
					if rad.FrequencyGHz <= 0 {
						continue
					}
					radios = append(radios, store.LiveRadio{
						IntegrationID:    cfg.ID,
						DeviceExternalID: d.ID,
						Band:             formatFreqBand(rad.FrequencyGHz),
						Channel:          rad.Channel,
						WidthMHz:         rad.ChannelWidth,
						TxPowerDBm:       rad.TxPowerDBm,
					})
				}
			} else if prev != nil {
				for _, oldPort := range prev.PortsByDev[d.ID] {
					// What is on it now is in the other answers, or is kept with its age.
					oldPort.LLDPNeighborName, oldPort.LLDPNeighborMAC, oldPort.LLDPNeighborPort, oldPort.NeighborSeen = "", "", "", time.Time{}
					oldPort.ConnectedClients, oldPort.ConnectedClientName, oldPort.ConnectedClientIP, oldPort.ConnectedClientMAC = nil, "", "", ""
					applyPortClients(&oldPort, clientsByPort[portClientKey{d.ID, oldPort.PortIdx}])
					ports = append(ports, oldPort)
					if oldPort.PoEEnabled {
						hasPoEPort = true
					}
					if oldPort.PoEWattsKnown {
						poeKnown = true
						poeTotal += oldPort.PoEPowerW
					}
				}
				radios = append(radios, prev.RadiosByDev[d.ID]...)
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

			caps := []string{"restart"}
			if hasPoEPort {
				caps = append(caps, "poe_cycle")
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
					ProductLine:   inferUniFiProductLine(d.Model, d.Features),
					MAC:           strings.ToLower(d.MACAddress),
					IP:            d.IPAddress,
					ConsoleURL:    unifiConsoleDeviceURL(cfg.BaseURL, siteInternalRef, d.MACAddress),
					State:         normalizeUniFiState(d.State),
					Firmware:      d.FirmwareVersion,
					UptimeSec:     uptime,
					CPUPct:        cpuPct,
					MemPct:        memPct,
					PoETotalW:     math.Round(poeTotal*10) / 10,
					PoEWattsKnown: poeKnown,
					UplinkTxBps:   txBps,
					UplinkRxBps:   rxBps,
					Capabilities:  caps,
					PartialError:  partialMsg,
				},
				ports:        ports,
				radios:       radios,
				uplink:       uplink,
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
		snap.Radios = append(snap.Radios, r.radios...)
		if r.uplink.DeviceBExtID != "" {
			snap.Links = append(snap.Links, r.uplink)
		}
		if r.partialError != "" {
			snap.PartialErrors = append(snap.PartialErrors, r.partialError)
		}
	}

	// Optional classic local-controller enrichment ONLY when explicit local credentials are provided.
	if hasUniFiLocalCreds(cfg) {
		var clientsErr error
		if err := u.withClassic(ctx, client, cfg, siteInternalRef, func(cs *classicSession) error {
			var err error
			clientsErr, err = u.enrichFromClassic(ctx, client, cfg, cs, &snap)
			return err
		}); err != nil {
			snap.PartialErrors = append(snap.PartialErrors, fmt.Sprintf("classic enrichment: %v", err))
			clientsErr = err
			for i := range snap.Devices {
				d := &snap.Devices[i]
				d.OutletsUnread = prev == nil || prev.DevicesByExt[d.ExternalID].ExternalID == "" || prev.DevicesByExt[d.ExternalID].OutletsUnread
			}
			if prev != nil {
				keepOutlets(&snap, prev)
				keepLinks(&snap, prev)
			}
		} else {
			snap.Capabilities = append(snap.Capabilities, "classic_enrichment", "locate", "sfp_dom", "lldp_links", "outlets", "port_overrides", "realtime_ws")
			if clientsErr != nil {
				snap.PartialErrors = append(snap.PartialErrors, fmt.Sprintf("classic clients: %v", clientsErr))
			}
		}
		if clientsErr != nil && prev != nil {
			keepClients(&snap, prev, cerr == nil)
		}
	}

	return snap, nil
}

// keepOutlets carries the outlets over from the last poll. Without them, a power supply on one that is
// off would look fine again.
func keepOutlets(snap *store.SnapshotPayload, prev *IntegrationSnapshot) {
	for _, outlets := range prev.OutletsByDev {
		for _, o := range outlets {
			o.HasMetering, o.CanCycle, o.CanToggle = false, false, false // nobody knows what it does now
			o.LastSeen = cmp.Or(o.LastSeen, prev.LastSuccessAt)
			snap.Outlets = append(snap.Outlets, o)
		}
	}
}

// keepLinks carries over from the last poll what only the local account reports about connections: the
// links with ports, and what each port knows about its neighbour.
func keepLinks(snap *store.SnapshotPayload, prev *IntegrationSnapshot) {
	known := make(map[string]bool, len(snap.Devices))
	byMAC := make(map[string]string, len(snap.Devices))
	for _, d := range snap.Devices {
		known[d.ExternalID], byMAC[d.MAC] = true, d.ExternalID
	}
	uplinks := make(map[string]string, len(snap.Links))
	for _, l := range snap.Links {
		uplinks[l.DeviceAExtID] = l.DeviceBExtID
	}
	// The API reports a device that now hangs on another one, so its old link is gone.
	moved := make(map[[2]string]bool)
	for _, l := range prev.Links {
		if now := uplinks[l.DeviceAExtID]; l.PortAIdx == 0 && now != "" && now != l.DeviceBExtID {
			moved[[2]string{l.DeviceAExtID, l.DeviceBExtID}] = true
			moved[[2]string{l.DeviceBExtID, l.DeviceAExtID}] = true
		}
	}
	for _, l := range prev.Links {
		if l.PortAIdx > 0 && known[l.DeviceAExtID] && known[l.DeviceBExtID] && !moved[[2]string{l.DeviceAExtID, l.DeviceBExtID}] {
			l.LastSeen = cmp.Or(l.LastSeen, prev.LastSuccessAt)
			snap.Links = append(snap.Links, l)
		}
	}
	for i := range snap.Ports {
		p := &snap.Ports[i]
		old := prev.PortsByDev[p.DeviceExternalID][p.PortIdx]
		if (old.LLDPNeighborName != "" || old.LLDPNeighborMAC != "") && !moved[[2]string{p.DeviceExternalID, byMAC[old.LLDPNeighborMAC]}] {
			p.LLDPNeighborName, p.LLDPNeighborMAC, p.LLDPNeighborPort = old.LLDPNeighborName, old.LLDPNeighborMAC, old.LLDPNeighborPort
			p.NeighborSeen = cmp.Or(old.NeighborSeen, prev.LastSuccessAt)
		}
	}
}

// keepClients carries over from the last poll what only the local account reports about clients: some
// of them, and the ports of the others. listed says that the API gave its own list, so a client from
// that list which is no longer on it has left.
func keepClients(snap *store.SnapshotPayload, prev *IntegrationSnapshot, listed bool) {
	byMAC := make(map[string]int, len(snap.Clients))
	for i, c := range snap.Clients {
		if c.MAC != "" {
			byMAC[c.MAC] = i
		}
	}
	for _, old := range prev.Clients {
		seen := cmp.Or(old.LastSeen, prev.LastSuccessAt)
		if i, here := byMAC[old.MAC]; here {
			c := &snap.Clients[i]
			same := c.ConnectionType == old.ConnectionType && (c.UplinkDeviceID == "" || c.UplinkDeviceID == old.UplinkDeviceID)
			if same && c.UplinkPortIdx <= 0 && old.UplinkPortIdx > 0 {
				c.UplinkDeviceID, c.UplinkPortIdx, c.PortSeen = old.UplinkDeviceID, old.UplinkPortIdx, cmp.Or(old.PortSeen, seen)
			}
			continue
		}
		// The local account calls a client by its MAC address, and the API gives it an ID.
		if listed && old.ClientID != old.MAC {
			continue
		}
		old.LastSeen = seen
		snap.Clients = append(snap.Clients, old)
	}
	onPort := make(map[string]map[int][]store.LiveClient)
	for _, c := range snap.Clients {
		if c.UplinkDeviceID == "" || c.UplinkPortIdx <= 0 {
			continue
		}
		if onPort[c.UplinkDeviceID] == nil {
			onPort[c.UplinkDeviceID] = make(map[int][]store.LiveClient)
		}
		onPort[c.UplinkDeviceID][c.UplinkPortIdx] = append(onPort[c.UplinkDeviceID][c.UplinkPortIdx], c)
	}
	for i := range snap.Ports {
		p := &snap.Ports[i]
		p.ConnectedClients, p.ConnectedClientName, p.ConnectedClientIP, p.ConnectedClientMAC = nil, "", "", ""
		applyPortClients(p, onPort[p.DeviceExternalID][p.PortIdx])
	}
}

// classicSession holds an authenticated local UniFi controller session (UniFi OS or standalone).
type classicSession struct {
	root      string
	apiPrefix string // "/proxy/network/api/s/" or "/api/s/"
	wsPrefix  string // "/proxy/network/wss/s/" or "/wss/s/"
	cookies   []*http.Cookie
	csrfToken string
	siteRef   string
	isUniFiOS bool
	username  string
	password  string
}

// withClassic runs fn with the integration's controller session. If the controller no longer
// accepts a kept session, it logs in once more and runs fn again, so fn must be repeatable.
func (u *UniFiProvider) withClassic(ctx context.Context, client *http.Client, cfg store.Integration, siteInternalRef string, fn func(*classicSession) error) error {
	cs, kept, err := u.openClassic(ctx, client, cfg, siteInternalRef, nil)
	if err != nil {
		return err
	}
	err = fn(cs)
	// A session opened just now can't have expired, so another login wouldn't help it.
	if !kept || !errors.Is(err, errUnauthorized) {
		return err
	}
	if cs, _, err = u.openClassic(ctx, client, cfg, siteInternalRef, cs); err != nil {
		return err
	}
	return fn(cs)
}

// openClassic returns the integration's kept session, or logs in when there is none, when it
// was opened with other settings, or when it is the one the controller rejected.
func (u *UniFiProvider) openClassic(ctx context.Context, client *http.Client, cfg store.Integration, siteInternalRef string, rejected *classicSession) (cs *classicSession, kept bool, err error) {
	u.mu.Lock()
	l := u.logins[cfg.ID]
	if l == nil {
		l = &classicLogin{}
		if u.logins == nil {
			u.logins = make(map[int64]*classicLogin)
		}
		u.logins[cfg.ID] = l
	}
	u.mu.Unlock()

	l.mu.Lock()
	defer l.mu.Unlock()
	if s := l.session; s != nil && s != rejected && s.root == unifiRootURL(cfg.BaseURL) && s.siteRef == siteInternalRef &&
		s.username == cfg.LocalUsername && s.password == cfg.LocalPassword {
		return s, true, nil
	}
	l.session = nil
	if cs, err = u.loginClassic(ctx, client, cfg, siteInternalRef); err != nil {
		return nil, false, err
	}
	l.session = cs
	return cs, false, nil
}

func (u *UniFiProvider) loginClassic(ctx context.Context, client *http.Client, cfg store.Integration, siteInternalRef string) (*classicSession, error) {
	root := unifiRootURL(cfg.BaseURL)
	if root == "" {
		return nil, errors.New("empty unifi root URL")
	}
	if !hasUniFiLocalCreds(cfg) {
		return nil, errors.New("local UniFi username and password are required for this feature")
	}
	if siteInternalRef == "" {
		siteInternalRef = "default"
	}

	creds, err := json.Marshal(map[string]string{
		"username": cfg.LocalUsername,
		"password": cfg.LocalPassword,
	})
	if err != nil {
		return nil, err
	}

	type attempt struct {
		loginPath string
		apiPrefix string
		wsPrefix  string
		unifiOS   bool
	}
	attempts := []attempt{
		{loginPath: "/api/auth/login", apiPrefix: "/proxy/network/api/s/", wsPrefix: "/proxy/network/wss/s/", unifiOS: true},
		{loginPath: "/api/login", apiPrefix: "/api/s/", wsPrefix: "/wss/s/", unifiOS: false},
	}

	var loginErr error
	for _, a := range attempts {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, root+a.loginPath, bytes.NewReader(creds))
		if err != nil {
			loginErr = store.WithoutURL(err)
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			loginErr = store.WithoutURL(err)
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			loginErr = fmt.Errorf("%s returned 404", a.loginPath)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("classic login %s returned %d", a.loginPath, resp.StatusCode)
		}
		return &classicSession{
			root:      root,
			apiPrefix: a.apiPrefix,
			wsPrefix:  a.wsPrefix,
			cookies:   resp.Cookies(),
			csrfToken: resp.Header.Get("X-Csrf-Token"),
			siteRef:   siteInternalRef,
			isUniFiOS: a.unifiOS,
			username:  cfg.LocalUsername,
			password:  cfg.LocalPassword,
		}, nil
	}
	return nil, loginErr
}

func (cs *classicSession) do(ctx context.Context, client *http.Client, method, relPath string, body any, out any) error {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	fullURL := cs.root + cs.apiPrefix + url.PathEscape(cs.siteRef) + relPath
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return store.WithoutURL(err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cs.csrfToken != "" {
		req.Header.Set("X-Csrf-Token", cs.csrfToken)
	}
	for _, c := range cs.cookies {
		req.AddCookie(c)
	}
	resp, err := client.Do(req)
	if err != nil {
		return store.WithoutURL(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := refusal(resp, raw)
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("classic %s %s returned %w: %s", method, relPath, errUnauthorized, msg)
		}
		return fmt.Errorf("classic %s %s returned %d: %s", method, relPath, resp.StatusCode, msg)
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (cs *classicSession) cookieHeader() string {
	parts := make([]string, 0, len(cs.cookies))
	for _, c := range cs.cookies {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// enrichFromClassic adds what the controller only tells a local account. With clientsErr that is all but
// what it knows about clients.
func (u *UniFiProvider) enrichFromClassic(ctx context.Context, client *http.Client, cfg store.Integration, cs *classicSession, snap *store.SnapshotPayload) (clientsErr, err error) {
	// 1. Network configs (for VLAN/CIDR IPAM sync and resolving port native_networkconf_id -> names).
	netNameByID := make(map[string]string)
	netVLANByID := make(map[string]string)
	var restNet struct {
		Data []struct {
			ID          string `json:"_id"`
			Name        string `json:"name"`
			Purpose     string `json:"purpose"`
			VLANEnabled bool   `json:"vlan_enabled"`
			VLAN        int    `json:"vlan"`
			IPSubnet    string `json:"ip_subnet"`
			DHCPDNS1    string `json:"dhcpd_dns_1"`
			DHCPDNS2    string `json:"dhcpd_dns_2"`
			Enabled     *bool  `json:"enabled"`
		} `json:"data"`
	}
	if err := cs.do(ctx, client, http.MethodGet, "/rest/networkconf", nil, &restNet); err == nil {
		existingCIDR := make(map[string]int, len(snap.Networks))
		for i, n := range snap.Networks {
			if n.CIDR != "" {
				existingCIDR[n.CIDR] = i
			}
		}
		for _, rn := range restNet.Data {
			netNameByID[rn.ID] = rn.Name
			vlan := rn.VLAN
			if vlan <= 0 {
				vlan = 1
			}
			if rn.VLAN > 0 {
				netVLANByID[rn.ID] = strconv.Itoa(rn.VLAN)
			}
			if rn.Purpose == "wan" || rn.Purpose == "wan2" || strings.TrimSpace(rn.IPSubnet) == "" {
				continue
			}
			p, err := netip.ParsePrefix(strings.TrimSpace(rn.IPSubnet))
			if err != nil {
				continue
			}
			cidr := p.Masked().String()
			gw := p.Addr().String()
			var dnsList []string
			if strings.TrimSpace(rn.DHCPDNS1) != "" {
				dnsList = append(dnsList, strings.TrimSpace(rn.DHCPDNS1))
			}
			if strings.TrimSpace(rn.DHCPDNS2) != "" {
				dnsList = append(dnsList, strings.TrimSpace(rn.DHCPDNS2))
			}
			enabled := rn.Enabled == nil || *rn.Enabled
			if idx, ok := existingCIDR[cidr]; ok {
				if snap.Networks[idx].Gateway == "" {
					snap.Networks[idx].Gateway = gw
				}
				if snap.Networks[idx].DNS == "" {
					snap.Networks[idx].DNS = strings.Join(dnsList, ", ")
				}
				if snap.Networks[idx].Purpose == "" {
					snap.Networks[idx].Purpose = rn.Purpose
				}
				if snap.Networks[idx].VLANID <= 0 {
					snap.Networks[idx].VLANID = vlan
				}
			} else {
				existingCIDR[cidr] = len(snap.Networks)
				snap.Networks = append(snap.Networks, store.LiveNetwork{
					IntegrationID: cfg.ID,
					SiteID:        cfg.SiteID,
					ExternalID:    rn.ID,
					Name:          rn.Name,
					CIDR:          cidr,
					VLANID:        vlan,
					Gateway:       gw,
					DNS:           strings.Join(dnsList, ", "),
					Purpose:       rn.Purpose,
					Enabled:       enabled,
				})
			}
		}
		if len(snap.Networks) > 0 && !slices.Contains(snap.Capabilities, "ipam_networks") {
			snap.Capabilities = append(snap.Capabilities, "ipam_networks")
		}
	}

	// 2. Full stat/device payload: ports (PoE watts, SFP DOM, admin enable), LLDP, AP radios, smart outlets, temps/fans.
	var statDev struct {
		Data []struct {
			ID          string    `json:"_id"`
			MAC         string    `json:"mac"`
			Model       string    `json:"model"`
			Type        string    `json:"type"`
			Locating    bool      `json:"locating"`
			Upgradable  bool      `json:"upgradable"`
			GeneralTemp flexFloat `json:"general_temperature"`
			FanLevel    int       `json:"fan_level"`
			NumSta      int       `json:"num_sta"`
			Uplink      *struct {
				UplinkMAC        string `json:"uplink_mac"`
				UplinkRemotePort int    `json:"uplink_remote_port"`
				PortIdx          int    `json:"port_idx"`
				Speed            int    `json:"speed"`
			} `json:"uplink"`
			PortTable []struct {
				PortIdx       int       `json:"port_idx"`
				Name          string    `json:"name"`
				Enable        *bool     `json:"enable"`
				FullDuplex    bool      `json:"full_duplex"`
				PoEEnable     bool      `json:"poe_enable"`
				PoEPower      flexFloat `json:"poe_power"`
				PoEMode       string    `json:"poe_mode"`
				TxRate        float64   `json:"tx_bytes-r"`
				RxRate        float64   `json:"rx_bytes-r"`
				NativeNetID   string    `json:"native_networkconf_id"`
				SFPFound      bool      `json:"sfp_found"`
				SFPVendor     string    `json:"sfp_vendor"`
				SFPPart       string    `json:"sfp_part"`
				SFPTemp       flexFloat `json:"sfp_temperature"`
				SFPRxPower    flexFloat `json:"sfp_rxpower"`
				SFPTxPower    flexFloat `json:"sfp_txpower"`
				SFPCompliance string    `json:"sfp_compliance"`
			} `json:"port_table"`
			LLDPTable []struct {
				LocalPortIdx int    `json:"local_port_idx"`
				ChassisID    string `json:"chassis_id"`
				PortID       string `json:"port_id"`
				PortDesc     string `json:"port_desc"`
				SysName      string `json:"sys_name"`
			} `json:"lldp_table"`
			RadioTable []struct {
				Name    string `json:"name"`
				Radio   string `json:"radio"` // ng, na, 6e
				Channel any    `json:"channel"`
				HT      any    `json:"ht"`
				TxPower any    `json:"tx_power"`
			} `json:"radio_table"`
			RadioTableStats []struct {
				Name    string `json:"name"`
				Radio   string `json:"radio"`
				Channel int    `json:"channel"`
				TxPower int    `json:"tx_power"`
				CuTotal int    `json:"cu_total"`
				NumSta  int    `json:"num_sta"`
			} `json:"radio_table_stats"`
			OutletTable []struct {
				Index         int       `json:"index"`
				Name          string    `json:"name"`
				RelayState    bool      `json:"relay_state"`
				CycleEnabled  bool      `json:"cycle_enabled"`
				OutletCaps    int       `json:"outlet_caps"`
				OutletPower   flexFloat `json:"outlet_power"`
				OutletCurrent flexFloat `json:"outlet_current"`
				OutletVoltage flexFloat `json:"outlet_voltage"`
			} `json:"outlet_table"`
		} `json:"data"`
	}
	if err := cs.do(ctx, client, http.MethodGet, "/stat/device", nil, &statDev); err != nil {
		return nil, err
	}

	// 3. Active stations (wired + wireless clients with SSID, signal dBm, channel, band, rates, uptime).
	var statSta struct {
		Data []struct {
			MAC      string  `json:"mac"`
			Hostname string  `json:"hostname"`
			Name     string  `json:"name"`
			IP       string  `json:"ip"`
			FixedIP  string  `json:"fixed_ip"`
			SwMAC    string  `json:"sw_mac"`
			SwPort   int     `json:"sw_port"`
			APMAC    string  `json:"ap_mac"`
			VLAN     int     `json:"vlan"`
			Network  string  `json:"network"`
			ESSID    string  `json:"essid"`
			Signal   int     `json:"signal"`
			Channel  int     `json:"channel"`
			Radio    string  `json:"radio"`
			Uptime   int64   `json:"uptime"`
			TxRate   float64 `json:"tx_bytes-r"`
			RxRate   float64 `json:"rx_bytes-r"`
			IsWired  bool    `json:"is_wired"`
			Blocked  bool    `json:"blocked"`
		} `json:"data"`
	}
	clientsErr = cs.do(ctx, client, http.MethodGet, "/stat/sta", nil, &statSta)

	// 4. Site health (WAN status, ISP, latency, WAN throughput).
	var statHealth struct {
		Data []struct {
			Subsystem string    `json:"subsystem"`
			Status    string    `json:"status"`
			WANIP     string    `json:"wan_ip"`
			ISPName   string    `json:"isp_name"`
			GWMac     string    `json:"gw_mac"`
			Latency   flexFloat `json:"latency"`
			TxRate    float64   `json:"tx_bytes-r"`
			RxRate    float64   `json:"rx_bytes-r"`
			Uptime    flexFloat `json:"uptime"`
			Gateways  []string  `json:"gateways"`
		} `json:"data"`
	}
	if err := cs.do(ctx, client, http.MethodGet, "/stat/health", nil, &statHealth); err == nil {
		for _, h := range statHealth.Data {
			if h.Subsystem != "wan" && h.Subsystem != "wan2" {
				continue
			}
			st := "down"
			if strings.EqualFold(h.Status, "ok") {
				st = "up"
			} else if strings.EqualFold(h.Status, "warning") {
				st = "failover"
			}
			gw := ""
			if len(h.Gateways) > 0 {
				gw = h.Gateways[0]
			}
			wanName := "WAN 1"
			if h.Subsystem == "wan2" {
				wanName = "WAN 2"
			}
			matched := false
			for i := range snap.WANs {
				if strings.EqualFold(snap.WANs[i].Interface, h.Subsystem) || strings.EqualFold(snap.WANs[i].Name, wanName) || (h.Subsystem == "wan" && i == 0) {
					snap.WANs[i].Status = st
					if h.WANIP != "" {
						snap.WANs[i].IP = h.WANIP
					}
					if gw != "" {
						snap.WANs[i].Gateway = gw
					}
					if h.ISPName != "" {
						snap.WANs[i].ISP = h.ISPName
					}
					if h.Latency > 0 {
						snap.WANs[i].LatencyMS = float64(h.Latency)
					}
					snap.WANs[i].TxBps = int64(h.TxRate * 8)
					snap.WANs[i].RxBps = int64(h.RxRate * 8)
					matched = true
					break
				}
			}
			if !matched && (h.WANIP != "" || h.ISPName != "" || h.Status != "") {
				snap.WANs = append(snap.WANs, store.LiveWAN{
					IntegrationID: cfg.ID,
					SiteID:        cfg.SiteID,
					Name:          wanName,
					Interface:     h.Subsystem,
					Status:        st,
					IP:            h.WANIP,
					Gateway:       gw,
					ISP:           h.ISPName,
					LatencyMS:     float64(h.Latency),
					TxBps:         int64(h.TxRate * 8),
					RxBps:         int64(h.RxRate * 8),
				})
			}
		}
	}

	// Build device lookups by MAC and ExternalID.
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

	seenLinks := make(map[string]bool)
	addLink := func(devA string, portA int, devB string, portB int, speed int, src string) {
		if devA == "" || devB == "" || devA == devB || portA <= 0 || portB <= 0 {
			return
		}
		a, pA, b, pB := devA, portA, devB, portB
		if a > b || (a == b && pA > pB) {
			a, pA, b, pB = b, pB, a, pA
		}
		k := fmt.Sprintf("%s:%d-%s:%d", a, pA, b, pB)
		if seenLinks[k] {
			return
		}
		seenLinks[k] = true
		snap.Links = append(snap.Links, store.DiscoveredLink{
			IntegrationID: cfg.ID,
			DeviceAExtID:  a,
			PortAIdx:      pA,
			DeviceBExtID:  b,
			PortBIdx:      pB,
			SpeedMbps:     speed,
			Source:        src,
		})
	}

	// Apply per-device and per-port classic telemetry.
	classicRadiosByDev := make(map[string][]store.LiveRadio)
	for _, cd := range statDev.Data {
		extID, ok := devExtByMAC[strings.ToLower(cd.MAC)]
		if !ok {
			continue
		}
		dIdx := devIdxByExt[extID]
		dev := &snap.Devices[dIdx]

		dev.Locating = cd.Locating
		dev.UpdateAvailable = cd.Upgradable
		if cd.GeneralTemp > 0 {
			dev.TempC = float64(cd.GeneralTemp)
		}
		if cd.FanLevel > 0 {
			dev.FanPct = cd.FanLevel
		}
		if cd.NumSta > 0 {
			dev.ClientsCount = cd.NumSta
		}
		if pl := productLineFromClassicType(cd.Type, cd.Model); pl != "" {
			dev.ProductLine = pl
		}
		dev.Capabilities = appendUniqueStr(dev.Capabilities, "locate")
		if len(cd.PortTable) > 0 {
			dev.Capabilities = appendUniqueStr(dev.Capabilities, "port_toggle", "poe_toggle")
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
			if pt.Enable != nil {
				lp.AdminDisabled = !*pt.Enable
			}
			lp.FullDuplex = pt.FullDuplex
			lp.PoEMode = strings.TrimSpace(pt.PoEMode)
			lp.CanToggleAdmin = true
			if lp.PoEEnabled || pt.PoEEnable || lp.PoEMode != "" {
				lp.CanTogglePoE = true
			}
			if pt.TxRate > 0 {
				lp.TxBps = int64(pt.TxRate * 8)
			}
			if pt.RxRate > 0 {
				lp.RxBps = int64(pt.RxRate * 8)
			}
			if pt.NativeNetID != "" {
				if name, ok := netNameByID[pt.NativeNetID]; ok {
					lp.NativeNetwork = name
				}
				if v, ok := netVLANByID[pt.NativeNetID]; ok && lp.VLAN == "" {
					lp.VLAN = v
				}
			}
			if pt.PoEPower > 0 || (pt.PoEEnable && strings.EqualFold(pt.PoEMode, "auto")) {
				w := float64(pt.PoEPower)
				lp.PoEPowerW = math.Round(w*10) / 10
				lp.PoEWattsKnown = true
				if w > 0 {
					lp.PoEActive = true
				}
				devPoE += w
				hasPoE = true
			}
			if pt.SFPFound {
				lp.SFPPresent = true
				lp.SFPVendor = strings.TrimSpace(pt.SFPVendor)
				lp.SFPPart = strings.TrimSpace(pt.SFPPart)
				lp.SFPTempC = math.Round(float64(pt.SFPTemp)*10) / 10
				lp.SFPRxDBm = math.Round(float64(pt.SFPRxPower)*100) / 100
				lp.SFPTxDBm = math.Round(float64(pt.SFPTxPower)*100) / 100
				lp.SFPCompliance = strings.TrimSpace(pt.SFPCompliance)
			}
		}
		if hasPoE {
			dev.PoETotalW = math.Round(devPoE*10) / 10
			dev.PoEWattsKnown = true
		}

		// LLDP neighbors + discovered inter-device links.
		neighboursAt := map[int][]lldpNeighbour{}
		for _, ll := range cd.LLDPTable {
			pos, found := portIdxPos[portKey{extID, ll.LocalPortIdx}]
			if found {
				on := append(neighboursAt[ll.LocalPortIdx], lldpNeighbour{
					name: strings.TrimSpace(ll.SysName),
					mac:  strings.ToLower(strings.TrimSpace(ll.ChassisID)),
					port: lldpPortName(ll.PortID, ll.PortDesc),
				})
				neighboursAt[ll.LocalPortIdx] = on
				n := theNeighbour(on)
				p := &snap.Ports[pos]
				p.LLDPNeighborName, p.LLDPNeighborMAC, p.LLDPNeighborPort = n.name, n.mac, n.port
			}
			if remoteExt, ok := devExtByMAC[strings.ToLower(strings.TrimSpace(ll.ChassisID))]; ok {
				if remotePort := parsePortIndexHint(ll.PortID, ll.PortDesc); remotePort > 0 {
					speed := 0
					if found {
						speed = snap.Ports[pos].SpeedMbps
					}
					addLink(extID, ll.LocalPortIdx, remoteExt, remotePort, speed, "lldp")
				}
			}
		}
		if cd.Uplink != nil && cd.Uplink.UplinkMAC != "" && cd.Uplink.UplinkRemotePort > 0 && cd.Uplink.PortIdx > 0 {
			if remoteExt, ok := devExtByMAC[strings.ToLower(cd.Uplink.UplinkMAC)]; ok {
				addLink(extID, cd.Uplink.PortIdx, remoteExt, cd.Uplink.UplinkRemotePort, cd.Uplink.Speed, "uplink")
			}
		}

		// AP Radio table stats.
		if len(cd.RadioTableStats) > 0 {
			widthByRadio := make(map[string]int, len(cd.RadioTable))
			for _, rt := range cd.RadioTable {
				widthByRadio[rt.Name] = parseFlexIntAny(rt.HT)
			}
			for _, rs := range cd.RadioTableStats {
				classicRadiosByDev[extID] = append(classicRadiosByDev[extID], store.LiveRadio{
					IntegrationID:    cfg.ID,
					DeviceExternalID: extID,
					Band:             classicRadioBand(rs.Radio),
					Channel:          rs.Channel,
					WidthMHz:         widthByRadio[rs.Name],
					TxPowerDBm:       rs.TxPower,
					UtilizationPct:   rs.CuTotal,
					ClientsCount:     rs.NumSta,
				})
			}
		}

		// Smart power outlets (USP-Plug, USP-Strip, USP-PDU-Pro).
		if len(cd.OutletTable) > 0 {
			dev.Capabilities = appendUniqueStr(dev.Capabilities, "outlet_cycle", "outlet_toggle")
			for _, ot := range cd.OutletTable {
				name := strings.TrimSpace(ot.Name)
				if name == "" {
					name = fmt.Sprintf("Outlet %d", ot.Index)
				}
				hasMeter := ot.OutletPower > 0 || ot.OutletCurrent > 0 || ot.OutletVoltage > 0 || (ot.OutletCaps&2) != 0
				snap.Outlets = append(snap.Outlets, store.LiveOutlet{
					IntegrationID:    cfg.ID,
					DeviceExternalID: extID,
					Index:            ot.Index,
					Name:             name,
					RelayState:       ot.RelayState,
					CycleEnabled:     ot.CycleEnabled,
					HasMetering:      hasMeter,
					PowerW:           math.Round(float64(ot.OutletPower)*10) / 10,
					CurrentA:         math.Round(float64(ot.OutletCurrent)*100) / 100,
					VoltageV:         math.Round(float64(ot.OutletVoltage)*10) / 10,
					CanCycle:         true,
					CanToggle:        true,
				})
			}
		}
	}

	if len(classicRadiosByDev) > 0 {
		// Replace v1 radio shells with richer classic radio_table_stats (includes channel utilization + client counts).
		kept := snap.Radios[:0]
		for _, r := range snap.Radios {
			if _, replaced := classicRadiosByDev[r.DeviceExternalID]; !replaced {
				kept = append(kept, r)
			}
		}
		for _, rs := range classicRadiosByDev {
			kept = append(kept, rs...)
		}
		snap.Radios = kept
	}

	// Enrich clients (both wired and wireless) and map wired clients to switch ports.
	clientIdxByMAC := make(map[string]int, len(snap.Clients))
	for i, c := range snap.Clients {
		if c.MAC != "" {
			clientIdxByMAC[strings.ToLower(c.MAC)] = i
		}
	}
	clientsByWLAN := make(map[string]int)
	classicClientsByPort := make(map[portKey][]store.LiveClient)

	for _, st := range statSta.Data {
		mac := strings.ToLower(strings.TrimSpace(st.MAC))
		if mac == "" {
			continue
		}
		name := strings.TrimSpace(st.Name)
		if name == "" {
			name = strings.TrimSpace(st.Hostname)
		}
		if name == "" {
			name = mac
		}
		vlan := ""
		if st.VLAN > 0 {
			vlan = strconv.Itoa(st.VLAN)
		}
		connType := "wireless"
		uplinkExt := devExtByMAC[strings.ToLower(st.APMAC)]
		uplinkPort := 0
		if st.IsWired {
			connType = "wired"
			uplinkExt = devExtByMAC[strings.ToLower(st.SwMAC)]
			uplinkPort = st.SwPort
		} else if st.ESSID != "" {
			clientsByWLAN[st.ESSID]++
		}

		enriched := store.LiveClient{
			IntegrationID:  cfg.ID,
			SiteID:         cfg.SiteID,
			ClientID:       mac,
			Name:           name,
			Hostname:       st.Hostname,
			MAC:            mac,
			IP:             st.IP,
			FixedIP:        st.FixedIP,
			ConnectionType: connType,
			UplinkDeviceID: uplinkExt,
			UplinkPortIdx:  uplinkPort,
			VLAN:           vlan,
			NetworkName:    st.Network,
			SSID:           st.ESSID,
			SignalDBm:      st.Signal,
			Channel:        st.Channel,
			RadioBand:      classicRadioBand(st.Radio),
			UptimeSec:      st.Uptime,
			TxBps:          int64(st.TxRate * 8),
			RxBps:          int64(st.RxRate * 8),
			IsBlocked:      st.Blocked,
			CanReconnect:   true,
			CanBlock:       true,
		}

		if idx, exists := clientIdxByMAC[mac]; exists {
			cur := &snap.Clients[idx]
			if cur.Name == "" || cur.Name == cur.MAC {
				cur.Name = enriched.Name
			}
			if cur.Hostname == "" {
				cur.Hostname = enriched.Hostname
			}
			if cur.IP == "" {
				cur.IP = enriched.IP
			}
			cur.FixedIP = enriched.FixedIP
			if cur.UplinkDeviceID == "" {
				cur.UplinkDeviceID = enriched.UplinkDeviceID
			}
			if cur.UplinkPortIdx <= 0 {
				cur.UplinkPortIdx = enriched.UplinkPortIdx
			}
			if cur.VLAN == "" {
				cur.VLAN = enriched.VLAN
			}
			cur.NetworkName = enriched.NetworkName
			cur.SSID = enriched.SSID
			cur.SignalDBm = enriched.SignalDBm
			cur.Channel = enriched.Channel
			cur.RadioBand = enriched.RadioBand
			cur.UptimeSec = enriched.UptimeSec
			cur.TxBps = enriched.TxBps
			cur.RxBps = enriched.RxBps
			cur.IsBlocked = enriched.IsBlocked
		} else {
			clientIdxByMAC[mac] = len(snap.Clients)
			snap.Clients = append(snap.Clients, enriched)
		}

		if st.IsWired && uplinkExt != "" && uplinkPort > 0 {
			k := portKey{uplinkExt, uplinkPort}
			classicClientsByPort[k] = append(classicClientsByPort[k], enriched)
		}
	}

	for i := range snap.WLANs {
		if cnt, ok := clientsByWLAN[snap.WLANs[i].Name]; ok {
			snap.WLANs[i].ClientsCount = cnt
		}
	}
	for k, clist := range classicClientsByPort {
		if pos, ok := portIdxPos[k]; ok {
			applyPortClients(&snap.Ports[pos], clist)
			if snap.Ports[pos].VLAN == "" && clist[0].VLAN != "" {
				snap.Ports[pos].VLAN = clist[0].VLAN
			}
		}
	}

	return clientsErr, nil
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

// ExecuteAction runs audited day-2 operational actions via UniFi v1 API with classic controller support.
func (u *UniFiProvider) ExecuteAction(ctx context.Context, client *http.Client, cfg store.Integration, req ActionRequest) (ActionResult, error) {
	if client == nil {
		client = newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	}
	apiBase, siteID, siteInternalRef, err := u.resolveBaseAndSite(ctx, client, cfg)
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

	case "locate_device":
		// Official UniFi Network v1 /devices/{id}/actions only supports RESTART;
		// Locate LED uses classic /cmd/devmgr set-locate / unset-locate.
		if !hasUniFiLocalCreds(cfg) {
			return ActionResult{Status: "error"}, errors.New("locate LED requires optional UniFi local admin credentials (UniFi v1 API only supports RESTART)")
		}
		if strings.TrimSpace(req.MAC) == "" {
			return ActionResult{Status: "error"}, errors.New("device MAC address is required for locate LED")
		}
		cmd := "set-locate"
		msg := "Locate LED enabled"
		if !req.Enable {
			cmd = "unset-locate"
			msg = "Locate LED disabled"
		}
		if err := u.withClassic(ctx, client, cfg, siteInternalRef, func(cs *classicSession) error {
			return cs.do(ctx, client, http.MethodPost, "/cmd/devmgr", map[string]string{
				"cmd": cmd,
				"mac": strings.ToLower(strings.TrimSpace(req.MAC)),
			}, nil)
		}); err != nil {
			return ActionResult{Status: "error"}, err
		}
		return ActionResult{Status: "ok", Message: msg}, nil

	case "toggle_poe_port":
		if req.PortIdx < 1 || strings.TrimSpace(req.MAC) == "" {
			return ActionResult{Status: "error"}, errors.New("device MAC and port index are required for PoE toggle")
		}
		mode := "off"
		if req.Enable {
			mode = "auto"
		}
		if err := u.withClassic(ctx, client, cfg, siteInternalRef, func(cs *classicSession) error {
			return cs.updatePortOverride(ctx, client, req.MAC, req.PortIdx, func(ov map[string]any) {
				ov["poe_mode"] = mode
			})
		}); err != nil {
			return ActionResult{Status: "error"}, err
		}
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Port %d PoE set to %s", req.PortIdx, mode)}, nil

	case "toggle_port_admin":
		if req.PortIdx < 1 || strings.TrimSpace(req.MAC) == "" {
			return ActionResult{Status: "error"}, errors.New("device MAC and port index are required for port enable/disable")
		}
		disabled := !req.Enable
		if err := u.withClassic(ctx, client, cfg, siteInternalRef, func(cs *classicSession) error {
			return cs.updatePortOverride(ctx, client, req.MAC, req.PortIdx, func(ov map[string]any) {
				ov["disabled"] = disabled
			})
		}); err != nil {
			return ActionResult{Status: "error"}, err
		}
		stateLabel := "enabled"
		if disabled {
			stateLabel = "disabled"
		}
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Port %d administratively %s", req.PortIdx, stateLabel)}, nil

	case "power_cycle_outlet":
		if req.OutletIdx < 1 || strings.TrimSpace(req.MAC) == "" {
			return ActionResult{Status: "error"}, errors.New("device MAC and outlet index are required for outlet power cycle")
		}
		if err := u.withClassic(ctx, client, cfg, siteInternalRef, func(cs *classicSession) error {
			return cs.do(ctx, client, http.MethodPost, "/cmd/devmgr", map[string]any{
				"cmd":      "power-cycle",
				"mac":      strings.ToLower(strings.TrimSpace(req.MAC)),
				"port_idx": req.OutletIdx,
			}, nil)
		}); err != nil {
			return ActionResult{Status: "error"}, err
		}
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Power-cycled outlet %d", req.OutletIdx)}, nil

	case "toggle_outlet":
		if req.OutletIdx < 1 || strings.TrimSpace(req.MAC) == "" {
			return ActionResult{Status: "error"}, errors.New("device MAC and outlet index are required for outlet toggle")
		}
		if err := u.withClassic(ctx, client, cfg, siteInternalRef, func(cs *classicSession) error {
			return cs.updateOutletOverride(ctx, client, req.MAC, req.OutletIdx, req.Enable)
		}); err != nil {
			return ActionResult{Status: "error"}, err
		}
		label := "OFF"
		if req.Enable {
			label = "ON"
		}
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Outlet %d switched %s", req.OutletIdx, label)}, nil

	case "reconnect_client", "block_client", "unblock_client":
		return u.executeClientAction(ctx, client, cfg, apiBase, siteID, siteInternalRef, req)

	default:
		return ActionResult{Status: "error"}, fmt.Errorf("unsupported UniFi action %q", req.Action)
	}
}

func (u *UniFiProvider) executeClientAction(ctx context.Context, client *http.Client, cfg store.Integration, apiBase, siteID, siteInternalRef string, req ActionRequest) (ActionResult, error) {
	v1Action := ""
	classicCmd := ""
	okMsg := ""
	switch req.Action {
	case "reconnect_client":
		v1Action = "RECONNECT"
		classicCmd = "kick-sta"
		okMsg = "Client reconnect triggered"
	case "block_client":
		v1Action = "BLOCK"
		classicCmd = "block-sta"
		okMsg = "Client blocked"
	case "unblock_client":
		v1Action = "UNBLOCK"
		classicCmd = "unblock-sta"
		okMsg = "Client unblocked"
	}

	if isUUID(req.ClientID) {
		path := fmt.Sprintf("/sites/%s/clients/%s/actions", url.PathEscape(siteID), url.PathEscape(req.ClientID))
		if _, err := u.doJSON(ctx, client, cfg, apiBase, http.MethodPost, path, map[string]string{"action": v1Action}, nil); err == nil {
			return ActionResult{Status: "ok", Message: okMsg}, nil
		} else if !hasUniFiLocalCreds(cfg) {
			return ActionResult{Status: "error"}, err
		}
	}

	mac := strings.ToLower(strings.TrimSpace(req.MAC))
	if mac == "" {
		mac = strings.ToLower(strings.TrimSpace(req.ClientID))
	}
	if mac == "" {
		return ActionResult{Status: "error"}, errors.New("client ID or MAC address is required")
	}
	if err := u.withClassic(ctx, client, cfg, siteInternalRef, func(cs *classicSession) error {
		return cs.do(ctx, client, http.MethodPost, "/cmd/stamgr", map[string]string{
			"cmd": classicCmd,
			"mac": mac,
		}, nil)
	}); err != nil {
		return ActionResult{Status: "error"}, err
	}
	return ActionResult{Status: "ok", Message: okMsg}, nil
}

func (cs *classicSession) updatePortOverride(ctx context.Context, client *http.Client, mac string, portIdx int, mutate func(map[string]any)) error {
	devID, overrides, err := cs.fetchDeviceOverrides(ctx, client, mac, "port_overrides")
	if err != nil {
		return err
	}
	found := false
	for i := range overrides {
		if parseFlexIntAny(overrides[i]["port_idx"]) == portIdx {
			mutate(overrides[i])
			found = true
			break
		}
	}
	if !found {
		entry := map[string]any{
			"port_idx":           portIdx,
			"setting_preference": "manual",
		}
		mutate(entry)
		overrides = append(overrides, entry)
	}
	return cs.do(ctx, client, http.MethodPut, "/rest/device/"+url.PathEscape(devID), map[string]any{
		"port_overrides": overrides,
	}, nil)
}

func (cs *classicSession) updateOutletOverride(ctx context.Context, client *http.Client, mac string, outletIdx int, relayState bool) error {
	devID, overrides, err := cs.fetchDeviceOverrides(ctx, client, mac, "outlet_overrides")
	if err != nil {
		return err
	}
	found := false
	for i := range overrides {
		if parseFlexIntAny(overrides[i]["index"]) == outletIdx {
			overrides[i]["relay_state"] = relayState
			found = true
			break
		}
	}
	if !found {
		overrides = append(overrides, map[string]any{
			"index":       outletIdx,
			"relay_state": relayState,
		})
	}
	return cs.do(ctx, client, http.MethodPut, "/rest/device/"+url.PathEscape(devID), map[string]any{
		"outlet_overrides": overrides,
	}, nil)
}

func (cs *classicSession) fetchDeviceOverrides(ctx context.Context, client *http.Client, mac, field string) (string, []map[string]any, error) {
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	cleanMAC := strings.ToLower(strings.TrimSpace(mac))
	if err := cs.do(ctx, client, http.MethodGet, "/stat/device/"+url.PathEscape(cleanMAC), nil, &resp); err != nil || len(resp.Data) == 0 {
		// Fallback to full /stat/device scan when single-MAC path isn't supported.
		if err2 := cs.do(ctx, client, http.MethodGet, "/stat/device", nil, &resp); err2 != nil {
			if err != nil {
				return "", nil, err
			}
			return "", nil, err2
		}
	}
	for _, dev := range resp.Data {
		dmac, _ := dev["mac"].(string)
		if !strings.EqualFold(strings.TrimSpace(dmac), cleanMAC) {
			continue
		}
		devID, _ := dev["_id"].(string)
		if devID == "" {
			return "", nil, errors.New("unifi device missing internal _id")
		}
		var overrides []map[string]any
		if rawList, ok := dev[field].([]any); ok {
			for _, item := range rawList {
				if m, ok := item.(map[string]any); ok {
					overrides = append(overrides, m)
				}
			}
		}
		return devID, overrides, nil
	}
	return "", nil, fmt.Errorf("device %s not found on local UniFi controller", cleanMAC)
}

func inferUniFiProductLine(model string, features []string) string {
	m := strings.ToUpper(strings.TrimSpace(model))
	switch {
	case strings.Contains(m, "USP-PLUG") || strings.Contains(m, "USPPLUG") || strings.Contains(m, "PLUG"):
		return "plug"
	case strings.Contains(m, "PDU") || strings.Contains(m, "STRIP"):
		return "pdu"
	case strings.Contains(m, "UDM") || strings.Contains(m, "UCG") || strings.Contains(m, "UXG") || strings.Contains(m, "EFG") || strings.Contains(m, "USG"):
		return "gateway"
	case strings.Contains(m, "USW") || strings.Contains(m, "SWITCH") || strings.Contains(m, "AGG"):
		return "switch"
	case strings.Contains(m, "U7") || strings.Contains(m, "U6") || strings.Contains(m, "UAP") || strings.Contains(m, "AP"):
		return "ap"
	}
	for _, f := range features {
		switch strings.ToLower(f) {
		case "switching":
			return "switch"
		case "accesspoint":
			return "ap"
		}
	}
	return "switch"
}

func productLineFromClassicType(typ, model string) string {
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "udm", "ugw", "uxg":
		return "gateway"
	case "usw":
		return "switch"
	case "uap":
		return "ap"
	case "usp":
		if strings.Contains(strings.ToUpper(model), "PLUG") {
			return "plug"
		}
		return "pdu"
	default:
		return ""
	}
}

func formatFreqBand(ghz float64) string {
	switch {
	case ghz >= 5.9:
		return "6 GHz"
	case ghz >= 4.5:
		return "5 GHz"
	default:
		return "2.4 GHz"
	}
}

func classicRadioBand(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "ng", "2g", "2.4":
		return "2.4 GHz"
	case "na", "5g", "5":
		return "5 GHz"
	case "6e", "6g", "6":
		return "6 GHz"
	default:
		return strings.TrimSpace(code)
	}
}

func parseFlexIntAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}

func parsePortIndexHint(portID, portDesc string) int {
	for _, cand := range []string{portID, portDesc} {
		s := strings.TrimSpace(cand)
		if s == "" {
			continue
		}
		if n, err := strconv.Atoi(s); err == nil && n > 0 && n <= 128 {
			return n
		}
		lower := strings.ToLower(s)
		for _, prefix := range []string{"port ", "port", "eth", "gi0/", "te0/", "sfp"} {
			if strings.HasPrefix(lower, prefix) {
				rest := strings.TrimSpace(s[len(prefix):])
				if n, err := strconv.Atoi(rest); err == nil && n > 0 && n <= 128 {
					return n
				}
			}
		}
	}
	return 0
}

func appendUniqueStr(slice []string, items ...string) []string {
	for _, item := range items {
		if !slices.Contains(slice, item) {
			slice = append(slice, item)
		}
	}
	return slice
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
