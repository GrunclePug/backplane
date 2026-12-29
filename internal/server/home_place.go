package server

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// homeRoom is what the drawing of the racks is worked out from.
type homeRoom struct {
	racks   []store.Rack
	devices []store.Device
	live    store.RackLiveState
	hosts   []store.ManagedHostWithStatus
	systems []integrations.System
}

// homePlaces hands out the lines of the home page to the devices they belong to.
type homePlaces struct {
	live     store.RackLiveState
	children map[int64][]store.Device
	byDevice map[int64]*views.HomeMachine
	byGuest  map[store.GuestRef]*views.HomeMachine
	byName   map[string]*views.HomeMachine // machines that aren't linked to anything
	systems  []integrations.System
	lines    []views.HomeSystem // of the same systems
	placed   map[string]bool
}

// placeHome puts every machine and system where it stands: in its rack, or beside the racks.
func placeHome(data *views.HomeData, room homeRoom) {
	p := homePlaces{
		live: room.live, systems: room.systems, lines: data.Systems, placed: map[string]bool{},
		children: map[int64][]store.Device{}, byDevice: map[int64]*views.HomeMachine{}, byGuest: map[store.GuestRef]*views.HomeMachine{}, byName: map[string]*views.HomeMachine{},
	}
	for i := range data.Machines {
		m := &data.Machines[i]
		h := room.hosts[slices.IndexFunc(room.hosts, func(h store.ManagedHostWithStatus) bool { return h.Host.ID == m.ID })].Host
		switch {
		case h.DeviceID != nil:
			p.byDevice[*h.DeviceID] = m
		case h.Guest != nil:
			p.byGuest[*h.Guest] = m
		default:
			p.byName[strings.ToLower(h.Name)] = m
		}
	}
	inRack := map[int64][]store.Device{}
	for _, d := range room.devices {
		inRack[d.RackID] = append(inRack[d.RackID], d)
		if d.IsHosted() {
			p.children[*d.ParentDeviceID] = append(p.children[*d.ParentDeviceID], d)
		}
	}
	for _, r := range room.racks {
		// A rack where nothing is connected is a plan, or not set up yet.
		if r.Mode == "blueprint" || !slices.ContainsFunc(inRack[r.ID], func(d store.Device) bool {
			return d.Face != "rear" && (d.IntegrationID != nil || p.machineOn(d) != nil)
		}) {
			continue
		}
		rack := views.HomeRack{ID: r.ID, Name: r.Name}
		for _, row := range views.BuildRackRows(r, inRack[r.ID], "front", nil) {
			if row.Device != nil {
				rack.Units = append(rack.Units, p.unit(*row.Device))
				data.Screen = data.Screen || row.Device.Category == "monitor"
			} else if n := len(rack.Units); n > 0 && rack.Units[n-1].Kind == "gap" {
				rack.Units[n-1].Height++
			} else {
				rack.Units = append(rack.Units, views.HomeUnit{Kind: "gap", Height: 1})
			}
		}
		data.Racks = append(data.Racks, rack)
	}
	for i := range data.Machines {
		if m := &data.Machines[i]; !p.placed[machineKey(m.ID)] {
			data.Beside = append(data.Beside, machineUnit(m))
		}
	}
	for i := range p.lines {
		if s := &p.lines[i]; !p.placed[s.ID] {
			data.Beside = append(data.Beside, views.HomeUnit{Name: s.Name, Icon: s.Icon, Status: s.Status, System: s})
		}
	}
}

func machineKey(id int64) string { return fmt.Sprintf("machine-%d", id) }

func machineUnit(m *views.HomeMachine) views.HomeUnit {
	return views.HomeUnit{Name: m.Name, Icon: m.Icon, Status: m.Status, Machine: m}
}

// machineOn finds the machine that runs on a device: the one linked to it, or one of the same name.
func (p *homePlaces) machineOn(d store.Device) *views.HomeMachine {
	if m := p.byDevice[d.ID]; m != nil {
		return m
	}
	if m := p.byName[strings.ToLower(d.Name)]; m != nil && !p.placed[machineKey(m.ID)] {
		return m
	}
	return nil
}

// unit describes a device of a rack, with what is known about the machine and the system on it.
func (p *homePlaces) unit(d store.Device) views.HomeUnit {
	u := views.HomeUnit{Kind: d.Category, Height: d.UHeight, Name: d.Name, RackID: d.RackID}
	var states []views.HomeUnit
	if m := p.machineOn(d); m != nil {
		p.placed[machineKey(m.ID)] = true
		u.Name, u.Machine, states = m.Name, m, append(states, machineUnit(m))
	}
	live, seen := p.live.Devices[d.ID]
	if i := p.systemOf(d, live); i >= 0 {
		s := &p.lines[i]
		p.placed[s.ID] = true
		u.System, states = s, append(states, views.HomeUnit{Icon: s.Icon, Status: s.Status})
		if u.Machine == nil {
			u.Name = s.Name
		}
	}
	if seen && live.State != "" && (!live.Stale || len(states) == 0) {
		states = append(states, liveState(live, p.live.Pools[d.ID]))
	}
	u.Icon, u.Status = joinStates(states)
	for _, g := range p.live.Guests[d.ID] {
		if m := cmp.Or(p.byGuest[g.Ref()], p.byName[strings.ToLower(g.Name)]); m != nil && !p.placed[machineKey(m.ID)] {
			p.placed[machineKey(m.ID)] = true
			u.Guests = append(u.Guests, machineUnit(m))
		}
	}
	for _, c := range p.children[d.ID] {
		u.Hosted = append(u.Hosted, p.unit(c))
	}
	return u
}

