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
	rows, err := s.read.QueryContext(ctx,
		`SELECT p.id, p.name, p.group_name, p.kind, p.target, p.interval_sec, p.timeout_ms,
		        p.expected_status, p.insecure_tls, p.fail_threshold, p.consecutive_failures,
		        p.device_id, COALESCE(d.name, ''), COALESCE(r.mode, 'live'), p.enabled,
		        p.last_status, p.last_rtt_ms, p.last_loss_pct, p.last_error, p.last_checked_at, p.created_at,
		        COALESCE((
		            SELECT 100.0 * SUM(CASE WHEN pr.status = 'up' THEN 1 ELSE 0 END) / NULLIF(COUNT(*), 0)
		            FROM probe_results pr
		            WHERE pr.probe_id = p.id AND pr.checked_at >= ?
		        ), -1)
		 FROM probes p
		 LEFT JOIN devices d ON d.id = p.device_id
		 LEFT JOIN racks r ON r.id = d.rack_id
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
		var rackMode string
		var insecureTLS, enabled int
		var lastChecked sql.NullTime
		if err := rows.Scan(
			&p.ID, &p.Name, &p.GroupName, &p.Kind, &p.Target, &p.IntervalSec, &p.TimeoutMS,
			&p.ExpectedStatus, &insecureTLS, &p.FailThreshold, &p.ConsecutiveFailures,
			&devID, &p.DeviceName, &rackMode, &enabled,
			&p.LastStatus, &p.LastRTTMS, &p.LastLossPct, &p.LastError, &lastChecked, &p.CreatedAt,
			&p.Uptime24hPct,
		); err != nil {
			return nil, fmt.Errorf("scan probe: %w", err)
		}
		p.InsecureTLS = insecureTLS != 0
		p.Enabled = enabled != 0
		p.BlueprintRack = devID.Valid && NormalizeRackMode(rackMode) == "blueprint"
		if p.FailThreshold < 1 {
			p.FailThreshold = 1
		}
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

// ListProbesByRack returns enabled probes linked to devices in rackID, keyed by device_id.
func (s *Store) ListProbesByRack(ctx context.Context, rackID int64) (map[int64][]Probe, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT p.id, p.name, p.group_name, p.kind, p.target, p.interval_sec, p.timeout_ms,
		        p.expected_status, p.insecure_tls, p.fail_threshold, p.consecutive_failures,
		        p.device_id, d.name, p.enabled,
		        p.last_status, p.last_rtt_ms, p.last_loss_pct, p.last_error, p.last_checked_at, p.created_at
		 FROM probes p
		 JOIN devices d ON d.id = p.device_id
		 WHERE d.rack_id = ? AND p.enabled = 1
		 ORDER BY p.name`,
		rackID,
	)
	if err != nil {
		return nil, fmt.Errorf("list probes for rack %d: %w", rackID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64][]Probe)
	for rows.Next() {
		var p Probe
		var devID int64
		var insecureTLS, enabled int
		var lastChecked sql.NullTime
		if err := rows.Scan(
			&p.ID, &p.Name, &p.GroupName, &p.Kind, &p.Target, &p.IntervalSec, &p.TimeoutMS,
			&p.ExpectedStatus, &insecureTLS, &p.FailThreshold, &p.ConsecutiveFailures,
			&devID, &p.DeviceName, &enabled,
			&p.LastStatus, &p.LastRTTMS, &p.LastLossPct, &p.LastError, &lastChecked, &p.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan rack probe: %w", err)
		}
		p.DeviceID = &devID
		p.InsecureTLS = insecureTLS != 0
		p.Enabled = enabled != 0
		if lastChecked.Valid {
			t := lastChecked.Time
			p.LastCheckedAt = &t
		}
		out[devID] = append(out[devID], p)
	}
	return out, rows.Err()
}

