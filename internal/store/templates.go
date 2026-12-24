package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ListDeviceTemplates returns all hardware templates ordered by category and model.
func (s *Store) ListDeviceTemplates(ctx context.Context) ([]DeviceTemplate, error) {
	rows, err := s.read.QueryContext(ctx,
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
	err := s.read.QueryRowContext(ctx,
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
	res, err := s.write.ExecContext(ctx,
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
	res, err := s.write.ExecContext(ctx,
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
	res, err := s.write.ExecContext(ctx, `DELETE FROM device_templates WHERE id = ? AND is_builtin = 0`, id)
	if err != nil {
		return fmt.Errorf("delete template %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("template not found or built-in templates cannot be deleted")
	}
	return nil
}
