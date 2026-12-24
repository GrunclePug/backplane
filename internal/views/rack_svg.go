package views

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/grunclepug/backplane/internal/store"
)

// RackDrawing is what goes into a picture of a rack. RackSVG draws stored data only and leaves out
// addresses, serial numbers and notes, so the same rack always gives the same file and the file can
// be passed on.
type RackDrawing struct {
	Rack       store.Rack
	Devices    []store.Device
	PortsByDev map[int64][]store.DevicePort
	Cables     []store.Cable
	Face       string // front | rear | split
	ShowCables bool
}

// Sizes in the picture. A device is drawn wider than it is in reality, like in the studio, so that
// 48 ports fit next to a name.
const (
	drawUnit   = 42.0  // height of a rack unit
	drawBay    = 640.0 // width of a device
	drawRail   = 30.0  // the numbers of the units, on both sides
	drawRack   = drawBay + 2*drawRail
	drawMargin = 24.0
	drawGap    = 32.0 // between the front and the rear
	drawTop    = 104.0
	drawPort   = 16.0
)

// The picture is light, because it ends up in documents and on paper.
const (
	drawInk   = "#12283b"
	drawMute  = "#4a6378"
	drawLine  = "#c9d6e0"
	drawEdge  = "#5f7f99"
	drawFrame = "#17324a"
)

// rackSVG is one picture while it's being drawn. For the current side, at has where a cable ends at
// each port, and labels the numbers of the ports, which go on top of the cables.
type rackSVG struct {
	bytes.Buffer
	d        RackDrawing
	children map[int64][]store.Device
	at       map[int64][2]float64
	labels   []portLabel
}

type portLabel struct {
	x, y, size float64
	text       string
}

// RackSVG draws the front, the rear or both sides of a rack as an SVG file that needs nothing else:
// no fonts, no style sheet and no links.
func RackSVG(d RackDrawing) []byte {
	p := &rackSVG{d: d, children: make(map[int64][]store.Device)}
	for _, dev := range d.Devices {
		if dev.IsHosted() {
			p.children[*dev.ParentDeviceID] = append(p.children[*dev.ParentDeviceID], dev)
		}
	}
	faces := []string{"front"}
	switch d.Face {
	case "rear":
		faces = []string{"rear"}
	case "split":
		faces = []string{"front", "rear"}
	}

	inner := float64(len(faces))*(drawRack+drawGap) - drawGap
	width := inner + 2*drawMargin
	bottom := drawTop + float64(d.Rack.UHeight)*drawUnit
	height := bottom + 28 + drawMargin

	fmt.Fprintf(p, `<svg xmlns="http://www.w3.org/2000/svg" width="%s" height="%s" viewBox="0 0 %s %s" font-family="Arial, Helvetica, 'Liberation Sans', sans-serif" fill="%s">`+"\n",
		num(width), num(height), num(width), num(height), drawInk)
	p.title(d.Rack.Name)
	p.rect(0, 0, width, height, `fill="#ffffff"`)

	p.text(drawMargin, 43, 22, inner, `font-weight="700"`, d.Rack.Name)
	facts := fmt.Sprintf("%dU, %d × %d mm", d.Rack.UHeight, d.Rack.WidthMM, d.Rack.DepthMM)
	if place := rackPlace(d.Rack); place != "" {
		facts += ", " + place
	}
	if d.Rack.IsBlueprint() {
		facts = "Blueprint, " + facts
	}
	p.text(drawMargin, 63, 13, inner, `fill="`+drawMute+`"`, facts)

	for i, face := range faces {
		p.elevation(drawMargin+float64(i)*(drawRack+drawGap), face)
	}

	sum := store.SummarizeRack(d.Rack, d.Devices, d.Cables, nil)
	fmt.Fprintf(p, `<text x="%s" y="%s" font-size="13" fill="%s">`, num(drawMargin), num(bottom+28), drawMute)
	for i, f := range [][2]string{
		{fmt.Sprintf("%d of %dU", sum.UsedU, d.Rack.UHeight), " in use"},
		{fmt.Sprintf("%d of %d W", sum.RatedWatts, d.Rack.PowerBudgetW), " rated"},
		{fmt.Sprintf("%.1f of %.0f kg", sum.TotalWeight, d.Rack.WeightLimitKG), ""},
		{strconv.Itoa(sum.DeviceCount), " device" + pluralS(sum.DeviceCount)},
		{strconv.Itoa(sum.CableCount), " cable" + pluralS(sum.CableCount)},
	} {
		dx := 0
		if i > 0 {
			dx = 22
		}
		fmt.Fprintf(p, `<tspan dx="%d" font-weight="700" fill="%s">%s</tspan>%s`, dx, drawInk, f[0], f[1])
	}
	p.WriteString("</text>\n</svg>\n")
	return p.Bytes()
}

