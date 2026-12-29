package server

import (
	"cmp"
	"math"
	"slices"
)

// The map runs from left to right: gateways, the switches by how far they are from one, and every
// other device one step after the last switch it is plugged into. It is worked out from the graph
// alone, so the same site always gives the same picture and nothing has to be stored.

// layoutNode is a device on the map. Its rank only decides who comes first among equals.
type layoutNode struct {
	role string
	rank int
	name string
}

// place is where something stands: a column, and the height of its middle.
type place struct {
	col int
	y   float64
}

// Heights on the map, in pixels.
const (
	topoNodeHeight = 46.0
	topoLaneHeight = 14.0 // a line that passes a column
	topoGap        = 4.0
	topoGroupGap   = 18.0 // between devices that hang on different switches
)

// layoutTopology places the nodes. An edge that passes columns gets a place in each of them, so it
// runs between the devices there and not behind them.
func layoutTopology(nodes []layoutNode, edges [][2]int) (at []place, lanes map[[2]int][]float64, height float64) {
	edges = slices.SortedFunc(slices.Values(edges), func(x, y [2]int) int {
		return cmp.Or(cmp.Compare(min(x[0], x[1]), min(y[0], y[1])), cmp.Compare(max(x[0], x[1]), max(y[0], y[1])))
	})
	near := make([][]int, len(nodes))
	for _, e := range edges {
		near[e[0]] = append(near[e[0]], e[1])
		near[e[1]] = append(near[e[1]], e[0])
	}
	cols := topologyColumns(nodes, near)

	// Items are the nodes, then the lanes.
	type item struct {
		left, right []int
		height      float64
	}
	items := make([]item, len(nodes))
	colOf := slices.Clone(cols)
	for i := range items {
		items[i].height = topoNodeHeight
	}
	laneItems := map[[2]int][]int{}
	for _, e := range edges {
		a, b := e[0], e[1]
		if cols[a] > cols[b] {
			a, b = b, a
		}
		if cols[a] == cols[b] {
			continue
		}
		prev := a
		for c := cols[a] + 1; c < cols[b]; c++ {
			items = append(items, item{height: topoLaneHeight})
			colOf = append(colOf, c)
			lane := len(items) - 1
			laneItems[e] = append(laneItems[e], lane)
			items[prev].right, items[lane].left = append(items[prev].right, lane), append(items[lane].left, prev)
			prev = lane
		}
		items[prev].right, items[b].left = append(items[prev].right, b), append(items[b].left, prev)
	}

	layers := make([][]int, slices.Max(append(slices.Clone(colOf), 0))+1)
	for i, c := range colOf {
		layers[c] = append(layers[c], i)
	}
	for _, l := range layers {
		slices.SortStableFunc(l, func(x, y int) int {
			if x >= len(nodes) || y >= len(nodes) {
				return cmp.Compare(x, y)
			}
			return cmp.Or(cmp.Compare(nodes[x].rank, nodes[y].rank), cmp.Compare(nodes[x].name, nodes[y].name))
		})
	}

	// Sort each column by where its neighbours are, back and forth, and keep the order with the
	// fewest crossings.
	pos := make([]int, len(items))
	number := func(l []int) {
		for i, it := range l {
			pos[it] = i
		}
	}
	for _, l := range layers {
		number(l)
	}
	crossings := func() (n int) {
		for _, l := range layers {
			type span struct{ from, to int }
			var spans []span
			for _, it := range l {
				for _, r := range items[it].right {
					spans = append(spans, span{pos[it], pos[r]})
				}
			}
			for i, x := range spans {
				for _, y := range spans[:i] {
					if (x.from-y.from)*(x.to-y.to) < 0 {
						n++
					}
				}
			}
		}
		return n
	}
	arrange := func(l []int, side func(int) []int) {
		want := map[int]float64{}
		for _, it := range l {
			want[it] = float64(pos[it])
			if ns := side(it); len(ns) > 0 {
				sum := 0
				for _, n := range ns {
					sum += pos[n]
				}
				want[it] = float64(sum) / float64(len(ns))
			}
		}
		slices.SortStableFunc(l, func(x, y int) int { return cmp.Compare(want[x], want[y]) })
		number(l)
	}
	left, right := func(i int) []int { return items[i].left }, func(i int) []int { return items[i].right }
	clone := func() [][]int {
		out := make([][]int, len(layers))
		for i, l := range layers {
			out[i] = slices.Clone(l)
		}
		return out
	}
	best, fewest := clone(), crossings()
	for range 6 {
		for _, l := range layers[1:] {
			arrange(l, left)
		}
		if n := crossings(); n < fewest {
			best, fewest = clone(), n
		}
		for _, l := range slices.Backward(layers[:len(layers)-1]) {
			arrange(l, right)
		}
		if n := crossings(); n < fewest {
			best, fewest = clone(), n
		}
	}
	layers = best

	// Then move everything as close to its neighbours as the order and the gaps allow.
	y := make([]float64, len(items))
	gap := func(x, z int) float64 {
		if slices.Equal(items[x].left, items[z].left) {
			return topoGap
		}
		return topoGroupGap
	}
	settle := func(l []int, sides ...func(int) []int) {
		want, offset := make([]float64, len(l)), make([]float64, len(l))
		for i, it := range l {
			if i > 0 {
				offset[i] = offset[i-1] + (items[l[i-1]].height+items[it].height)/2 + gap(l[i-1], it)
			}
			want[i] = y[it]
			sum, n := 0.0, 0
			for _, side := range sides {
				for _, other := range side(it) {
					sum, n = sum+y[other], n+1
				}
			}
			if n > 0 {
				want[i] = sum / float64(n)
			}
			want[i] -= offset[i]
		}
		for i, v := range rising(want) {
			y[l[i]] = v + offset[i]
		}
	}
	for _, l := range layers {
		settle(l)
	}
	for range 10 {
		for _, l := range slices.Backward(layers) {
			settle(l, right)
		}
		for _, l := range layers {
			settle(l, left, right)
		}
	}

	top, bottom := math.Inf(1), math.Inf(-1)
	for i := range items {
		top, bottom = min(top, y[i]-items[i].height/2), max(bottom, y[i]+items[i].height/2)
	}
	at = make([]place, len(nodes))
	for i := range nodes {
		at[i] = place{cols[i], math.Round(y[i] - top)}
	}
	lanes = map[[2]int][]float64{}
	for e, ls := range laneItems {
		for _, lane := range ls {
			lanes[e] = append(lanes[e], math.Round(y[lane]-top))
		}
	}
	if len(nodes) == 0 {
		return at, lanes, 0
	}
	return at, lanes, math.Ceil(bottom - top)
}

