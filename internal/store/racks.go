package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ListSites returns all configured sites ordered by ID.
func (s *Store) ListSites(ctx context.Context) ([]Site, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, slug, description, created_at FROM sites ORDER BY id`)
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
	res, err := s.db.ExecContext(ctx, `INSERT INTO sites (name, slug, description) VALUES (?, ?, ?)`, name, slug, description)
	if err != nil {
		return Site{}, fmt.Errorf("create site: %w", err)
	}
	id, _ := res.LastInsertId()
	return Site{ID: id, Name: name, Slug: slug, Description: description}, nil
}

// ListRacks returns all racks with their site name.
func (s *Store) ListRacks(ctx context.Context) ([]Rack, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT r.id, r.site_id, s.name, r.name, r.location, r.u_height, r.width_mm, r.depth_mm,
		        r.power_budget_w, r.weight_limit_kg, r.numbering, r.notes, r.created_at, r.updated_at
		 FROM racks r
		 JOIN sites s ON s.id = r.site_id
		 ORDER BY s.name, r.name`,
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
			&r.Notes, &r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan rack: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRack returns a single rack by ID.
func (s *Store) GetRack(ctx context.Context, id int64) (Rack, error) {
	var r Rack
	err := s.db.QueryRowContext(ctx,
		`SELECT r.id, r.site_id, s.name, r.name, r.location, r.u_height, r.width_mm, r.depth_mm,
		        r.power_budget_w, r.weight_limit_kg, r.numbering, r.notes, r.created_at, r.updated_at
		 FROM racks r
		 JOIN sites s ON s.id = r.site_id
		 WHERE r.id = ?`,
		id,
	).Scan(
		&r.ID, &r.SiteID, &r.SiteName, &r.Name, &r.Location, &r.UHeight,
		&r.WidthMM, &r.DepthMM, &r.PowerBudgetW, &r.WeightLimitKG, &r.Numbering,
		&r.Notes, &r.CreatedAt, &r.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Rack{}, ErrNotFound
	}
	if err != nil {
		return Rack{}, fmt.Errorf("get rack %d: %w", id, err)
	}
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
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO racks (site_id, name, location, u_height, width_mm, depth_mm, power_budget_w, weight_limit_kg, numbering, notes)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.SiteID, r.Name, r.Location, r.UHeight, r.WidthMM, r.DepthMM, r.PowerBudgetW, r.WeightLimitKG, r.Numbering, r.Notes,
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

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update rack tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var maxTop sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(u_position + u_height - 1) FROM devices WHERE rack_id = ? AND parent_device_id IS NULL`, r.ID,
	).Scan(&maxTop); err != nil {
		return fmt.Errorf("check mounted bounds: %w", err)
	}
	if maxTop.Valid && int(maxTop.Int64) > r.UHeight {
		return fmt.Errorf("%w: mounted hardware occupies up to U%d; cannot shrink rack to %dU", ErrUCollision, maxTop.Int64, r.UHeight)
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE racks
		 SET name = ?, location = ?, u_height = ?, width_mm = ?, depth_mm = ?,
		     power_budget_w = ?, weight_limit_kg = ?, numbering = ?, notes = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		r.Name, r.Location, r.UHeight, r.WidthMM, r.DepthMM,
		r.PowerBudgetW, r.WeightLimitKG, r.Numbering, r.Notes, r.ID,
	)
	if err != nil {
		return fmt.Errorf("update rack %d: %w", r.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// DeleteRack deletes a rack and its mounted devices/cables via cascade.
func (s *Store) DeleteRack(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM racks WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete rack %d: %w", id, err)
	}
	return nil
}

// ListDeviceTemplates returns all hardware templates ordered by category and model.
func (s *Store) ListDeviceTemplates(ctx context.Context) ([]DeviceTemplate, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, manufacturer, model, category, u_height, depth_mm, weight_kg, wattage_w, face_style, ports_json, is_builtin, created_at
		 FROM device_templates ORDER BY category, manufacturer, model`,
	)
	if err != nil {
		return nil, fmt.Errorf("list templates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []DeviceTemplate
	for rows.Next() {
		var t DeviceTemplate
		var portsJSON string
		var builtin int
		if err := rows.Scan(
			&t.ID, &t.Manufacturer, &t.Model, &t.Category, &t.UHeight, &t.DepthMM,
			&t.WeightKG, &t.WattageW, &t.FaceStyle, &portsJSON, &builtin, &t.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan template: %w", err)
		}
		t.IsBuiltin = builtin != 0
		_ = json.Unmarshal([]byte(portsJSON), &t.Ports)
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetDeviceTemplate fetches one hardware template by ID.
func (s *Store) GetDeviceTemplate(ctx context.Context, id int64) (DeviceTemplate, error) {
	var t DeviceTemplate
	var portsJSON string
	var builtin int
	err := s.db.QueryRowContext(ctx,
		`SELECT id, manufacturer, model, category, u_height, depth_mm, weight_kg, wattage_w, face_style, ports_json, is_builtin, created_at
		 FROM device_templates WHERE id = ?`,
		id,
	).Scan(
		&t.ID, &t.Manufacturer, &t.Model, &t.Category, &t.UHeight, &t.DepthMM,
		&t.WeightKG, &t.WattageW, &t.FaceStyle, &portsJSON, &builtin, &t.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return DeviceTemplate{}, ErrNotFound
	}
	if err != nil {
		return DeviceTemplate{}, fmt.Errorf("get template %d: %w", id, err)
	}
	t.IsBuiltin = builtin != 0
	_ = json.Unmarshal([]byte(portsJSON), &t.Ports)
	return t, nil
}

// CreateDeviceTemplate inserts a custom hardware template.
func (s *Store) CreateDeviceTemplate(ctx context.Context, t DeviceTemplate) (DeviceTemplate, error) {
	if strings.TrimSpace(t.Model) == "" {
		return DeviceTemplate{}, errors.New("template model is required")
	}
	if strings.TrimSpace(t.Manufacturer) == "" {
		t.Manufacturer = "Custom"
	}
	if t.UHeight < 1 || t.UHeight > 24 {
		t.UHeight = 1
	}
	if t.FaceStyle == "" {
		t.FaceStyle = "server_dark"
	}
	if t.Category == "" {
		t.Category = "other"
	}
	b, err := json.Marshal(t.Ports)
	if err != nil {
		return DeviceTemplate{}, fmt.Errorf("marshal template ports: %w", err)
	}
	builtin := boolToInt(t.IsBuiltin)
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO device_templates (manufacturer, model, category, u_height, depth_mm, weight_kg, wattage_w, face_style, ports_json, is_builtin)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		strings.TrimSpace(t.Manufacturer), strings.TrimSpace(t.Model), t.Category,
		t.UHeight, t.DepthMM, t.WeightKG, t.WattageW, t.FaceStyle, string(b), builtin,
	)
	if err != nil {
		return DeviceTemplate{}, fmt.Errorf("insert template: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetDeviceTemplate(ctx, id)
}

// UpdateDeviceTemplate updates a hardware template's attributes and port layout.
func (s *Store) UpdateDeviceTemplate(ctx context.Context, t DeviceTemplate) error {
	if strings.TrimSpace(t.Model) == "" {
		return errors.New("template model is required")
	}
	if t.UHeight < 1 || t.UHeight > 24 {
		return errors.New("template U height must be between 1 and 24")
	}
	b, err := json.Marshal(t.Ports)
	if err != nil {
		return fmt.Errorf("marshal template ports: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE device_templates
		 SET manufacturer = ?, model = ?, category = ?, u_height = ?, depth_mm = ?,
		     weight_kg = ?, wattage_w = ?, face_style = ?, ports_json = ?
		 WHERE id = ?`,
		strings.TrimSpace(t.Manufacturer), strings.TrimSpace(t.Model), t.Category,
		t.UHeight, t.DepthMM, t.WeightKG, t.WattageW, t.FaceStyle, string(b), t.ID,
	)
	if err != nil {
		return fmt.Errorf("update template %d: %w", t.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteDeviceTemplate deletes a custom (non-builtin) device template.
func (s *Store) DeleteDeviceTemplate(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM device_templates WHERE id = ? AND is_builtin = 0`, id)
	if err != nil {
		return fmt.Errorf("delete template %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("template not found or built-in templates cannot be deleted")
	}
	return nil
}

// ListRackDevices returns all devices mounted in rackID (top-level and hosted), sorted top-down.
func (s *Store) ListRackDevices(ctx context.Context, rackID int64) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx,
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
	rows, err := s.db.QueryContext(ctx,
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
	row := s.db.QueryRowContext(ctx,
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

// CreateDevice mounts a device in a rack, enforcing U-slot bounds and collisions, and seeds its ports.
func (s *Store) CreateDevice(ctx context.Context, d Device, ports []TemplatePort) (Device, error) {
	d.Name = strings.TrimSpace(d.Name)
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

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Device{}, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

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

type rackSlotItem struct {
	ID        int64
	UPosition int
	UHeight   int
	Face      string
}

func (r rackSlotItem) top() int { return r.UPosition + r.UHeight - 1 }

// SwapOrMoveDeviceInRack moves deviceID to uPos, or—when swapTargetID > 0—performs a smart
// swap with swapTargetID that reflows neighboring devices down or up so multi-U swaps fit snugly
// without overlaps or gaps. Full-depth devices retain face="full" unless edited explicitly.
func (s *Store) SwapOrMoveDeviceInRack(ctx context.Context, expectedRackID, deviceID int64, uPos int, swapTargetID int64, face string) error {
	tx, err := s.db.BeginTx(ctx, nil)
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

// UpdateDevice updates a device's editable attributes. When resizing height in-place
// (u_height changed without explicitly changing u_position), neighboring units below
// automatically shift down (growing) or up (shrinking) to keep the rack snug.
func (s *Store) UpdateDevice(ctx context.Context, d Device) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if d.Face != "rear" && d.Face != "full" {
		d.Face = "front"
	}

	var origPos, origHeight int
	var origFace string
	var origParent sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT u_position, u_height, face, parent_device_id FROM devices WHERE id = ? AND rack_id = ?`, d.ID, d.RackID).
		Scan(&origPos, &origHeight, &origFace, &origParent); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("load device %d: %w", d.ID, err)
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
	tx, err := s.db.BeginTx(ctx, nil)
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

	tx, err := s.db.BeginTx(ctx, nil)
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
	_, err := s.db.ExecContext(ctx, `DELETE FROM devices WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete device %d: %w", id, err)
	}
	return nil
}

// DeleteDeviceInRack removes deviceID only when it belongs to rackID.
func (s *Store) DeleteDeviceInRack(ctx context.Context, rackID, deviceID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM devices WHERE id = ? AND rack_id = ?`, deviceID, rackID)
	if err != nil {
		return fmt.Errorf("delete device %d: %w", deviceID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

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

// ListDevicePorts returns all ports for a device ordered by port_idx.
func (s *Store) ListDevicePorts(ctx context.Context, deviceID int64) ([]DevicePort, error) {
	rows, err := s.db.QueryContext(ctx,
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
	rows, err := s.db.QueryContext(ctx,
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
	tx, err := s.db.BeginTx(ctx, nil)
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
	if _, err := tx.ExecContext(ctx, `UPDATE device_ports SET name = ?, kind = ?, speed_mbps = ? WHERE id = ?`, newName, newKind, newSpeed, portID); err != nil {
		return fmt.Errorf("update port %d: %w", portID, err)
	}
	return tx.Commit()
}

// UpdateDevicePortFace moves a single port to "front", "rear", or "both" (passthrough).
func (s *Store) UpdateDevicePortFace(ctx context.Context, rackID, deviceID, portID int64, face string) error {
	targetFace := normalizePortFace(face)
	tx, err := s.db.BeginTx(ctx, nil)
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
	tx, err := s.db.BeginTx(ctx, nil)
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

// ListRackCables returns all patch cables within a rack with resolved device and port names.
func (s *Store) ListRackCables(ctx context.Context, rackID int64) ([]Cable, error) {
	rows, err := s.db.QueryContext(ctx,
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

	tx, err := s.db.BeginTx(ctx, nil)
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
	err := s.db.QueryRowContext(ctx,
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

	tx, err := s.db.BeginTx(ctx, nil)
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
	_, err := s.db.ExecContext(ctx, `DELETE FROM cables WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete cable %d: %w", id, err)
	}
	return nil
}

// DeleteCableInRack removes cableID only if it belongs to rackID.
func (s *Store) DeleteCableInRack(ctx context.Context, rackID, cableID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM cables WHERE id = ? AND rack_id = ?`, cableID, rackID)
	if err != nil {
		return fmt.Errorf("delete cable %d: %w", cableID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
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

// SummarizeRack computes capacity, chassis power, live PoE, weight, and live status counts.
func SummarizeRack(rack Rack, devices []Device, cables []Cable, liveByDev map[int64]LiveDevice) RackSummary {
	usedSet := make(map[int]bool)
	var sum RackSummary
	sum.DeviceCount = len(devices)
	sum.CableCount = len(cables)

	for _, d := range devices {
		if !d.IsHosted() {
			for u := d.UPosition; u < d.UPosition+d.UHeight; u++ {
				usedSet[u] = true
			}
		}
		sum.RatedWatts += d.WattageW
		sum.TotalWeight += d.WeightKG
		if ld, ok := liveByDev[d.ID]; ok {
			if ld.PoEWattsKnown {
				sum.PoEWattsKnown = true
				sum.LivePoEWatts += ld.PoETotalW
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
	sum.UsedU = len(usedSet)
	sum.FreeU = max(0, rack.UHeight-sum.UsedU)
	return sum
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

// ListBoundDevicesByIntegration returns all mounted devices bound to integrationID.
func (s *Store) ListBoundDevicesByIntegration(ctx context.Context, integrationID int64) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, rack_id, parent_device_id, slot_order, template_id, name, manufacturer, model, category,
		        u_position, u_height, face, depth_mm, weight_kg, wattage_w, face_style,
		        mgmt_ip, mgmt_url, mac, serial, notes, integration_id, external_id, created_at, updated_at
		 FROM devices
		 WHERE integration_id = ? AND external_id != ''
		 ORDER BY id`,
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

// ListDeviceDrives returns all physical drives stored on deviceID ordered by slot index.
func (s *Store) ListDeviceDrives(ctx context.Context, deviceID int64) ([]DeviceDrive, error) {
	rows, err := s.db.QueryContext(ctx,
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
	rows, err := s.db.QueryContext(ctx,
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

// CreateDeviceDrive adds a manual physical drive entry onto deviceID inside rackID.
func (s *Store) CreateDeviceDrive(ctx context.Context, rackID, deviceID int64, d DeviceDrive) (DeviceDrive, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return DeviceDrive{}, fmt.Errorf("begin create drive tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices WHERE id = ? AND rack_id = ?`, deviceID, rackID).Scan(&exists); err != nil {
		return DeviceDrive{}, err
	}
	if exists == 0 {
		return DeviceDrive{}, ErrNotFound
	}

	var maxSlot int
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(slot_idx), 0) FROM device_drives WHERE device_id = ?`, deviceID).Scan(&maxSlot)

	d.DeviceID = deviceID
	d.SlotIdx = maxSlot + 1
	d.DriveType = NormalizeDriveType(d.DriveType)
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" {
		d.Name = fmt.Sprintf("bay-%d", d.SlotIdx)
	}
	d.Model = strings.TrimSpace(d.Model)
	d.Serial = strings.TrimSpace(d.Serial)
	d.Interface = strings.TrimSpace(d.Interface)
	if d.Interface == "" {
		switch d.DriveType {
		case "nvme":
			d.Interface = "NVMe"
		case "ssd", "hdd":
			d.Interface = "SATA"
		}
	}
	if d.SizeBytes < 0 {
		d.SizeBytes = 0
	}
	if d.RPM < 0 {
		d.RPM = 0
	}
	d.Pool = strings.TrimSpace(d.Pool)
	if d.Source != "auto" {
		d.Source = "manual"
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO device_drives (device_id, slot_idx, name, drive_type, model, serial, interface, size_bytes, rpm, pool, source)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.DeviceID, d.SlotIdx, d.Name, d.DriveType, d.Model, d.Serial, d.Interface, d.SizeBytes, d.RPM, d.Pool, d.Source,
	)
	if err != nil {
		return DeviceDrive{}, fmt.Errorf("insert device drive: %w", err)
	}
	d.ID, _ = res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return DeviceDrive{}, err
	}
	return d, nil
}

// DeleteDeviceDrive removes a physical drive entry from deviceID inside rackID.
func (s *Store) DeleteDeviceDrive(ctx context.Context, rackID, deviceID, driveID int64) error {
	res, err := s.db.ExecContext(ctx,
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

// SyncDeviceHardwareFromLive reconciles a mounted device's stored ports (when syncPorts && len(livePorts) > 0)
// and stored auto-discovered drives (when len(liveDrives) > 0) against live integration telemetry.
// Existing port IDs, cables, port sides (front/rear/both), power outlets, and manually added drives are preserved.
// Returns changed=false with zero SQLite writes when persisted hardware already matches live state.
func (s *Store) SyncDeviceHardwareFromLive(ctx context.Context, deviceID int64, livePorts []LivePort, liveDrives []LiveDrive, syncPorts bool) (bool, error) {
	doPorts := syncPorts && len(livePorts) > 0
	doDrives := len(liveDrives) > 0
	if !doPorts && !doDrives {
		return false, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin sync hardware tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices WHERE id = ?`, deviceID).Scan(&exists); err != nil {
		return false, err
	}
	if exists == 0 {
		return false, ErrNotFound
	}

	changed := false

	if doPorts {
		sortedLive := slices.Clone(livePorts)
		slices.SortFunc(sortedLive, func(a, b LivePort) int {
			return cmp.Compare(a.PortIdx, b.PortIdx)
		})
		// Deduplicate by PortIdx (> 0).
		liveByIdx := make(map[int]LivePort, len(sortedLive))
		var cleanLive []LivePort
		for _, lp := range sortedLive {
			if lp.PortIdx <= 0 {
				continue
			}
			if _, dup := liveByIdx[lp.PortIdx]; dup {
				continue
			}
			liveByIdx[lp.PortIdx] = lp
			cleanLive = append(cleanLive, lp)
		}

		if len(cleanLive) > 0 {
			rows, err := tx.QueryContext(ctx,
				`SELECT id, port_idx, name, kind, face, speed_mbps, poe_capable
				 FROM device_ports WHERE device_id = ? ORDER BY port_idx`,
				deviceID,
			)
			if err != nil {
				return false, fmt.Errorf("query existing ports: %w", err)
			}
			var existing []DevicePort
			for rows.Next() {
				var p DevicePort
				var poe int
				if err := rows.Scan(&p.ID, &p.PortIdx, &p.Name, &p.Kind, &p.Face, &p.SpeedMbps, &poe); err != nil {
					_ = rows.Close()
					return false, err
				}
				p.Face = normalizePortFace(p.Face)
				p.PoECapable = poe != 0
				existing = append(existing, p)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return false, err
			}
			_ = rows.Close()

			// Inherit prevailing face for newly inserted ports (e.g. if server ports were moved to Rear).
			frontCnt, rearCnt, bothCnt := 0, 0, 0
			existingByIdx := make(map[int]DevicePort, len(existing))
			for _, p := range existing {
				existingByIdx[p.PortIdx] = p
				switch p.Face {
				case "rear":
					rearCnt++
				case "both":
					bothCnt++
				default:
					frontCnt++
				}
			}
			defaultFace := "front"
			if rearCnt > frontCnt && rearCnt >= bothCnt {
				defaultFace = "rear"
			}

			// Determine which existing ports have cables attached so we NEVER prune a cabled port.
			cabledPortIDs := make(map[int64]bool)
			cRows, err := tx.QueryContext(ctx,
				`SELECT DISTINCT p.id FROM device_ports p
				 WHERE p.device_id = ?
				   AND (EXISTS (SELECT 1 FROM cables c WHERE c.port_a_id = p.id)
				     OR EXISTS (SELECT 1 FROM cables c WHERE c.port_b_id = p.id))`,
				deviceID,
			)
			if err != nil {
				return false, fmt.Errorf("query cabled ports: %w", err)
			}
			for cRows.Next() {
				var pid int64
				if err := cRows.Scan(&pid); err == nil {
					cabledPortIDs[pid] = true
				}
			}
			_ = cRows.Close()

			// 1. Prune excess non-power template/phantom ports that are NOT present in live NICs and have NO cable.
			for _, ep := range existing {
				if ep.Kind == "power" || cabledPortIDs[ep.ID] {
					continue
				}
				if _, stillPresent := liveByIdx[ep.PortIdx]; !stillPresent {
					if _, err := tx.ExecContext(ctx, `DELETE FROM device_ports WHERE id = ?`, ep.ID); err != nil {
						return false, fmt.Errorf("prune excess port %d: %w", ep.ID, err)
					}
					delete(existingByIdx, ep.PortIdx)
					changed = true
				}
			}

			// 2. Update matched ports and insert any newly discovered ports.
			for _, lp := range cleanLive {
				newName := strings.TrimSpace(lp.Name)
				if newName == "" {
					newName = fmt.Sprintf("Port %d", lp.PortIdx)
				}
				newKind := ConnectorToPortKind(lp.Connector)
				liveSpeed := max(lp.MaxSpeedMbps, lp.SpeedMbps)
				livePoE := lp.PoEEnabled || lp.PoEActive

				if ep, ok := existingByIdx[lp.PortIdx]; ok {
					if ep.Kind == "power" {
						continue
					}
					targetSpeed := ep.SpeedMbps
					if liveSpeed > 0 {
						targetSpeed = liveSpeed
					}
					targetPoE := livePoE || ep.PoECapable
					if ep.Name != newName || ep.Kind != newKind || ep.SpeedMbps != targetSpeed || ep.PoECapable != targetPoE {
						if _, err := tx.ExecContext(ctx,
							`UPDATE device_ports SET name = ?, kind = ?, speed_mbps = ?, poe_capable = ? WHERE id = ?`,
							newName, newKind, targetSpeed, boolToInt(targetPoE), ep.ID,
						); err != nil {
							return false, fmt.Errorf("update live port %d: %w", ep.ID, err)
						}
						changed = true
					}
				} else {
					if _, err := tx.ExecContext(ctx,
						`INSERT INTO device_ports (device_id, port_idx, name, kind, face, speed_mbps, poe_capable)
						 VALUES (?, ?, ?, ?, ?, ?, ?)`,
						deviceID, lp.PortIdx, newName, newKind, defaultFace, max(0, liveSpeed), boolToInt(livePoE),
					); err != nil {
						return false, fmt.Errorf("insert live port %d: %w", lp.PortIdx, err)
					}
					changed = true
				}
			}
		}
	}

	if doDrives {
		dRows, err := tx.QueryContext(ctx,
			`SELECT id, slot_idx, name, drive_type, model, serial, interface, size_bytes, rpm, pool, source
			 FROM device_drives WHERE device_id = ? ORDER BY slot_idx, id`,
			deviceID,
		)
		if err != nil {
			return false, fmt.Errorf("query existing drives: %w", err)
		}
		var existingAuto, existingManual []DeviceDrive
		for dRows.Next() {
			var d DeviceDrive
			if err := dRows.Scan(
				&d.ID, &d.SlotIdx, &d.Name, &d.DriveType, &d.Model, &d.Serial,
				&d.Interface, &d.SizeBytes, &d.RPM, &d.Pool, &d.Source,
			); err != nil {
				_ = dRows.Close()
				return false, err
			}
			d.DriveType = NormalizeDriveType(d.DriveType)
			if d.Source == "manual" {
				existingManual = append(existingManual, d)
			} else {
				existingAuto = append(existingAuto, d)
			}
		}
		if err := dRows.Err(); err != nil {
			_ = dRows.Close()
			return false, err
		}
		_ = dRows.Close()

		desired := make([]DeviceDrive, 0, len(liveDrives))
		for i, ld := range liveDrives {
			slot := i + 1
			name := strings.TrimSpace(ld.Name)
			if name == "" {
				name = fmt.Sprintf("disk-%d", slot)
			}
			desired = append(desired, DeviceDrive{
				DeviceID:  deviceID,
				SlotIdx:   slot,
				Name:      name,
				DriveType: NormalizeDriveType(ld.DriveType),
				Model:     strings.TrimSpace(ld.Model),
				Serial:    strings.TrimSpace(ld.Serial),
				Interface: strings.TrimSpace(ld.Interface),
				SizeBytes: max(int64(0), ld.SizeBytes),
				RPM:       max(0, ld.RPM),
				Pool:      strings.TrimSpace(ld.Pool),
				Source:    "auto",
			})
		}

		sameAuto := len(existingAuto) == len(desired)
		if sameAuto {
			for i := range desired {
				a, b := existingAuto[i], desired[i]
				if a.SlotIdx != b.SlotIdx || a.Name != b.Name || a.DriveType != b.DriveType ||
					a.Model != b.Model || a.Serial != b.Serial || a.Interface != b.Interface ||
					a.SizeBytes != b.SizeBytes || a.RPM != b.RPM || a.Pool != b.Pool {
					sameAuto = false
					break
				}
			}
		}

		if !sameAuto {
			// Delete old auto drives; temporarily shift manual drives to negative slots to avoid UNIQUE(device_id, slot_idx) collisions.
			if _, err := tx.ExecContext(ctx, `DELETE FROM device_drives WHERE device_id = ? AND source != 'manual'`, deviceID); err != nil {
				return false, fmt.Errorf("clear old auto drives: %w", err)
			}
			for i, m := range existingManual {
				if _, err := tx.ExecContext(ctx, `UPDATE device_drives SET slot_idx = ? WHERE id = ?`, -(i + 1), m.ID); err != nil {
					return false, fmt.Errorf("park manual drive %d: %w", m.ID, err)
				}
			}
			for _, d := range desired {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO device_drives (device_id, slot_idx, name, drive_type, model, serial, interface, size_bytes, rpm, pool, source)
					 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'auto')`,
					deviceID, d.SlotIdx, d.Name, d.DriveType, d.Model, d.Serial, d.Interface, d.SizeBytes, d.RPM, d.Pool,
				); err != nil {
					return false, fmt.Errorf("insert auto drive %s: %w", d.Name, err)
				}
			}
			for i, m := range existingManual {
				if _, err := tx.ExecContext(ctx, `UPDATE device_drives SET slot_idx = ? WHERE id = ?`, len(desired)+i+1, m.ID); err != nil {
					return false, fmt.Errorf("restore manual drive %d: %w", m.ID, err)
				}
			}
			changed = true
		}
	}

	if !changed {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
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
