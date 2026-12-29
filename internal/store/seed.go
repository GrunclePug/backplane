package store

import (
	"context"
	"encoding/json"
	"fmt"
)

func makeSwitchPorts(rj45Count int, poeAll bool, sfpCount int, sfpKind string) []TemplatePort {
	ports := make([]TemplatePort, 0, rj45Count+sfpCount)
	for i := 1; i <= rj45Count; i++ {
		ports = append(ports, TemplatePort{
			Idx:       i,
			Name:      fmt.Sprintf("Port %d", i),
			Kind:      "rj45",
			SpeedMbps: 1000,
			PoE:       poeAll,
		})
	}
	sfpSpeed := 10000
	sfpLabel := "SFP+"
	switch sfpKind {
	case "sfp":
		sfpSpeed = 1000
		sfpLabel = "SFP"
	case "sfp28":
		sfpSpeed = 25000
		sfpLabel = "SFP28"
	case "qsfp":
		sfpSpeed = 40000
		sfpLabel = "QSFP"
	}
	for i := 1; i <= sfpCount; i++ {
		ports = append(ports, TemplatePort{
			Idx:       rj45Count + i,
			Name:      fmt.Sprintf("%s %d", sfpLabel, rj45Count+i),
			Kind:      sfpKind,
			SpeedMbps: sfpSpeed,
		})
	}
	return ports
}

func makeUDMPorts(lanPoE bool) []TemplatePort {
	ports := makeSwitchPorts(8, lanPoE, 0, "")
	ports = append(ports,
		TemplatePort{Idx: 9, Name: "WAN 1 (2.5G)", Kind: "rj45", SpeedMbps: 2500},
		TemplatePort{Idx: 10, Name: "WAN 2 (SFP+)", Kind: "sfp_plus", SpeedMbps: 10000},
		TemplatePort{Idx: 11, Name: "LAN (SFP+)", Kind: "sfp_plus", SpeedMbps: 10000},
	)
	return ports
}

func makeUCGPorts() []TemplatePort {
	return []TemplatePort{
		{Idx: 1, Name: "LAN 1 (2.5G)", Kind: "rj45", Face: "rear", SpeedMbps: 2500},
		{Idx: 2, Name: "LAN 2 (2.5G)", Kind: "rj45", Face: "rear", SpeedMbps: 2500},
		{Idx: 3, Name: "LAN 3 (2.5G)", Kind: "rj45", Face: "rear", SpeedMbps: 2500},
		{Idx: 4, Name: "LAN 4 (2.5G PoE+)", Kind: "rj45", Face: "rear", SpeedMbps: 2500, PoE: true},
		{Idx: 5, Name: "WAN 1 (10G)", Kind: "rj45", Face: "rear", SpeedMbps: 10000},
		{Idx: 6, Name: "SFP+ 6 (10G)", Kind: "sfp_plus", Face: "rear", SpeedMbps: 10000},
		{Idx: 7, Name: "SFP+ 7 (10G WAN)", Kind: "sfp_plus", Face: "rear", SpeedMbps: 10000},
	}
}

func makeEFGPorts() []TemplatePort {
	return []TemplatePort{
		{Idx: 1, Name: "WAN 1 (2.5G)", Kind: "rj45", SpeedMbps: 2500},
		{Idx: 2, Name: "Port 2 (2.5G)", Kind: "rj45", SpeedMbps: 2500},
		{Idx: 3, Name: "SFP+ 3 (10G)", Kind: "sfp_plus", SpeedMbps: 10000},
		{Idx: 4, Name: "SFP+ 4 (10G)", Kind: "sfp_plus", SpeedMbps: 10000},
		{Idx: 5, Name: "WAN 2 (25G SFP28)", Kind: "sfp28", SpeedMbps: 25000},
		{Idx: 6, Name: "SFP28 6 (25G)", Kind: "sfp28", SpeedMbps: 25000},
	}
}

