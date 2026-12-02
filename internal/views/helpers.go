// Package views provides server-rendered templ components for backplane.
package views

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// PageMeta holds shared shell metadata for authenticated pages.
type PageMeta struct {
	Title     string
	Active    string // racks, dashboards, integrations, ipam, probes, audit, account
	Username  string
	Version   string
	SSEURL    string
	Flash     string
	FlashErr  string
	FullBleed bool
}

// RackRow represents either a mounted device span or an empty 1U slot in render order.
type RackRow struct {
	UStart      int
	UEnd        int
	Span        int
	Device      *store.Device
	IsEmpty     bool
	LabelTop    int
	LabelBottom int
}

// BuildRackRows constructs the ordered slice of vertical slots for a rack face.
func BuildRackRows(rack store.Rack, devices []store.Device, face string) []RackRow {
	if face != "rear" {
		face = "front"
	}
	devAt := make(map[int]*store.Device)
	covered := make(map[int]bool)

	for i := range devices {
		d := &devices[i]
		if d.IsHosted() {
			continue
		}
		if d.Face != "full" && d.Face != face {
			continue
		}
		topU := d.UPosition + d.UHeight - 1
		devAt[topU] = d
		for u := d.UPosition; u <= topU; u++ {
			covered[u] = true
		}
	}

	var rows []RackRow
	for u := rack.UHeight; u >= 1; u-- {
		if d, ok := devAt[u]; ok {
			rows = append(rows, RackRow{
				UStart:      d.UPosition,
				UEnd:        u,
				Span:        d.UHeight,
				Device:      d,
				LabelTop:    displayU(rack, u),
				LabelBottom: displayU(rack, d.UPosition),
			})
			u -= d.UHeight - 1
			continue
		}
		if covered[u] {
			continue
		}
		lbl := displayU(rack, u)
		rows = append(rows, RackRow{
			UStart:      u,
			UEnd:        u,
			Span:        1,
			IsEmpty:     true,
			LabelTop:    lbl,
			LabelBottom: lbl,
		})
	}
	return rows
}

func displayU(rack store.Rack, physicalU int) int {
	if rack.Numbering == "top_down" {
		return rack.UHeight - physicalU + 1
	}
	return physicalU
}

// SuggestedCable represents a rack patch cable inferred from LLDP or uplink telemetry
// between two already-mounted rack devices whose ports are currently uncabled.
type SuggestedCable struct {
	PortAID     int64
	PortBID     int64
	DeviceAName string
	PortAName   string
	DeviceBName string
	PortBName   string
	SpeedMbps   int
	CableType   string
	Color       string
	Source      string
}

// RackViewData holds everything needed to render the interactive rack workspace.
type RackViewData struct {
	Rack             store.Rack
	Face             string // front | rear | split
	Devices          []store.Device
	ChildrenByParent map[int64][]store.Device
	Rows             []RackRow
	RearRows         []RackRow
	PortsByDev       map[int64][]store.DevicePort
	Cables           []store.Cable
	SuggestedCables  []SuggestedCable
	Live             store.RackLiveState
	Summary          store.RackSummary
	Templates        []store.DeviceTemplate
	Integrations     []store.Integration
	LiveDevices      []store.LiveDevice
	HighlightPortID  int64
	WarmingUp        bool
	ReadOnly         bool
	Compact          bool
}

// IntegrationStatusView summarizes live runtime health for one integration card.
type IntegrationStatusView struct {
	WarmedUp      bool
	LastSuccessAt *time.Time
	LastError     string
	PartialErrors []string
	Capabilities  []string
	DeviceCount   int
}

// SlotPickerData backs the quick-mount inspector opened when clicking an empty U slot.
type SlotPickerData struct {
	Rack      store.Rack
	UPosition int
	Face      string
	Templates []store.DeviceTemplate
}

// DeviceInspectorData holds details for the right-hand device inspector drawer.
type DeviceInspectorData struct {
	Rack              store.Rack
	Device            store.Device
	ParentDevice      *store.Device
	Children          []store.Device
	ChildLive         map[int64]store.LiveDevice
	AttachableDevices []store.Device
	Templates         []store.DeviceTemplate
	Ports             []store.DevicePort
	LiveDevice        *store.LiveDevice
	LivePorts         map[int]store.LivePort
	Outlets           []store.LiveOutlet
	Radios            []store.LiveRadio
	Guests            []store.LiveGuest
	Pools             []store.LivePool
	Probes            []store.Probe
	Integrations      []store.Integration
	LiveDevices       []store.LiveDevice
	Integration       *store.Integration
	WarmingUp         bool
	ActionResult      string
	ActionError       string
}

