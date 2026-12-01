package integrations

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// DemoProvider simulates a live UniFi + Proxmox + TrueNAS homelab using RFC 5737
// example addresses so users can exercise real-time rack LEDs, telemetry, and actions
// before connecting production API credentials.
type DemoProvider struct {
	mu           sync.Mutex
	startedAt    time.Time
	guestStates  map[int]string
	portCycleEnd map[string]time.Time
}

// NewDemoProvider constructs a stateful DemoProvider.
func NewDemoProvider() *DemoProvider {
	return &DemoProvider{
		startedAt: time.Now().UTC(),
		guestStates: map[int]string{
			100: "running",
			101: "running",
			102: "running",
			103: "running",
			104: "stopped",
		},
		portCycleEnd: make(map[string]time.Time),
	}
}

// Poll returns realistic live snapshots for simulated UniFi, Proxmox, and TrueNAS devices.
func (d *DemoProvider) Poll(_ context.Context, _ *http.Client, cfg store.Integration, _ *IntegrationSnapshot) (store.SnapshotPayload, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := time.Now().UTC()
	elapsed := now.Sub(d.startedAt).Seconds()
	wave := math.Sin(elapsed / 9.0)
	wave2 := math.Cos(elapsed / 13.0)
	baseUptime := int64(14*86400) + int64(elapsed)

	var snap store.SnapshotPayload
	snap.Capabilities = []string{"simulator"}

	udmPorts := []store.LivePort{
		{PortIdx: 1, Name: "Port 1", Connector: "RJ45", State: "UP", SpeedMbps: 1000, MaxSpeedMbps: 1000, PoEEnabled: true, PoEActive: true, PoEPowerW: 4.8, PoEWattsKnown: true, PoEStandard: "802.3af", ConnectedClientName: "doorbell-front", ConnectedClientIP: "198.51.100.14", ConnectedClientMAC: "02:00:5e:20:00:14"},
		{PortIdx: 2, Name: "Port 2", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEWattsKnown: true},
		{PortIdx: 3, Name: "Port 3", Connector: "RJ45", State: "UP", SpeedMbps: 1000, MaxSpeedMbps: 1000, PoEEnabled: true, PoEWattsKnown: true, ConnectedClientName: "lutron-bridge", ConnectedClientIP: "198.51.100.18", ConnectedClientMAC: "02:00:5e:20:00:18"},
		{PortIdx: 4, Name: "Port 4", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEWattsKnown: true},
		{PortIdx: 5, Name: "Port 5", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEWattsKnown: true},
		{PortIdx: 6, Name: "Port 6", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEWattsKnown: true},
		{PortIdx: 7, Name: "Port 7", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEWattsKnown: true},
		{PortIdx: 8, Name: "Port 8", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEWattsKnown: true},
		{PortIdx: 9, Name: "WAN 1 (2.5G)", Connector: "RJ45", State: "UP", SpeedMbps: 2500, MaxSpeedMbps: 2500, TxBps: int64(42_000_000 + wave*18_000_000), RxBps: int64(210_000_000 + wave2*95_000_000), ConnectedClientName: "isp-ont"},
		{PortIdx: 10, Name: "WAN 2 (SFP+)", Connector: "SFP+", State: "DOWN", MaxSpeedMbps: 10000},
		{PortIdx: 11, Name: "LAN (SFP+)", Connector: "SFP+", State: "UP", SpeedMbps: 10000, MaxSpeedMbps: 10000, TxBps: int64(185_000_000 + wave*60_000_000), RxBps: int64(145_000_000 + wave2*50_000_000), ConnectedClientName: "sw-agg-10g", ConnectedClientIP: "192.0.2.3"},
	}

	type swDef struct {
		idx    int
		state  string
		speed  int
		maxSpd int
		conn   string
		poeW   float64
		poeStd string
		vlan   string
		client string
		ip     string
		mac    string
	}
	swDefs := []swDef{
		{1, "UP", 2500, 2500, "RJ45", 11.4 + wave*0.6, "802.3at", "1", "ap-office-u7", "192.0.2.21", "02:00:5e:10:00:21"},
		{2, "UP", 2500, 2500, "RJ45", 9.8 + wave2*0.5, "802.3at", "1", "ap-hallway-u7", "192.0.2.22", "02:00:5e:10:00:22"},
		{3, "UP", 1000, 1000, "RJ45", 6.2, "802.3af", "20", "cam-driveway", "198.51.100.31", "02:00:5e:20:00:31"},
		{4, "UP", 1000, 1000, "RJ45", 5.9, "802.3af", "20", "cam-backyard", "198.51.100.32", "02:00:5e:20:00:32"},
		{5, "UP", 2500, 2500, "RJ45", 0, "", "1", "compute-01", "192.0.2.12", "02:00:5e:10:00:12"},
		{6, "UP", 1000, 1000, "RJ45", 0, "", "1", "pve-01-ipmi", "192.0.2.253", "02:00:5e:10:00:fd"},
		{7, "UP", 1000, 1000, "RJ45", 0, "", "1", "nas-01-ipmi", "192.0.2.252", "02:00:5e:10:00:fc"},
		{8, "UP", 2500, 2500, "RJ45", 16.2 + wave*1.1, "802.3bt", "1", "desk-sw-flex", "192.0.2.25", "02:00:5e:10:00:25"},
		{9, "UP", 1000, 1000, "RJ45", 0, "", "1", "workstation-01", "192.0.2.100", "02:00:5e:10:00:64"},
		{10, "UP", 1000, 1000, "RJ45", 0, "", "1", "printer-laser", "192.0.2.40", "02:00:5e:10:00:28"},
		{11, "UP", 100, 1000, "RJ45", 0, "", "20", "hue-hub", "198.51.100.41", "02:00:5e:20:00:41"},
		{12, "UP", 1000, 1000, "RJ45", 4.1, "802.3af", "1", "rack-pi-display", "192.0.2.45", "02:00:5e:10:00:2d"},
		{13, "UP", 1000, 1000, "RJ45", 0, "", "1", "pdu-01", "192.0.2.4", "02:00:5e:10:00:04"},
		{14, "UP", 100, 1000, "RJ45", 0, "", "1", "ups-01", "192.0.2.5", "02:00:5e:10:00:05"},
		{25, "UP", 10000, 10000, "SFP+", 0, "", "1", "sw-agg-10g", "192.0.2.3", "02:00:5e:10:00:03"},
		{26, "DOWN", 0, 10000, "SFP+", 0, "", "1", "", "", ""},
	}
	swByIdx := make(map[int]swDef, len(swDefs))
	for _, s := range swDefs {
		swByIdx[s.idx] = s
	}

	var swPorts []store.LivePort
	var swPoeTotal float64
	for i := 1; i <= 26; i++ {
		def, ok := swByIdx[i]
		lp := store.LivePort{
			IntegrationID:    cfg.ID,
			DeviceExternalID: "demo-sw-24",
			PortIdx:          i,
			Name:             fmt.Sprintf("Port %d", i),
			Connector:        "RJ45",
			State:            "DOWN",
			MaxSpeedMbps:     1000,
			PoEEnabled:       i <= 24,
			PoEWattsKnown:    i <= 24,
		}
		if i > 24 {
			lp.Name = fmt.Sprintf("SFP+ %d", i-24)
			lp.Connector = "SFP+"
			lp.MaxSpeedMbps = 10000
		}
		if ok {
			lp.State = def.state
			lp.SpeedMbps = def.speed
			lp.MaxSpeedMbps = def.maxSpd
			lp.Connector = def.conn
			lp.VLAN = def.vlan
			lp.ConnectedClientName = def.client
			lp.ConnectedClientIP = def.ip
			lp.ConnectedClientMAC = def.mac
			if def.client != "" {
				lp.ConnectedClients = []store.LiveClient{{
					IntegrationID:  cfg.ID,
					SiteID:         cfg.SiteID,
					ClientID:       fmt.Sprintf("demo-client-%d", i),
					Name:           def.client,
					Hostname:       def.client,
					MAC:            def.mac,
					IP:             def.ip,
					ConnectionType: "wired",
					UplinkDeviceID: "demo-sw-24",
					UplinkPortIdx:  i,
					VLAN:           def.vlan,
				}}
			}
			if def.poeW > 0 {
				lp.PoEActive = true
				lp.PoEPowerW = math.Round(def.poeW*10) / 10
				lp.PoEStandard = def.poeStd
			}
			if lp.State == "UP" {
				lp.TxBps = int64(2_500_000 + float64(i)*750_000 + wave*1_200_000)
				lp.RxBps = int64(4_100_000 + float64(i)*900_000 + wave2*1_600_000)
			}
		}
		cycleKey := fmt.Sprintf("demo-sw-24:%d", i)
		if end, cycling := d.portCycleEnd[cycleKey]; cycling && now.Before(end) {
			lp.State = "DOWN"
			lp.SpeedMbps = 0
			lp.PoEActive = false
			lp.PoEPowerW = 0
		} else if cycling {
			delete(d.portCycleEnd, cycleKey)
		}
		swPoeTotal += lp.PoEPowerW
		swPorts = append(swPorts, lp)
	}

	aggPorts := []store.LivePort{
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 1, Name: "SFP+ 1", Connector: "SFP+", State: "UP", SpeedMbps: 10000, MaxSpeedMbps: 10000, ConnectedClientName: "gw-core-01", ConnectedClientIP: "192.0.2.1"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 2, Name: "SFP+ 2", Connector: "SFP+", State: "UP", SpeedMbps: 10000, MaxSpeedMbps: 10000, ConnectedClientName: "sw-core-24", ConnectedClientIP: "192.0.2.2"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 3, Name: "SFP+ 3", Connector: "SFP+", State: "UP", SpeedMbps: 10000, MaxSpeedMbps: 10000, ConnectedClientName: "pve-01", ConnectedClientIP: "192.0.2.11"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 4, Name: "SFP+ 4", Connector: "SFP+", State: "UP", SpeedMbps: 10000, MaxSpeedMbps: 10000, ConnectedClientName: "nas-01", ConnectedClientIP: "192.0.2.10"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 5, Name: "SFP+ 5", Connector: "SFP+", State: "DOWN", MaxSpeedMbps: 10000},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 6, Name: "SFP+ 6", Connector: "SFP+", State: "DOWN", MaxSpeedMbps: 10000},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 7, Name: "SFP+ 7", Connector: "SFP+", State: "DOWN", MaxSpeedMbps: 10000},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 8, Name: "SFP+ 8", Connector: "SFP+", State: "DOWN", MaxSpeedMbps: 10000},
	}

	for i := range udmPorts {
		udmPorts[i].IntegrationID = cfg.ID
		udmPorts[i].DeviceExternalID = "demo-udm-se"
	}

	snap.Ports = append(snap.Ports, udmPorts...)
	snap.Ports = append(snap.Ports, swPorts...)
	snap.Ports = append(snap.Ports, aggPorts...)

	for _, p := range swPorts {
		if p.ConnectedClientName != "" && p.ConnectedClientIP != "" {
			snap.Clients = append(snap.Clients, store.LiveClient{
				IntegrationID:  cfg.ID,
				SiteID:         cfg.SiteID,
				ClientID:       fmt.Sprintf("demo-client-%d", p.PortIdx),
				Name:           p.ConnectedClientName,
				Hostname:       p.ConnectedClientName,
				MAC:            p.ConnectedClientMAC,
				IP:             p.ConnectedClientIP,
				ConnectionType: "wired",
				UplinkDeviceID: "demo-sw-24",
				UplinkPortIdx:  p.PortIdx,
				VLAN:           p.VLAN,
				TxBps:          p.TxBps,
				RxBps:          p.RxBps,
			})
		}
	}

	snap.Devices = []store.LiveDevice{
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-udm-se", Name: "gw-core-01", Model: "UDM SE",
			Kind: "unifi_device", MAC: "02:00:5e:10:00:01", IP: "192.0.2.1", State: "online",
			Firmware: "4.1.13", UptimeSec: baseUptime, CPUPct: 24.5 + wave*5.0, MemPct: 58.2,
			TempC: 47.0, PoETotalW: 4.8, PoEWattsKnown: true,
			UplinkTxBps: int64(42_000_000 + wave*18_000_000), UplinkRxBps: int64(210_000_000 + wave2*95_000_000),
		},
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-sw-24", Name: "sw-core-24", Model: "USW Pro Max 24 PoE",
			Kind: "unifi_device", MAC: "02:00:5e:10:00:02", IP: "192.0.2.2", State: "online",
			Firmware: "7.1.26", UptimeSec: baseUptime, CPUPct: 14.2 + wave2*3.0, MemPct: 41.0,
			TempC: 43.5, PoETotalW: math.Round(swPoeTotal*10) / 10, PoEWattsKnown: true,
			UplinkTxBps: int64(98_000_000 + wave*25_000_000), UplinkRxBps: int64(130_000_000 + wave2*32_000_000),
		},
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-sw-agg", Name: "sw-agg-10g", Model: "USW Aggregation",
			Kind: "unifi_device", MAC: "02:00:5e:10:00:03", IP: "192.0.2.3", State: "online",
			Firmware: "7.1.26", UptimeSec: baseUptime, CPUPct: 11.0, MemPct: 33.4, TempC: 39.0,
			UplinkTxBps: int64(380_000_000 + wave*110_000_000), UplinkRxBps: int64(420_000_000 + wave2*140_000_000),
		},
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-pve-01", Name: "pve-01", Model: "Proxmox VE 9",
			Kind: "proxmox_node", MAC: "02:00:5e:10:00:11", IP: "192.0.2.11", State: "online",
			Firmware: "9.0.2", UptimeSec: baseUptime + 3600, CPUPct: 34.0 + wave*11.5, MemPct: 62.4, TempC: 51.0,
		},
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-nas-01", Name: "nas-01", Model: "TrueNAS SCALE",
			Kind: "truenas_host", MAC: "02:00:5e:10:00:10", IP: "192.0.2.10", State: "online",
			Firmware: "25.10", UptimeSec: baseUptime + 9000, CPUPct: 12.8 + wave2*4.0, MemPct: 74.0, TempC: 44.0,
		},
	}

	type gDef struct {
		vmid  int
		gtype string
		name  string
		cpu   float64
		used  int64
		max   int64
		ip    string
	}
	guestDefs := []gDef{
		{100, "lxc", "dns-01", 2.1, 320 << 20, 1024 << 20, "192.0.2.53"},
		{101, "qemu", "apps-01", 18.4, 6400 << 20, 16384 << 20, "192.0.2.30"},
		{102, "qemu", "proxy-01", 4.5, 1100 << 20, 2048 << 20, "192.0.2.3"},
		{103, "qemu", "hass-01", 6.2, 2400 << 20, 4096 << 20, "192.0.2.31"},
		{104, "qemu", "lab-sandbox", 0.0, 0, 8192 << 20, "192.0.2.88"},
	}
	for _, g := range guestDefs {
		st := d.guestStates[g.vmid]
		if st == "" {
			st = "running"
		}
		cpu := g.cpu
		used := g.used
		up := baseUptime
		if st != "running" {
			cpu = 0
			used = 0
			up = 0
		}
		snap.Guests = append(snap.Guests, store.LiveGuest{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, NodeName: "pve-01", GuestType: g.gtype, VMID: g.vmid,
			Name: g.name, Status: st, CPUPct: cpu, MemUsedBytes: used, MemMaxBytes: g.max,
			UptimeSec: up, IP: g.ip,
		})
	}

	snap.Pools = []store.LivePool{
		{IntegrationID: cfg.ID, PoolName: "tank", Status: "ONLINE", Healthy: true, UsedBytes: 18_400_000_000_000, TotalBytes: 32_000_000_000_000, AlertsCount: 0},
		{IntegrationID: cfg.ID, PoolName: "nvme-fast", Status: "ONLINE", Healthy: true, UsedBytes: 620_000_000_000, TotalBytes: 2_000_000_000_000, AlertsCount: 0},
	}

	return snap, nil
}

