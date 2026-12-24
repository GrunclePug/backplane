package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ListRackDevices returns all devices mounted in rackID (top-level and hosted), sorted top-down.
func (s *Store) ListRackDevices(ctx context.Context, rackID int64) ([]Device, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT id, rack_id, parent_device_id, slot_order, template_id, name, manufacturer, model, category, u_position, u_height,
		        face, depth_mm, weight_kg, wattage_w, face_style, mgmt_ip, mgmt_url, mac, serial,
		        notes, integration_id, external_id, created_at, updated_at
		 FROM devices WHERE rack_id = ? ORDER BY u_position DESC, slot_order ASC, id`,
		rackID,
	)
	if err != nil {
		return nil, fmt.Errorf("list rack devices: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListAllDevices returns every mounted device across all racks.
func (s *Store) ListAllDevices(ctx context.Context) ([]Device, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT id, rack_id, parent_device_id, slot_order, template_id, name, manufacturer, model, category, u_position, u_height,
		        face, depth_mm, weight_kg, wattage_w, face_style, mgmt_ip, mgmt_url, mac, serial,
		        notes, integration_id, external_id, created_at, updated_at
		 FROM devices ORDER BY rack_id, u_position DESC, slot_order ASC, id`,
	)
	if err != nil {
		return nil, fmt.Errorf("list all devices: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetDevice returns a single device by ID.
func (s *Store) GetDevice(ctx context.Context, id int64) (Device, error) {
	row := s.read.QueryRowContext(ctx,
		`SELECT id, rack_id, parent_device_id, slot_order, template_id, name, manufacturer, model, category, u_position, u_height,
		        face, depth_mm, weight_kg, wattage_w, face_style, mgmt_ip, mgmt_url, mac, serial,
		        notes, integration_id, external_id, created_at, updated_at
		 FROM devices WHERE id = ?`,
		id,
	)
	d, err := scanDevice(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Device{}, ErrNotFound
	}
	return d, err
}

type scanner interface {
	Scan(dest ...any) error
}

func scanDevice(sc scanner) (Device, error) {
	var d Device
	var parentID, tmplID, intID sql.NullInt64
	err := sc.Scan(
		&d.ID, &d.RackID, &parentID, &d.SlotOrder, &tmplID, &d.Name, &d.Manufacturer, &d.Model, &d.Category,
		&d.UPosition, &d.UHeight, &d.Face, &d.DepthMM, &d.WeightKG, &d.WattageW,
		&d.FaceStyle, &d.MgmtIP, &d.MgmtURL, &d.MAC, &d.Serial, &d.Notes,
		&intID, &d.ExternalID, &d.CreatedAt, &d.UpdatedAt,
	)
	if err != nil {
		return Device{}, err
	}
	if parentID.Valid && parentID.Int64 > 0 {
		v := parentID.Int64
		d.ParentDeviceID = &v
	}
	if tmplID.Valid {
		v := tmplID.Int64
		d.TemplateID = &v
	}
	if intID.Valid {
		v := intID.Int64
		d.IntegrationID = &v
	}
	return d, nil
}

// CreateDevice mounts a device in a rack, enforcing U-slot bounds and collisions, and seeds its ports.
func (s *Store) CreateDevice(ctx context.Context, d Device, ports []TemplatePort) (Device, error) {
	d.Name = strings.TrimSpace(d.Name)
	d.ExternalID = strings.TrimSpace(d.ExternalID)
	if d.Name == "" {
		return Device{}, errors.New("device name is required")
	}
	if d.UHeight < 1 {
		d.UHeight = 1
	}
	if d.Face != "rear" && d.Face != "full" {
		d.Face = "front"
	}
	if d.FaceStyle == "" {
		d.FaceStyle = "server_dark"
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return Device{}, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Enforce live-binding isolation atomically inside the write transaction (prevents mount-vs-reactivation races).
	if d.IntegrationID != nil && strings.TrimSpace(d.ExternalID) != "" {
		var rackMode string
		if err := tx.QueryRowContext(ctx, `SELECT mode FROM racks WHERE id = ?`, d.RackID).Scan(&rackMode); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Device{}, ErrNotFound
			}
			return Device{}, fmt.Errorf("check rack mode: %w", err)
		}
		if NormalizeRackMode(rackMode) == "blueprint" {
			return Device{}, errors.New("cannot mount live integration hardware onto a blueprint rack")
		}
		var otherRack string
		err := tx.QueryRowContext(ctx,
			`SELECT r.name
			 FROM devices d2
			 JOIN racks r ON r.id = d2.rack_id
			 WHERE d2.integration_id = ? AND d2.external_id = ? AND r.mode != 'blueprint'
			 LIMIT 1`,
			*d.IntegrationID, d.ExternalID,
		).Scan(&otherRack)
		if err == nil {
			return Device{}, fmt.Errorf("device is already mounted in live rack %q", otherRack)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return Device{}, fmt.Errorf("check duplicate live binding: %w", err)
		}
	}

	if d.ParentDeviceID != nil && *d.ParentDeviceID > 0 {
		var pRackID int64
		var pParent sql.NullInt64
		var pCat, pFace string
		var pPos int
		if err := tx.QueryRowContext(ctx,
			`SELECT rack_id, parent_device_id, category, u_position, face FROM devices WHERE id = ?`,
			*d.ParentDeviceID,
		).Scan(&pRackID, &pParent, &pCat, &pPos, &pFace); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Device{}, ErrNotFound
			}
			return Device{}, fmt.Errorf("load parent container: %w", err)
		}
		if pRackID != d.RackID {
			return Device{}, errors.New("parent container belongs to a different rack")
		}
		if pParent.Valid && pParent.Int64 > 0 {
			return Device{}, errors.New("cannot nest a device inside another hosted device")
		}
		if pCat != "shelf" && pCat != "monitor" {
			return Device{}, errors.New("only rack shelves and rack monitors can host mounted devices")
		}
		if d.Category == "shelf" || d.Category == "monitor" {
			return Device{}, errors.New("cannot nest a shelf or monitor inside another container")
		}
		d.UPosition = pPos
		d.UHeight = 1
		d.Face = pFace
		if d.SlotOrder <= 0 {
			var maxOrd int
			_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(slot_order), 0) FROM devices WHERE parent_device_id = ?`, *d.ParentDeviceID).Scan(&maxOrd)
			d.SlotOrder = maxOrd + 1
		}
	} else {
		d.ParentDeviceID = nil
		if err := s.checkCollisionTx(ctx, tx, d.RackID, 0, d.UPosition, d.UHeight, d.Face); err != nil {
			return Device{}, err
		}
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO devices (
			rack_id, parent_device_id, slot_order, template_id, name, manufacturer, model, category, u_position, u_height,
			face, depth_mm, weight_kg, wattage_w, face_style, mgmt_ip, mgmt_url, mac, serial,
			notes, integration_id, external_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.RackID, d.ParentDeviceID, d.SlotOrder, d.TemplateID, d.Name, d.Manufacturer, d.Model, d.Category, d.UPosition, d.UHeight,
		d.Face, d.DepthMM, d.WeightKG, d.WattageW, d.FaceStyle, d.MgmtIP, d.MgmtURL, strings.ToLower(d.MAC),
		d.Serial, d.Notes, d.IntegrationID, d.ExternalID,
	)
	if err != nil {
		return Device{}, fmt.Errorf("insert device: %w", err)
	}
	devID, _ := res.LastInsertId()

	for _, p := range ports {
		pFace := normalizePortFace(p.Face)
		if p.Face == "" {
			switch {
			case d.Category == "patch_panel":
				pFace = "both"
			case d.Face == "rear":
				pFace = "rear"
			default:
				pFace = "front"
			}
		}
		speed := max(0, p.SpeedMbps)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO device_ports (device_id, port_idx, name, kind, face, speed_mbps, poe_capable) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			devID, p.Idx, p.Name, p.Kind, pFace, speed, boolToInt(p.PoE),
		); err != nil {
			return Device{}, fmt.Errorf("insert device port %d: %w", p.Idx, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return Device{}, fmt.Errorf("commit device: %w", err)
	}
	return s.GetDevice(ctx, devID)
}

// MoveDevice moves a device to a new U position (and optional face).
// Full-depth devices retain face="full" unless explicitly changed via UpdateDevice.
func (s *Store) MoveDevice(ctx context.Context, deviceID int64, uPos int, face string) error {
	return s.MoveDeviceInRack(ctx, 0, deviceID, uPos, face)
}

// MoveDeviceInRack moves deviceID inside rackID (when rackID > 0, enforces ownership).
func (s *Store) MoveDeviceInRack(ctx context.Context, expectedRackID, deviceID int64, uPos int, face string) error {
	return s.SwapOrMoveDeviceInRack(ctx, expectedRackID, deviceID, uPos, 0, face)
}

// SwapOrMoveDeviceInRack moves deviceID to uPos, or—when swapTargetID > 0—performs a smart
// swap with swapTargetID that reflows neighboring devices down or up so multi-U swaps fit snugly
// without overlaps or gaps. Full-depth devices retain face="full" unless edited explicitly.
func (s *Store) SwapOrMoveDeviceInRack(ctx context.Context, expectedRackID, deviceID int64, uPos int, swapTargetID int64, face string) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var rackID int64
	var parentID sql.NullInt64
	var uHeight int
	var curFace string
	if err := tx.QueryRowContext(ctx, `SELECT rack_id, parent_device_id, u_height, face FROM devices WHERE id = ?`, deviceID).
		Scan(&rackID, &parentID, &uHeight, &curFace); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("load device: %w", err)
	}
	if expectedRackID > 0 && rackID != expectedRackID {
		return ErrNotFound
	}
	if parentID.Valid && parentID.Int64 > 0 {
		return errors.New("detach hosted device from its shelf or monitor before moving it to a U slot")
	}
	// Preserve "full" depth mounting when dragging in Front, Rear, or Split views.
	if curFace == "full" || face == "" {
		face = curFace
	} else if face != "front" && face != "rear" && face != "full" {
		face = curFace
	}

	// Normal move to an explicit U position (no swap target).
	if swapTargetID <= 0 || swapTargetID == deviceID {
		if err := s.checkCollisionTx(ctx, tx, rackID, deviceID, uPos, uHeight, face); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE devices SET u_position = ?, face = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			uPos, face, deviceID,
		); err != nil {
			return fmt.Errorf("move device: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE devices SET u_position = ?, face = ?, updated_at = CURRENT_TIMESTAMP WHERE parent_device_id = ?`,
			uPos, face, deviceID,
		); err != nil {
			return fmt.Errorf("sync hosted children after move: %w", err)
		}
		return tx.Commit()
	}

	var rackUHeight int
	if err := tx.QueryRowContext(ctx, `SELECT u_height FROM racks WHERE id = ?`, rackID).Scan(&rackUHeight); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("load rack %d: %w", rackID, err)
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT id, u_position, u_height, face FROM devices WHERE rack_id = ? AND parent_device_id IS NULL`,
		rackID,
	)
	if err != nil {
		return fmt.Errorf("list rack devices: %w", err)
	}
	var all []rackSlotItem
	for rows.Next() {
		var item rackSlotItem
		if err := rows.Scan(&item.ID, &item.UPosition, &item.UHeight, &item.Face); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan rack device: %w", err)
		}
		all = append(all, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	updated, err := planSmartRackSwap(rackUHeight, all, deviceID, swapTargetID, face)
	if err != nil {
		return err
	}

	origByID := make(map[int64]rackSlotItem, len(all))
	for _, d := range all {
		origByID[d.ID] = d
	}
	for _, d := range updated {
		orig := origByID[d.ID]
		if d.UPosition == orig.UPosition && d.Face == orig.Face {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE devices SET u_position = ?, face = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			d.UPosition, d.Face, d.ID,
		); err != nil {
			return fmt.Errorf("update swapped device %d: %w", d.ID, err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE devices SET u_position = ?, face = ?, updated_at = CURRENT_TIMESTAMP WHERE parent_device_id = ?`,
			d.UPosition, d.Face, d.ID,
		); err != nil {
			return fmt.Errorf("sync hosted children for %d: %w", d.ID, err)
		}
	}
	return tx.Commit()
}

