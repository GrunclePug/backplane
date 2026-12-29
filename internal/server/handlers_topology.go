package server

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) handleTopology(w http.ResponseWriter, r *http.Request) {
	data, err := s.topologyData(r.Context(), r.URL.Query().Get("site"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.TopologyPage(s.pageMeta(r, "Network map", "racks"), data))
}

func (s *Server) handleTopologyFragment(w http.ResponseWriter, r *http.Request) {
	data, err := s.topologyData(r.Context(), r.URL.Query().Get("site"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.TopologyFragment(data))
}

// topologyData loads one site: the one asked for, or the first that has something on its map.
func (s *Server) topologyData(ctx context.Context, site string) (views.TopologyData, error) {
	racks, err := s.store.ListRacks(ctx)
	if err != nil {
		return views.TopologyData{}, err
	}
	devices, err := s.store.ListAllDevices(ctx)
	if err != nil {
		return views.TopologyData{}, err
	}
	sites, err := s.store.ListSites(ctx)
	if err != nil {
		return views.TopologyData{}, err
	}
	racks = slices.DeleteFunc(racks, store.Rack.IsBlueprint)
	asked := func(st store.Site) bool { return strconv.FormatInt(st.ID, 10) == site }
	sites = slices.DeleteFunc(sites, func(st store.Site) bool {
		return !asked(st) &&
			!slices.ContainsFunc(s.ints.Live().ListDevices(0), func(ld store.LiveDevice) bool { return ld.SiteID == st.ID }) &&
			!slices.ContainsFunc(racks, func(r store.Rack) bool {
				return r.SiteID == st.ID && slices.ContainsFunc(devices, func(d store.Device) bool { return d.RackID == r.ID })
			})
	})
	if len(sites) == 0 {
		return views.TopologyData{}, nil
	}
	siteID := sites[max(slices.IndexFunc(sites, asked), 0)].ID

	n, err := s.siteDevices(ctx, siteID)
	if err != nil {
		return views.TopologyData{}, err
	}
	var cables []store.Cable
	for _, r := range racks {
		if r.SiteID == siteID {
			list, err := s.store.ListRackCables(ctx, r.ID)
			if err != nil {
				return views.TopologyData{}, err
			}
			cables = append(cables, list...)
		}
	}
	data := drawTopology(s.buildTopology(n, cables))
	data.Sites, data.SiteID = sites, siteID
	return data, nil
}

// Widths on the map, in pixels.
const (
	topoNodeWidth = 184.0
	topoColumn    = topoNodeWidth + 96
	topoArcRoom   = 110.0 // for lines between two devices of the last column
)

var topoRanks = []string{"gateway", "switch", "ap", "server", "nas"}

// drawTopology turns the graph into what the page shows.
func drawTopology(t topology) views.TopologyData {
	index := map[*netDevice]int{}
	var nodes []layoutNode
	var data views.TopologyData
	linked := map[*netDevice]bool{}
	for _, l := range t.links {
		linked[l.a.d], linked[l.b.d] = true, true
	}
	ids := make([]string, 0, len(t.devices))
	var devices []*netDevice
	for _, d := range t.devices {
		if !linked[d] {
			data.Loose = append(data.Loose, topoNode(d))
			continue
		}
		index[d] = len(nodes)
		rank := slices.Index(topoRanks, d.role())
		if rank < 0 {
			rank = len(topoRanks)
		}
		nodes = append(nodes, layoutNode{role: d.role(), rank: rank, name: strings.ToLower(d.name())})
		devices, ids = append(devices, d), append(ids, topoID(d))
	}
	slices.SortFunc(data.Loose, func(a, b views.TopoNode) int { return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })

	var edges [][2]int
	between := map[[2]int][]*topoLink{}
	for _, l := range t.links {
		e := [2]int{index[l.a.d], index[l.b.d]}
		if between[e] == nil && between[[2]int{e[1], e[0]}] != nil {
			e = [2]int{e[1], e[0]}
		}
		if between[e] == nil {
			edges = append(edges, e)
		}
		between[e] = append(between[e], l)
	}
	at, lanes, height := layoutTopology(nodes, edges)
	data.Height = int(height)
	// Links read from the gateway outwards, on the map and in the list.
	for i, e := range edges {
		if at[e[1]].col < at[e[0]].col {
			edges[i] = [2]int{e[1], e[0]}
			between[edges[i]], lanes[edges[i]] = between[e], lanes[e]
		}
	}
	slices.SortFunc(edges, func(x, y [2]int) int {
		return cmp.Or(cmp.Compare(at[x[0]].col, at[y[0]].col), cmp.Compare(at[x[0]].y, at[y[0]].y), cmp.Compare(at[x[1]].y, at[y[1]].y))
	})

	// Links of one state between two devices share a line.
	type line struct {
		views.TopoLine
		edge  [2]int
		links []*topoLink
	}
	var lines []line
	for _, e := range edges {
		for _, state := range views.TopoStates {
			ln := line{edge: e, TopoLine: views.TopoLine{ID: ids[e[0]] + "-" + ids[e[1]] + "-" + state, State: state}}
			for _, l := range between[e] {
				if l.state() == state {
					if l.a.d != devices[e[0]] {
						l.flip()
					}
					ln.links = append(ln.links, l)
				}
			}
			if len(ln.links) == 0 {
				continue
			}
			slices.SortFunc(ln.links, func(x, y *topoLink) int {
				return cmp.Or(cmp.Compare(x.a.number, y.a.number), cmp.Compare(x.b.number, y.b.number))
			})
			for _, l := range ln.links {
				data.Links = append(data.Links, topoRow(l))
			}
			first := data.Links[len(data.Links)-len(ln.links)]
			ln.Label = topoLabel(ln.links)
			ln.Title = fmt.Sprintf("%s to %s", first.A.Name, first.B.Name)
			ln.URL = "#" + first.ID
			if len(ln.links) == 1 {
				ln.URL = cmp.Or(first.A.PortURL, first.B.PortURL, ln.URL)
			}
			lines = append(lines, ln)
		}
	}

	// Lines that arrive at a device are spread over its edge, in the order they come from.
	arriving := make([][]int, len(nodes))
	last := 0
	for i, ln := range lines {
		a, b := at[ln.edge[0]], at[ln.edge[1]]
		last = max(last, a.col, b.col)
		if a.col < b.col {
			arriving[ln.edge[1]] = append(arriving[ln.edge[1]], i)
		}
	}
	comesFrom := func(i int) float64 {
		if l := lanes[lines[i].edge]; len(l) > 0 {
			return l[len(l)-1]
		}
		return at[lines[i].edge[0]].y
	}
	endY := make([]float64, len(lines))
	for n, list := range arriving {
		slices.SortStableFunc(list, func(x, y int) int { return cmp.Compare(comesFrom(x), comesFrom(y)) })
		step := min(15, 32/float64(max(len(list)-1, 1)))
		for k, i := range list {
			endY[i] = at[n].y + (float64(k)-float64(len(list)-1)/2)*step
		}
	}
	width := float64(last)*topoColumn + topoNodeWidth
	for i, ln := range lines {
		a, b := at[ln.edge[0]], at[ln.edge[1]]
		x0, x1 := float64(a.col)*topoColumn+topoNodeWidth, float64(b.col)*topoColumn
		var p strings.Builder
		fmt.Fprintf(&p, "M%g %g", x0, a.y)
		if a.col == b.col {
			// Two devices of one column: around their right side.
			x := x0 + 44
			fmt.Fprintf(&p, "C%g %g %g %g %g %g", x, a.y, x, b.y, x0, b.y)
			ln.LabelX, ln.LabelY, ln.LabelAnchor = int(x0+40), int((a.y+b.y)/2), "start"
			if a.col == last {
				width = max(width, x0+topoArcRoom)
			}
		} else {
			x, y := x0, a.y
			curve := func(toX, toY float64) {
				mid := (x + toX) / 2
				fmt.Fprintf(&p, "C%g %g %g %g %g %g", mid, y, mid, toY, toX, toY)
				x, y = toX, toY
			}
			for k, laneY := range lanes[ln.edge] {
				from := float64(a.col+1+k) * topoColumn
				curve(from, laneY)
				x = from + topoNodeWidth
				fmt.Fprintf(&p, "H%g", x)
			}
			curve(x1, endY[i])
			ln.LabelX, ln.LabelY, ln.LabelAnchor = int(x1-10), int(endY[i]), "end"
		}
		ln.Path = p.String()
		lines[i] = ln
	}
	data.Width = int(width)

	// What lights up for a device: its own links, and the way to the gateway. That way avoids links
	// that are down, as long as there is another.
	up := make([]int, len(nodes)) // the line towards the gateway
	var reached []int
	for i := range up {
		up[i] = -1
		if nodes[i].role == "gateway" {
			reached = append(reached, i)
		}
	}
	for _, evenDown := range []bool{false, true} {
		for k := 0; k < len(reached); k++ {
			for i, ln := range lines {
				a, b := ln.edge[0], ln.edge[1]
				if b == reached[k] {
					a, b = b, a
				}
				if a == reached[k] && !slices.Contains(reached, b) && (evenDown || ln.State != views.TopoDown) {
					up[b] = i
					reached = append(reached, b)
				}
			}
		}
	}
	wayUp := func(n int) (out []string) {
		for up[n] >= 0 {
			ln := lines[up[n]]
			n = ln.edge[0] + ln.edge[1] - n
			out = append(out, ln.ID, ids[n])
		}
		return out
	}
	for i, d := range devices {
		node := topoNode(d)
		node.X, node.Y = int(float64(at[i].col)*topoColumn), int(at[i].y-topoNodeHeight/2)
		trace := append([]string{ids[i]}, wayUp(i)...)
		for _, ln := range lines {
			if ln.edge[0] == i || ln.edge[1] == i {
				trace = append(trace, ln.ID, ids[ln.edge[0]], ids[ln.edge[1]])
			}
		}
		node.Trace = traceList(trace)
		data.Nodes = append(data.Nodes, node)
	}
	for _, ln := range lines {
		ln.Trace = traceList(append(wayUp(ln.edge[0]), ln.ID, ids[ln.edge[0]], ids[ln.edge[1]]))
		data.Lines = append(data.Lines, ln.TopoLine)
	}
	// From left to right and down, which is also the order for the keyboard.
	slices.SortFunc(data.Nodes, func(a, b views.TopoNode) int { return cmp.Or(cmp.Compare(a.X, b.X), cmp.Compare(a.Y, b.Y)) })
	return data
}

func traceList(ids []string) string {
	slices.Sort(ids)
	return strings.Join(slices.Compact(ids), " ")
}

func topoID(d *netDevice) string {
	if d.rack.ID > 0 {
		return fmt.Sprintf("topo-d%d", d.rack.ID)
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(d.live[0].ExternalID))
	return fmt.Sprintf("topo-l%d-%08x", d.live[0].IntegrationID, h.Sum32())
}

func topoNode(d *netDevice) views.TopoNode {
	n := views.TopoNode{ID: topoID(d), Kind: d.role(), Name: d.name(), About: d.rack.Model, URL: "/integrations"}
	if d.rack.ID > 0 {
		n.URL = fmt.Sprintf("/racks/%d?highlight_device=%d", d.rack.RackID, d.rack.ID)
	}
	var states []views.HomeUnit
	for _, l := range d.live {
		n.About = cmp.Or(n.About, l.Model)
		if l.State != "" && (!l.Stale || len(states) == 0) {
			states = append(states, liveState(l.LiveDevice, nil))
		}
	}
	n.Icon, n.Status = joinStates(states)
	return n
}

// state sorts a link by what is known about it.
func (l *topoLink) state() string {
	switch {
	case l.down:
		return views.TopoDown
	case !l.reported || !l.seen.IsZero():
		return views.TopoUnsure
	case len(l.cables) == 0 && !l.shared && l.a.d.rack.ID > 0 && l.a.d.rack.RackID == l.b.d.rack.RackID:
		return views.TopoUndrawn // cables can only be drawn inside a rack
	}
	return views.TopoLive
}

func topoRow(l *topoLink) views.TopoLink {
	row := views.TopoLink{
		ID: fmt.Sprintf("link-%s.%d-%s.%d", topoID(l.a.d), l.a.number, topoID(l.b.d), l.b.number),
		A:  topoRowEnd(l.a), B: topoRowEnd(l.b),
		State: l.state(), Seen: l.seen, PortsSeen: l.named, SpeedMbps: l.mbps, VLAN: l.vlan, Network: l.network,
	}
	for _, p := range l.via {
		end := topoRowEnd(p)
		row.Via = append(row.Via, strings.TrimSpace(end.Name+" "+end.Port))
	}
	for _, c := range l.cables {
		if kind := views.FormatCableType(c.CableType); !slices.Contains(row.Cables, kind) {
			row.Cables = append(row.Cables, kind)
		}
	}
	return row
}

func topoRowEnd(e netPort) views.TopoEnd {
	out := views.TopoEnd{Name: e.d.name(), URL: topoNode(e.d).URL}
	if p, ok := e.d.livePort(e.number); ok {
		out.Port = p.Name
	}
	if p, ok := e.d.rackPort(e.number); ok {
		out.Port = p.Name
		out.PortURL = fmt.Sprintf("/racks/%d?highlight_port=%d", e.d.rack.RackID, p.ID)
	}
	if out.Port == "" && e.number > 0 {
		out.Port = fmt.Sprintf("Port %d", e.number)
	}
	return out
}

// topoLabel says on the map what the links of a line run at.
func topoLabel(links []*topoLink) string {
	speed, vlan := links[0].mbps, links[0].vlan
	for _, l := range links {
		if l.mbps != speed {
			speed = 0
		}
		if l.vlan != vlan {
			vlan = ""
		}
	}
	label := views.FormatPortSpeed(speed)
	if links[0].state() == views.TopoDown {
		label = "Down"
	}
	switch n := len(links); {
	case n > 1 && label != "":
		label = fmt.Sprintf("%d × %s", n, label)
	case n > 1:
		label = fmt.Sprintf("%d links", n)
	}
	// Everything is on VLAN 1 until someone says otherwise.
	if vlan != "" && vlan != "0" && vlan != "1" {
		label = strings.TrimSpace(label + " VLAN " + vlan)
	}
	return label
}