func makeTieredSwitchPorts(gbE, twoPointFiveG, tenGRJ45, poeCount, sfpPlusCount int) []TemplatePort {
	total := gbE + twoPointFiveG + tenGRJ45 + sfpPlusCount
	ports := make([]TemplatePort, 0, total)
	idx := 1
	for range gbE {
		ports = append(ports, TemplatePort{
			Idx: idx, Name: fmt.Sprintf("Port %d", idx), Kind: "rj45", SpeedMbps: 1000, PoE: idx <= poeCount,
		})
		idx++
	}
	for range twoPointFiveG {
		ports = append(ports, TemplatePort{
			Idx: idx, Name: fmt.Sprintf("Port %d (2.5G)", idx), Kind: "rj45", SpeedMbps: 2500, PoE: idx <= poeCount,
		})
		idx++
	}
	for range tenGRJ45 {
		ports = append(ports, TemplatePort{
			Idx: idx, Name: fmt.Sprintf("Port %d (10G)", idx), Kind: "rj45", SpeedMbps: 10000, PoE: idx <= poeCount,
		})
		idx++
	}
	for range sfpPlusCount {
		ports = append(ports, TemplatePort{
			Idx: idx, Name: fmt.Sprintf("SFP+ %d", idx), Kind: "sfp_plus", SpeedMbps: 10000,
		})
		idx++
	}
	return ports
}

func makeFlex25G8Ports() []TemplatePort {
	ports := make([]TemplatePort, 0, 10)
	for i := 1; i <= 8; i++ {
		ports = append(ports, TemplatePort{
			Idx: i, Name: fmt.Sprintf("Port %d (2.5G)", i), Kind: "rj45", SpeedMbps: 2500, PoE: true,
		})
	}
	ports = append(ports,
		TemplatePort{Idx: 9, Name: "10G Combo (RJ45 PoE In)", Kind: "rj45", SpeedMbps: 10000},
		TemplatePort{Idx: 10, Name: "10G Combo (SFP+)", Kind: "sfp_plus", SpeedMbps: 10000},
	)
	return ports
}

func makeUSPPDUProPorts() []TemplatePort {
	ports := make([]TemplatePort, 0, 24)
	for i := 1; i <= 4; i++ {
		ports = append(ports, TemplatePort{
			Idx: i, Name: fmt.Sprintf("USB-C %d", i), Kind: "power", Face: "front",
		})
	}
	for i := 5; i <= 20; i++ {
		ports = append(ports, TemplatePort{
			Idx: i, Name: fmt.Sprintf("Outlet %d", i), Kind: "power", Face: "front",
		})
	}
	ports = append(ports,
		TemplatePort{Idx: 21, Name: "Mgmt (100M)", Kind: "rj45", Face: "front", SpeedMbps: 100},
		TemplatePort{Idx: 22, Name: "WAN (GbE)", Kind: "rj45", Face: "front", SpeedMbps: 1000},
		TemplatePort{Idx: 23, Name: "LAN Out (GbE)", Kind: "rj45", Face: "front", SpeedMbps: 1000},
		TemplatePort{Idx: 24, Name: "ISP In (GbE)", Kind: "rj45", Face: "rear", SpeedMbps: 1000},
	)
	return ports
}

func makeUSPRPSPorts() []TemplatePort {
	ports := make([]TemplatePort, 0, 7)
	ports = append(ports, TemplatePort{
		Idx: 1, Name: "Mgmt (GbE)", Kind: "rj45", Face: "front", SpeedMbps: 1000,
	})
	for i := 1; i <= 6; i++ {
		ports = append(ports, TemplatePort{
			Idx: i + 1, Name: fmt.Sprintf("USP DC %d", i), Kind: "power", Face: "rear",
		})
	}
	return ports
}

func makePatchPanelPorts(count int) []TemplatePort {
	ports := make([]TemplatePort, 0, count)
	for i := 1; i <= count; i++ {
		ports = append(ports, TemplatePort{
			Idx:  i,
			Name: fmt.Sprintf("K%02d", i),
			Kind: "keystone",
			Face: "both",
		})
	}
	return ports
}

func makePDUPorts(count int) []TemplatePort {
	ports := make([]TemplatePort, 0, count)
	for i := 1; i <= count; i++ {
		ports = append(ports, TemplatePort{
			Idx:  i,
			Name: fmt.Sprintf("Outlet %d", i),
			Kind: "power",
		})
	}
	return ports
}

func makeServerPorts(nics int, sfp int, ipmi bool) []TemplatePort {
	var ports []TemplatePort
	idx := 1
	for i := 1; i <= nics; i++ {
		ports = append(ports, TemplatePort{Idx: idx, Name: fmt.Sprintf("NIC %d", i), Kind: "rj45"})
		idx++
	}
	for i := 1; i <= sfp; i++ {
		ports = append(ports, TemplatePort{Idx: idx, Name: fmt.Sprintf("SFP+ %d", i), Kind: "sfp_plus"})
		idx++
	}
	if ipmi {
		ports = append(ports, TemplatePort{Idx: idx, Name: "IPMI / BMC", Kind: "rj45"})
	}
	return ports
}

