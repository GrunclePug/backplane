package server

import (
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/store"
)

// The JSON of /api/v1. These types name every field that leaves Backplane, so that a new column never
// shows up here by itself. testdata/api_v1.json holds the fields as a test sees them.

// apiList wraps a list, so that something can be added next to it.
type apiList[T any] struct {
	Items []T `json:"items"`
}

// apiEach converts a list. The result is never nil, which JSON would show as null.
func apiEach[T, U any](in []T, convert func(T) U) []U {
	out := make([]U, 0, len(in))
	for _, v := range in {
		out = append(out, convert(v))
	}
	return out
}

type apiRack struct {
	ID            int64          `json:"id"`
	Name          string         `json:"name"`
	Site          string         `json:"site"`
	Location      string         `json:"location"`
	Mode          string         `json:"mode"` // live, blueprint
	UHeight       int            `json:"u_height"`
	Numbering     string         `json:"numbering"` // bottom_up, top_down
	DepthMM       int            `json:"depth_mm"`
	PowerBudgetW  int            `json:"power_budget_w"`
	WeightLimitKG float64        `json:"weight_limit_kg"`
	Notes         string         `json:"notes"`
	Summary       apiRackSummary `json:"summary"`
}

type apiRackSummary struct {
	Devices         int     `json:"devices"`
	Cables          int     `json:"cables"`
	UsedU           int     `json:"used_u"`
	FreeU           int     `json:"free_u"`
	LargestFreeRunU int     `json:"largest_free_run_u"`
	RatedW          int     `json:"rated_w"`
	WeightKG        float64 `json:"weight_kg"`
	Online          int     `json:"online"`
	Offline         int     `json:"offline"` // or degraded
	Stale           int     `json:"stale"`   // no news for a while
}

type apiRackDetail struct {
	apiRack
	Devices []apiDevice `json:"devices"`
	Cables  []apiCable  `json:"cables"`
}

type apiDevice struct {
	ID           int64      `json:"id"`
	RackID       int64      `json:"rack_id"`
	ParentID     *int64     `json:"parent_id"` // the shelf or monitor it stands on
	Name         string     `json:"name"`
	Manufacturer string     `json:"manufacturer"`
	Model        string     `json:"model"`
	Category     string     `json:"category"`
	UPosition    int        `json:"u_position"`
	UHeight      int        `json:"u_height"`
	Face         string     `json:"face"` // front, rear, full
	RatedW       int        `json:"rated_w"`
	WeightKG     float64    `json:"weight_kg"`
	MgmtIP       string     `json:"mgmt_ip"`
	MgmtURL      string     `json:"mgmt_url"`
	MAC          string     `json:"mac"`
	Serial       string     `json:"serial"`
	Notes        string     `json:"notes"`
	Live         *apiLive   `json:"live"`            // null when no integration reports it
	Ports        []apiPort  `json:"ports,omitzero"`  // only in a rack
	Drives       []apiDrive `json:"drives,omitzero"` // only in a rack
}

type apiLive struct {
	State           string    `json:"state"` // online, offline, adopting, degraded, unknown, stale
	IP              string    `json:"ip"`
	Firmware        string    `json:"firmware"`
	UpdateAvailable bool      `json:"update_available"`
	UptimeSec       int64     `json:"uptime_sec"`
	CPUPct          float64   `json:"cpu_pct"`
	MemPct          float64   `json:"mem_pct"`
	TempC           float64   `json:"temp_c"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type apiPort struct {
	ID        int64  `json:"id"`
	Number    int    `json:"number"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Face      string `json:"face"`       // front, rear, both
	SpeedMbps int    `json:"speed_mbps"` // 0 when unknown
	PoE       bool   `json:"poe"`
	VLAN      string `json:"vlan"`
	Notes     string `json:"notes"`
}

type apiDrive struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"` // nvme, ssd, hdd, disk
	Model     string `json:"model"`
	Serial    string `json:"serial"`
	SizeBytes int64  `json:"size_bytes"`
	Pool      string `json:"pool"`
}

type apiCable struct {
	ID      int64       `json:"id"`
	A       apiCableEnd `json:"a"`
	B       apiCableEnd `json:"b"`
	Kind    string      `json:"kind"`
	Color   string      `json:"color"`
	LengthM float64     `json:"length_m"`
	Label   string      `json:"label"`
	Notes   string      `json:"notes"`
}

type apiCableEnd struct {
	DeviceID int64  `json:"device_id"`
	Device   string `json:"device"`
	PortID   int64  `json:"port_id"`
	Port     string `json:"port"`
	Side     string `json:"side"` // front, rear
}

