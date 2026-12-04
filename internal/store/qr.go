package store

import (
	"errors"
	"fmt"
	"strings"
)

// QRCode holds an ISO/IEC 18004 QR code module matrix (Byte mode, ECC Level M).
type QRCode struct {
	Version int
	Size    int
	Modules []bool // row-major Size*Size, true = dark module
}

// At reports whether the module at (x, y) is dark.
func (q QRCode) At(x, y int) bool {
	if x < 0 || y < 0 || x >= q.Size || y >= q.Size {
		return false
	}
	return q.Modules[y*q.Size+x]
}

// SVGPath returns an SVG viewBox dimension (including quietZone modules on every side)
// and a compact path string drawing all dark modules as merged horizontal runs.
func (q QRCode) SVGPath(quietZone int) (int, string) {
	if quietZone < 0 {
		quietZone = 0
	}
	dim := q.Size + 2*quietZone
	var b strings.Builder
	b.Grow(q.Size * q.Size * 3)
	for y := 0; y < q.Size; y++ {
		x := 0
		for x < q.Size {
			if !q.At(x, y) {
				x++
				continue
			}
			start := x
			for x < q.Size && q.At(x, y) {
				x++
			}
			run := x - start
			fmt.Fprintf(&b, "M%d,%dh%dv1h-%dz", start+quietZone, y+quietZone, run, run)
		}
	}
	return dim, b.String()
}

type qrVersionSpec struct {
	version    int
	totalCW    int
	dataCW     int
	ecPerBlock int
	g1Blocks   int
	g1DataCW   int
	g2Blocks   int
	g2DataCW   int
	align      []int
}

// ISO/IEC 18004 Table 9 & Annex E parameters for Versions 1-10 at ECC Level M.
var qrLevelMSpecs = []qrVersionSpec{
	{version: 1, totalCW: 26, dataCW: 16, ecPerBlock: 10, g1Blocks: 1, g1DataCW: 16, align: nil},
	{version: 2, totalCW: 44, dataCW: 28, ecPerBlock: 16, g1Blocks: 1, g1DataCW: 28, align: []int{6, 18}},
	{version: 3, totalCW: 70, dataCW: 44, ecPerBlock: 26, g1Blocks: 1, g1DataCW: 44, align: []int{6, 22}},
	{version: 4, totalCW: 100, dataCW: 64, ecPerBlock: 18, g1Blocks: 2, g1DataCW: 32, align: []int{6, 26}},
	{version: 5, totalCW: 134, dataCW: 86, ecPerBlock: 24, g1Blocks: 2, g1DataCW: 43, align: []int{6, 30}},
	{version: 6, totalCW: 172, dataCW: 108, ecPerBlock: 16, g1Blocks: 4, g1DataCW: 27, align: []int{6, 34}},
	{version: 7, totalCW: 196, dataCW: 124, ecPerBlock: 18, g1Blocks: 4, g1DataCW: 31, align: []int{6, 22, 38}},
	{version: 8, totalCW: 242, dataCW: 154, ecPerBlock: 22, g1Blocks: 2, g1DataCW: 38, g2Blocks: 2, g2DataCW: 39, align: []int{6, 24, 42}},
	{version: 9, totalCW: 292, dataCW: 182, ecPerBlock: 22, g1Blocks: 3, g1DataCW: 36, g2Blocks: 2, g2DataCW: 37, align: []int{6, 26, 46}},
	{version: 10, totalCW: 346, dataCW: 216, ecPerBlock: 26, g1Blocks: 4, g1DataCW: 43, g2Blocks: 1, g2DataCW: 44, align: []int{6, 28, 50}},
}