// SeedBuiltins populates the built-in device template catalog and default site if empty.
// Switch WattageW values represent chassis base draw (excluding PoE output budget) so rack
// rollups do not double-count downstream PoE load.
func (s *Store) SeedBuiltins(ctx context.Context) error {
	templates := []DeviceTemplate{
		{
			Manufacturer: "Ubiquiti", Model: "UDM Pro / SE", Category: "gateway",
			UHeight: 1, DepthMM: 286, WeightKG: 4.95, WattageW: 35, FaceStyle: "unifi_silver",
			Ports: makeUDMPorts(true), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "UDM Pro Max", Category: "gateway",
			UHeight: 1, DepthMM: 286, WeightKG: 4.7, WattageW: 50, FaceStyle: "unifi_silver",
			Ports: makeUDMPorts(false), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "UCG Ultra / Max / Fiber", Category: "gateway",
			UHeight: 1, DepthMM: 142, WeightKG: 0.7, WattageW: 16, FaceStyle: "unifi_silver",
			Ports: makeUCGPorts(), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "EFG (Enterprise Fortress Gateway)", Category: "gateway",
			UHeight: 1, DepthMM: 400, WeightKG: 7.3, WattageW: 85, FaceStyle: "unifi_silver",
			Ports: makeEFGPorts(), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USW Pro Max 16 PoE", Category: "switch",
			UHeight: 1, DepthMM: 160, WeightKG: 2.1, WattageW: 30, FaceStyle: "unifi_silver",
			Ports: makeTieredSwitchPorts(12, 4, 0, 16, 2), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USW Pro Max 24 PoE", Category: "switch",
			UHeight: 1, DepthMM: 325, WeightKG: 5.1, WattageW: 50, FaceStyle: "unifi_silver",
			Ports: makeTieredSwitchPorts(16, 8, 0, 24, 2), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USW Pro Max 48 PoE", Category: "switch",
			UHeight: 1, DepthMM: 400, WeightKG: 6.2, WattageW: 70, FaceStyle: "unifi_silver",
			Ports: makeTieredSwitchPorts(32, 16, 0, 48, 4), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USW Pro HD 24 PoE", Category: "switch",
			UHeight: 1, DepthMM: 325, WeightKG: 5.4, WattageW: 60, FaceStyle: "unifi_silver",
			Ports: makeTieredSwitchPorts(0, 22, 2, 24, 4), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USW Enterprise 24 PoE", Category: "switch",
			UHeight: 1, DepthMM: 325, WeightKG: 5.1, WattageW: 50, FaceStyle: "unifi_silver",
			Ports: makeTieredSwitchPorts(12, 12, 0, 24, 2), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USW Lite 16 PoE", Category: "switch",
			UHeight: 1, DepthMM: 185, WeightKG: 1.2, WattageW: 15, FaceStyle: "unifi_silver",
			Ports: makeTieredSwitchPorts(16, 0, 0, 8, 0), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USW Lite 8 PoE", Category: "switch",
			UHeight: 1, DepthMM: 100, WeightKG: 0.3, WattageW: 8, FaceStyle: "unifi_silver",
			Ports: makeTieredSwitchPorts(8, 0, 0, 4, 0), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USW Flex 2.5G 8 PoE", Category: "switch",
			UHeight: 1, DepthMM: 120, WeightKG: 0.6, WattageW: 14, FaceStyle: "unifi_silver",
			Ports: makeFlex25G8Ports(), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USW Aggregation (8-Port SFP+)", Category: "switch",
			UHeight: 1, DepthMM: 120, WeightKG: 2.65, WattageW: 30, FaceStyle: "unifi_silver",
			Ports: makeSwitchPorts(0, false, 8, "sfp_plus"), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USW Pro Aggregation", Category: "switch",
			UHeight: 1, DepthMM: 325, WeightKG: 4.6, WattageW: 60, FaceStyle: "unifi_silver",
			Ports: append(makeSwitchPorts(0, false, 28, "sfp_plus"),
				TemplatePort{Idx: 29, Name: "SFP28 29", Kind: "sfp28", SpeedMbps: 25000},
				TemplatePort{Idx: 30, Name: "SFP28 30", Kind: "sfp28", SpeedMbps: 25000},
				TemplatePort{Idx: 31, Name: "SFP28 31", Kind: "sfp28", SpeedMbps: 25000},
				TemplatePort{Idx: 32, Name: "SFP28 32", Kind: "sfp28", SpeedMbps: 25000},
			), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USW Pro 24", Category: "switch",
			UHeight: 1, DepthMM: 285, WeightKG: 4.3, WattageW: 25, FaceStyle: "unifi_silver",
			Ports: makeSwitchPorts(24, false, 2, "sfp_plus"), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "U7 Pro / U7 Pro Max (AP)", Category: "ap",
			UHeight: 1, DepthMM: 206, WeightKG: 0.7, WattageW: 21, FaceStyle: "unifi_silver",
			Ports: []TemplatePort{{Idx: 1, Name: "2.5GbE PoE In", Kind: "rj45", SpeedMbps: 2500}}, IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "U6 Pro / U6 Enterprise (AP)", Category: "ap",
			UHeight: 1, DepthMM: 197, WeightKG: 0.6, WattageW: 15, FaceStyle: "unifi_silver",
			Ports: []TemplatePort{{Idx: 1, Name: "GbE PoE In", Kind: "rj45", SpeedMbps: 1000}}, IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USP PDU Pro", Category: "pdu",
			UHeight: 2, DepthMM: 221, WeightKG: 3.4, WattageW: 15, FaceStyle: "unifi_silver",
			Ports: makeUSPPDUProPorts(), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USP Plug (Smart Power Plug)", Category: "pdu",
			UHeight: 1, DepthMM: 70, WeightKG: 0.2, WattageW: 2, FaceStyle: "unifi_silver",
			Ports: makePDUPorts(1), IsBuiltin: true,
		},
		{
			Manufacturer: "Ubiquiti", Model: "USP RPS (Redundant Power)", Category: "ups",
			UHeight: 1, DepthMM: 325, WeightKG: 5.5, WattageW: 25, FaceStyle: "unifi_silver",
			Ports: makeUSPRPSPorts(), IsBuiltin: true,
		},
		{
			Manufacturer: "MikroTik", Model: "CRS309-1G-8S+IN", Category: "switch",
			UHeight: 1, DepthMM: 141, WeightKG: 1.0, WattageW: 23, FaceStyle: "server_dark",
			Ports: makeSwitchPorts(1, false, 8, "sfp_plus"), IsBuiltin: true,
		},
		{
			Manufacturer: "OPNsense / pfSense", Model: "1U Firewall Appliance", Category: "gateway",
			UHeight: 1, DepthMM: 250, WeightKG: 3.8, WattageW: 35, FaceStyle: "server_dark",
			Ports: makeSwitchPorts(4, false, 2, "sfp_plus"), IsBuiltin: true,
		},
		{
			Manufacturer: "Dell", Model: "PowerEdge R640 (1U)", Category: "server",
			UHeight: 1, DepthMM: 715, WeightKG: 21.9, WattageW: 180, FaceStyle: "server_dark",
			Ports: makeServerPorts(4, 2, true), IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "24-Port Keystone Patch Panel", Category: "patch_panel",
			UHeight: 1, DepthMM: 40, WeightKG: 0.7, WattageW: 0, FaceStyle: "patch_panel",
			Ports: makePatchPanelPorts(24), IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "48-Port Keystone Patch Panel", Category: "patch_panel",
			UHeight: 2, DepthMM: 50, WeightKG: 1.2, WattageW: 0, FaceStyle: "patch_panel",
			Ports: makePatchPanelPorts(48), IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "1U Compute Server", Category: "server",
			UHeight: 1, DepthMM: 650, WeightKG: 14.0, WattageW: 140, FaceStyle: "server_dark",
			Ports: makeServerPorts(2, 2, true), IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "2U Hypervisor Server", Category: "server",
			UHeight: 2, DepthMM: 680, WeightKG: 21.0, WattageW: 220, FaceStyle: "server_dark",
			Ports: makeServerPorts(2, 2, true), IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "4U Storage NAS (12-Bay)", Category: "nas",
			UHeight: 4, DepthMM: 650, WeightKG: 28.5, WattageW: 190, FaceStyle: "server_dark",
			Ports: makeServerPorts(2, 2, true), IsBuiltin: true,
		},
		{
			Manufacturer: "APC", Model: "Smart-UPS 1500VA (2U)", Category: "ups",
			UHeight: 2, DepthMM: 457, WeightKG: 26.0, WattageW: 20, FaceStyle: "ups",
			Ports: makePDUPorts(8), IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "1U Brush / Cable Manager", Category: "blank",
			UHeight: 1, DepthMM: 80, WeightKG: 0.5, WattageW: 0, FaceStyle: "blank",
			Ports: nil, IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "1U Vented Cantilever Shelf", Category: "shelf",
			UHeight: 1, DepthMM: 300, WeightKG: 2.2, WattageW: 0, FaceStyle: "shelf",
			Ports: nil, IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "2U Vented Cantilever Shelf", Category: "shelf",
			UHeight: 2, DepthMM: 350, WeightKG: 3.1, WattageW: 0, FaceStyle: "shelf",
			Ports: nil, IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "6U Rackmount LCD Monitor", Category: "monitor",
			UHeight: 6, DepthMM: 120, WeightKG: 5.4, WattageW: 25, FaceStyle: "monitor",
			Ports: nil, IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "1U Pull-Out Rack KVM Console", Category: "monitor",
			UHeight: 1, DepthMM: 550, WeightKG: 11.0, WattageW: 18, FaceStyle: "monitor",
			Ports: nil, IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "ISP Cable / Fiber Modem", Category: "gateway",
			UHeight: 1, DepthMM: 180, WeightKG: 0.5, WattageW: 12, FaceStyle: "server_dark",
			Ports: []TemplatePort{
				{Idx: 1, Name: "WAN", Kind: "rj45", SpeedMbps: 2500},
				{Idx: 2, Name: "LAN 2.5GbE", Kind: "rj45", SpeedMbps: 2500},
			}, IsBuiltin: true,
		},
		{
			Manufacturer: "Raspberry Pi", Model: "Raspberry Pi 5 / SBC", Category: "server",
			UHeight: 1, DepthMM: 85, WeightKG: 0.1, WattageW: 8, FaceStyle: "server_dark",
			Ports: []TemplatePort{{Idx: 1, Name: "GbE", Kind: "rj45"}}, IsBuiltin: true,
		},
		{
			Manufacturer: "Generic", Model: "Mini PC (1L NUC / Tiny)", Category: "server",
			UHeight: 1, DepthMM: 180, WeightKG: 1.3, WattageW: 25, FaceStyle: "server_dark",
			Ports: makeServerPorts(2, 0, false), IsBuiltin: true,
		},
	}

	for _, t := range templates {
		b, _ := json.Marshal(t.Ports)
		_, err := s.write.ExecContext(ctx,
			`INSERT INTO device_templates
				(manufacturer, model, category, u_height, depth_mm, weight_kg, wattage_w, face_style, ports_json, is_builtin)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
			 ON CONFLICT(manufacturer, model) DO UPDATE SET
				category   = excluded.category,
				u_height   = excluded.u_height,
				depth_mm   = excluded.depth_mm,
				weight_kg  = excluded.weight_kg,
				wattage_w  = excluded.wattage_w,
				face_style = excluded.face_style,
				ports_json = excluded.ports_json
			 WHERE device_templates.is_builtin = 1`,
			t.Manufacturer, t.Model, t.Category, t.UHeight, t.DepthMM, t.WeightKG, t.WattageW, t.FaceStyle, string(b),
		)
		if err != nil {
			return fmt.Errorf("seed template %s: %w", t.Model, err)
		}
	}

	// Ensure at least one site exists.
	sites, err := s.ListSites(ctx)
	if err != nil {
		return err
	}
	if len(sites) == 0 {
		if _, err := s.CreateSite(ctx, "Homelab", "homelab", "Primary homelab rack & network site"); err != nil {
			return err
		}
	}
	return nil
}

