package views

import (
	"fmt"
	"strconv"
	"time"

	"github.com/a-h/templ"

	"github.com/grunclepug/backplane/internal/store"
)

// TopologyData is the network map of a site: where everything goes, and the same links as a list.
type TopologyData struct {
	Sites         []store.Site
	SiteID        int64
	Nodes         []TopoNode
	Lines         []TopoLine
	Links         []TopoLink
	Loose         []TopoNode // devices without a link
	Width, Height int
}

// TopoNode is a device on the map.
type TopoNode struct {
	ID     string
	Kind   string
	Name   string
	About  string
	Icon   string // state of its lamp; empty when nothing reports it
	Status string
	URL    string
	X, Y   int
	Trace  string // IDs of what lights up with it
}

// TopoLine is a line on the map. It stands for all links of one state between two devices.
type TopoLine struct {
	ID             string
	State          string
	Title          string
	URL            string
	Path           string
	Label          string
	LabelX, LabelY int
	LabelAnchor    string
	Trace          string
}

// TopoLink is a link in the list.
type TopoLink struct {
	ID        string
	A, B      TopoEnd
	Via       []string // ports of patch panels
	Cables    []string
	SpeedMbps int
	VLAN      string
	Network   string
	State     string
	Seen      time.Time // when it was last reported, if that wasn't just now
	PortsSeen time.Time // the same for its ports
}

// TopoEnd is one end of a link.
type TopoEnd struct {
	Name, URL     string
	Port, PortURL string
}

// What is known about a link.
const (
	TopoLive    = "live"    // the network reports it
	TopoUndrawn = "undrawn" // and it has no cable in the rack
	TopoUnsure  = "unsure"  // nothing says so now: only a cable, or a report from before
	TopoDown    = "down"
)

// TopoStates lists them in the order of the legend.
var TopoStates = []string{TopoLive, TopoUndrawn, TopoUnsure, TopoDown}

var topoLegend = map[string]string{
	TopoLive: "Seen live", TopoUndrawn: "Seen live, no cable drawn", TopoUnsure: "Not confirmed", TopoDown: "Down",
}

func (d TopologyData) uses(state string) bool {
	for _, l := range d.Links {
		if l.State == state {
			return true
		}
	}
	return false
}

func (d TopologyData) url(path string) string {
	if d.SiteID == 0 {
		return path
	}
	return path + "?site=" + strconv.FormatInt(d.SiteID, 10)
}

// says puts the state of a link in words.
func (l TopoLink) says() string {
	if l.State == TopoUnsure && l.SpeedMbps > 0 {
		return "Up, but not confirmed"
	}
	return topoLegend[l.State]
}

// age says how old the report of a link is, or that of its ports.
func (l TopoLink) age() string {
	if l.Seen.IsZero() && !l.PortsSeen.IsZero() {
		return "Ports " + seenAgo(l.PortsSeen)
	}
	return Sentence(seenAgo(l.Seen))
}

func (l TopoLink) lamp() string {
	switch l.State {
	case TopoLive:
		return "ok"
	case TopoUndrawn:
		return "wait"
	case TopoDown:
		return "bad"
	}
	return "off"
}

func (l TopoLink) network() string {
	switch {
	case l.VLAN == "" || l.VLAN == "0":
		return l.Network
	case l.Network == "":
		return "VLAN " + l.VLAN
	}
	return l.Network + ", VLAN " + l.VLAN
}

func topoSize(d TopologyData) templ.Attributes {
	return templ.Attributes{"style": fmt.Sprintf("width:%dpx;height:%dpx", d.Width, d.Height)}
}

func topoAt(n TopoNode) templ.Attributes {
	return templ.Attributes{"style": fmt.Sprintf("left:%dpx;top:%dpx", n.X, n.Y)}
}
