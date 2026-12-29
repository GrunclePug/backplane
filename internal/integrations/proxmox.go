package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// ProxmoxProvider talks to the Proxmox VE REST API using PVEAPIToken authentication.
type ProxmoxProvider struct{}

// flexInt decodes a JSON number, quoted integer string, null, or non-numeric placeholder (e.g. "N/A").
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		unq, err := strconv.Unquote(s)
		if err != nil {
			*f = 0
			return nil
		}
		unq = strings.TrimSpace(unq)
		if unq == "" {
			*f = 0
			return nil
		}
		n, err := strconv.Atoi(unq)
		if err != nil {
			*f = 0
			return nil
		}
		*f = flexInt(n)
		return nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		if fl, ferr := strconv.ParseFloat(s, 64); ferr == nil {
			*f = flexInt(int(fl))
			return nil
		}
		*f = 0
		return nil
	}
	*f = flexInt(n)
	return nil
}

// flexInt64 decodes a JSON integer, float, quoted number string, or null into int64.
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		unq, err := strconv.Unquote(s)
		if err != nil {
			*f = 0
			return nil
		}
		s = strings.TrimSpace(unq)
		if s == "" {
			*f = 0
			return nil
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = flexInt64(n)
		return nil
	}
	if fl, err := strconv.ParseFloat(s, 64); err == nil {
		*f = flexInt64(int64(fl))
		return nil
	}
	*f = 0
	return nil
}

func proxmoxAuthHeader(cfg store.Integration) string {
	key := strings.TrimSpace(cfg.APIKey)
	if strings.HasPrefix(key, "PVEAPIToken=") {
		return key
	}
	user := strings.TrimSpace(cfg.Username)
	if user != "" && !strings.Contains(key, "=") {
		return fmt.Sprintf("PVEAPIToken=%s=%s", user, key)
	}
	return "PVEAPIToken=" + key
}

func (p *ProxmoxProvider) doJSON(ctx context.Context, client *http.Client, cfg store.Integration, method, path string, out any) (int, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return 0, errors.New("proxmox base URL is required")
	}
	if client == nil {
		client = newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+"/api2/json"+path, nil)
	if err != nil {
		return 0, fmt.Errorf("create proxmox request: %w", store.WithoutURL(err))
	}
	req.Header.Set("Authorization", proxmoxAuthHeader(cfg))
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("proxmox %s %s: %w", method, path, store.WithoutURL(err))
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read proxmox response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return resp.StatusCode, fmt.Errorf("proxmox %s %s returned %d: %s", method, path, resp.StatusCode, msg)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode proxmox %s: %w", path, err)
		}
	}
	return resp.StatusCode, nil
}

type pveEnvelope[T any] struct {
	Data T `json:"data"`
}

type pveClusterResource struct {
	Type     string  `json:"type"` // node, qemu, lxc
	Node     string  `json:"node"`
	VMID     flexInt `json:"vmid"`
	Name     string  `json:"name"`
	Status   string  `json:"status"`
	Template flexInt `json:"template"`
	CPU      float64 `json:"cpu"`
	Mem      int64   `json:"mem"`
	MaxMem   int64   `json:"maxmem"`
	Uptime   int64   `json:"uptime"`
}

type pveNode struct {
	Node   string  `json:"node"`
	Status string  `json:"status"`
	CPU    float64 `json:"cpu"`
	Mem    int64   `json:"mem"`
	MaxMem int64   `json:"maxmem"`
	Uptime int64   `json:"uptime"`
}

type pveGuest struct {
	VMID     flexInt `json:"vmid"`
	Name     string  `json:"name"`
	Status   string  `json:"status"`
	Template flexInt `json:"template"`
	CPU      float64 `json:"cpu"`
	Mem      int64   `json:"mem"`
	MaxMem   int64   `json:"maxmem"`
	Uptime   int64   `json:"uptime"`
}