// elevation draws one side of the rack with its left edge at x.
func (p *rackSVG) elevation(x float64, face string) {
	units := p.d.Rack.UHeight
	height := float64(units) * drawUnit
	bay := x + drawRail
	p.at, p.labels = make(map[int64][2]float64), nil

	name := "Front"
	if face == "rear" {
		name = "Rear"
	}
	p.text(x, drawTop-10, 14, drawRack, `font-weight="700"`, name)
	p.rect(x, drawTop, drawRack, height, `fill="#eef3f7"`)
	p.rect(bay, drawTop, drawBay, height, `fill="#ffffff"`)
	for i := range units {
		y := drawTop + float64(i)*drawUnit
		label := strconv.Itoa(displayU(p.d.Rack, units-i))
		p.text(x+drawRail/2, y+drawUnit/2+4, 11, drawRail, `text-anchor="middle" fill="`+drawMute+`"`, label)
		p.text(bay+drawBay+drawRail/2, y+drawUnit/2+4, 11, drawRail, `text-anchor="middle" fill="`+drawMute+`"`, label)
		if i > 0 {
			fmt.Fprintf(p, `<path d="M%s %sh%s" stroke="%s"/>`+"\n", num(x), num(y), num(drawRack), drawLine)
		}
	}
	for _, row := range BuildRackRows(p.d.Rack, p.d.Devices, face, p.d.PortsByDev) {
		if !row.IsEmpty {
			p.device(bay, drawTop+float64(units-row.UEnd)*drawUnit, drawBay, float64(row.Span)*drawUnit, *row.Device, face)
		}
	}
	p.rect(x, drawTop, drawRack, height, `fill="none" stroke="`+drawFrame+`" stroke-width="2"`)
	if p.d.ShowCables {
		p.cables(x, face)
	}
	for _, l := range p.labels {
		p.text(l.x, l.y, l.size, drawPort, `text-anchor="middle"`, l.text)
	}
}

// device draws one device in a box: its name on the left and its ports, or what stands on it, on
// the right.
func (p *rackSVG) device(x, y, w, h float64, dev store.Device, face string) {
	fill := "#d6e2eb"
	switch {
	case dev.Category == "blank", dev.Category == "patch_panel":
		fill = "#e8eef3"
	case dev.IsContainer():
		fill = "#c3d3df"
	case strings.HasPrefix(dev.FaceStyle, "unifi_"):
		fill = "#f4f8fb"
	}
	model := dev.Model
	if model == dev.Name {
		model = ""
	}
	p.WriteString("<g>")
	p.title(strings.TrimSuffix(dev.Name+", "+model, ", "))
	p.rect(x+0.5, y+0.5, w-1, h-1, `fill="`+fill+`" stroke="`+drawEdge+`"`)

	size := min(13.5, h*0.34, 8.5+w/60)
	nameY, nameH, nameW := y, h, w-16
	children := p.children[dev.ID]
	if dev.IsContainer() {
		if len(children) > 0 {
			nameW = w * 0.26
			p.hosted(x+nameW+16, y+4, w-nameW-20, h-8, children, face)
		}
	} else if tiers := portTiers(dev, p.d.PortsByDev[dev.ID], face); len(tiers) > 0 {
		used, rows := portsSize(tiers, w*0.67)
		line := size + 4
		if textWidth(dev.Name, size) > nameW-used-8 && (nameW-used < 60 || h-line >= 14*float64(rows)+3) {
			// The name gets a line of its own above the ports, and the ports get smaller if they must.
			nameH = line
			if h-2*line >= 14*float64(rows)+3 {
				nameH = 2 * line
			}
			p.ports(x+w-7, y+nameH, w-14, h-nameH, tiers, face)
			nameY += 2
		} else {
			p.ports(x+w-7, y, w*0.67, h, tiers, face)
			nameW -= used + 8
		}
	}

	name := fitText(dev.Name, size, nameW, 4)
	if model == "" || nameH < 26 {
		p.text(x+8, nameY+nameH/2+size*0.35, size, nameW, `font-weight="700"`, name)
	} else {
		p.text(x+8, nameY+nameH/2-2, size, nameW, `font-weight="700"`, name)
		p.text(x+8, nameY+nameH/2+size-1, size-2.5, nameW, `fill="`+drawMute+`"`, model)
	}
	p.WriteString("</g>\n")
}

