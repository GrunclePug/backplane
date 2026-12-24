package views

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

// svgFacts is what a test wants to know about a picture.
type svgFacts struct {
	texts   []string
	circles int
}

// readSVG fails the test unless the picture is a well-formed file that needs nothing from elsewhere,
// with every box inside its edges and everything in a device inside the box of that device.
func readSVG(t *testing.T, raw []byte) svgFacts {
	t.Helper()
	const ns = "http://www.w3.org/2000/svg"
	if rest := strings.Replace(string(raw), ns, "", 1); strings.Contains(rest, "://") || strings.Contains(rest, "url(") {
		t.Errorf("the picture has a link in it:\n%s", rest)
	}
	var out svgFacts
	var width, height float64
	var groups []map[string]float64 // the box of each device around the current element
	inText := false
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("not well-formed: %v", err)
		}
		switch tok := tok.(type) {
		case xml.StartElement:
			if tok.Name.Space != ns || !slices.Contains([]string{"svg", "title", "rect", "path", "g", "circle", "text", "tspan"}, tok.Name.Local) {
				t.Errorf("unexpected element %v", tok.Name)
			}
			box := map[string]float64{}
			for _, a := range tok.Attr {
				if strings.HasPrefix(a.Name.Local, "on") || a.Name.Local == "href" || a.Name.Local == "style" || a.Name.Local == "class" {
					t.Errorf("unexpected attribute %s on %s", a.Name.Local, tok.Name.Local)
				}
				box[a.Name.Local], _ = strconv.ParseFloat(a.Value, 64)
			}
			switch tok.Name.Local {
			case "svg":
				width, height = box["width"], box["height"]
			case "rect":
				if box["width"] <= 0 || box["height"] <= 0 || box["x"] < 0 || box["y"] < 0 || box["x"]+box["width"] > width || box["y"]+box["height"] > height {
					t.Errorf("box outside of the %v by %v picture: %v", width, height, box)
				}
				for i := len(groups) - 1; i >= 0; i-- {
					if groups[i] == nil {
						groups[i] = box
					} else if g := groups[i]; box["x"] < g["x"]-1 || box["y"] < g["y"]-1 || box["x"]+box["width"] > g["x"]+g["width"]+1 || box["y"]+box["height"] > g["y"]+g["height"]+1 {
						t.Errorf("box %v is outside of its device %v", box, g)
					}
				}
			case "g":
				groups = append(groups, nil)
			case "circle":
				out.circles++
			case "text":
				inText = true
				out.texts = append(out.texts, "")
			}
		case xml.EndElement:
			switch tok.Name.Local {
			case "text":
				inText = false
			case "g":
				groups = groups[:len(groups)-1]
			}
		case xml.CharData:
			if inText {
				out.texts[len(out.texts)-1] += string(tok)
			}
		}
	}
}

func testPorts(devID int64, face string, n int) []store.DevicePort {
	ports := make([]store.DevicePort, n)
	for i := range ports {
		ports[i] = store.DevicePort{ID: devID*1000 + int64(i) + 1, DeviceID: devID, PortIdx: i + 1, Name: fmt.Sprintf("Port %d", i+1), Kind: "rj45", Face: face}
	}
	return ports
}

