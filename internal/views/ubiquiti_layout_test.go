package views

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

func collectFaceplatePortIDs(fp *UniFiFaceplate) []int64 {
	var ids []int64
	collect := func(banks []UniFiPortBank) {
		for _, b := range banks {
			for _, s := range b.Slots {
				if s.Port != nil {
					ids = append(ids, s.Port.ID)
				}
			}
		}
	}
	collect(fp.TopBanks)
	collect(fp.Banks)
	collect(fp.BottomBanks)
	collect(fp.RightBanks)
	return ids
}

func makeDevicePortsFromTemplate(tp []store.TemplatePort) []store.DevicePort {
	out := make([]store.DevicePort, 0, len(tp))
	for i, p := range tp {
		face := p.Face
		if face == "" {
			face = "front"
		}
		out = append(out, store.DevicePort{
			ID:         int64(i + 1),
			DeviceID:   1,
			PortIdx:    p.Idx,
			Name:       p.Name,
			Kind:       p.Kind,
			Face:       face,
			SpeedMbps:  p.SpeedMbps,
			PoECapable: p.PoE,
		})
	}
	return out
}

func TestEveryBuiltinUbiquitiPresetHasExactLosslessLayout(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	storetest.Create(t, path)
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed builtins: %v", err)
	}

	templates, err := st.ListDeviceTemplates(ctx)
	if err != nil {
		t.Fatalf("list templates: %v", err)
	}

	seenPresets := make(map[UniFiPresetID]bool)
	ubiquitiCount := 0
	for _, tmpl := range templates {
		if tmpl.Manufacturer != "Ubiquiti" {
			// Non-Ubiquiti built-ins must never falsely match a Ubiquiti preset.
			if got := MatchUniFiPreset(tmpl.Manufacturer, tmpl.Model, tmpl.FaceStyle); got != UniFiNone {
				t.Errorf("non-Ubiquiti template %s %q falsely matched preset %q", tmpl.Manufacturer, tmpl.Model, got)
			}
			continue
		}
		ubiquitiCount++
		dev := store.Device{
			ID:           1,
			Name:         tmpl.Model,
			Manufacturer: tmpl.Manufacturer,
			Model:        tmpl.Model,
			Category:     tmpl.Category,
			UHeight:      tmpl.UHeight,
			FaceStyle:    tmpl.FaceStyle,
		}
		ports := makeDevicePortsFromTemplate(tmpl.Ports)

		for _, face := range []string{"front", "rear"} {
			fp := BuildUniFiFaceplate(dev, ports, face)
			if fp == nil {
				t.Fatalf("Ubiquiti template %q returned nil faceplate for face=%s", tmpl.Model, face)
			}
			seenPresets[fp.Preset] = true

			expected := PortsForFace(ports, face)
			gotIDs := collectFaceplatePortIDs(fp)
			if len(gotIDs) != len(expected) {
				t.Errorf("template %q (%s): placed %d ports, want %d", tmpl.Model, face, len(gotIDs), len(expected))
			}
			uniq := make(map[int64]bool, len(gotIDs))
			for _, id := range gotIDs {
				if uniq[id] {
					t.Errorf("template %q (%s): duplicate port ID %d", tmpl.Model, face, id)
				}
				uniq[id] = true
			}
			for _, p := range expected {
				if !uniq[p.ID] {
					t.Errorf("template %q (%s): missing port idx=%d (%s)", tmpl.Model, face, p.PortIdx, p.Name)
				}
			}
		}
	}

	if ubiquitiCount != 20 {
		t.Fatalf("expected 20 built-in Ubiquiti templates, got %d", ubiquitiCount)
	}
	if len(seenPresets) != 20 {
		t.Fatalf("expected 20 distinct UniFiPresetIDs covered by builtins, got %d", len(seenPresets))
	}
}

