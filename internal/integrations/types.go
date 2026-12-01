// Package integrations implements live telemetry polling and control actions
// for UniFi Network, Proxmox VE, TrueNAS, Wake-on-LAN, and the built-in simulator.
package integrations

import (
	"context"
	"crypto/tls"
	"net/http"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// ActionRequest describes an audited control action targeting an external device or guest.
type ActionRequest struct {
	Action     string // power_cycle_port, restart_device, vm_start, vm_stop, vm_shutdown, vm_reboot, wol
	ExternalID string // UniFi device ID or Proxmox node name
	PortIdx    int    // 1-based port index for port actions
	GuestType  string // qemu | lxc
	VMID       int    // Proxmox guest ID
	MAC        string // target MAC for Wake-on-LAN
}

// Provider polls an external system and optionally executes control actions.
type Provider interface {
	Poll(ctx context.Context, cfg store.Integration) (store.SnapshotPayload, error)
	ExecuteAction(ctx context.Context, cfg store.Integration, req ActionRequest) (string, error)
}

func newHTTPClient(insecureTLS bool, timeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if insecureTLS {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}