func testDrawing() RackDrawing {
	shelf := int64(3)
	return RackDrawing{
		Rack: store.Rack{Name: "Core", SiteName: "Home", Location: "Loft", UHeight: 12, WidthMM: 600, DepthMM: 900, PowerBudgetW: 1800, WeightLimitKG: 400, Mode: "live"},
		Devices: []store.Device{
			{ID: 1, Name: "patch-01", Model: "24-Port Panel", Category: "patch_panel", UPosition: 12, UHeight: 1, Face: "front"},
			{ID: 2, Name: "sw-01", Model: "Switch", Category: "switch", UPosition: 11, UHeight: 1, Face: "front", WattageW: 40, WeightKG: 3.5},
			{ID: shelf, Name: "shelf-01", Model: "Shelf", Category: "shelf", UPosition: 9, UHeight: 1, Face: "front"},
			{ID: 4, Name: "pi-01", Model: "Raspberry Pi", Category: "server", ParentDeviceID: &shelf, UHeight: 1},
			{ID: 5, Name: "pdu-rear", Model: "PDU", Category: "pdu", UPosition: 1, UHeight: 1, Face: "rear"},
		},
		PortsByDev: map[int64][]store.DevicePort{1: testPorts(1, "both", 24), 2: testPorts(2, "front", 24), 4: testPorts(4, "front", 1), 5: testPorts(5, "rear", 8)},
		Cables: []store.Cable{
			{ID: 1, PortAID: 1001, PortASide: "front", PortBID: 2001, PortBSide: "front", Color: "#22c55e"},
			{ID: 2, PortAID: 2002, PortASide: "front", PortBID: 4001, PortBSide: "front", Color: "#ffffff"},
			{ID: 3, PortAID: 1001, PortASide: "rear", PortBID: 5001, PortBSide: "rear", Color: "#111111"},
			{ID: 4, PortAID: 1005, PortASide: "rear", PortBID: 2005, PortBSide: "front", Color: "#ef4444"},
		},
		Face:       "front",
		ShowCables: true,
	}
}

func TestRackSVGSides(t *testing.T) {
	for _, tc := range []struct {
		face          string
		with, without []string
		ends          int
	}{
		{"front", []string{"Front", "patch-01", "sw-01", "shelf-01", "pi-01"}, []string{"Rear", "pdu-rear"}, 4},
		{"rear", []string{"Rear", "patch-01", "pdu-rear"}, []string{"Front", "sw-01", "shelf-01", "pi-01"}, 2},
		{"split", []string{"Front", "Rear", "patch-01", "sw-01", "shelf-01", "pi-01", "pdu-rear"}, nil, 6},
	} {
		t.Run(tc.face, func(t *testing.T) {
			d := testDrawing()
			d.Face = tc.face
			raw := RackSVG(d)
			got := readSVG(t, raw)
			for _, s := range append(tc.with, "Core", "12U, 600 × 900 mm, Loft, Home") {
				if !slices.Contains(got.texts, s) {
					t.Errorf("%q is missing in %q", s, got.texts)
				}
			}
			for _, s := range tc.without {
				if slices.Contains(got.texts, s) {
					t.Errorf("%q should not be there", s)
				}
			}
			if last, want := got.texts[len(got.texts)-1], "4 of 12U in use40 of 1800 W rated3.5 of 400 kg5 devices4 cables"; last != want {
				t.Errorf("summary = %q, want %q", last, want)
			}
			if got.circles != tc.ends {
				t.Errorf("%d cable ends, want %d", got.circles, tc.ends)
			}
			if !bytes.Equal(raw, RackSVG(d)) {
				t.Error("the same rack gave two different files")
			}

			d.ShowCables = false
			raw = RackSVG(d)
			if readSVG(t, raw).circles != 0 || bytes.Contains(raw, []byte("#22c55e")) || bytes.Contains(raw, []byte("#111111")) {
				t.Error("cables were drawn although they were turned off")
			}
		})
	}
}

func TestRackSVGNumbersAndMode(t *testing.T) {
	d := testDrawing()
	d.Devices = nil
	d.Rack.Mode = "blueprint"
	got := readSVG(t, RackSVG(d))
	if !slices.Contains(got.texts, "Blueprint, 12U, 600 × 900 mm, Loft, Home") {
		t.Errorf("a blueprint isn't named as one: %q", got.texts)
	}
	first := slices.Index(got.texts, "Front") + 1
	if got.texts[first] != "12" {
		t.Errorf("the top unit is %q, want 12", got.texts[first])
	}
	d.Rack.Numbering = "top_down"
	if got = readSVG(t, RackSVG(d)); got.texts[first] != "1" {
		t.Errorf("the top unit is %q, want 1 when it counts from the top", got.texts[first])
	}
}

