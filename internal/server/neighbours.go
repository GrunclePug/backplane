package server

import (
	"cmp"
	"context"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// liveKey is how an integration names a device.
type liveKey struct {
	integration int64
	id          string
}

func keyOf(ld store.LiveDevice) liveKey { return liveKey{ld.IntegrationID, ld.ExternalID} }

// netDevice is a device on the network: one in a rack, what integrations report about one, or both.
// Its ports have the numbers of the rack, which are those of the integration that the rack links it to.
type netDevice struct {
	rack     store.Device
	ports    []store.DevicePort // without power
	live     []liveDevice
	numbered liveKey // the live device with the same port numbers
}

type liveDevice struct {
	store.LiveDevice
	ports map[int]store.LivePort
}

// netPort is a port of a device, or only the device when the number is 0.
type netPort struct {
	d      *netDevice
	number int
}

// netLink is a connection that the network reports.
type netLink struct {
	a, b   netPort
	mbps   int
	source string    // lldp, uplink
	seen   time.Time // when it was last reported, if that wasn't just now
	ports  time.Time // the same for its ports, if that is longer ago
	shared bool      // others are on the same port, so something is in between
}

// newestFirst sorts by when things were last reported. What is reported now has no time.
func newestFirst(x, y time.Time) int {
	switch {
	case x.IsZero() == y.IsZero():
		return y.Compare(x)
	case x.IsZero():
		return -1
	}
	return 1
}

// portsSeen is when the older of its ports was last reported, if that wasn't just now.
func (l netLink) portsSeen() time.Time { return cmp.Or(l.ports, l.seen) }

// netDevices finds the devices of a site by what others call them.
type netDevices struct {
	all    []*netDevice
	byKey  map[liveKey]*netDevice
	byID   map[string]*netDevice // addresses and names; nil when two devices share one
	byHost map[string]*netDevice // the same for the first part of names with a domain
}

// siteDevices collects the devices in the racks of a site and those that its integrations report.
// A blueprint is only a plan, so what is in it isn't on the network.
func (s *Server) siteDevices(ctx context.Context, siteID int64) (*netDevices, error) {
	racks, err := s.store.ListRacks(ctx)
	if err != nil {
		return nil, err
	}
	devices, err := s.store.ListAllDevices(ctx)
	if err != nil {
		return nil, err
	}
	siteOf := map[int64]int64{}
	ports := map[int64][]store.DevicePort{}
	for _, r := range racks {
		if r.IsBlueprint() {
			continue
		}
		siteOf[r.ID] = r.SiteID
		if r.SiteID == siteID {
			inRack, err := s.store.ListRackPorts(ctx, r.ID)
			if err != nil {
				return nil, err
			}
			maps.Copy(ports, inRack)
		}
	}
	elsewhere := map[liveKey]bool{}
	devices = slices.DeleteFunc(devices, func(d store.Device) bool {
		site, standing := siteOf[d.RackID]
		if standing && site != siteID && d.IntegrationID != nil {
			elsewhere[liveKey{*d.IntegrationID, d.ExternalID}] = true
		}
		return !standing || site != siteID
	})
	n := s.netDevicesOf(devices, ports)
	loose := slices.DeleteFunc(s.ints.Live().ListDevices(0), func(ld store.LiveDevice) bool {
		return ld.SiteID != siteID || elsewhere[keyOf(ld)] || n.byKey[keyOf(ld)] != nil
	})
	named := map[liveKey]int{}
	for _, ld := range loose {
		named[liveKey{ld.IntegrationID, strings.ToLower(ld.Name)}]++
	}
	for _, ld := range loose {
		s.addLive(n, ld, named[liveKey{ld.IntegrationID, strings.ToLower(ld.Name)}] == 1)
	}
	return n, nil
}

func (s *Server) netDevicesOf(devs []store.Device, ports map[int64][]store.DevicePort) *netDevices {
	n := &netDevices{byKey: map[liveKey]*netDevice{}, byID: map[string]*netDevice{}, byHost: map[string]*netDevice{}}
	for _, dev := range devs {
		// Power supplies and outlets have numbers among the ports too, and none of them is on the network.
		d := &netDevice{rack: dev, ports: slices.DeleteFunc(slices.Clone(ports[dev.ID]), func(p store.DevicePort) bool {
			return store.NormalizePortKind(p.Kind) == "power"
		})}
		n.all = append(n.all, d)
		// The saved address of a linked device can belong to hardware that has been replaced since.
		mac := dev.MAC
		if dev.IntegrationID != nil && dev.ExternalID != "" {
			d.numbered = liveKey{*dev.IntegrationID, dev.ExternalID}
			n.byKey[d.numbered] = d
			if ld, ok := s.liveDeviceForMounted(dev); ok {
				if ld.MAC != "" {
					mac = ld.MAC
				}
				s.attach(n, d, ld)
			}
		}
		n.remember(d, mac, dev.Name, dev.MgmtIP)
	}
	return n
}

// addLive adds what an integration reports about a device that no rack is linked to. It goes to the
// one with the same address, or the same name when that is unique, and is a device of its own otherwise.
func (s *Server) addLive(n *netDevices, ld store.LiveDevice, unique bool) {
	d := n.find(ld.MAC, ld.IP)
	if d == nil && unique {
		d = n.find(ld.Name)
	}
	if d == nil || slices.ContainsFunc(d.live, func(l liveDevice) bool { return l.IntegrationID == ld.IntegrationID }) {
		d = &netDevice{numbered: keyOf(ld)}
		n.all = append(n.all, d)
	}
	s.attach(n, d, ld)
}

func (s *Server) attach(n *netDevices, d *netDevice, ld store.LiveDevice) {
	d.live = append(d.live, liveDevice{ld, s.ints.Live().ListPortsForDevice(ld.IntegrationID, ld.ExternalID)})
	n.byKey[keyOf(ld)] = d
	n.remember(d, ld.MAC, ld.Name, ld.IP)
}

func (n *netDevices) remember(d *netDevice, ids ...string) {
	put := func(m map[string]*netDevice, id string) {
		if other, taken := m[id]; taken && other != d {
			m[id] = nil // two devices share it, so it says nothing
			return
		}
		m[id] = d
	}
	for _, id := range ids {
		if id, host := networkID(id); id != "" {
			put(n.byID, id)
			if host != "" {
				put(n.byHost, host)
			}
		}
	}
}

// find returns the device that goes by the first of these addresses and names that is known. A name
// with a domain also finds the device that has the name without one, and the other way round.
func (n *netDevices) find(ids ...string) *netDevice {
	for _, id := range ids {
		id, host := networkID(id)
		if d, known := n.byID[id]; known {
			return d
		}
		if d := n.byHost[id]; d != nil && host == "" {
			return d
		}
		if d := n.byID[host]; d != nil && n.byHost[host] == nil {
			return d
		}
	}
	return nil
}

// networkID writes a MAC address or a name in one way. host is the first part of a name with a domain.
func networkID(name string) (id, host string) {
	id = strings.ToLower(strings.TrimSpace(name))
	if mac, err := net.ParseMAC(id); err == nil {
		return mac.String(), ""
	}
	if first, _, ok := strings.Cut(id, "."); ok && net.ParseIP(id) == nil {
		return id, first
	}
	return id, ""
}

// portNamed finds the one port that the device itself calls by this name, or returns 0. SNMP adds the
// description of an interface to its name, as in "Gi0/1 (uplink)".
func (d *netDevice) portNamed(name string) int {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return 0
	}
	reported, inRack := map[int]string{}, map[int]string{}
	for _, l := range d.live {
		if keyOf(l.LiveDevice) == d.numbered {
			for idx, p := range l.ports {
				reported[idx] = strings.ToLower(p.Name)
			}
		}
	}
	for _, p := range d.ports {
		inRack[p.PortIdx] = strings.ToLower(p.Name)
	}
	names := []string{name}
	if _, port, _ := strings.Cut(name, "/"); port != "" && port[0] >= 'a' {
		names = append(names, port) // MikroTik puts the bridge in front, as in "bridge/ether1"
	}
	for _, ports := range []map[int]string{reported, inRack} {
		for _, name := range names {
			found := 0
			for idx, port := range ports {
				if port != name && !strings.HasPrefix(port, name+" (") {
					continue
				}
				if found > 0 {
					return 0
				}
				found = idx
			}
			if found > 0 {
				return found
			}
		}
	}
	// A plain number is the one on the front, unless the device numbers its ports itself.
	if idx, err := strconv.Atoi(name); err == nil && len(reported) == 0 {
		return idx
	}
	return 0
}

