// Package integrations implements live telemetry polling and control actions
// for UniFi Network, Proxmox VE, TrueNAS, Prometheus, SNMP, Pi-hole, Wake-on-LAN, and the
// built-in simulator.
package integrations

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// ActionRequest describes an audited control action targeting an external device, port, outlet, guest, or client.
type ActionRequest struct {
	Action         string   // power_cycle_port, toggle_poe_port, toggle_port_admin, restart_device, locate_device, power_cycle_outlet, toggle_outlet, reconnect_client, block_client, unblock_client, vm_start, vm_stop, vm_shutdown, vm_reboot, wol
	ExternalID     string   // External device ID or Proxmox node name
	PortIdx        int      // 1-based port index for port actions
	OutletIdx      int      // 1-based outlet index for smart plug / PDU actions
	ClientID       string   // Client ID (or MAC) for client actions
	Enable         bool     // Target state for toggle actions (locate, PoE, port admin, outlet relay)
	GuestType      string   // qemu | lxc
	VMID           int      // Proxmox guest ID
	MAC            string   // Target MAC for Wake-on-LAN or controller client/device lookup
	BroadcastAddrs []string // Optional directed broadcast addresses for Wake-on-LAN
}

// ActionResult captures the verified outcome of a dispatched control action.
type ActionResult struct {
	Status  string // ok | running | unknown | error
	Message string
	TaskID  string
}

// Provider polls an external system and optionally executes control actions.
type Provider interface {
	Poll(ctx context.Context, client *http.Client, cfg store.Integration, prev *IntegrationSnapshot) (store.SnapshotPayload, error)
	ExecuteAction(ctx context.Context, client *http.Client, cfg store.Integration, req ActionRequest) (ActionResult, error)
}

// EventSubscriber is an optional interface for providers that support real-time push
// notifications (such as UniFi WebSocket event streams). Implementations must exit
// promptly when ctx is canceled; calling notify triggers a debounced poll refresh.
type EventSubscriber interface {
	WatchEvents(ctx context.Context, client *http.Client, cfg store.Integration, notify func())
}

// SessionKeeper is an optional interface for providers that stay logged in between polls. Each
// HTTP client has its own session and serves one caller at a time, who ends it with Logout.
type SessionKeeper interface {
	Logout(ctx context.Context, client *http.Client)
}

func newHTTPClient(insecureTLS bool, timeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 8
	tr.IdleConnTimeout = 60 * time.Second
	if insecureTLS {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("stopped after %d redirects", len(via))
			}
			if len(via) > 0 && !sameOriginHost(via[0].URL.Host, req.URL.Host) {
				req.Header.Del("Authorization")
				req.Header.Del("X-API-Key")
				req.Header.Del("Cookie")
				req.Header.Del("X-Csrf-Token")
				return fmt.Errorf("refusing cross-host redirect from %s to %s", via[0].URL.Host, req.URL.Host)
			}
			return nil
		},
	}
}

func sameOriginHost(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func closeClientIdle(c *http.Client) {
	if c == nil {
		return
	}
	if tr, ok := c.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}