type apiNetwork struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Site        string `json:"site"`
	CIDR        string `json:"cidr"`
	VLAN        int    `json:"vlan"`
	Gateway     string `json:"gateway"`
	DNS         string `json:"dns"`
	Description string `json:"description"`
	Allocated   int    `json:"allocated"`
	Usable      int    `json:"usable"`
}

type apiNetworkDetail struct {
	apiNetwork
	Addresses []apiAddress `json:"addresses"`
}

type apiAddress struct {
	ID               int64      `json:"id"`
	IP               string     `json:"ip"`
	Hostname         string     `json:"hostname"`
	MAC              string     `json:"mac"`
	Status           string     `json:"status"` // static, dhcp, reserved, discovered
	DeviceID         *int64     `json:"device_id"`
	Device           string     `json:"device"`
	Notes            string     `json:"notes"`
	ConflictMAC      string     `json:"conflict_mac"`
	ConflictHostname string     `json:"conflict_hostname"`
	LastSeenAt       *time.Time `json:"last_seen_at"`
}

type apiProbe struct {
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	Group        string     `json:"group"`
	Kind         string     `json:"kind"`   // icmp, tcp, http
	Target       string     `json:"target"` // of a URL only the scheme and host, as in alerts
	Enabled      bool       `json:"enabled"`
	IntervalSec  int        `json:"interval_sec"`
	DeviceID     *int64     `json:"device_id"`
	Device       string     `json:"device"`
	Status       string     `json:"status"` // up, down, degraded, unknown
	RTTMS        float64    `json:"rtt_ms"`
	LossPct      float64    `json:"loss_pct"`
	Error        string     `json:"error"`
	Uptime24hPct float64    `json:"uptime_24h_pct"`
	CheckedAt    *time.Time `json:"checked_at"`
}

type apiIncident struct {
	ID           int64     `json:"id"`
	Severity     string    `json:"severity"` // info, warning, critical
	Source       string    `json:"source"`
	Title        string    `json:"title"`
	Message      string    `json:"message"`
	Acknowledged bool      `json:"acknowledged"`
	OpenedAt     time.Time `json:"opened_at"`
}

type apiIntegration struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	Site       string     `json:"site"`
	Enabled    bool       `json:"enabled"`
	LastSyncAt *time.Time `json:"last_sync_at"`
	Error      string     `json:"error"`
}

type apiMachine struct {
	ID              int64      `json:"id"`
	Name            string     `json:"name"`
	Address         string     `json:"address"`
	Tags            []string   `json:"tags"`
	Notes           string     `json:"notes"`
	DeviceID        *int64     `json:"device_id"`
	RackID          *int64     `json:"rack_id"`
	Enabled         bool       `json:"enabled"`
	RemoteApply     bool       `json:"remote_apply"`
	NightlyUpdates  bool       `json:"nightly_updates"`
	NightlyRestarts bool       `json:"nightly_restarts"`
	State           string     `json:"state"`     // reconcile, updating, offline, error, dirty, ready, review, restart, clean, unchecked, readonly, disabled
	Summary         string     `json:"summary"`   // the line on the home page, for people to read
	NeedsYou        bool       `json:"needs_you"` // something waits for its owner
	Updates         apiUpdates `json:"updates"`
	CheckedAt       *time.Time `json:"checked_at"`
	Reachable       bool       `json:"reachable"`
	Error           string     `json:"error"`
	OS              string     `json:"os"`
	ArcusVersion    string     `json:"arcus_version"`
	TendVersion     string     `json:"tend_version"`
	ActiveJob       *apiJob    `json:"active_job"`
}

// apiUpdates counts what the last check found.
type apiUpdates struct {
	Packages        int  `json:"packages"`
	PackagesMajor   int  `json:"packages_major"`
	AURToReview     int  `json:"aur_to_review"`
	DotfilesBehind  int  `json:"dotfiles_behind"`
	SetupSteps      int  `json:"setup_steps"`
	SetupReview     bool `json:"setup_needs_review"`
	ServicesPending int  `json:"services_to_restart"`
	RebootRequired  bool `json:"reboot_required"`
	DoctorIssues    int  `json:"doctor_issues"`
}

type apiMachineDetail struct {
	apiMachine
	Jobs []apiJob `json:"jobs"` // newest first, without finished checks that nobody clicked
}