// SeedDemoData populates a sample rack, simulated live UniFi/Proxmox/TrueNAS feed,
// patch cables, IPAM subnets, disabled example probes, and a sample Rack Monitor dashboard
// (only called when explicitly opted into via -demo or BACKPLANE_DEMO_SEED=true).
// Uses RFC 5737 documentation IP space (192.0.2.0/24).
func (s *Store) SeedDemoData(ctx context.Context) error {
	racks, err := s.ListRacks(ctx)
	if err != nil {
		return err
	}
	if len(racks) > 0 {
		return nil
	}

	sites, err := s.ListSites(ctx)
	if err != nil || len(sites) == 0 {
		return err
	}
	siteID := sites[0].ID

	demoInt, err := s.CreateIntegration(ctx, Integration{
		SiteID:          siteID,
		Name:            "Homelab Simulator (Demo)",
		Kind:            "demo",
		BaseURL:         "sim://local",
		SiteRef:         "default",
		Enabled:         true,
		PollIntervalSec: 10,
	})
	if err != nil {
		return fmt.Errorf("seed demo integration: %w", err)
	}

	rack, err := s.CreateRack(ctx, Rack{
		SiteID:        siteID,
		Name:          "Core Rack 01",
		Location:      "Lab Closet",
		UHeight:       24,
		WidthMM:       600,
		DepthMM:       900,
		PowerBudgetW:  1800,
		WeightLimitKG: 350,
		Numbering:     "bottom_up",
		Notes:         "Sample 24U rack bound to the built-in live UniFi / Proxmox / TrueNAS simulator. Replace or add your real UniFi API key under Integrations.",
	})
	if err != nil {
		return fmt.Errorf("seed demo rack: %w", err)
	}

	templates, err := s.ListDeviceTemplates(ctx)
	if err != nil {
		return err
	}
	byModel := make(map[string]DeviceTemplate, len(templates))
	for _, t := range templates {
		byModel[t.Model] = t
	}

	intID := demoInt.ID
	mount := func(model, name string, uPos int, ip, mac, extID, notes string) (Device, error) {
		t := byModel[model]
		var tmplID *int64
		if t.ID > 0 {
			id := t.ID
			tmplID = &id
		}
		var iID *int64
		if extID != "" {
			iID = &intID
		}
		return s.CreateDevice(ctx, Device{
			RackID:        rack.ID,
			TemplateID:    tmplID,
			Name:          name,
			Manufacturer:  t.Manufacturer,
			Model:         t.Model,
			Category:      t.Category,
			UPosition:     uPos,
			UHeight:       max(1, t.UHeight),
			Face:          "front",
			DepthMM:       t.DepthMM,
			WeightKG:      t.WeightKG,
			WattageW:      t.WattageW,
			FaceStyle:     t.FaceStyle,
			MgmtIP:        ip,
			MAC:           mac,
			Notes:         notes,
			IntegrationID: iID,
			ExternalID:    extID,
		}, t.Ports)
	}

	udm, err := mount("UDM Pro / SE", "gw-core-01", 23, "192.0.2.1", "02:00:5e:10:00:01", "demo-udm-se", "Primary UniFi gateway")
	if err != nil {
		return err
	}
	patch, err := mount("24-Port Keystone Patch Panel", "patch-01", 22, "", "", "", "Cat6a wall drops & rack interconnects")
	if err != nil {
		return err
	}
	sw24, err := mount("USW Pro Max 24 PoE", "sw-core-24", 21, "192.0.2.2", "02:00:5e:10:00:02", "demo-sw-24", "Core PoE distribution switch")
	if err != nil {
		return err
	}
	agg, err := mount("USW Aggregation (8-Port SFP+)", "sw-agg-10g", 20, "192.0.2.3", "02:00:5e:10:00:03", "demo-sw-agg", "10GbE fiber/DAC backbone")
	if err != nil {
		return err
	}
	_, err = mount("1U Brush / Cable Manager", "brush-01", 19, "", "", "", "Horizontal cable pass-through")
	if err != nil {
		return err
	}
	pve, err := mount("2U Hypervisor Server", "pve-01", 15, "192.0.2.11", "02:00:5e:10:00:11", "demo-pve-01", "Proxmox VE hypervisor node")
	if err != nil {
		return err
	}
	appSrv, err := mount("1U Compute Server", "compute-01", 13, "192.0.2.12", "02:00:5e:10:00:12", "", "Dedicated Docker & game host")
	if err != nil {
		return err
	}
	nas, err := mount("4U Storage NAS (12-Bay)", "nas-01", 7, "192.0.2.10", "02:00:5e:10:00:10", "demo-nas-01", "TrueNAS ZFS storage array")
	if err != nil {
		return err
	}
	pdu, err := mount("USP PDU Pro", "pdu-01", 4, "192.0.2.4", "02:00:5e:10:00:04", "demo-pdu-01", "Rack switched power distribution")
	if err != nil {
		return err
	}
	ups, err := mount("Smart-UPS 1500VA (2U)", "ups-01", 1, "192.0.2.5", "02:00:5e:10:00:05", "", "Battery backup")
	if err != nil {
		return err
	}

	portID := func(devID int64, idx int) int64 {
		ports, _ := s.ListDevicePorts(ctx, devID)
		for _, p := range ports {
			if p.PortIdx == idx {
				return p.ID
			}
		}
		return 0
	}
	demoCables := []Cable{
		{RackID: rack.ID, PortAID: portID(udm.ID, 11), PortBID: portID(agg.ID, 1), CableType: "dac", Color: "#a855f7", LengthM: 0.5, Label: "10G Uplink GW→Agg"},
		{RackID: rack.ID, PortAID: portID(agg.ID, 2), PortBID: portID(sw24.ID, 25), CableType: "dac", Color: "#a855f7", LengthM: 0.5, Label: "10G Agg→SW24"},
		{RackID: rack.ID, PortAID: portID(agg.ID, 3), PortBID: portID(pve.ID, 3), CableType: "fiber_om4", Color: "#06b6d4", LengthM: 1.5, Label: "10G Agg→PVE01"},
		{RackID: rack.ID, PortAID: portID(agg.ID, 4), PortBID: portID(nas.ID, 3), CableType: "fiber_om4", Color: "#06b6d4", LengthM: 2.0, Label: "10G Agg→NAS01"},
		{RackID: rack.ID, PortAID: portID(patch.ID, 1), PortBID: portID(sw24.ID, 1), CableType: "cat6a", Color: "#3b82f6", LengthM: 0.3, Label: "AP Office (PoE)"},
		{RackID: rack.ID, PortAID: portID(patch.ID, 2), PortBID: portID(sw24.ID, 2), CableType: "cat6a", Color: "#3b82f6", LengthM: 0.3, Label: "AP Hallway (PoE)"},
		{RackID: rack.ID, PortAID: portID(sw24.ID, 5), PortBID: portID(appSrv.ID, 1), CableType: "cat6", Color: "#22c55e", LengthM: 1.0, Label: "Compute Mgmt"},
		{RackID: rack.ID, PortAID: portID(sw24.ID, 6), PortBID: portID(pve.ID, 5), CableType: "cat6", Color: "#eab308", LengthM: 1.0, Label: "PVE01 IPMI"},
	}
	for _, c := range demoCables {
		if c.PortAID > 0 && c.PortBID > 0 {
			_, _ = s.CreateCable(ctx, c)
		}
	}
	// pve-01 has both power supplies on the same PDU, so the demo shows the warning.
	for _, p := range []struct{ dev, outlet int64 }{
		{udm.ID, portID(pdu.ID, 5)},
		{sw24.ID, portID(pdu.ID, 6)},
		{agg.ID, portID(pdu.ID, 7)},
		{pve.ID, portID(pdu.ID, 8)},
		{pve.ID, portID(pdu.ID, 9)},
		{nas.ID, portID(pdu.ID, 10)},
		{nas.ID, portID(ups.ID, 1)},
		{appSrv.ID, portID(pdu.ID, 11)},
	} {
		if err := s.PlugIn(ctx, rack.ID, p.dev, 0, p.outlet); err != nil {
			return fmt.Errorf("plug in demo device: %w", err)
		}
	}

	mgmtNet, err := s.CreateNetwork(ctx, Network{
		SiteID: siteID, Name: "Core LAN", CIDR: "192.0.2.0/24", VLANID: 1,
		Gateway: "192.0.2.1", DNS: "192.0.2.53", Description: "Example RFC 5737 management & server LAN",
	})
	if err == nil {
		for _, a := range []IPAllocation{
			{NetworkID: mgmtNet.ID, IP: "192.0.2.1", Hostname: "gw-core-01", MAC: "02:00:5e:10:00:01", Status: "static", DeviceID: &udm.ID},
			{NetworkID: mgmtNet.ID, IP: "192.0.2.2", Hostname: "sw-core-24", MAC: "02:00:5e:10:00:02", Status: "static", DeviceID: &sw24.ID},
			{NetworkID: mgmtNet.ID, IP: "192.0.2.3", Hostname: "sw-agg-10g", MAC: "02:00:5e:10:00:03", Status: "static", DeviceID: &agg.ID},
			{NetworkID: mgmtNet.ID, IP: "192.0.2.10", Hostname: "nas-01", MAC: "02:00:5e:10:00:10", Status: "static", DeviceID: &nas.ID},
			{NetworkID: mgmtNet.ID, IP: "192.0.2.11", Hostname: "pve-01", MAC: "02:00:5e:10:00:11", Status: "static", DeviceID: &pve.ID},
			{NetworkID: mgmtNet.ID, IP: "192.0.2.12", Hostname: "compute-01", MAC: "02:00:5e:10:00:12", Status: "static", DeviceID: &appSrv.ID},
		} {
			_ = s.CreateIPAllocation(ctx, a)
		}
	}
	_, _ = s.CreateNetwork(ctx, Network{
		SiteID: siteID, Name: "IoT & Cameras", CIDR: "198.51.100.0/24", VLANID: 20,
		Gateway: "198.51.100.1", DNS: "192.0.2.53", Description: "Isolated PoE cameras and IoT devices",
	})

	// Seed disabled example probes so demo mode never sends unsolicited external traffic.
	_, _ = s.CreateProbe(ctx, Probe{
		Name: "Backplane Self", GroupName: "core", Kind: "http",
		Target: "http://127.0.0.1:8080/healthz", IntervalSec: 30, TimeoutMS: 3000, ExpectedStatus: 200,
		FailThreshold: 2, Enabled: false,
	})
	_, _ = s.CreateProbe(ctx, Probe{
		Name: "Example Gateway Check", GroupName: "core", Kind: "tcp",
		Target: "192.0.2.1:443", IntervalSec: 30, TimeoutMS: 3000,
		FailThreshold: 2, DeviceID: &udm.ID, Enabled: false,
	})

	// Seed a private Rack Monitor dashboard (it can be made public in its settings).
	dash, err := s.CreateDashboard(ctx, Dashboard{
		Name:        "Rack Monitor",
		Slug:        "rack-monitor",
		Description: "A sample for a screen on the wall. To show it there, let it be seen without signing in.",
		IsPublic:    false,
		RefreshSec:  10,
		Columns:     12,
	})
	if err == nil {
		rackCfg, _ := json.Marshal(map[string]any{"rack_id": rack.ID, "compact": true})
		swCfg, _ := json.Marshal(map[string]any{"device_id": sw24.ID})
		poeCfg, _ := json.Marshal(map[string]any{"metric": "rack_poe_w", "rack_id": rack.ID, "warn": 250, "danger": 380, "unit": "W"})
		cpuCfg, _ := json.Marshal(map[string]any{"metric": "device_cpu", "device_id": pve.ID, "warn": 70, "danger": 90, "unit": "%"})
		probeCfg, _ := json.Marshal(map[string]any{"group": ""})
		linksCfg, _ := json.Marshal(map[string]any{
			"links": []map[string]string{
				{"label": "Core rack", "url": fmt.Sprintf("/racks/%d", rack.ID), "desc": "What is where"},
				{"label": "Networks", "url": "/ipam", "desc": "Which address belongs to what"},
				{"label": "Integrations", "url": "/integrations", "desc": "UniFi, Proxmox and TrueNAS"},
			},
		})
		_, _ = s.CreateDashboardWidget(ctx, DashboardWidget{
			DashboardID: dash.ID, Title: "Core Rack 01", Kind: "rack_elevation",
			ColStart: 1, ColSpan: 6, RowStart: 1, RowSpan: 4, ConfigJSON: string(rackCfg), SortOrder: 1,
		})
		_, _ = s.CreateDashboardWidget(ctx, DashboardWidget{
			DashboardID: dash.ID, Title: "sw-core-24", Kind: "device_ports",
			ColStart: 7, ColSpan: 6, RowStart: 1, RowSpan: 2, ConfigJSON: string(swCfg), SortOrder: 2,
		})
		_, _ = s.CreateDashboardWidget(ctx, DashboardWidget{
			DashboardID: dash.ID, Title: "PoE", Kind: "metric_tile",
			ColStart: 7, ColSpan: 3, RowStart: 3, RowSpan: 1, ConfigJSON: string(poeCfg), SortOrder: 3,
		})
		_, _ = s.CreateDashboardWidget(ctx, DashboardWidget{
			DashboardID: dash.ID, Title: "pve-01", Kind: "metric_tile",
			ColStart: 10, ColSpan: 3, RowStart: 3, RowSpan: 1, ConfigJSON: string(cpuCfg), SortOrder: 4,
		})
		_, _ = s.CreateDashboardWidget(ctx, DashboardWidget{
			DashboardID: dash.ID, Title: "Services", Kind: "probe_group",
			ColStart: 7, ColSpan: 6, RowStart: 4, RowSpan: 2, ConfigJSON: string(probeCfg), SortOrder: 5,
		})
		_, _ = s.CreateDashboardWidget(ctx, DashboardWidget{
			DashboardID: dash.ID, Title: "Links", Kind: "quick_links",
			ColStart: 1, ColSpan: 6, RowStart: 5, RowSpan: 1, ConfigJSON: string(linksCfg), SortOrder: 6,
		})
	}

	return nil
}
