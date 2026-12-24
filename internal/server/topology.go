package server

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
)

// topology is a site as a graph: its devices, and what connects them. Every link comes from the
// cables in the racks, from what the network reports, or from both.
type topology struct {
	devices []*netDevice
	links   []*topoLink
}

type topoLink struct {
	a, b     netPort
	via      []netPort // the patch panels in between
	cables   []store.Cable
	reported bool // the network reports this link
	stale    bool // it did, but whoever said so doesn't answer now
	shared   bool // others are on the same port, so something is in between
	mbps     int  // what it runs at, 0 when nothing reports it
	vlan     string
	network  string
	down     bool // one end reports a dead port
}

// passive devices only pass a cable on.
func (d *netDevice) passive() bool { return d.rack.Category == "patch_panel" }

// role is what a device does in the network. The rack says it, or the integration for a device that
// isn't in one.
func (d *netDevice) role() string {
	if d.rack.Category != "" {
		return d.rack.Category
	}
	for _, l := range d.live {
		if l.ProductLine != "" {
			return l.ProductLine
		}
	}
	return ""
}

func (d *netDevice) name() string {
	if d.rack.Name != "" || len(d.live) == 0 {
		return d.rack.Name
	}
	return d.live[0].Name
}

// rackPort is the port of this number in the rack.
func (d *netDevice) rackPort(idx int) (store.DevicePort, bool) {
	i := slices.IndexFunc(d.ports, func(p store.DevicePort) bool { return p.PortIdx == idx })
	if i < 0 {
		return store.DevicePort{}, false
	}
	return d.ports[i], true
}

// livePort is what an integration that still answers reports about the port of this number.
func (d *netDevice) livePort(idx int) (store.LivePort, bool) {
	for _, l := range d.live {
		if l.Stale || idx == 0 {
			continue
		}
		if keyOf(l.LiveDevice) == d.numbered {
			if p, ok := l.ports[idx]; ok {
				return p, true
			}
			continue
		}
		for _, p := range l.ports {
			if d.portNamed(p.Name) == idx {
				return p, true
			}
		}
	}
	return store.LivePort{}, false
}

// buildTopology merges the cables between n's devices with the links and clients that the network
// reports.
func (s *Server) buildTopology(n *netDevices, cables []store.Cable) topology {
	links := cableRuns(n, cables)
	reported := s.reportedLinks(n)
	// Links with a port on both sides come first: they say which of several cables they are.
	slices.SortStableFunc(reported, func(x, y netLink) int { return cmp.Compare(knownPorts(y), knownPorts(x)) })
	for _, r := range reported {
		links = confirm(links, r)
	}
	for _, r := range s.clientLinks(n, links) {
		links = confirm(links, r)
	}

	linked := map[*netDevice]bool{}
	for _, l := range links {
		l.readPorts()
		linked[l.a.d], linked[l.b.d] = true, true
	}
	t := topology{links: links}
	for _, d := range n.all {
		if linked[d] || d.expectsLink() {
			t.devices = append(t.devices, d)
		}
	}
	return t
}

// expectsLink reports whether a device without a link is worth a mention.
func (d *netDevice) expectsLink() bool {
	switch d.role() {
	case "gateway", "switch", "ap":
		return true
	case "server", "nas":
		return d.rack.ID > 0
	}
	return false
}

func knownPorts(l netLink) int { return min(l.a.number, 1) + min(l.b.number, 1) }

