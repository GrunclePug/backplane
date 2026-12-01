package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ListProbes returns all configured health probes with 24-hour uptime percentages.
func (s *Store) ListProbes(ctx context.Context) ([]Probe, error) {
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	rows, err := s.db.QueryContext(ctx,
		`SELECT p.id, p.name, p.group_name, p.kind, p.target, p.interval_sec, p.timeout_ms,
		        p.expected_status, p.device_id, COALESCE(d.name, ''), p.enabled,
		        p.last_status, p.last_rtt_ms, p.last_loss_pct, p.last_error, p.last_checked_at, p.created_at,
		        COALESCE((
		            SELECT 100.0 * SUM(CASE WHEN r.status = 'up' THEN 1 ELSE 0 END) / NULLIF(COUNT(*), 0)
		            FROM probe_results r
		            WHERE r.probe_id = p.id AND r.checked_at >= ?
		        ), -1)
		 FROM probes p
		 LEFT JOIN devices d ON d.id = p.device_id
		 ORDER BY p.group_name, p.name`,
		cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("list probes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Probe
	for rows.Next() {
		var p Probe
		var devID sql.NullInt64
		var enabled int
		var lastChecked sql.NullTime
		if err := rows.Scan(
			&p.ID, &p.Name, &p.GroupName, &p.Kind, &p.Target, &p.IntervalSec, &p.TimeoutMS,
			&p.ExpectedStatus, &devID, &p.DeviceName, &enabled,
			&p.LastStatus, &p.LastRTTMS, &p.LastLossPct, &p.LastError, &lastChecked, &p.CreatedAt,
			&p.Uptime24hPct,
		); err != nil {
			return nil, fmt.Errorf("scan probe: %w", err)
		}
		p.Enabled = enabled != 0
		if devID.Valid {
			v := devID.Int64
			p.DeviceID = &v
		}
		if lastChecked.Valid {
			t := lastChecked.Time
			p.LastCheckedAt = &t
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetProbe returns a single health probe by ID.
func (s *Store) GetProbe(ctx context.Context, id int64) (Probe, error) {
	var p Probe
	var devID sql.NullInt64
	var enabled int
	var lastChecked sql.NullTime
	err := s.db.QueryRowContext(ctx,
		`SELECT p.id, p.name, p.group_name, p.kind, p.target, p.interval_sec, p.timeout_ms,
		        p.expected_status, p.device_id, COALESCE(d.name, ''), p.enabled,
		        p.last_status, p.last_rtt_ms, p.last_loss_pct, p.last_error, p.last_checked_at, p.created_at
		 FROM probes p
		 LEFT JOIN devices d ON d.id = p.device_id
		 WHERE p.id = ?`,
		id,
	).Scan(
		&p.ID, &p.Name, &p.GroupName, &p.Kind, &p.Target, &p.IntervalSec, &p.TimeoutMS,
		&p.ExpectedStatus, &devID, &p.DeviceName, &enabled,
		&p.LastStatus, &p.LastRTTMS, &p.LastLossPct, &p.LastError, &lastChecked, &p.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Probe{}, ErrNotFound
	}
	if err != nil {
		return Probe{}, fmt.Errorf("get probe %d: %w", id, err)
	}
	p.Enabled = enabled != 0
	if devID.Valid {
		v := devID.Int64
		p.DeviceID = &v
	}
	if lastChecked.Valid {
		t := lastChecked.Time
		p.LastCheckedAt = &t
	}
	return p, nil
}

// CreateProbe registers a new ICMP, TCP, or HTTP health probe.
func (s *Store) CreateProbe(ctx context.Context, p Probe) (Probe, error) {
	p.Name = strings.TrimSpace(p.Name)
	p.Target = strings.TrimSpace(p.Target)
	if p.Name == "" || p.Target == "" {
		return Probe{}, errors.New("probe name and target are required")
	}
	if p.GroupName == "" {
		p.GroupName = "infrastructure"
	}
	switch p.Kind {
	case "icmp", "tcp", "http":
	default:
		p.Kind = "tcp"
	}
	if p.IntervalSec < 5 {
		p.IntervalSec = 30
	}
	if p.TimeoutMS < 500 {
		p.TimeoutMS = 5000
	}
	if p.ExpectedStatus <= 0 {
		p.ExpectedStatus = 200
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO probes (name, group_name, kind, target, interval_sec, timeout_ms, expected_status, device_id, enabled)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.Name, strings.TrimSpace(p.GroupName), p.Kind, p.Target, p.IntervalSec, p.TimeoutMS,
		p.ExpectedStatus, p.DeviceID, boolToInt(p.Enabled),
	)
	if err != nil {
		return Probe{}, fmt.Errorf("insert probe: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetProbe(ctx, id)
}

// ToggleProbe flips enabled status for a probe.
func (s *Store) ToggleProbe(ctx context.Context, id int64, enabled bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE probes SET enabled = ? WHERE id = ?`, boolToInt(enabled), id)
	return err
}

// DeleteProbe removes a probe and its historical results.
func (s *Store) DeleteProbe(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM probes WHERE id = ?`, id)
	return err
}

// RecordProbeResult saves a probe execution sample and updates the probe's latest state.
func (s *Store) RecordProbeResult(ctx context.Context, probeID int64, status string, rttMS, lossPct float64, checkErr string) error {
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin probe tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO probe_results (probe_id, status, rtt_ms, loss_pct, error, checked_at) VALUES (?, ?, ?, ?, ?, ?)`,
		probeID, status, rttMS, lossPct, checkErr, now,
	); err != nil {
		return fmt.Errorf("insert probe result: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE probes SET last_status = ?, last_rtt_ms = ?, last_loss_pct = ?, last_error = ?, last_checked_at = ? WHERE id = ?`,
		status, rttMS, lossPct, checkErr, now, probeID,
	); err != nil {
		return fmt.Errorf("update probe state: %w", err)
	}
	return tx.Commit()
}

// ListProbeResults returns the most recent samples for a probe (ordered oldest -> newest for sparklines).
func (s *Store) ListProbeResults(ctx context.Context, probeID int64, limit int) ([]ProbeResult, error) {
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, probe_id, status, rtt_ms, loss_pct, error, checked_at
		 FROM (
			SELECT id, probe_id, status, rtt_ms, loss_pct, error, checked_at
			FROM probe_results WHERE probe_id = ? ORDER BY checked_at DESC LIMIT ?
		 ) ORDER BY checked_at ASC`,
		probeID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list probe results: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ProbeResult
	for rows.Next() {
		var r ProbeResult
		if err := rows.Scan(&r.ID, &r.ProbeID, &r.Status, &r.RTTMS, &r.LossPct, &r.Error, &r.CheckedAt); err != nil {
			return nil, fmt.Errorf("scan probe result: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneProbeResults removes probe history older than retention.
func (s *Store) PruneProbeResults(ctx context.Context, retention time.Duration) error {
	cutoff := time.Now().UTC().Add(-retention)
	_, err := s.db.ExecContext(ctx, `DELETE FROM probe_results WHERE checked_at < ?`, cutoff)
	return err
}

// ListAlertWebhooks returns all outbound alert webhooks.
func (s *Store) ListAlertWebhooks(ctx context.Context) ([]AlertWebhook, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, kind, url, enabled, created_at FROM alert_webhooks ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list webhooks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []AlertWebhook
	for rows.Next() {
		var w AlertWebhook
		var en int
		if err := rows.Scan(&w.ID, &w.Name, &w.Kind, &w.URL, &en, &w.CreatedAt); err != nil {
			return nil, err
		}
		w.Enabled = en != 0
		out = append(out, w)
	}
	return out, rows.Err()
}

// CreateAlertWebhook adds an outbound Discord or generic JSON webhook.
func (s *Store) CreateAlertWebhook(ctx context.Context, name, kind, rawURL string) error {
	name = strings.TrimSpace(name)
	rawURL = strings.TrimSpace(rawURL)
	if name == "" || rawURL == "" {
		return errors.New("webhook name and URL are required")
	}
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return errors.New("webhook URL must start with http:// or https://")
	}
	if kind != "discord" && kind != "generic" {
		kind = "generic"
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO alert_webhooks (name, kind, url, enabled) VALUES (?, ?, ?, 1)`,
		name, kind, rawURL,
	)
	return err
}

// DeleteAlertWebhook deletes a configured alert webhook.
func (s *Store) DeleteAlertWebhook(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM alert_webhooks WHERE id = ?`, id)
	return err
}

// RecordAlert inserts a new alert event.
func (s *Store) RecordAlert(ctx context.Context, severity, source, title, message string) (int64, error) {
	if severity == "" {
		severity = "warning"
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO alert_events (severity, source, title, message) VALUES (?, ?, ?, ?)`,
		severity, source, title, message,
	)
	if err != nil {
		return 0, fmt.Errorf("insert alert: %w", err)
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// ListAlerts returns recent alert events.
func (s *Store) ListAlerts(ctx context.Context, limit int) ([]AlertEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, severity, source, title, message, acknowledged, created_at
		 FROM alert_events ORDER BY id DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list alerts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []AlertEvent
	for rows.Next() {
		var a AlertEvent
		var ack int
		if err := rows.Scan(&a.ID, &a.Severity, &a.Source, &a.Title, &a.Message, &ack, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.Acknowledged = ack != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

// AcknowledgeAlert marks an alert event as acknowledged.
func (s *Store) AcknowledgeAlert(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE alert_events SET acknowledged = 1 WHERE id = ?`, id)
	return err
}