// EncodeQR encodes data as a Byte-mode, ECC Level M QR code (Versions 1-10, up to 213 bytes).
func EncodeQR(data []byte) (QRCode, error) {
	if len(data) == 0 {
		return QRCode{}, errors.New("empty qr payload")
	}
	var spec qrVersionSpec
	found := false
	for _, s := range qrLevelMSpecs {
		ccBits := 8
		if s.version >= 10 {
			ccBits = 16
		}
		if 4+ccBits+len(data)*8 <= s.dataCW*8 {
			spec = s
			found = true
			break
		}
	}
	if !found {
		return QRCode{}, fmt.Errorf("qr payload too large (%d bytes, max 213)", len(data))
	}

	// 1. Encode Byte-mode bitstream and pad to spec.dataCW codewords.
	dataCodewords := qrEncodeDataCodewords(data, spec)

	// 2. Split into Reed-Solomon blocks, compute ECC codewords, and interleave.
	stream := qrInterleaveBlocks(dataCodewords, spec)

	// 3. Lay out fixed function patterns (finders, separators, timing, alignment, dark module, format/version reserves).
	size := 17 + 4*spec.version
	base := make([]bool, size*size)
	fnMask := make([]bool, size*size)
	qrDrawFunctionPatterns(base, fnMask, spec, size)

	// 4. Place data + ECC bits in standard zig-zag order.
	qrPlaceDataBits(base, fnMask, size, stream)

	// 5. Try all 8 data masks and pick the lowest ISO/IEC 18004 penalty score.
	bestScore := int(^uint(0) >> 1)
	var bestModules []bool
	for mask := 0; mask < 8; mask++ {
		cand := make([]bool, len(base))
		copy(cand, base)
		qrApplyMask(cand, fnMask, size, mask)
		qrDrawFormatBits(cand, size, mask)
		if spec.version >= 7 {
			qrDrawVersionBits(cand, size, spec.version)
		}
		score := qrPenaltyScore(cand, size)
		if score < bestScore {
			bestScore = score
			bestModules = cand
		}
	}

	return QRCode{
		Version: spec.version,
		Size:    size,
		Modules: bestModules,
	}, nil
}

func qrEncodeDataCodewords(data []byte, spec qrVersionSpec) []byte {
	ccBits := 8
	if spec.version >= 10 {
		ccBits = 16
	}
	bits := make([]byte, 0, spec.dataCW*8)
	appendBits := func(val, count int) {
		for i := count - 1; i >= 0; i-- {
			bits = append(bits, byte((val>>i)&1))
		}
	}
	// Mode indicator for Byte mode: 0100.
	appendBits(0b0100, 4)
	appendBits(len(data), ccBits)
	for _, b := range data {
		appendBits(int(b), 8)
	}
	// Terminator (up to 4 zero bits) and byte alignment.
	capBits := spec.dataCW * 8
	for i := 0; i < 4 && len(bits) < capBits; i++ {
		bits = append(bits, 0)
	}
	for len(bits)%8 != 0 {
		bits = append(bits, 0)
	}
	cw := make([]byte, 0, spec.dataCW)
	for i := 0; i < len(bits); i += 8 {
		var b byte
		for j := 0; j < 8; j++ {
			b = (b << 1) | bits[i+j]
		}
		cw = append(cw, b)
	}
	// Alternating pad bytes 0xEC, 0x11.
	pad := [2]byte{0xEC, 0x11}
	for i := 0; len(cw) < spec.dataCW; i++ {
		cw = append(cw, pad[i&1])
	}
	return cw
}

func qrInterleaveBlocks(dataCW []byte, spec qrVersionSpec) []byte {
	totalBlocks := spec.g1Blocks + spec.g2Blocks
	dataBlocks := make([][]byte, 0, totalBlocks)
	ecBlocks := make([][]byte, 0, totalBlocks)
	gen := rsGeneratorPoly(spec.ecPerBlock)

	offset := 0
	for range spec.g1Blocks {
		blk := dataCW[offset : offset+spec.g1DataCW]
		offset += spec.g1DataCW
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, rsRemainder(blk, gen))
	}
	for range spec.g2Blocks {
		blk := dataCW[offset : offset+spec.g2DataCW]
		offset += spec.g2DataCW
		dataBlocks = append(dataBlocks, blk)
		ecBlocks = append(ecBlocks, rsRemainder(blk, gen))
	}

	out := make([]byte, 0, spec.totalCW)
	maxDataLen := spec.g1DataCW
	if spec.g2DataCW > maxDataLen {
		maxDataLen = spec.g2DataCW
	}
	for i := 0; i < maxDataLen; i++ {
		for _, blk := range dataBlocks {
			if i < len(blk) {
				out = append(out, blk[i])
			}
		}
	}
	for i := 0; i < spec.ecPerBlock; i++ {
		for _, ec := range ecBlocks {
			out = append(out, ec[i])
		}
	}
	return out
}

func gfMul(a, b byte) byte {
	var res byte
	for range 8 {
		if b&1 != 0 {
			res ^= a
		}
		hi := a & 0x80
		a <<= 1
		if hi != 0 {
			a ^= 0x1d // x^8 + x^4 + x^3 + x^2 + 1 (0x11d)
		}
		b >>= 1
	}
	return res
}