// hosted draws the devices on a shelf or a monitor side by side, in more than one row when there
// are many and the height allows it.
func (p *rackSVG) hosted(x, y, w, h float64, children []store.Device, face string) {
	rows := min((len(children)+2)/3, max(1, int(h/30)))
	cols := (len(children) + rows - 1) / rows
	cw, ch := (w+4)/float64(cols), (h+4)/float64(rows)
	for i, c := range children {
		p.device(x+float64(i%cols)*cw, y+float64(i/cols)*ch, cw-4, ch-4, c, face)
	}
}

// drawnPort is one port with the text in it, and portBlock a grid of them. Ports count from top to
// bottom, or from left to right with byRow. A missing port leaves a gap.
type drawnPort struct {
	port *store.DevicePort
	text string
}

type portBlock struct {
	rows, cols int
	byRow      bool
	ports      []drawnPort
}

// portTiers arranges the ports on one side of a device the way its front does: from top to bottom,
// each a line of blocks.
func portTiers(dev store.Device, all []store.DevicePort, face string) [][]portBlock {
	if fp := BuildUniFiFaceplate(dev, all, face); fp != nil {
		var tiers [][]portBlock
		for _, banks := range [][]UniFiPortBank{fp.TopBanks, fp.BottomBanks, append(fp.Banks, fp.RightBanks...)} {
			var tier []portBlock
			for _, b := range banks {
				block := portBlock{rows: b.Rows, cols: b.Cols, byRow: b.Flow == "row"}
				for _, s := range b.Slots {
					dp := drawnPort{port: s.Port}
					if s.Port != nil {
						dp.text = UniFiPortDisplayText(*s.Port, s.Style)
					}
					block.ports = append(block.ports, dp)
				}
				tier = append(tier, block)
			}
			if len(tier) > 0 {
				tiers = append(tiers, tier)
			}
		}
		return tiers
	}

	ports := PortsForFace(all, face)
	if dev.Category == "patch_panel" {
		var tiers [][]portBlock
		for _, row := range PatchPanelRows(ports) {
			var tier []portBlock
			for _, bay := range PatchPanelBays(row) {
				tier = append(tier, newPortBlock(bay, 1))
			}
			tiers = append(tiers, tier)
		}
		return tiers
	}

	groups, oneRow := [][]store.DevicePort{ports}, 6
	if dev.Category == "switch" || dev.Category == "gateway" || dev.Category == "pdu" {
		primary, optical := SplitPortBanks(ports)
		groups, oneRow = [][]store.DevicePort{primary, optical}, 11
	}
	var tier []portBlock
	for _, g := range groups {
		rows := 1
		if len(g) > oneRow {
			rows = max(2, min((len(g)+23)/24, 3*dev.UHeight))
		}
		if len(g) > 0 {
			tier = append(tier, newPortBlock(g, rows))
		}
	}
	if len(tier) == 0 {
		return nil
	}
	return [][]portBlock{tier}
}

