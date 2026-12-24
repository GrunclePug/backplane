package integrations

import (
	"cmp"
	"net"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// lldpNeighbour is what a neighbour says about itself: its name, its address, and the port that the
// cable is in.
type lldpNeighbour struct{ name, mac, port string }

// theNeighbour sums up who is on a port. A cable has one other end, so when several devices answer,
// something in between passes their messages on, and only their names are kept.
func theNeighbour(on []lldpNeighbour) lldpNeighbour {
	var one lldpNeighbour
	var names []string
	for i, n := range on {
		switch {
		case i == 0:
			one = n
		case n.mac != one.mac || n.mac == "" && n.name != one.name:
			one.mac, one.port = "", ""
		case n.port != one.port:
			one.port = "" // moved to another port, and the old message hasn't expired
		}
		if name := cmp.Or(n.name, n.mac); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) > 1 {
		return lldpNeighbour{name: strings.Join(names, ", ")}
	}
	return one
}

// lldpPortName picks the name of a port from its ID and its description. The ID is the short name
// that the device also uses elsewhere, such as "Gi0/1", unless it's an address or only a number.
func lldpPortName(id, desc string) string {
	id, desc = strings.TrimSpace(id), strings.TrimSpace(desc)
	_, notAddress := net.ParseMAC(id)
	_, notNumber := strconv.Atoi(id)
	if desc != "" && (id == "" || notAddress == nil || notNumber == nil) {
		return desc
	}
	return id
}

func isPrintable(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r == utf8.RuneError || !unicode.IsPrint(r) })
}