// rsGeneratorPoly returns the coefficients (highest degree omitted, since leading coeff is 1)
// of prod_{i=0}^{degree-1} (x - 2^i) over GF(256).
func rsGeneratorPoly(degree int) []byte {
	poly := make([]byte, degree)
	poly[degree-1] = 1
	root := byte(1)
	for range degree {
		for j := 0; j < degree; j++ {
			poly[j] = gfMul(poly[j], root)
			if j+1 < degree {
				poly[j] ^= poly[j+1]
			}
		}
		root = gfMul(root, 2)
	}
	return poly
}

func rsRemainder(data, gen []byte) []byte {
	rem := make([]byte, len(gen))
	for _, b := range data {
		factor := b ^ rem[0]
		copy(rem, rem[1:])
		rem[len(rem)-1] = 0
		for i, g := range gen {
			rem[i] ^= gfMul(g, factor)
		}
	}
	return rem
}

func qrDrawFunctionPatterns(mod, fn []bool, spec qrVersionSpec, size int) {
	setFn := func(x, y int, dark bool) {
		if x < 0 || y < 0 || x >= size || y >= size {
			return
		}
		mod[y*size+x] = dark
		fn[y*size+x] = true
	}

	// Timing patterns (row 6 and col 6).
	for i := 0; i < size; i++ {
		dark := i%2 == 0
		setFn(i, 6, dark)
		setFn(6, i, dark)
	}

	// Finder patterns + 1-module white separators at top-left, top-right, bottom-left.
	drawFinder := func(cx, cy int) {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				dist := max(absInt(dx), absInt(dy))
				dark := dist != 2 && dist != 4
				setFn(cx+dx, cy+dy, dark)
			}
		}
	}
	drawFinder(3, 3)
	drawFinder(size-4, 3)
	drawFinder(3, size-4)

	// Alignment patterns.
	nAlign := len(spec.align)
	for i, cy := range spec.align {
		for j, cx := range spec.align {
			if (i == 0 && j == 0) || (i == 0 && j == nAlign-1) || (i == nAlign-1 && j == 0) {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					dist := max(absInt(dx), absInt(dy))
					setFn(cx+dx, cy+dy, dist != 1)
				}
			}
		}
	}

	// Reserve format info strips + fixed dark module.
	for i := 0; i <= 8; i++ {
		if i != 6 {
			setFn(8, i, false)
			setFn(i, 8, false)
		}
	}
	for i := 0; i < 8; i++ {
		setFn(size-1-i, 8, false)
	}
	for i := 0; i < 7; i++ {
		setFn(8, size-1-i, false)
	}
	setFn(8, size-8, true)

	// Reserve version info blocks for versions >= 7.
	if spec.version >= 7 {
		for i := 0; i < 18; i++ {
			a := size - 11 + i%3
			b := i / 3
			setFn(a, b, false)
			setFn(b, a, false)
		}
	}
}

func qrPlaceDataBits(mod, fn []bool, size int, stream []byte) {
	bitIdx := 0
	totalBits := len(stream) * 8
	upward := true
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for step := 0; step < size; step++ {
			y := step
			if upward {
				y = size - 1 - step
			}
			for dx := 0; dx < 2; dx++ {
				x := right - dx
				if fn[y*size+x] {
					continue
				}
				dark := false
				if bitIdx < totalBits {
					dark = ((stream[bitIdx>>3] >> (7 - uint(bitIdx&7))) & 1) != 0
					bitIdx++
				}
				mod[y*size+x] = dark
			}
		}
		upward = !upward
	}
}

func qrApplyMask(mod, fn []bool, size, mask int) {
	for r := 0; r < size; r++ {
		for c := 0; c < size; c++ {
			if fn[r*size+c] {
				continue
			}
			var invert bool
			switch mask {
			case 0:
				invert = (r+c)%2 == 0
			case 1:
				invert = r%2 == 0
			case 2:
				invert = c%3 == 0
			case 3:
				invert = (r+c)%3 == 0
			case 4:
				invert = (r/2+c/3)%2 == 0
			case 5:
				invert = (r*c)%2+(r*c)%3 == 0
			case 6:
				invert = ((r*c)%2+(r*c)%3)%2 == 0
			case 7:
				invert = ((r+c)%2+(r*c)%3)%2 == 0
			}
			if invert {
				mod[r*size+c] = !mod[r*size+c]
			}
		}
	}
}