type apiJob struct {
	ID         int64      `json:"id"`
	MachineID  int64      `json:"machine_id"`
	Machine    string     `json:"machine"`
	Kind       string     `json:"kind"`       // status is a check
	Status     string     `json:"status"`     // queued, running, succeeded, failed, cancelled, outcome_unknown
	StartedBy  string     `json:"started_by"` // user, poller, schedule, or api: and the name of a token
	Error      string     `json:"error"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

type apiJobDetail struct {
	apiJob
	Plan *apiPlan `json:"plan"` // of a preview that succeeded
}

// apiPlan is what arcus would do.
type apiPlan struct {
	NeedsReview   bool      `json:"needs_review"`
	ReviewReasons []string  `json:"review_reasons"`
	Steps         []apiStep `json:"steps"`
	Diffs         []apiDiff `json:"diffs"`
	Notes         []string  `json:"notes"`
}

type apiStep struct {
	Stage       string   `json:"stage"`
	Op          string   `json:"op"`
	Module      string   `json:"module"`
	Root        bool     `json:"root"`
	Names       []string `json:"names"`
	Description string   `json:"description"`
}

type apiDiff struct {
	Path   string `json:"path"`
	Status string `json:"status"` // diff, omitted_private, omitted_binary, truncated, unavailable
	Diff   string `json:"diff"`
}

func newAPIRack(r store.Rack, sum store.RackSummary, devices []apiDevice) apiRack {
	out := apiRack{
		ID: r.ID, Name: r.Name, Site: r.SiteName, Location: r.Location, Mode: r.Mode, UHeight: r.UHeight,
		Numbering: r.Numbering, DepthMM: r.DepthMM, PowerBudgetW: r.PowerBudgetW, WeightLimitKG: r.WeightLimitKG, Notes: r.Notes,
		Summary: apiRackSummary{
			Devices: sum.DeviceCount, Cables: sum.CableCount, UsedU: sum.UsedU, FreeU: sum.FreeU, LargestFreeRunU: sum.LargestFreeRunU,
			RatedW: sum.RatedWatts, WeightKG: sum.TotalWeight,
		},
	}
	for _, d := range devices {
		if d.Live == nil {
			continue
		}
		switch d.Live.State {
		case "online":
			out.Summary.Online++
		case "offline", "degraded":
			out.Summary.Offline++
		case "stale":
			out.Summary.Stale++
		}
	}
	return out
}

func newAPIDevices(devices []store.Device, live map[int64]store.LiveDevice) []apiDevice {
	return apiEach(devices, func(d store.Device) apiDevice {
		out := apiDevice{
			ID: d.ID, RackID: d.RackID, ParentID: d.ParentDeviceID, Name: d.Name, Manufacturer: d.Manufacturer, Model: d.Model,
			Category: d.Category, UPosition: d.UPosition, UHeight: d.UHeight, Face: d.Face, RatedW: d.WattageW, WeightKG: d.WeightKG,
			MgmtIP: d.MgmtIP, MgmtURL: store.SafeAddress(d.MgmtURL), MAC: d.MAC, Serial: d.Serial, Notes: d.Notes,
		}
		if l, ok := live[d.ID]; ok {
			out.Live = &apiLive{
				State: l.ShownState(), IP: l.IP, Firmware: l.Firmware, UpdateAvailable: l.UpdateAvailable, UptimeSec: l.UptimeSec,
				CPUPct: l.CPUPct, MemPct: l.MemPct, TempC: l.TempC, UpdatedAt: l.UpdatedAt,
			}
		}
		return out
	})
}

func newAPIPort(p store.DevicePort) apiPort {
	return apiPort{
		ID: p.ID, Number: p.PortIdx, Name: p.Name, Kind: p.Kind, Face: p.Face, SpeedMbps: p.SpeedMbps, PoE: p.PoECapable, VLAN: p.VLANTag, Notes: p.Notes,
	}
}

func newAPIDrive(d store.DeviceDrive) apiDrive {
	return apiDrive{Name: d.Name, Kind: d.DriveType, Model: d.Model, Serial: d.Serial, SizeBytes: d.SizeBytes, Pool: d.Pool}
}

func newAPICable(c store.Cable) apiCable {
	return apiCable{
		ID:   c.ID,
		A:    apiCableEnd{DeviceID: c.DeviceAID, Device: c.DeviceAName, PortID: c.PortAID, Port: c.PortAName, Side: c.PortASide},
		B:    apiCableEnd{DeviceID: c.DeviceBID, Device: c.DeviceBName, PortID: c.PortBID, Port: c.PortBName, Side: c.PortBSide},
		Kind: c.CableType, Color: c.Color, LengthM: c.LengthM, Label: c.Label, Notes: c.Notes,
	}
}

func newAPINetwork(n store.Network) apiNetwork {
	return apiNetwork{
		ID: n.ID, Name: n.Name, Site: n.SiteName, CIDR: n.CIDR, VLAN: n.VLANID, Gateway: n.Gateway, DNS: n.DNS,
		Description: n.Description, Allocated: n.AllocatedCount, Usable: n.UsableCount,
	}
}

func newAPIAddress(a store.IPAllocation) apiAddress {
	return apiAddress{
		ID: a.ID, IP: a.IP, Hostname: a.Hostname, MAC: a.MAC, Status: a.Status, DeviceID: a.DeviceID, Device: a.DeviceName,
		Notes: a.Notes, ConflictMAC: a.ConflictMAC, ConflictHostname: a.ConflictHostname, LastSeenAt: a.LastSeenAt,
	}
}

func newAPIProbe(p store.Probe) apiProbe {
	return apiProbe{
		ID: p.ID, Name: p.Name, Group: p.GroupName, Kind: p.Kind, Target: p.ShownTarget(), Enabled: p.Enabled, IntervalSec: p.IntervalSec,
		DeviceID: p.DeviceID, Device: p.DeviceName, Status: p.LastStatus, RTTMS: p.LastRTTMS, LossPct: p.LastLossPct,
		Error: p.LastError, Uptime24hPct: p.Uptime24hPct, CheckedAt: p.LastCheckedAt,
	}
}

func newAPIIncident(a store.AlertEvent) apiIncident {
	return apiIncident{
		ID: a.ID, Severity: a.Severity, Source: a.Source, Title: a.Title, Message: a.Message, Acknowledged: a.Acknowledged, OpenedAt: a.CreatedAt,
	}
}

func newAPIIntegration(i store.Integration) apiIntegration {
	return apiIntegration{ID: i.ID, Name: i.Name, Kind: i.Kind, Site: i.SiteName, Enabled: i.Enabled, LastSyncAt: i.LastSyncAt, Error: i.LastError}
}

func newAPIMachine(m homeMachine, summary string) apiMachine {
	h, v := m.ManagedHostWithStatus, m.v
	out := apiMachine{
		ID: h.Host.ID, Name: h.Host.Name, Address: h.Host.Address, Tags: orEmpty(h.Host.TagList()), Notes: h.Host.Notes,
		DeviceID: h.Host.DeviceID, RackID: h.Host.RackID, Enabled: h.Host.Enabled, RemoteApply: h.Host.AllowRemoteApply,
		NightlyUpdates: h.Host.AutoUpdateSince != nil, NightlyRestarts: h.Host.AutoRestart, State: v.State, Summary: summary, NeedsYou: v.NeedsHumanAction,
		Updates: apiUpdates{
			Packages: v.PackagesCount, PackagesMajor: v.PackagesMajor, AURToReview: v.AURNeedsReviewCount, DotfilesBehind: v.DotBehind,
			SetupSteps: v.ArcusSteps, SetupReview: setupToReview(v), ServicesPending: len(v.ServicesPending),
			RebootRequired: v.RebootRequired, DoctorIssues: v.DoctorIssues,
		},
	}
	if s := h.Snapshot; s != nil {
		out.CheckedAt, out.Reachable, out.Error, out.OS = &s.CheckedAt, s.Reachable, s.LastError, s.OSBackend
		out.ArcusVersion, out.TendVersion = s.ArcusVersion, s.TendVersion
		if out.OS == "" {
			out.OS = s.TendOSBackend
		}
	}
	if h.ActiveJob != nil {
		job := newAPIJob(*h.ActiveJob)
		out.ActiveJob = &job
	}
	return out
}

func newAPIJob(j store.FleetJob) apiJob {
	// A token has no business with the name that its user signs in with.
	by, problem := j.Actor, j.ErrorText
	switch {
	case by == store.ActorReconciler:
		by = store.ActorPoller
	case by != store.ActorPoller && by != store.ActorSchedule && !store.IsTokenActor(by):
		by = "user"
	}
	if strings.HasPrefix(problem, fleet.CancelledBy) {
		problem = "cancelled"
	}
	return apiJob{
		ID: j.ID, MachineID: j.HostID, Machine: j.HostName, Kind: j.Kind, Status: j.Status, StartedBy: by, Error: problem,
		CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, FinishedAt: j.FinishedAt,
	}
}

func newAPIPlan(p fleet.ArcusPreview) *apiPlan {
	reasons := p.ReviewReasons
	if len(reasons) == 0 {
		reasons = p.InteractiveReasons
	}
	return &apiPlan{
		NeedsReview:   p.RequiresInteractive || len(reasons) > 0,
		ReviewReasons: orEmpty(reasons),
		Steps: apiEach(p.Steps, func(s fleet.StepInfo) apiStep {
			return apiStep{Stage: s.StageName, Op: s.Op, Module: s.Module, Root: s.Root, Names: orEmpty(s.Names), Description: s.Description}
		}),
		Diffs: apiEach(p.Diffs, func(d fleet.DiffEntry) apiDiff { return apiDiff{Path: d.Path, Status: d.Status, Diff: d.Diff} }),
		Notes: orEmpty(p.Notes),
	}
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
