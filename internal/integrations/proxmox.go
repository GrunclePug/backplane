package integrations

import (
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

// ProxmoxProvider talks to the Proxmox VE REST API using PVEAPIToken authentication.
type ProxmoxProvider struct{}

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

func (p *ProxmoxProvider) doJSON(ctx context.Context, client *http.Client, cfg store.Integration, method, path string, out any) error {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return errors.New("proxmox base URL is required")
	}
	req, err := http.NewRequestWithContext(ctx, method, base+"/api2/json"+path, nil)
	if err != nil {
		return fmt.Errorf("create proxmox request: %w", err)
	}
	req.Header.Set("Authorization", proxmoxAuthHeader(cfg))
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("proxmox %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read proxmox response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return fmt.Errorf("proxmox %s %s returned %d: %s", method, path, resp.StatusCode, msg)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode proxmox %s: %w", path, err)
		}
	}
	return nil
}

type pveEnvelope[T any] struct {
	Data T `json:"data"`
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
	VMID   int     `json:"vmid"`
	Name   string  `json:"name"`
	Status string  `json:"status"`
	CPU    float64 `json:"cpu"`
	Mem    int64   `json:"mem"`
	MaxMem int64   `json:"maxmem"`
	Uptime int64   `json:"uptime"`
}

// Poll discovers Proxmox VE nodes and their QEMU VMs and LXC containers.
func (p *ProxmoxProvider) Poll(ctx context.Context, cfg store.Integration) (store.SnapshotPayload, error) {
	client := newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	var nodesResp pveEnvelope[[]pveNode]
	if err := p.doJSON(ctx, client, cfg, http.MethodGet, "/nodes", &nodesResp); err != nil {
		return store.SnapshotPayload{}, err
	}

	var snap store.SnapshotPayload
	filterNode := strings.TrimSpace(cfg.SiteRef)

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
			ExternalID:    n.Node,
			Name:          n.Node,
			Model:         "Proxmox VE Node",
			Kind:          "proxmox_node",
			State:         state,
			UptimeSec:     n.Uptime,
			CPUPct:        n.CPU * 100.0,
			MemPct:        memPct,
		})

		escNode := url.PathEscape(n.Node)
		for _, gtype := range []string{"qemu", "lxc"} {
			var gResp pveEnvelope[[]pveGuest]
			if err := p.doJSON(ctx, client, cfg, http.MethodGet, "/nodes/"+escNode+"/"+gtype, &gResp); err != nil {
				continue
			}
			for _, g := range gResp.Data {
				snap.Guests = append(snap.Guests, store.LiveGuest{
					IntegrationID: cfg.ID,
					NodeName:      n.Node,
					GuestType:     gtype,
					VMID:          g.VMID,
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

	return snap, nil
}

// ExecuteAction runs start, stop, shutdown, or reboot on a Proxmox QEMU VM or LXC container.
func (p *ProxmoxProvider) ExecuteAction(ctx context.Context, cfg store.Integration, req ActionRequest) (string, error) {
	if req.ExternalID == "" || req.VMID <= 0 {
		return "", errors.New("proxmox node and VMID are required")
	}
	gtype := req.GuestType
	if gtype != "qemu" && gtype != "lxc" {
		gtype = "qemu"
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
		return "", fmt.Errorf("unsupported Proxmox action %q", req.Action)
	}

	client := newHTTPClient(cfg.InsecureTLS, 15*time.Second)
	path := fmt.Sprintf("/nodes/%s/%s/%d/status/%s", url.PathEscape(req.ExternalID), gtype, req.VMID, op)
	if err := p.doJSON(ctx, client, cfg, http.MethodPost, path, nil); err != nil {
		return "", err
	}
	return fmt.Sprintf("Proxmox %s %d (%s): %s requested", gtype, req.VMID, req.ExternalID, op), nil
}
