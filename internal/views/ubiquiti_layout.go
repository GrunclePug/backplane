package views

import (
	"fmt"
	"sort"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
)

// UniFiPresetID identifies a specific Ubiquiti hardware faceplate specification.
type UniFiPresetID string

const (
	UniFiNone            UniFiPresetID = ""
	UniFiUDMPro          UniFiPresetID = "udm_pro"
	UniFiUDMProMax       UniFiPresetID = "udm_pro_max"
	UniFiUCG             UniFiPresetID = "ucg"
	UniFiEFG             UniFiPresetID = "efg"
	UniFiUSWProMax16     UniFiPresetID = "usw_pro_max_16"
	UniFiUSWProMax24     UniFiPresetID = "usw_pro_max_24"
	UniFiUSWProMax48     UniFiPresetID = "usw_pro_max_48"
	UniFiUSWProHD24      UniFiPresetID = "usw_pro_hd_24"
	UniFiUSWEnterprise24 UniFiPresetID = "usw_enterprise_24"
	UniFiUSWLite16       UniFiPresetID = "usw_lite_16"
	UniFiUSWLite8        UniFiPresetID = "usw_lite_8"
	UniFiUSWFlex25G8     UniFiPresetID = "usw_flex_25g_8"
	UniFiUSWAggregation  UniFiPresetID = "usw_aggregation"
	UniFiUSWProAgg       UniFiPresetID = "usw_pro_aggregation"
	UniFiUSWPro24        UniFiPresetID = "usw_pro_24"
	UniFiAPU7            UniFiPresetID = "ap_u7"
	UniFiAPU6            UniFiPresetID = "ap_u6"
	UniFiUSPPDUPro       UniFiPresetID = "usp_pdu_pro"
	UniFiUSPPlug         UniFiPresetID = "usp_plug"
	UniFiUSPRPS          UniFiPresetID = "usp_rps"
)

// UniFiPortSlot represents one cell inside a physical UniFi port bank.
// Port == nil renders an empty physical spacer so asymmetric hardware (such as
// UDM Pro Port 9 or USP PDU Pro Port 21) aligns to the exact row and column.
type UniFiPortSlot struct {
	Port  *store.DevicePort
	Style string // "", "usbc", "nema", "rps_dc"
}

// UniFiPortBank represents one physical metal/recessed port cage group.
type UniFiPortBank struct {
	Label   string
	Rows    int             // 1 or 2
	Cols    int             // number of columns (>0)
	Flow    string          // "row" (L-to-R) or "col" (top-to-bottom per column: odd top, even bottom)
	Fluid   bool            // scale bank proportionally across full faceplate width
	Weight  float64         // flex-grow weight when Fluid is true
	Spread  bool            // evenly distribute wide-spaced outlets (USP PDU Pro bottom 4 AC outlets)
	Compact bool            // dense jack sizing (48-port switches, 32-port Pro Aggregation, 2x2 SFP+)
	Slots   []UniFiPortSlot // ordered by Flow
}

// UniFiFaceplate describes the physical hardware faceplate for one elevation face
// of a recognized Ubiquiti device.
type UniFiFaceplate struct {
	Preset        UniFiPresetID
	LayoutMode    string // standard, fullwidth, fullwidth_right_sfp, ucg_front, pdu_2u_front, pdu_2u_rear, rps_rear
	FaceClass     string // face-unifi_silver or face-unifi_white
	ShowLCM       bool   // 1.3" square recessed touchscreen OLED
	ShowMiniLCM   bool   // 0.96" pill-shaped color status display (UCG Ultra/Max/Fiber front)
	ShowAPRing    bool   // iconic glowing blue UniFi AP status ring
	ShowLED       bool   // small blue/live status LED dot (compact white desktop gear)
	HDDBays       int    // 3.5" brushed-silver drive sled bays (1 for UDM Pro/SE, 2 for UDM Pro Max)
	RearFans      int    // circular fan grilles (3 on USP-RPS rear)
	ShowACInlet   bool   // IEC C14 AC inlet indicator (USP-RPS rear)
	ShowPowerCord bool   // fixed AC cord grommet (USP-PDU-Pro rear)
	ShowBreaker   bool   // top-right circuit breaker indicator (USP-PDU-Pro front)
	ShowDecoUSBC  bool   // decorative 2x2 USB-C cutout for legacy 16-port USP PDU Pro records
	Dense2Row     bool   // ultra-compact vertical fit for 48-port 2-row fullwidth switches
	OppositeCount int    // count of ports on the opposite face (hint badge when current face has 0 ports)
	OppositeLabel string // "rear" or "front"
	Banks         []UniFiPortBank
	RightBanks    []UniFiPortBank // full-height right-side stacked cages (USW Pro HD 24 PoE 2x2 SFP+)
	TopBanks      []UniFiPortBank // USP PDU Pro top half
	BottomBanks   []UniFiPortBank // USP PDU Pro bottom half
}

