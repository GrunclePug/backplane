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
	Title    string
	Active   string // racks, dashboards, integrations, ipam, probes, audit
	Username string
	Version  string
	SSEURL   string
	Flash    string
	FlashErr string
}

// RackRow represents either a mounted device span or an empty 1U slot in render order.
type RackRow struct {
	UStart   int
	UEnd     int
	Span     int
	Device   *store.Device
	IsEmpty  bool
	LabelTop int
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
	// Render visually from top U down to 1U.
	for u := rack.UHeight; u >= 1; u-- {
		if d, ok := devAt[u]; ok {
			rows = append(rows, RackRow{
				UStart:   d.UPosition,
				UEnd:     u,
				Span:     d.UHeight,
				Device:   d,
				LabelTop: displayU(rack, u),
			})
			u -= d.UHeight - 1
			continue
		}
		if covered[u] {
			continue
		}
		rows = append(rows, RackRow{
			UStart:   u,
			UEnd:     u,
			Span:     1,
			IsEmpty:  true,
			LabelTop: displayU(rack, u),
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

// RackViewData holds everything needed to render the interactive rack workspace.
type RackViewData struct {
	Rack         store.Rack
	Face         string // front | rear
	Devices      []store.Device
	Rows         []RackRow
	PortsByDev   map[int64][]store.DevicePort
	Cables       []store.Cable
	Live         store.RackLiveState
	Summary      store.RackSummary
	Templates    []store.DeviceTemplate
	Integrations []store.Integration
	LiveDevices  []store.LiveDevice
	ReadOnly     bool
	Compact      bool
}

// DeviceInspectorData holds details for the right-hand device inspector drawer.
type DeviceInspectorData struct {
	Rack         store.Rack
	Device       store.Device
	Ports        []store.DevicePort
	LiveDevice   *store.LiveDevice
	LivePorts    map[int]store.LivePort
	Guests       []store.LiveGuest
	Pools        []store.LivePool
	Integrations []store.Integration
	LiveDevices  []store.LiveDevice
	Integration  *store.Integration
	ActionResult string
	ActionError  string
}

// PortInspectorData holds details for a clicked port (live UniFi client, PoE control, cable).
type PortInspectorData struct {
	Rack          store.Rack
	Device        store.Device
	Port          store.DevicePort
	LivePort      *store.LivePort
	Cable         *store.Cable
	CanPowerCycle bool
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

// QuickLink represents one button inside a Tabula-style quick_links dashboard widget.
type QuickLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
	Desc  string `json:"desc"`
}

// MetricTileData holds an evaluated Metrix-style KPI tile with threshold coloring.
type MetricTileData struct {
	Value    string
	Sublabel string
	Status   string // good, warn, danger, neutral
}

// WidgetRenderData is a pre-resolved widget ready for templ rendering in both editor and kiosk modes.
type WidgetRenderData struct {
	Widget     store.DashboardWidget
	RackData   *RackViewData
	PortDevice *store.Device
	PortList   []store.DevicePort
	LivePorts  map[int]store.LivePort
	Probes     []store.Probe
	Metric     *MetricTileData
	Links      []QuickLink
	Networks   []store.Network
	Alerts     []store.AlertEvent
	ErrorMsg   string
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
		return "never"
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
	case lp.SpeedMbps >= 2500:
		return "port-up-10g"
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

// PortTooltip builds a compact hover tooltip for a physical rack port.
func PortTooltip(devName string, p store.DevicePort, lp *store.LivePort) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("%s · %s (%s)", devName, p.Name, strings.ToUpper(p.Kind)))
	if lp != nil {
		if strings.EqualFold(lp.State, "UP") {
			parts = append(parts, fmt.Sprintf("UP %d Mbps", lp.SpeedMbps))
		} else {
			parts = append(parts, "DOWN")
		}
		if lp.PoEActive {
			parts = append(parts, fmt.Sprintf("PoE %.1fW (%s)", lp.PoEPowerW, lp.PoEStandard))
		}
		if lp.ConnectedClientName != "" {
			client := lp.ConnectedClientName
			if lp.ConnectedClientIP != "" {
				client += " [" + lp.ConnectedClientIP + "]"
			}
			parts = append(parts, "→ "+client)
		}
	}
	return strings.Join(parts, " | ")
}

// SafeHref returns a sanitized URL for links (http, https, or relative /path only).
func SafeHref(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "/") {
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
