package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

func normalizePortFace(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "rear":
		return "rear"
	case "both":
		return "both"
	default:
		return "front"
	}
}

// ListDevicePorts returns all ports for a device ordered by port_idx.
func (s *Store) ListDevicePorts(ctx context.Context, deviceID int64) ([]DevicePort, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT id, device_id, port_idx, name, kind, face, speed_mbps, poe_capable, vlan_tag, notes
		 FROM device_ports WHERE device_id = ? ORDER BY port_idx`,
		deviceID,
	)
	if err != nil {
		return nil, fmt.Errorf("list ports: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []DevicePort
	for rows.Next() {
		var p DevicePort
		var poe int
		if err := rows.Scan(&p.ID, &p.DeviceID, &p.PortIdx, &p.Name, &p.Kind, &p.Face, &p.SpeedMbps, &poe, &p.VLANTag, &p.Notes); err != nil {
			return nil, fmt.Errorf("scan port: %w", err)
		}
		p.Face = normalizePortFace(p.Face)
		p.PoECapable = poe != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListRackPorts returns a map of deviceID -> sorted DevicePorts for all devices in rackID.
func (s *Store) ListRackPorts(ctx context.Context, rackID int64) (map[int64][]DevicePort, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT p.id, p.device_id, p.port_idx, p.name, p.kind, p.face, p.speed_mbps, p.poe_capable, p.vlan_tag, p.notes
		 FROM device_ports p
		 JOIN devices d ON d.id = p.device_id
		 WHERE d.rack_id = ?
		 ORDER BY p.device_id, p.port_idx`,
		rackID,
	)
	if err != nil {
		return nil, fmt.Errorf("list rack ports: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64][]DevicePort)
	for rows.Next() {
		var p DevicePort
		var poe int
		if err := rows.Scan(&p.ID, &p.DeviceID, &p.PortIdx, &p.Name, &p.Kind, &p.Face, &p.SpeedMbps, &poe, &p.VLANTag, &p.Notes); err != nil {
			return nil, fmt.Errorf("scan rack port: %w", err)
		}
		p.Face = normalizePortFace(p.Face)
		p.PoECapable = poe != 0
		out[p.DeviceID] = append(out[p.DeviceID], p)
	}
	return out, rows.Err()
}

func updatePortFaceTx(ctx context.Context, tx *sql.Tx, portID int64, targetFace string) error {
	targetFace = normalizePortFace(targetFace)
	if targetFace == "front" || targetFace == "rear" {
		var frontCnt, rearCnt int
		if err := tx.QueryRowContext(ctx,
			`SELECT
				COALESCE(SUM(CASE WHEN (port_a_id = ? AND port_a_side = 'front') OR (port_b_id = ? AND port_b_side = 'front') THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN (port_a_id = ? AND port_a_side = 'rear')  OR (port_b_id = ? AND port_b_side = 'rear')  THEN 1 ELSE 0 END), 0)
			 FROM cables WHERE port_a_id = ? OR port_b_id = ?`,
			portID, portID, portID, portID, portID, portID,
		).Scan(&frontCnt, &rearCnt); err != nil {
			return fmt.Errorf("check port cables: %w", err)
		}
		if frontCnt > 0 && rearCnt > 0 {
			return errors.New("port has cables attached on both front and rear — remove one cable before switching to single-sided")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE cables SET port_a_side = ? WHERE port_a_id = ?`, targetFace, portID); err != nil {
			return fmt.Errorf("sync cable port_a_side: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE cables SET port_b_side = ? WHERE port_b_id = ?`, targetFace, portID); err != nil {
			return fmt.Errorf("sync cable port_b_side: %w", err)
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE device_ports SET face = ? WHERE id = ?`, targetFace, portID)
	return err
}

// UpdateDevicePortSpec updates a port's configured speed (when speedMbps >= 0), optional name, optional kind, and optional face.
func (s *Store) UpdateDevicePortSpec(ctx context.Context, rackID, deviceID, portID int64, name, kind, face string, speedMbps int) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin port spec tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curName, curKind string
	var curSpeed int
	if err := tx.QueryRowContext(ctx,
		`SELECT p.name, p.kind, p.speed_mbps FROM device_ports p JOIN devices d ON d.id = p.device_id
		 WHERE p.id = ? AND p.device_id = ? AND d.rack_id = ?`,
		portID, deviceID, rackID,
	).Scan(&curName, &curKind, &curSpeed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}

	if face != "" {
		if err := updatePortFaceTx(ctx, tx, portID, face); err != nil {
			return err
		}
	}
	newName := strings.TrimSpace(name)
	if newName == "" {
		newName = curName
	}
	newKind := curKind
	if strings.TrimSpace(kind) != "" {
		newKind = NormalizePortKind(kind)
	}
	newSpeed := curSpeed
	if speedMbps >= 0 {
		newSpeed = speedMbps
	}
	ids := []int64{portID}
	cables, err := portCablesTx(ctx, tx, ids)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE device_ports SET name = ?, kind = ?, speed_mbps = ? WHERE id = ?`, newName, newKind, newSpeed, portID); err != nil {
		return fmt.Errorf("update port %d: %w", portID, err)
	}
	if err := checkPortCablesTx(ctx, tx, ids, cables); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateDevicePortFace moves a single port to "front", "rear", or "both" (passthrough).
func (s *Store) UpdateDevicePortFace(ctx context.Context, rackID, deviceID, portID int64, face string) error {
	targetFace := normalizePortFace(face)
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin port face tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM device_ports p JOIN devices d ON d.id = p.device_id
		 WHERE p.id = ? AND p.device_id = ? AND d.rack_id = ?`,
		portID, deviceID, rackID,
	).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return ErrNotFound
	}
	if err := updatePortFaceTx(ctx, tx, portID, targetFace); err != nil {
		return err
	}
	return tx.Commit()
}

// SetAllDevicePortsFace moves every port on deviceID to "front", "rear", or "both".
func (s *Store) SetAllDevicePortsFace(ctx context.Context, rackID, deviceID int64, face string) error {
	targetFace := normalizePortFace(face)
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin bulk port face tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices WHERE id = ? AND rack_id = ?`, deviceID, rackID).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return ErrNotFound
	}

	rows, err := tx.QueryContext(ctx, `SELECT id FROM device_ports WHERE device_id = ? ORDER BY port_idx`, deviceID)
	if err != nil {
		return err
	}
	var portIDs []int64
	for rows.Next() {
		var pid int64
		if err := rows.Scan(&pid); err != nil {
			_ = rows.Close()
			return err
		}
		portIDs = append(portIDs, pid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, pid := range portIDs {
		if err := updatePortFaceTx(ctx, tx, pid, targetFace); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DefaultSpeedForPortKind returns a sensible default rated speed (Mbps) for a connector kind.
func DefaultSpeedForPortKind(kind string) int {
	switch NormalizePortKind(kind) {
	case "sfp":
		return 1000
	case "sfp_plus":
		return 10000
	case "sfp28":
		return 25000
	case "qsfp":
		return 40000
	case "rj45":
		return 1000
	default:
		return 0
	}
}

func defaultPortNamePrefix(kind string) string {
	switch NormalizePortKind(kind) {
	case "sfp":
		return "SFP"
	case "sfp_plus":
		return "SFP+"
	case "sfp28":
		return "SFP28"
	case "qsfp":
		return "QSFP"
	case "keystone":
		return "K"
	case "power":
		return "Outlet"
	case "console":
		return "Console"
	default:
		return "Port"
	}
}

// AddDevicePortsBatch atomically appends count new ports onto deviceID inside rackID.
// When speedMbps < 0, a connector-aware default rated speed is chosen automatically.
func (s *Store) AddDevicePortsBatch(ctx context.Context, rackID, deviceID int64, count int, kind string, speedMbps int, face string, poe bool, namePrefix string) ([]DevicePort, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin add ports batch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	created, err := addPortsTx(ctx, tx, rackID, deviceID, count, kind, speedMbps, face, poe, namePrefix)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit add ports batch: %w", err)
	}
	return created, nil
}

func addPortsTx(ctx context.Context, tx *sql.Tx, rackID, deviceID int64, count int, kind string, speedMbps int, face string, poe bool, namePrefix string) ([]DevicePort, error) {
	if count < 1 || count > 48 {
		return nil, errors.New("port count must be between 1 and 48")
	}
	normKind := NormalizePortKind(kind)
	if speedMbps < 0 {
		speedMbps = DefaultSpeedForPortKind(normKind)
	}
	if strings.TrimSpace(face) == "" {
		if normKind == "keystone" {
			face = "both"
		} else {
			face = "front"
		}
	}
	normFace := normalizePortFace(face)

	var dev Device
	err := tx.QueryRowContext(ctx, `SELECT category FROM devices WHERE id = ? AND rack_id = ?`, deviceID, rackID).Scan(&dev.Category)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSpace(namePrefix)
	if prefix == "" {
		prefix = defaultPortNamePrefix(normKind)
		if normKind == "power" && !dev.GivesPower() {
			prefix = "PSU"
		}
	}

	var existingCount, maxIdx int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(port_idx), 0) FROM device_ports WHERE device_id = ?`, deviceID).Scan(&existingCount, &maxIdx); err != nil {
		return nil, err
	}
	if existingCount+count > 128 {
		return nil, fmt.Errorf("cannot exceed 128 ports per device (currently %d)", existingCount)
	}

	created := make([]DevicePort, 0, count)
	for i := 1; i <= count; i++ {
		idx := maxIdx + i
		var name string
		if prefix == "K" {
			name = fmt.Sprintf("K%02d", idx)
		} else if prefix == "PSU" {
			// Power supplies are numbered on their own: "PSU 1", whatever other ports the device has.
			for n, taken := 1, true; taken; n++ {
				name = fmt.Sprintf("PSU %d", n)
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM device_ports WHERE device_id = ? AND name = ?)`, deviceID, name).Scan(&taken); err != nil {
					return nil, err
				}
			}
		} else {
			name = fmt.Sprintf("%s %d", prefix, idx)
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO device_ports (device_id, port_idx, name, kind, face, speed_mbps, poe_capable)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			deviceID, idx, name, normKind, normFace, max(0, speedMbps), boolToInt(poe),
		)
		if err != nil {
			return nil, fmt.Errorf("insert port %d: %w", idx, err)
		}
		pid, _ := res.LastInsertId()
		created = append(created, DevicePort{
			ID:         pid,
			DeviceID:   deviceID,
			PortIdx:    idx,
			Name:       name,
			Kind:       normKind,
			Face:       normFace,
			SpeedMbps:  max(0, speedMbps),
			PoECapable: poe,
		})
	}
	return created, nil
}