func TestUbiquitiPresetGeometryContracts(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "geom.db")
	storetest.Create(t, path)
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed builtins: %v", err)
	}
	templates, _ := st.ListDeviceTemplates(ctx)
	byModel := make(map[string]store.DeviceTemplate, len(templates))
	for _, tmpl := range templates {
		byModel[tmpl.Model] = tmpl
	}

	fpFor := func(model, face string) *UniFiFaceplate {
		t.Helper()
		tmpl, ok := byModel[model]
		if !ok {
			t.Fatalf("missing template %q", model)
		}
		dev := store.Device{
			ID: 1, Name: tmpl.Model, Manufacturer: tmpl.Manufacturer,
			Model: tmpl.Model, Category: tmpl.Category, UHeight: tmpl.UHeight, FaceStyle: tmpl.FaceStyle,
		}
		return BuildUniFiFaceplate(dev, makeDevicePortsFromTemplate(tmpl.Ports), face)
	}

	// 1. UDM Pro / SE: 1 HDD bay, LCM, 2x4 LAN (1-8), bottom-aligned Port 9, stacked SFP+ 10/11.
	udm := fpFor("UDM Pro / SE", "front")
	if !udm.ShowLCM || udm.HDDBays != 1 || len(udm.Banks) != 3 {
		t.Fatalf("UDM Pro / SE layout mismatch: lcm=%v hdd=%d banks=%d", udm.ShowLCM, udm.HDDBays, len(udm.Banks))
	}
	if udm.Banks[0].Rows != 2 || udm.Banks[0].Cols != 4 || udm.Banks[0].Flow != "col" {
		t.Fatalf("UDM Pro Bank 0 should be 2x4 col-flow, got %+v", udm.Banks[0])
	}
	if !UniFiBankIsBottomAlignedSingle(udm.Banks[1]) || udm.Banks[1].Slots[1].Port.PortIdx != 9 {
		t.Fatalf("UDM Pro Bank 1 should be bottom-aligned Port 9, got %+v", udm.Banks[1])
	}
	if udm.Banks[2].Rows != 2 || udm.Banks[2].Cols != 1 || udm.Banks[2].Slots[0].Port.PortIdx != 10 || udm.Banks[2].Slots[1].Port.PortIdx != 11 {
		t.Fatalf("UDM Pro Bank 2 should be stacked 10/11, got %+v", udm.Banks[2])
	}

	// 2. UDM Pro Max: 2 HDD bays.
	udmMax := fpFor("UDM Pro Max", "front")
	if udmMax.HDDBays != 2 || len(udmMax.Banks) != 3 {
		t.Fatalf("UDM Pro Max should have 2 HDD bays and 3 banks, got hdd=%d banks=%d", udmMax.HDDBays, len(udmMax.Banks))
	}

	// 3. EFG: 3 stacked 2x1 columns (2.5G RJ45, 10G SFP+, 25G SFP28).
	efg := fpFor("EFG (Enterprise Fortress Gateway)", "front")
	if !efg.ShowLCM || len(efg.Banks) != 3 {
		t.Fatalf("EFG should have LCM and 3 stacked columns, got lcm=%v banks=%d", efg.ShowLCM, len(efg.Banks))
	}
	for i, b := range efg.Banks {
		if b.Rows != 2 || b.Cols != 1 || len(b.Slots) != 2 {
			t.Fatalf("EFG bank %d should be 2x1, got %+v", i, b)
		}
	}

	// 4. UCG: Front has mini LCM + 0 front ports + 7 rear count; Rear has 1x4 + 1x3 single row.
	ucgFront := fpFor("UCG Ultra / Max / Fiber", "front")
	if ucgFront.LayoutMode != "ucg_front" || !ucgFront.ShowMiniLCM || ucgFront.OppositeCount != 7 {
		t.Fatalf("UCG front mismatch: %+v", ucgFront)
	}
	ucgRear := fpFor("UCG Ultra / Max / Fiber", "rear")
	if len(ucgRear.Banks) != 2 || len(ucgRear.Banks[0].Slots) != 4 || len(ucgRear.Banks[1].Slots) != 3 {
		t.Fatalf("UCG rear should be 4 + 3 banks, got %+v", ucgRear.Banks)
	}

	// 5. Single-row full-width switches: Pro Max 16, Pro Max 24, Enterprise 24.
	for _, m := range []string{"USW Pro Max 16 PoE", "USW Pro Max 24 PoE", "USW Enterprise 24 PoE"} {
		sw := fpFor(m, "front")
		if sw.LayoutMode != "fullwidth" || !sw.ShowLCM {
			t.Fatalf("%s should be fullwidth with LCM", m)
		}
		for i, b := range sw.Banks {
			if b.Rows != 1 || !b.Fluid {
				t.Fatalf("%s bank %d should be 1-row fluid, got rows=%d fluid=%v", m, i, b.Rows, b.Fluid)
			}
		}
	}

	// 6. USW Pro Max 48 PoE: 2-row fullwidth (3x 2x8 + 2x2 SFP+).
	pm48 := fpFor("USW Pro Max 48 PoE", "front")
	if pm48.LayoutMode != "fullwidth" || !pm48.Dense2Row || len(pm48.Banks) != 4 {
		t.Fatalf("Pro Max 48 mismatch: mode=%s dense=%v banks=%d", pm48.LayoutMode, pm48.Dense2Row, len(pm48.Banks))
	}
	if pm48.Banks[3].Rows != 2 || pm48.Banks[3].Cols != 2 || pm48.Banks[3].Slots[0].Port.PortIdx != 49 {
		t.Fatalf("Pro Max 48 SFP+ bank mismatch: %+v", pm48.Banks[3])
	}

	// 7. USW Pro HD 24 PoE: 1-row 24 RJ45 (3x8) + far-right 2x2 SFP+ (25-28).
	hd24 := fpFor("USW Pro HD 24 PoE", "front")
	if hd24.LayoutMode != "fullwidth_right_sfp" || len(hd24.Banks) != 3 || len(hd24.RightBanks) != 1 {
		t.Fatalf("Pro HD 24 mismatch: mode=%s banks=%d right=%d", hd24.LayoutMode, len(hd24.Banks), len(hd24.RightBanks))
	}
	if hd24.RightBanks[0].Rows != 2 || hd24.RightBanks[0].Cols != 2 || len(hd24.RightBanks[0].Slots) != 4 {
		t.Fatalf("Pro HD 24 right SFP+ should be 2x2, got %+v", hd24.RightBanks[0])
	}

	// 8. USW Aggregation (8-Port SFP+): 2x4 col-flow on front right.
	agg := fpFor("USW Aggregation (8-Port SFP+)", "front")
	if !agg.ShowLCM || len(agg.Banks) != 1 || agg.Banks[0].Rows != 2 || agg.Banks[0].Cols != 4 {
		t.Fatalf("USW Aggregation should be 2x4 with LCM, got %+v", agg)
	}

	// 9. USW Pro Aggregation: 2x14 SFP+ + 2x2 SFP28.
	proAgg := fpFor("USW Pro Aggregation", "front")
	if !proAgg.ShowLCM || len(proAgg.Banks) != 2 || proAgg.Banks[0].Cols != 14 || proAgg.Banks[1].Cols != 2 {
		t.Fatalf("USW Pro Aggregation should be 2x14 + 2x2, got %+v", proAgg.Banks)
	}

	// 10. USW Pro 24: two 2x6 RJ45 cages + stacked 2x1 SFP+ (25/26).
	pro24 := fpFor("USW Pro 24", "front")
	if len(pro24.Banks) != 3 || pro24.Banks[0].Cols != 6 || pro24.Banks[1].Cols != 6 || pro24.Banks[2].Rows != 2 || pro24.Banks[2].Cols != 1 {
		t.Fatalf("USW Pro 24 should be 2x6 + 2x6 + 2x1, got %+v", pro24.Banks)
	}

	// 11. USW Lite 8 PoE & Lite 16 PoE & Flex 2.5G 8 PoE: white chassis, NO LCM!
	lite8 := fpFor("USW Lite 8 PoE", "front")
	if lite8.ShowLCM || !lite8.ShowLED || lite8.FaceClass != "face-unifi_white" || len(lite8.Banks) != 2 || lite8.Banks[0].Rows != 1 {
		t.Fatalf("USW Lite 8 mismatch: %+v", lite8)
	}
	lite16 := fpFor("USW Lite 16 PoE", "front")
	if lite16.ShowLCM || !lite16.ShowLED || len(lite16.Banks) != 2 || lite16.Banks[0].Rows != 2 || lite16.Banks[0].Cols != 4 {
		t.Fatalf("USW Lite 16 mismatch: %+v", lite16)
	}
	flex8 := fpFor("USW Flex 2.5G 8 PoE", "front")
	if flex8.ShowLCM || len(flex8.Banks) != 2 || len(flex8.Banks[0].Slots) != 8 || len(flex8.Banks[1].Slots) != 2 {
		t.Fatalf("USW Flex 2.5G 8 mismatch: %+v", flex8)
	}

	// 12. USP PDU Pro: 2U silver, front (USB-C 2x2 + 12 NEMA top; 4 spread NEMA + bottom-aligned 21 + stacked 22/23), rear (Port 24 ISP).
	pduFront := fpFor("USP PDU Pro", "front")
	if pduFront.LayoutMode != "pdu_2u_front" || pduFront.FaceClass != "face-unifi_silver" || !pduFront.ShowLCM || !pduFront.ShowBreaker {
		t.Fatalf("USP PDU Pro front header mismatch: %+v", pduFront)
	}
	if len(pduFront.TopBanks) != 2 || len(pduFront.TopBanks[0].Slots) != 4 || len(pduFront.TopBanks[1].Slots) != 12 {
		t.Fatalf("USP PDU Pro top banks should be 4 USB-C + 12 NEMA, got %+v", pduFront.TopBanks)
	}
	if len(pduFront.BottomBanks) != 3 || !pduFront.BottomBanks[0].Spread || !UniFiBankIsBottomAlignedSingle(pduFront.BottomBanks[1]) {
		t.Fatalf("USP PDU Pro bottom banks mismatch: %+v", pduFront.BottomBanks)
	}
	pduRear := fpFor("USP PDU Pro", "rear")
	if pduRear.LayoutMode != "pdu_2u_rear" || !pduRear.ShowPowerCord || len(pduRear.Banks) != 1 || pduRear.Banks[0].Slots[0].Port.PortIdx != 24 {
		t.Fatalf("USP PDU Pro rear mismatch: %+v", pduRear)
	}

	// 13. USP RPS: Front has LCM + 1 RJ45 Mgmt + 6 rear hint; Rear has 2x3 DC + 3 fans + AC inlet.
	rpsFront := fpFor("USP RPS (Redundant Power)", "front")
	if !rpsFront.ShowLCM || len(rpsFront.Banks) != 1 || rpsFront.OppositeCount != 6 {
		t.Fatalf("USP RPS front mismatch: %+v", rpsFront)
	}
	rpsRear := fpFor("USP RPS (Redundant Power)", "rear")
	if rpsRear.LayoutMode != "rps_rear" || rpsRear.RearFans != 3 || !rpsRear.ShowACInlet || len(rpsRear.Banks) != 1 || rpsRear.Banks[0].Rows != 2 || rpsRear.Banks[0].Cols != 3 {
		t.Fatalf("USP RPS rear mismatch: %+v", rpsRear)
	}
	if got := UniFiPortDisplayText(*rpsRear.Banks[0].Slots[0].Port, "rps_dc"); got != "DC1" {
		t.Fatalf("expected DC1 label for first RPS DC slot, got %q", got)
	}

	// 14. APs & Plug: white chassis, AP ring vs status LED, no LCM.
	u7 := fpFor("U7 Pro / U7 Pro Max (AP)", "front")
	if u7.ShowLCM || !u7.ShowAPRing || u7.FaceClass != "face-unifi_white" {
		t.Fatalf("U7 AP mismatch: %+v", u7)
	}
	plug := fpFor("USP Plug (Smart Power Plug)", "front")
	if plug.ShowLCM || !plug.ShowLED || plug.Banks[0].Slots[0].Style != "nema" {
		t.Fatalf("USP Plug mismatch: %+v", plug)
	}
}

