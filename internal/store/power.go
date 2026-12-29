package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// GivesPower reports whether the power ports of d are outlets. On any other device they are its power supplies.
func (d Device) GivesPower() bool {
	return d.Category == "pdu" || d.Category == "ups"
}

// PowerPlug is one end of a power cable.
type PowerPlug struct {
	Device Device
	Port   DevicePort
}

// PowerSupply is a power port of a device and the outlet it is plugged into.
type PowerSupply struct {
	Port    DevicePort
	CableID int64 // 0 when it isn't plugged in, and Outlet is empty
	Outlet  PowerPlug
	Live    *LiveOutlet // nil when the outlet doesn't report its state
	Silent  bool        // nobody knows whether the outlet has power now, because the PDU or UPS doesn't answer
	Unread  bool        // it does answer, but not about its outlets, so Live is old or nil. Always Silent too.
}

// Off reports whether the supply is plugged into an outlet that is switched off.
func (s PowerSupply) Off() bool {
	return s.Live != nil && !s.Live.RelayState
}

// PowerMap knows what is plugged into what in a rack. It is worked out from the cables between an outlet and a power
// supply. A cable between two PDUs or UPSes doesn't say which one feeds the other, so it only takes up its outlets.
type PowerMap struct {
	devices []Device
	ports   map[int64][]DevicePort // the power ports of each device
	plugs   map[int64]PowerPlug    // by the id of their port
	taken   map[int64]bool         // ports with any cable
	cables  map[int64]Cable        // by the ids of both of their ports
	live    map[int64]LiveOutlet   // by the id of their port
	silent  map[int64]bool         // PDUs and UPSes that don't answer
	unread  map[int64]bool         // those whose outlets couldn't be read yet
}

// NewPowerMap reads the power cables of a rack and what its PDUs and UPSes report.
func NewPowerMap(devices []Device, portsByDev map[int64][]DevicePort, cables []Cable, live RackLiveState) PowerMap {
	m := PowerMap{
		devices: devices,
		ports:   make(map[int64][]DevicePort),
		plugs:   make(map[int64]PowerPlug),
		taken:   make(map[int64]bool),
		cables:  make(map[int64]Cable),
		live:    make(map[int64]LiveOutlet),
		silent:  make(map[int64]bool),
		unread:  make(map[int64]bool),
	}
	for _, d := range devices {
		// One that belongs to an integration but isn't in its live data doesn't answer either. Blueprints have none.
		if d.GivesPower() && d.IntegrationID != nil && d.ExternalID != "" && live.Devices != nil {
			ld, ok := live.Devices[d.ID]
			m.silent[d.ID] = !ok || ld.Stale || !answers(ld.State)
			m.unread[d.ID] = ld.OutletsUnread
		}
		for _, p := range portsByDev[d.ID] {
			if NormalizePortKind(p.Kind) != "power" {
				continue
			}
			m.ports[d.ID] = append(m.ports[d.ID], p)
			m.plugs[p.ID] = PowerPlug{Device: d, Port: p}
			for _, o := range live.Outlets[d.ID] {
				if o.Index == p.PortIdx {
					m.live[p.ID] = o
				}
			}
		}
	}
	for _, c := range cables {
		m.taken[c.PortAID] = true
		m.taken[c.PortBID] = true
		a, okA := m.plugs[c.PortAID]
		b, okB := m.plugs[c.PortBID]
		if okA && okB && a.Device.GivesPower() != b.Device.GivesPower() {
			m.cables[c.PortAID] = c
			m.cables[c.PortBID] = c
		}
	}
	return m
}

// answers reports whether a PDU or UPS in this state is known to be there. UniFi has more states than Backplane knows,
// such as one for a lost connection, and nothing may count on a device in one of those.
func answers(state string) bool {
	return state == "online" || state == "degraded" || state == "adopting" // which is also what an update looks like
}

// Supplies lists the power ports of a device and where they are plugged in. For a PDU or UPS those are its outlets,
// and Outlet is the power supply at the other end.
func (m PowerMap) Supplies(deviceID int64) []PowerSupply {
	var out []PowerSupply
	for _, p := range m.ports[deviceID] {
		s := PowerSupply{Port: p}
		if c, ok := m.cables[p.ID]; ok {
			other := c.PortAID
			if other == p.ID {
				other = c.PortBID
			}
			s.CableID = c.ID
			s.Outlet = m.plugs[other]
			s.Silent = m.silent[s.Outlet.Device.ID]
			s.Unread = m.unread[s.Outlet.Device.ID]
			if o, ok := m.live[other]; ok {
				s.Live = &o
				s.Unread = !o.LastSeen.IsZero()
			}
			s.Unread = s.Unread && !s.Silent
			s.Silent = s.Silent || s.Unread
		}
		out = append(out, s)
	}
	return out
}

// FreeOutlets lists the outlets of the rack with nothing plugged in.
func (m PowerMap) FreeOutlets() []PowerPlug {
	var out []PowerPlug
	for _, d := range m.devices {
		if !d.GivesPower() {
			continue
		}
		for _, p := range m.ports[d.ID] {
			if !m.taken[p.ID] {
				out = append(out, m.plugs[p.ID])
			}
		}
	}
	return out
}

// PowerRisk is a device with several power supplies that doesn't get what they are for.
type PowerRisk struct {
	Device    Device
	Supplies  int
	Unplugged []string      // the names of those that aren't plugged in
	Off       []string      // the names of those on an outlet that is off
	WasOff    []string      // the same, but it hasn't been read since
	Silent    []PowerSupply // those on an outlet that may or may not have power
	Source    *Device       // the PDU or UPS that all of them are on, when that is what's wrong
}

