package integrations

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// IntegrationSnapshot holds the latest normalized live telemetry for one integration in memory.
type IntegrationSnapshot struct {
	IntegrationID int64
	SiteID        int64
	Devices       []store.LiveDevice
	DevicesByExt  map[string]store.LiveDevice
	PortsByDev    map[string]map[int]store.LivePort
	DrivesByDev   map[string][]store.LiveDrive
	OutletsByDev  map[string][]store.LiveOutlet
	RadiosByDev   map[string][]store.LiveRadio
	Containers    map[string][]store.LiveContainer // by the external ID of their host
	WLANs         []store.LiveWLAN
	WANs          []store.LiveWAN
	Networks      []store.LiveNetwork
	Links         []store.DiscoveredLink
	Clients       []store.LiveClient
	Guests        []store.LiveGuest
	Pools         []store.LivePool
	DNSRecords    []store.LiveDNSRecord
	Leases        []store.LiveLease
	Alerts        []store.LiveAlert
	LastAttemptAt time.Time
	LastSuccessAt time.Time
	LastError     string
	Failures      int // consecutive failed polls
	PartialErrors []string
	Capabilities  []string
	WarmedUp      bool
}

// LiveStore stores live integration snapshots in memory so background polls never churn SQLite.
type LiveStore struct {
	mu    sync.RWMutex
	snaps map[int64]*IntegrationSnapshot
	off   map[outletKey]time.Time // outlets that were just switched off or cycled, and until when they count as off
}

type outletKey struct {
	integrationID int64
	externalID    string
	idx           int
}

// outletOffHold is how long an outlet that was switched off or cycled counts as off, whatever a poll says. A poll can
// have read the old state just before the switch, and a controller can take a few seconds to do it and to report it. An
// outlet that was switched on isn't held, because nothing may count on it when a poll says it is off.
const outletOffHold = 20 * time.Second

// NewLiveStore constructs an empty in-memory telemetry store.
func NewLiveStore() *LiveStore {
	return &LiveStore{
		snaps: make(map[int64]*IntegrationSnapshot),
		off:   make(map[outletKey]time.Time),
	}
}

