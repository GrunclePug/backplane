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
		for _, i := range slices.Sorted(maps.Keys(l.ports)) {
			if p := l.ports[i]; d.portNamed(p.Name) == idx {
				return p, true
			}
		}
	}
	return store.LivePort{}, false
}

// buildTopology merges the cables between n's devices with the links and clients that the network
// reports.
func (s *Server) buildTopology(n *netDevices, cables []store.Cable) topology {
	links := mergeReports(cableRuns(n, cables), s.reportedLinks(n))
	links = mergeReports(links, s.clientLinks(n, links))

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

// mergeReports marks the cables that the reported links run over, and adds the links that no cable is
// drawn for. Those with a port on both sides come first: they say which of several cables they are.
func mergeReports(links []*topoLink, reports []netLink) []*topoLink {
	for known := 2; known >= 0; known-- {
		reports = slices.DeleteFunc(reports, func(r netLink) bool { return confirm(links, r) })
		for _, r := range reports {
			if knownPorts(r) == known && !confirm(links, r) {
				links = addReport(links, r, reports)
			}
		}
	}
	return links
}

func (l *topoLink) report(r netLink) {
	if l.reported && (!l.stale || r.stale) {
		return
	}
	l.reported, l.stale, l.shared = true, r.stale, r.shared
	if !r.stale {
		l.mbps = r.mbps
	}
}

// confirm marks the links that a report is about, if there are any.
func confirm(links []*topoLink, r netLink) bool {
	var over []*topoLink
	for _, l := range links {
		if l.a.d == r.b.d && l.b.d == r.a.d {
			l.flip()
		}
		if l.a.d == r.a.d && l.b.d == r.b.d && samePort(l.a, r.a) && samePort(l.b, r.b) {
			over = append(over, l)
			l.report(r)
		}
	}
	if len(over) == 1 {
		over[0].a.number, over[0].b.number = cmp.Or(over[0].a.number, r.a.number), cmp.Or(over[0].b.number, r.b.number)
	}
	return len(over) > 0
}

// addReport adds a link that no cable is drawn for from end to end. A cable that ends at a patch panel
// goes on behind it, and this says to where. A device without a known port must have no other such link
// in reports, or it could just as well be that one.
func addReport(links []*topoLink, r netLink, reports []netLink) []*topoLink {
	run := func(end, peer netPort) *topoLink {
		if !end.inRack() && slices.ContainsFunc(reports, func(o netLink) bool {
			if o.b.d == end.d {
				o.a, o.b = o.b, o.a
			}
			return o.a.d == end.d && !o.a.inRack() && (o.b.d != peer.d || !samePort(o.b, peer))
		}) {
			return nil
		}
		return openRun(links, end)
	}
	to := r.b
	near, far := run(r.a, r.b), run(r.b, r.a)
	switch {
	case near == nil && far == nil:
		l := &topoLink{a: r.a, b: r.b}
		l.report(r)
		return append(links, l)
	case near == nil:
		near, far, to = far, nil, r.a
	}
	near.via, near.b = append(near.via, near.b), to
	if far != nil {
		far.flip()
		near.via = append(append(near.via, far.a), far.via...)
		near.cables = append(near.cables, far.cables...)
		near.b = far.b
		links = slices.DeleteFunc(links, func(l *topoLink) bool { return l == far })
	}
	near.report(r)
	return links
}

// inRack reports whether the rack has a network port of this number.
func (p netPort) inRack() bool {
	_, ok := p.d.rackPort(p.number)
	return ok
}

// samePort reports whether two ports of a device can be the same one, as far as they are known. A number
// that the rack doesn't have, because an outlet has it for example, can be any port there.
func samePort(x, y netPort) bool {
	return x.number == y.number || x.number == 0 || y.number == 0 || x.inRack() != y.inRack()
}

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
