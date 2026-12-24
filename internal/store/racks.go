package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ListSites returns all configured sites ordered by ID.
func (s *Store) ListSites(ctx context.Context) ([]Site, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id, name, slug, description, created_at FROM sites ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Site
	for rows.Next() {
		var st Site
		if err := rows.Scan(&st.ID, &st.Name, &st.Slug, &st.Description, &st.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan site: %w", err)
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// CreateSite inserts a new site.
func (s *Store) CreateSite(ctx context.Context, name, slug, description string) (Site, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Site{}, errors.New("site name is required")
	}
	if slug == "" {
		slug = Slugify(name)
	}
	res, err := s.write.ExecContext(ctx, `INSERT INTO sites (name, slug, description) VALUES (?, ?, ?)`, name, slug, description)
	if err != nil {
		return Site{}, fmt.Errorf("create site: %w", err)
	}
	id, _ := res.LastInsertId()
	return Site{ID: id, Name: name, Slug: slug, Description: description}, nil
}

// ListRacks returns all racks with their site name.
func (s *Store) ListRacks(ctx context.Context) ([]Rack, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT r.id, r.site_id, s.name, r.name, r.location, r.u_height, r.width_mm, r.depth_mm,
		        r.power_budget_w, r.weight_limit_kg, r.numbering, r.mode, r.notes, r.created_at, r.updated_at
		 FROM racks r
		 JOIN sites s ON s.id = r.site_id
		 ORDER BY CASE WHEN r.mode = 'live' THEN 0 ELSE 1 END, s.name, r.name`,
	)
	if err != nil {
		return nil, fmt.Errorf("list racks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Rack
	for rows.Next() {
		var r Rack
		if err := rows.Scan(
			&r.ID, &r.SiteID, &r.SiteName, &r.Name, &r.Location, &r.UHeight,
			&r.WidthMM, &r.DepthMM, &r.PowerBudgetW, &r.WeightLimitKG, &r.Numbering,
			&r.Mode, &r.Notes, &r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan rack: %w", err)
		}
		r.Mode = NormalizeRackMode(r.Mode)
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRack returns a single rack by ID.
func (s *Store) GetRack(ctx context.Context, id int64) (Rack, error) {
	var r Rack
	err := s.read.QueryRowContext(ctx,
		`SELECT r.id, r.site_id, s.name, r.name, r.location, r.u_height, r.width_mm, r.depth_mm,
		        r.power_budget_w, r.weight_limit_kg, r.numbering, r.mode, r.notes, r.created_at, r.updated_at
		 FROM racks r
		 JOIN sites s ON s.id = r.site_id
		 WHERE r.id = ?`,
		id,
	).Scan(
		&r.ID, &r.SiteID, &r.SiteName, &r.Name, &r.Location, &r.UHeight,
		&r.WidthMM, &r.DepthMM, &r.PowerBudgetW, &r.WeightLimitKG, &r.Numbering,
		&r.Mode, &r.Notes, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Rack{}, ErrNotFound
	}
	if err != nil {
		return Rack{}, fmt.Errorf("get rack %d: %w", id, err)
	}
	r.Mode = NormalizeRackMode(r.Mode)
	return r, nil
}

// CreateRack inserts a new rack with sensible defaults.
func (s *Store) CreateRack(ctx context.Context, r Rack) (Rack, error) {
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" {
		return Rack{}, errors.New("rack name is required")
	}
	if r.UHeight < 1 || r.UHeight > 60 {
		return Rack{}, errors.New("rack height must be between 1U and 60U")
	}
	if r.WidthMM <= 0 {
		r.WidthMM = 600
	}
	if r.DepthMM <= 0 {
		r.DepthMM = 1000
	}
	if r.PowerBudgetW <= 0 {
		r.PowerBudgetW = 1800
	}
	if r.WeightLimitKG <= 0 {
		r.WeightLimitKG = 400
	}
	if r.Numbering != "top_down" {
		r.Numbering = "bottom_up"
	}
	r.Mode = NormalizeRackMode(r.Mode)
	res, err := s.write.ExecContext(ctx,
		`INSERT INTO racks (site_id, name, location, u_height, width_mm, depth_mm, power_budget_w, weight_limit_kg, numbering, mode, notes)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.SiteID, r.Name, r.Location, r.UHeight, r.WidthMM, r.DepthMM, r.PowerBudgetW, r.WeightLimitKG, r.Numbering, r.Mode, r.Notes,
	)
	if err != nil {
		return Rack{}, fmt.Errorf("insert rack: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetRack(ctx, id)
}

// UpdateRack updates rack metadata after verifying u_height does not orphan mounted devices.
func (s *Store) UpdateRack(ctx context.Context, r Rack) error {
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" {
		return errors.New("rack name is required")
	}
	if r.UHeight < 1 || r.UHeight > 60 {
		return errors.New("rack height must be between 1U and 60U")
	}
	if r.WidthMM <= 0 {
		r.WidthMM = 600
	}
	if r.DepthMM <= 0 {
		r.DepthMM = 1000
	}
	if r.PowerBudgetW <= 0 {
		r.PowerBudgetW = 1800
	}
	if r.WeightLimitKG <= 0 {
		r.WeightLimitKG = 400
	}
	if r.Numbering != "top_down" {
		r.Numbering = "bottom_up"
	}
	r.Mode = NormalizeRackMode(r.Mode)

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update rack tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curMode string
	if err := tx.QueryRowContext(ctx, `SELECT mode FROM racks WHERE id = ?`, r.ID).Scan(&curMode); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("read current rack mode: %w", err)
	}
	var maxTop sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(u_position + u_height - 1) FROM devices WHERE rack_id = ? AND parent_device_id IS NULL`, r.ID,
	).Scan(&maxTop); err != nil {
		return fmt.Errorf("check mounted bounds: %w", err)
	}
	if maxTop.Valid && int(maxTop.Int64) > r.UHeight {
		return fmt.Errorf("%w: mounted hardware occupies up to U%d; cannot shrink rack to %dU", ErrUCollision, maxTop.Int64, r.UHeight)
	}
	if NormalizeRackMode(curMode) == "blueprint" && r.Mode == "live" {
		if err := checkLiveBindingConflictsTx(ctx, tx, r.ID); err != nil {
			return err
		}
	}
	if r.Mode == "blueprint" && NormalizeRackMode(curMode) != "blueprint" {
		if err := clearBlueprintRackBindingsTx(ctx, tx, r.ID); err != nil {
			return err
		}
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE racks
		 SET name = ?, location = ?, u_height = ?, width_mm = ?, depth_mm = ?,
		     power_budget_w = ?, weight_limit_kg = ?, numbering = ?, mode = ?, notes = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		r.Name, r.Location, r.UHeight, r.WidthMM, r.DepthMM,
		r.PowerBudgetW, r.WeightLimitKG, r.Numbering, r.Mode, r.Notes, r.ID,
	)
	if err != nil {
		return fmt.Errorf("update rack %d: %w", r.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// checkLiveBindingConflictsTx ensures activating rackID as Live will not leave two live racks bound to the same external hardware.
func checkLiveBindingConflictsTx(ctx context.Context, tx *sql.Tx, rackID int64) error {
	var devName, otherRackName string
	err := tx.QueryRowContext(ctx,
		`SELECT d1.name, r2.name
		 FROM devices d1
		 JOIN devices d2 ON d2.integration_id = d1.integration_id
		                AND d2.external_id = d1.external_id
		                AND d2.rack_id != d1.rack_id
		 JOIN racks r2 ON r2.id = d2.rack_id
		 WHERE d1.rack_id = ?
		   AND d1.integration_id IS NOT NULL
		   AND d1.external_id != ''
		   AND r2.mode != 'blueprint'
		 LIMIT 1`,
		rackID,
	).Scan(&devName, &otherRackName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check live binding conflicts: %w", err)
	}
	return fmt.Errorf("cannot switch to Live: %s is already mounted in live rack %q — unbind or remove the duplicate first", devName, otherRackName)
}

// clearBlueprintRackBindingsTx clears paused IPAM conflicts and unlinks managed hosts when a rack enters Blueprint mode.
func clearBlueprintRackBindingsTx(ctx context.Context, tx *sql.Tx, rackID int64) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE ip_allocations SET conflict_mac = '', conflict_hostname = ''
		 WHERE status = 'static' AND device_id IN (SELECT id FROM devices WHERE rack_id = ?)`,
		rackID,
	); err != nil {
		return fmt.Errorf("clear paused blueprint ipam conflicts: %w", err)
	}
	// Unlink managed hosts from devices in a rack transitioning to Blueprint mode so
	// exported ConfigBundles remain self-consistent and Blueprint racks stay decoupled from live hosts.
	if _, err := tx.ExecContext(ctx,
		`UPDATE managed_hosts SET device_id = NULL
		 WHERE device_id IN (SELECT id FROM devices WHERE rack_id = ?)`,
		rackID,
	); err != nil {
		return fmt.Errorf("unlink blueprint rack managed hosts: %w", err)
	}
	return nil
}