// ReplaceSuccess commits a fresh poll snapshot for integrationID and returns both previous and new snapshots.
func (ls *LiveStore) ReplaceSuccess(integrationID, siteID int64, payload store.SnapshotPayload) (prev *IntegrationSnapshot, next IntegrationSnapshot) {
	now := time.Now().UTC()

	outletsByDev := make(map[string][]store.LiveOutlet)
	for _, o := range payload.Outlets {
		o.IntegrationID = integrationID
		if o.UpdatedAt.IsZero() {
			o.UpdatedAt = now
		}
		outletsByDev[o.DeviceExternalID] = append(outletsByDev[o.DeviceExternalID], o)
	}
	for devExt := range outletsByDev {
		slices.SortFunc(outletsByDev[devExt], func(a, b store.LiveOutlet) int { return a.Index - b.Index })
	}

	devs := make([]store.LiveDevice, len(payload.Devices))
	devsByExt := make(map[string]store.LiveDevice, len(payload.Devices))
	for i, d := range payload.Devices {
		d.IntegrationID = integrationID
		d.SiteID = siteID
		d.MAC = strings.ToLower(d.MAC)
		d.Stale = false
		if d.UpdatedAt.IsZero() {
			d.UpdatedAt = now
		}
		for _, o := range outletsByDev[d.ExternalID] {
			if o.HasMetering {
				d.LoadKnown = true
				d.LoadW += o.PowerW
			}
		}
		devs[i] = d
		devsByExt[d.ExternalID] = d
	}

	portsByDev := make(map[string]map[int]store.LivePort)
	for _, p := range payload.Ports {
		p.IntegrationID = integrationID
		p.ConnectedClientMAC = strings.ToLower(p.ConnectedClientMAC)
		if p.UpdatedAt.IsZero() {
			p.UpdatedAt = now
		}
		if len(p.ConnectedClients) > 0 {
			p.ConnectedClients = slices.Clone(p.ConnectedClients)
		}
		if portsByDev[p.DeviceExternalID] == nil {
			portsByDev[p.DeviceExternalID] = make(map[int]store.LivePort)
		}
		portsByDev[p.DeviceExternalID][p.PortIdx] = p
	}

	drivesByDev := make(map[string][]store.LiveDrive)
	for _, dr := range payload.Drives {
		dr.IntegrationID = integrationID
		dr.DriveType = store.NormalizeDriveType(dr.DriveType)
		if dr.UpdatedAt.IsZero() {
			dr.UpdatedAt = now
		}
		drivesByDev[dr.DeviceExternalID] = append(drivesByDev[dr.DeviceExternalID], dr)
	}
	for devExt := range drivesByDev {
		sortLiveDrives(drivesByDev[devExt])
	}

	clients := make([]store.LiveClient, len(payload.Clients))
	for i, c := range payload.Clients {
		c.IntegrationID = integrationID
		c.SiteID = siteID
		c.MAC = strings.ToLower(c.MAC)
		if c.UpdatedAt.IsZero() {
			c.UpdatedAt = now
		}
		clients[i] = c
	}

	guests := make([]store.LiveGuest, len(payload.Guests))
	for i, g := range payload.Guests {
		g.IntegrationID = integrationID
		g.SiteID = siteID
		g.Stale = false
		if g.UpdatedAt.IsZero() {
			g.UpdatedAt = now
		}
		guests[i] = g
	}

	pools := make([]store.LivePool, len(payload.Pools))
	for i, pl := range payload.Pools {
		pl.IntegrationID = integrationID
		if pl.UpdatedAt.IsZero() {
			pl.UpdatedAt = now
		}
		pools[i] = pl
	}

	dnsRecords := make([]store.LiveDNSRecord, len(payload.DNSRecords))
	for i, r := range payload.DNSRecords {
		r.IntegrationID = integrationID
		r.SiteID = siteID
		dnsRecords[i] = r
	}

	leases := make([]store.LiveLease, len(payload.Leases))
	for i, l := range payload.Leases {
		l.IntegrationID = integrationID
		l.SiteID = siteID
		leases[i] = l
	}

	radiosByDev := make(map[string][]store.LiveRadio)
	for _, r := range payload.Radios {
		r.IntegrationID = integrationID
		if r.UpdatedAt.IsZero() {
			r.UpdatedAt = now
		}
		radiosByDev[r.DeviceExternalID] = append(radiosByDev[r.DeviceExternalID], r)
	}

	containers := make(map[string][]store.LiveContainer)
	for _, c := range payload.Containers {
		c.IntegrationID = integrationID
		c.Host = cmp.Or(devsByExt[c.DeviceExternalID].Name, c.DeviceExternalID)
		containers[c.DeviceExternalID] = append(containers[c.DeviceExternalID], c)
	}
	for _, cs := range containers {
		SortContainers(cs)
	}

	wlans := make([]store.LiveWLAN, len(payload.WLANs))
	for i, w := range payload.WLANs {
		w.IntegrationID = integrationID
		w.SiteID = siteID
		if w.UpdatedAt.IsZero() {
			w.UpdatedAt = now
		}
		wlans[i] = w
	}

	wans := make([]store.LiveWAN, len(payload.WANs))
	for i, w := range payload.WANs {
		w.IntegrationID = integrationID
		w.SiteID = siteID
		if w.UpdatedAt.IsZero() {
			w.UpdatedAt = now
		}
		wans[i] = w
	}

	networks := make([]store.LiveNetwork, len(payload.Networks))
	for i, n := range payload.Networks {
		n.IntegrationID = integrationID
		n.SiteID = siteID
		networks[i] = n
	}

	links := make([]store.DiscoveredLink, len(payload.Links))
	for i, lk := range payload.Links {
		lk.IntegrationID = integrationID
		links[i] = lk
	}

	snap := &IntegrationSnapshot{
		IntegrationID: integrationID,
		SiteID:        siteID,
		Devices:       devs,
		DevicesByExt:  devsByExt,
		PortsByDev:    portsByDev,
		DrivesByDev:   drivesByDev,
		OutletsByDev:  outletsByDev,
		RadiosByDev:   radiosByDev,
		Containers:    containers,
		WLANs:         wlans,
		WANs:          wans,
		Networks:      networks,
		Links:         links,
		Clients:       clients,
		Guests:        guests,
		Pools:         pools,
		DNSRecords:    dnsRecords,
		Leases:        leases,
		Alerts:        slices.Clone(payload.Alerts),
		LastAttemptAt: now,
		LastSuccessAt: now,
		LastError:     "",
		PartialErrors: slices.Clone(payload.PartialErrors),
		Capabilities:  slices.Clone(payload.Capabilities),
		WarmedUp:      true,
	}

	ls.mu.Lock()
	for key, until := range ls.off {
		if !now.Before(until) {
			delete(ls.off, key)
		} else if key.integrationID == integrationID {
			setRelay(snap.OutletsByDev[key.externalID], key.idx, false)
		}
	}
	if existing, ok := ls.snaps[integrationID]; ok {
		cp := cloneSnapshot(existing)
		prev = &cp
	}
	ls.snaps[integrationID] = snap
	next = cloneSnapshot(snap)
	ls.mu.Unlock()
	return prev, next
}