// cableRuns follows each cable through the patch panels to the devices at its ends.
func cableRuns(n *netDevices, cables []store.Cable) []*topoLink {
	type socket struct {
		port int64
		side string
	}
	ends := map[int64]netPort{}
	kinds := map[int64]string{}
	for _, d := range n.all {
		for _, p := range d.ports {
			ends[p.ID], kinds[p.ID] = netPort{d, p.PortIdx}, store.NormalizePortKind(p.Kind)
		}
	}
	network := func(port int64) bool { return kinds[port] != "" && kinds[port] != "power" && kinds[port] != "console" }
	plugged := map[socket]int{}
	for i, c := range cables {
		if network(c.PortAID) && network(c.PortBID) && c.CableType != "power" && c.CableType != "console" {
			plugged[socket{c.PortAID, c.PortASide}] = i
			plugged[socket{c.PortBID, c.PortBSide}] = i
		}
	}

	used := map[int]bool{}
	// follow walks away from a socket that a cable ends at, through the other side of its port.
	follow := func(at socket) (last socket, passed []netPort, run []store.Cable) {
		for {
			back := socket{at.port, "rear"}
			if at.side == "rear" {
				back.side = "front"
			}
			i, ok := plugged[back]
			if !ok || used[i] {
				return at, passed, run
			}
			used[i] = true
			c := cables[i]
			passed, run = append(passed, ends[at.port]), append(run, c)
			if (socket{c.PortAID, c.PortASide}) == back {
				at = socket{c.PortBID, c.PortBSide}
			} else {
				at = socket{c.PortAID, c.PortASide}
			}
		}
	}
	var links []*topoLink
	for i, c := range cables {
		if j, ok := plugged[socket{c.PortAID, c.PortASide}]; !ok || j != i || used[i] {
			continue
		}
		used[i] = true
		a, viaA, runA := follow(socket{c.PortAID, c.PortASide})
		b, viaB, runB := follow(socket{c.PortBID, c.PortBSide})
		slices.Reverse(viaA)
		slices.Reverse(runA)
		l := &topoLink{a: ends[a.port], b: ends[b.port], via: append(viaA, viaB...), cables: slices.Concat(runA, []store.Cable{c}, runB)}
		if l.a.d != l.b.d {
			links = append(links, l)
		}
	}
	return links
}

// confirm marks the cables that a reported link runs over, or adds the link when no cable is drawn.
func confirm(links []*topoLink, r netLink) []*topoLink {
	from, to := r.a, r.b
	mark := func(l *topoLink) {
		if l.reported && (!l.stale || r.stale) {
			return
		}
		l.reported, l.stale, l.shared = true, r.stale, r.shared
		if !r.stale {
			l.mbps = r.mbps
		}
	}
	var over []*topoLink
	for _, l := range links {
		if l.a.d == to.d && l.b.d == from.d {
			l.flip()
		}
		if l.a.d == from.d && l.b.d == to.d && samePort(l.a, from) && samePort(l.b, to) {
			over = append(over, l)
			mark(l)
		}
	}
	if len(over) == 1 {
		over[0].a.number, over[0].b.number = cmp.Or(over[0].a.number, from.number), cmp.Or(over[0].b.number, to.number)
	}
	if len(over) > 0 {
		return links
	}

	// A cable that ends at a patch panel goes on behind it, and this says to where.
	near, far := openRun(links, from), openRun(links, to)
	switch {
	case near == nil && far == nil:
		l := &topoLink{a: from, b: to}
		mark(l)
		return append(links, l)
	case near == nil:
		near, far, to = far, nil, from
	}
	near.via, near.b = append(near.via, near.b), to
	if far != nil {
		far.flip()
		near.via = append(append(near.via, far.a), far.via...)
		near.cables = append(near.cables, far.cables...)
		near.b = far.b
		links = slices.DeleteFunc(links, func(l *topoLink) bool { return l == far })
	}
	mark(near)
	return links
}

// samePort reports whether two ports of a device can be the same one, as far as they are known.
func samePort(x, y netPort) bool { return x.number == y.number || x.number == 0 || y.number == 0 }

// openRun finds the cable that leaves this port and ends at a patch panel, and turns it to start
// here. When the port isn't known, the device must have only one such cable.
func openRun(links []*topoLink, end netPort) *topoLink {
	var found *topoLink
	for _, l := range links {
		if l.b.d == end.d && l.a.d.passive() {
			l.flip()
		}
		if l.a.d == end.d && l.b.d.passive() && samePort(l.a, end) {
			if found != nil {
				return nil
			}
			found = l
		}
	}
	return found
}