// What people typed must not become markup, and nothing private may get into a file that is passed on.
func TestRackSVGEscapesAndKeepsPrivateDataOut(t *testing.T) {
	d := testDrawing()
	evil := "</text><script>alert(1)</script> \"&' \x00\x1b\xff"
	d.Rack.Name, d.Rack.Location, d.Rack.Notes = evil, evil, "PRIVATE"
	integration := int64(7)
	for i := range d.Devices {
		dev := &d.Devices[i]
		dev.Name, dev.Model = evil, evil+"2"
		dev.MgmtIP, dev.MgmtURL, dev.MAC, dev.Serial, dev.Notes, dev.ExternalID = "PRIVATE", "https://PRIVATE", "PRIVATE", "PRIVATE", "PRIVATE", "PRIVATE"
		dev.IntegrationID = &integration
	}
	for _, ports := range d.PortsByDev {
		for i := range ports {
			ports[i].Name, ports[i].Notes, ports[i].VLANTag = "PRIVATE", "PRIVATE", "PRIVATE"
		}
	}
	for i := range d.Cables {
		d.Cables[i].Label, d.Cables[i].Notes = "PRIVATE", "PRIVATE"
		d.Cables[i].Color = `url(https://PRIVATE)"/>`
	}
	d.Face = "split"
	raw := RackSVG(d)
	got := readSVG(t, raw)
	if bytes.Contains(raw, []byte("PRIVATE")) {
		t.Errorf("private data in the picture:\n%s", raw)
	}
	if want := "</text><script>alert(1)</script> \"&' \uFFFD\uFFFD\uFFFD"; !slices.Contains(got.texts, want) {
		t.Errorf("the name of the rack didn't survive as text: %q", got.texts[0])
	}
}

func TestRackSVGFitsEverything(t *testing.T) {
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "svg.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SeedBuiltins(t.Context()); err != nil {
		t.Fatal(err)
	}
	templates, err := st.ListDeviceTemplates(t.Context())
	if err != nil || len(templates) == 0 {
		t.Fatalf("templates: %d, %v", len(templates), err)
	}
	type hardware struct {
		dev   store.Device
		ports []store.DevicePort
	}
	var all []hardware
	for _, tmpl := range templates {
		h := hardware{dev: store.Device{Manufacturer: tmpl.Manufacturer, Model: tmpl.Model, Category: tmpl.Category, FaceStyle: tmpl.FaceStyle, UHeight: tmpl.UHeight}}
		for _, p := range tmpl.Ports {
			h.ports = append(h.ports, store.DevicePort{ID: int64(p.Idx), PortIdx: p.Idx, Name: p.Name, Kind: p.Kind, Face: p.Face})
		}
		all = append(all, h)
	}
	for _, category := range []string{"switch", "patch_panel", "server"} { // as many ports as a device can have
		all = append(all, hardware{store.Device{Model: "Many ports", Category: category, UHeight: 1}, testPorts(2, "both", 128)})
	}
	for _, h := range all[:len(templates)] {
		for _, face := range []string{"front", "rear"} {
			d := testDrawing()
			h.dev.ID, h.dev.Name, h.dev.UPosition, h.dev.Face = 2, "device", 2, "full"
			d.Face, d.Devices, d.PortsByDev, d.Cables = face, []store.Device{h.dev}, map[int64][]store.DevicePort{2: h.ports}, nil
			got := readSVG(t, RackSVG(d)).texts
			got = got[slices.Index(got, "device")+1 : len(got)-1]
			var want []string
			for _, p := range PortsForFace(h.ports, face) {
				label := strconv.Itoa(p.PortIdx)
				if dc, ok := strings.CutPrefix(p.Name, "USP DC "); ok {
					label = "DC" + dc
				}
				want = append(want, label)
			}
			if h.dev.IsContainer() {
				want = nil
			}
			got = slices.DeleteFunc(slices.Clone(got), func(s string) bool { return s == h.dev.Model })
			if slices.Sort(got); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
				t.Errorf("%s, %s: ports %q, want %q", h.dev.Model, face, got, want)
			}
		}
	}
	// Each on its own with a long name, and crammed onto a shelf with more of its kind.
	for _, h := range all {
		for _, onShelf := range []int{3, 24} {
			d, shelf := testDrawing(), int64(1)
			d.Face = "split"
			h.dev.ID, h.dev.Name, h.dev.UPosition, h.dev.Face = 2, strings.Repeat("long-name-", 30), 2, "full"
			d.Devices = []store.Device{{ID: shelf, Name: "shelf", Category: "shelf", UPosition: 1, UHeight: 1, Face: "full"}, h.dev}
			d.PortsByDev = map[int64][]store.DevicePort{2: h.ports}
			for i := range onShelf {
				c := h.dev
				c.ID, c.ParentDeviceID, c.UHeight = int64(i+10), &shelf, 1
				d.Devices = append(d.Devices, c)
				d.PortsByDev[c.ID] = h.ports
			}
			readSVG(t, RackSVG(d))
		}
	}
}