// Risk checks a device with several power supplies. When none of them has power, the device is off or nobody has said
// yet where it is plugged in, and there is nothing to warn about.
func (m PowerMap) Risk(d Device) (PowerRisk, bool) {
	supplies := m.Supplies(d.ID)
	if d.GivesPower() || len(supplies) < 2 {
		return PowerRisk{}, false
	}
	risk := PowerRisk{Device: d, Supplies: len(supplies)}
	sources := make(map[int64]bool)
	powered, unread := 0, 0
	for _, s := range supplies {
		switch {
		case s.CableID == 0:
			risk.Unplugged = append(risk.Unplugged, s.Port.Name)
		case s.Off() && s.Live.LastSeen.IsZero():
			risk.Off = append(risk.Off, s.Port.Name)
		case s.Off():
			risk.WasOff = append(risk.WasOff, s.Port.Name)
		default:
			sources[s.Outlet.Device.ID] = true
			risk.Source = &s.Outlet.Device
			if s.Silent {
				risk.Silent = append(risk.Silent, s)
				if s.Unread {
					unread++
				}
			} else {
				powered++
			}
		}
	}
	if len(sources) == 0 {
		return PowerRisk{}, false
	}
	// While nothing answers for any of them, it's the integration that has a problem and not the device.
	differ := len(risk.Silent) > 0 && powered > 0 || unread > 0 && unread < len(risk.Silent)
	if len(risk.Unplugged)+len(risk.Off)+len(risk.WasOff) > 0 || differ {
		risk.Source = nil
		return risk, true
	}
	return risk, len(sources) == 1
}

// Risks checks every device of the rack.
func (m PowerMap) Risks() []PowerRisk {
	var out []PowerRisk
	for _, d := range m.devices {
		if r, ok := m.Risk(d); ok {
			out = append(out, r)
		}
	}
	return out
}

// PluggedInto finds what is plugged into outlet idx of a device, and its other power supplies that aren't on an outlet
// that is off. They keep it running without that outlet, unless they are Silent.
func (m PowerMap) PluggedInto(deviceID int64, idx int) (plug PowerPlug, others []PowerSupply, ok bool) {
	outlets := m.Supplies(deviceID)
	i := slices.IndexFunc(outlets, func(s PowerSupply) bool { return s.Port.PortIdx == idx && s.CableID != 0 })
	if i < 0 {
		return PowerPlug{}, nil, false
	}
	plug = outlets[i].Outlet
	others = slices.DeleteFunc(m.Supplies(plug.Device.ID), func(s PowerSupply) bool {
		return s.CableID == 0 || s.Port.ID == plug.Port.ID || s.Off()
	})
	return plug, others, true
}

// PlugIn cables a power supply of a device to an outlet in the same rack. With portID 0 the device gets a new
// power supply for it.
func (s *Store) PlugIn(ctx context.Context, rackID, deviceID, portID, outletID int64) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin plug in tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var dev, outlet Device
	if err := tx.QueryRowContext(ctx, `SELECT category FROM devices WHERE id = ? AND rack_id = ?`, deviceID, rackID).Scan(&dev.Category); err != nil {
		return ErrNotFound
	}
	if dev.GivesPower() {
		return errors.New("use Patch cable to connect a PDU or UPS to another one")
	}
	var kind string
	err = tx.QueryRowContext(ctx,
		`SELECT d.category, p.kind FROM device_ports p JOIN devices d ON d.id = p.device_id WHERE p.id = ?`, outletID,
	).Scan(&outlet.Category, &kind)
	if err != nil || !outlet.GivesPower() || NormalizePortKind(kind) != "power" {
		return errors.New("choose an outlet of a PDU or UPS in this rack")
	}

	if portID == 0 {
		added, err := addPortsTx(ctx, tx, rackID, deviceID, 1, "power", 0, "rear", false, "PSU")
		if err != nil {
			return err
		}
		portID = added[0].ID
	} else {
		var owner int64
		if err := tx.QueryRowContext(ctx, `SELECT device_id FROM device_ports WHERE id = ?`, portID).Scan(&owner); err != nil || owner != deviceID {
			return ErrNotFound
		}
	}
	c := Cable{RackID: rackID, PortAID: portID, PortBID: outletID, CableType: "power", Color: "#64748b", LengthM: 1.5}
	if err := checkCableTx(ctx, tx, &c, ""); err != nil {
		return err
	}
	if _, err := insertCableTx(ctx, tx, c); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit plug in: %w", err)
	}
	return nil
}

// AddLiveOutlets gives a PDU or UPS the outlets it reports, when it has none yet. Integrations don't list outlets among
// the ports, so a device that was mounted from its live ports can lack them.
func (s *Store) AddLiveOutlets(ctx context.Context, deviceID int64, outlets []LiveOutlet) error {
	if len(outlets) == 0 {
		return nil
	}
	var missing bool
	if err := s.read.QueryRowContext(ctx,
		`SELECT r.mode != 'blueprint' AND d.category IN ('pdu', 'ups')
		    AND NOT EXISTS (SELECT 1 FROM device_ports WHERE device_id = d.id AND kind = 'power')
		 FROM devices d JOIN racks r ON r.id = d.rack_id WHERE d.id = ?`, deviceID,
	).Scan(&missing); err != nil || !missing {
		return err
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin add outlets tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, o := range outlets {
		// The index of an outlet is its number, so one that a data port already has stays out.
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO device_ports (device_id, port_idx, name, kind, face, speed_mbps, poe_capable)
			 VALUES (?, ?, ?, 'power', 'front', 0, 0) ON CONFLICT (device_id, port_idx) DO NOTHING`,
			deviceID, o.Index, fmt.Sprintf("Outlet %d", o.Index),
		); err != nil {
			return fmt.Errorf("add outlet %d: %w", o.Index, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit add outlets: %w", err)
	}
	return nil
}