// MarkFailure records a failed poll attempt while preserving the previous snapshot marked
// Stale, and returns the result.
func (ls *LiveStore) MarkFailure(integrationID, siteID int64, pollErr error) IntegrationSnapshot {
	ls.mu.Lock()
	defer ls.mu.Unlock()

	snap, ok := ls.snaps[integrationID]
	if !ok {
		snap = &IntegrationSnapshot{
			IntegrationID: integrationID,
			SiteID:        siteID,
			DevicesByExt:  make(map[string]store.LiveDevice),
			PortsByDev:    make(map[string]map[int]store.LivePort),
		}
		ls.snaps[integrationID] = snap
	}
	snap.LastAttemptAt = time.Now().UTC()
	snap.LastError = ""
	if pollErr != nil {
		snap.LastError = pollErr.Error()
	}
	snap.Failures++
	for i := range snap.Devices {
		snap.Devices[i].Stale = true
		snap.DevicesByExt[snap.Devices[i].ExternalID] = snap.Devices[i]
	}
	for _, cs := range snap.Containers {
		for i := range cs {
			cs[i].Stale = true
		}
	}
	for i := range snap.Guests {
		snap.Guests[i].Stale = true
	}
	date := func(seen *time.Time) { *seen = cmp.Or(*seen, snap.LastSuccessAt) }
	for i := range snap.Clients {
		date(&snap.Clients[i].LastSeen)
	}
	for i := range snap.Links {
		date(&snap.Links[i].LastSeen)
	}
	for _, outlets := range snap.OutletsByDev {
		for i := range outlets {
			date(&outlets[i].LastSeen)
		}
	}
	for _, ports := range snap.PortsByDev {
		for idx, p := range ports {
			date(&p.NeighborSeen)
			for i := range p.ConnectedClients {
				date(&p.ConnectedClients[i].LastSeen)
			}
			ports[idx] = p
		}
	}
	return cloneSnapshot(snap)
}

// Delete removes all live telemetry for integrationID.
func (ls *LiveStore) Delete(integrationID int64) {
	ls.mu.Lock()
	delete(ls.snaps, integrationID)
	ls.mu.Unlock()
}

// RetainOnly drops snapshots for any integration ID not present in keep.
func (ls *LiveStore) RetainOnly(keep map[int64]bool) {
	ls.mu.Lock()
	for id := range ls.snaps {
		if !keep[id] {
			delete(ls.snaps, id)
		}
	}
	ls.mu.Unlock()
}

// Snapshot returns a copy of integrationID's current snapshot if present.
func (ls *LiveStore) Snapshot(integrationID int64) (IntegrationSnapshot, bool) {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	snap, ok := ls.snaps[integrationID]
	if !ok {
		return IntegrationSnapshot{}, false
	}
	return cloneSnapshot(snap), true
}

// AllSnapshots returns copies of all stored integration snapshots keyed by integration ID.
func (ls *LiveStore) AllSnapshots() map[int64]IntegrationSnapshot {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	out := make(map[int64]IntegrationSnapshot, len(ls.snaps))
	for id, snap := range ls.snaps {
		out[id] = cloneSnapshot(snap)
	}
	return out
}

// ListDevices returns discovered live devices, optionally filtered by integrationID (>0).
func (ls *LiveStore) ListDevices(integrationID int64) []store.LiveDevice {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.LiveDevice
	if integrationID > 0 {
		if snap, ok := ls.snaps[integrationID]; ok {
			out = append(out, snap.Devices...)
		}
	} else {
		for _, snap := range ls.snaps {
			out = append(out, snap.Devices...)
		}
	}
	slices.SortFunc(out, func(a, b store.LiveDevice) int {
		return cmp.Or(cmp.Compare(a.IntegrationID, b.IntegrationID), strings.Compare(a.Name, b.Name), strings.Compare(a.ExternalID, b.ExternalID))
	})
	return out
}