func normalizeModelKey(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	return strings.NewReplacer("-", "", " ", "", "_", "", ".", "", "/", "", "(", "", ")", "").Replace(s)
}

// MatchUniFiPreset identifies which built-in Ubiquiti hardware faceplate layout applies
// to a device, matching both catalog preset names and real UniFi Controller model codes.
func MatchUniFiPreset(manufacturer, model, faceStyle string) UniFiPresetID {
	m := normalizeModelKey(model)
	if m == "" {
		return UniFiNone
	}
	mfr := strings.ToUpper(strings.TrimSpace(manufacturer))
	isUbiquitiMfr := strings.Contains(mfr, "UBIQUITI") || strings.Contains(mfr, "UNIFI") || strings.Contains(mfr, "UBNT")
	hasUniFiModelHint := strings.HasPrefix(m, "UDM") ||
		strings.HasPrefix(m, "UCG") ||
		strings.HasPrefix(m, "EFG") ||
		strings.HasPrefix(m, "USW") ||
		strings.HasPrefix(m, "USP") ||
		strings.HasPrefix(m, "U7") ||
		strings.HasPrefix(m, "U6") ||
		strings.Contains(m, "UNIFI") ||
		strings.Contains(m, "DREAMMACHINE") ||
		strings.Contains(m, "CLOUDGATEWAY") ||
		strings.Contains(m, "ENTERPRISEFORTRESS") ||
		strings.Contains(m, "SMARTPOWER")

	if !isUbiquitiMfr && faceStyle != "unifi_silver" && !hasUniFiModelHint {
		return UniFiNone
	}

	// Specific/longer matches always checked before shorter prefixes.
	switch {
	case strings.Contains(m, "UDMPROMAX") || strings.Contains(m, "DREAMMACHINEPROMAX"):
		return UniFiUDMProMax
	case strings.Contains(m, "UDMPRO") || strings.Contains(m, "UDMSE") || strings.Contains(m, "DREAMMACHINEPRO") || strings.Contains(m, "DREAMMACHINESE"):
		return UniFiUDMPro
	case strings.Contains(m, "UCG") || strings.Contains(m, "CLOUDGATEWAY"):
		return UniFiUCG
	case strings.HasPrefix(m, "EFG") || strings.Contains(m, "ENTERPRISEFORTRESS"):
		return UniFiEFG
	case strings.Contains(m, "USWPROMAX48") || strings.Contains(m, "USWPM48") || strings.Contains(m, "PROMAX48"):
		return UniFiUSWProMax48
	case strings.Contains(m, "USWPROMAX24") || strings.Contains(m, "USWPM24") || strings.Contains(m, "PROMAX24"):
		return UniFiUSWProMax24
	case strings.Contains(m, "USWPROMAX16") || strings.Contains(m, "USWPM16") || strings.Contains(m, "PROMAX16"):
		return UniFiUSWProMax16
	case strings.Contains(m, "USWPROHD24") || strings.Contains(m, "PROHD24"):
		return UniFiUSWProHD24
	case strings.Contains(m, "USWENTERPRISE24") || strings.Contains(m, "USWENT24") || strings.Contains(m, "ENTERPRISE24"):
		return UniFiUSWEnterprise24
	case strings.Contains(m, "USWLITE16") || strings.Contains(m, "LITE16"):
		return UniFiUSWLite16
	case strings.Contains(m, "USWLITE8") || strings.Contains(m, "LITE8"):
		return UniFiUSWLite8
	case strings.Contains(m, "USWFLEX25G8") || strings.Contains(m, "FLEX25G8"):
		return UniFiUSWFlex25G8
	case strings.Contains(m, "USWPROAGG") || strings.Contains(m, "USWAGGPRO") || strings.Contains(m, "USWAGGREGATIONPRO") || strings.Contains(m, "PROAGGREGATION"):
		return UniFiUSWProAgg
	case strings.Contains(m, "USWAGG") || strings.Contains(m, "AGGREGATION"):
		return UniFiUSWAggregation
	case strings.Contains(m, "USWPRO24") || strings.Contains(m, "USW24PRO") || strings.Contains(m, "SWITCH24PRO"):
		return UniFiUSWPro24
	case strings.Contains(m, "USPPDU") || strings.Contains(m, "PDUPRO"):
		return UniFiUSPPDUPro
	case strings.Contains(m, "USPPLUG") || strings.Contains(m, "SMARTPOWERPLUG"):
		return UniFiUSPPlug
	case strings.Contains(m, "USPRPS") || strings.Contains(m, "SMARTPOWERRPS") || strings.Contains(m, "REDUNDANTPOWER"):
		return UniFiUSPRPS
	case strings.HasPrefix(m, "U7") || strings.Contains(m, "U7PRO"):
		return UniFiAPU7
	case strings.HasPrefix(m, "U6") || strings.Contains(m, "U6PRO") || strings.Contains(m, "U6ENT"):
		return UniFiAPU6
	default:
		return UniFiNone
	}
}

