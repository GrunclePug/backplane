package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ListSites returns all configured sites ordered by name.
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

// UpdateRack updates rack metadata.
func (s *Store) UpdateRack(ctx context.Context, r Rack) error {
	if r.UHeight < 1 || r.UHeight > 60 {
		return errors.New("rack height must be between 1U and 60U")
	}
	if r.Numbering != "top_down" {
		r.Numbering = "bottom_up"
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE racks
		 SET name = ?, location = ?, u_height = ?, width_mm = ?, depth_mm = ?,
		     power_budget_w = ?, weight_limit_kg = ?, numbering = ?, notes = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		strings.TrimSpace(r.Name), r.Location, r.UHeight, r.WidthMM, r.DepthMM,
		r.PowerBudgetW, r.WeightLimitKG, r.Numbering, r.Notes, r.ID,
	)
	if err != nil {
		return fmt.Errorf("update rack %d: %w", r.ID, err)
	}
	return nil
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
	if t.UHeight < 1 {
		t.UHeight = 1
	}
	if t.FaceStyle == "" {
		t.FaceStyle = "server_dark"
	}
	b, err := json.Marshal(t.Ports)
	if err != nil {
		return DeviceTemplate{}, fmt.Errorf("marshal template ports: %w", err)
	}
	builtin := 0
	if t.IsBuiltin {
		builtin = 1
	}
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

// ListRackDevices returns all devices mounted in rackID, sorted top-down by u_position.
func (s *Store) ListRackDevices(ctx context.Context, rackID int64) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, rack_id, template_id, name, manufacturer, model, category, u_position, u_height,
		        face, depth_mm, weight_kg, wattage_w, face_style, mgmt_ip, mgmt_url, mac, serial,
		        notes, integration_id, external_id, created_at, updated_at
		 FROM devices WHERE rack_id = ? ORDER BY u_position DESC, id`,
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
		`SELECT id, rack_id, template_id, name, manufacturer, model, category, u_position, u_height,
		        face, depth_mm, weight_kg, wattage_w, face_style, mgmt_ip, mgmt_url, mac, serial,
		        notes, integration_id, external_id, created_at, updated_at
		 FROM devices ORDER BY rack_id, u_position DESC`,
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
		`SELECT id, rack_id, template_id, name, manufacturer, model, category, u_position, u_height,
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
	var tmplID, intID sql.NullInt64
	err := sc.Scan(
		&d.ID, &d.RackID, &tmplID, &d.Name, &d.Manufacturer, &d.Model, &d.Category,
		&d.UPosition, &d.UHeight, &d.Face, &d.DepthMM, &d.WeightKG, &d.WattageW,
		&d.FaceStyle, &d.MgmtIP, &d.MgmtURL, &d.MAC, &d.Serial, &d.Notes,
		&intID, &d.ExternalID, &d.CreatedAt, &d.UpdatedAt,
	)
	if err != nil {
		return Device{}, err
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
		`SELECT id, name, u_position, u_height, face FROM devices WHERE rack_id = ? AND id != ?`,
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

	if err := s.checkCollisionTx(ctx, tx, d.RackID, 0, d.UPosition, d.UHeight, d.Face); err != nil {
		return Device{}, err
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO devices (
			rack_id, template_id, name, manufacturer, model, category, u_position, u_height,
			face, depth_mm, weight_kg, wattage_w, face_style, mgmt_ip, mgmt_url, mac, serial,
			notes, integration_id, external_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.RackID, d.TemplateID, d.Name, d.Manufacturer, d.Model, d.Category, d.UPosition, d.UHeight,
		d.Face, d.DepthMM, d.WeightKG, d.WattageW, d.FaceStyle, d.MgmtIP, d.MgmtURL, strings.ToLower(d.MAC),
		d.Serial, d.Notes, d.IntegrationID, d.ExternalID,
	)
	if err != nil {
		return Device{}, fmt.Errorf("insert device: %w", err)
	}
	devID, _ := res.LastInsertId()

	for _, p := range ports {
		poe := 0
		if p.PoE {
			poe = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO device_ports (device_id, port_idx, name, kind, poe_capable) VALUES (?, ?, ?, ?, ?)`,
			devID, p.Idx, p.Name, p.Kind, poe,
		); err != nil {
			return Device{}, fmt.Errorf("insert device port %d: %w", p.Idx, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return Device{}, fmt.Errorf("commit device: %w", err)
	}
	return s.GetDevice(ctx, devID)
}

// MoveDevice moves a device to a new U position and/or face with collision checking.
func (s *Store) MoveDevice(ctx context.Context, deviceID int64, uPos int, face string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var rackID int64
	var uHeight int
	var curFace string
	if err := tx.QueryRowContext(ctx, `SELECT rack_id, u_height, face FROM devices WHERE id = ?`, deviceID).
		Scan(&rackID, &uHeight, &curFace); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("load device: %w", err)
	}
	if face == "" {
		face = curFace
	}
	if face != "front" && face != "rear" && face != "full" {
		face = "front"
	}
	if err := s.checkCollisionTx(ctx, tx, rackID, deviceID, uPos, uHeight, face); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE devices SET u_position = ?, face = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		uPos, face, deviceID,
	); err != nil {
		return fmt.Errorf("move device: %w", err)
	}
	return tx.Commit()
}

// UpdateDevice updates a device's editable attributes and checks U-collisions if size/position changed.
func (s *Store) UpdateDevice(ctx context.Context, d Device) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if d.Face != "rear" && d.Face != "full" {
		d.Face = "front"
	}
	if err := s.checkCollisionTx(ctx, tx, d.RackID, d.ID, d.UPosition, d.UHeight, d.Face); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE devices
		 SET name = ?, manufacturer = ?, model = ?, category = ?, u_position = ?, u_height = ?,
		     face = ?, depth_mm = ?, weight_kg = ?, wattage_w = ?, face_style = ?,
		     mgmt_ip = ?, mgmt_url = ?, mac = ?, serial = ?, notes = ?,
		     integration_id = ?, external_id = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		strings.TrimSpace(d.Name), d.Manufacturer, d.Model, d.Category, d.UPosition, d.UHeight,
		d.Face, d.DepthMM, d.WeightKG, d.WattageW, d.FaceStyle,
		d.MgmtIP, d.MgmtURL, strings.ToLower(d.MAC), d.Serial, d.Notes,
		d.IntegrationID, d.ExternalID, d.ID,
	)
	if err != nil {
		return fmt.Errorf("update device %d: %w", d.ID, err)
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

// ListDevicePorts returns all ports for a device ordered by port_idx.
func (s *Store) ListDevicePorts(ctx context.Context, deviceID int64) ([]DevicePort, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, device_id, port_idx, name, kind, poe_capable, vlan_tag, notes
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
		if err := rows.Scan(&p.ID, &p.DeviceID, &p.PortIdx, &p.Name, &p.Kind, &poe, &p.VLANTag, &p.Notes); err != nil {
			return nil, fmt.Errorf("scan port: %w", err)
		}
		p.PoECapable = poe != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListRackPorts returns a map of deviceID -> sorted DevicePorts for all devices in rackID.
func (s *Store) ListRackPorts(ctx context.Context, rackID int64) (map[int64][]DevicePort, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT p.id, p.device_id, p.port_idx, p.name, p.kind, p.poe_capable, p.vlan_tag, p.notes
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
		if err := rows.Scan(&p.ID, &p.DeviceID, &p.PortIdx, &p.Name, &p.Kind, &poe, &p.VLANTag, &p.Notes); err != nil {
			return nil, fmt.Errorf("scan rack port: %w", err)
		}
		p.PoECapable = poe != 0
		out[p.DeviceID] = append(out[p.DeviceID], p)
	}
	return out, rows.Err()
}

// ListRackCables returns all patch cables within a rack with resolved device and port names.
func (s *Store) ListRackCables(ctx context.Context, rackID int64) ([]Cable, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.id, c.rack_id, c.port_a_id, c.port_b_id,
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
			&c.ID, &c.RackID, &c.PortAID, &c.PortBID,
			&c.DeviceAID, &c.DeviceAName, &c.PortAName, &c.PortAIdx,
			&c.DeviceBID, &c.DeviceBName, &c.PortBName, &c.PortBIdx,
			&c.CableType, &c.Color, &c.LengthM, &c.Label, &c.Notes, &c.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan cable: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CreateCable links two distinct device ports in a rack.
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
	if c.Color == "" {
		c.Color = "#3b82f6"
	}
	if c.LengthM <= 0 {
		c.LengthM = 0.5
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO cables (rack_id, port_a_id, port_b_id, cable_type, color, length_m, label, notes)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		c.RackID, c.PortAID, c.PortBID, c.CableType, c.Color, c.LengthM, c.Label, c.Notes,
	)
	if err != nil {
		return 0, fmt.Errorf("insert cable: %w", err)
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// DeleteCable removes a patch cable by ID.
func (s *Store) DeleteCable(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM cables WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete cable %d: %w", id, err)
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

// SummarizeRack computes capacity, power, weight, and live status counts for a rack.
func SummarizeRack(rack Rack, devices []Device, cables []Cable, liveByDev map[int64]LiveDevice) RackSummary {
	usedSet := make(map[int]bool)
	var sum RackSummary
	sum.DeviceCount = len(devices)
	sum.CableCount = len(cables)

	for _, d := range devices {
		for u := d.UPosition; u < d.UPosition+d.UHeight; u++ {
			usedSet[u] = true
		}
		sum.RatedWatts += d.WattageW
		sum.TotalWeight += d.WeightKG
		if ld, ok := liveByDev[d.ID]; ok {
			sum.LivePoEWatts += ld.PoETotalW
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
