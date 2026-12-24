package store

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
)

func facesOverlap(a, b string) bool {
	if a == "full" || b == "full" {
		return true
	}
	return a == b
}

func rangesOverlap(posA, heightA, posB, heightB int) bool {
	topA := posA + heightA - 1
	topB := posB + heightB - 1
	return posA <= topB && posB <= topA
}

func (s *Store) checkCollisionTx(ctx context.Context, tx *sql.Tx, rackID, excludeDeviceID int64, uPos, uHeight int, face string) error {
	var rackU int
	if err := tx.QueryRowContext(ctx, `SELECT u_height FROM racks WHERE id = ?`, rackID).Scan(&rackU); err != nil {
		return fmt.Errorf("lookup rack height: %w", err)
	}
	if uPos < 1 || uHeight < 1 || uPos+uHeight-1 > rackU {
		return fmt.Errorf("%w: U%d–U%d exceeds rack bounds (1–%d)", ErrUCollision, uPos, uPos+uHeight-1, rackU)
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT id, name, u_position, u_height, face FROM devices WHERE rack_id = ? AND id != ? AND parent_device_id IS NULL`,
		rackID, excludeDeviceID,
	)
	if err != nil {
		return fmt.Errorf("check collisions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var oid int64
		var name, oface string
		var opos, oh int
		if err := rows.Scan(&oid, &name, &opos, &oh, &oface); err != nil {
			return err
		}
		if facesOverlap(face, oface) && rangesOverlap(uPos, uHeight, opos, oh) {
			return fmt.Errorf("%w: overlaps %q at U%d–U%d (%s)", ErrUCollision, name, opos, opos+oh-1, oface)
		}
	}
	return rows.Err()
}

type rackSlotItem struct {
	ID        int64
	UPosition int
	UHeight   int
	Face      string
}

func (r rackSlotItem) top() int { return r.UPosition + r.UHeight - 1 }

// planSmartRackSwap computes new non-overlapping U positions for swapping movingID onto targetID.
// When movingID and targetID are in the same contiguous stack, swapping their order re-packs the
// stack snugly in-place. When separated by empty U space, each device replaces the other top-aligned
// and shifts neighboring devices below down (for taller inserts) or up (for shorter inserts) to stay
// snug, cascading any downstream overlaps and bouncing off U1 if needed.
func planSmartRackSwap(rackUHeight int, all []rackSlotItem, movingID, targetID int64, targetFace string) ([]rackSlotItem, error) {
	var moving, target rackSlotItem
	foundMoving, foundTarget := false, false
	for _, d := range all {
		if d.ID == movingID {
			moving = d
			foundMoving = true
		}
		if d.ID == targetID {
			target = d
			foundTarget = true
		}
	}
	if !foundMoving || !foundTarget {
		return nil, ErrNotFound
	}

	movingOnSameRail := facesOverlap(moving.Face, targetFace) && moving.Face == targetFace

	var rail []rackSlotItem
	for _, d := range all {
		if d.ID == movingID && !movingOnSameRail {
			continue
		}
		if facesOverlap(d.Face, targetFace) {
			rail = append(rail, d)
		}
	}
	slices.SortFunc(rail, func(a, b rackSlotItem) int {
		if c := cmp.Compare(b.top(), a.top()); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})

	// Ensure target is present on the conflicting rail.
	targetIdxInRail := -1
	for i, d := range rail {
		if d.ID == targetID {
			targetIdxInRail = i
			break
		}
	}
	if targetIdxInRail < 0 {
		return nil, fmt.Errorf("%w: target device is on a non-conflicting rail", ErrUCollision)
	}

	var ordered []rackSlotItem
	if movingOnSameRail {
		// Partition rail into contiguous top-down stacks (no empty U between neighbors).
		var stacks [][]rackSlotItem
		for _, d := range rail {
			if len(stacks) == 0 {
				stacks = append(stacks, []rackSlotItem{d})
				continue
			}
			cur := stacks[len(stacks)-1]
			prev := cur[len(cur)-1]
			if prev.UPosition == d.top()+1 {
				stacks[len(stacks)-1] = append(cur, d)
			} else {
				stacks = append(stacks, []rackSlotItem{d})
			}
		}

		stackA, idxA := -1, -1
		stackB, idxB := -1, -1
		for si, st := range stacks {
			for di, d := range st {
				if d.ID == movingID {
					stackA, idxA = si, di
				}
				if d.ID == targetID {
					stackB, idxB = si, di
				}
			}
		}
		if stackA < 0 || stackB < 0 {
			return nil, ErrNotFound
		}

		if stackA == stackB {
			// Same contiguous stack: swap order and re-pack snugly top-down from original stack top.
			st := stacks[stackA]
			stackTop := st[0].top()
			st[idxA], st[idxB] = st[idxB], st[idxA]
			cursorTop := stackTop
			for i := range st {
				st[i].UPosition = cursorTop - st[i].UHeight + 1
				cursorTop = st[i].UPosition - 1
			}
			stacks[stackA] = st
		} else {
			// Separate stacks: exchange top-aligned and pack each stack's lower tail snugly.
			topA := stacks[stackA][idxA].top()
			topB := stacks[stackB][idxB].top()

			devA := stacks[stackA][idxA]
			devB := stacks[stackB][idxB]
			stacks[stackB][idxB] = devA
			stacks[stackA][idxA] = devB

			packTail := func(st []rackSlotItem, startIdx, anchorTop int) {
				cursorTop := anchorTop
				for i := startIdx; i < len(st); i++ {
					st[i].UPosition = cursorTop - st[i].UHeight + 1
					cursorTop = st[i].UPosition - 1
				}
			}
			packTail(stacks[stackB], idxB, topB)
			packTail(stacks[stackA], idxA, topA)
		}

		for _, st := range stacks {
			ordered = append(ordered, st...)
		}
	} else {
		// Cross-rail drop onto target: insert moving before target top-aligned to target.top(),
		// pushing target and lower devices downward cleanly.
		inserted := moving
		inserted.Face = targetFace
		inserted.UPosition = target.top() - inserted.UHeight + 1

		ordered = make([]rackSlotItem, 0, len(rail)+1)
		ordered = append(ordered, rail[:targetIdxInRail]...)
		ordered = append(ordered, inserted)
		ordered = append(ordered, rail[targetIdxInRail:]...)
	}

	return cascadeAndValidateRackLayout(rackUHeight, all, ordered, "swap")
}

// planSmartRackResize grows or shrinks deviceID in-place (anchored at its current top U),
// shifting contiguous units below it down when growing or pulling them up snugly when shrinking,
// cascading any downstream overlaps and bouncing off U1 if needed.
func planSmartRackResize(rackUHeight int, all []rackSlotItem, deviceID int64, newHeight int, newFace string) ([]rackSlotItem, error) {
	if newHeight < 1 || newHeight > rackUHeight {
		return nil, fmt.Errorf("%w: invalid device height %dU for %dU rack", ErrUCollision, newHeight, rackUHeight)
	}
	var target rackSlotItem
	found := false
	for _, d := range all {
		if d.ID == deviceID {
			target = d
			found = true
			break
		}
	}
	if !found {
		return nil, ErrNotFound
	}

	var rail []rackSlotItem
	for _, d := range all {
		if d.ID == deviceID {
			item := d
			item.Face = newFace
			rail = append(rail, item)
			continue
		}
		if facesOverlap(d.Face, newFace) {
			rail = append(rail, d)
		}
	}
	slices.SortFunc(rail, func(a, b rackSlotItem) int {
		if c := cmp.Compare(b.top(), a.top()); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})

	// Partition conflicting rail into contiguous top-down stacks before resizing.
	var stacks [][]rackSlotItem
	for _, d := range rail {
		if len(stacks) == 0 {
			stacks = append(stacks, []rackSlotItem{d})
			continue
		}
		cur := stacks[len(stacks)-1]
		prev := cur[len(cur)-1]
		if prev.UPosition == d.top()+1 {
			stacks[len(stacks)-1] = append(cur, d)
		} else {
			stacks = append(stacks, []rackSlotItem{d})
		}
	}

	// Anchor target at its original top U, resize it, and pack everything below it in its stack snugly.
	origTop := target.top()
	for si, st := range stacks {
		for di, d := range st {
			if d.ID == deviceID {
				st[di].UHeight = newHeight
				st[di].Face = newFace
				cursorTop := origTop
				for i := di; i < len(st); i++ {
					st[i].UPosition = cursorTop - st[i].UHeight + 1
					cursorTop = st[i].UPosition - 1
				}
				stacks[si] = st
				break
			}
		}
	}

	var ordered []rackSlotItem
	for _, st := range stacks {
		ordered = append(ordered, st...)
	}
	return cascadeAndValidateRackLayout(rackUHeight, all, ordered, "resize")
}

func cascadeAndValidateRackLayout(rackUHeight int, all, ordered []rackSlotItem, verb string) ([]rackSlotItem, error) {
	// Pass 1: cascade any downward overlaps top-to-bottom.
	for i := 0; i < len(ordered)-1; i++ {
		if ordered[i+1].top() >= ordered[i].UPosition {
			ordered[i+1].UPosition = ordered[i].UPosition - ordered[i+1].UHeight
		}
	}
	// Pass 2: if pushed below U1, bounce upward from U1.
	if len(ordered) > 0 && ordered[len(ordered)-1].UPosition < 1 {
		ordered[len(ordered)-1].UPosition = 1
		for i := len(ordered) - 2; i >= 0; i-- {
			if ordered[i].UPosition <= ordered[i+1].top() {
				ordered[i].UPosition = ordered[i+1].top() + 1
			}
		}
	}

	// Merge planned positions back with untouched devices on non-conflicting rails and verify invariants.
	plannedByID := make(map[int64]rackSlotItem, len(ordered))
	for _, d := range ordered {
		plannedByID[d.ID] = d
	}
	finalAll := make([]rackSlotItem, len(all))
	for i, d := range all {
		if p, ok := plannedByID[d.ID]; ok {
			finalAll[i] = p
		} else {
			finalAll[i] = d
		}
	}

	for i, a := range finalAll {
		if a.UPosition < 1 || a.top() > rackUHeight {
			return nil, fmt.Errorf("%w: not enough space in rack to %s device", ErrUCollision, verb)
		}
		for j := i + 1; j < len(finalAll); j++ {
			b := finalAll[j]
			if facesOverlap(a.Face, b.Face) && rangesOverlap(a.UPosition, a.UHeight, b.UPosition, b.UHeight) {
				return nil, fmt.Errorf("%w: %s conflicts with device on opposite rail", ErrUCollision, verb)
			}
		}
	}
	return finalAll, nil
}

// FindFreeSlot finds the first open U position in rackID that fits uHeight on face.
func (s *Store) FindFreeSlot(ctx context.Context, rackID int64, uHeight int, face string) (int, error) {
	rack, err := s.GetRack(ctx, rackID)
	if err != nil {
		return 0, err
	}
	devs, err := s.ListRackDevices(ctx, rackID)
	if err != nil {
		return 0, err
	}
	if face == "" {
		face = "front"
	}
	for u := rack.UHeight - uHeight + 1; u >= 1; u-- {
		conflict := false
		for _, d := range devs {
			if d.IsHosted() {
				continue
			}
			if facesOverlap(face, d.Face) && rangesOverlap(u, uHeight, d.UPosition, d.UHeight) {
				conflict = true
				break
			}
		}
		if !conflict {
			return u, nil
		}
	}
	return 0, fmt.Errorf("%w: no free %dU slot available in %s", ErrUCollision, uHeight, rack.Name)
}
