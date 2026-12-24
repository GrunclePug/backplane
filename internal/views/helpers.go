// Package views provides server-rendered templ components for backplane.
package views

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// PageMeta holds shared shell metadata for authenticated pages.
type PageMeta struct {
	Title               string
	Active              string          // key of the page in navPages or settingsPages
	InUse               map[string]bool // pages that can be empty and aren't
	Username            string
	Version             string
	SSEURL              string
	Flash               string
	FlashErr            string
	Waiting             int // decisions on the home page
	FullBleed           bool
	TOTPConfigured      bool
	TOTPEnabled         bool
	TOTPOnLogin         bool
	TOTPOnUnlock        bool
	TOTPOnFleet         bool
	TOTPOnSensitive     bool
	HasPIN              bool
	PINLen              int
	PINLockedOut        bool
	IdleLockMinutes     int
	DefaultUnlockMethod string
	InsecureLocalFleet  bool
}

// Effective2FAOnUnlock reports whether 2FA is active and required on idle unlock.
func (m PageMeta) Effective2FAOnUnlock() bool {
	return m.TOTPConfigured && m.TOTPEnabled && m.TOTPOnUnlock
}

// Effective2FAOnFleet reports whether 2FA is active and required for remote fleet mutations.
func (m PageMeta) Effective2FAOnFleet() bool {
	return m.TOTPConfigured && m.TOTPEnabled && m.TOTPOnFleet
}

// Effective2FAOnSensitive reports whether 2FA is active and required for sensitive security changes.
func (m PageMeta) Effective2FAOnSensitive() bool {
	return m.TOTPConfigured && m.TOTPEnabled && m.TOTPOnSensitive
}

// RackRow represents either a mounted device span or an empty 1U slot in render order.
type RackRow struct {
	UStart      int
	UEnd        int
	Span        int
	Device      *store.Device
	IsEmpty     bool
	RearMirror  bool // true when rendering the rear face of a front-mounted unit that exposes rear ports
	LabelTop    int
	LabelBottom int
}

func deviceVisibleOnRear(d store.Device, childrenByParent map[int64][]store.Device, portsByDev map[int64][]store.DevicePort) bool {
	if d.Category == "patch_panel" {
		return true
	}
	for _, p := range portsByDev[d.ID] {
		if p.HasFace("rear") {
			return true
		}
	}
	for _, ch := range childrenByParent[d.ID] {
		for _, p := range portsByDev[ch.ID] {
			if p.HasFace("rear") {
				return true
			}
		}
	}
	return false
}

