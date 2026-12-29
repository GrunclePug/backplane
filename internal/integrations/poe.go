package integrations

import (
	"maps"
	"slices"
	"strconv"
	"strings"
)

// poePort is how the POWER-ETHERNET-MIB numbers a port: the box in a stack, and the port in it.
type poePort struct{ box, number int }

type poeState struct{ enabled, active bool }

func poePortOf(oid, root string) (poePort, bool) {
	box, number, ok := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(oid, root), "."), ".")
	b, errB := strconv.Atoi(box)
	n, errN := strconv.Atoi(number)
	return poePort{b, n}, ok && errB == nil && errN == nil
}

// poeByInterface puts PoE ports on their interfaces, by ifIndex. The MIB doesn't say what its numbers
// are: some switches use the ifIndex, others the number of the port. portTable is the switch's own
// list of which interface has which port number. A PoE port that could be two interfaces is left out,
// and so are all of them without that list.
func poeByInterface(poe map[poePort]poeState, portTable map[int]int, physical func(ifIndex int) bool) map[int]poeState {
	out := map[int]poeState{}
	if len(portTable) == 0 {
		return out
	}
	lastPort := slices.Max(slices.Collect(maps.Keys(portTable)))
	portsOn := map[int]int{} // how many port numbers an interface has
	for _, ifIndex := range portTable {
		portsOn[ifIndex]++
	}

	// What the numbers can be, judged by all of them together.
	ifIndexes, portNumbers := true, false
	numbers, boxes := map[int]bool{}, map[int]bool{}
	for p := range poe {
		ifIndexes = ifIndexes && physical(p.number) && !numbers[p.number]
		portNumbers = portNumbers || p.number <= lastPort
		numbers[p.number], boxes[p.box] = true, true
	}
	// Each box may count from 1, and the list doesn't know boxes. Only numbers that go on from one box
	// to the next are those of the whole switch.
	perBox := !boxes[1] || len(boxes) > 1 && !ifIndexes

	for p, state := range poe {
		ifIndex := portTable[p.number]
		switch {
		case ifIndexes && !portNumbers:
			out[p.number] = state
		case perBox || portsOn[ifIndex] != 1:
		case !ifIndexes || ifIndex == p.number:
			out[ifIndex] = state
		}
	}
	return out
}
