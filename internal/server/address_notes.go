package server

import (
	"cmp"
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// addressNotes compares a network's list with what the DNS and DHCP servers of its site say.
func (s *Server) addressNotes(ctx context.Context, selected store.Network, networks []store.Network, devices []store.Device) (views.AddressNotes, error) {
	names, leases := s.ints.Live().LocalNames(selected.SiteID), s.ints.Live().ListLeases(selected.SiteID)
	if len(names) == 0 && len(leases) == 0 {
		return views.AddressNotes{}, nil
	}
	// A machine can have addresses in several networks, so its name is looked up in all of them.
	var atSite []store.Network
	var allocs []store.IPAllocation
	for _, n := range networks {
		if n.SiteID != selected.SiteID {
			continue
		}
		atSite = append(atSite, n)
		list, err := s.store.ListIPAllocations(ctx, n.ID)
		if err != nil {
			return views.AddressNotes{}, err
		}
		allocs = append(allocs, list...)
	}
	racks, err := s.store.ListRacks(ctx)
	if err != nil {
		return views.AddressNotes{}, err
	}
	planned := make(map[int64]bool)
	for _, d := range devices {
		planned[d.ID] = slices.ContainsFunc(racks, func(r store.Rack) bool { return r.ID == d.RackID && r.IsBlueprint() })
	}
	return compareAddresses(selected, atSite, allocs, planned, names, leases), nil
}

// compareAddresses finds where names and leases contradict allocs, the lists of all networks at
// the site, as far as it concerns the network netw. Devices that are only planned don't count:
// their addresses may still be in use by what they replace.
func compareAddresses(netw store.Network, atSite []store.Network, allocs []store.IPAllocation, planned map[int64]bool, names []integrations.LocalName, leases []store.LiveLease) views.AddressNotes {
	notes := views.AddressNotes{Names: make(map[string][]string)}
	prefix, err := netip.ParsePrefix(netw.CIDR)
	if err != nil {
		return notes
	}
	inNetwork := func(ip string) bool {
		addr, err := netip.ParseAddr(ip)
		return err == nil && prefix.Contains(addr)
	}
	known := make(map[string]bool) // addresses that the site's networks or their lists have
	know := func(ip string) {
		if addr, err := netip.ParseAddr(strings.TrimSpace(ip)); err == nil {
			known[addr.String()] = true
		}
	}
	for _, n := range atSite {
		know(n.Gateway)
		for ip := range strings.SplitSeq(n.DNS, ",") {
			know(ip)
		}
	}
	var active []store.IPAllocation
	for _, a := range allocs {
		know(a.IP)
		if a.DeviceID == nil || !planned[*a.DeviceID] {
			active = append(active, a)
		}
	}

	unlisted := make(map[string][]string)
	for _, n := range names {
		for _, ip := range n.Addrs {
			addOnce(notes.Names, ip, n.Name)
		}
		if n.Alias { // leads to another machine on purpose
			continue
		}
		// A name may also lead to an address of another machine on purpose, such as a reverse proxy.
		// Many machines are only listed with IPv4, so a good IPv4 address is enough for IPv6, but
		// not the other way round.
		v6 := prefix.Addr().Is6()
		if !slices.ContainsFunc(n.Addrs, func(ip string) bool { return known[ip] && (v6 || !strings.Contains(ip, ":")) }) {
			if note, differs := nameNote(n, active, v6); differs {
				if slices.ContainsFunc(slices.Concat(note.DNS, note.Listed), inNetwork) {
					notes.Moved = addNameNote(notes.Moved, note)
				}
				continue
			}
		}
		for _, ip := range n.Addrs {
			if inNetwork(ip) && !known[ip] {
				addOnce(unlisted, ip, n.Name)
			}
		}
	}
	for ip, names := range unlisted {
		notes.Unlisted = append(notes.Unlisted, views.UnlistedNote{IP: ip, Names: names})
	}

	for _, a := range active {
		if a.NetworkID != netw.ID || a.Status != "static" && a.Status != "reserved" {
			continue
		}
		mac, err := net.ParseMAC(a.MAC)
		if err != nil {
			continue
		}
		for _, l := range leases {
			// The page already shows a conflict that was found on the network itself.
			if l.IP != a.IP || l.MAC == "" || l.MAC == mac.String() || strings.EqualFold(l.MAC, a.ConflictMAC) {
				continue
			}
			// The machine itself can ask with another of its network cards.
			if l.Hostname != "" && strings.EqualFold(firstLabel(l.Hostname), firstLabel(cmp.Or(a.Hostname, a.DeviceName))) {
				continue
			}
			note := views.LeaseNote{IP: a.IP, Host: cmp.Or(a.Hostname, a.DeviceName), MAC: a.MAC, LeaseHost: l.Hostname, LeaseMAC: l.MAC}
			if !slices.Contains(notes.Leases, note) {
				notes.Leases = append(notes.Leases, note)
			}
		}
	}

	for _, names := range notes.Names {
		slices.Sort(names)
	}
	for _, m := range notes.Moved {
		slices.Sort(m.Names)
	}
	for _, u := range notes.Unlisted {
		slices.Sort(u.Names)
	}
	slices.SortFunc(notes.Moved, func(a, b views.NameNote) int {
		return cmp.Or(cmp.Compare(a.Host, b.Host), slices.Compare(a.DNS, b.DNS))
	})
	slices.SortFunc(notes.Unlisted, func(a, b views.UnlistedNote) int {
		aa, _ := netip.ParseAddr(a.IP)
		ab, _ := netip.ParseAddr(b.IP)
		return aa.Compare(ab)
	})
	return notes
}

// nameNote compares the addresses that a name leads to with those its machine is listed with, of
// one IP version: many machines are only listed with IPv4.
func nameNote(n integrations.LocalName, allocs []store.IPAllocation, v6 bool) (note views.NameNote, differs bool) {
	note.Names = []string{n.Name}
	for _, ip := range n.Addrs {
		if strings.Contains(ip, ":") == v6 {
			note.DNS = append(note.DNS, ip)
		}
	}
	slices.Sort(note.DNS) // each server has its own order
	for _, a := range allocs {
		if host := cmp.Or(a.Hostname, a.DeviceName); n.Is(host) && strings.Contains(a.IP, ":") == v6 {
			note.Host = cmp.Or(note.Host, host)
			note.Listed = append(note.Listed, a.IP)
		}
	}
	return note, len(note.DNS) > 0 && len(note.Listed) > 0
}

func firstLabel(name string) string {
	label, _, _ := strings.Cut(name, ".")
	return label
}

// addNameNote adds note, or only its name when that is one more for the same contradiction:
// records often hold both nas and nas.lan, and a second DNS server repeats them.
func addNameNote(notes []views.NameNote, note views.NameNote) []views.NameNote {
	for i, have := range notes {
		if have.Host == note.Host && slices.Equal(have.DNS, note.DNS) {
			if !slices.Contains(have.Names, note.Names[0]) {
				notes[i].Names = append(have.Names, note.Names[0])
			}
			return notes
		}
	}
	return append(notes, note)
}

func addOnce(m map[string][]string, key, value string) {
	if !slices.Contains(m[key], value) {
		m[key] = append(m[key], value)
	}
}

// dnsNamesOf returns the names that lead to ip at a site.
func (s *Server) dnsNamesOf(siteID int64, ip string) []string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return nil
	}
	var out []string
	for _, n := range s.ints.Live().LocalNames(siteID) {
		if slices.Contains(n.Addrs, addr.String()) {
			out = append(out, n.Name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
