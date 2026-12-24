package integrations

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// DemoProvider simulates a live UniFi + Proxmox + TrueNAS homelab using RFC 5737
// example addresses so users can exercise real-time rack LEDs, telemetry, outlets,
// LLDP suggestions, clients, and operational actions before connecting production credentials.
type DemoProvider struct {
	mu             sync.Mutex
	startedAt      time.Time
	guestStates    map[int]string
	portCycleEnd   map[string]time.Time
	locating       map[string]bool
	poeOff         map[string]bool
	portDisabled   map[string]bool
	outletOff      map[string]bool
	blockedClients map[string]bool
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
		portCycleEnd:   make(map[string]time.Time),
		locating:       make(map[string]bool),
		poeOff:         make(map[string]bool),
		portDisabled:   make(map[string]bool),
		outletOff:      make(map[string]bool),
		blockedClients: make(map[string]bool),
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
	snap.Capabilities = []string{"simulator", "locate", "sfp_dom", "lldp_links", "outlets", "port_overrides", "ipam_networks", "client_control"}

	udmPorts := []store.LivePort{
		{PortIdx: 1, Name: "Port 1", Connector: "RJ45", State: "UP", FullDuplex: true, SpeedMbps: 1000, MaxSpeedMbps: 1000, PoEEnabled: true, PoEActive: true, PoEMode: "auto", PoEPowerW: 4.8, PoEWattsKnown: true, PoEStandard: "802.3af", CanTogglePoE: true, CanToggleAdmin: true, NativeNetwork: "IoT", VLAN: "20", ConnectedClientName: "doorbell-front", ConnectedClientIP: "198.51.100.14", ConnectedClientMAC: "02:00:5e:20:00:14"},
		{PortIdx: 2, Name: "Port 2", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEMode: "auto", PoEWattsKnown: true, CanTogglePoE: true, CanToggleAdmin: true},
		{PortIdx: 3, Name: "Port 3", Connector: "RJ45", State: "UP", FullDuplex: true, SpeedMbps: 1000, MaxSpeedMbps: 1000, PoEEnabled: true, PoEMode: "auto", PoEWattsKnown: true, CanTogglePoE: true, CanToggleAdmin: true, NativeNetwork: "IoT", VLAN: "20", ConnectedClientName: "lutron-bridge", ConnectedClientIP: "198.51.100.18", ConnectedClientMAC: "02:00:5e:20:00:18"},
		{PortIdx: 4, Name: "Port 4", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEMode: "auto", PoEWattsKnown: true, CanTogglePoE: true, CanToggleAdmin: true},
		{PortIdx: 5, Name: "Port 5", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEMode: "auto", PoEWattsKnown: true, CanTogglePoE: true, CanToggleAdmin: true},
		{PortIdx: 6, Name: "Port 6", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEMode: "auto", PoEWattsKnown: true, CanTogglePoE: true, CanToggleAdmin: true},
		{PortIdx: 7, Name: "Port 7", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEMode: "auto", PoEWattsKnown: true, CanTogglePoE: true, CanToggleAdmin: true},
		{PortIdx: 8, Name: "Port 8", Connector: "RJ45", State: "DOWN", MaxSpeedMbps: 1000, PoEEnabled: true, PoEMode: "auto", PoEWattsKnown: true, CanTogglePoE: true, CanToggleAdmin: true},
		{PortIdx: 9, Name: "WAN 1 (2.5G)", Connector: "RJ45", State: "UP", FullDuplex: true, SpeedMbps: 2500, MaxSpeedMbps: 2500, CanToggleAdmin: true, TxBps: int64(42_000_000 + wave*18_000_000), RxBps: int64(210_000_000 + wave2*95_000_000), ConnectedClientName: "isp-ont"},
		{PortIdx: 10, Name: "WAN 2 (SFP+)", Connector: "SFP+", State: "DOWN", MaxSpeedMbps: 10000, CanToggleAdmin: true},
		{PortIdx: 11, Name: "LAN (SFP+)", Connector: "SFP+", State: "UP", FullDuplex: true, SpeedMbps: 10000, MaxSpeedMbps: 10000, CanToggleAdmin: true, SFPPresent: true, SFPVendor: "Ubiquiti", SFPPart: "UACC-DAC-SFP10-0.5M", SFPTempC: 36.2, SFPRxDBm: -2.1, SFPTxDBm: -1.8, SFPCompliance: "10GBASE-CR", LLDPNeighborName: "sw-agg-10g", LLDPNeighborMAC: "02:00:5e:10:00:03", LLDPNeighborPort: "SFP+ 1", TxBps: int64(185_000_000 + wave*60_000_000), RxBps: int64(145_000_000 + wave2*50_000_000), ConnectedClientName: "sw-agg-10g", ConnectedClientIP: "192.0.2.3"},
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
		net    string
		client string
		ip     string
		mac    string
	}
	swDefs := []swDef{
		{1, "UP", 2500, 2500, "RJ45", 11.4 + wave*0.6, "802.3at", "1", "Core LAN", "ap-office-u7", "192.0.2.21", "02:00:5e:10:00:21"},
		{2, "UP", 2500, 2500, "RJ45", 9.8 + wave2*0.5, "802.3at", "1", "Core LAN", "ap-hallway-u7", "192.0.2.22", "02:00:5e:10:00:22"},
		{3, "UP", 1000, 1000, "RJ45", 6.2, "802.3af", "20", "IoT", "cam-driveway", "198.51.100.31", "02:00:5e:20:00:31"},
		{4, "UP", 1000, 1000, "RJ45", 5.9, "802.3af", "20", "IoT", "cam-backyard", "198.51.100.32", "02:00:5e:20:00:32"},
		{5, "UP", 2500, 2500, "RJ45", 0, "", "1", "Core LAN", "compute-01", "192.0.2.12", "02:00:5e:10:00:12"},
		{6, "UP", 1000, 1000, "RJ45", 0, "", "1", "Core LAN", "pve-01-ipmi", "192.0.2.253", "02:00:5e:10:00:fd"},
		{7, "UP", 1000, 1000, "RJ45", 0, "", "1", "Core LAN", "nas-01-ipmi", "192.0.2.252", "02:00:5e:10:00:fc"},
		{8, "UP", 2500, 2500, "RJ45", 16.2 + wave*1.1, "802.3bt", "1", "Core LAN", "desk-sw-flex", "192.0.2.25", "02:00:5e:10:00:25"},
		{9, "UP", 1000, 1000, "RJ45", 0, "", "1", "Core LAN", "workstation-01", "192.0.2.100", "02:00:5e:10:00:64"},
		{10, "UP", 1000, 1000, "RJ45", 0, "", "1", "Core LAN", "printer-laser", "192.0.2.40", "02:00:5e:10:00:28"},
		{11, "UP", 100, 1000, "RJ45", 0, "", "20", "IoT", "hue-hub", "198.51.100.41", "02:00:5e:20:00:41"},
		{12, "UP", 1000, 1000, "RJ45", 4.1, "802.3af", "1", "Core LAN", "rack-pi-display", "192.0.2.45", "02:00:5e:10:00:2d"},
		{13, "UP", 1000, 1000, "RJ45", 0, "", "1", "Core LAN", "pdu-01", "192.0.2.4", "02:00:5e:10:00:04"},
		{14, "UP", 100, 1000, "RJ45", 0, "", "1", "Core LAN", "ups-01", "192.0.2.5", "02:00:5e:10:00:05"},
		{25, "UP", 10000, 10000, "SFP+", 0, "", "1", "Core LAN", "sw-agg-10g", "192.0.2.3", "02:00:5e:10:00:03"},
		{26, "DOWN", 0, 10000, "SFP+", 0, "", "1", "Core LAN", "", "", ""},
	}
	swByIdx := make(map[int]swDef, len(swDefs))
	for _, s := range swDefs {
		swByIdx[s.idx] = s
	}

	applyDemoPortState := func(devExt string, lp *store.LivePort) {
		k := fmt.Sprintf("%s:%d", devExt, lp.PortIdx)
		if d.portDisabled[k] {
			lp.AdminDisabled = true
			lp.State = "DOWN"
			lp.SpeedMbps = 0
			lp.PoEActive = false
			lp.PoEPowerW = 0
		}
		if d.poeOff[k] {
			lp.PoEEnabled = false
			lp.PoEMode = "off"
			lp.PoEActive = false
			lp.PoEPowerW = 0
		}
		if end, cycling := d.portCycleEnd[k]; cycling && now.Before(end) {
			lp.State = "DOWN"
			lp.SpeedMbps = 0
			lp.PoEActive = false
			lp.PoEPowerW = 0
		} else if cycling {
			delete(d.portCycleEnd, k)
		}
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
			PoEMode:          "auto",
			PoEWattsKnown:    i <= 24,
			CanTogglePoE:     i <= 24,
			CanToggleAdmin:   true,
		}
		if i > 24 {
			lp.Name = fmt.Sprintf("SFP+ %d", i-24)
			lp.Connector = "SFP+"
			lp.MaxSpeedMbps = 10000
			lp.PoEMode = ""
		}
		if ok {
			lp.State = def.state
			lp.FullDuplex = def.state == "UP"
			lp.SpeedMbps = def.speed
			lp.MaxSpeedMbps = def.maxSpd
			lp.Connector = def.conn
			lp.VLAN = def.vlan
			lp.NativeNetwork = def.net
			lp.ConnectedClientName = def.client
			lp.ConnectedClientIP = def.ip
			lp.ConnectedClientMAC = def.mac
			if i == 25 {
				lp.SFPPresent = true
				lp.SFPVendor = "Ubiquiti"
				lp.SFPPart = "UACC-DAC-SFP10-0.5M"
				lp.SFPTempC = 38.4
				lp.SFPRxDBm = -2.4
				lp.SFPTxDBm = -1.9
				lp.SFPCompliance = "10GBASE-CR"
				lp.LLDPNeighborName = "sw-agg-10g"
				lp.LLDPNeighborMAC = "02:00:5e:10:00:03"
				lp.LLDPNeighborPort = "SFP+ 2"
			}
			if def.client != "" {
				cid := fmt.Sprintf("demo-client-%d", i)
				lp.ConnectedClients = []store.LiveClient{{
					IntegrationID:  cfg.ID,
					SiteID:         cfg.SiteID,
					ClientID:       cid,
					Name:           def.client,
					Hostname:       def.client,
					MAC:            def.mac,
					IP:             def.ip,
					ConnectionType: "wired",
					UplinkDeviceID: "demo-sw-24",
					UplinkPortIdx:  i,
					VLAN:           def.vlan,
					NetworkName:    def.net,
					UptimeSec:      baseUptime,
					IsBlocked:      d.blockedClients[cid],
					CanReconnect:   true,
					CanBlock:       true,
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
		applyDemoPortState("demo-sw-24", &lp)
		swPoeTotal += lp.PoEPowerW
		swPorts = append(swPorts, lp)
	}

	aggPorts := []store.LivePort{
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 1, Name: "SFP+ 1", Connector: "SFP+", State: "UP", FullDuplex: true, SpeedMbps: 10000, MaxSpeedMbps: 10000, CanToggleAdmin: true, SFPPresent: true, SFPVendor: "Ubiquiti", SFPPart: "UACC-DAC-SFP10-0.5M", SFPTempC: 37.0, SFPRxDBm: -2.0, SFPTxDBm: -1.7, SFPCompliance: "10GBASE-CR", LLDPNeighborName: "gw-core-01", LLDPNeighborMAC: "02:00:5e:10:00:01", LLDPNeighborPort: "LAN (SFP+)", ConnectedClientName: "gw-core-01", ConnectedClientIP: "192.0.2.1"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 2, Name: "SFP+ 2", Connector: "SFP+", State: "UP", FullDuplex: true, SpeedMbps: 10000, MaxSpeedMbps: 10000, CanToggleAdmin: true, SFPPresent: true, SFPVendor: "Ubiquiti", SFPPart: "UACC-DAC-SFP10-0.5M", SFPTempC: 38.1, SFPRxDBm: -2.3, SFPTxDBm: -1.9, SFPCompliance: "10GBASE-CR", LLDPNeighborName: "sw-core-24", LLDPNeighborMAC: "02:00:5e:10:00:02", LLDPNeighborPort: "SFP+ 1", ConnectedClientName: "sw-core-24", ConnectedClientIP: "192.0.2.2"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 3, Name: "SFP+ 3", Connector: "SFP+", State: "UP", FullDuplex: true, SpeedMbps: 10000, MaxSpeedMbps: 10000, CanToggleAdmin: true, SFPPresent: true, SFPVendor: "FS.COM", SFPPart: "SFP-10GSR-85", SFPTempC: 41.2, SFPRxDBm: -3.45, SFPTxDBm: -2.30, SFPCompliance: "10GBASE-SR", ConnectedClientName: "pve-01", ConnectedClientIP: "192.0.2.11"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 4, Name: "SFP+ 4", Connector: "SFP+", State: "UP", FullDuplex: true, SpeedMbps: 10000, MaxSpeedMbps: 10000, CanToggleAdmin: true, SFPPresent: true, SFPVendor: "FS.COM", SFPPart: "SFP-10GSR-85", SFPTempC: 40.6, SFPRxDBm: -3.12, SFPTxDBm: -2.25, SFPCompliance: "10GBASE-SR", ConnectedClientName: "nas-01", ConnectedClientIP: "192.0.2.10"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 5, Name: "SFP+ 5", Connector: "SFP+", State: "DOWN", MaxSpeedMbps: 10000, CanToggleAdmin: true},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 6, Name: "SFP+ 6", Connector: "SFP+", State: "DOWN", MaxSpeedMbps: 10000, CanToggleAdmin: true},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 7, Name: "SFP+ 7", Connector: "SFP+", State: "DOWN", MaxSpeedMbps: 10000, CanToggleAdmin: true},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-sw-agg", PortIdx: 8, Name: "SFP+ 8", Connector: "SFP+", State: "DOWN", MaxSpeedMbps: 10000, CanToggleAdmin: true},
	}

	var udmPoeTotal float64
	for i := range udmPorts {
		udmPorts[i].IntegrationID = cfg.ID
		udmPorts[i].DeviceExternalID = "demo-udm-se"
		applyDemoPortState("demo-udm-se", &udmPorts[i])
		udmPoeTotal += udmPorts[i].PoEPowerW
	}
	for i := range aggPorts {
		applyDemoPortState("demo-sw-agg", &aggPorts[i])
	}

	snap.Ports = append(snap.Ports, udmPorts...)
	snap.Ports = append(snap.Ports, swPorts...)
	snap.Ports = append(snap.Ports, aggPorts...)

	// Wired clients from sw-core-24 + wireless clients on ap-office-u7.
	for _, p := range swPorts {
		if p.ConnectedClientName != "" && p.ConnectedClientIP != "" {
			cid := fmt.Sprintf("demo-client-%d", p.PortIdx)
			snap.Clients = append(snap.Clients, store.LiveClient{
				IntegrationID:  cfg.ID,
				SiteID:         cfg.SiteID,
				ClientID:       cid,
				Name:           p.ConnectedClientName,
				Hostname:       p.ConnectedClientName,
				MAC:            p.ConnectedClientMAC,
				IP:             p.ConnectedClientIP,
				ConnectionType: "wired",
				UplinkDeviceID: "demo-sw-24",
				UplinkPortIdx:  p.PortIdx,
				VLAN:           p.VLAN,
				NetworkName:    p.NativeNetwork,
				UptimeSec:      baseUptime,
				TxBps:          p.TxBps,
				RxBps:          p.RxBps,
				IsBlocked:      d.blockedClients[cid],
				CanReconnect:   true,
				CanBlock:       true,
			})
		}
	}
	snap.Clients = append(snap.Clients,
		store.LiveClient{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ClientID: "demo-wifi-laptop", Name: "thinkpad-work", Hostname: "thinkpad-work",
			MAC: "02:00:5e:30:00:01", IP: "192.0.2.110", ConnectionType: "wireless", UplinkDeviceID: "demo-ap-office",
			VLAN: "1", NetworkName: "Core LAN", SSID: "Lab-Core", SignalDBm: -52, Channel: 149, RadioBand: "6 GHz",
			UptimeSec: 18420, TxBps: 45_000_000, RxBps: 112_000_000, IsBlocked: d.blockedClients["demo-wifi-laptop"],
			CanReconnect: true, CanBlock: true,
		},
		store.LiveClient{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ClientID: "demo-wifi-phone", Name: "pixel-9", Hostname: "pixel-9",
			MAC: "02:00:5e:30:00:02", IP: "192.0.2.111", ConnectionType: "wireless", UplinkDeviceID: "demo-ap-office",
			VLAN: "1", NetworkName: "Core LAN", SSID: "Lab-Core", SignalDBm: -61, Channel: 36, RadioBand: "5 GHz",
			UptimeSec: 9120, TxBps: 4_200_000, RxBps: 18_600_000, IsBlocked: d.blockedClients["demo-wifi-phone"],
			CanReconnect: true, CanBlock: true,
		},
		store.LiveClient{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ClientID: "demo-wifi-thermo", Name: "thermostat-hall", Hostname: "thermostat-hall",
			MAC: "02:00:5e:30:00:03", IP: "198.51.100.52", ConnectionType: "wireless", UplinkDeviceID: "demo-ap-office",
			VLAN: "20", NetworkName: "IoT", SSID: "Lab-IoT", SignalDBm: -68, Channel: 6, RadioBand: "2.4 GHz",
			UptimeSec: baseUptime, TxBps: 120_000, RxBps: 95_000, IsBlocked: d.blockedClients["demo-wifi-thermo"],
			CanReconnect: true, CanBlock: true,
		},
	)

	// LLDP discovered links (includes gw-core-01 P11 <-> sw-agg-10g P1, sw-agg-10g P2 <-> sw-core-24 P25,
	// plus an unpatched redundant link sw-core-24 P26 <-> sw-agg-10g P5 for one-click LLDP suggestion testing).
	snap.Links = []store.DiscoveredLink{
		{IntegrationID: cfg.ID, DeviceAExtID: "demo-udm-se", PortAIdx: 11, DeviceBExtID: "demo-sw-agg", PortBIdx: 1, SpeedMbps: 10000, Source: "lldp"},
		{IntegrationID: cfg.ID, DeviceAExtID: "demo-sw-agg", PortAIdx: 2, DeviceBExtID: "demo-sw-24", PortBIdx: 25, SpeedMbps: 10000, Source: "lldp"},
		{IntegrationID: cfg.ID, DeviceAExtID: "demo-sw-agg", PortAIdx: 5, DeviceBExtID: "demo-sw-24", PortBIdx: 26, SpeedMbps: 10000, Source: "lldp"},
	}

	// WAN uplinks, Wi-Fi broadcasts, AP radios, and controller networks for IPAM sync.
	snap.WANs = []store.LiveWAN{
		{IntegrationID: cfg.ID, SiteID: cfg.SiteID, Name: "WAN 1 (Fiber)", Interface: "wan", Status: "up", IP: "203.0.113.10", Gateway: "203.0.113.1", ISP: "Example Fiber", LatencyMS: math.Round((4.2+wave*0.8)*10) / 10, TxBps: int64(42_000_000 + wave*18_000_000), RxBps: int64(210_000_000 + wave2*95_000_000), UptimePct: 99.98},
		{IntegrationID: cfg.ID, SiteID: cfg.SiteID, Name: "WAN 2 (LTE Failover)", Interface: "wan2", Status: "failover", IP: "203.0.113.42", ISP: "Example Wireless", LatencyMS: 28.4, UptimePct: 99.70},
	}
	snap.WLANs = []store.LiveWLAN{
		{IntegrationID: cfg.ID, SiteID: cfg.SiteID, ID: "demo-wlan-core", Name: "Lab-Core", Enabled: true, Security: "WPA3", Bands: "5 GHz / 6 GHz", VLAN: "1", ClientsCount: 2},
		{IntegrationID: cfg.ID, SiteID: cfg.SiteID, ID: "demo-wlan-iot", Name: "Lab-IoT", Enabled: true, Security: "WPA2", Bands: "2.4 GHz", VLAN: "20", ClientsCount: 1},
	}
	snap.Radios = []store.LiveRadio{
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-ap-office", Band: "2.4 GHz", Channel: 6, WidthMHz: 20, TxPowerDBm: 14, UtilizationPct: 18, ClientsCount: 1},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-ap-office", Band: "5 GHz", Channel: 36, WidthMHz: 80, TxPowerDBm: 20, UtilizationPct: 11, ClientsCount: 1},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-ap-office", Band: "6 GHz", Channel: 149, WidthMHz: 160, TxPowerDBm: 22, UtilizationPct: 6, ClientsCount: 1},
	}
	snap.Networks = []store.LiveNetwork{
		{IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "net-core", Name: "Core LAN", CIDR: "192.0.2.0/24", VLANID: 1, Gateway: "192.0.2.1", DNS: "192.0.2.53", Purpose: "corporate", Enabled: true},
		{IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "net-iot", Name: "IoT & Cameras", CIDR: "198.51.100.0/24", VLANID: 20, Gateway: "198.51.100.1", DNS: "192.0.2.53", Purpose: "corporate", Enabled: true},
		{IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "net-guest", Name: "Guest Wi-Fi", CIDR: "203.0.113.0/24", VLANID: 99, Gateway: "203.0.113.1", Purpose: "guest", Enabled: true},
	}

	// Smart power outlets for USP PDU Pro (mounted as pdu-01) and USP Plug (discovered).
	pduOutlets := []struct {
		idx   int
		name  string
		watts float64
	}{
		{5, "gw-core-01", 34.2 + wave*1.2},
		{6, "sw-core-24", 104.6 + wave2*3.5},
		{7, "sw-agg-10g", 26.8},
		{8, "pve-01 PSU 1", 71.0 + wave*7.0},
		{9, "pve-01 PSU 2", 71.0 + wave*7.0},
		{10, "nas-01", 59.3 + wave2*2.5},
		{11, "compute-01", 64.0},
		{12, "ISP ONT Modem", 11.2},
		{13, "Spare Outlet", 0},
	}
	for _, o := range pduOutlets {
		on := !d.outletOff[fmt.Sprintf("demo-pdu-01:%d", o.idx)]
		w := math.Round(o.watts*10) / 10
		if !on {
			w = 0
		}
		snap.Outlets = append(snap.Outlets, store.LiveOutlet{
			IntegrationID:    cfg.ID,
			DeviceExternalID: "demo-pdu-01",
			Index:            o.idx,
			Name:             o.name,
			RelayState:       on,
			CycleEnabled:     true,
			HasMetering:      true,
			PowerW:           w,
			CurrentA:         math.Round((w/120.0)*100) / 100,
			VoltageV:         120.4,
			CanCycle:         true,
			CanToggle:        true,
		})
	}
	plugOn := !d.outletOff["demo-plug-01:1"]
	plugW := 14.5
	if !plugOn {
		plugW = 0
	}
	snap.Outlets = append(snap.Outlets, store.LiveOutlet{
		IntegrationID:    cfg.ID,
		DeviceExternalID: "demo-plug-01",
		Index:            1,
		Name:             "Modem Smart Plug",
		RelayState:       plugOn,
		CycleEnabled:     true,
		HasMetering:      true,
		PowerW:           plugW,
		CurrentA:         math.Round((plugW/120.0)*100) / 100,
		VoltageV:         120.4,
		CanCycle:         true,
		CanToggle:        true,
	})

	snap.Devices = []store.LiveDevice{
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-udm-se", Name: "gw-core-01", Model: "UDM SE",
			Kind: "unifi_device", ProductLine: "gateway", MAC: "02:00:5e:10:00:01", IP: "192.0.2.1", State: "online",
			Locating: d.locating["demo-udm-se"], Firmware: "4.1.13", UptimeSec: baseUptime, CPUPct: 24.5 + wave*5.0, MemPct: 58.2,
			TempC: 47.0, FanPct: 35, PoETotalW: math.Round(udmPoeTotal*10) / 10, PoEWattsKnown: true,
			UplinkTxBps: int64(42_000_000 + wave*18_000_000), UplinkRxBps: int64(210_000_000 + wave2*95_000_000),
			Capabilities: []string{"restart", "locate", "poe_cycle", "poe_toggle", "port_toggle"},
		},
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-sw-24", Name: "sw-core-24", Model: "USW Pro Max 24 PoE",
			Kind: "unifi_device", ProductLine: "switch", MAC: "02:00:5e:10:00:02", IP: "192.0.2.2", State: "online",
			Locating: d.locating["demo-sw-24"], Firmware: "7.1.26", UptimeSec: baseUptime, CPUPct: 14.2 + wave2*3.0, MemPct: 41.0,
			TempC: 43.5, FanPct: 28, ClientsCount: 14, PoETotalW: math.Round(swPoeTotal*10) / 10, PoEWattsKnown: true,
			UplinkTxBps: int64(98_000_000 + wave*25_000_000), UplinkRxBps: int64(130_000_000 + wave2*32_000_000),
			Capabilities: []string{"restart", "locate", "poe_cycle", "poe_toggle", "port_toggle"},
		},
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-sw-agg", Name: "sw-agg-10g", Model: "USW Aggregation",
			Kind: "unifi_device", ProductLine: "switch", MAC: "02:00:5e:10:00:03", IP: "192.0.2.3", State: "online",
			Locating: d.locating["demo-sw-agg"], Firmware: "7.1.26", UptimeSec: baseUptime, CPUPct: 11.0, MemPct: 33.4, TempC: 39.0,
			UplinkTxBps: int64(380_000_000 + wave*110_000_000), UplinkRxBps: int64(420_000_000 + wave2*140_000_000),
			Capabilities: []string{"restart", "locate", "port_toggle"},
		},
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-pdu-01", Name: "pdu-01", Model: "USP PDU Pro",
			Kind: "unifi_device", ProductLine: "pdu", MAC: "02:00:5e:10:00:04", IP: "192.0.2.4", State: "online",
			Locating: d.locating["demo-pdu-01"], Firmware: "7.0.50", UptimeSec: baseUptime, CPUPct: 6.0, MemPct: 24.0, TempC: 34.0,
			Capabilities: []string{"restart", "locate", "outlet_cycle", "outlet_toggle"},
		},
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-ap-office", Name: "ap-office-u7", Model: "U7 Pro",
			Kind: "unifi_device", ProductLine: "ap", MAC: "02:00:5e:10:00:21", IP: "192.0.2.21", State: "online",
			Locating: d.locating["demo-ap-office"], Firmware: "7.0.66", UptimeSec: baseUptime, CPUPct: 9.4, MemPct: 38.0, TempC: 48.0, ClientsCount: 3,
			Capabilities: []string{"restart", "locate"},
		},
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-plug-01", Name: "plug-modem", Model: "USP Plug",
			Kind: "unifi_device", ProductLine: "plug", MAC: "02:00:5e:10:00:29", IP: "192.0.2.29", State: "online",
			Locating: d.locating["demo-plug-01"], Firmware: "2.2.2", UptimeSec: baseUptime,
			Capabilities: []string{"restart", "locate", "outlet_cycle", "outlet_toggle"},
		},
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-pve-01", Name: "pve-01", Model: "Proxmox VE 9",
			Kind: "proxmox_node", ProductLine: "server", MAC: "02:00:5e:10:00:11", IP: "192.0.2.11", State: "online",
			Firmware: "9.2.24", UptimeSec: baseUptime + 3600, CPUPct: 34.0 + wave*11.5, MemPct: 62.4, TempC: 51.0,
			Capabilities: []string{"vm_control"},
		},
		{
			IntegrationID: cfg.ID, SiteID: cfg.SiteID, ExternalID: "demo-nas-01", Name: "nas-01", Model: "TrueNAS SCALE",
			Kind: "truenas_host", ProductLine: "nas", MAC: "02:00:5e:10:00:10", IP: "192.0.2.10", State: "online",
			Firmware: "25.10.7", UptimeSec: baseUptime + 9000, CPUPct: 12.8 + wave2*4.0, MemPct: 74.0, TempC: 44.0,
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
		{IntegrationID: cfg.ID, PoolName: "tank", Status: "ONLINE", Healthy: true, UsedBytes: 18_400_000_000_000, TotalBytes: 32_000_000_000_000},
		{IntegrationID: cfg.ID, PoolName: "nvme-fast", Status: "ONLINE", Healthy: true, UsedBytes: 620_000_000_000, TotalBytes: 2_000_000_000_000},
	}

	snap.Containers = []store.LiveContainer{
		{DeviceExternalID: "demo-nas-01", Project: "media", Name: "jellyfin", Image: "jellyfin/jellyfin:10.11", State: "running", Ports: []string{"8096"}},
		{DeviceExternalID: "demo-nas-01", Project: "photos", Name: "server", Image: "ghcr.io/immich-app/immich-server:release", State: "running", Ports: []string{"2283"}},
		{DeviceExternalID: "demo-nas-01", Project: "photos", Name: "machine-learning", Image: "ghcr.io/immich-app/immich-machine-learning:release", State: "starting"},
		{DeviceExternalID: "demo-nas-01", Project: "photos", Name: "database", Image: "ghcr.io/immich-app/postgres:14", State: "running"},
		{DeviceExternalID: "demo-nas-01", Project: "files", Name: "permissions", Image: "busybox:1.37", State: "exited"},
		{DeviceExternalID: "demo-nas-01", Project: "files", Name: "syncthing", Image: "syncthing/syncthing:2", State: "running", Ports: []string{"8384", "22000", "22000/udp"}},
	}

	snap.Drives = []store.LiveDrive{
		// demo-pve-01: 2x NVMe + 2x SATA SSD
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-pve-01", SlotIdx: 1, Name: "nvme0n1", DriveType: "nvme", Model: "Samsung PM9A3 1.92TB", Interface: "NVMe", SizeBytes: 1_920_000_000_000, TempC: 39, Health: "healthy", Pool: "nvme-vm"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-pve-01", SlotIdx: 2, Name: "nvme1n1", DriveType: "nvme", Model: "Samsung PM9A3 1.92TB", Interface: "NVMe", SizeBytes: 1_920_000_000_000, TempC: 40, Health: "healthy", Pool: "nvme-vm"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-pve-01", SlotIdx: 3, Name: "sda", DriveType: "ssd", Model: "Intel D3-S4520 960GB", Interface: "SATA", SizeBytes: 960_000_000_000, TempC: 31, Health: "healthy", Pool: "rpool"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-pve-01", SlotIdx: 4, Name: "sdb", DriveType: "ssd", Model: "Intel D3-S4520 960GB", Interface: "SATA", SizeBytes: 960_000_000_000, TempC: 32, Health: "healthy", Pool: "rpool"},
		// demo-nas-01: 2x NVMe + 6x 8TB HDD
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-nas-01", SlotIdx: 1, Name: "nvme0n1", DriveType: "nvme", Model: "WD Red SN700 2TB", Interface: "NVMe", SizeBytes: 2_000_000_000_000, TempC: 41, Health: "healthy", Pool: "nvme-fast"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-nas-01", SlotIdx: 2, Name: "nvme1n1", DriveType: "nvme", Model: "WD Red SN700 2TB", Interface: "NVMe", SizeBytes: 2_000_000_000_000, TempC: 42, Health: "healthy", Pool: "nvme-fast"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-nas-01", SlotIdx: 3, Name: "sda", DriveType: "hdd", Model: "Seagate Exos X18 8TB", Interface: "SATA", SizeBytes: 8_000_000_000_000, RPM: 7200, TempC: 34, Health: "healthy", Pool: "tank"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-nas-01", SlotIdx: 4, Name: "sdb", DriveType: "hdd", Model: "Seagate Exos X18 8TB", Interface: "SATA", SizeBytes: 8_000_000_000_000, RPM: 7200, TempC: 35, Health: "healthy", Pool: "tank"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-nas-01", SlotIdx: 5, Name: "sdc", DriveType: "hdd", Model: "Seagate Exos X18 8TB", Interface: "SATA", SizeBytes: 8_000_000_000_000, RPM: 7200, TempC: 34, Health: "healthy", Pool: "tank"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-nas-01", SlotIdx: 6, Name: "sdd", DriveType: "hdd", Model: "Seagate Exos X18 8TB", Interface: "SATA", SizeBytes: 8_000_000_000_000, RPM: 7200, TempC: 36, Health: "healthy", Pool: "tank"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-nas-01", SlotIdx: 7, Name: "sde", DriveType: "hdd", Model: "Seagate Exos X18 8TB", Interface: "SATA", SizeBytes: 8_000_000_000_000, RPM: 7200, TempC: 35, Health: "healthy", Pool: "tank"},
		{IntegrationID: cfg.ID, DeviceExternalID: "demo-nas-01", SlotIdx: 8, Name: "sdf", DriveType: "hdd", Model: "Seagate Exos X18 8TB", Interface: "SATA", SizeBytes: 8_000_000_000_000, RPM: 7200, TempC: 35, Health: "healthy", Pool: "tank"},
	}

	return snap, nil
}