// at is the port that an integration has under this number.
func (n *netDevices) at(key liveKey, idx int) netPort {
	d := n.byKey[key]
	if d == nil || key == d.numbered {
		return netPort{d, idx}
	}
	for _, l := range d.live {
		if keyOf(l.LiveDevice) == key {
			return netPort{d, d.portNamed(l.ports[idx].Name)}
		}
	}
	return netPort{d, 0}
}

// reportedLinks returns the connections between these devices that the network reports. A port that
// nobody names is 0, and a report that the other end contradicts is left out.
func (s *Server) reportedLinks(n *netDevices) []netLink {
	// A controller knows both ends of the links between its own devices, and uplinks best: it takes
	// the port in an LLDP message from a number in its name.
	var both []netLink // that name both ports, or come from a controller
	for _, uplinks := range []bool{true, false} {
		for _, lk := range s.ints.Live().ListAllLinks() {
			if (lk.Source == "uplink") == uplinks {
				a, b := liveKey{lk.IntegrationID, lk.DeviceAExtID}, liveKey{lk.IntegrationID, lk.DeviceBExtID}
				both = append(both, netLink{a: n.at(a, lk.PortAIdx), b: n.at(b, lk.PortBIdx), mbps: lk.SpeedMbps, source: lk.Source, seen: lk.LastSeen})
			}
		}
	}

	// Everything else is in what each port knows about its neighbour: what it calls itself and its port.
	var reports []netLink // from a port to its neighbour
	for _, d := range n.all {
		for _, l := range d.live {
			for _, idx := range slices.Sorted(maps.Keys(l.ports)) {
				p := l.ports[idx]
				if to := n.find(p.LLDPNeighborMAC, p.LLDPNeighborName); to != nil {
					reports = append(reports, netLink{a: n.at(keyOf(l.LiveDevice), idx), b: netPort{to, to.portNamed(p.LLDPNeighborPort)}, mbps: p.SpeedMbps, source: "lldp", seen: p.NeighborSeen})
				}
			}
		}
	}
	// What was seen earlier only counts where nothing newer says otherwise.
	order := func(x, y netLink) int { return newestFirst(x.seen, y.seen) }
	slices.SortStableFunc(reports, order)
	at := map[netPort]netLink{}
	reports = slices.DeleteFunc(reports, func(r netLink) bool {
		_, twice := at[r.a]
		if !twice && r.a.number > 0 {
			at[r.a] = r
		}
		return twice
	})
	reports = slices.DeleteFunc(reports, func(r netLink) bool {
		back, answers := at[r.b]
		return answers && newestFirst(back.seen, r.seen) <= 0 && (back.b.d != r.a.d || back.b.number > 0 && r.a.number > 0 && back.b.number != r.a.number)
	})
	for _, r := range reports {
		if r.a.number > 0 && r.b.number > 0 {
			both = append(both, r)
		}
	}
	slices.SortStableFunc(both, order)
	now := map[netPort]*netDevice{} // what is on a port at this moment
	for _, l := range slices.Concat(both, reports) {
		if l.seen.IsZero() {
			now[l.a], now[l.b] = cmp.Or(now[l.a], l.b.d), cmp.Or(now[l.b], l.a.d)
		}
	}

	var links []netLink
	taken := map[netPort]netLink{} // ports whose other end is known
	// free reports whether nothing at least as new says what is on this port.
	free := func(at netPort, l netLink, peer *netDevice) bool {
		if known, ok := taken[at]; ok && newestFirst(known.seen, l.seen) <= 0 {
			return false
		}
		return l.seen.IsZero() || at.number == 0 || now[at] == nil || now[at] == peer
	}
	add := func(l netLink) {
		if l.a.d == nil || l.b.d == nil || l.a.d == l.b.d || !free(l.a, l, l.b.d) || !free(l.b, l, l.a.d) {
			return
		}
		links = append(links, l)
		if l.a.number > 0 && l.b.number > 0 {
			taken[l.a], taken[l.b] = l, l
		}
	}
	for _, l := range both {
		add(l)
	}
	// Ports that see a device, but not which port of it. When one is left on both sides, that's the
	// two ends of one cable.
	type pair struct{ from, to *netDevice }
	left := map[pair][]netLink{}
	for _, r := range reports {
		if _, known := taken[r.a]; r.a.number > 0 && r.b.number == 0 && !known && free(r.a, r, r.b.d) {
			left[pair{r.a.d, r.b.d}] = append(left[pair{r.a.d, r.b.d}], r)
		}
	}
	for _, r := range reports {
		here, there := left[pair{r.a.d, r.b.d}], left[pair{r.b.d, r.a.d}]
		if len(here) == 1 && len(there) == 1 && r.a == here[0].a {
			r.b, r.ports = there[0].a, there[0].seen // the reports come newest first
			add(r)
		} else if r.a.number == 0 || r.b.number == 0 {
			add(r)
		}
	}
	return links
}