// ListPortsForDevice returns a copy of live ports keyed by port index for one device.
func (ls *LiveStore) ListPortsForDevice(integrationID int64, externalID string) map[int]store.LivePort {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	snap, ok := ls.snaps[integrationID]
	if !ok {
		return nil
	}
	src := snap.PortsByDev[externalID]
	if len(src) == 0 {
		return nil
	}
	out := make(map[int]store.LivePort, len(src))
	for k, v := range src {
		if len(v.ConnectedClients) > 0 {
			v.ConnectedClients = slices.Clone(v.ConnectedClients)
		}
		out[k] = v
	}
	return out
}

// ListClients returns all live discovered clients across integrations.
func (ls *LiveStore) ListClients() []store.LiveClient {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.LiveClient
	for _, snap := range ls.snaps {
		out = append(out, snap.Clients...)
	}
	return out
}

// FindClient looks up a live client by integrationID and ClientID (or MAC).
func (ls *LiveStore) FindClient(integrationID int64, clientID string) (store.LiveClient, bool) {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	snap, ok := ls.snaps[integrationID]
	if !ok {
		return store.LiveClient{}, false
	}
	for _, c := range snap.Clients {
		if c.ClientID == clientID || strings.EqualFold(c.MAC, clientID) {
			return c, true
		}
	}
	return store.LiveClient{}, false
}

// GetLiveDevice looks up a single live device by integrationID and externalID.
func (ls *LiveStore) GetLiveDevice(integrationID int64, externalID string) (store.LiveDevice, bool) {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	snap, ok := ls.snaps[integrationID]
	if !ok {
		return store.LiveDevice{}, false
	}
	ld, ok := snap.DevicesByExt[externalID]
	if ok && len(ld.Capabilities) > 0 {
		ld.Capabilities = slices.Clone(ld.Capabilities)
	}
	return ld, ok
}

// ListDrivesForDevice returns a copy of live discovered physical drives for one device.
func (ls *LiveStore) ListDrivesForDevice(integrationID int64, externalID string) []store.LiveDrive {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	snap, ok := ls.snaps[integrationID]
	if !ok {
		return nil
	}
	return slices.Clone(snap.DrivesByDev[externalID])
}

// ListOutletsForDevice returns live controllable outlets for a device.
func (ls *LiveStore) ListOutletsForDevice(integrationID int64, externalID string) []store.LiveOutlet {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	snap, ok := ls.snaps[integrationID]
	if !ok {
		return nil
	}
	return slices.Clone(snap.OutletsByDev[externalID])
}

// SetOutlet records that an outlet was switched. Confirmations rely on which outlets are on, and that must not wait
// for the next poll or go back with an old one.
func (ls *LiveStore) SetOutlet(integrationID int64, externalID string, idx int, on bool) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	key := outletKey{integrationID, externalID, idx}
	if on {
		delete(ls.off, key)
	} else {
		ls.off[key] = time.Now().Add(outletOffHold)
	}
	if snap, ok := ls.snaps[integrationID]; ok {
		setRelay(snap.OutletsByDev[externalID], idx, on)
	}
}

// setRelay records that an outlet was just switched.
func setRelay(outlets []store.LiveOutlet, idx int, on bool) {
	for i := range outlets {
		if outlets[i].Index == idx {
			outlets[i].RelayState = on
			if !outlets[i].LastSeen.IsZero() {
				outlets[i].LastSeen = time.Now().UTC() // of an integration that didn't answer the last poll
			}
		}
	}
}

// ListContainers returns the containers of every host.
func (ls *LiveStore) ListContainers() []store.LiveContainer {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.LiveContainer
	for _, snap := range ls.snaps {
		for _, cs := range snap.Containers {
			out = append(out, cs...)
		}
	}
	SortContainers(out)
	return out
}