// PortInspectorData holds details for a clicked port (live client, SFP DOM, PoE & admin controls, cable).
type PortInspectorData struct {
	Rack           store.Rack
	Device         store.Device
	Port           store.DevicePort
	LivePort       *store.LivePort
	Cable          *store.Cable
	CanPowerCycle  bool
	CanTogglePoE   bool
	CanToggleAdmin bool
}

// CableInspectorData holds details for editing or removing a clicked patch cable.
type CableInspectorData struct {
	Rack          store.Rack
	Cable         store.Cable
	Devices       []store.Device
	PortsByDev    map[int64][]store.DevicePort
	OccupiedPorts map[int64]int64 // portID -> cableID
	ViewFace      string
}

// MountedDeviceRef describes where a discovered live device is already mounted.
type MountedDeviceRef struct {
	RackID     int64
	RackName   string
	DeviceID   int64
	DeviceName string
	ParentName string
	UPosition  int
	UHeight    int
}

// MountedBindingKey returns the map key for a live (integrationID, externalID) binding.
func MountedBindingKey(integrationID int64, externalID string) string {
	return fmt.Sprintf("%d|%s", integrationID, externalID)
}

// SNMPProfileFields extracts version, auth protocol, and privacy protocol from an integration SiteRef for UI forms.
func SNMPProfileFields(siteRef, username string) (version, authProto, privProto string) {
	raw := strings.TrimSpace(siteRef)
	if raw == "" {
		if strings.TrimSpace(username) != "" {
			return "v3", "sha256", "aes128"
		}
		return "v2c", "none", "none"
	}
	parts := strings.Split(strings.ToLower(raw), ":")
	if parts[0] != "v3" && parts[0] != "3" {
		return "v2c", "none", "none"
	}
	auth := "sha256"
	priv := "aes128"
	if len(parts) >= 2 && parts[1] != "" {
		auth = parts[1]
	}
	if len(parts) >= 3 && parts[2] != "" {
		priv = parts[2]
	}
	return "v3", auth, priv
}

// ClientRowView pairs a live network client with optional mounted rack-port deep-link info.
type ClientRowView struct {
	Client          store.LiveClient
	IntegrationName string
	UplinkDevName   string
	RackID          int64
	RackName        string
	MountedDevID    int64
	MountedPortID   int64
	MountedPortName string
}

// ClientsViewData backs the unified Clients explorer page (/clients).
type ClientsViewData struct {
	Query         string
	FilterType    string // all | wired | wireless | blocked
	TotalCount    int
	WiredCount    int
	WirelessCount int
	BlockedCount  int
	Rows          []ClientRowView
}

// CableOverlayItem is serialized into JSON for the SVG cable renderer.
type CableOverlayItem struct {
	ID        int64  `json:"id"`
	PortAID   int64  `json:"port_a_id"`
	PortBID   int64  `json:"port_b_id"`
	DeviceA   string `json:"device_a"`
	PortA     string `json:"port_a"`
	DeviceB   string `json:"device_b"`
	PortB     string `json:"port_b"`
	CableType string `json:"cable_type"`
	Color     string `json:"color"`
	Label     string `json:"label"`
}