func TestUbiquitiLiveAliasesLegacyAndOverflow(t *testing.T) {
	// Real UniFi Controller model strings & short codes.
	cases := []struct {
		mfr, model, face string
		want             UniFiPresetID
	}{
		{"Ubiquiti", "UDM Pro", "unifi_silver", UniFiUDMPro},
		{"Ubiquiti", "UDM SE", "unifi_silver", UniFiUDMPro},
		{"Ubiquiti", "UDMPRO", "unifi_silver", UniFiUDMPro},
		{"Ubiquiti", "UDM-Pro-Max", "unifi_silver", UniFiUDMProMax},
		{"Ubiquiti", "USW Lite 8 PoE", "unifi_silver", UniFiUSWLite8},
		{"Ubiquiti", "USW-Lite-16-PoE", "unifi_silver", UniFiUSWLite16},
		{"Ubiquiti", "USWPM24", "unifi_silver", UniFiUSWProMax24},
		{"Ubiquiti", "USWPM48", "unifi_silver", UniFiUSWProMax48},
		{"Ubiquiti", "USW-Pro-HD-24-PoE", "unifi_silver", UniFiUSWProHD24},
		{"Ubiquiti", "USW-Enterprise-24-PoE", "unifi_silver", UniFiUSWEnterprise24},
		{"Ubiquiti", "USW-Aggregation", "unifi_silver", UniFiUSWAggregation},
		{"Ubiquiti", "USW-Pro-Aggregation", "unifi_silver", UniFiUSWProAgg},
		{"Ubiquiti", "USW-Pro-24-PoE", "unifi_silver", UniFiUSWPro24},
		{"Ubiquiti", "EFG", "unifi_silver", UniFiEFG},
		{"Ubiquiti", "UCG-Fiber", "unifi_silver", UniFiUCG},
		{"Ubiquiti", "U7-Pro-Max", "unifi_silver", UniFiAPU7},
		{"Ubiquiti", "U6-Enterprise", "unifi_silver", UniFiAPU6},
		{"Ubiquiti", "USP-PDU-Pro", "pdu", UniFiUSPPDUPro},
		{"Ubiquiti", "USP-RPS", "unifi_silver", UniFiUSPRPS},
		{"Dell", "PowerEdge R640 (1U)", "server_dark", UniFiNone},
		{"MikroTik", "CRS309-1G-8S+IN", "server_dark", UniFiNone},
	}
	for _, tc := range cases {
		if got := MatchUniFiPreset(tc.mfr, tc.model, tc.face); got != tc.want {
			t.Errorf("MatchUniFiPreset(%q, %q, %q) = %q, want %q", tc.mfr, tc.model, tc.face, got, tc.want)
		}
	}

	// Legacy 16-port USP PDU Pro mounted before v0.10.0 still renders 12 top + 4 bottom wide outlets!
	legacyPDU := store.Device{ID: 5, Name: "old-pdu", Manufacturer: "Ubiquiti", Model: "USP PDU Pro", FaceStyle: "pdu", UHeight: 2}
	var legacyPDUPorts []store.DevicePort
	for i := 1; i <= 16; i++ {
		legacyPDUPorts = append(legacyPDUPorts, store.DevicePort{ID: int64(i), PortIdx: i, Kind: "power", Face: "front"})
	}
	lfp := BuildUniFiFaceplate(legacyPDU, legacyPDUPorts, "front")
	if lfp == nil || !lfp.ShowDecoUSBC || len(lfp.TopBanks) != 1 || len(lfp.TopBanks[0].Slots) != 12 || len(lfp.BottomBanks) != 1 || len(lfp.BottomBanks[0].Slots) != 4 {
		t.Fatalf("legacy 16-port USP PDU Pro fallback mismatch: %+v", lfp)
	}

	// Custom extra port (Port 12) on a UDM Pro must never be dropped.
	udm := store.Device{ID: 6, Name: "gw", Manufacturer: "Ubiquiti", Model: "UDM Pro", FaceStyle: "unifi_silver"}
	udmPorts := make([]store.DevicePort, 0, 12)
	for i := 1; i <= 12; i++ {
		udmPorts = append(udmPorts, store.DevicePort{ID: int64(100 + i), PortIdx: i, Kind: "rj45", Face: "front"})
	}
	ufp := BuildUniFiFaceplate(udm, udmPorts, "front")
	if got := len(collectFaceplatePortIDs(ufp)); got != 12 {
		t.Fatalf("expected all 12 ports including overflow Port 12 to be placed, got %d", got)
	}
}
