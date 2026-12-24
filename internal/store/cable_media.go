package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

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

// worsens reports whether a cable with the problem before can't get the problem after. It may keep the one it has,
// or trade powerToData for a lesser one, so that a cable from before these checks can be repaired step by step.
func worsens(before, after string) bool {
	return after != "" && after != before && before != powerToData
}

// portCable is the cable of a port, with what is wrong with it.
type portCable struct {
	id             int64
	port, mismatch string
}

func portCablesTx(ctx context.Context, tx *sql.Tx, portIDs []int64) ([]portCable, error) {
	var out []portCable
	for _, pid := range portIDs {
		rows, err := tx.QueryContext(ctx,
			`SELECT c.id, p.name, pa.kind, pb.kind, c.cable_type
			 FROM cables c
			 JOIN device_ports p ON p.id = ?
			 JOIN device_ports pa ON pa.id = c.port_a_id
			 JOIN device_ports pb ON pb.id = c.port_b_id
			 WHERE p.id IN (c.port_a_id, c.port_b_id)
			 ORDER BY c.id`, pid)
		if err != nil {
			return nil, fmt.Errorf("list cables of port %d: %w", pid, err)
		}
		for rows.Next() {
			var c portCable
			var kindA, kindB, cableType string
			if err := rows.Scan(&c.id, &c.port, &kindA, &kindB, &cableType); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan cable of port %d: %w", pid, err)
			}
			c.mismatch = cableMismatch(kindA, kindB, cableType)
			out = append(out, c)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("list cables of port %d: %w", pid, err)
		}
	}
	return out, nil
}

// checkPortCablesTx refuses a change of ports that breaks one of their cables. before is what portCablesTx said
// about the same ports before the change.
func checkPortCablesTx(ctx context.Context, tx *sql.Tx, portIDs []int64, before []portCable) error {
	after, err := portCablesTx(ctx, tx, portIDs)
	if err != nil {
		return err
	}
	for i, c := range after {
		if worsens(before[i].mismatch, c.mismatch) {
			return fmt.Errorf("%w: take the cable off %s before you change its connector", ErrCableMismatch, before[i].port)
		}
	}
	return nil
}
