package store

import (
	"slices"
	"strings"
	"time"
)

// User represents an authenticated administrator account.
type User struct {
	ID              int64
	Username        string
	PasswordHash    string
	TOTPSecret      string
	TOTPConfigured  bool
	TOTPEnabled     bool
	TOTPLastStep    int64
	TOTPOnLogin     bool
	TOTPOnUnlock    bool
	TOTPOnFleet     bool
	TOTPOnSensitive bool
	PINHash         string
	PINLen          int
	IdleLockMinutes int
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Effective2FAOnLogin reports whether 2FA is active and required for sign-in.
func (u User) Effective2FAOnLogin() bool { return u.TOTPConfigured && u.TOTPEnabled && u.TOTPOnLogin }

// Effective2FAOnUnlock reports whether 2FA is active and required to unlock an idle session.
func (u User) Effective2FAOnUnlock() bool { return u.TOTPConfigured && u.TOTPEnabled && u.TOTPOnUnlock }

// Effective2FAOnSensitive reports whether 2FA is active and required for sensitive account/backup actions.
func (u User) Effective2FAOnSensitive() bool {
	return u.TOTPConfigured && u.TOTPEnabled && u.TOTPOnSensitive
}

// HasPIN reports whether the user has configured a quick-unlock PIN.
func (u User) HasPIN() bool { return u.PINHash != "" && u.PINLen >= 4 }

// AuthPolicyUpdate carries user-configurable 2FA scope toggles and idle-lock duration.
type AuthPolicyUpdate struct {
	TOTPOnLogin     bool
	TOTPOnUnlock    bool
	TOTPOnFleet     bool
	TOTPOnSensitive bool
	IdleLockMinutes int
}

// Session represents a hashed active browser session.
type Session struct {
	TokenHash         string
	UserID            int64
	Username          string
	TOTPConfigured    bool
	TOTPEnabled       bool
	TOTPOnLogin       bool
	TOTPOnUnlock      bool
	TOTPOnFleet       bool
	TOTPOnSensitive   bool
	HasPIN            bool
	PINLen            int
	IdleLockMinutes   int
	LastActivityAt    time.Time
	LockedAt          *time.Time
	PINFailedAttempts int
	ExpiresAt         time.Time
	CreatedAt         time.Time
	UserAgent         string
	RemoteAddr        string
	IsCurrent         bool
}

const MaxPINLockAttempts = 5

// IsLocked reports whether the session is explicitly locked or has exceeded its idle-lock window.
func (s Session) IsLocked(now time.Time) bool {
	if s.LockedAt != nil {
		return true
	}
	if s.IdleLockMinutes > 0 && !s.LastActivityAt.IsZero() {
		return now.Sub(s.LastActivityAt) >= time.Duration(s.IdleLockMinutes)*time.Minute
	}
	return false
}

// PINLockedOut reports whether too many failed PIN unlock attempts occurred during the current lock.
func (s Session) PINLockedOut() bool {
	return s.PINFailedAttempts >= MaxPINLockAttempts
}

// Effective2FAOnLogin reports whether 2FA is active and required on login.
func (s Session) Effective2FAOnLogin() bool {
	return s.TOTPConfigured && s.TOTPEnabled && s.TOTPOnLogin
}

// Effective2FAOnUnlock reports whether 2FA is active and required to unlock an idle session.
func (s Session) Effective2FAOnUnlock() bool {
	return s.TOTPConfigured && s.TOTPEnabled && s.TOTPOnUnlock
}

// Effective2FAOnFleet reports whether 2FA is active and required for remote fleet mutations.
func (s Session) Effective2FAOnFleet() bool {
	return s.TOTPConfigured && s.TOTPEnabled && s.TOTPOnFleet
}

// Effective2FAOnSensitive reports whether 2FA is active and required for sensitive security/backup actions.
func (s Session) Effective2FAOnSensitive() bool {
	return s.TOTPConfigured && s.TOTPEnabled && s.TOTPOnSensitive
}

// DefaultUnlockMethod returns the preferred unlock control for the lock screen ("totp" | "pin" | "password").
func (s Session) DefaultUnlockMethod() string {
	if s.Effective2FAOnUnlock() {
		return "totp"
	}
	if s.HasPIN && !s.PINLockedOut() {
		return "pin"
	}
	return "password"
}

// AuthChallenge represents a short-lived pending 2FA login or enrollment challenge.
type AuthChallenge struct {
	TokenHash        string
	UserID           int64
	SessionTokenHash string
	Purpose          string // login_2fa | enroll_2fa
	PendingSecret    string
	Attempts         int
	ExpiresAt        time.Time
	RemoteAddr       string
	UserAgent        string
	CreatedAt        time.Time
}

// LoginResult is returned by BeginLogin for either immediate login or a 2FA challenge step.
type LoginResult struct {
	User           User
	SessionToken   string
	ChallengeToken string
	Requires2FA    bool
}

// AuditEntry records a control action or administrative change.
type AuditEntry struct {
	ID         int64
	Actor      string
	Action     string
	TargetType string
	TargetName string
	Detail     string
	Status     string
	CreatedAt  time.Time
}

// Site groups racks, integrations, and networks in a physical location.
type Site struct {
	ID          int64
	Name        string
	Slug        string
	Description string
	CreatedAt   time.Time
}

// Rack models a physical 19-inch equipment rack.
type Rack struct {
	ID            int64
	SiteID        int64
	SiteName      string
	Name          string
	Location      string
	UHeight       int
	WidthMM       int
	DepthMM       int
	PowerBudgetW  int
	WeightLimitKG float64
	Numbering     string // bottom_up | top_down
	Mode          string // live | blueprint
	Notes         string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// NormalizeRackMode returns "blueprint" if mode matches blueprint, otherwise "live".
func NormalizeRackMode(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), "blueprint") {
		return "blueprint"
	}
	return "live"
}