// rising returns the values closest to want that never fall (isotonic regression).
func rising(want []float64) []float64 {
	type block struct {
		sum float64
		n   int
	}
	var blocks []block
	for _, w := range want {
		blocks = append(blocks, block{w, 1})
		for k := len(blocks); k > 1 && blocks[k-2].sum/float64(blocks[k-2].n) > blocks[k-1].sum/float64(blocks[k-1].n); k-- {
			blocks[k-2] = block{blocks[k-2].sum + blocks[k-1].sum, blocks[k-2].n + blocks[k-1].n}
			blocks = blocks[:k-1]
		}
	}
	out := make([]float64, 0, len(want))
	for _, b := range blocks {
		for range b.n {
			out = append(out, b.sum/float64(b.n))
		}
	}
	return out
}

// topologyColumns gives every node its column.
func topologyColumns(nodes []layoutNode, near [][]int) []int {
	const none = -1
	cols := make([]int, len(nodes))
	for i := range cols {
		cols[i] = none
	}
	is := func(i int, roles ...string) bool { return slices.Contains(roles, nodes[i].role) }

	var queue []int
	for i := range nodes {
		if is(i, "gateway") {
			cols[i] = 0
			queue = append(queue, i)
		}
	}
	first := min(len(queue), 1) // where a part of the site without a gateway starts
	spread := func(through func(int) bool) {
		for len(queue) > 0 {
			i := queue[0]
			queue = queue[1:]
			for _, n := range near[i] {
				if cols[n] == none && through(n) {
					cols[n] = cols[i] + 1
					queue = append(queue, n)
				}
			}
		}
	}
	busiest := func(among func(int) bool) int {
		best, links := none, 0
		for i := range nodes {
			if cols[i] != none || !among(i) {
				continue
			}
			n := 0
			for _, other := range near[i] {
				if among(other) {
					n++
				}
			}
			if best == none || n > links {
				best, links = i, n
			}
		}
		return best
	}
	isSwitch := func(i int) bool { return is(i, "switch") }
	spread(isSwitch)
	for i := busiest(isSwitch); i != none; i = busiest(isSwitch) {
		cols[i] = first
		queue = append(queue, i)
		spread(isSwitch)
	}
	// The other devices: after everything they are plugged into.
	for i := range nodes {
		if cols[i] != none {
			continue
		}
		for _, n := range near[i] {
			if is(n, "gateway", "switch") {
				cols[i] = max(cols[i], cols[n]+1)
			}
		}
	}
	// What is left hangs on one of those, or on nothing that carries the network.
	anything := func(int) bool { return true }
	for i := range nodes {
		if cols[i] != none {
			queue = append(queue, i)
		}
	}
	spread(anything)
	for i := busiest(anything); i != none; i = busiest(anything) {
		cols[i] = first
		queue = append(queue, i)
		spread(anything)
	}
	return cols
}