// UpdateDevice updates a device's editable attributes. When resizing height in-place
// (u_height changed without explicitly changing u_position), neighboring units below
// automatically shift down (growing) or up (shrinking) to keep the rack snug.
func (s *Store) UpdateDevice(ctx context.Context, d Device) error {
	d.ExternalID = strings.TrimSpace(d.ExternalID)
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if d.Face != "rear" && d.Face != "full" {
		d.Face = "front"
	}

	var origPos, origHeight int
	var origFace, origExtID, rackMode string
	var origParent, origIntID sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT d.u_position, d.u_height, d.face, d.parent_device_id, d.integration_id, d.external_id, r.mode
		 FROM devices d
		 JOIN racks r ON r.id = d.rack_id
		 WHERE d.id = ? AND d.rack_id = ?`,
		d.ID, d.RackID,
	).Scan(&origPos, &origHeight, &origFace, &origParent, &origIntID, &origExtID, &rackMode); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("load device %d: %w", d.ID, err)
	}

	// Enforce live-binding isolation atomically when a device's integration binding changes.
	newInt := int64(0)
	if d.IntegrationID != nil {
		newInt = *d.IntegrationID
	}
	oldInt := int64(0)
	if origIntID.Valid {
		oldInt = origIntID.Int64
	}
	bindingChanged := newInt != oldInt || strings.TrimSpace(d.ExternalID) != strings.TrimSpace(origExtID)
	if bindingChanged && d.IntegrationID != nil && strings.TrimSpace(d.ExternalID) != "" {
		if NormalizeRackMode(rackMode) == "blueprint" {
			return errors.New("cannot bind live integration hardware on a blueprint rack")
		}
		var otherRack string
		err := tx.QueryRowContext(ctx,
			`SELECT r.name
			 FROM devices d2
			 JOIN racks r ON r.id = d2.rack_id
			 WHERE d2.integration_id = ? AND d2.external_id = ? AND d2.id != ? AND r.mode != 'blueprint'
			 LIMIT 1`,
			*d.IntegrationID, d.ExternalID, d.ID,
		).Scan(&otherRack)
		if err == nil {
			return fmt.Errorf("device is already bound in live rack %q", otherRack)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check duplicate live binding: %w", err)
		}
	}

	isHosted := origParent.Valid && origParent.Int64 > 0
	if isHosted {
		// Hosted child devices inherit their U slot & rail from their parent shelf/monitor.
		d.UPosition = origPos
		d.UHeight = 1
		d.Face = origFace
	} else if d.UHeight != origHeight && d.UPosition == origPos && (d.Face == origFace || facesOverlap(d.Face, origFace)) {
		// Smart top-anchored reflow when resizing height in-place.
		var rackUHeight int
		if err := tx.QueryRowContext(ctx, `SELECT u_height FROM racks WHERE id = ?`, d.RackID).Scan(&rackUHeight); err != nil {
			return fmt.Errorf("load rack %d: %w", d.RackID, err)
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, u_position, u_height, face FROM devices WHERE rack_id = ? AND parent_device_id IS NULL`, d.RackID)
		if err != nil {
			return fmt.Errorf("list rack devices: %w", err)
		}
		var all []rackSlotItem
		for rows.Next() {
			var item rackSlotItem
			if err := rows.Scan(&item.ID, &item.UPosition, &item.UHeight, &item.Face); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan rack device: %w", err)
			}
			all = append(all, item)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		updated, err := planSmartRackResize(rackUHeight, all, d.ID, d.UHeight, d.Face)
		if err != nil {
			return err
		}

		origByID := make(map[int64]rackSlotItem, len(all))
		for _, item := range all {
			origByID[item.ID] = item
		}
		for _, item := range updated {
			if item.ID == d.ID {
				d.UPosition = item.UPosition
				continue
			}
			orig := origByID[item.ID]
			if item.UPosition == orig.UPosition && item.Face == orig.Face {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE devices SET u_position = ?, face = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
				item.UPosition, item.Face, item.ID,
			); err != nil {
				return fmt.Errorf("reflow neighbor device %d: %w", item.ID, err)
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE devices SET u_position = ?, face = ?, updated_at = CURRENT_TIMESTAMP WHERE parent_device_id = ?`,
				item.UPosition, item.Face, item.ID,
			); err != nil {
				return fmt.Errorf("sync neighbor hosted children %d: %w", item.ID, err)
			}
		}
	} else {
		if err := s.checkCollisionTx(ctx, tx, d.RackID, d.ID, d.UPosition, d.UHeight, d.Face); err != nil {
			return err
		}
	}

	_, err = tx.ExecContext(ctx,
		`UPDATE devices
		 SET name = ?, manufacturer = ?, model = ?, category = ?, u_position = ?, u_height = ?,
		     face = ?, depth_mm = ?, weight_kg = ?, wattage_w = ?, face_style = ?,
		     mgmt_ip = ?, mgmt_url = ?, mac = ?, serial = ?, notes = ?,
		     integration_id = ?, external_id = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND rack_id = ?`,
		strings.TrimSpace(d.Name), d.Manufacturer, d.Model, d.Category, d.UPosition, d.UHeight,
		d.Face, d.DepthMM, d.WeightKG, d.WattageW, d.FaceStyle,
		d.MgmtIP, d.MgmtURL, strings.ToLower(d.MAC), d.Serial, d.Notes,
		d.IntegrationID, d.ExternalID, d.ID, d.RackID,
	)
	if err != nil {
		return fmt.Errorf("update device %d: %w", d.ID, err)
	}
	if !isHosted {
		if _, err := tx.ExecContext(ctx,
			`UPDATE devices SET u_position = ?, face = ?, updated_at = CURRENT_TIMESTAMP WHERE parent_device_id = ?`,
			d.UPosition, d.Face, d.ID,
		); err != nil {
			return fmt.Errorf("sync hosted children for %d: %w", d.ID, err)
		}
	}
	return tx.Commit()
}

// AttachDeviceToParent moves an existing top-level rack device onto a rack shelf or rack monitor.
func (s *Store) AttachDeviceToParent(ctx context.Context, rackID, deviceID, parentID int64) error {
	if deviceID == parentID {
		return errors.New("cannot attach a device to itself")
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var devRackID int64
	var devCat string
	if err := tx.QueryRowContext(ctx, `SELECT rack_id, category FROM devices WHERE id = ?`, deviceID).Scan(&devRackID, &devCat); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if devRackID != rackID {
		return ErrNotFound
	}
	if devCat == "shelf" || devCat == "monitor" {
		return errors.New("cannot nest a shelf or monitor inside another container")
	}
	var childCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices WHERE parent_device_id = ?`, deviceID).Scan(&childCount); err != nil {
		return err
	}
	if childCount > 0 {
		return errors.New("cannot attach a shelf or monitor that already holds devices")
	}

	var pRackID int64
	var pParent sql.NullInt64
	var pCat, pFace string
	var pPos int
	if err := tx.QueryRowContext(ctx,
		`SELECT rack_id, parent_device_id, category, u_position, face FROM devices WHERE id = ?`,
		parentID,
	).Scan(&pRackID, &pParent, &pCat, &pPos, &pFace); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if pRackID != rackID {
		return ErrNotFound
	}
	if pParent.Valid && pParent.Int64 > 0 {
		return errors.New("cannot attach inside another hosted device")
	}
	if pCat != "shelf" && pCat != "monitor" {
		return errors.New("only rack shelves and rack monitors can host mounted devices")
	}

	var maxOrd int
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(slot_order), 0) FROM devices WHERE parent_device_id = ?`, parentID).Scan(&maxOrd)

	if _, err := tx.ExecContext(ctx,
		`UPDATE devices
		 SET parent_device_id = ?, slot_order = ?, u_position = ?, u_height = 1, face = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND rack_id = ?`,
		parentID, maxOrd+1, pPos, pFace, deviceID, rackID,
	); err != nil {
		return fmt.Errorf("attach device %d to %d: %w", deviceID, parentID, err)
	}
	return tx.Commit()
}

// DetachDeviceFromParent moves a hosted child device off its shelf/monitor into the first free rack U slot.
func (s *Store) DetachDeviceFromParent(ctx context.Context, rackID, deviceID int64) error {
	dev, err := s.GetDevice(ctx, deviceID)
	if err != nil {
		return err
	}
	if dev.RackID != rackID {
		return ErrNotFound
	}
	if !dev.IsHosted() {
		return nil
	}
	face := dev.Face
	if face != "rear" && face != "full" {
		face = "front"
	}
	uPos, err := s.FindFreeSlot(ctx, rackID, 1, face)
	if err != nil {
		return err
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.checkCollisionTx(ctx, tx, rackID, deviceID, uPos, 1, face); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE devices
		 SET parent_device_id = NULL, slot_order = 0, u_position = ?, u_height = 1, face = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND rack_id = ?`,
		uPos, face, deviceID, rackID,
	); err != nil {
		return fmt.Errorf("detach device %d: %w", deviceID, err)
	}
	return tx.Commit()
}