func newPortBlock(ports []store.DevicePort, rows int) portBlock {
	b := portBlock{rows: rows, cols: (len(ports) + rows - 1) / rows}
	for i := range ports {
		b.ports = append(b.ports, drawnPort{&ports[i], strconv.Itoa(ports[i].PortIdx)})
	}
	return b
}

const portBlockGap = 7.0

// portsSize is how wide the tiers get, at most maxW, and how many rows of ports they have in all.
func portsSize(tiers [][]portBlock, maxW float64) (width float64, rows int) {
	for _, tier := range tiers {
		tall := 0
		for _, b := range tier {
			tall = max(tall, b.rows)
		}
		rows += tall
		width = max(width, tierWidth(tier, drawPort))
	}
	return min(width, maxW), rows
}

func tierWidth(tier []portBlock, port float64) float64 {
	cols := 0
	for _, b := range tier {
		cols += b.cols
	}
	return float64(cols)*port + float64(len(tier)-1)*portBlockGap
}

// ports draws the tiers with their right edge at right. The ports get smaller when there are too
// many for the space, and stay away when nobody could see them.
func (p *rackSVG) ports(right, y, maxW, h float64, tiers [][]portBlock, face string) {
	const gap = 1.5
	tierH := h / float64(len(tiers))
	cw, ch := drawPort, 14.0
	for _, tier := range tiers {
		gaps := tierWidth(tier, 0)
		cw = min(cw, (maxW-gaps)/(tierWidth(tier, 1)-gaps))
		for _, b := range tier {
			ch = min(ch, (tierH-3)/float64(b.rows))
		}
	}
	if cw < gap+1 || ch < gap+1 {
		return
	}
	for i, tier := range tiers {
		left := right - tierWidth(tier, cw)
		for _, b := range tier {
			top := y + tierH*(float64(i)+0.5) - float64(b.rows)*ch/2
			for j, dp := range b.ports {
				if dp.port == nil {
					continue
				}
				col, row := j/b.rows, j%b.rows
				if b.byRow {
					col, row = j%b.cols, j/b.cols
				}
				p.port(left+float64(col)*cw+gap/2, top+float64(row)*ch+gap/2, cw-gap, ch-gap, dp, face)
			}
			left += float64(b.cols)*cw + portBlockGap
		}
	}
}

func (p *rackSVG) port(x, y, w, h float64, dp drawnPort, face string) {
	p.at[dp.port.ID] = [2]float64{x + w/2, y + h - 1}
	fill := "#ffffff"
	if _, optical := SplitPortBanks([]store.DevicePort{*dp.port}); len(optical) > 0 {
		fill = "#dbe7f0"
	}
	p.rect(x, y, w, h, `fill="`+fill+`" stroke="`+drawEdge+`" stroke-width="0.75"`)
	if p.d.ShowCables {
		for _, c := range p.d.Cables {
			if c.PortAID == dp.port.ID && c.PortASide == face || c.PortBID == dp.port.ID && c.PortBSide == face {
				p.rect(x, y+h-2.5, w, 2.5, `fill="`+cableHex(c.Color)+`"`)
			}
		}
	}
	if size := min(8, h*0.72, w/textWidth(dp.text, 1)); size >= 5 {
		p.labels = append(p.labels, portLabel{x + w/2, y + h/2 + size*0.25, size, dp.text})
	}
}