// ListWANs returns all live WAN/ISP uplinks across integrations.
func (ls *LiveStore) ListWANs() []store.LiveWAN {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.LiveWAN
	for _, snap := range ls.snaps {
		out = append(out, snap.WANs...)
	}
	slices.SortFunc(out, func(a, b store.LiveWAN) int {
		if a.IntegrationID != b.IntegrationID {
			if a.IntegrationID < b.IntegrationID {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// ListWLANs returns all live wireless SSID broadcasts across integrations.
func (ls *LiveStore) ListWLANs() []store.LiveWLAN {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.LiveWLAN
	for _, snap := range ls.snaps {
		out = append(out, snap.WLANs...)
	}
	slices.SortFunc(out, func(a, b store.LiveWLAN) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// ListAllRadios returns all live AP radios across integrations, along with a device name lookup.
func (ls *LiveStore) ListAllRadios() []store.LiveRadio {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.LiveRadio
	for _, snap := range ls.snaps {
		for _, rs := range snap.RadiosByDev {
			out = append(out, rs...)
		}
	}
	return out
}

// ListNetworks returns all controller-discovered VLANs/subnets across integrations.
func (ls *LiveStore) ListNetworks() []store.LiveNetwork {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.LiveNetwork
	for _, snap := range ls.snaps {
		out = append(out, snap.Networks...)
	}
	slices.SortFunc(out, func(a, b store.LiveNetwork) int {
		if a.VLANID != b.VLANID {
			return a.VLANID - b.VLANID
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// ListAllLinks returns all LLDP/uplink discovered neighbor edges across integrations.
func (ls *LiveStore) ListAllLinks() []store.DiscoveredLink {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.DiscoveredLink
	for _, id := range slices.Sorted(maps.Keys(ls.snaps)) {
		out = append(out, ls.snaps[id].Links...)
	}
	return out
}

// ListGuests returns live Proxmox VMs/LXCs, optionally filtered by integrationID and nodeName.
func (ls *LiveStore) ListGuests(integrationID int64, nodeName string) []store.LiveGuest {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.LiveGuest
	collect := func(snap *IntegrationSnapshot) {
		for _, g := range snap.Guests {
			if nodeName != "" && !strings.EqualFold(g.NodeName, nodeName) {
				continue
			}
			out = append(out, g)
		}
	}
	if integrationID > 0 {
		if snap, ok := ls.snaps[integrationID]; ok {
			collect(snap)
		}
	} else {
		for _, snap := range ls.snaps {
			collect(snap)
		}
	}
	slices.SortFunc(out, func(a, b store.LiveGuest) int {
		if a.VMID != b.VMID {
			if a.VMID < b.VMID {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// FindGuest returns the guest with this vmid under integrationID, on nodeName or, if that is empty,
// on any node.
func (ls *LiveStore) FindGuest(integrationID int64, nodeName string, vmid int) (store.LiveGuest, bool) {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	snap, ok := ls.snaps[integrationID]
	if !ok {
		return store.LiveGuest{}, false
	}
	for _, g := range snap.Guests {
		if g.VMID == vmid && (nodeName == "" || strings.EqualFold(g.NodeName, nodeName)) {
			return g, true
		}
	}
	return store.LiveGuest{}, false
}

// LoadRackLiveState resolves live snapshots for every bound device in devices using in-memory data.
func (ls *LiveStore) LoadRackLiveState(devices []store.Device, probesByDev map[int64][]store.Probe) store.RackLiveState {
	state := store.RackLiveState{
		Devices:     make(map[int64]store.LiveDevice),
		Ports:       make(map[int64]map[int]store.LivePort),
		Drives:      make(map[int64][]store.LiveDrive),
		Outlets:     make(map[int64][]store.LiveOutlet),
		Radios:      make(map[int64][]store.LiveRadio),
		Guests:      make(map[int64][]store.LiveGuest),
		Containers:  make(map[int64][]store.LiveContainer),
		Pools:       make(map[int64][]store.LivePool),
		ProbesByDev: probesByDev,
	}
	if state.ProbesByDev == nil {
		state.ProbesByDev = make(map[int64][]store.Probe)
	}

	ls.mu.RLock()
	defer ls.mu.RUnlock()

	for _, d := range devices {
		if d.IntegrationID == nil || d.ExternalID == "" {
			continue
		}
		snap, ok := ls.snaps[*d.IntegrationID]
		if !ok {
			continue
		}
		ld, ok := snap.DevicesByExt[d.ExternalID]
		if !ok {
			continue
		}
		if len(ld.Capabilities) > 0 {
			ld.Capabilities = slices.Clone(ld.Capabilities)
		}
		state.Devices[d.ID] = ld

		if portMap := snap.PortsByDev[d.ExternalID]; len(portMap) > 0 {
			cp := make(map[int]store.LivePort, len(portMap))
			for idx, p := range portMap {
				if len(p.ConnectedClients) > 0 {
					p.ConnectedClients = slices.Clone(p.ConnectedClients)
				}
				cp[idx] = p
			}
			state.Ports[d.ID] = cp
		}
		if drives := snap.DrivesByDev[d.ExternalID]; len(drives) > 0 {
			state.Drives[d.ID] = slices.Clone(drives)
		}
		if outlets := snap.OutletsByDev[d.ExternalID]; len(outlets) > 0 {
			state.Outlets[d.ID] = slices.Clone(outlets)
		}
		if radios := snap.RadiosByDev[d.ExternalID]; len(radios) > 0 {
			state.Radios[d.ID] = slices.Clone(radios)
		}
		if containers := snap.Containers[d.ExternalID]; len(containers) > 0 {
			state.Containers[d.ID] = slices.Clone(containers)
		}

		if ld.Kind == "proxmox_node" {
			var guests []store.LiveGuest
			for _, g := range snap.Guests {
				if strings.EqualFold(g.NodeName, ld.Name) || strings.EqualFold(g.NodeName, ld.ExternalID) {
					guests = append(guests, g)
				}
			}
			slices.SortFunc(guests, func(a, b store.LiveGuest) int {
				return a.VMID - b.VMID
			})
			state.Guests[d.ID] = guests
		}
		if ld.Kind == "truenas_host" || ld.Kind == "prometheus_host" || ld.Kind == "snmp_host" {
			if len(snap.Pools) > 0 {
				state.Pools[d.ID] = slices.Clone(snap.Pools)
			}
		}
	}
	return state
}

func cloneSnapshot(src *IntegrationSnapshot) IntegrationSnapshot {
	cp := IntegrationSnapshot{
		IntegrationID: src.IntegrationID,
		SiteID:        src.SiteID,
		Devices:       slices.Clone(src.Devices),
		DevicesByExt:  make(map[string]store.LiveDevice, len(src.DevicesByExt)),
		PortsByDev:    make(map[string]map[int]store.LivePort, len(src.PortsByDev)),
		DrivesByDev:   make(map[string][]store.LiveDrive, len(src.DrivesByDev)),
		OutletsByDev:  make(map[string][]store.LiveOutlet, len(src.OutletsByDev)),
		RadiosByDev:   make(map[string][]store.LiveRadio, len(src.RadiosByDev)),
		Containers:    make(map[string][]store.LiveContainer, len(src.Containers)),
		WLANs:         slices.Clone(src.WLANs),
		WANs:          slices.Clone(src.WANs),
		Networks:      slices.Clone(src.Networks),
		Links:         slices.Clone(src.Links),
		Clients:       slices.Clone(src.Clients),
		Guests:        slices.Clone(src.Guests),
		Pools:         slices.Clone(src.Pools),
		DNSRecords:    slices.Clone(src.DNSRecords),
		Leases:        slices.Clone(src.Leases),
		Alerts:        slices.Clone(src.Alerts),
		LastAttemptAt: src.LastAttemptAt,
		LastSuccessAt: src.LastSuccessAt,
		LastError:     src.LastError,
		Failures:      src.Failures,
		PartialErrors: slices.Clone(src.PartialErrors),
		Capabilities:  slices.Clone(src.Capabilities),
		WarmedUp:      src.WarmedUp,
	}
	for i := range cp.Devices {
		if len(cp.Devices[i].Capabilities) > 0 {
			cp.Devices[i].Capabilities = slices.Clone(cp.Devices[i].Capabilities)
		}
	}
	for k, v := range src.DevicesByExt {
		if len(v.Capabilities) > 0 {
			v.Capabilities = slices.Clone(v.Capabilities)
		}
		cp.DevicesByExt[k] = v
	}
	for devID, pm := range src.PortsByDev {
		inner := make(map[int]store.LivePort, len(pm))
		for idx, p := range pm {
			if len(p.ConnectedClients) > 0 {
				p.ConnectedClients = slices.Clone(p.ConnectedClients)
			}
			inner[idx] = p
		}
		cp.PortsByDev[devID] = inner
	}
	for devID, drs := range src.DrivesByDev {
		cp.DrivesByDev[devID] = slices.Clone(drs)
	}
	for devID, os := range src.OutletsByDev {
		cp.OutletsByDev[devID] = slices.Clone(os)
	}
	for devID, rs := range src.RadiosByDev {
		cp.RadiosByDev[devID] = slices.Clone(rs)
	}
	for devID, cs := range src.Containers {
		cp.Containers[devID] = slices.Clone(cs)
	}
	return cp
}