// GetProbe returns a single health probe by ID.
func (s *Store) GetProbe(ctx context.Context, id int64) (Probe, error) {
	var p Probe
	var devID sql.NullInt64
	var rackMode string
	var insecureTLS, enabled int
	var lastChecked sql.NullTime
	err := s.read.QueryRowContext(ctx,
		`SELECT p.id, p.name, p.group_name, p.kind, p.target, p.interval_sec, p.timeout_ms,
		        p.expected_status, p.insecure_tls, p.fail_threshold, p.consecutive_failures,
		        p.device_id, COALESCE(d.name, ''), COALESCE(r.mode, 'live'), p.enabled,
		        p.last_status, p.last_rtt_ms, p.last_loss_pct, p.last_error, p.last_checked_at, p.created_at
		 FROM probes p
		 LEFT JOIN devices d ON d.id = p.device_id
		 LEFT JOIN racks r ON r.id = d.rack_id
		 WHERE p.id = ?`,
		id,
	).Scan(
		&p.ID, &p.Name, &p.GroupName, &p.Kind, &p.Target, &p.IntervalSec, &p.TimeoutMS,
		&p.ExpectedStatus, &insecureTLS, &p.FailThreshold, &p.ConsecutiveFailures,
		&devID, &p.DeviceName, &rackMode, &enabled,
		&p.LastStatus, &p.LastRTTMS, &p.LastLossPct, &p.LastError, &lastChecked, &p.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Probe{}, ErrNotFound
	}
	if err != nil {
		return Probe{}, fmt.Errorf("get probe %d: %w", id, err)
	}
	p.InsecureTLS = insecureTLS != 0
	p.Enabled = enabled != 0
	p.BlueprintRack = devID.Valid && NormalizeRackMode(rackMode) == "blueprint"
	if p.FailThreshold < 1 {
		p.FailThreshold = 1
	}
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
	if p.FailThreshold < 1 || p.FailThreshold > 20 {
		p.FailThreshold = 2
	}
	res, err := s.write.ExecContext(ctx,
		`INSERT INTO probes (name, group_name, kind, target, interval_sec, timeout_ms, expected_status, insecure_tls, fail_threshold, device_id, enabled)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.Name, strings.TrimSpace(p.GroupName), p.Kind, p.Target, p.IntervalSec, p.TimeoutMS,
		p.ExpectedStatus, boolToInt(p.InsecureTLS), p.FailThreshold, p.DeviceID, boolToInt(p.Enabled),
	)
	if err != nil {
		return Probe{}, fmt.Errorf("insert probe: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetProbe(ctx, id)
}

// UpdateProbe modifies an existing probe's configuration in place.
func (s *Store) UpdateProbe(ctx context.Context, p Probe) error {
	p.Name = strings.TrimSpace(p.Name)
	p.Target = strings.TrimSpace(p.Target)
	if p.Name == "" || p.Target == "" {
		return errors.New("probe name and target are required")
	}
	if strings.TrimSpace(p.GroupName) == "" {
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
	if p.FailThreshold < 1 || p.FailThreshold > 20 {
		p.FailThreshold = 2
	}
	res, err := s.write.ExecContext(ctx,
		`UPDATE probes
		 SET name = ?, group_name = ?, kind = ?, target = ?, interval_sec = ?, timeout_ms = ?,
		     expected_status = ?, insecure_tls = ?, fail_threshold = ?, device_id = ?, enabled = ?
		 WHERE id = ?`,
		p.Name, strings.TrimSpace(p.GroupName), p.Kind, p.Target, p.IntervalSec, p.TimeoutMS,
		p.ExpectedStatus, boolToInt(p.InsecureTLS), p.FailThreshold, p.DeviceID, boolToInt(p.Enabled), p.ID,
	)
	if err != nil {
		return fmt.Errorf("update probe %d: %w", p.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return s.ResolveOrphanIncidents(ctx)
}

// ToggleProbe flips enabled status for a probe.
func (s *Store) ToggleProbe(ctx context.Context, id int64, enabled bool) error {
	if _, err := s.write.ExecContext(ctx, `UPDATE probes SET enabled = ? WHERE id = ?`, boolToInt(enabled), id); err != nil {
		return err
	}
	return s.ResolveOrphanIncidents(ctx)
}

// DeleteProbe removes a probe and its historical results.
func (s *Store) DeleteProbe(ctx context.Context, id int64) error {
	if _, err := s.write.ExecContext(ctx, `DELETE FROM probes WHERE id = ?`, id); err != nil {
		return err
	}
	return s.ResolveOrphanIncidents(ctx)
}

// RecordProbeResult saves a probe execution sample and updates the probe's latest state and consecutive failure count.
func (s *Store) RecordProbeResult(ctx context.Context, probeID int64, status string, rttMS, lossPct float64, checkErr string, consecutiveFailures int) error {
	now := time.Now().UTC()
	tx, err := s.write.BeginTx(ctx, nil)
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
		`UPDATE probes
		 SET last_status = ?, last_rtt_ms = ?, last_loss_pct = ?, last_error = ?,
		     consecutive_failures = ?, last_checked_at = ?
		 WHERE id = ?`,
		status, rttMS, lossPct, checkErr, consecutiveFailures, now, probeID,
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
	rows, err := s.read.QueryContext(ctx,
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
	_, err := s.write.ExecContext(ctx, `DELETE FROM probe_results WHERE checked_at < ?`, cutoff)
	return err
}

// ListAlertWebhooks returns all outbound alert webhooks.
func (s *Store) ListAlertWebhooks(ctx context.Context) ([]AlertWebhook, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT w.id, w.name, w.kind, w.url, w.enabled, w.created_at, w.home_url, w.told_at, w.last_error,
		        (SELECT COUNT(*) FROM alert_deliveries d WHERE d.webhook_id = w.id)
		 FROM alert_webhooks w ORDER BY w.id`)
	if err != nil {
		return nil, fmt.Errorf("list webhooks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []AlertWebhook
	for rows.Next() {
		var w AlertWebhook
		var en int
		var toldAt sql.NullTime
		if err := rows.Scan(&w.ID, &w.Name, &w.Kind, &w.URL, &en, &w.CreatedAt, &w.HomeURL, &toldAt, &w.LastError, &w.Pending); err != nil {
			return nil, err
		}
		w.ToldAt = toldAt.Time
		w.Enabled = en != 0
		out = append(out, w)
	}
	return out, rows.Err()
}

// GetAlertWebhook returns a single outbound alert webhook by ID.
func (s *Store) GetAlertWebhook(ctx context.Context, id int64) (AlertWebhook, error) {
	var w AlertWebhook
	var en int
	err := s.read.QueryRowContext(ctx,
		`SELECT id, name, kind, url, enabled, created_at, home_url FROM alert_webhooks WHERE id = ?`,
		id,
	).Scan(&w.ID, &w.Name, &w.Kind, &w.URL, &en, &w.CreatedAt, &w.HomeURL)
	if errors.Is(err, sql.ErrNoRows) {
		return AlertWebhook{}, ErrNotFound
	}
	if err != nil {
		return AlertWebhook{}, fmt.Errorf("get webhook %d: %w", id, err)
	}
	w.Enabled = en != 0
	return w, nil
}

// CreateAlertWebhook adds an outbound Discord or generic JSON webhook. homeURL is where its notifications
// lead to, or empty. Its first message about decisions comes after the next night.
func (s *Store) CreateAlertWebhook(ctx context.Context, name, kind, rawURL, homeURL string) error {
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
	_, err := s.write.ExecContext(ctx,
		`INSERT INTO alert_webhooks (name, kind, url, enabled, home_url, told_at) VALUES (?, ?, ?, 1, ?, ?)`,
		name, kind, rawURL, homeURL, time.Now().UTC(),
	)
	return err
}

// SetWebhookHome changes where the notifications of a webhook lead to.
func (s *Store) SetWebhookHome(ctx context.Context, id int64, homeURL string) error {
	_, err := s.write.ExecContext(ctx, `UPDATE alert_webhooks SET home_url = ? WHERE id = ?`, homeURL, id)
	return err
}

// DeleteAlertWebhook deletes a configured alert webhook.
func (s *Store) DeleteAlertWebhook(ctx context.Context, id int64) error {
	_, err := s.write.ExecContext(ctx, `DELETE FROM alert_webhooks WHERE id = ?`, id)
	return err
}

// ListAlerts returns recent alert events (open and resolved).
func (s *Store) ListAlerts(ctx context.Context, limit int) ([]AlertEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	return s.queryAlerts(ctx, `ORDER BY id DESC LIMIT ?`, limit)
}

// ListOpenIncidents returns the ongoing problems, critical ones first, then the oldest.
func (s *Store) ListOpenIncidents(ctx context.Context) ([]AlertEvent, error) {
	return s.queryAlerts(ctx, `WHERE source_key != '' AND resolved_at IS NULL ORDER BY severity != 'critical', id`)
}

func (s *Store) queryAlerts(ctx context.Context, rest string, args ...any) ([]AlertEvent, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT id, source_key, severity, source, title, message, acknowledged, resolved_at, created_at
		 FROM alert_events `+rest, args...)
	if err != nil {
		return nil, fmt.Errorf("list alerts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []AlertEvent
	for rows.Next() {
		var a AlertEvent
		var ack int
		var resolved sql.NullTime
		if err := rows.Scan(&a.ID, &a.SourceKey, &a.Severity, &a.Source, &a.Title, &a.Message, &ack, &resolved, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.Acknowledged = ack != 0
		if resolved.Valid {
			t := resolved.Time
			a.ResolvedAt = &t
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AcknowledgeAlert marks an alert event as acknowledged.
func (s *Store) AcknowledgeAlert(ctx context.Context, id int64) error {
	_, err := s.write.ExecContext(ctx, `UPDATE alert_events SET acknowledged = 1 WHERE id = ?`, id)
	return err
}