// Ports count the way they do on the device: down the columns of a switch, along a patch panel.
func TestRackSVGPortOrder(t *testing.T) {
	d := testDrawing()
	d.ShowCables = false
	at := func(id int64) [2]float64 {
		p := &rackSVG{d: d, at: make(map[int64][2]float64)}
		p.device(0, 0, 640, 42, d.Devices[id/1000-1], "front")
		return p.at[id]
	}
	if a, b, c := at(2001), at(2002), at(2003); a[0] != b[0] || a[1] >= b[1] || a[1] != c[1] || a[0] >= c[0] {
		t.Errorf("switch ports 1, 2 and 3 are at %v, %v and %v", a, b, c)
	}
	if a, b, c := at(1001), at(1002), at(1024); a[1] != b[1] || b[1] != c[1] || a[0] >= b[0] || b[0] >= c[0] {
		t.Errorf("patch panel ports 1, 2 and 24 are at %v, %v and %v", a, b, c)
	}
}

func TestRackSVGNamesOnAShelf(t *testing.T) {
	shelf := int64(1)
	d := testDrawing()
	d.Devices = []store.Device{{ID: shelf, Name: "shelf", Category: "shelf", UPosition: 1, UHeight: 1, Face: "front"}}
	d.PortsByDev = map[int64][]store.DevicePort{2: testPorts(2, "front", 24)}
	for i, name := range []string{"sw-office", "pi-01", "pi-02"} {
		category := "server"
		if i == 0 {
			category = "switch"
		}
		d.Devices = append(d.Devices, store.Device{ID: int64(i + 2), ParentDeviceID: &shelf, Name: name, Category: category, UHeight: 1})
	}
	got := readSVG(t, RackSVG(d)).texts
	for _, want := range []string{"sw-office", "pi-01", "pi-02"} {
		if !slices.Contains(got, want) {
			t.Errorf("%q is missing in %q", want, got)
		}
	}
}

func TestFitText(t *testing.T) {
	for _, tc := range []struct {
		in   string
		maxW float64
		tail int
		want string
	}{
		{"pve-01", 200, 4, "pve-01"},
		{"hypervisor-in-the-loft-01", 100, 4, "hypervisor-in-…t-01"},
		{"hypervisor-in-the-loft-01", 100, 0, "hypervisor-in-the-…"},
		{"in the loft", 24, 0, "in…"},
		{"hypervisor", 5, 4, ""},
		{"", 5, 4, ""},
		{"サーバー室のスイッチ", 60, 0, "サーバー室…"},
	} {
		if got := fitText(tc.in, 10, tc.maxW, tc.tail); got != tc.want {
			t.Errorf("fitText(%q, %v, %d) = %q, want %q", tc.in, tc.maxW, tc.tail, got, tc.want)
		}
	}
}