// BuildRackRows constructs the ordered slice of vertical slots for a rack face.
// In Rear view, front-mounted devices that expose rear-facing ports (patch panels, servers/NASes
// with rear NICs, and shelves/monitors hosting rear-ported gear like modems or SBCs) automatically
// appear at their U slot unless another explicit rear-rail unit occupies that space.
func BuildRackRows(rack store.Rack, devices []store.Device, face string, portsByDev map[int64][]store.DevicePort) []RackRow {
	if face != "rear" {
		face = "front"
	}
	devAt := make(map[int]*store.Device)
	mirrorAt := make(map[int]bool)
	covered := make(map[int]bool)

	childrenByParent := make(map[int64][]store.Device)
	for _, d := range devices {
		if d.IsHosted() {
			childrenByParent[*d.ParentDeviceID] = append(childrenByParent[*d.ParentDeviceID], d)
		}
	}

	// Pass 1: devices explicitly mounted on this rail (or full-depth).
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

	// Pass 2: in Rear elevation, expose the back side of front-mounted devices that have rear ports
	// (or patch panels, or shelves/monitors carrying rear-ported children) when the rear rail is open.
	if face == "rear" {
		for i := range devices {
			d := &devices[i]
			if d.IsHosted() || d.Face == "full" || d.Face == "rear" {
				continue
			}
			if !deviceVisibleOnRear(*d, childrenByParent, portsByDev) {
				continue
			}
			topU := d.UPosition + d.UHeight - 1
			blocked := false
			for u := d.UPosition; u <= topU; u++ {
				if covered[u] {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
			devAt[topU] = d
			mirrorAt[topU] = true
			for u := d.UPosition; u <= topU; u++ {
				covered[u] = true
			}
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
				RearMirror:  mirrorAt[u],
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

// PortsForFace returns the subset of ports accessible from elevation face ("front" or "rear").
func PortsForFace(ports []store.DevicePort, face string) []store.DevicePort {
	if face != "rear" {
		face = "front"
	}
	var out []store.DevicePort
	for _, p := range ports {
		if p.HasFace(face) {
			out = append(out, p)
		}
	}
	return out
}

// PatchPanelRows splits patch panel ports into horizontal rows of up to 24 keystones
// (1x24 for 24-port panels, 2x24 for 48-port panels).
func PatchPanelRows(ports []store.DevicePort) [][]store.DevicePort {
	if len(ports) == 0 {
		return nil
	}
	const perRow = 24
	var rows [][]store.DevicePort
	for i := 0; i < len(ports); i += perRow {
		end := min(len(ports), i+perRow)
		rows = append(rows, ports[i:end])
	}
	return rows
}

// PatchPanelBays groups a single patch panel row into authentic 6-port keystone bays (4x6 = 24)
// or 4-port bays when appropriate.
func PatchPanelBays(row []store.DevicePort) [][]store.DevicePort {
	n := len(row)
	if n == 0 {
		return nil
	}
	baySize := n
	switch {
	case n >= 12 && n%6 == 0:
		baySize = 6
	case n >= 8 && n%4 == 0:
		baySize = 4
	}
	var bays [][]store.DevicePort
	for i := 0; i < n; i += baySize {
		end := min(n, i+baySize)
		bays = append(bays, row[i:end])
	}
	return bays
}

// PortSideKey builds the canonical occupancy map key for a (portID, side) endpoint.
func PortSideKey(portID int64, side string) string {
	if side != "rear" {
		side = "front"
	}
	return fmt.Sprintf("%d:%s", portID, side)
}

// PortFaceCounts summarizes how many ports on a device face front, rear, or both.
func PortFaceCounts(ports []store.DevicePort) (front, rear, both int) {
	for _, p := range ports {
		switch p.Face {
		case "rear":
			rear++
		case "both":
			both++
		default:
			front++
		}
	}
	return front, rear, both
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

// PortSpeedCount summarizes free port counts per speed tier for rack capacity planning.
type PortSpeedCount struct {
	Label     string
	SpeedMbps int
	Free      int
	Total     int
}

// PortGroup represents a contiguous run of ports on a device sharing (Kind, SpeedMbps, Face).
type PortGroup struct {
	Ports       []store.DevicePort
	StartIdx    int
	EndIdx      int
	Kind        string
	SpeedMbps   int
	Face        string
	CabledCount int
}

// Label returns a human-readable run label such as "Ports 1–16" or "Port 1".
func (g PortGroup) Label() string {
	if len(g.Ports) == 0 {
		return "Ports"
	}
	if len(g.Ports) == 1 {
		return g.Ports[0].Name
	}
	return fmt.Sprintf("Ports %d–%d", g.StartIdx, g.EndIdx)
}

// IDsCSV returns comma-separated port IDs for batch group updates.
func (g PortGroup) IDsCSV() string {
	parts := make([]string, len(g.Ports))
	for i, p := range g.Ports {
		parts[i] = strconv.FormatInt(p.ID, 10)
	}
	return strings.Join(parts, ",")
}

// FaceLabel returns a user-friendly side label ("Front", "Rear", or "Passthrough").
func (g PortGroup) FaceLabel() string {
	return FormatPortFaceLabel(g.Face)
}

// FormatPortFaceLabel normalizes a stored port face to UI copy ("Front", "Rear", "Passthrough").
func FormatPortFaceLabel(face string) string {
	switch face {
	case "rear":
		return "Rear"
	case "both":
		return "Passthrough"
	default:
		return "Front"
	}
}

// IsPresetPortSpeed reports whether mbps is present in the standard port speed dropdown options.
func IsPresetPortSpeed(mbps int) bool {
	switch mbps {
	case 0, 100, 1000, 2500, 5000, 10000, 25000, 40000, 50000, 100000:
		return true
	default:
		return false
	}
}

// namesIncrementByOne reports whether b is the immediate +1 numbered successor of a
// sharing identical surrounding text — e.g. "Port 1" -> "Port 2", "Port 1 (2.5G)" -> "Port 2 (2.5G)",
// "SFP+ 25 (10G)" -> "SFP+ 26 (10G)", "SFP28 1" -> "SFP28 2", "K01" -> "K02" — while rejecting
// gaps ("eth0" -> "eth10") and distinct names ("WAN" -> "LAN").
func namesIncrementByOne(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" || a == b {
		return false
	}
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	aStart, bStart := pre, pre
	for aStart > 0 && a[aStart-1] >= '0' && a[aStart-1] <= '9' {
		aStart--
		bStart--
	}
	aEnd, bEnd := len(a)-suf, len(b)-suf
	for aEnd < len(a) && a[aEnd] >= '0' && a[aEnd] <= '9' && bEnd < len(b) && b[bEnd] >= '0' && b[bEnd] <= '9' {
		aEnd++
		bEnd++
	}
	if a[:aStart] != b[:bStart] || a[aEnd:] != b[bEnd:] {
		return false
	}
	aNumStr, bNumStr := a[aStart:aEnd], b[bStart:bEnd]
	if aNumStr == "" || bNumStr == "" {
		return false
	}
	for i := 0; i < len(aNumStr); i++ {
		if aNumStr[i] < '0' || aNumStr[i] > '9' {
			return false
		}
	}
	for i := 0; i < len(bNumStr); i++ {
		if bNumStr[i] < '0' || bNumStr[i] > '9' {
			return false
		}
	}
	na, errA := strconv.Atoi(aNumStr)
	nb, errB := strconv.Atoi(bNumStr)
	return errA == nil && errB == nil && nb == na+1
}

// GroupConsecutivePorts compresses a device's sorted ports into contiguous runs sharing (Kind, SpeedMbps, Face)
// and a contiguous sequential naming series so gaps (e.g. 1,2,5,6 or eth0,eth10) and custom names stay cleanly separated.
func GroupConsecutivePorts(ports []store.DevicePort, cabled map[int64]bool) []PortGroup {
	if len(ports) == 0 {
		return nil
	}
	var groups []PortGroup
	for _, p := range ports {
		kind := store.NormalizePortKind(p.Kind)
		face := p.Face
		if face != "rear" && face != "both" {
			face = "front"
		}
		isCabled := cabled[p.ID]
		if len(groups) > 0 {
			last := &groups[len(groups)-1]
			prev := last.Ports[len(last.Ports)-1]
			if p.PortIdx == last.EndIdx+1 && last.Kind == kind && last.SpeedMbps == p.SpeedMbps && last.Face == face && namesIncrementByOne(prev.Name, p.Name) {
				last.Ports = append(last.Ports, p)
				last.EndIdx = p.PortIdx
				if isCabled {
					last.CabledCount++
				}
				continue
			}
		}
		cnt := 0
		if isCabled {
			cnt = 1
		}
		groups = append(groups, PortGroup{
			Ports:       []store.DevicePort{p},
			StartIdx:    p.PortIdx,
			EndIdx:      p.PortIdx,
			Kind:        kind,
			SpeedMbps:   p.SpeedMbps,
			Face:        face,
			CabledCount: cnt,
		})
	}
	return groups
}

// ComputeRackPortCapacity computes total ports, free ports, and free-port breakdown by speed tier.
func ComputeRackPortCapacity(portsByDev map[int64][]store.DevicePort, cables []store.Cable) (totalPorts, freePorts int, bySpeed []PortSpeedCount) {
	cabledPort := make(map[int64]bool, len(cables)*2)
	for _, c := range cables {
		cabledPort[c.PortAID] = true
		cabledPort[c.PortBID] = true
	}
	buckets := make(map[int]*PortSpeedCount)
	for _, list := range portsByDev {
		for _, p := range list {
			if p.Kind == "power" || p.Kind == "console" || p.Kind == "keystone" {
				continue
			}
			totalPorts++
			free := !cabledPort[p.ID]
			if free {
				freePorts++
			}
			spd := p.SpeedMbps
			if spd <= 0 {
				spd = store.DefaultSpeedForPortKind(p.Kind)
			}
			if spd <= 0 {
				continue
			}
			b, ok := buckets[spd]
			if !ok {
				b = &PortSpeedCount{Label: FormatPortSpeed(spd), SpeedMbps: spd}
				buckets[spd] = b
			}
			b.Total++
			if free {
				b.Free++
			}
		}
	}
	for _, b := range buckets {
		bySpeed = append(bySpeed, *b)
	}
	slices.SortFunc(bySpeed, func(a, b PortSpeedCount) int {
		return b.SpeedMbps - a.SpeedMbps
	})
	return totalPorts, freePorts, bySpeed
}

// IsResizableDevice reports whether dev should expose quick ±1U height controls in the inspector.
func IsResizableDevice(dev store.Device) bool {
	if dev.IsHosted() {
		return false
	}
	if dev.IsContainer() {
		return true
	}
	// Keep fixed physical UniFi presets at their authentic chassis height.
	if MatchUniFiPreset(dev.Manufacturer, dev.Model, dev.FaceStyle) != "" {
		return false
	}
	return true
}

// RackViewData holds everything needed to render the interactive rack workspace.
type RackViewData struct {
	Rack             store.Rack
	AllRacks         []store.Rack
	Face             string // front | rear | split
	Devices          []store.Device
	ChildrenByParent map[int64][]store.Device
	Rows             []RackRow
	RearRows         []RackRow
	PortsByDev       map[int64][]store.DevicePort
	DrivesByDev      map[int64][]store.DeviceDrive
	Cables           []store.Cable
	SuggestedCables  []SuggestedCable
	Live             store.RackLiveState
	Summary          store.RackSummary
	TotalPorts       int
	FreePorts        int
	FreePortsBySpeed []PortSpeedCount
	Templates        []store.DeviceTemplate
	Integrations     []store.Integration
	LiveDevices      []store.LiveDevice
	HighlightPortID  int64
	OverviewTab      string // overview | cables
	ActionResult     string
	ActionError      string
	WarmingUp        bool
	ReadOnly         bool
	Compact          bool
}

// RackSettingsData backs the right-hand Rack Settings inspector drawer.
type RackSettingsData struct {
	Rack         store.Rack
	Summary      store.RackSummary
	Face         string
	ActionResult string
	ActionError  string
	OOBSync      bool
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
	PortGroups        []PortGroup
	CabledPortIDs     map[int64]bool
	Drives            []store.DeviceDrive
	DrivePools        []string
	LiveDrives        map[string]store.LiveDrive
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
	FleetHost         *FleetRackSummaryData
	ViewFace          string
	ActiveTab         string // overview | ports | drives | devices | outlets | arcus | settings
	WarmingUp         bool
	ActionResult      string
	ActionError       string
}

// PortInspectorData holds details for a clicked port (live client, SFP DOM, PoE & admin controls, cables).
type PortInspectorData struct {
	Rack           store.Rack
	Device         store.Device
	Port           store.DevicePort
	LivePort       *store.LivePort
	FrontCable     *store.Cable
	RearCable      *store.Cable
	ViewFace       string
	CanPowerCycle  bool
	CanTogglePoE   bool
	CanToggleAdmin bool
}

// CableInspectorData holds details for editing or removing a clicked patch cable.
type CableInspectorData struct {
	Rack              store.Rack
	Cable             store.Cable
	Devices           []store.Device
	PortsByDev        map[int64][]store.DevicePort
	OccupiedPortSides map[string]int64 // "portID:side" -> cableID
	ViewFace          string
	ActionResult      string
	ActionError       string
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
	PortASide string `json:"port_a_side"`
	PortBID   int64  `json:"port_b_id"`
	PortBSide string `json:"port_b_side"`
	DeviceAID int64  `json:"device_a_id"`
	DeviceA   string `json:"device_a"`
	PortA     string `json:"port_a"`
	DeviceBID int64  `json:"device_b_id"`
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
		sideA := c.PortASide
		if sideA != "rear" {
			sideA = "front"
		}
		sideB := c.PortBSide
		if sideB != "rear" {
			sideB = "front"
		}
		items = append(items, CableOverlayItem{
			ID:        c.ID,
			PortAID:   c.PortAID,
			PortASide: sideA,
			PortBID:   c.PortBID,
			PortBSide: sideB,
			DeviceAID: c.DeviceAID,
			DeviceA:   c.DeviceAName,
			PortA:     c.PortAName,
			DeviceBID: c.DeviceBID,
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
	Live          bool     `json:"live"`
	Up            bool     `json:"up"`
	AdminDisabled bool     `json:"admin_disabled,omitempty"`
	Speed         int      `json:"speed"`
	RatedSpeed    int      `json:"rated_speed,omitempty"`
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
		RatedSpeed: p.SpeedMbps,
		PoEEnabled: p.PoECapable,
		VLAN:       p.VLANTag,
	}
	if lp != nil {
		m.Live = true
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

// PortRatedClass returns a subtle static border tint for ports with a configured speed when no live link is bound.
func PortRatedClass(p store.DevicePort, lp *store.LivePort) string {
	if lp != nil || p.SpeedMbps <= 0 {
		return ""
	}
	switch {
	case p.SpeedMbps >= 10000:
		return "port-rated-10g"
	case p.SpeedMbps >= 2500:
		return "port-rated-25g"
	case p.SpeedMbps >= 1000:
		return "port-rated-1g"
	default:
		return "port-rated-fe"
	}
}

// FormatPortSpeed formats a port speed in Mbps concisely (e.g. "1G", "2.5G", "10G", "100M").
func FormatPortSpeed(mbps int) string {
	if mbps <= 0 {
		return ""
	}
	switch {
	case mbps >= 1000 && mbps%1000 == 0:
		return fmt.Sprintf("%dG", mbps/1000)
	case mbps >= 1000:
		return fmt.Sprintf("%.1fG", float64(mbps)/1000.0)
	default:
		return fmt.Sprintf("%dM", mbps)
	}
}

// FormatCableType formats a cable type code into a clean human-readable label.
func FormatCableType(ct string) string {
	switch strings.ToLower(strings.TrimSpace(ct)) {
	case "cat5e":
		return "Cat5e"
	case "cat6":
		return "Cat6"
	case "cat6a":
		return "Cat6a"
	case "dac":
		return "10G DAC"
	case "fiber_om4":
		return "Fiber OM4"
	case "fiber_os2":
		return "Fiber OS2"
	case "coax":
		return "Coax"
	case "power":
		return "Power"
	case "console":
		return "Console"
	case "other":
		return "Other"
	default:
		return strings.ToUpper(strings.ReplaceAll(ct, "_", " "))
	}
}

// FormatPortKind returns a human-readable connector label ("RJ45", "SFP+", "SFP28", "QSFP", ...).
func FormatPortKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "sfp":
		return "SFP"
	case "sfp_plus", "sfp+":
		return "SFP+"
	case "sfp28":
		return "SFP28"
	case "qsfp":
		return "QSFP"
	case "power":
		return "Power"
	case "console":
		return "Console"
	case "keystone":
		return "Keystone"
	default:
		return "RJ45"
	}
}

// ResolvedDeviceDrives returns persisted drives if present, otherwise falls back to live-discovered drives.
func ResolvedDeviceDrives(persisted []store.DeviceDrive, live []store.LiveDrive) []store.DeviceDrive {
	if len(persisted) > 0 {
		return persisted
	}
	if len(live) == 0 {
		return nil
	}
	out := make([]store.DeviceDrive, 0, len(live))
	for i, ld := range live {
		slot := ld.SlotIdx
		if slot <= 0 {
			slot = i + 1
		}
		out = append(out, store.DeviceDrive{
			SlotIdx:   slot,
			Name:      ld.Name,
			DriveType: store.NormalizeDriveType(ld.DriveType),
			Model:     ld.Model,
			Serial:    ld.Serial,
			Interface: ld.Interface,
			SizeBytes: ld.SizeBytes,
			RPM:       ld.RPM,
			Pool:      ld.Pool,
			Source:    "auto",
		})
	}
	return out
}

// LiveDriveMap indexes live drives by block device name for fast tooltip/health lookup.
func LiveDriveMap(live []store.LiveDrive) map[string]store.LiveDrive {
	if len(live) == 0 {
		return nil
	}
	m := make(map[string]store.LiveDrive, len(live))
	for _, d := range live {
		m[d.Name] = d
	}
	return m
}

// DriveTypeLabel formats a canonical drive_type into a short display tag ("NVMe", "SSD", "HDD", "Disk").
func DriveTypeLabel(dt string) string {
	switch store.NormalizeDriveType(dt) {
	case "nvme":
		return "NVMe"
	case "ssd":
		return "SSD"
	case "hdd":
		return "HDD"
	default:
		return "Disk"
	}
}

// FormatDriveCapacity formats a physical disk size in SI units (TB / GB) matching hardware labels.
func FormatDriveCapacity(b int64) string {
	if b <= 0 {
		return ""
	}
	f := float64(b)
	switch {
	case f >= 1e12:
		tb := f / 1e12
		if tb >= 10 || math.Abs(tb-math.Round(tb)) < 0.05 {
			return fmt.Sprintf("%.0f TB", tb)
		}
		return fmt.Sprintf("%.1f TB", tb)
	case f >= 1e9:
		gb := f / 1e9
		return fmt.Sprintf("%.0f GB", gb)
	default:
		return fmt.Sprintf("%.0f MB", f/1e6)
	}
}

// DriveSummaryText summarizes a device's drives by type and total raw capacity (e.g. "2 NVMe · 6 HDD · 52 TB").
func DriveSummaryText(drives []store.DeviceDrive) string {
	if len(drives) == 0 {
		return ""
	}
	var nvmeCnt, ssdCnt, hddCnt, otherCnt int
	var totalBytes int64
	for _, d := range drives {
		totalBytes += d.SizeBytes
		switch store.NormalizeDriveType(d.DriveType) {
		case "nvme":
			nvmeCnt++
		case "ssd":
			ssdCnt++
		case "hdd":
			hddCnt++
		default:
			otherCnt++
		}
	}
	var parts []string
	if nvmeCnt > 0 {
		parts = append(parts, fmt.Sprintf("%d NVMe", nvmeCnt))
	}
	if ssdCnt > 0 {
		parts = append(parts, fmt.Sprintf("%d SSD", ssdCnt))
	}
	if hddCnt > 0 {
		parts = append(parts, fmt.Sprintf("%d HDD", hddCnt))
	}
	if otherCnt > 0 {
		parts = append(parts, fmt.Sprintf("%d Disk", otherCnt))
	}
	if capStr := FormatDriveCapacity(totalBytes); capStr != "" {
		parts = append(parts, capStr)
	}
	return strings.Join(parts, " · ")
}

// DriveBayClass returns the CSS modifier classes for a typed drive bay sled on a rack faceplate.
func DriveBayClass(d store.DeviceDrive, live *store.LiveDrive) string {
	cls := "drive-bay drive-bay-" + store.NormalizeDriveType(d.DriveType)
	if live != nil {
		switch live.Health {
		case "failed":
			cls += " drive-health-failed"
		case "degraded":
			cls += " drive-health-degraded"
		}
	}
	return cls
}

// DriveHoverTitle builds a concise hover tooltip describing a physical drive bay.
func DriveHoverTitle(d store.DeviceDrive, live *store.LiveDrive) string {
	var parts []string
	if d.Name != "" {
		parts = append(parts, d.Name)
	}
	typeStr := DriveTypeLabel(d.DriveType)
	if d.RPM > 0 {
		typeStr += fmt.Sprintf(" (%d RPM)", d.RPM)
	}
	parts = append(parts, typeStr)
	if capStr := FormatDriveCapacity(d.SizeBytes); capStr != "" {
		parts = append(parts, capStr)
	}
	if d.Model != "" {
		parts = append(parts, d.Model)
	}
	if d.Pool != "" {
		parts = append(parts, "pool: "+d.Pool)
	}
	if live != nil {
		if live.TempC > 0 {
			parts = append(parts, fmt.Sprintf("%.0f°C", live.TempC))
		}
		if live.Health != "" && live.Health != "unknown" {
			parts = append(parts, live.Health)
		}
	}
	return strings.Join(parts, " · ")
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

// rackDOMID returns a stable, face-scoped element id for a Rack Studio
// device, hosted child, port, or empty slot, so htmx morph swaps keep each
// element (and its client-only data-ui-* state) matched to the same object.
func rackDOMID(kind, face string, id int64) string {
	return fmt.Sprintf("rk-%s-%s-%d", face, kind, id)
}