// CablesJSON encodes cables for the client-side SVG Bezier renderer.
func CablesJSON(cables []store.Cable) string {
	items := make([]CableOverlayItem, 0, len(cables))
	for _, c := range cables {
		items = append(items, CableOverlayItem{
			ID:        c.ID,
			PortAID:   c.PortAID,
			PortBID:   c.PortBID,
			DeviceA:   c.DeviceAName,
			PortA:     c.PortAName,
			DeviceB:   c.DeviceBName,
			PortB:     c.PortBName,
			CableType: c.CableType,
			Color:     c.Color,
			Label:     c.Label,
		})
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// PortHoverMeta is serialized into data-port-meta for instant hover telemetry cards.
type PortHoverMeta struct {
	Device        string   `json:"device"`
	Port          string   `json:"port"`
	Kind          string   `json:"kind"`
	Up            bool     `json:"up"`
	AdminDisabled bool     `json:"admin_disabled,omitempty"`
	Speed         int      `json:"speed"`
	PoEEnabled    bool     `json:"poe_enabled"`
	PoEActive     bool     `json:"poe_active"`
	PoEW          float64  `json:"poe_w"`
	PoEWattsKnown bool     `json:"poe_w_known"`
	PoEStd        string   `json:"poe_std,omitempty"`
	VLAN          string   `json:"vlan,omitempty"`
	NativeNetwork string   `json:"native_net,omitempty"`
	SFPPresent    bool     `json:"sfp_present,omitempty"`
	SFPVendor     string   `json:"sfp_vendor,omitempty"`
	SFPPart       string   `json:"sfp_part,omitempty"`
	SFPTempC      float64  `json:"sfp_temp_c,omitempty"`
	SFPRxDBm      float64  `json:"sfp_rx_dbm,omitempty"`
	SFPTxDBm      float64  `json:"sfp_tx_dbm,omitempty"`
	LLDPNeighbor  string   `json:"lldp_neighbor,omitempty"`
	Rx            string   `json:"rx,omitempty"`
	Tx            string   `json:"tx,omitempty"`
	Client        string   `json:"client,omitempty"`
	ClientIP      string   `json:"client_ip,omitempty"`
	ClientMAC     string   `json:"client_mac,omitempty"`
	Clients       []string `json:"clients,omitempty"`
}

// BuildPortHoverMeta constructs the normalized hover metadata object for a port.
func BuildPortHoverMeta(devName string, p store.DevicePort, lp *store.LivePort) PortHoverMeta {
	m := PortHoverMeta{
		Device:     devName,
		Port:       p.Name,
		Kind:       strings.ToUpper(strings.ReplaceAll(p.Kind, "_", "+")),
		PoEEnabled: p.PoECapable,
		VLAN:       p.VLANTag,
	}
	if lp != nil {
		m.Up = strings.EqualFold(lp.State, "UP")
		m.AdminDisabled = lp.AdminDisabled
		m.Speed = lp.SpeedMbps
		m.PoEEnabled = lp.PoEEnabled || lp.PoEActive
		m.PoEActive = lp.PoEActive
		m.PoEW = lp.PoEPowerW
		m.PoEWattsKnown = lp.PoEWattsKnown
		m.PoEStd = lp.PoEStandard
		m.NativeNetwork = lp.NativeNetwork
		if lp.VLAN != "" {
			m.VLAN = lp.VLAN
		}
		if lp.SFPPresent {
			m.SFPPresent = true
			m.SFPVendor = lp.SFPVendor
			m.SFPPart = lp.SFPPart
			m.SFPTempC = lp.SFPTempC
			m.SFPRxDBm = lp.SFPRxDBm
			m.SFPTxDBm = lp.SFPTxDBm
		}
		if lp.LLDPNeighborName != "" {
			m.LLDPNeighbor = lp.LLDPNeighborName
			if lp.LLDPNeighborPort != "" {
				m.LLDPNeighbor += " (" + lp.LLDPNeighborPort + ")"
			}
		}
		if lp.RxBps > 0 {
			m.Rx = FormatBps(lp.RxBps)
		}
		if lp.TxBps > 0 {
			m.Tx = FormatBps(lp.TxBps)
		}
		m.Client = lp.ConnectedClientName
		m.ClientIP = lp.ConnectedClientIP
		m.ClientMAC = lp.ConnectedClientMAC
		if len(lp.ConnectedClients) > 1 {
			for _, c := range lp.ConnectedClients {
				entry := c.Name
				if c.IP != "" {
					entry += " (" + c.IP + ")"
				}
				m.Clients = append(m.Clients, entry)
			}
		}
	}
	return m
}

// PortMetaJSON produces compact JSON for the floating port hover card.
func PortMetaJSON(devName string, p store.DevicePort, lp *store.LivePort) string {
	b, err := json.Marshal(BuildPortHoverMeta(devName, p, lp))
	if err != nil {
		return "{}"
	}
	return string(b)
}

// SplitPortBanks divides a device's ports into primary copper/keystone/outlet ports
// and dedicated SFP/optical cages so UniFi switches render authentically.
func SplitPortBanks(ports []store.DevicePort) (primary []store.DevicePort, optical []store.DevicePort) {
	for _, p := range ports {
		switch p.Kind {
		case "sfp", "sfp_plus", "sfp28", "qsfp":
			optical = append(optical, p)
		default:
			primary = append(primary, p)
		}
	}
	return primary, optical
}

// DriveBaySlice returns a slice of bay indices for rendering realistic server sleds.
func DriveBaySlice(uHeight int, category string) []int {
	if category != "server" && category != "nas" {
		return nil
	}
	count := 4
	switch {
	case uHeight >= 4:
		count = 12
	case uHeight == 3:
		count = 9
	case uHeight == 2:
		count = 8
	}
	out := make([]int, count)
	for i := range count {
		out[i] = i + 1
	}
	return out
}

// TemplateCategoryGroup maps fine-grained template categories to palette filter tabs.
func TemplateCategoryGroup(cat string) string {
	switch cat {
	case "switch", "gateway", "patch_panel", "ap":
		return "network"
	case "server", "nas":
		return "compute"
	case "pdu", "ups":
		return "power"
	default:
		return "chassis"
	}
}

// QuickLink represents one shortcut inside a quick_links dashboard widget.
type QuickLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
	Desc  string `json:"desc"`
}

// FormatQuickLinksLines formats QuickLinks as editable "Label | URL | Description" lines.
func FormatQuickLinksLines(links []QuickLink) string {
	var lines []string
	for _, l := range links {
		if l.Desc != "" {
			lines = append(lines, fmt.Sprintf("%s | %s | %s", l.Label, l.URL, l.Desc))
		} else {
			lines = append(lines, fmt.Sprintf("%s | %s", l.Label, l.URL))
		}
	}
	return strings.Join(lines, "\n")
}

// MetricTileData holds an evaluated KPI tile with threshold coloring.
type MetricTileData struct {
	Value    string
	Sublabel string
	Status   string // good, warn, danger, neutral
}

// WidgetEditValues exposes parsed config fields for inline editing of dashboard widgets.
type WidgetEditValues struct {
	RackID    int64
	DeviceID  int64
	Metric    string
	Unit      string
	Warn      float64
	Danger    float64
	Group     string
	LinksText string
}

// WidgetRenderData is a pre-resolved widget ready for templ rendering in both editor and kiosk modes.
type WidgetRenderData struct {
	Widget        store.DashboardWidget
	Edit          WidgetEditValues
	RackData      *RackViewData
	PortDevice    *store.Device
	PortList      []store.DevicePort
	LivePorts     map[int]store.LivePort
	Probes        []store.Probe
	Metric        *MetricTileData
	Links         []QuickLink
	Networks      []store.Network
	Alerts        []store.AlertEvent
	WANs          []store.LiveWAN
	WLANs         []store.LiveWLAN
	Radios        []store.LiveRadio
	RadioDevNames map[string]string
	Outlets       []store.LiveOutlet
	OutletDevName string
	ErrorMsg      string
}

// DashboardViewData bundles a dashboard and its resolved widgets.
type DashboardViewData struct {
	Dashboard store.Dashboard
	Widgets   []WidgetRenderData
	Racks     []store.Rack
	Devices   []store.Device
	KioskMode bool
	PublicURL string
}

// DeviceStateInitial returns the uppercase first letter of a live state, safely guarding empty strings.
func DeviceStateInitial(state string) string {
	s := strings.TrimSpace(state)
	if s == "" {
		return "?"
	}
	return strings.ToUpper(s[:1])
}

// ProbeRollupStatus returns the worst health status among linked probes ("down", "degraded", "up", or "").
func ProbeRollupStatus(probes []store.Probe) string {
	if len(probes) == 0 {
		return ""
	}
	worst := ""
	for _, p := range probes {
		if !p.Enabled {
			continue
		}
		switch p.LastStatus {
		case "down":
			return "down"
		case "degraded":
			worst = "degraded"
		case "up":
			if worst == "" {
				worst = "up"
			}
		default:
			if worst == "" {
				worst = "unknown"
			}
		}
	}
	return worst
}

// FormatBps formats bits per second concisely (Kbps / Mbps / Gbps).
func FormatBps(bps int64) string {
	if bps <= 0 {
		return "0 bps"
	}
	f := float64(bps)
	switch {
	case f >= 1_000_000_000:
		return fmt.Sprintf("%.2f Gbps", f/1_000_000_000)
	case f >= 1_000_000:
		return fmt.Sprintf("%.1f Mbps", f/1_000_000)
	case f >= 1_000:
		return fmt.Sprintf("%.0f Kbps", f/1_000)
	default:
		return fmt.Sprintf("%d bps", bps)
	}
}

// FormatBytes formats byte counts in binary units (GiB / TiB).
func FormatBytes(b int64) string {
	if b <= 0 {
		return "0 B"
	}
	const (
		kb = 1024.0
		mb = kb * 1024
		gb = mb * 1024
		tb = gb * 1024
	)
	f := float64(b)
	switch {
	case f >= tb:
		return fmt.Sprintf("%.2f TiB", f/tb)
	case f >= gb:
		return fmt.Sprintf("%.1f GiB", f/gb)
	case f >= mb:
		return fmt.Sprintf("%.0f MiB", f/mb)
	default:
		return fmt.Sprintf("%.0f KiB", f/kb)
	}
}

// FormatUptime renders seconds as e.g. "14d 3h" or "42m".
func FormatUptime(sec int64) string {
	if sec <= 0 {
		return "—"
	}
	d := sec / 86400
	h := (sec % 86400) / 3600
	m := (sec % 3600) / 60
	if d > 0 {
		return fmt.Sprintf("%dd %dh", d, h)
	}
	if h > 0 {
		return fmt.Sprintf("%dh %dm", h, m)
	}
	return fmt.Sprintf("%dm", m)
}

// FormatAgo returns a short relative duration string.
func FormatAgo(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "Never"
	}
	d := time.Since(*t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", max(0, int(d.Seconds())))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return t.Format("2006-01-02 15:04")
	}
}

