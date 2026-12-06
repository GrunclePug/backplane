package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ListDashboards returns all custom dashboards ordered by name.
func (s *Store) ListDashboards(ctx context.Context) ([]Dashboard, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT id, name, slug, description, is_public, access_token, refresh_sec, columns, created_at, updated_at
		 FROM dashboards ORDER BY name`,
	)
	if err != nil {
		return nil, fmt.Errorf("list dashboards: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Dashboard
	for rows.Next() {
		d, err := scanDashboard(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetDashboard returns a dashboard by ID.
func (s *Store) GetDashboard(ctx context.Context, id int64) (Dashboard, error) {
	row := s.read.QueryRowContext(ctx,
		`SELECT id, name, slug, description, is_public, access_token, refresh_sec, columns, created_at, updated_at
		 FROM dashboards WHERE id = ?`,
		id,
	)
	d, err := scanDashboard(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Dashboard{}, ErrNotFound
	}
	return d, err
}

// GetDashboardBySlug returns a dashboard by URL slug.
func (s *Store) GetDashboardBySlug(ctx context.Context, slug string) (Dashboard, error) {
	row := s.read.QueryRowContext(ctx,
		`SELECT id, name, slug, description, is_public, access_token, refresh_sec, columns, created_at, updated_at
		 FROM dashboards WHERE slug = ?`,
		strings.TrimSpace(slug),
	)
	d, err := scanDashboard(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Dashboard{}, ErrNotFound
	}
	return d, err
}

func scanDashboard(sc scanner) (Dashboard, error) {
	var d Dashboard
	var pub int
	err := sc.Scan(
		&d.ID, &d.Name, &d.Slug, &d.Description, &pub, &d.AccessToken,
		&d.RefreshSec, &d.Columns, &d.CreatedAt, &d.UpdatedAt,
	)
	if err != nil {
		return Dashboard{}, err
	}
	d.IsPublic = pub != 0
	return d, nil
}

// CreateDashboard creates a new custom dashboard (making the slug unique if needed).
func (s *Store) CreateDashboard(ctx context.Context, d Dashboard) (Dashboard, error) {
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" {
		return Dashboard{}, errors.New("dashboard name is required")
	}
	slug := strings.TrimSpace(d.Slug)
	if slug == "" {
		slug = Slugify(d.Name)
	} else {
		slug = Slugify(slug)
	}
	slug = s.uniqueDashboardSlug(ctx, slug, 0)
	if d.RefreshSec < 2 {
		d.RefreshSec = 10
	}
	if d.Columns < 4 || d.Columns > 24 {
		d.Columns = 12
	}
	res, err := s.write.ExecContext(ctx,
		`INSERT INTO dashboards (name, slug, description, is_public, access_token, refresh_sec, columns)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		d.Name, slug, d.Description, boolToInt(d.IsPublic), strings.TrimSpace(d.AccessToken), d.RefreshSec, d.Columns,
	)
	if err != nil {
		return Dashboard{}, fmt.Errorf("insert dashboard: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetDashboard(ctx, id)
}

func (s *Store) uniqueDashboardSlug(ctx context.Context, base string, excludeID int64) string {
	candidate := base
	for i := 2; i < 100; i++ {
		var count int
		_ = s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM dashboards WHERE slug = ? AND id != ?`, candidate, excludeID).Scan(&count)
		if count == 0 {
			return candidate
		}
		candidate = fmt.Sprintf("%s-%d", base, i)
	}
	return candidate
}

// UpdateDashboard updates dashboard metadata and public kiosk settings.
func (s *Store) UpdateDashboard(ctx context.Context, d Dashboard) error {
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" {
		return errors.New("dashboard name is required")
	}
	slug := Slugify(d.Slug)
	slug = s.uniqueDashboardSlug(ctx, slug, d.ID)
	if d.RefreshSec < 2 {
		d.RefreshSec = 10
	}
	if d.Columns < 4 || d.Columns > 24 {
		d.Columns = 12
	}
	_, err := s.write.ExecContext(ctx,
		`UPDATE dashboards
		 SET name = ?, slug = ?, description = ?, is_public = ?, access_token = ?,
		     refresh_sec = ?, columns = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		d.Name, slug, d.Description, boolToInt(d.IsPublic), strings.TrimSpace(d.AccessToken),
		d.RefreshSec, d.Columns, d.ID,
	)
	return err
}

// DeleteDashboard deletes a dashboard and all of its widgets.
func (s *Store) DeleteDashboard(ctx context.Context, id int64) error {
	_, err := s.write.ExecContext(ctx, `DELETE FROM dashboards WHERE id = ?`, id)
	return err
}

// ListDashboardWidgets returns all widgets belonging to dashboardID ordered for layout.
func (s *Store) ListDashboardWidgets(ctx context.Context, dashboardID int64) ([]DashboardWidget, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT id, dashboard_id, title, kind, col_start, col_span, row_start, row_span, config_json, sort_order, created_at
		 FROM dashboard_widgets WHERE dashboard_id = ? ORDER BY sort_order, id`,
		dashboardID,
	)
	if err != nil {
		return nil, fmt.Errorf("list widgets: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []DashboardWidget
	for rows.Next() {
		var w DashboardWidget
		if err := rows.Scan(
			&w.ID, &w.DashboardID, &w.Title, &w.Kind, &w.ColStart, &w.ColSpan,
			&w.RowStart, &w.RowSpan, &w.ConfigJSON, &w.SortOrder, &w.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// GetDashboardWidget returns one widget scoped to dashboardID.
func (s *Store) GetDashboardWidget(ctx context.Context, dashboardID, widgetID int64) (DashboardWidget, error) {
	var w DashboardWidget
	err := s.read.QueryRowContext(ctx,
		`SELECT id, dashboard_id, title, kind, col_start, col_span, row_start, row_span, config_json, sort_order, created_at
		 FROM dashboard_widgets WHERE id = ? AND dashboard_id = ?`,
		widgetID, dashboardID,
	).Scan(
		&w.ID, &w.DashboardID, &w.Title, &w.Kind, &w.ColStart, &w.ColSpan,
		&w.RowStart, &w.RowSpan, &w.ConfigJSON, &w.SortOrder, &w.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return DashboardWidget{}, ErrNotFound
	}
	if err != nil {
		return DashboardWidget{}, fmt.Errorf("get widget %d: %w", widgetID, err)
	}
	return w, nil
}

// CreateDashboardWidget adds a tile to a dashboard, appending after the highest sort_order when SortOrder <= 0.
func (s *Store) CreateDashboardWidget(ctx context.Context, w DashboardWidget) (int64, error) {
	if strings.TrimSpace(w.Title) == "" {
		w.Title = w.Kind
	}
	if w.ColSpan < 2 {
		w.ColSpan = 4
	}
	if w.ColSpan > 12 {
		w.ColSpan = 12
	}
	if w.RowSpan < 1 {
		w.RowSpan = 2
	}
	if w.RowSpan > 8 {
		w.RowSpan = 8
	}
	if w.ColStart < 1 {
		w.ColStart = 1
	}
	if w.RowStart < 1 {
		w.RowStart = 1
	}
	if strings.TrimSpace(w.ConfigJSON) == "" {
		w.ConfigJSON = "{}"
	}
	if w.SortOrder <= 0 {
		var nextOrder int
		if err := s.read.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(sort_order), 0) + 1 FROM dashboard_widgets WHERE dashboard_id = ?`,
			w.DashboardID,
		).Scan(&nextOrder); err == nil {
			w.SortOrder = nextOrder
		} else {
			w.SortOrder = 1
		}
	}
	res, err := s.write.ExecContext(ctx,
		`INSERT INTO dashboard_widgets (dashboard_id, title, kind, col_start, col_span, row_start, row_span, config_json, sort_order)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		w.DashboardID, strings.TrimSpace(w.Title), w.Kind, w.ColStart, w.ColSpan, w.RowStart, w.RowSpan, w.ConfigJSON, w.SortOrder,
	)
	if err != nil {
		return 0, fmt.Errorf("insert widget: %w", err)
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// ResizeDashboardWidget updates only col_span for a widget belonging to dashboardID, preserving row_span and sort_order.
func (s *Store) ResizeDashboardWidget(ctx context.Context, dashboardID, widgetID int64, colSpan int) error {
	if colSpan < 2 {
		colSpan = 2
	}
	if colSpan > 12 {
		colSpan = 12
	}
	res, err := s.write.ExecContext(ctx,
		`UPDATE dashboard_widgets SET col_span = ? WHERE id = ? AND dashboard_id = ?`,
		colSpan, widgetID, dashboardID,
	)
	if err != nil {
		return fmt.Errorf("resize widget %d: %w", widgetID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateDashboardWidget updates a widget's title, size, and JSON configuration scoped to dashboardID.
func (s *Store) UpdateDashboardWidget(ctx context.Context, w DashboardWidget) error {
	title := strings.TrimSpace(w.Title)
	if title == "" {
		return errors.New("widget title is required")
	}
	if w.ColSpan < 2 {
		w.ColSpan = 2
	}
	if w.ColSpan > 12 {
		w.ColSpan = 12
	}
	if w.RowSpan < 1 {
		w.RowSpan = 1
	}
	if w.RowSpan > 8 {
		w.RowSpan = 8
	}
	if strings.TrimSpace(w.ConfigJSON) == "" {
		w.ConfigJSON = "{}"
	}
	res, err := s.write.ExecContext(ctx,
		`UPDATE dashboard_widgets
		 SET title = ?, col_span = ?, row_span = ?, config_json = ?
		 WHERE id = ? AND dashboard_id = ?`,
		title, w.ColSpan, w.RowSpan, w.ConfigJSON, w.ID, w.DashboardID,
	)
	if err != nil {
		return fmt.Errorf("update widget %d: %w", w.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateWidgetLayout updates grid position and span for a widget.
func (s *Store) UpdateWidgetLayout(ctx context.Context, widgetID int64, colSpan, rowSpan, sortOrder int) error {
	if colSpan < 2 {
		colSpan = 2
	}
	if colSpan > 12 {
		colSpan = 12
	}
	if rowSpan < 1 {
		rowSpan = 1
	}
	if rowSpan > 8 {
		rowSpan = 8
	}
	_, err := s.write.ExecContext(ctx,
		`UPDATE dashboard_widgets SET col_span = ?, row_span = ?, sort_order = ? WHERE id = ?`,
		colSpan, rowSpan, sortOrder, widgetID,
	)
	return err
}

// ReorderDashboardWidget shifts widgetID one step earlier ("up") or later ("down")
// within its dashboard.
func (s *Store) ReorderDashboardWidget(ctx context.Context, dashboardID, widgetID int64, dir string) error {
	// Read the current order inside the write transaction (BEGIN IMMEDIATE), so
	// concurrent reorders serialize instead of overwriting each other.
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM dashboard_widgets WHERE dashboard_id = ? ORDER BY sort_order, id`, dashboardID)
	if err != nil {
		return fmt.Errorf("list widgets: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	idx := slices.Index(ids, widgetID)
	if idx == -1 {
		return ErrNotFound
	}
	swapIdx := idx
	if dir == "up" && idx > 0 {
		swapIdx = idx - 1
	} else if dir == "down" && idx < len(ids)-1 {
		swapIdx = idx + 1
	}
	if swapIdx == idx {
		return nil
	}
	ids[idx], ids[swapIdx] = ids[swapIdx], ids[idx]

	for i, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE dashboard_widgets SET sort_order = ? WHERE id = ?`, i+1, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteDashboardWidgetInDashboard removes a widget only if it belongs to dashboardID.
func (s *Store) DeleteDashboardWidgetInDashboard(ctx context.Context, dashboardID, widgetID int64) error {
	res, err := s.write.ExecContext(ctx, `DELETE FROM dashboard_widgets WHERE id = ? AND dashboard_id = ?`, widgetID, dashboardID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteDashboardWidget removes a widget from its dashboard.
func (s *Store) DeleteDashboardWidget(ctx context.Context, widgetID int64) error {
	_, err := s.write.ExecContext(ctx, `DELETE FROM dashboard_widgets WHERE id = ?`, widgetID)
	return err
}