// Poll discovers Proxmox VE cluster nodes, QEMU VMs, and LXC containers via /cluster/resources
// (falling back to /nodes if cluster resource access is restricted) plus best-effort guest IPs.
func (p *ProxmoxProvider) Poll(ctx context.Context, client *http.Client, cfg store.Integration, _ *IntegrationSnapshot) (store.SnapshotPayload, error) {
	if client == nil {
		client = newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	}
	var snap store.SnapshotPayload
	snap.Capabilities = []string{"cluster_resources", "upid_tasks"}
	filterNode := strings.TrimSpace(cfg.SiteRef)

	var resResp pveEnvelope[[]pveClusterResource]
	code, err := p.doJSON(ctx, client, cfg, http.MethodGet, "/cluster/resources", &resResp)
	if err == nil {
		for _, r := range resResp.Data {
			if filterNode != "" && !strings.EqualFold(filterNode, r.Node) {
				continue
			}
			switch r.Type {
			case "node":
				memPct := 0.0
				if r.MaxMem > 0 {
					memPct = 100.0 * float64(r.Mem) / float64(r.MaxMem)
				}
				state := "offline"
				if strings.EqualFold(r.Status, "online") {
					state = "online"
				}
				snap.Devices = append(snap.Devices, store.LiveDevice{
					IntegrationID: cfg.ID,
					SiteID:        cfg.SiteID,
					ExternalID:    r.Node,
					Name:          r.Node,
					Model:         "Proxmox VE Node",
					Kind:          "proxmox_node",
					ProductLine:   "server",
					ConsoleURL:    strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
					State:         state,
					UptimeSec:     r.Uptime,
					CPUPct:        r.CPU * 100.0,
					MemPct:        memPct,
					Capabilities:  []string{"vm_control"},
				})
			case "qemu", "lxc":
				if int(r.Template) != 0 {
					continue
				}
				snap.Guests = append(snap.Guests, store.LiveGuest{
					IntegrationID: cfg.ID,
					SiteID:        cfg.SiteID,
					NodeName:      r.Node,
					GuestType:     r.Type,
					VMID:          int(r.VMID),
					Name:          r.Name,
					Status:        strings.ToLower(r.Status),
					CPUPct:        r.CPU * 100.0,
					MemUsedBytes:  r.Mem,
					MemMaxBytes:   r.MaxMem,
					UptimeSec:     r.Uptime,
				})
			}
		}
	} else if code == http.StatusForbidden || code == http.StatusNotFound || code == http.StatusNotImplemented {
		snap.PartialErrors = append(snap.PartialErrors, fmt.Sprintf("cluster/resources unavailable (%d), using /nodes fallback", code))
		if err := p.pollNodesFallback(ctx, client, cfg, filterNode, &snap); err != nil {
			return store.SnapshotPayload{}, err
		}
	} else {
		return store.SnapshotPayload{}, err
	}

	// Best-effort per-node hardware discovery (physical NICs + physical drives) and guest IPs.
	p.populateNodeHardware(ctx, client, cfg, &snap)
	p.populateGuestIPs(ctx, client, cfg, snap.Guests)
	if len(snap.Ports) > 0 {
		snap.Capabilities = append(snap.Capabilities, "interfaces")
	}
	if len(snap.Drives) > 0 {
		snap.Capabilities = append(snap.Capabilities, "drives")
	}
	return snap, nil
}

type pveNetIface struct {
	Iface       string  `json:"iface"`
	Type        string  `json:"type"` // eth, bridge, bond, vlan, ...
	Active      flexInt `json:"active"`
	Address     string  `json:"address"`
	CIDR        string  `json:"cidr"`
	BridgePorts string  `json:"bridge_ports"`
	Slaves      string  `json:"slaves"`
	Comments    string  `json:"comments"`
	Speed       flexInt `json:"speed"`
}