// PortLEDClass returns the CSS class representing a port's live link speed.
func PortLEDClass(lp *store.LivePort) string {
	if lp == nil || !strings.EqualFold(lp.State, "UP") {
		return ""
	}
	switch {
	case lp.SpeedMbps >= 10000:
		return "port-up-10g"
	case lp.SpeedMbps >= 2500:
		return "port-up-25g"
	case lp.SpeedMbps >= 1000:
		return "port-up-1g"
	default:
		return "port-up-fe"
	}
}

// PortKindClass returns port shape CSS modifier.
func PortKindClass(kind string) string {
	switch kind {
	case "sfp", "sfp_plus", "sfp28", "qsfp":
		return "port-sfp"
	case "power":
		return "port-power"
	default:
		return ""
	}
}

// SafeHref returns a sanitized URL for links (http, https, or single-slash relative /path only).
func SafeHref(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return raw
	}
	return "#"
}

// SparklinePoints builds an SVG polyline points string for probe RTT samples.
func SparklinePoints(samples []store.ProbeResult, width, height float64) string {
	if len(samples) == 0 {
		return ""
	}
	maxVal := 1.0
	for _, s := range samples {
		if s.RTTMS > maxVal {
			maxVal = s.RTTMS
		}
	}
	var pts []string
	n := len(samples)
	for i, s := range samples {
		x := 0.0
		if n > 1 {
			x = float64(i) * (width / float64(n-1))
		} else {
			x = width / 2
		}
		y := height - (math.Min(s.RTTMS, maxVal)/maxVal)*(height-4) - 2
		pts = append(pts, fmt.Sprintf("%.1f,%.1f", x, y))
	}
	return strings.Join(pts, " ")
}