// UpdateDevicePortsGroup atomically updates kind (when non-empty), speedMbps (when >= 0),
// and face (when non-empty) across all specified portIDs belonging to deviceID inside rackID.
func (s *Store) UpdateDevicePortsGroup(ctx context.Context, rackID, deviceID int64, portIDs []int64, kind string, speedMbps int, face string) error {
	if len(portIDs) == 0 {
		return errors.New("no ports specified")
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update port group tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	normKind := ""
	if strings.TrimSpace(kind) != "" {
		normKind = NormalizePortKind(kind)
	}
	cables, err := portCablesTx(ctx, tx, portIDs)
	if err != nil {
		return err
	}
	for _, pid := range portIDs {
		var curKind string
		var curSpeed int
		if err := tx.QueryRowContext(ctx,
			`SELECT p.kind, p.speed_mbps FROM device_ports p JOIN devices d ON d.id = p.device_id
			 WHERE p.id = ? AND p.device_id = ? AND d.rack_id = ?`,
			pid, deviceID, rackID,
		).Scan(&curKind, &curSpeed); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if face != "" {
			if err := updatePortFaceTx(ctx, tx, pid, face); err != nil {
				return err
			}
		}
		nextKind := curKind
		if normKind != "" {
			nextKind = normKind
		}
		nextSpeed := curSpeed
		if speedMbps >= 0 {
			nextSpeed = speedMbps
		}
		if _, err := tx.ExecContext(ctx, `UPDATE device_ports SET kind = ?, speed_mbps = ? WHERE id = ?`, nextKind, nextSpeed, pid); err != nil {
			return fmt.Errorf("update group port %d: %w", pid, err)
		}
	}
	if err := checkPortCablesTx(ctx, tx, portIDs, cables); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteDevicePort removes a single uncabled port from deviceID inside rackID.
func (s *Store) DeleteDevicePort(ctx context.Context, rackID, deviceID, portID int64) error {
	return s.DeleteDevicePortsBatch(ctx, rackID, deviceID, []int64{portID})
}

// DeleteDevicePortsBatch atomically removes all specified portIDs from deviceID inside rackID,
// refusing the entire operation if any targeted port currently has a cable attached.
func (s *Store) DeleteDevicePortsBatch(ctx context.Context, rackID, deviceID int64, portIDs []int64) error {
	if len(portIDs) == 0 {
		return errors.New("no ports specified")
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete ports tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cabledCount := 0
	for _, pid := range portIDs {
		var exists int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM device_ports p JOIN devices d ON d.id = p.device_id
			 WHERE p.id = ? AND p.device_id = ? AND d.rack_id = ?`,
			pid, deviceID, rackID,
		).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return ErrNotFound
		}
		var cables int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM cables WHERE port_a_id = ? OR port_b_id = ?`, pid, pid).Scan(&cables); err != nil {
			return err
		}
		if cables > 0 {
			cabledCount++
		}
	}
	if cabledCount > 0 {
		if len(portIDs) == 1 {
			return fmt.Errorf("%w: disconnect the cable on this port before removing it", ErrPortOccupied)
		}
		return fmt.Errorf("%w: %d port(s) in this group have cables attached — disconnect them first", ErrPortOccupied, cabledCount)
	}
	for _, pid := range portIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM device_ports WHERE id = ?`, pid); err != nil {
			return fmt.Errorf("delete port %d: %w", pid, err)
		}
	}
	return tx.Commit()
}

// ConnectorToPortKind maps a live connector label (e.g. "SFP+", "SFP28", "QSFP", "RJ45") to a stored DevicePort.Kind.
func ConnectorToPortKind(connector string) string {
	c := strings.ToLower(strings.TrimSpace(connector))
	switch {
	case strings.Contains(c, "qsfp"):
		return "qsfp"
	case strings.Contains(c, "sfp28"):
		return "sfp28"
	case strings.Contains(c, "sfp+") || strings.Contains(c, "sfp_plus"):
		return "sfp_plus"
	case strings.Contains(c, "sfp"):
		return "sfp"
	case c == "power":
		return "power"
	case c == "console":
		return "console"
	case c == "keystone":
		return "keystone"
	default:
		return "rj45"
	}
}

// NormalizePortKind normalizes a port kind string to a valid canonical DevicePort.Kind.
func NormalizePortKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "sfp":
		return "sfp"
	case "sfp+", "sfp_plus", "sfpplus":
		return "sfp_plus"
	case "sfp28":
		return "sfp28"
	case "qsfp", "qsfp+", "qsfp28":
		return "qsfp"
	case "power":
		return "power"
	case "console":
		return "console"
	case "keystone":
		return "keystone"
	default:
		return "rj45"
	}
}
