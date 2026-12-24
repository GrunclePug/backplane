package store

// DepthClash is a front and a rear device that share a unit and are deeper together than their rack. The depth of a
// shelf or monitor is that of the deepest thing on it.
type DepthClash struct {
	Front, Rear Device
	RackMM      int
}

// DepthClashes finds the devices of a rack that meet in the middle. A rack or device without a depth is left out.
func DepthClashes(rack Rack, devs []Device) []DepthClash {
	if rack.DepthMM <= 0 {
		return nil
	}
	hosted := make(map[int64]int)
	for _, d := range devs {
		if d.IsHosted() {
			hosted[*d.ParentDeviceID] = max(hosted[*d.ParentDeviceID], d.DepthMM)
		}
	}
	var front, rear []Device
	for _, d := range devs {
		if d.IsHosted() {
			continue
		}
		if d.DepthMM = max(d.DepthMM, hosted[d.ID]); d.DepthMM <= 0 {
			continue
		}
		switch d.Face {
		case "front":
			front = append(front, d)
		case "rear":
			rear = append(rear, d)
		}
	}
	var out []DepthClash
	for _, f := range front {
		for _, r := range rear {
			if f.DepthMM+r.DepthMM > rack.DepthMM && rangesOverlap(f.UPosition, f.UHeight, r.UPosition, r.UHeight) {
				out = append(out, DepthClash{Front: f, Rear: r, RackMM: rack.DepthMM})
			}
		}
	}
	return out
}