// cables draws the cables that have both ends on this side, with the same curves as the studio.
// What runs from the front to the rear only shows as the colour on its ports.
func (p *rackSVG) cables(x float64, face string) {
	inside := func(v float64) float64 { return min(max(v, x+2), x+drawRack-2) }
	for _, c := range p.d.Cables {
		a, okA := p.at[c.PortAID]
		b, okB := p.at[c.PortBID]
		if !okA || !okB || c.PortASide != face || c.PortBSide != face {
			continue
		}
		dx, dy := math.Abs(b[0]-a[0]), math.Abs(b[1]-a[1])
		bow := min(72, 14+dy*0.14+float64(c.ID%4)*7)
		if dx < 28 && dy < 76 {
			bow = min(7, 2+float64(c.ID%3)*2)
		}
		if c.ID%2 == 0 {
			bow = -bow
		}
		path := fmt.Sprintf(`d="M%s %sC%s %s %s %s %s %s"`, num(a[0]), num(a[1]),
			num(inside(a[0]+bow)), num(a[1]+(b[1]-a[1])*0.28),
			num(inside(b[0]+bow)), num(b[1]-(b[1]-a[1])*0.28), num(b[0]), num(b[1]))
		color := cableHex(c.Color)
		edge := "#ffffff"
		if brightHex(color) {
			edge = drawEdge
		}
		fmt.Fprintf(p, `<g fill="none"><path %s stroke="%s" stroke-width="4"/><path %s stroke="%s" stroke-width="2.2"/>`, path, edge, path, color)
		for _, end := range [][2]float64{a, b} {
			fmt.Fprintf(p, `<circle cx="%s" cy="%s" r="2.8" fill="%s" stroke="%s"/>`, num(end[0]), num(end[1]), color, edge)
		}
		p.WriteString("</g>\n")
	}
}

func (p *rackSVG) rect(x, y, w, h float64, attrs string) {
	fmt.Fprintf(p, `<rect x="%s" y="%s" width="%s" height="%s" %s/>`+"\n", num(x), num(y), num(w), num(h), attrs)
}

// text writes one line, cut off with an ellipsis where it would get wider than maxW.
func (p *rackSVG) text(x, y, size, maxW float64, attrs, s string) {
	if s = fitText(strings.Join(strings.Fields(s), " "), size, maxW, 0); s == "" {
		return
	}
	fmt.Fprintf(p, `<text x="%s" y="%s" font-size="%s" %s>`, num(x), num(y), num(size), attrs)
	p.escape(s)
	p.WriteString("</text>\n")
}

// title names the element it's in. Browsers show it under the pointer, so a name that was cut off
// can still be read.
func (p *rackSVG) title(s string) {
	p.WriteString("<title>")
	p.escape(s)
	p.WriteString("</title>")
}

// escape writes text that people typed. It also replaces the characters XML doesn't allow at all.
func (p *rackSVG) escape(s string) {
	_ = xml.EscapeText(p, []byte(s)) // a buffer doesn't fail
}

// num is a coordinate with one digit after the point at most.
func num(v float64) string {
	return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64)
}

// fitText cuts a line off with an ellipsis where it would get wider than maxW. The last tail
// characters stay, because names of machines often differ only there.
func fitText(s string, size, maxW float64, tail int) string {
	if textWidth(s, size) <= maxW {
		return s
	}
	r := []rune(s)
	keep := max(0, len(r)-tail)
	end := "…" + string(r[keep:])
	room := maxW - textWidth(end, size)
	n := 0
	for n < keep {
		if room -= textWidth(string(r[n]), size); room < 0 {
			break
		}
		n++
	}
	if n == 0 {
		return ""
	}
	return strings.TrimRight(string(r[:n]), " ") + end
}

// textWidth is about how wide a line of bold Arial gets, rather a little more than less: the viewer
// may have another font.
func textWidth(s string, size float64) float64 {
	w := 0.0
	for _, r := range s {
		switch {
		case strings.ContainsRune("ijlI.,:;'|!()[]/ftr -", r):
			w += 0.36
		case strings.ContainsRune("mwMW@%", r), r >= 0x1100:
			w += 1
		case unicode.IsUpper(r):
			w += 0.76
		default:
			w += 0.61
		}
	}
	return w * size
}

var hexColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// cableHex lets only plain colours into the file. Anything else could be a link.
func cableHex(color string) string {
	if hexColor.MatchString(color) {
		return color
	}
	return "#2f7cf6"
}

// brightHex reports whether a colour from cableHex is hard to see on white.
func brightHex(color string) bool {
	v, _ := strconv.ParseUint(color[1:], 16, 32)
	return 0.2126*float64(v>>16)+0.7152*float64(v>>8&0xff)+0.0722*float64(v&0xff) > 190
}
