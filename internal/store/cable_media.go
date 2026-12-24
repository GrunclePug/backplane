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

// Hint says what c needs besides its two ports, or returns "" when it needs nothing. Such a cable is allowed,
// because backplane doesn't always know what is plugged in between.
func (c Cable) Hint() string {
	jack, cage, keystone := false, false, false
	for _, kind := range []string{c.PortAKind, c.PortBKind} {
		switch NormalizePortKind(kind) {
		case "rj45", "console":
			jack = true
		case "sfp", "sfp_plus", "sfp28", "qsfp":
			cage = true
		case "keystone":
			keystone = true
		}
	}
	switch strings.ToLower(strings.TrimSpace(c.CableType)) {
	case "dac":
		if jack || keystone {
			return "A DAC only plugs into SFP and QSFP ports. Use a copper cable for the other kinds."
		}
	case "fiber_om4", "fiber_os2":
		if jack {
			return "Fiber needs a media converter at an RJ45 port."
		}
	case "cat5e", "cat6", "cat6a":
		if cage {
			return "A copper cable needs an RJ45 transceiver in an SFP or QSFP port."
		}
	}
	return ""
}