type pveDisk struct {
	DevPath string    `json:"devpath"`
	Type    string    `json:"type"` // nvme, ssd, hdd, unknown
	Model   string    `json:"model"`
	Vendor  string    `json:"vendor"`
	Serial  string    `json:"serial"`
	Size    flexInt64 `json:"size"`
	Health  string    `json:"health"`
	RPM     flexInt   `json:"rpm"`
	Used    string    `json:"used"`
	Bus     string    `json:"bus"`
}

func (p *ProxmoxProvider) populateNodeHardware(ctx context.Context, client *http.Client, cfg store.Integration, snap *store.SnapshotPayload) {
	for i := range snap.Devices {
		dev := &snap.Devices[i]
		if dev.Kind != "proxmox_node" || dev.State != "online" {
			continue
		}
		escNode := url.PathEscape(dev.ExternalID)

		// 1. Physical network interfaces via GET /nodes/{node}/network.
		netCtx, netCancel := context.WithTimeout(ctx, 4*time.Second)
		var netResp pveEnvelope[[]pveNetIface]
		if _, err := p.doJSON(netCtx, client, cfg, http.MethodGet, "/nodes/"+escNode+"/network", &netResp); err == nil {
			memberOf := map[string]string{}
			activeParent := map[string]bool{}
			var eths []pveNetIface
			for _, nif := range netResp.Data {
				if dev.IP == "" {
					if ip := firstUsableIP(nif.CIDR); ip != "" {
						dev.IP = ip
					} else if ip := firstUsableIP(nif.Address); ip != "" {
						dev.IP = ip
					}
				}
				switch strings.ToLower(strings.TrimSpace(nif.Type)) {
				case "bridge", "ovsbridge":
					for _, m := range strings.Fields(nif.BridgePorts) {
						memberOf[m] = nif.Iface
						if int(nif.Active) > 0 {
							activeParent[m] = true
						}
					}
				case "bond", "ovsbond":
					for _, m := range strings.Fields(nif.Slaves) {
						memberOf[m] = nif.Iface
						if int(nif.Active) > 0 {
							activeParent[m] = true
						}
					}
				case "eth":
					if nif.Iface != "" && !isVirtualInterface(nif.Iface) {
						eths = append(eths, nif)
					}
				}
			}
			slices.SortFunc(eths, func(a, b pveNetIface) int {
				return naturalCompare(a.Iface, b.Iface)
			})
			for idx, nif := range eths {
				up := int(nif.Active) > 0 || activeParent[nif.Iface]
				state := "DOWN"
				if up {
					state = "UP"
				}
				speed := int(nif.Speed)
				hint := strings.TrimSpace(nif.Iface + " " + nif.Comments)
				if speed <= 0 {
					speed = parseMediaSpeedMbps(nif.Comments)
				}
				conn := connectorForSpeedAndHint(speed, hint)
				activeSpeed := 0
				if up {
					activeSpeed = speed
				}
				netLabel := memberOf[nif.Iface]
				if netLabel == "" && nif.CIDR != "" {
					netLabel = nif.CIDR
				}
				snap.Ports = append(snap.Ports, store.LivePort{
					IntegrationID:    cfg.ID,
					DeviceExternalID: dev.ExternalID,
					PortIdx:          idx + 1,
					NameIsID:         true,
					Name:             nif.Iface,
					Connector:        conn,
					State:            state,
					SpeedMbps:        activeSpeed,
					MaxSpeedMbps:     speed,
					NativeNetwork:    netLabel,
				})
			}
		}
		netCancel()

		// 2. Physical disks via GET /nodes/{node}/disks/list.
		diskCtx, diskCancel := context.WithTimeout(ctx, 5*time.Second)
		var diskResp pveEnvelope[[]pveDisk]
		if _, err := p.doJSON(diskCtx, client, cfg, http.MethodGet, "/nodes/"+escNode+"/disks/list", &diskResp); err == nil {
			var nodeDrives []store.LiveDrive
			for _, dk := range diskResp.Data {
				base := filepath.Base(strings.TrimSpace(dk.DevPath))
				if !isPhysicalDiskName(base) || int64(dk.Size) <= 0 {
					continue
				}
				model := strings.TrimSpace(dk.Model)
				if vendor := strings.TrimSpace(dk.Vendor); vendor != "" && model != "" && !strings.HasPrefix(strings.ToLower(model), strings.ToLower(vendor)) && !strings.EqualFold(vendor, "ATA") {
					model = vendor + " " + model
				}
				rpm := max(0, int(dk.RPM))
				dt := classifyDriveType(base, dk.Type, dk.Bus, model, rpm, -1)
				iface := classifyDriveInterface(base, dk.Bus, model)
				if iface == "" && dt == "nvme" {
					iface = "NVMe"
				}
				pool := strings.TrimSpace(dk.Used)
				if strings.EqualFold(pool, "unused") {
					pool = ""
				}
				nodeDrives = append(nodeDrives, store.LiveDrive{
					IntegrationID:    cfg.ID,
					DeviceExternalID: dev.ExternalID,
					Name:             base,
					DriveType:        dt,
					Model:            model,
					Serial:           strings.TrimSpace(dk.Serial),
					Interface:        iface,
					SizeBytes:        int64(dk.Size),
					RPM:              rpm,
					Health:           normalizeDriveHealth(dk.Health),
					Pool:             pool,
				})
			}
			sortLiveDrives(nodeDrives)
			snap.Drives = append(snap.Drives, nodeDrives...)
		}
		diskCancel()
	}
}