// DeleteDevice removes a device from its rack.
func (s *Store) DeleteDevice(ctx context.Context, id int64) error {
	_, err := s.write.ExecContext(ctx, `DELETE FROM devices WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete device %d: %w", id, err)
	}
	return nil
}

// DeleteDeviceInRack removes deviceID only when it belongs to rackID.
func (s *Store) DeleteDeviceInRack(ctx context.Context, rackID, deviceID int64) error {
	res, err := s.write.ExecContext(ctx, `DELETE FROM devices WHERE id = ? AND rack_id = ?`, deviceID, rackID)
	if err != nil {
		return fmt.Errorf("delete device %d: %w", deviceID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListBoundDevicesByIntegration returns all mounted devices bound to integrationID in live racks.
// Devices inside blueprint racks are excluded so background reconciliation never mutates static plans.
func (s *Store) ListBoundDevicesByIntegration(ctx context.Context, integrationID int64) ([]Device, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT d.id, d.rack_id, d.parent_device_id, d.slot_order, d.template_id, d.name, d.manufacturer, d.model, d.category,
		        d.u_position, d.u_height, d.face, d.depth_mm, d.weight_kg, d.wattage_w, d.face_style,
		        d.mgmt_ip, d.mgmt_url, d.mac, d.serial, d.notes, d.integration_id, d.external_id, d.created_at, d.updated_at
		 FROM devices d
		 JOIN racks r ON r.id = d.rack_id
		 WHERE d.integration_id = ? AND d.external_id != '' AND r.mode != 'blueprint'
		 ORDER BY d.id`,
		integrationID,
	)
	if err != nil {
		return nil, fmt.Errorf("list bound devices for integration %d: %w", integrationID, err)
	}
	defer func() { _ = rows.Close() }()

	var out []Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