// SetRackMode switches a rack between 'live' and 'blueprint' mode, refusing activation if dormant bindings clash with another live rack.
func (s *Store) SetRackMode(ctx context.Context, id int64, mode string) error {
	norm := NormalizeRackMode(mode)
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin set rack mode tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curMode string
	if err := tx.QueryRowContext(ctx, `SELECT mode FROM racks WHERE id = ?`, id).Scan(&curMode); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("read current rack mode: %w", err)
	}
	if NormalizeRackMode(curMode) == "blueprint" && norm == "live" {
		if err := checkLiveBindingConflictsTx(ctx, tx, id); err != nil {
			return err
		}
	}
	if norm == "blueprint" && NormalizeRackMode(curMode) != "blueprint" {
		if err := clearBlueprintRackBindingsTx(ctx, tx, id); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE racks SET mode = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		norm, id,
	)
	if err != nil {
		return fmt.Errorf("set rack mode %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// DuplicateRackAsBlueprint atomically clones srcRackID (including devices, hosted children, ports, drives, and cables)
// into a new blueprint rack with all live integration bindings stripped.
func (s *Store) DuplicateRackAsBlueprint(ctx context.Context, srcRackID int64, newName string) (Rack, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return Rack{}, fmt.Errorf("begin duplicate blueprint tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var src Rack
	if err := tx.QueryRowContext(ctx,
		`SELECT r.id, r.site_id, s.name, r.name, r.location, r.u_height, r.width_mm, r.depth_mm,
		        r.power_budget_w, r.weight_limit_kg, r.numbering, r.mode, r.notes, r.created_at, r.updated_at
		 FROM racks r
		 JOIN sites s ON s.id = r.site_id
		 WHERE r.id = ?`,
		srcRackID,
	).Scan(
		&src.ID, &src.SiteID, &src.SiteName, &src.Name, &src.Location, &src.UHeight,
		&src.WidthMM, &src.DepthMM, &src.PowerBudgetW, &src.WeightLimitKG, &src.Numbering,
		&src.Mode, &src.Notes, &src.CreatedAt, &src.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Rack{}, ErrNotFound
		}
		return Rack{}, fmt.Errorf("get source rack %d: %w", srcRackID, err)
	}
	newName = strings.TrimSpace(newName)
	if newName == "" {
		newName = src.Name + " Blueprint"
	}

	devRows, err := tx.QueryContext(ctx,
		`SELECT id, rack_id, parent_device_id, slot_order, template_id, name, manufacturer, model, category,
		        u_position, u_height, face, depth_mm, weight_kg, wattage_w, face_style,
		        mgmt_ip, mgmt_url, mac, serial, notes, integration_id, external_id, created_at, updated_at
		 FROM devices
		 WHERE rack_id = ?
		 ORDER BY u_position DESC, slot_order ASC, id ASC`,
		srcRackID,
	)
	if err != nil {
		return Rack{}, fmt.Errorf("read source rack devices: %w", err)
	}
	var devs []Device
	for devRows.Next() {
		d, scanErr := scanDevice(devRows)
		if scanErr != nil {
			_ = devRows.Close()
			return Rack{}, scanErr
		}
		devs = append(devs, d)
	}
	if err := devRows.Err(); err != nil {
		_ = devRows.Close()
		return Rack{}, err
	}
	_ = devRows.Close()

	portRows, err := tx.QueryContext(ctx,
		`SELECT p.id, p.device_id, p.port_idx, p.name, p.kind, p.face, p.speed_mbps, p.poe_capable, p.vlan_tag, p.notes
		 FROM device_ports p
		 JOIN devices d ON d.id = p.device_id
		 WHERE d.rack_id = ?
		 ORDER BY p.device_id, p.port_idx`,
		srcRackID,
	)
	if err != nil {
		return Rack{}, fmt.Errorf("read source rack ports: %w", err)
	}
	portsByDev := make(map[int64][]DevicePort)
	for portRows.Next() {
		var p DevicePort
		var poe int
		if err := portRows.Scan(&p.ID, &p.DeviceID, &p.PortIdx, &p.Name, &p.Kind, &p.Face, &p.SpeedMbps, &poe, &p.VLANTag, &p.Notes); err != nil {
			_ = portRows.Close()
			return Rack{}, err
		}
		p.Face = normalizePortFace(p.Face)
		p.PoECapable = poe != 0
		portsByDev[p.DeviceID] = append(portsByDev[p.DeviceID], p)
	}
	if err := portRows.Err(); err != nil {
		_ = portRows.Close()
		return Rack{}, err
	}
	_ = portRows.Close()

	driveRows, err := tx.QueryContext(ctx,
		`SELECT dr.id, dr.device_id, dr.slot_idx, dr.name, dr.drive_type, dr.model, dr.serial,
		        dr.interface, dr.size_bytes, dr.rpm, dr.pool, dr.source
		 FROM device_drives dr
		 JOIN devices d ON d.id = dr.device_id
		 WHERE d.rack_id = ?
		 ORDER BY dr.device_id, dr.slot_idx, dr.id`,
		srcRackID,
	)
	if err != nil {
		return Rack{}, fmt.Errorf("read source rack drives: %w", err)
	}
	drivesByDev := make(map[int64][]DeviceDrive)
	for driveRows.Next() {
		var dr DeviceDrive
		if err := driveRows.Scan(
			&dr.ID, &dr.DeviceID, &dr.SlotIdx, &dr.Name, &dr.DriveType,
			&dr.Model, &dr.Serial, &dr.Interface, &dr.SizeBytes, &dr.RPM, &dr.Pool, &dr.Source,
		); err != nil {
			_ = driveRows.Close()
			return Rack{}, err
		}
		dr.DriveType = NormalizeDriveType(dr.DriveType)
		drivesByDev[dr.DeviceID] = append(drivesByDev[dr.DeviceID], dr)
	}
	if err := driveRows.Err(); err != nil {
		_ = driveRows.Close()
		return Rack{}, err
	}
	_ = driveRows.Close()

	cableRows, err := tx.QueryContext(ctx,
		`SELECT id, port_a_id, port_a_side, port_b_id, port_b_side, cable_type, color, length_m, label, notes
		 FROM cables
		 WHERE rack_id = ?
		 ORDER BY id`,
		srcRackID,
	)
	if err != nil {
		return Rack{}, fmt.Errorf("read source rack cables: %w", err)
	}
	var cables []Cable
	for cableRows.Next() {
		var c Cable
		if err := cableRows.Scan(
			&c.ID, &c.PortAID, &c.PortASide, &c.PortBID, &c.PortBSide,
			&c.CableType, &c.Color, &c.LengthM, &c.Label, &c.Notes,
		); err != nil {
			_ = cableRows.Close()
			return Rack{}, err
		}
		cables = append(cables, c)
	}
	if err := cableRows.Err(); err != nil {
		_ = cableRows.Close()
		return Rack{}, err
	}
	_ = cableRows.Close()

	res, err := tx.ExecContext(ctx,
		`INSERT INTO racks (site_id, name, location, u_height, width_mm, depth_mm, power_budget_w, weight_limit_kg, numbering, mode, notes)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'blueprint', ?)`,
		src.SiteID, newName, src.Location, src.UHeight, src.WidthMM, src.DepthMM,
		src.PowerBudgetW, src.WeightLimitKG, src.Numbering, src.Notes,
	)
	if err != nil {
		return Rack{}, fmt.Errorf("insert blueprint rack: %w", err)
	}
	newRackID, _ := res.LastInsertId()

	devIDMap := make(map[int64]int64, len(devs))
	portIDMap := make(map[int64]int64)

	insertDev := func(d Device, parentID sql.NullInt64) error {
		var tmplID sql.NullInt64
		if d.TemplateID != nil {
			tmplID = sql.NullInt64{Int64: *d.TemplateID, Valid: true}
		}
		dRes, err := tx.ExecContext(ctx,
			`INSERT INTO devices (
				rack_id, parent_device_id, slot_order, template_id, name, manufacturer, model, category,
				u_position, u_height, face, depth_mm, weight_kg, wattage_w, face_style,
				mgmt_ip, mgmt_url, mac, serial, notes, integration_id, external_id
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, '')`,
			newRackID, parentID, d.SlotOrder, tmplID, d.Name, d.Manufacturer, d.Model, d.Category,
			d.UPosition, d.UHeight, d.Face, d.DepthMM, d.WeightKG, d.WattageW, d.FaceStyle,
			d.MgmtIP, d.MgmtURL, d.MAC, d.Serial, d.Notes,
		)
		if err != nil {
			return fmt.Errorf("clone device %q: %w", d.Name, err)
		}
		newDevID, _ := dRes.LastInsertId()
		devIDMap[d.ID] = newDevID

		for _, p := range portsByDev[d.ID] {
			pRes, err := tx.ExecContext(ctx,
				`INSERT INTO device_ports (device_id, port_idx, name, kind, face, speed_mbps, poe_capable, vlan_tag, notes)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				newDevID, p.PortIdx, p.Name, p.Kind, normalizePortFace(p.Face), p.SpeedMbps, boolToInt(p.PoECapable), p.VLANTag, p.Notes,
			)
			if err != nil {
				return fmt.Errorf("clone port %q on %q: %w", p.Name, d.Name, err)
			}
			newPortID, _ := pRes.LastInsertId()
			portIDMap[p.ID] = newPortID
		}
		for _, dr := range drivesByDev[d.ID] {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO device_drives (device_id, slot_idx, name, drive_type, model, serial, interface, size_bytes, rpm, pool, source)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'manual')`,
				newDevID, dr.SlotIdx, dr.Name, NormalizeDriveType(dr.DriveType), dr.Model, dr.Serial, dr.Interface, dr.SizeBytes, dr.RPM, dr.Pool,
			); err != nil {
				return fmt.Errorf("clone drive %q on %q: %w", dr.Name, d.Name, err)
			}
		}
		return nil
	}

	// Pass 1: top-level rack units.
	for _, d := range devs {
		if d.IsHosted() {
			continue
		}
		if err := insertDev(d, sql.NullInt64{}); err != nil {
			return Rack{}, err
		}
	}
	// Pass 2: hosted shelf/monitor children.
	for _, d := range devs {
		if !d.IsHosted() {
			continue
		}
		var parentID sql.NullInt64
		if mapped, ok := devIDMap[*d.ParentDeviceID]; ok {
			parentID = sql.NullInt64{Int64: mapped, Valid: true}
		}
		if err := insertDev(d, parentID); err != nil {
			return Rack{}, err
		}
	}

	for _, c := range cables {
		newA, okA := portIDMap[c.PortAID]
		newB, okB := portIDMap[c.PortBID]
		if !okA || !okB {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO cables (rack_id, port_a_id, port_a_side, port_b_id, port_b_side, cable_type, color, length_m, label, notes)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			newRackID, newA, c.PortASide, newB, c.PortBSide, c.CableType, c.Color, c.LengthM, c.Label, c.Notes,
		); err != nil {
			return Rack{}, fmt.Errorf("clone cable %d: %w", c.ID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return Rack{}, fmt.Errorf("commit duplicate blueprint: %w", err)
	}
	return s.GetRack(ctx, newRackID)
}

// DeleteRack deletes a rack and its mounted devices/cables via cascade.
func (s *Store) DeleteRack(ctx context.Context, id int64) error {
	_, err := s.write.ExecContext(ctx, `DELETE FROM racks WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete rack %d: %w", id, err)
	}
	return nil
}

// SummarizeRack computes capacity, chassis power, live PoE, weight, and live status counts.
func SummarizeRack(rack Rack, devices []Device, cables []Cable, liveByDev map[int64]LiveDevice) RackSummary {
	usedSet := make(map[int]bool)
	var sum RackSummary
	var pduWatts, upsWatts float64
	sum.DeviceCount = len(devices)
	sum.CableCount = len(cables)

	for _, d := range devices {
		if !d.IsHosted() {
			for u := d.UPosition; u < d.UPosition+d.UHeight; u++ {
				usedSet[u] = true
			}
		}
		if !rack.IsBlueprint() && d.IntegrationID != nil && d.ExternalID != "" {
			sum.BoundCount++
		}
		sum.RatedWatts += d.WattageW
		sum.TotalWeight += d.WeightKG
		if !rack.IsBlueprint() {
			if ld, ok := liveByDev[d.ID]; ok {
				if ld.PoEWattsKnown {
					sum.PoEWattsKnown = true
					sum.LivePoEWatts += ld.PoETotalW
				}
				if ld.LoadKnown && ld.State != "offline" {
					sum.LoadKnown = true
					if d.Category == "ups" || ld.Kind == "snmp_ups" {
						upsWatts += ld.LoadW
					} else {
						pduWatts += ld.LoadW
					}
				}
				if ld.Stale {
					sum.StaleCount++
				}
				switch ld.State {
				case "online":
					sum.OnlineCount++
				case "offline", "degraded":
					sum.OfflineCount++
				}
			}
		}
	}
	// A UPS usually feeds the PDUs of its rack and has measured their load already, so the two don't add up.
	sum.LoadWatts = max(pduWatts, upsWatts)
	sum.UsedU = len(usedSet)
	sum.FreeU = max(0, rack.UHeight-sum.UsedU)
	curRun := 0
	for u := 1; u <= rack.UHeight; u++ {
		if !usedSet[u] {
			curRun++
			if curRun > sum.LargestFreeRunU {
				sum.LargestFreeRunU = curRun
			}
		} else {
			curRun = 0
		}
	}
	return sum
}

// Slugify converts a display name to a lowercase URL-safe slug.
func Slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "default"
	}
	return out
}