func (p *ProxmoxProvider) pollNodesFallback(ctx context.Context, client *http.Client, cfg store.Integration, filterNode string, snap *store.SnapshotPayload) error {
	var nodesResp pveEnvelope[[]pveNode]
	if _, err := p.doJSON(ctx, client, cfg, http.MethodGet, "/nodes", &nodesResp); err != nil {
		return err
	}
	for _, n := range nodesResp.Data {
		if filterNode != "" && !strings.EqualFold(filterNode, n.Node) {
			continue
		}
		memPct := 0.0
		if n.MaxMem > 0 {
			memPct = 100.0 * float64(n.Mem) / float64(n.MaxMem)
		}
		state := "offline"
		if strings.EqualFold(n.Status, "online") {
			state = "online"
		}
		snap.Devices = append(snap.Devices, store.LiveDevice{
			IntegrationID: cfg.ID,
			SiteID:        cfg.SiteID,
			ExternalID:    n.Node,
			Name:          n.Node,
			Model:         "Proxmox VE Node",
			Kind:          "proxmox_node",
			ProductLine:   "server",
			ConsoleURL:    strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
			State:         state,
			UptimeSec:     n.Uptime,
			CPUPct:        n.CPU * 100.0,
			MemPct:        memPct,
			Capabilities:  []string{"vm_control"},
		})

		escNode := url.PathEscape(n.Node)
		for _, gtype := range []string{"qemu", "lxc"} {
			var gResp pveEnvelope[[]pveGuest]
			if _, err := p.doJSON(ctx, client, cfg, http.MethodGet, "/nodes/"+escNode+"/"+gtype, &gResp); err != nil {
				snap.PartialErrors = append(snap.PartialErrors, fmt.Sprintf("%s/%s: %v", n.Node, gtype, err))
				continue
			}
			for _, g := range gResp.Data {
				if int(g.Template) != 0 {
					continue
				}
				snap.Guests = append(snap.Guests, store.LiveGuest{
					IntegrationID: cfg.ID,
					SiteID:        cfg.SiteID,
					NodeName:      n.Node,
					GuestType:     gtype,
					VMID:          int(g.VMID),
					Name:          g.Name,
					Status:        strings.ToLower(g.Status),
					CPUPct:        g.CPU * 100.0,
					MemUsedBytes:  g.Mem,
					MemMaxBytes:   g.MaxMem,
					UptimeSec:     g.Uptime,
				})
			}
		}
	}
	return nil
}