// ExecuteAction simulates PoE port bounce, device restart, or Proxmox VM power changes.
func (d *DemoProvider) ExecuteAction(_ context.Context, _ *http.Client, _ store.Integration, req ActionRequest) (ActionResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	switch req.Action {
	case "power_cycle_port":
		key := fmt.Sprintf("%s:%d", req.ExternalID, req.PortIdx)
		d.portCycleEnd[key] = time.Now().UTC().Add(8 * time.Second)
		return ActionResult{
			Status:  "ok",
			Message: fmt.Sprintf("Simulated PoE power cycle on %s port %d (down for 8s)", req.ExternalID, req.PortIdx),
		}, nil
	case "restart_device":
		return ActionResult{
			Status:  "ok",
			Message: fmt.Sprintf("Simulated restart triggered on %s", req.ExternalID),
		}, nil
	case "vm_start":
		d.guestStates[req.VMID] = "running"
		return ActionResult{
			Status:  "ok",
			Message: fmt.Sprintf("Simulated VM %d started", req.VMID),
		}, nil
	case "vm_stop", "vm_shutdown":
		d.guestStates[req.VMID] = "stopped"
		return ActionResult{
			Status:  "ok",
			Message: fmt.Sprintf("Simulated VM %d stopped", req.VMID),
		}, nil
	case "vm_reboot":
		d.guestStates[req.VMID] = "running"
		return ActionResult{
			Status:  "ok",
			Message: fmt.Sprintf("Simulated VM %d rebooted", req.VMID),
		}, nil
	default:
		return ActionResult{Status: "error"}, fmt.Errorf("unsupported demo action %q", req.Action)
	}
}
