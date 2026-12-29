package server

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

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
	asA, asB int       // the ports as a report calls them, which can be numbers that the rack doesn't have
	via      []netPort // the patch panels in between
	cables   []store.Cable
	reported bool      // the network reports this link
	seen     time.Time // when it last did, if that wasn't just now
	named    time.Time // the same for its ports, when no cable says them
	shared   bool      // others are on the same port, so something is in between
	mbps     int       // what it runs at, 0 when nothing reports it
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

// certainty is how much a report says about its ports: whether it names them, then whether the rack has them.
func (l netLink) certainty() (n int) {
	for _, p := range []netPort{l.a, l.b} {
		if p.number > 0 {
			n += 3
		}
		if p.inRack() {
			n++
		}
	}
	return n
}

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
// drawn for. The most certain ones come first: they say which of several cables they are.
func mergeReports(links []*topoLink, reports []netLink) []*topoLink {
	slices.SortStableFunc(reports, func(x, y netLink) int {
		return cmp.Or(cmp.Compare(y.certainty(), x.certainty()), newestFirst(x.seen, y.seen))
	})
	reports = slices.DeleteFunc(reports, func(r netLink) bool { return confirm(links, r) })
	for i, r := range reports {
		if !confirm(links, r) { // or one before it was the same link
			links = addReport(links, r, reports[i+1:])
		}
	}
	return links
}

// confirm marks the links that a report is about, if there are any.
func confirm(links []*topoLink, r netLink) bool {
	var over []*topoLink
	for _, l := range links {
		if l.canBe(r) {
			l.report(r)
			over = append(over, l)
		}
	}
	if len(over) == 1 {
		over[0].name(r)
	}
	return len(over) > 0
}

// canBe reports whether r can be about this link.
func (l *topoLink) canBe(r netLink) bool {
	r = l.along(r)
	return l.a.d == r.a.d && l.b.d == r.b.d && samePort(l.a, l.asA, r.a) && samePort(l.b, l.asB, r.b)
}

// along turns a report between the same devices the way that this link goes.
func (l *topoLink) along(r netLink) netLink {
	if l.a.d != r.a.d {
		r.a, r.b = r.b, r.a
	}
	return r
}

// samePort reports whether an end of a link can be this port, as far as both are known. An end that
// no report has named yet can also be a port with a number that the rack doesn't have, because an outlet
// has it for example.
func samePort(end netPort, as int, p netPort) bool {
	return end.number == 0 || p.number == 0 || p.number == end.number || p.number == as || as == 0 && !p.inRack()
}

// inRack reports whether the rack has a network port of this number.
func (p netPort) inRack() bool {
	_, ok := p.d.rackPort(p.number)
	return ok
}

func (l *topoLink) report(r netLink) {
	if l.reported && newestFirst(l.seen, r.seen) <= 0 {
		return
	}
	l.reported, l.seen, l.shared = true, r.seen, r.shared
	if r.seen.IsZero() {
		l.mbps = r.mbps
	}
}

// name takes over the ports that a report names.
func (l *topoLink) name(r netLink) {
	r = l.along(r)
	if len(l.cables) == 0 && (l.asA == 0 && r.a.number > 0 || l.asB == 0 && r.b.number > 0) {
		if seen := r.portsSeen(); newestFirst(l.named, seen) < 0 {
			l.named = seen
		}
	}
	l.a.number, l.b.number = cmp.Or(l.a.number, r.a.number), cmp.Or(l.b.number, r.b.number)
	l.asA, l.asB = cmp.Or(l.asA, r.a.number), cmp.Or(l.asB, r.b.number)
}

// addReport adds a link that no cable is drawn for from end to end. A cable that ends at a patch panel
// goes on behind it, and this says to where. later are the reports that come after it.
func addReport(links []*topoLink, r netLink, later []netLink) []*topoLink {
	to := r.b
	near, far := freeRun(links, r.a, r.b, later), freeRun(links, r.b, r.a, later)
	if near == nil {
		near, far, to = far, nil, r.a
	}
	if near == nil {
		near = &topoLink{a: r.a, b: r.b}
		links = append(links, near)
	} else {
		near.via, near.b = append(near.via, near.b), to
	}
	if far != nil {
		far.flip()
		near.via = append(append(near.via, far.a), far.via...)
		near.cables = append(near.cables, far.cables...)
		near.b = far.b
		links = slices.DeleteFunc(links, func(l *topoLink) bool { return l == far })
	}
	near.report(r)
	near.name(r)
	return links
}

// freeRun finds the cable to a patch panel that a link from end to peer runs over. Without the port, no
// other link of the device may be left that could be the one on that cable.
func freeRun(links []*topoLink, end, peer netPort, later []netLink) *topoLink {
	run := openRun(links, end)
	if run == nil || run.a.number == end.number {
		return run
	}
	rival := func(o netLink) bool {
		if o.b.d == end.d {
			o.a, o.b = o.b, o.a
		}
		return o.a.d == end.d && samePort(run.a, run.asA, o.a) && (o.b.d != peer.d || !samePort(o.b, o.b.number, peer))
	}
	for _, l := range links {
		if l != run && rival(netLink{a: l.a, b: l.b}) {
			return nil
		}
	}
	for _, o := range later {
		if rival(o) && !slices.ContainsFunc(links, func(l *topoLink) bool { return len(l.cables) > 0 && l.canBe(o) }) {
			return nil
		}
	}
	return run
}

// openRun finds the cable that leaves this port and ends at a patch panel, and turns it to start
// here. When the port isn't known, the device must have only one such cable.
func openRun(links []*topoLink, end netPort) *topoLink {
	var found *topoLink
	for _, l := range links {
		if l.b.d == end.d && l.a.d.passive() {
			l.flip()
		}
		if l.a.d == end.d && l.b.d.passive() && samePort(l.a, l.asA, end) {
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
	l.asA, l.asB = l.asB, l.asA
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
		seen[at] = append(seen[at], netLink{a: at, b: netPort{d: d}, seen: cmp.Or(c.PortSeen, c.LastSeen)})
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
		slices.SortFunc(on, func(x, y netLink) int {
			return cmp.Or(cmp.Compare(place(x.b.d), place(y.b.d)), newestFirst(x.seen, y.seen))
		})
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