// Pct returns a clamped 0..100 integer percentage.
func Pct(part, whole float64) int {
	if whole <= 0 {
		return 0
	}
	v := int(math.Round(100.0 * part / whole))
	return max(0, min(100, v))
}

// ColSpanClass maps a 1..12 widget column span to a responsive Tailwind grid span class.
func ColSpanClass(span int) string {
	switch span {
	case 2:
		return "md:col-span-2"
	case 3:
		return "md:col-span-3"
	case 4:
		return "md:col-span-4"
	case 5:
		return "md:col-span-5"
	case 6:
		return "md:col-span-6"
	case 7:
		return "md:col-span-7"
	case 8:
		return "md:col-span-8"
	case 9:
		return "md:col-span-9"
	case 10:
		return "md:col-span-10"
	case 11:
		return "md:col-span-11"
	default:
		return "md:col-span-12"
	}
}

// RowSpanClass maps widget row spans so tall rack elevations sit flush beside right-hand tiles.
func RowSpanClass(span int) string {
	switch span {
	case 2:
		return "md:row-span-2"
	case 3:
		return "md:row-span-3"
	case 4:
		return "md:row-span-4"
	case 5:
		return "md:row-span-5"
	case 6:
		return "md:row-span-6"
	default:
		return ""
	}
}
