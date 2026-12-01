package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ListDashboards returns all custom dashboards ordered by name.
func (s *Store) ListDashboards(ctx context.Context) ([]Dashboard, error) {
	rows, err := s.db.QueryContext(ctx,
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
	row := s.db.QueryRowContext(ctx,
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
	row := s.db.QueryRowContext(ctx,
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
	res, err := s.db.ExecContext(ctx,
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
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM dashboards WHERE slug = ? AND id != ?`, candidate, excludeID).Scan(&count)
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
	_, err := s.db.ExecContext(ctx,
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
	_, err := s.db.ExecContext(ctx, `DELETE FROM dashboards WHERE id = ?`, id)
	return err
}

// ListDashboardWidgets returns all widgets belonging to dashboardID ordered for layout.
func (s *Store) ListDashboardWidgets(ctx context.Context, dashboardID int64) ([]DashboardWidget, error) {
	rows, err := s.db.QueryContext(ctx,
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

// CreateDashboardWidget adds a tile to a dashboard.
func (s *Store) CreateDashboardWidget(ctx context.Context, w DashboardWidget) (int64, error) {
	if strings.TrimSpace(w.Title) == "" {
		w.Title = w.Kind
	}
	if w.ColSpan < 1 {
		w.ColSpan = 4
	}
	if w.RowSpan < 1 {
		w.RowSpan = 2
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
	res, err := s.db.ExecContext(ctx,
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
	_, err := s.db.ExecContext(ctx,
		`UPDATE dashboard_widgets SET col_span = ?, row_span = ?, sort_order = ? WHERE id = ?`,
		colSpan, rowSpan, sortOrder, widgetID,
	)
	return err
}

// ReorderDashboardWidget shifts widgetID one step earlier ("up") or later ("down")
// within its dashboard.
func (s *Store) ReorderDashboardWidget(ctx context.Context, dashboardID, widgetID int64, dir string) error {
	widgets, err := s.ListDashboardWidgets(ctx, dashboardID)
	if err != nil {
		return err
	}
	idx := -1
	for i, w := range widgets {
		if w.ID == widgetID {
			idx = i
			break
		}
	}
	if idx == -1 {
		return ErrNotFound
	}
	swapIdx := idx
	if dir == "up" && idx > 0 {
		swapIdx = idx - 1
	} else if dir == "down" && idx < len(widgets)-1 {
		swapIdx = idx + 1
	}
	if swapIdx == idx {
		return nil
	}
	widgets[idx], widgets[swapIdx] = widgets[swapIdx], widgets[idx]

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for i, w := range widgets {
		if _, err := tx.ExecContext(ctx, `UPDATE dashboard_widgets SET sort_order = ? WHERE id = ?`, i+1, w.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteDashboardWidget removes a widget from its dashboard.
func (s *Store) DeleteDashboardWidget(ctx context.Context, widgetID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM dashboard_widgets WHERE id = ?`, widgetID)
	return err
}