func qrDrawFormatBits(mod []bool, size, mask int) {
	// ECC Level M format indicator is 00, followed by 3-bit mask ID.
	data := mask & 0x7 // (0b00 << 3) | mask
	rem := data
	for range 10 {
		rem = (rem << 1) ^ ((rem >> 9) * 0x537)
	}
	bits := ((data << 10) | rem) ^ 0x5412

	bit := func(i int) bool { return ((bits >> i) & 1) != 0 }

	// First copy: around top-left finder.
	for i := 0; i <= 5; i++ {
		mod[i*size+8] = bit(i)
	}
	mod[7*size+8] = bit(6)
	mod[8*size+8] = bit(7)
	mod[8*size+7] = bit(8)
	for i := 9; i < 15; i++ {
		mod[8*size+(14-i)] = bit(i)
	}

	// Second copy: top-right and bottom-left.
	for i := 0; i < 8; i++ {
		mod[8*size+(size-1-i)] = bit(i)
	}
	for i := 8; i < 15; i++ {
		mod[(size-15+i)*size+8] = bit(i)
	}
	mod[(size-8)*size+8] = true
}

func qrDrawVersionBits(mod []bool, size, version int) {
	rem := version
	for range 12 {
		rem = (rem << 1) ^ ((rem >> 11) * 0x1F25)
	}
	bits := (version << 12) | rem
	for i := 0; i < 18; i++ {
		dark := ((bits >> i) & 1) != 0
		a := size - 11 + i%3
		b := i / 3
		mod[b*size+a] = dark
		mod[a*size+b] = dark
	}
}

func qrPenaltyScore(mod []bool, size int) int {
	score := 0

	// Rule 1: adjacent modules in row/col with same color (5+ -> 3 + (run - 5)).
	for y := 0; y < size; y++ {
		runColor := mod[y*size]
		runLen := 1
		for x := 1; x < size; x++ {
			if mod[y*size+x] == runColor {
				runLen++
				if runLen == 5 {
					score += 3
				} else if runLen > 5 {
					score++
				}
			} else {
				runColor = mod[y*size+x]
				runLen = 1
			}
		}
	}
	for x := 0; x < size; x++ {
		runColor := mod[x]
		runLen := 1
		for y := 1; y < size; y++ {
			if mod[y*size+x] == runColor {
				runLen++
				if runLen == 5 {
					score += 3
				} else if runLen > 5 {
					score++
				}
			} else {
				runColor = mod[y*size+x]
				runLen = 1
			}
		}
	}

	// Rule 2: 2x2 blocks of same color (+3 each).
	for y := 0; y < size-1; y++ {
		for x := 0; x < size-1; x++ {
			c := mod[y*size+x]
			if c == mod[y*size+x+1] && c == mod[(y+1)*size+x] && c == mod[(y+1)*size+x+1] {
				score += 3
			}
		}
	}

	// Rule 3: finder-like 1:1:3:1:1 patterns with 4 light modules on either side (+40 each).
	hasFinderLike := func(seq []bool) int {
		hits := 0
		for i := 0; i+11 <= len(seq); i++ {
			if seq[i] && !seq[i+1] && seq[i+2] && seq[i+3] && seq[i+4] && !seq[i+5] && seq[i+6] &&
				!seq[i+7] && !seq[i+8] && !seq[i+9] && !seq[i+10] {
				hits++
			}
			if !seq[i] && !seq[i+1] && !seq[i+2] && !seq[i+3] &&
				seq[i+4] && !seq[i+5] && seq[i+6] && seq[i+7] && seq[i+8] && !seq[i+9] && seq[i+10] {
				hits++
			}
		}
		return hits * 40
	}
	colBuf := make([]bool, size)
	for y := 0; y < size; y++ {
		score += hasFinderLike(mod[y*size : (y+1)*size])
	}
	for x := 0; x < size; x++ {
		for y := 0; y < size; y++ {
			colBuf[y] = mod[y*size+x]
		}
		score += hasFinderLike(colBuf)
	}

	// Rule 4: balance of dark modules vs 50% (+10 per 5% step).
	dark := 0
	for _, m := range mod {
		if m {
			dark++
		}
	}
	total := size * size
	k := (absInt(dark*20-total*10) + total - 1) / total
	if k > 0 {
		score += (k - 1) * 10
	}
	return score
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