func (p *ProxmoxProvider) populateGuestIPs(ctx context.Context, client *http.Client, cfg store.Integration, guests []store.LiveGuest) {
	if len(guests) == 0 {
		return
	}
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i := range guests {
		if guests[i].Status != "running" || guests[i].IP != "" {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			reqCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
			defer cancel()
			g := guests[idx]
			var ip string
			if g.GuestType == "lxc" {
				ip = p.fetchLXCIP(reqCtx, client, cfg, g.NodeName, g.VMID)
			} else if g.GuestType == "qemu" {
				ip = p.fetchQEMUIP(reqCtx, client, cfg, g.NodeName, g.VMID)
			}
			if ip != "" {
				guests[idx].IP = ip
			}
		}(i)
	}
	wg.Wait()
}

func (p *ProxmoxProvider) fetchLXCIP(ctx context.Context, client *http.Client, cfg store.Integration, node string, vmid int) string {
	var resp pveEnvelope[[]struct {
		Name  string `json:"name"`
		Inet  string `json:"inet"`
		Inet6 string `json:"inet6"`
	}]
	path := fmt.Sprintf("/nodes/%s/lxc/%d/interfaces", url.PathEscape(node), vmid)
	if _, err := p.doJSON(ctx, client, cfg, http.MethodGet, path, &resp); err != nil {
		return ""
	}
	var fallbackV6 string
	for _, iface := range resp.Data {
		if iface.Name == "lo" {
			continue
		}
		if ip := firstUsableIP(iface.Inet); ip != "" {
			return ip
		}
		if fallbackV6 == "" {
			fallbackV6 = firstUsableIP(iface.Inet6)
		}
	}
	return fallbackV6
}

func (p *ProxmoxProvider) fetchQEMUIP(ctx context.Context, client *http.Client, cfg store.Integration, node string, vmid int) string {
	var resp pveEnvelope[struct {
		Result []struct {
			Name        string `json:"name"`
			IPAddresses []struct {
				Type string `json:"ip-address-type"`
				Addr string `json:"ip-address"`
			} `json:"ip-addresses"`
		} `json:"result"`
	}]
	path := fmt.Sprintf("/nodes/%s/qemu/%d/agent/network-get-interfaces", url.PathEscape(node), vmid)
	if _, err := p.doJSON(ctx, client, cfg, http.MethodGet, path, &resp); err != nil {
		return ""
	}
	var fallbackV6 string
	for _, iface := range resp.Data.Result {
		if iface.Name == "lo" {
			continue
		}
		for _, a := range iface.IPAddresses {
			ip := firstUsableIP(a.Addr)
			if ip == "" {
				continue
			}
			if a.Type == "ipv4" {
				return ip
			}
			if fallbackV6 == "" {
				fallbackV6 = ip
			}
		}
	}
	return fallbackV6
}

func firstUsableIP(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	addr, err := netip.ParseAddr(s)
	if err != nil || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsUnspecified() {
		return ""
	}
	return addr.String()
}

type pveTaskStatus struct {
	Status     string `json:"status"`     // running, stopped
	ExitStatus string `json:"exitstatus"` // OK or error string
}

