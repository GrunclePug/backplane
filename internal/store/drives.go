package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// NormalizeDriveType normalizes a drive type string into nvme, ssd, hdd, or disk.
func NormalizeDriveType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "nvme":
		return "nvme"
	case "ssd":
		return "ssd"
	case "hdd":
		return "hdd"
	default:
		return "disk"
	}
}

// ListDeviceDrives returns all physical drives stored on deviceID ordered by slot index.
func (s *Store) ListDeviceDrives(ctx context.Context, deviceID int64) ([]DeviceDrive, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT id, device_id, slot_idx, name, drive_type, model, serial, interface, size_bytes, rpm, pool, source
		 FROM device_drives
		 WHERE device_id = ?
		 ORDER BY slot_idx, id`,
		deviceID,
	)
	if err != nil {
		return nil, fmt.Errorf("list device drives: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []DeviceDrive
	for rows.Next() {
		var d DeviceDrive
		if err := rows.Scan(
			&d.ID, &d.DeviceID, &d.SlotIdx, &d.Name, &d.DriveType,
			&d.Model, &d.Serial, &d.Interface, &d.SizeBytes, &d.RPM, &d.Pool, &d.Source,
		); err != nil {
			return nil, fmt.Errorf("scan device drive: %w", err)
		}
		d.DriveType = NormalizeDriveType(d.DriveType)
		if d.Source == "" {
			d.Source = "auto"
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListRackDrives returns all drives for every device mounted in rackID, grouped by device ID.
func (s *Store) ListRackDrives(ctx context.Context, rackID int64) (map[int64][]DeviceDrive, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT dr.id, dr.device_id, dr.slot_idx, dr.name, dr.drive_type, dr.model, dr.serial,
		        dr.interface, dr.size_bytes, dr.rpm, dr.pool, dr.source
		 FROM device_drives dr
		 JOIN devices d ON d.id = dr.device_id
		 WHERE d.rack_id = ?
		 ORDER BY dr.device_id, dr.slot_idx, dr.id`,
		rackID,
	)
	if err != nil {
		return nil, fmt.Errorf("list rack drives: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64][]DeviceDrive)
	for rows.Next() {
		var d DeviceDrive
		if err := rows.Scan(
			&d.ID, &d.DeviceID, &d.SlotIdx, &d.Name, &d.DriveType,
			&d.Model, &d.Serial, &d.Interface, &d.SizeBytes, &d.RPM, &d.Pool, &d.Source,
		); err != nil {
			return nil, fmt.Errorf("scan rack drive: %w", err)
		}
		d.DriveType = NormalizeDriveType(d.DriveType)
		if d.Source == "" {
			d.Source = "auto"
		}
		out[d.DeviceID] = append(out[d.DeviceID], d)
	}
	return out, rows.Err()
}

// CreateDeviceDrivesBatch atomically adds count manual physical drives onto deviceID inside rackID.
func (s *Store) CreateDeviceDrivesBatch(ctx context.Context, rackID, deviceID int64, tmpl DeviceDrive, count int) ([]DeviceDrive, error) {
	if count < 1 || count > 24 {
		return nil, errors.New("drive quantity must be between 1 and 24")
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create drives batch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices WHERE id = ? AND rack_id = ?`, deviceID, rackID).Scan(&exists); err != nil {
		return nil, err
	}
	if exists == 0 {
		return nil, ErrNotFound
	}

	var maxSlot int
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(slot_idx), 0) FROM device_drives WHERE device_id = ?`, deviceID).Scan(&maxSlot)

	baseName := strings.TrimSpace(tmpl.Name)
	driveType := NormalizeDriveType(tmpl.DriveType)
	model := strings.TrimSpace(tmpl.Model)
	serial := strings.TrimSpace(tmpl.Serial)
	iface := strings.TrimSpace(tmpl.Interface)
	if iface == "" {
		switch driveType {
		case "nvme":
			iface = "NVMe"
		case "ssd", "hdd":
			iface = "SATA"
		}
	}
	sizeBytes := max(int64(0), tmpl.SizeBytes)
	rpm := max(0, tmpl.RPM)
	pool := strings.TrimSpace(tmpl.Pool)
	source := tmpl.Source
	if source != "auto" {
		source = "manual"
	}

	out := make([]DeviceDrive, 0, count)
	for i := 0; i < count; i++ {
		slot := maxSlot + i + 1
		name := baseName
		if name == "" {
			name = fmt.Sprintf("bay-%d", slot)
		} else if count > 1 {
			name = fmt.Sprintf("%s-%d", baseName, i+1)
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO device_drives (device_id, slot_idx, name, drive_type, model, serial, interface, size_bytes, rpm, pool, source)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			deviceID, slot, name, driveType, model, serial, iface, sizeBytes, rpm, pool, source,
		)
		if err != nil {
			return nil, fmt.Errorf("insert device drive %d: %w", slot, err)
		}
		id, _ := res.LastInsertId()
		out = append(out, DeviceDrive{
			ID:        id,
			DeviceID:  deviceID,
			SlotIdx:   slot,
			Name:      name,
			DriveType: driveType,
			Model:     model,
			Serial:    serial,
			Interface: iface,
			SizeBytes: sizeBytes,
			RPM:       rpm,
			Pool:      pool,
			Source:    source,
		})
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateDeviceDrive adds a manual physical drive entry onto deviceID inside rackID.
func (s *Store) CreateDeviceDrive(ctx context.Context, rackID, deviceID int64, d DeviceDrive) (DeviceDrive, error) {
	created, err := s.CreateDeviceDrivesBatch(ctx, rackID, deviceID, d, 1)
	if err != nil {
		return DeviceDrive{}, err
	}
	return created[0], nil
}

// DeleteDeviceDrive removes a physical drive entry from deviceID inside rackID.
func (s *Store) DeleteDeviceDrive(ctx context.Context, rackID, deviceID, driveID int64) error {
	res, err := s.write.ExecContext(ctx,
		`DELETE FROM device_drives
		 WHERE id = ? AND device_id = ?
		   AND EXISTS (SELECT 1 FROM devices WHERE id = ? AND rack_id = ?)`,
		driveID, deviceID, deviceID, rackID,
	)
	if err != nil {
		return fmt.Errorf("delete device drive: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
