package integrations

import "testing"

func TestTheNeighbour(t *testing.T) {
	nas := lldpNeighbour{"nas", "02:00:5e:00:00:10", "eno1"}
	for _, tc := range []struct {
		name string
		on   []lldpNeighbour
		want lldpNeighbour
	}{
		{"nobody", nil, lldpNeighbour{}},
		{"one", []lldpNeighbour{nas}, nas},
		{"the same one twice", []lldpNeighbour{nas, nas}, nas},
		{"one that changed its port", []lldpNeighbour{nas, {nas.name, nas.mac, "eno2"}}, lldpNeighbour{nas.name, nas.mac, ""}},
		{"a phone and what is behind it", []lldpNeighbour{{"phone", "02:00:5e:00:00:20", "Port 1"}, {"", "02:00:5e:00:00:21", "eth0"}}, lldpNeighbour{name: "phone, 02:00:5e:00:00:21"}},
		{"two without a name for themselves", []lldpNeighbour{{"localhost", "02:00:5e:00:00:20", "eth0"}, {"localhost", "02:00:5e:00:00:21", "eth0"}}, lldpNeighbour{name: "localhost"}},
	} {
		if got := theNeighbour(tc.on); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestLLDPPortName(t *testing.T) {
	for _, tc := range [][3]string{
		{"Gi0/1", "GigabitEthernet0/1", "Gi0/1"},
		{"02:00:5e:00:00:34", "eno1", "eno1"},
		{"513", "ge-0/0/0", "ge-0/0/0"},
		{"3", "", "3"},
		{"", "Port 3", "Port 3"},
		{"02:00:5e:00:00:34", "", "02:00:5e:00:00:34"},
	} {
		if got := lldpPortName(tc[0], tc[1]); got != tc[2] {
			t.Errorf("lldpPortName(%q, %q) = %q, want %q", tc[0], tc[1], got, tc[2])
		}
	}
}
