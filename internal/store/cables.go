package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

func resolveCablePortSide(requested, portFace string) (string, error) {
	pf := normalizePortFace(portFace)
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "" {
		if pf == "rear" {
			return "rear", nil
		}
		return "front", nil
	}
	if req != "front" && req != "rear" {
		return "", fmt.Errorf("invalid port side %q", requested)
	}
	if pf != "both" && pf != req {
		return "", fmt.Errorf("port is mounted on the %s, not %s", pf, req)
	}
	return req, nil
}

// ListRackCables returns all patch cables within a rack with resolved device and port names.
func (s *Store) ListRackCables(ctx context.Context, rackID int64) ([]Cable, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT c.id, c.rack_id, c.port_a_id, c.port_a_side, c.port_b_id, c.port_b_side,
		        da.id, da.name, pa.name, pa.port_idx,
		        db.id, db.name, pb.name, pb.port_idx,
		        c.cable_type, c.color, c.length_m, c.label, c.notes, c.created_at
		 FROM cables c
		 JOIN device_ports pa ON pa.id = c.port_a_id
		 JOIN devices da ON da.id = pa.device_id
		 JOIN device_ports pb ON pb.id = c.port_b_id
		 JOIN devices db ON db.id = pb.device_id
		 WHERE c.rack_id = ?
		 ORDER BY c.id`,
		rackID,
	)
	if err != nil {
		return nil, fmt.Errorf("list cables: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Cable
	for rows.Next() {
		var c Cable
		if err := rows.Scan(
			&c.ID, &c.RackID, &c.PortAID, &c.PortASide, &c.PortBID, &c.PortBSide,
			&c.DeviceAID, &c.DeviceAName, &c.PortAName, &c.PortAIdx,
			&c.DeviceBID, &c.DeviceBName, &c.PortBName, &c.PortBIdx,
			&c.CableType, &c.Color, &c.LengthM, &c.Label, &c.Notes, &c.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan cable: %w", err)
		}
		if c.PortASide != "rear" {
			c.PortASide = "front"
		}
		if c.PortBSide != "rear" {
			c.PortBSide = "front"
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CreateCable links two distinct unoccupied (port, side) endpoints belonging to c.RackID.
func (s *Store) CreateCable(ctx context.Context, c Cable) (int64, error) {
	if c.PortAID == 0 || c.PortBID == 0 {
		return 0, errors.New("both cable endpoints are required")
	}
	if c.PortAID == c.PortBID {
		return 0, errors.New("cannot connect a port to itself")
	}
	if c.CableType == "" {
		c.CableType = "cat6"
	}
	c.Color = sanitizeHexColor(c.Color)
	if c.LengthM <= 0 {
		c.LengthM = 0.5
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin cable tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Verify both ports exist, belong to c.RackID, and support the requested elevation side.
	var rackA, rackB int64
	var faceA, faceB string
	if err := tx.QueryRowContext(ctx,
		`SELECT d.rack_id, p.face FROM device_ports p JOIN devices d ON d.id = p.device_id WHERE p.id = ?`, c.PortAID,
	).Scan(&rackA, &faceA); err != nil {
		return 0, errors.New("source port not found")
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT d.rack_id, p.face FROM device_ports p JOIN devices d ON d.id = p.device_id WHERE p.id = ?`, c.PortBID,
	).Scan(&rackB, &faceB); err != nil {
		return 0, errors.New("destination port not found")
	}
	if rackA != c.RackID || rackB != c.RackID {
		return 0, errors.New("both ports must belong to the target rack")
	}
	sideA, err := resolveCablePortSide(c.PortASide, faceA)
	if err != nil {
		return 0, fmt.Errorf("source port: %w", err)
	}
	sideB, err := resolveCablePortSide(c.PortBSide, faceB)
	if err != nil {
		return 0, fmt.Errorf("destination port: %w", err)
	}

	// Enforce strict 1-cable-per-(port, side) occupancy (passthrough keystones allow 1 front + 1 rear).
	var occupied int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM cables
		 WHERE (port_a_id = ? AND port_a_side = ?)
		    OR (port_b_id = ? AND port_b_side = ?)
		    OR (port_a_id = ? AND port_a_side = ?)
		    OR (port_b_id = ? AND port_b_side = ?)`,
		c.PortAID, sideA, c.PortAID, sideA, c.PortBID, sideB, c.PortBID, sideB,
	).Scan(&occupied); err != nil {
		return 0, fmt.Errorf("check port occupancy: %w", err)
	}
	if occupied > 0 {
		return 0, ErrPortOccupied
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO cables (rack_id, port_a_id, port_a_side, port_b_id, port_b_side, cable_type, color, length_m, label, notes)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.RackID, c.PortAID, sideA, c.PortBID, sideB, c.CableType, c.Color, c.LengthM, c.Label, c.Notes,
	)
	if err != nil {
		return 0, fmt.Errorf("insert cable: %w", err)
	}
	id, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit cable: %w", err)
	}
	return id, nil
}

// GetCableInRack returns a single patch cable with resolved device and port names scoped to rackID.
func (s *Store) GetCableInRack(ctx context.Context, rackID, cableID int64) (Cable, error) {
	var c Cable
	err := s.read.QueryRowContext(ctx,
		`SELECT c.id, c.rack_id, c.port_a_id, c.port_a_side, c.port_b_id, c.port_b_side,
		        da.id, da.name, pa.name, pa.port_idx,
		        db.id, db.name, pb.name, pb.port_idx,
		        c.cable_type, c.color, c.length_m, c.label, c.notes, c.created_at
		 FROM cables c
		 JOIN device_ports pa ON pa.id = c.port_a_id
		 JOIN devices da ON da.id = pa.device_id
		 JOIN device_ports pb ON pb.id = c.port_b_id
		 JOIN devices db ON db.id = pb.device_id
		 WHERE c.id = ? AND c.rack_id = ?`,
		cableID, rackID,
	).Scan(
		&c.ID, &c.RackID, &c.PortAID, &c.PortASide, &c.PortBID, &c.PortBSide,
		&c.DeviceAID, &c.DeviceAName, &c.PortAName, &c.PortAIdx,
		&c.DeviceBID, &c.DeviceBName, &c.PortBName, &c.PortBIdx,
		&c.CableType, &c.Color, &c.LengthM, &c.Label, &c.Notes, &c.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Cable{}, ErrNotFound
	}
	if err != nil {
		return Cable{}, fmt.Errorf("get cable %d: %w", cableID, err)
	}
	if c.PortASide != "rear" {
		c.PortASide = "front"
	}
	if c.PortBSide != "rear" {
		c.PortBSide = "front"
	}
	return c, nil
}

// UpdateCable edits a patch cable's endpoints, sides, and metadata within c.RackID while enforcing
// strict 1-cable-per-(port, side) occupancy across all other cables.
func (s *Store) UpdateCable(ctx context.Context, c Cable) error {
	if c.PortAID == 0 || c.PortBID == 0 {
		return errors.New("both cable endpoints are required")
	}
	if c.PortAID == c.PortBID {
		return errors.New("cannot connect a port to itself")
	}
	if c.CableType == "" {
		c.CableType = "cat6"
	}
	c.Color = sanitizeHexColor(c.Color)
	if c.LengthM <= 0 {
		c.LengthM = 0.5
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update cable tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM cables WHERE id = ? AND rack_id = ?`, c.ID, c.RackID).Scan(&exists); err != nil {
		return fmt.Errorf("lookup cable %d: %w", c.ID, err)
	}
	if exists == 0 {
		return ErrNotFound
	}

	var rackA, rackB int64
	var faceA, faceB string
	if err := tx.QueryRowContext(ctx,
		`SELECT d.rack_id, p.face FROM device_ports p JOIN devices d ON d.id = p.device_id WHERE p.id = ?`, c.PortAID,
	).Scan(&rackA, &faceA); err != nil {
		return errors.New("source port not found")
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT d.rack_id, p.face FROM device_ports p JOIN devices d ON d.id = p.device_id WHERE p.id = ?`, c.PortBID,
	).Scan(&rackB, &faceB); err != nil {
		return errors.New("destination port not found")
	}
	if rackA != c.RackID || rackB != c.RackID {
		return errors.New("both ports must belong to the target rack")
	}
	sideA, err := resolveCablePortSide(c.PortASide, faceA)
	if err != nil {
		return fmt.Errorf("source port: %w", err)
	}
	sideB, err := resolveCablePortSide(c.PortBSide, faceB)
	if err != nil {
		return fmt.Errorf("destination port: %w", err)
	}

	var occupied int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM cables
		 WHERE id != ? AND (
		       (port_a_id = ? AND port_a_side = ?)
		    OR (port_b_id = ? AND port_b_side = ?)
		    OR (port_a_id = ? AND port_a_side = ?)
		    OR (port_b_id = ? AND port_b_side = ?)
		 )`,
		c.ID, c.PortAID, sideA, c.PortAID, sideA, c.PortBID, sideB, c.PortBID, sideB,
	).Scan(&occupied); err != nil {
		return fmt.Errorf("check port occupancy: %w", err)
	}
	if occupied > 0 {
		return ErrPortOccupied
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE cables
		 SET port_a_id = ?, port_a_side = ?, port_b_id = ?, port_b_side = ?, cable_type = ?, color = ?, length_m = ?, label = ?, notes = ?
		 WHERE id = ? AND rack_id = ?`,
		c.PortAID, sideA, c.PortBID, sideB, c.CableType, c.Color, c.LengthM, strings.TrimSpace(c.Label), strings.TrimSpace(c.Notes),
		c.ID, c.RackID,
	); err != nil {
		return fmt.Errorf("update cable %d: %w", c.ID, err)
	}
	return tx.Commit()
}

// DeleteCable removes a patch cable by ID.
func (s *Store) DeleteCable(ctx context.Context, id int64) error {
	_, err := s.write.ExecContext(ctx, `DELETE FROM cables WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete cable %d: %w", id, err)
	}
	return nil
}

// DeleteCableInRack removes cableID only if it belongs to rackID.
func (s *Store) DeleteCableInRack(ctx context.Context, rackID, cableID int64) error {
	res, err := s.write.ExecContext(ctx, `DELETE FROM cables WHERE id = ? AND rack_id = ?`, cableID, rackID)
	if err != nil {
		return fmt.Errorf("delete cable %d: %w", cableID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func sanitizeHexColor(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) == 7 && raw[0] == '#' {
		valid := true
		for _, c := range raw[1:] {
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				valid = false
				break
			}
		}
		if valid {
			return raw
		}
	}
	return "#2f7cf6"
}
