package integrations

import (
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
	Clients       []store.LiveClient
	Guests        []store.LiveGuest
	Pools         []store.LivePool
	LastAttemptAt time.Time
	LastSuccessAt time.Time
	LastError     string
	PartialErrors []string
	Capabilities  []string
	WarmedUp      bool
}

// LiveStore stores live integration snapshots in memory so background polls never churn SQLite.
type LiveStore struct {
	mu    sync.RWMutex
	snaps map[int64]*IntegrationSnapshot
}

// NewLiveStore constructs an empty in-memory telemetry store.
func NewLiveStore() *LiveStore {
	return &LiveStore{
		snaps: make(map[int64]*IntegrationSnapshot),
	}
}

// ReplaceSuccess commits a fresh poll snapshot for integrationID and returns both previous and new snapshots.
func (ls *LiveStore) ReplaceSuccess(integrationID, siteID int64, payload store.SnapshotPayload) (prev *IntegrationSnapshot, next IntegrationSnapshot) {
	now := time.Now().UTC()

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

	snap := &IntegrationSnapshot{
		IntegrationID: integrationID,
		SiteID:        siteID,
		Devices:       devs,
		DevicesByExt:  devsByExt,
		PortsByDev:    portsByDev,
		Clients:       clients,
		Guests:        guests,
		Pools:         pools,
		LastAttemptAt: now,
		LastSuccessAt: now,
		LastError:     "",
		PartialErrors: slices.Clone(payload.PartialErrors),
		Capabilities:  slices.Clone(payload.Capabilities),
		WarmedUp:      true,
	}

	ls.mu.Lock()
	if existing, ok := ls.snaps[integrationID]; ok {
		cp := cloneSnapshot(existing)
		prev = &cp
	}
	ls.snaps[integrationID] = snap
	next = cloneSnapshot(snap)
	ls.mu.Unlock()
	return prev, next
}

// MarkFailure records a failed poll attempt while preserving the previous snapshot marked Stale.
func (ls *LiveStore) MarkFailure(integrationID, siteID int64, pollErr error) {
	now := time.Now().UTC()
	errText := ""
	if pollErr != nil {
		errText = pollErr.Error()
	}

	ls.mu.Lock()
	defer ls.mu.Unlock()

	existing, ok := ls.snaps[integrationID]
	if !ok {
		ls.snaps[integrationID] = &IntegrationSnapshot{
			IntegrationID: integrationID,
			SiteID:        siteID,
			DevicesByExt:  make(map[string]store.LiveDevice),
			PortsByDev:    make(map[string]map[int]store.LivePort),
			LastAttemptAt: now,
			LastError:     errText,
			WarmedUp:      false,
		}
		return
	}

	existing.LastAttemptAt = now
	existing.LastError = errText
	for i := range existing.Devices {
		existing.Devices[i].Stale = true
		existing.DevicesByExt[existing.Devices[i].ExternalID] = existing.Devices[i]
	}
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

// ListPools returns live TrueNAS pools, optionally filtered by integrationID.
func (ls *LiveStore) ListPools(integrationID int64) []store.LivePool {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.LivePool
	if integrationID > 0 {
		if snap, ok := ls.snaps[integrationID]; ok {
			out = append(out, snap.Pools...)
		}
	} else {
		for _, snap := range ls.snaps {
			out = append(out, snap.Pools...)
		}
	}
	slices.SortFunc(out, func(a, b store.LivePool) int {
		return strings.Compare(a.PoolName, b.PoolName)
	})
	return out
}

// FindGuest verifies whether vmid exists on nodeName under integrationID and returns its snapshot.
func (ls *LiveStore) FindGuest(integrationID int64, nodeName string, vmid int) (store.LiveGuest, bool) {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	snap, ok := ls.snaps[integrationID]
	if !ok {
		return store.LiveGuest{}, false
	}
	for _, g := range snap.Guests {
		if g.VMID == vmid && strings.EqualFold(g.NodeName, nodeName) {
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
		Guests:      make(map[int64][]store.LiveGuest),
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
		if ld.Kind == "truenas_host" {
			state.Pools[d.ID] = slices.Clone(snap.Pools)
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
		Clients:       slices.Clone(src.Clients),
		Guests:        slices.Clone(src.Guests),
		Pools:         slices.Clone(src.Pools),
		LastAttemptAt: src.LastAttemptAt,
		LastSuccessAt: src.LastSuccessAt,
		LastError:     src.LastError,
		PartialErrors: slices.Clone(src.PartialErrors),
		Capabilities:  slices.Clone(src.Capabilities),
		WarmedUp:      src.WarmedUp,
	}
	for k, v := range src.DevicesByExt {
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
	return cp
}
