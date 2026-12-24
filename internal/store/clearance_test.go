package store

import "testing"

func TestDepthClashes(t *testing.T) {
	shelf := int64(1)
	dev := func(id int64, u, height, depth int, face string) Device {
		return Device{ID: id, UPosition: u, UHeight: height, DepthMM: depth, Face: face}
	}
	hosted := dev(3, 5, 1, 650, "front")
	hosted.ParentDeviceID = &shelf
	for _, tc := range []struct {
		name  string
		depth int
		devs  []Device
		want  int
	}{
		{"exactly the depth of the rack", 900, []Device{dev(1, 5, 1, 600, "front"), dev(2, 5, 1, 300, "rear")}, 0},
		{"one millimetre too much", 900, []Device{dev(1, 5, 1, 601, "front"), dev(2, 5, 1, 300, "rear")}, 1},
		{"different units", 900, []Device{dev(1, 5, 1, 800, "front"), dev(2, 6, 1, 800, "rear")}, 0},
		{"one shared unit", 900, []Device{dev(1, 2, 4, 800, "front"), dev(2, 5, 2, 800, "rear")}, 1},
		{"two behind one", 900, []Device{dev(1, 1, 4, 800, "front"), dev(2, 1, 1, 200, "rear"), dev(3, 4, 1, 200, "rear")}, 2},
		{"same side", 900, []Device{dev(1, 5, 1, 800, "front"), dev(2, 5, 1, 800, "front")}, 0},
		{"depth not known", 900, []Device{dev(1, 5, 1, 0, "front"), dev(2, 5, 1, 950, "rear")}, 0},
		{"rack depth not known", 0, []Device{dev(1, 5, 1, 800, "front"), dev(2, 5, 1, 800, "rear")}, 0},
		{"deeper than its shelf", 900, []Device{dev(1, 5, 1, 300, "front"), hosted, dev(2, 5, 1, 400, "rear")}, 1},
		{"on a shelf with room behind it", 900, []Device{dev(1, 5, 1, 300, "front"), hosted, dev(2, 5, 1, 200, "rear")}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DepthClashes(Rack{DepthMM: tc.depth}, tc.devs); len(got) != tc.want {
				t.Errorf("got %d clashes, want %d: %+v", len(got), tc.want, got)
			}
		})
	}
}