// IsBlueprint reports whether r is a static design/planning rack with live telemetry disabled.
func (r Rack) IsBlueprint() bool {
	return r.Mode == "blueprint"
}

// TemplatePort defines a single physical port on a DeviceTemplate.
type TemplatePort struct {
	Idx       int    `json:"idx"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`                 // rj45, sfp, sfp_plus, sfp28, qsfp, power, console, keystone
	Face      string `json:"face,omitempty"`       // front, rear, both
	SpeedMbps int    `json:"speed_mbps,omitempty"` // 0 = unspecified, e.g. 100, 1000, 2500, 5000, 10000
	PoE       bool   `json:"poe,omitempty"`
}

// DeviceTemplate is a reusable hardware blueprint.
type DeviceTemplate struct {
	ID           int64
	Manufacturer string
	Model        string
	Category     string
	UHeight      int
	DepthMM      int
	WeightKG     float64
	WattageW     int
	FaceStyle    string
	Ports        []TemplatePort
	IsBuiltin    bool
	CreatedAt    time.Time
}

// Device is a piece of hardware mounted in a rack (or hosted inside a shelf/monitor container).
type Device struct {
	ID             int64
	RackID         int64
	ParentDeviceID *int64
	SlotOrder      int
	TemplateID     *int64
	Name           string
	Manufacturer   string
	Model          string
	Category       string
	UPosition      int
	UHeight        int
	Face           string // front, rear, full
	DepthMM        int
	WeightKG       float64
	WattageW       int
	FaceStyle      string
	MgmtIP         string
	MgmtURL        string
	MAC            string
	Serial         string
	Notes          string
	IntegrationID  *int64
	ExternalID     string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// IsContainer reports whether d can host child devices (rack shelves and rack monitors).
func (d Device) IsContainer() bool {
	return d.Category == "shelf" || d.Category == "monitor"
}

// IsHosted reports whether d is mounted on/inside a parent rack shelf or monitor.
func (d Device) IsHosted() bool {
	return d.ParentDeviceID != nil && *d.ParentDeviceID > 0
}

// DevicePort is a physical port belonging to a Device.
type DevicePort struct {
	ID         int64
	DeviceID   int64
	PortIdx    int
	Name       string
	Kind       string
	Face       string // front, rear, both
	SpeedMbps  int    // 0 = unspecified/auto, else rated speed in Mbps (100, 1000, 2500, 5000, 10000, ...)
	PoECapable bool
	VLANTag    string
	Notes      string
}

// Live finds what the device reports about p, by index. Integrations report network ports only, so a power port has
// nothing there, even when a network port that isn't saved has its index.
func (p DevicePort) Live(ports map[int]LivePort) (LivePort, bool) {
	if p.Kind == "power" {
		return LivePort{}, false
	}
	lp, ok := ports[p.PortIdx]
	return lp, ok
}

// HasFace reports whether p is accessible from elevation face ("front" or "rear").
func (p DevicePort) HasFace(face string) bool {
	if face != "rear" {
		face = "front"
	}
	f := p.Face
	if f == "" {
		f = "front"
	}
	return f == "both" || f == face
}

// DeviceDrive is a physical storage drive (NVMe, SSD, HDD) belonging to a server or NAS device.
type DeviceDrive struct {
	ID        int64
	DeviceID  int64
	SlotIdx   int
	Name      string // e.g. nvme0n1, sda
	DriveType string // nvme, ssd, hdd, disk
	Model     string
	Serial    string
	Interface string // NVMe, SATA, SAS, USB
	SizeBytes int64
	RPM       int
	Pool      string
	Source    string // auto | manual
}

// Cable connects two DevicePorts within a rack.
type Cable struct {
	ID          int64
	RackID      int64
	PortAID     int64
	PortASide   string // front, rear
	PortBID     int64
	PortBSide   string // front, rear
	DeviceAID   int64
	DeviceAName string
	PortAName   string
	PortAIdx    int
	DeviceBID   int64
	DeviceBName string
	PortBName   string
	PortBIdx    int
	CableType   string
	Color       string
	LengthM     float64
	Label       string
	Notes       string
	CreatedAt   time.Time
}

// RackSummary holds computed capacity and telemetry rollups for a rack.
type RackSummary struct {
	UsedU           int
	FreeU           int
	LargestFreeRunU int
	DeviceCount     int
	BoundCount      int
	CableCount      int
	RatedWatts      int
	LivePoEWatts    float64
	PoEWattsKnown   bool
	LoadWatts       float64 // measured by the PDUs, plugs or UPSes of the rack
	LoadKnown       bool
	TotalWeight     float64
	OnlineCount     int
	OfflineCount    int
	StaleCount      int
}

// Integration holds credentials and polling metadata for an external system.
type Integration struct {
	ID              int64
	SiteID          int64
	SiteName        string
	Name            string
	Kind            string // unifi, proxmox, truenas, prometheus, snmp, pihole, demo
	BaseURL         string
	SiteRef         string
	APIKey          string
	Username        string
	LocalUsername   string
	LocalPassword   string
	InsecureTLS     bool
	Enabled         bool
	PollIntervalSec int
	LastSyncAt      *time.Time
	LastError       string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// LiveDevice is a normalized live telemetry snapshot of an external device/host.
type LiveDevice struct {
	IntegrationID   int64
	SiteID          int64
	ExternalID      string
	Name            string
	Model           string
	Kind            string
	ProductLine     string // gateway, switch, ap, pdu, plug, server, nas
	MAC             string
	IP              string
	State           string // online, offline, adopting, degraded, unknown
	Firmware        string
	UpdateAvailable bool
	Locating        bool
	ConsoleURL      string
	UptimeSec       int64
	CPUPct          float64
	MemPct          float64
	TempC           float64
	FanPct          int
	ClientsCount    int
	PoETotalW       float64
	PoEWattsKnown   bool
	LoadW           float64 // what the things plugged into a PDU, plug or UPS draw from it
	LoadKnown       bool
	UplinkTxBps     int64
	UplinkRxBps     int64
	Capabilities    []string
	Stale           bool
	OutletsUnread   bool // it may have outlets, but the account that reads them hasn't worked since the start
	PartialError    string
	UpdatedAt       time.Time
}

// ShownState is the state to display. Once the source stops answering, the last known
// state is history, not status.
func (d LiveDevice) ShownState() string {
	if d.Stale {
		return "stale"
	}
	return d.State
}

// HasCapability reports whether d advertises the named vendor-neutral capability.
func (d LiveDevice) HasCapability(capName string) bool {
	for _, c := range d.Capabilities {
		if c == capName {
			return true
		}
	}
	return false
}

// LivePort is a normalized live snapshot of a physical switch/gateway port.
type LivePort struct {
	IntegrationID       int64
	DeviceExternalID    string
	PortIdx             int
	Name                string
	NameIsID            bool // PortIdx is only the port's place in a sorted list, so Name identifies it
	Connector           string
	State               string // UP, DOWN
	AdminDisabled       bool
	FullDuplex          bool
	SpeedMbps           int
	MaxSpeedMbps        int
	PoEEnabled          bool
	PoEActive           bool
	PoEMode             string // auto, off, pasv24, ...
	PoEPowerW           float64
	PoEWattsKnown       bool
	PoEStandard         string
	CanTogglePoE        bool
	CanToggleAdmin      bool
	TxBps               int64
	RxBps               int64
	VLAN                string
	NativeNetwork       string
	SFPPresent          bool
	SFPVendor           string
	SFPPart             string
	SFPTempC            float64
	SFPRxDBm            float64
	SFPTxDBm            float64
	SFPCompliance       string
	LLDPNeighborName    string
	LLDPNeighborMAC     string
	LLDPNeighborPort    string
	NeighborSeen        time.Time // when the neighbour was last reported, if the latest poll couldn't ask for it
	ConnectedClientName string
	ConnectedClientIP   string
	ConnectedClientMAC  string
	ConnectedClients    []LiveClient
	UpdatedAt           time.Time
}

// LiveOutlet is a normalized live snapshot of a controllable AC power outlet
// (e.g. UniFi USP-Plug, USP-Strip, USP-PDU-Pro, or SNMP/NUT smart PDUs).
type LiveOutlet struct {
	IntegrationID    int64
	DeviceExternalID string
	Index            int
	Name             string
	RelayState       bool
	CycleEnabled     bool
	HasMetering      bool
	PowerW           float64
	CurrentA         float64
	VoltageV         float64
	CanCycle         bool
	CanToggle        bool
	LastSeen         time.Time // when it was last reported, if the latest poll couldn't ask for it
	UpdatedAt        time.Time
}

// LiveRadio is a normalized live snapshot of a wireless access point radio band.
type LiveRadio struct {
	IntegrationID    int64
	DeviceExternalID string
	Band             string // 2.4 GHz, 5 GHz, 6 GHz
	Channel          int
	WidthMHz         int
	TxPowerDBm       int
	UtilizationPct   int
	ClientsCount     int
	UpdatedAt        time.Time
}

// LiveWLAN is a normalized wireless SSID broadcast configured on a network controller.
type LiveWLAN struct {
	IntegrationID int64
	SiteID        int64
	ID            string
	Name          string
	Enabled       bool
	Security      string
	Bands         string
	VLAN          string
	ClientsCount  int
	UpdatedAt     time.Time
}

// LiveWAN is a normalized WAN / ISP uplink status snapshot.
type LiveWAN struct {
	IntegrationID int64
	SiteID        int64
	Name          string
	Interface     string
	Status        string // up, down, failover
	IP            string
	Gateway       string
	ISP           string
	LatencyMS     float64
	TxBps         int64
	RxBps         int64
	UptimePct     float64
	UpdatedAt     time.Time
}

// LiveNetwork is a VLAN / subnet definition discovered from a network controller for IPAM sync.
type LiveNetwork struct {
	IntegrationID int64
	SiteID        int64
	ExternalID    string
	Name          string
	CIDR          string
	VLANID        int
	Gateway       string
	DNS           string
	Purpose       string
	Enabled       bool
}

// DiscoveredLink is a vendor-neutral L2 neighbor link discovered via LLDP or uplink telemetry.
type DiscoveredLink struct {
	IntegrationID int64
	DeviceAExtID  string
	PortAIdx      int
	DeviceBExtID  string
	PortBIdx      int
	SpeedMbps     int
	Source        string    // lldp, uplink
	LastSeen      time.Time // when it was last reported, if the latest poll couldn't ask for it
}

// LiveClient is a discovered wired/wireless client from a network controller.
type LiveClient struct {
	IntegrationID  int64
	SiteID         int64
	ClientID       string
	Name           string
	Hostname       string
	MAC            string
	IP             string
	FixedIP        string
	ConnectionType string
	UplinkDeviceID string
	UplinkPortIdx  int
	VLAN           string
	NetworkName    string
	SSID           string
	SignalDBm      int
	Channel        int
	RadioBand      string
	UptimeSec      int64
	TxBps          int64
	RxBps          int64
	IsBlocked      bool
	CanReconnect   bool
	CanBlock       bool
	LastSeen       time.Time // when it was last reported, if the latest poll couldn't ask for it
	PortSeen       time.Time // the same for the port it is on
	UpdatedAt      time.Time
}

// LiveDNSRecord is a name that a local DNS server answers by itself.
type LiveDNSRecord struct {
	IntegrationID int64
	SiteID        int64
	Name          string // in lower case, as the server has it: "nas" or "nas.home.arpa"
	Type          string // A, AAAA, CNAME
	Value         string // an address, or the name a CNAME leads to
	Domain        string // the server's own domain, which its short names belong to
}

// LiveLease is an address that a DHCP server has given out.
type LiveLease struct {
	IntegrationID int64
	SiteID        int64
	IP            string
	MAC           string // empty when the server doesn't know it, as with DHCPv6
	Hostname      string
	Expires       time.Time // zero for a lease without an end
}

// Over reports whether the lease has run out.
func (l LiveLease) Over() bool {
	return !l.Expires.IsZero() && l.Expires.Before(time.Now())
}

// LiveGuest is a Proxmox VM or LXC container running on a host node.
type LiveGuest struct {
	IntegrationID int64
	SiteID        int64
	NodeName      string
	GuestType     string // qemu, lxc
	VMID          int
	Name          string
	Status        string // running, stopped, paused
	CPUPct        float64
	MemUsedBytes  int64
	MemMaxBytes   int64
	UptimeSec     int64
	IP            string
	Stale         bool // from before the integration stopped answering
	UpdatedAt     time.Time
}

// GuestRef names a virtual machine or container. Its VMID is unique in a cluster and stays the
// same when it moves to another node.
type GuestRef struct {
	IntegrationID int64
	VMID          int
}

// Ref returns the name that a link to the guest is stored under.
func (g LiveGuest) Ref() GuestRef { return GuestRef{g.IntegrationID, g.VMID} }

// LiveContainer is a container on a host, whatever runs it there.
type LiveContainer struct {
	IntegrationID    int64
	DeviceExternalID string
	Host             string // the name of the host
	Name             string
	Project          string // the app or Compose project it belongs to
	Image            string
	State            string   // running, starting (not healthy yet), unhealthy, paused, restarting, created, exited, killed, crashed
	Since            string   // how long it has been running or stopped, like "3 days", if known
	Ports            []string // published on the host, ready to show: "443", "8080 → 80", "53/udp"
	Stale            bool
}

// ShownState is the state to display, like LiveDevice.ShownState.
func (c LiveContainer) ShownState() string {
	if c.Stale {
		return "stale"
	}
	return c.State
}

// LivePool is a TrueNAS ZFS storage pool status snapshot.
type LivePool struct {
	IntegrationID int64
	PoolName      string
	Status        string
	Healthy       bool
	UsedBytes     int64
	TotalBytes    int64
	Detail        string // the source's own explanation of the pool's state
	UpdatedAt     time.Time
}

// OK reports whether the pool is both online and free of errors.
func (p LivePool) OK() bool {
	return p.Healthy && strings.EqualFold(p.Status, "ONLINE")
}

// Label is the state to show for the pool. ZFS keeps reporting ONLINE for a pool whose
// data is damaged, so that case needs its own word.
func (p LivePool) Label() string {
	if !p.Healthy && strings.EqualFold(p.Status, "ONLINE") {
		return "ERRORS"
	}
	return p.Status
}

// LiveAlert is an active alert raised by the monitored system itself.
type LiveAlert struct {
	ID       string // stable across polls while the alert is active
	Severity string // warning, critical
	Text     string
}

// LiveDrive is a normalized live snapshot of a physical storage drive on a server or NAS.
type LiveDrive struct {
	IntegrationID    int64
	DeviceExternalID string
	SlotIdx          int
	Name             string // e.g. nvme0n1, sda
	DriveType        string // nvme, ssd, hdd, disk
	Model            string
	Serial           string
	Interface        string // NVMe, SATA, SAS, USB
	SizeBytes        int64
	RPM              int
	TempC            float64
	Health           string // healthy, degraded, failed, unknown
	Pool             string
	UpdatedAt        time.Time
}

// Network models a subnet / VLAN in IPAM.
type Network struct {
	ID             int64
	SiteID         int64
	SiteName       string
	Name           string
	CIDR           string
	VLANID         int
	Gateway        string
	DNS            string
	Description    string
	AllocatedCount int
	UsableCount    int
	CreatedAt      time.Time
}

// IPAllocation maps a single IP address inside a Network.
type IPAllocation struct {
	ID               int64
	NetworkID        int64
	IP               string
	Hostname         string
	MAC              string
	Status           string // static, dhcp, reserved, discovered
	DeviceID         *int64
	DeviceName       string
	Notes            string
	ConflictMAC      string
	ConflictHostname string
	LastSeenAt       *time.Time
	CreatedAt        time.Time
}

// Probe defines an ICMP, TCP, or HTTP health check.
type Probe struct {
	ID                  int64
	Name                string
	GroupName           string
	Kind                string // icmp, tcp, http
	Target              string
	IntervalSec         int
	TimeoutMS           int
	ExpectedStatus      int
	InsecureTLS         bool
	FailThreshold       int
	ConsecutiveFailures int
	DeviceID            *int64
	DeviceName          string
	BlueprintRack       bool
	Enabled             bool
	LastStatus          string // up, down, degraded, unknown
	LastRTTMS           float64
	LastLossPct         float64
	LastError           string
	LastCheckedAt       *time.Time
	Uptime24hPct        float64
	CreatedAt           time.Time
}

// ProbeResult is a historical check sample for sparklines and uptime calculation.
type ProbeResult struct {
	ID        int64
	ProbeID   int64
	Status    string
	RTTMS     float64
	LossPct   float64
	Error     string
	CheckedAt time.Time
}

// AlertWebhook configures an outbound notification target.
type AlertWebhook struct {
	ID        int64
	Name      string
	Kind      string // discord, generic
	URL       string
	Enabled   bool
	CreatedAt time.Time
	HomeURL   string    // the address of Backplane that its notifications end with, empty until it's known
	ToldAt    time.Time // the newest night whose decisions it has been told
	LastError string    // why the latest delivery failed, empty once one succeeds
	Pending   int       // notifications still waiting to be delivered
}

// AlertEvent is an alert notification recorded by probes or integrations.
type AlertEvent struct {
	ID           int64
	SourceKey    string
	Severity     string // info, warning, critical
	Source       string
	Title        string
	Message      string
	Acknowledged bool
	ResolvedAt   *time.Time
	CreatedAt    time.Time
}

// Dashboard defines a custom composable grid view, optionally public/kiosk-accessible.
type Dashboard struct {
	ID          int64
	Name        string
	Slug        string
	Description string
	IsPublic    bool
	AccessToken string
	RefreshSec  int
	Columns     int
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// DashboardWidget is a tile placed on a Dashboard grid.
type DashboardWidget struct {
	ID          int64
	DashboardID int64
	Title       string
	Kind        string // rack_elevation, device_ports, probe_group, metric_tile, quick_links, ipam_summary, alerts_feed
	ColStart    int
	ColSpan     int
	RowStart    int
	RowSpan     int
	ConfigJSON  string
	SortOrder   int
	CreatedAt   time.Time
}

// RackLiveState bundles all live telemetry mapped to rack device IDs.
type RackLiveState struct {
	Devices     map[int64]LiveDevice
	Ports       map[int64]map[int]LivePort
	Drives      map[int64][]LiveDrive
	Outlets     map[int64][]LiveOutlet
	Radios      map[int64][]LiveRadio
	Guests      map[int64][]LiveGuest
	Containers  map[int64][]LiveContainer
	Pools       map[int64][]LivePool
	ProbesByDev map[int64][]Probe
}

// ManagedHost represents an arcus-managed machine that can be linked to a rack Device or to a guest
// of a hypervisor.
type ManagedHost struct {
	ID                       int64
	Name                     string
	Address                  string
	SSHPort                  int
	SSHUser                  string
	HostKey                  string // the only one accepted; empty until known_hosts has vouched for one
	Enabled                  bool
	AllowRemoteApply         bool
	AllowAutoApproveCleanAUR bool
	AutoUpdateSince          *time.Time // when the nightly update was turned on; nil when it's off
	AutoRestart              bool       // it may restart at night when an update needs it
	RestartProblem           string     // what went wrong with its last nightly restart, until that is over
	Tags                     string
	Notes                    string
	DeviceID                 *int64
	Guest                    *GuestRef // set instead of DeviceID for a virtual machine or container
	DeviceName               string
	RackID                   *int64
	RackName                 string
	RackMode                 string // live | blueprint | ""
	ConfigVersion            int64
	MutationSeq              int64
	NeedsReconcile           bool
	CreatedAt                time.Time
	UpdatedAt                time.Time
}

// RestartFailed reports whether the last nightly restart of a host went wrong and nobody has dealt with
// it. A host that no longer takes part doesn't hold up the others.
func (h ManagedHost) RestartFailed() bool {
	return h.RestartProblem != "" && h.AutoRestart && h.Enabled && h.RackMode != "blueprint"
}

// TagList returns normalized non-empty comma-separated tags for h.
func (h ManagedHost) TagList() []string {
	if strings.TrimSpace(h.Tags) == "" {
		return nil
	}
	parts := strings.Split(h.Tags, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// ManagedHostSnapshot caches the latest arcus status -json summary for a ManagedHost.
type ManagedHostSnapshot struct {
	HostID              int64
	CheckedAt           time.Time
	Reachable           bool
	Busy                bool
	SudoProbed          bool
	SudoReady           bool
	ArcusVersion        string
	ArcusBin            string // where arcus was found last; empty before that
	OSBackend           string
	StateDir            string
	DotTracked          bool
	DotRepoRoot         string
	DotBranch           string
	DotCommit           string
	DotDirty            bool
	DotDirtyFiles       string // newline-delimited dirty file entries (porcelain)
	DotUpstreamCommit   string
	DotBehind           int
	DotAhead            int
	DotFetchedAt        *time.Time
	DotFetchError       string
	DotIncomingJSON     string // JSON array of incoming commit one-line strings
	PendingSteps        int
	PendingPlanHash     string
	RequiresInteractive bool
	DoctorIssues        int
	DoctorRepairable    int
	LastError           string
	StatusJSON          string
	TendVersion         string
	TendBin             string
	TendOSBackend       string
	TendProxmox         bool
	TendSudoProbed      bool
	TendSudoReady       bool
	TendPackagesCount   int
	TendPackagesMajor   int
	TendAURCount        int
	TendAURFlagged      int
	TendRebootRequired  bool
	TendServicesPending int
	TendLockHeld        bool
	TendUnknown         bool // the last check couldn't ask tend, so it may be busy
	TendJSON            string
	CompleteAt          *time.Time // last check that got everything it asked for
	UnreachableSince    *time.Time // first failed check in a row; nil after a good one
	TendSilentSince     *time.Time // first check in a row that tend didn't answer; nil once it has
	RestartDueSince     *time.Time // when tend first said that a restart is due; nil when none is
	Answered            bool       // false when nothing accepted the connection: the host is off
}

// FleetJob records a status, fetch, merge_plan, preview, apply, on, off, rollback, or tend job.
type FleetJob struct {
	ID                int64
	HostID            int64
	HostName          string
	BatchID           string
	Kind              string // status, fetch, merge_plan, preview, apply, on, off, rollback, tend_run, tend_approve_aur, tend_restart_service, tend_reboot
	Actor             string
	SessionTokenHash  string
	Status            string // queued, running, succeeded, failed, cancelled, outcome_unknown
	Action            string
	TargetRef         string
	ForceFlag         bool
	PreviewJobID      *int64
	ConsumedAt        *time.Time
	HostConfigVersion int64
	HostMutationSeq   int64
	ExpectedPlanHash  string
	ResultPlanHash    string
	DotCommitBefore   string
	DotCommitAfter    string
	AURPushedSHA      string
	RunID             string
	PlanJSON          string
	StdoutLog         string
	StderrLog         string
	ErrorText         string
	CreatedAt         time.Time
	StartedAt         *time.Time
	FinishedAt        *time.Time
}

// FleetBatch stores the authorization for one update of one or more hosts.
type FleetBatch struct {
	ID           string
	Actor        string
	AuthorizedAt time.Time
	ExpiresAt    time.Time
	Scheduled    bool // started by the nightly schedule instead of a session
}

// AURAICacheEntry stores a cached on-demand AI second opinion for an AUR (pkgbase, commit).
type AURAICacheEntry struct {
	PkgBase   string
	CommitSHA string
	Command   string
	Advice    string
	CreatedAt time.Time
}

// IsMutationKind reports whether a fleet job kind mutates remote host state.
func IsMutationKind(kind string) bool {
	switch kind {
	case "merge_plan", "apply", "on", "off", "rollback", "tend_run", "tend_approve_aur", "tend_restart_service", RestartKind:
		return true
	default:
		return false
	}
}

// IsActiveStatus reports whether a fleet job is still queued or running.
func (j FleetJob) IsActiveStatus() bool {
	return j.Status == "queued" || j.Status == "running"
}

// Changing reports whether the job is there and may still change its host.
func (j *FleetJob) Changing() bool {
	return j != nil && j.IsActiveStatus() && IsMutationKind(j.Kind)
}

// mainJob returns the queued or running job of a host that matters most, or nil. An update that waits
// for a check to finish matters more than the check, and what an API token started matters least.
func mainJob(jobs []FleetJob) *FleetJob {
	weight := func(j FleetJob) int {
		w := 0
		if IsMutationKind(j.Kind) {
			w += 4
		}
		if !IsTokenActor(j.Actor) {
			w += 2
		}
		if j.Status == "running" {
			w++
		}
		return w
	}
	var main *FleetJob
	for _, j := range jobs {
		if j.IsActiveStatus() && (main == nil || weight(j) > weight(*main)) {
			main = &j
		}
	}
	return main
}

// ManagedHostWithStatus combines host config with its latest snapshot and key jobs for UI views.
type ManagedHostWithStatus struct {
	Host          ManagedHost
	Snapshot      *ManagedHostSnapshot
	ActiveJob     *FleetJob
	LatestPreview *FleetJob
	LatestUnknown *FleetJob
}

// Occupied reports whether the host has a job that others should wait for. What an API token started
// changes nothing and doesn't count, or a script that keeps checking a machine would hold up its
// updates.
func (h *ManagedHostWithStatus) Occupied() bool {
	return h.ActiveJob != nil && !IsTokenActor(h.ActiveJob.Actor)
}

// SetActiveJob picks the job to show from the jobs of the host. A running check forgets whether tend
// is busy until it has asked, and that doesn't make the host busy, even if another job is shown.
func (h *ManagedHostWithStatus) SetActiveJob(jobs []FleetJob) {
	h.ActiveJob = mainJob(jobs)
	checking := func(j FleetJob) bool { return j.Kind == "status" && j.Status == "running" }
	if h.Snapshot != nil && slices.ContainsFunc(jobs, checking) {
		h.Snapshot.TendLockHeld, h.Snapshot.TendUnknown = false, false
	}
}