// ExecuteAction simulates PoE port bounce/toggle, port enable/disable, locate LED, outlet controls,
// client reconnect/block, device restart, and Proxmox VM power changes.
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
	case "toggle_poe_port":
		key := fmt.Sprintf("%s:%d", req.ExternalID, req.PortIdx)
		d.poeOff[key] = !req.Enable
		mode := "off"
		if req.Enable {
			mode = "auto"
		}
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Simulated PoE set to %s on port %d", mode, req.PortIdx)}, nil
	case "toggle_port_admin":
		key := fmt.Sprintf("%s:%d", req.ExternalID, req.PortIdx)
		d.portDisabled[key] = !req.Enable
		label := "disabled"
		if req.Enable {
			label = "enabled"
		}
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Simulated port %d %s", req.PortIdx, label)}, nil
	case "locate_device":
		d.locating[req.ExternalID] = req.Enable
		state := "disabled"
		if req.Enable {
			state = "enabled (blinking)"
		}
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Simulated Locate LED %s on %s", state, req.ExternalID)}, nil
	case "power_cycle_outlet":
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Simulated power cycle on %s outlet %d", req.ExternalID, req.OutletIdx)}, nil
	case "toggle_outlet":
		key := fmt.Sprintf("%s:%d", req.ExternalID, req.OutletIdx)
		d.outletOff[key] = !req.Enable
		label := "OFF"
		if req.Enable {
			label = "ON"
		}
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Simulated outlet %d switched %s", req.OutletIdx, label)}, nil
	case "reconnect_client":
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Simulated reconnect sent to %s", strings.TrimSpace(req.ClientID))}, nil
	case "block_client":
		d.blockedClients[req.ClientID] = true
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Simulated block applied to %s", req.ClientID)}, nil
	case "unblock_client":
		delete(d.blockedClients, req.ClientID)
		return ActionResult{Status: "ok", Message: fmt.Sprintf("Simulated unblock applied to %s", req.ClientID)}, nil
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
	case "vm_shutdown":
		d.guestStates[req.VMID] = "stopped"
		return ActionResult{
			Status:  "ok",
			Message: fmt.Sprintf("Simulated VM %d gracefully shut down", req.VMID),
		}, nil
	case "vm_stop":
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

// Updates pretends that the TrueNAS has a new version and the Proxmox VE node routine packages.
func (d *DemoProvider) Updates(context.Context, store.Integration) ([]System, error) {
	return []System{
		{Product: ProductTrueNAS, Name: "nas-01", Page: updatePage(ProductTrueNAS, "https://nas-01.example", ""), Installed: "25.10.7", Version: "25.10.9"},
		{Product: ProductProxmox, Name: "pve-01", Page: updatePage(ProductProxmox, "https://pve-01.example:8006", "pve-01"), Installed: "9.2.24", Packages: true},
	}, nil
}