// systemOf finds the system that a device stands for: the only one of its integration, or the one it
// was connected to. Its name on the rack only counts when that finds none.
func (p *homePlaces) systemOf(d store.Device, live store.LiveDevice) int {
	if d.IntegrationID == nil {
		return -1
	}
	for _, name := range []string{d.ExternalID, live.Name, d.Name} {
		for i, s := range p.systems {
			if s.IntegrationID == *d.IntegrationID && !p.placed[p.lines[i].ID] &&
				(s.Product == integrations.ProductTrueNAS && live.Kind == "truenas_host" || strings.EqualFold(name, s.Name)) {
				return i
			}
		}
	}
	return -1
}

// liveState says what an integration reports about a device. One that is fine needs no words.
func liveState(d store.LiveDevice, pools []store.LivePool) views.HomeUnit {
	var bad []string
	for _, pl := range pools {
		if !pl.OK() {
			bad = append(bad, pl.PoolName)
		}
	}
	switch {
	case d.Stale:
		return views.HomeUnit{Icon: "off", Status: "State unknown"}
	case d.State == "offline":
		return views.HomeUnit{Icon: "bad", Status: "Offline"}
	case len(bad) == 1:
		return views.HomeUnit{Icon: "bad", Status: "Storage pool " + bad[0] + " has a problem"}
	case len(bad) > 1:
		return views.HomeUnit{Icon: "bad", Status: views.Sentence(views.NumberWord(len(bad))) + " storage pools have problems"}
	case d.State == "online":
		return views.HomeUnit{Icon: "ok"}
	}
	return views.HomeUnit{Icon: "wait", Status: views.Sentence(d.State)}
}

// joinStates makes one lamp and one line of several: the worst lamp, and the words of all that
// aren't fine. When all are fine, the first one speaks.
func joinStates(states []views.HomeUnit) (icon, status string) {
	if len(states) == 0 {
		return "", ""
	}
	order := []string{"bad", "busy", "wait", "off", "ok"}
	icon = slices.MinFunc(states, func(a, b views.HomeUnit) int {
		return cmp.Compare(slices.Index(order, a.Icon), slices.Index(order, b.Icon))
	}).Icon
	if icon == "ok" {
		return icon, states[0].Status
	}
	var words []string
	for _, s := range states {
		if s.Icon != "ok" && s.Status != "" {
			words = append(words, s.Status)
		}
	}
	return icon, strings.Join(words, ". ")
}

// machineForm tells the machines someone sits in front of, a laptop or a desktop, from servers. A
// word in one of its tags says so, or in one of its arcus profiles, like "work-laptop". Only the
// tag "server" overrules that.
func machineForm(m homeMachine) string {
	tags := m.Host.TagList()
	if slices.ContainsFunc(tags, func(t string) bool { return strings.EqualFold(t, "server") }) {
		return ""
	}
	for _, name := range slices.Concat(tags, m.v.Profiles) {
		for _, word := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return !unicode.IsLetter(r) }) {
			switch word {
			case "laptop", "laptops", "notebook", "notebooks":
				return "laptop"
			case "desktop", "desktops", "pc", "pcs", "workstation", "workstations":
				return "desktop"
			}
		}
	}
	return ""
}

// lately lists what was done to the machines in the last two weeks, newest first.
func lately(in homeInput, machines []homeMachine) []views.HomeLogLine {
	type event struct {
		at   time.Time
		text string
	}
	var events []event
	add := func(at *time.Time, text string) {
		if at != nil && in.now.Sub(*at) < 14*24*time.Hour {
			events = append(events, event{*at, text})
		}
	}
	for _, m := range machines {
		if j := m.runs.LastSucceeded; j != nil && j.StartedAt != nil && j.FinishedAt != nil {
			text := m.Host.Name + " updated in " + views.Minutes(j.FinishedAt.Sub(*j.StartedAt))
			if j.Actor == store.ActorSchedule {
				text = m.Host.Name + " updated itself in " + views.Minutes(j.FinishedAt.Sub(*j.StartedAt))
			}
			add(j.FinishedAt, text)
		}
		if j := m.runs.Last; j != nil && j.Status == "failed" {
			add(j.FinishedAt, "The update of "+m.Host.Name+" failed")
		}
	}
	for _, j := range in.actions {
		if j.Status != "succeeded" {
			continue
		}
		if j.Kind == "tend_approve_aur" {
			pkg, _, _ := fleet.ParseTargetAUR(j.TargetRef)
			add(j.FinishedAt, "Approved "+pkg)
		} else if j.HostName != "" {
			add(j.FinishedAt, "Restarted "+j.TargetRef+" on "+j.HostName)
		}
	}
	slices.SortStableFunc(events, func(a, b event) int { return b.at.Compare(a.at) })
	var out []views.HomeLogLine
	for _, e := range events[:min(len(events), 6)] {
		out = append(out, views.HomeLogLine{At: views.Sentence(views.Clock(e.at, in.now)), Text: e.text})
	}
	return out
}
