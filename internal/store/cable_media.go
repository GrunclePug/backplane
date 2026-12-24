package store

import "strings"

// powerToData is the worst cableMismatch: the ports themselves don't go together, whatever the cable.
const powerToData = "a power port only connects to another power port. Add one to the device if it has none"

// cableMismatch says why a cable of cableType can't join ports of kindA and kindB, or returns "" when it can.
// It only names what no adapter or transceiver explains: power mixed with data. Cable types it doesn't know
// (imported ones) and "other" fit everywhere.
func cableMismatch(kindA, kindB, cableType string) string {
	powerA := NormalizePortKind(kindA) == "power"
	powerB := NormalizePortKind(kindB) == "power"
	if powerA != powerB {
		return powerToData
	}
	switch strings.ToLower(strings.TrimSpace(cableType)) {
	case "power":
		if !powerA {
			return "a power cable only fits power ports, choose another cable type"
		}
	case "cat5e", "cat6", "cat6a", "dac", "fiber_om4", "fiber_os2", "coax", "console":
		if powerA {
			return "power ports need a power cable, set the cable type to Power"
		}
	}
	return ""
}