func (l *topoLink) flip() {
	l.a, l.b = l.b, l.a
	slices.Reverse(l.via)
	slices.Reverse(l.cables)
}

// clientLinks finds the devices among the clients that a controller sees on the ports of its
// switches. This is how servers show up, which don't report their neighbours.
func (s *Server) clientLinks(n *netDevices, links []*topoLink) []netLink {
	busy := map[netPort]*netDevice{}
	for _, l := range links {
		if !l.b.d.passive() {
			busy[l.a] = l.b.d
		}
		if !l.a.d.passive() {
			busy[l.b] = l.a.d
		}
	}
	guests := map[string]bool{}
	for _, g := range s.ints.Live().ListGuests(0, "") {
		guests[strings.ToLower(g.Name)] = true
	}
	seen := map[netPort][]netLink{}
	for _, c := range s.ints.Live().ListClients() {
		if c.ConnectionType == "wireless" || c.UplinkDeviceID == "" || c.UplinkPortIdx <= 0 {
			continue
		}
		key := liveKey{c.IntegrationID, c.UplinkDeviceID}
		at, d := n.at(key, c.UplinkPortIdx), n.find(c.MAC, c.IP, c.Name)
		if at.d == nil || at.number == 0 || d == nil || d == at.d || d.rack.ID == 0 && guests[strings.ToLower(d.name())] {
			continue
		}
		// What else shows up on a port is behind the device that is plugged in, or runs on it.
		if there := busy[at]; there != nil && there != d {
			continue
		}
		seen[at] = append(seen[at], netLink{a: at, b: netPort{d: d}, stale: n.stale(key)})
	}
	place := func(d *netDevice) int { return slices.Index(n.all, d) }
	ports := slices.SortedFunc(maps.Keys(seen), func(x, y netPort) int {
		return cmp.Or(cmp.Compare(place(x.d), place(y.d)), cmp.Compare(x.number, y.number))
	})
	var out []netLink
	for _, at := range ports {
		on := seen[at]
		// The same goes for several of them: a switch is what the others are behind, and what runs
		// on a server isn't in a rack.
		for _, first := range []func(netLink) bool{
			func(l netLink) bool { return l.b.d.role() == "switch" },
			func(l netLink) bool { return l.b.d.rack.ID > 0 },
		} {
			if slices.ContainsFunc(on, first) {
				on = slices.DeleteFunc(on, func(l netLink) bool { return !first(l) })
			}
		}
		slices.SortFunc(on, func(x, y netLink) int { return cmp.Compare(place(x.b.d), place(y.b.d)) })
		on = slices.CompactFunc(on, func(x, y netLink) bool { return x.b.d == y.b.d })
		for i := range on {
			on[i].shared = len(on) > 1
		}
		out = append(out, on...)
	}
	return out
}

// readPorts takes the speed, the VLAN and a dead port from what the ends report.
func (l *topoLink) readPorts() {
	mbps, up := 0, false
	for _, end := range []netPort{l.a, l.b} {
		p, ok := end.d.livePort(end.number)
		if !ok {
			continue
		}
		if !strings.EqualFold(p.State, "UP") {
			l.down = true
			continue
		}
		up = true
		if mbps == 0 || p.SpeedMbps > 0 && p.SpeedMbps < mbps {
			mbps = p.SpeedMbps
		}
	}
	for _, end := range []netPort{l.a, l.b} {
		if p, ok := end.d.livePort(end.number); ok && l.vlan == "" && l.network == "" {
			l.vlan, l.network = p.VLAN, p.NativeNetwork
		}
	}
	l.down = l.down || !up && (l.a.d.offline() || l.b.d.offline())
	l.mbps = cmp.Or(mbps, l.mbps)
	if l.down {
		l.mbps = 0
	}
}

// offline reports whether a device is known to be off.
func (d *netDevice) offline() bool {
	answers := slices.DeleteFunc(slices.Clone(d.live), func(l liveDevice) bool { return l.Stale })
	return len(answers) > 0 && !slices.ContainsFunc(answers, func(l liveDevice) bool { return l.State != "offline" })
}