// BuildUniFiFaceplate constructs the authentic physical faceplate layout for a Ubiquiti
// device on the requested elevation face ("front" or "rear"). Returns nil for non-Ubiquiti
// or unrecognized devices so the generic hardware renderer handles them.
func BuildUniFiFaceplate(dev store.Device, allPorts []store.DevicePort, face string) *UniFiFaceplate {
	preset := MatchUniFiPreset(dev.Manufacturer, dev.Model, dev.FaceStyle)
	if preset == UniFiNone {
		return nil
	}
	if face != "rear" {
		face = "front"
	}
	opposite := "rear"
	if face == "rear" {
		opposite = "front"
	}

	facePorts := PortsForFace(allPorts, face)
	oppPorts := PortsForFace(allPorts, opposite)

	// Index ports on this face by PortIdx so slots always map to their exact silkscreen spot.
	byIdx := make(map[int]*store.DevicePort, len(facePorts))
	for i := range facePorts {
		p := facePorts[i]
		byIdx[p.PortIdx] = &p
	}
	used := make(map[int64]bool, len(facePorts))

	take := func(idx int) *store.DevicePort {
		p, ok := byIdx[idx]
		if !ok || p == nil {
			return nil
		}
		used[p.ID] = true
		return p
	}
	takeRange := func(start, end int, style string) []UniFiPortSlot {
		slots := make([]UniFiPortSlot, 0, end-start+1)
		for idx := start; idx <= end; idx++ {
			if p := take(idx); p != nil {
				slots = append(slots, UniFiPortSlot{Port: p, Style: style})
			}
		}
		return slots
	}
	hasAnyPort := func(slots []UniFiPortSlot) bool {
		for _, s := range slots {
			if s.Port != nil {
				return true
			}
		}
		return false
	}
	addBank := func(dst *[]UniFiPortBank, bank UniFiPortBank) {
		if !hasAnyPort(bank.Slots) {
			return
		}
		if bank.Rows <= 0 {
			bank.Rows = 1
		}
		if bank.Flow == "" {
			bank.Flow = "row"
		}
		if bank.Cols <= 0 {
			if bank.Rows == 2 {
				bank.Cols = (len(bank.Slots) + 1) / 2
			} else {
				bank.Cols = len(bank.Slots)
			}
		}
		if bank.Cols <= 0 {
			bank.Cols = 1
		}
		*dst = append(*dst, bank)
	}
	appendOverflow := func(dst *[]UniFiPortBank) {
		var extra []*store.DevicePort
		for i := range facePorts {
			p := facePorts[i]
			if !used[p.ID] {
				cp := p
				extra = append(extra, &cp)
			}
		}
		if len(extra) == 0 {
			return
		}
		sort.Slice(extra, func(i, j int) bool { return extra[i].PortIdx < extra[j].PortIdx })
		slots := make([]UniFiPortSlot, len(extra))
		for i, p := range extra {
			slots[i] = UniFiPortSlot{Port: p}
		}
		rows := 1
		flow := "row"
		if len(slots) >= 12 {
			rows = 2
			flow = "col"
		}
		addBank(dst, UniFiPortBank{
			Rows:  rows,
			Flow:  flow,
			Slots: slots,
		})
	}

	fp := &UniFiFaceplate{
		Preset:        preset,
		LayoutMode:    "standard",
		FaceClass:     "face-unifi_silver",
		OppositeCount: len(oppPorts),
		OppositeLabel: opposite,
	}

	switch preset {
	case UniFiUDMPro, UniFiUDMProMax:
		if face == "front" {
			fp.ShowLCM = true
			if preset == UniFiUDMProMax {
				fp.HDDBays = 2
			} else {
				fp.HDDBays = 1
			}
			// Ports 1-8 in 2 rows x 4 cols (odd top: 1,3,5,7; even bottom: 2,4,6,8).
			addBank(&fp.Banks, UniFiPortBank{
				Label: "1G",
				Rows:  2,
				Cols:  4,
				Flow:  "col",
				Slots: takeRange(1, 8, ""),
			})
			// Port 9 sits in the BOTTOM row to the right of ports 1-8 (empty space above).
			if p9 := take(9); p9 != nil {
				lbl := "WAN"
				if preset == UniFiUDMProMax || p9.SpeedMbps >= 2500 {
					lbl = "2.5G"
				}
				addBank(&fp.Banks, UniFiPortBank{
					Label: lbl,
					Rows:  2,
					Cols:  1,
					Flow:  "col",
					Slots: []UniFiPortSlot{{Port: nil}, {Port: p9}},
				})
			}
			// Ports 10 (top SFP+ WAN) & 11 (bottom SFP+ LAN) stacked vertically.
			p10, p11 := take(10), take(11)
			if p10 != nil || p11 != nil {
				addBank(&fp.Banks, UniFiPortBank{
					Label: "10G",
					Rows:  2,
					Cols:  1,
					Flow:  "col",
					Slots: []UniFiPortSlot{{Port: p10}, {Port: p11}},
				})
			}
		}
		appendOverflow(&fp.Banks)

	case UniFiUCG:
		fp.FaceClass = "face-unifi_white"
		if face == "front" && len(facePorts) == 0 {
			// Authentic desktop UCG front: clean white bezel + centered 0.96" pill LCM.
			fp.LayoutMode = "ucg_front"
			fp.ShowMiniLCM = true
			return fp
		}
		if face == "front" {
			fp.ShowMiniLCM = true
		} else {
			fp.ShowLED = true
		}
		// Rear (or front-mounted kit) linear row: [1..4] LAN/2.5G | [5..7] WAN / 10G SFP+.
		lanSlots := takeRange(1, 4, "")
		lanLabel := "LAN"
		for _, s := range lanSlots {
			if s.Port != nil && s.Port.SpeedMbps >= 2500 {
				lanLabel = "2.5G"
				break
			}
		}
		addBank(&fp.Banks, UniFiPortBank{
			Label: lanLabel,
			Rows:  1,
			Flow:  "row",
			Slots: lanSlots,
		})
		wanSlots := takeRange(5, 7, "")
		wanLabel := "WAN"
		if len(wanSlots) > 1 {
			wanLabel = "10G"
		}
		addBank(&fp.Banks, UniFiPortBank{
			Label: wanLabel,
			Rows:  1,
			Flow:  "row",
			Slots: wanSlots,
		})
		appendOverflow(&fp.Banks)

	case UniFiEFG:
		if face == "front" {
			fp.ShowLCM = true
			// Three stacked 2-row columns: [1/2] 2.5G RJ45, [3/4] 10G SFP+, [5/6] 25G SFP28.
			addBank(&fp.Banks, UniFiPortBank{
				Label: "2.5G",
				Rows:  2,
				Cols:  1,
				Flow:  "col",
				Slots: takeRange(1, 2, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label: "10G",
				Rows:  2,
				Cols:  1,
				Flow:  "col",
				Slots: takeRange(3, 4, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label: "25G",
				Rows:  2,
				Cols:  1,
				Flow:  "col",
				Slots: takeRange(5, 6, ""),
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiUSWProMax16:
		if face == "front" {
			fp.LayoutMode = "fullwidth"
			fp.ShowLCM = true
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "1G",
				Rows:   1,
				Cols:   8,
				Flow:   "row",
				Fluid:  true,
				Weight: 8,
				Slots:  takeRange(1, 8, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "1G · 2.5G",
				Rows:   1,
				Cols:   8,
				Flow:   "row",
				Fluid:  true,
				Weight: 8,
				Slots:  takeRange(9, 16, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "10G",
				Rows:   1,
				Cols:   2,
				Flow:   "row",
				Fluid:  true,
				Weight: 2.5,
				Slots:  takeRange(17, 18, ""),
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiUSWProMax24:
		if face == "front" {
			fp.LayoutMode = "fullwidth"
			fp.ShowLCM = true
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "1G PoE+",
				Rows:   1,
				Cols:   8,
				Flow:   "row",
				Fluid:  true,
				Weight: 8,
				Slots:  takeRange(1, 8, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "1G PoE++",
				Rows:   1,
				Cols:   8,
				Flow:   "row",
				Fluid:  true,
				Weight: 8,
				Slots:  takeRange(9, 16, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "2.5G PoE++",
				Rows:   1,
				Cols:   8,
				Flow:   "row",
				Fluid:  true,
				Weight: 8,
				Slots:  takeRange(17, 24, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "10G",
				Rows:   1,
				Cols:   2,
				Flow:   "row",
				Fluid:  true,
				Weight: 2.5,
				Slots:  takeRange(25, 26, ""),
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiUSWProMax48:
		if face == "front" {
			fp.LayoutMode = "fullwidth"
			fp.ShowLCM = true
			fp.Dense2Row = true
			addBank(&fp.Banks, UniFiPortBank{
				Label:   "1G",
				Rows:    2,
				Cols:    8,
				Flow:    "col",
				Fluid:   true,
				Weight:  8,
				Compact: true,
				Slots:   takeRange(1, 16, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:   "1G",
				Rows:    2,
				Cols:    8,
				Flow:    "col",
				Fluid:   true,
				Weight:  8,
				Compact: true,
				Slots:   takeRange(17, 32, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:   "2.5G",
				Rows:    2,
				Cols:    8,
				Flow:    "col",
				Fluid:   true,
				Weight:  8,
				Compact: true,
				Slots:   takeRange(33, 48, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:   "10G",
				Rows:    2,
				Cols:    2,
				Flow:    "col",
				Fluid:   true,
				Weight:  2.4,
				Compact: true,
				Slots:   takeRange(49, 52, ""),
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiUSWProHD24:
		if face == "front" {
			fp.LayoutMode = "fullwidth_right_sfp"
			fp.ShowLCM = true
			// Single horizontal row of 24 RJ45 (3x8 cages: 1-22 2.5G, 23-24 10G).
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "2.5G",
				Rows:   1,
				Cols:   8,
				Flow:   "row",
				Fluid:  true,
				Weight: 8,
				Slots:  takeRange(1, 8, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "2.5G",
				Rows:   1,
				Cols:   8,
				Flow:   "row",
				Fluid:  true,
				Weight: 8,
				Slots:  takeRange(9, 16, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "2.5G · 10G",
				Rows:   1,
				Cols:   8,
				Flow:   "row",
				Fluid:  true,
				Weight: 8,
				Slots:  takeRange(17, 24, ""),
			})
			// Far-right 2x2 stacked 10G SFP+ cage (25,27 top; 26,28 bottom).
			addBank(&fp.RightBanks, UniFiPortBank{
				Label:   "10G",
				Rows:    2,
				Cols:    2,
				Flow:    "col",
				Compact: true,
				Slots:   takeRange(25, 28, ""),
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiUSWEnterprise24:
		if face == "front" {
			fp.LayoutMode = "fullwidth"
			fp.ShowLCM = true
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "1G",
				Rows:   1,
				Cols:   8,
				Flow:   "row",
				Fluid:  true,
				Weight: 8,
				Slots:  takeRange(1, 8, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "1G · 2.5G",
				Rows:   1,
				Cols:   8,
				Flow:   "row",
				Fluid:  true,
				Weight: 8,
				Slots:  takeRange(9, 16, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "2.5G",
				Rows:   1,
				Cols:   8,
				Flow:   "row",
				Fluid:  true,
				Weight: 8,
				Slots:  takeRange(17, 24, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:  "10G",
				Rows:   1,
				Cols:   2,
				Flow:   "row",
				Fluid:  true,
				Weight: 2.5,
				Slots:  takeRange(25, 26, ""),
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiUSWLite16:
		fp.FaceClass = "face-unifi_white"
		if face == "front" {
			fp.ShowLED = true
			// Two 2x4 cages: 1-8 PoE+ (odd top / even bottom), 9-16 GbE.
			addBank(&fp.Banks, UniFiPortBank{
				Label: "PoE+",
				Rows:  2,
				Cols:  4,
				Flow:  "col",
				Slots: takeRange(1, 8, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label: "GbE",
				Rows:  2,
				Cols:  4,
				Flow:  "col",
				Slots: takeRange(9, 16, ""),
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiUSWLite8:
		fp.FaceClass = "face-unifi_white"
		if face == "front" {
			fp.ShowLED = true
			// Single horizontal row of 8 RJ45 split into two 4-port cages: 1-4 PoE+, 5-8 GbE.
			addBank(&fp.Banks, UniFiPortBank{
				Label: "PoE+",
				Rows:  1,
				Cols:  4,
				Flow:  "row",
				Slots: takeRange(1, 4, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label: "GbE",
				Rows:  1,
				Cols:  4,
				Flow:  "row",
				Slots: takeRange(5, 8, ""),
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiUSWFlex25G8:
		fp.FaceClass = "face-unifi_white"
		if face == "front" {
			fp.ShowLED = true
			addBank(&fp.Banks, UniFiPortBank{
				Label: "2.5G PoE++",
				Rows:  1,
				Cols:  8,
				Flow:  "row",
				Slots: takeRange(1, 8, ""),
			})
			comboSlots := takeRange(9, 10, "")
			addBank(&fp.Banks, UniFiPortBank{
				Label: "10G COMBO",
				Rows:  1,
				Flow:  "row",
				Slots: comboSlots,
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiUSWAggregation:
		if face == "front" {
			fp.ShowLCM = true
			// 8x 10G SFP+ in 2 rows x 4 cols (1,3,5,7 top; 2,4,6,8 bottom) on the right.
			addBank(&fp.Banks, UniFiPortBank{
				Label: "10G SFP+",
				Rows:  2,
				Cols:  4,
				Flow:  "col",
				Slots: takeRange(1, 8, ""),
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiUSWProAgg:
		if face == "front" {
			fp.ShowLCM = true
			// 28x 10G SFP+ (2x14 col-flow) + 4x 25G SFP28 (2x2 col-flow).
			addBank(&fp.Banks, UniFiPortBank{
				Label:   "10G SFP+",
				Rows:    2,
				Cols:    14,
				Flow:    "col",
				Compact: true,
				Slots:   takeRange(1, 28, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label:   "25G SFP28",
				Rows:    2,
				Cols:    2,
				Flow:    "col",
				Compact: true,
				Slots:   takeRange(29, 32, ""),
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiUSWPro24:
		if face == "front" {
			fp.ShowLCM = true
			// Two 2x6 RJ45 cages (1-12, 13-24) + vertically stacked 10G SFP+ pair (25 top, 26 bottom).
			addBank(&fp.Banks, UniFiPortBank{
				Label: "1G",
				Rows:  2,
				Cols:  6,
				Flow:  "col",
				Slots: takeRange(1, 12, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label: "1G",
				Rows:  2,
				Cols:  6,
				Flow:  "col",
				Slots: takeRange(13, 24, ""),
			})
			addBank(&fp.Banks, UniFiPortBank{
				Label: "10G",
				Rows:  2,
				Cols:  1,
				Flow:  "col",
				Slots: takeRange(25, 26, ""),
			})
		}
		appendOverflow(&fp.Banks)

	case UniFiAPU7:
		fp.FaceClass = "face-unifi_white"
		fp.ShowAPRing = true
		addBank(&fp.Banks, UniFiPortBank{
			Label: "2.5G PoE",
			Rows:  1,
			Cols:  1,
			Flow:  "row",
			Slots: takeRange(1, 1, ""),
		})
		appendOverflow(&fp.Banks)

	case UniFiAPU6:
		fp.FaceClass = "face-unifi_white"
		fp.ShowAPRing = true
		addBank(&fp.Banks, UniFiPortBank{
			Label: "PoE In",
			Rows:  1,
			Cols:  1,
			Flow:  "row",
			Slots: takeRange(1, 1, ""),
		})
		appendOverflow(&fp.Banks)

	case UniFiUSPPDUPro:
		fp.FaceClass = "face-unifi_silver"
		if face == "front" {
			fp.LayoutMode = "pdu_2u_front"
			fp.ShowLCM = true
			fp.ShowBreaker = true
			// Detect accurate 24-port spec (ports 17-23 present) vs legacy 16-port mounted device.
			_, hasP17 := byIdx[17]
			_, hasP21 := byIdx[21]
			if hasP17 || hasP21 {
				// Top half: 2x2 USB-C (1,3 top / 2,4 bottom) + 12 tightly-packed AC outlets (5-16).
				addBank(&fp.TopBanks, UniFiPortBank{
					Label: "USB-C",
					Rows:  2,
					Cols:  2,
					Flow:  "col",
					Slots: takeRange(1, 4, "usbc"),
				})
				addBank(&fp.TopBanks, UniFiPortBank{
					Rows:   1,
					Cols:   12,
					Flow:   "row",
					Fluid:  true,
					Weight: 12,
					Slots:  takeRange(5, 16, "nema"),
				})
				// Bottom half: 4 wide-spaced AC outlets (17-20) + 3 RJ45 (21 bottom-left, 22 top-right, 23 bottom-right).
				addBank(&fp.BottomBanks, UniFiPortBank{
					Rows:   1,
					Cols:   4,
					Flow:   "row",
					Spread: true,
					Slots:  takeRange(17, 20, "nema"),
				})
				if p21 := take(21); p21 != nil {
					addBank(&fp.BottomBanks, UniFiPortBank{
						Rows:  2,
						Cols:  1,
						Flow:  "col",
						Slots: []UniFiPortSlot{{Port: nil}, {Port: p21}},
					})
				}
				p22, p23 := take(22), take(23)
				if p22 != nil || p23 != nil {
					addBank(&fp.BottomBanks, UniFiPortBank{
						Rows:  2,
						Cols:  1,
						Flow:  "col",
						Slots: []UniFiPortSlot{{Port: p22}, {Port: p23}},
					})
				}
				appendOverflow(&fp.BottomBanks)
			} else {
				// Legacy 16-port USP PDU Pro mounted before v0.10.0: 1-12 top row, 13-16 bottom wide row.
				fp.ShowDecoUSBC = true
				addBank(&fp.TopBanks, UniFiPortBank{
					Rows:   1,
					Cols:   12,
					Flow:   "row",
					Fluid:  true,
					Weight: 12,
					Slots:  takeRange(1, 12, "nema"),
				})
				addBank(&fp.BottomBanks, UniFiPortBank{
					Rows:   1,
					Cols:   4,
					Flow:   "row",
					Spread: true,
					Slots:  takeRange(13, 16, "nema"),
				})
				appendOverflow(&fp.BottomBanks)
			}
		} else {
			fp.LayoutMode = "pdu_2u_rear"
			fp.ShowPowerCord = true
			if p24 := take(24); p24 != nil {
				addBank(&fp.Banks, UniFiPortBank{
					Label: "ISP",
					Rows:  1,
					Cols:  1,
					Flow:  "row",
					Slots: []UniFiPortSlot{{Port: p24}},
				})
			}
			appendOverflow(&fp.Banks)
		}

	case UniFiUSPPlug:
		fp.FaceClass = "face-unifi_white"
		fp.ShowLED = true
		addBank(&fp.Banks, UniFiPortBank{
			Label: "AC",
			Rows:  1,
			Cols:  1,
			Flow:  "row",
			Slots: takeRange(1, 1, "nema"),
		})
		appendOverflow(&fp.Banks)

	case UniFiUSPRPS:
		if face == "front" {
			fp.ShowLCM = true
			// Accurate template: Port 1 GbE RJ45 on front right (6 DC ports on rear).
			if p1, ok := byIdx[1]; ok && p1.Kind != "power" {
				addBank(&fp.Banks, UniFiPortBank{
					Label: "MGMT",
					Rows:  1,
					Cols:  1,
					Flow:  "row",
					Slots: []UniFiPortSlot{{Port: take(1)}},
				})
			} else if len(facePorts) > 0 {
				// Legacy 6-port front-only mounted USP RPS: render 6 DC ports in 2x3 col-flow.
				addBank(&fp.Banks, UniFiPortBank{
					Label: "USP DC",
					Rows:  2,
					Cols:  3,
					Flow:  "col",
					Slots: takeRange(1, 6, "rps_dc"),
				})
			}
			appendOverflow(&fp.Banks)
		} else {
			fp.LayoutMode = "rps_rear"
			fp.RearFans = 3
			fp.ShowACInlet = true
			// Rear panel: 6 wide USP SmartPower DC output ports on the left in 2 rows x 3 cols.
			dcSlots := takeRange(2, 7, "rps_dc")
			if len(dcSlots) == 0 {
				dcSlots = takeRange(1, 6, "rps_dc")
			}
			addBank(&fp.Banks, UniFiPortBank{
				Label: "USP DC",
				Rows:  2,
				Cols:  3,
				Flow:  "col",
				Slots: dcSlots,
			})
			appendOverflow(&fp.Banks)
		}
	}

	return fp
}

// UniFiBankStyle returns the inline flex style for a fluid bank (or empty string for fixed banks).
func UniFiBankStyle(bank UniFiPortBank) string {
	if !bank.Fluid || bank.Weight <= 0 {
		return ""
	}
	return fmt.Sprintf("flex:%.2f 1 0;min-width:0;", bank.Weight)
}

// UniFiBankGridStyle returns the inline CSS grid-template-columns / grid-template-rows
// needed for a UniFi port bank.
func UniFiBankGridStyle(bank UniFiPortBank) string {
	if bank.Spread {
		return ""
	}
	if bank.Fluid {
		return fmt.Sprintf("--bank-cols:%d;", max(1, bank.Cols))
	}
	return ""
}

// UniFiBankGridClass returns the CSS grid/flex class for a UniFi port bank's inner port grid.
func UniFiBankGridClass(bank UniFiPortBank) string {
	if bank.Spread {
		return "unifi-bank-spread"
	}
	var cls []string
	if bank.Fluid {
		if bank.Rows == 2 {
			cls = append(cls, "unifi-grid-fluid-2row")
		} else {
			cls = append(cls, "unifi-grid-fluid-1row")
		}
	} else {
		if bank.Rows == 2 {
			if bank.Compact {
				cls = append(cls, "unifi-grid-2row-compact")
			} else {
				cls = append(cls, "port-grid-2row")
			}
		} else {
			cls = append(cls, "flex items-center gap-0.5")
		}
	}
	if bank.Rows == 2 && bank.Flow == "row" {
		cls = append(cls, "unifi-flow-row")
	}
	return strings.Join(cls, " ")
}

// UniFiPortExtraClass returns any connector-specific style class for a UniFi port slot.
func UniFiPortExtraClass(slot UniFiPortSlot, bank UniFiPortBank) string {
	var cls []string
	switch slot.Style {
	case "usbc":
		cls = append(cls, "port-usbc")
	case "nema":
		cls = append(cls, "port-nema")
	case "rps_dc":
		cls = append(cls, "port-rps-dc")
	}
	if bank.Compact && slot.Style == "" {
		cls = append(cls, "port-compact")
	}
	return strings.Join(cls, " ")
}

// UniFiSpacerClass returns the matching placeholder box class for an empty UniFiPortSlot.
func UniFiSpacerClass(slot UniFiPortSlot, bank UniFiPortBank) string {
	if bank.Compact {
		return "port-spacer port-compact"
	}
	return "port-spacer"
}

// UniFiDeviceSubtitleClass returns high-contrast muted subtitle typography for light silver/white UniFi faceplates.
func UniFiDeviceSubtitleClass(faceClass string) string {
	if faceClass == "face-unifi_silver" || faceClass == "face-unifi_white" {
		return "text-[10px] font-mono text-slate-600 truncate tabular"
	}
	return "text-[10px] font-mono text-mute truncate tabular"
}

// UniFiBankIsBottomAlignedSingle reports whether bank is a 2-row single-column
// block whose top cell is an empty physical spacer (e.g., UDM Pro Port 9 or USP PDU Pro Port 21).
// Rendering the dark port bezel around only the bottom port keeps bare brushed silver above it.
func UniFiBankIsBottomAlignedSingle(bank UniFiPortBank) bool {
	return bank.Rows == 2 && bank.Cols == 1 && len(bank.Slots) == 2 && bank.Slots[0].Port == nil && bank.Slots[1].Port != nil
}

// UniFiPortDisplayText returns the compact silkscreen label shown inside a port jack.
// For USP-RPS DC connectors ("USP DC 1".."USP DC 6"), renders "DC1".."DC6" instead of raw PortIdx.
func UniFiPortDisplayText(p store.DevicePort, style string) string {
	if style == "rps_dc" {
		upper := strings.ToUpper(strings.TrimSpace(p.Name))
		if idx := strings.LastIndex(upper, "DC"); idx >= 0 {
			num := strings.TrimSpace(upper[idx+2:])
			if num != "" && len(num) <= 2 {
				return "DC" + num
			}
		}
		return fmt.Sprintf("DC%d", p.PortIdx)
	}
	return fmt.Sprintf("%d", p.PortIdx)
}

// UniFiBankAccentClass returns a subtle speed/role bottom accent modifier class for a UniFi port bank.
func UniFiBankAccentClass(label string) string {
	u := strings.ToUpper(label)
	switch {
	case strings.Contains(u, "25G"):
		return "unifi-bank-25g"
	case strings.Contains(u, "10G"):
		return "unifi-bank-10g"
	case strings.Contains(u, "2.5G"):
		return "unifi-bank-2500"
	case strings.Contains(u, "POE"):
		return "unifi-bank-poe"
	case strings.Contains(u, "WAN"):
		return "unifi-bank-wan"
	default:
		return ""
	}
}

// UniFiDashboardFaceplate resolves the best face (front, falling back to rear for rear-ported UCGs)
// for rendering a Ubiquiti device inside the Dashboard Switch Ports widget.
func UniFiDashboardFaceplate(dev store.Device, allPorts []store.DevicePort) *UniFiFaceplate {
	fp := BuildUniFiFaceplate(dev, allPorts, "front")
	if fp == nil {
		return nil
	}
	if len(fp.Banks) == 0 && len(fp.TopBanks) == 0 && len(fp.BottomBanks) == 0 && len(fp.RightBanks) == 0 {
		if rear := BuildUniFiFaceplate(dev, allPorts, "rear"); rear != nil && len(rear.Banks) > 0 {
			return rear
		}
	}
	return fp
}