// ExecuteAction runs start, stop, shutdown, or reboot on a Proxmox QEMU VM or LXC container
// and polls the returned task UPID up to 12 seconds to verify completion. A task whose status
// can't be read by then has the status "unknown".
func (p *ProxmoxProvider) ExecuteAction(ctx context.Context, client *http.Client, cfg store.Integration, req ActionRequest) (ActionResult, error) {
	if req.ExternalID == "" || req.VMID <= 0 {
		return ActionResult{Status: "error"}, errors.New("proxmox node and VMID are required")
	}
	gtype := req.GuestType
	if gtype != "qemu" && gtype != "lxc" {
		return ActionResult{Status: "error"}, fmt.Errorf("invalid proxmox guest type %q", req.GuestType)
	}
	var op string
	switch req.Action {
	case "vm_start":
		op = "start"
	case "vm_stop":
		op = "stop"
	case "vm_shutdown":
		op = "shutdown"
	case "vm_reboot":
		op = "reboot"
	default:
		return ActionResult{Status: "error"}, fmt.Errorf("unsupported proxmox action %q", req.Action)
	}

	if client == nil {
		client = newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	}
	path := fmt.Sprintf("/nodes/%s/%s/%d/status/%s", url.PathEscape(req.ExternalID), gtype, req.VMID, op)
	var upidResp pveEnvelope[string]
	if _, err := p.doJSON(ctx, client, cfg, http.MethodPost, path, &upidResp); err != nil {
		return ActionResult{Status: "error"}, err
	}

	upid := strings.TrimSpace(upidResp.Data)
	if upid == "" {
		return ActionResult{
			Status:  "ok",
			Message: fmt.Sprintf("Proxmox %s %d (%s): %s accepted", gtype, req.VMID, req.ExternalID, op),
		}, nil
	}

	return p.waitForUPID(ctx, client, cfg, req.ExternalID, gtype, req.VMID, op, upid)
}

func (p *ProxmoxProvider) waitForUPID(ctx context.Context, client *http.Client, cfg store.Integration, node, gtype string, vmid int, op, upid string) (ActionResult, error) {
	waitCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	statusPath := fmt.Sprintf("/nodes/%s/tasks/%s/status", url.PathEscape(node), url.PathEscape(upid))
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()

	// readErr is why the task's status isn't known. Until the first answer, it isn't.
	readErr := errors.New("no answer in time")
	checkOnce := func() (ActionResult, bool, error) {
		var st pveEnvelope[pveTaskStatus]
		if _, err := p.doJSON(waitCtx, client, cfg, http.MethodGet, statusPath, &st); err != nil {
			// A check cut off by our own time limit says nothing new about the task.
			if waitCtx.Err() == nil {
				readErr = err
			}
			return ActionResult{}, false, nil
		}
		readErr = nil
		if strings.EqualFold(st.Data.Status, "stopped") {
			// "WARNINGS: 2" is a success too.
			if exit := st.Data.ExitStatus; strings.EqualFold(exit, "OK") || strings.HasPrefix(exit, "WARNINGS:") {
				msg := fmt.Sprintf("Proxmox %s %d (%s): %s completed", gtype, vmid, node, op)
				if _, n, ok := strings.Cut(exit, ": "); ok {
					msg += " with warnings (" + n + ")"
				}
				return ActionResult{Status: "ok", TaskID: upid, Message: msg}, true, nil
			}
			errMsg := st.Data.ExitStatus
			if errMsg == "" {
				errMsg = "unknown task error"
			}
			return ActionResult{
				Status:  "error",
				TaskID:  upid,
				Message: fmt.Sprintf("Proxmox %s %d (%s): %s failed (%s)", gtype, vmid, node, op, errMsg),
			}, true, fmt.Errorf("proxmox task %s failed: %s", upid, errMsg)
		}
		return ActionResult{}, false, nil
	}

	if res, done, err := checkOnce(); done {
		return res, err
	}
	for {
		select {
		case <-waitCtx.Done():
			if readErr != nil {
				return ActionResult{
					Status:  "unknown",
					TaskID:  upid,
					Message: fmt.Sprintf("Proxmox %s %d (%s): %s was sent, but its result is unknown (task %s): %v", gtype, vmid, node, op, upid, readErr),
				}, nil
			}
			return ActionResult{
				Status:  "running",
				TaskID:  upid,
				Message: fmt.Sprintf("Proxmox %s %d (%s): %s still running (task %s)", gtype, vmid, node, op, upid),
			}, nil
		case <-ticker.C:
			if res, done, err := checkOnce(); done {
				return res, err
			}
		}
	}
}
