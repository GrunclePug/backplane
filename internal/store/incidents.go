package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Incident is one ongoing problem, identified by Key for as long as it lasts.
type Incident struct {
	Key      string
	Severity string // warning, critical
	Source   string
	Title    string
	Message  string
}

// OpenIncident records inc if its Key has no open incident, or updates the open one.
// Notifications are queued in the same transaction when the incident is new or has
// become critical; notified reports whether that happened.
func (s *Store) OpenIncident(ctx context.Context, inc Incident) (notified bool, err error) {
	err = s.incidentTx(ctx, func(tx *sql.Tx, now time.Time) error {
		notified, err = openIncidentTx(ctx, tx, inc, now)
		return err
	})
	return notified, err
}

// ResolveIncident closes the open incident for key and queues title and message as its
// recovery notification. It returns false when there was nothing to resolve.
func (s *Store) ResolveIncident(ctx context.Context, key, title, message string) (resolved bool, err error) {
	var open int
	if err := s.read.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM alert_events WHERE source_key = ? AND resolved_at IS NULL`, key,
	).Scan(&open); err != nil {
		return false, fmt.Errorf("look up incident %q: %w", key, err)
	}
	if open == 0 {
		return false, nil
	}
	err = s.incidentTx(ctx, func(tx *sql.Tx, now time.Time) error {
		resolved, err = resolveIncidentTx(ctx, tx, key, title, message, now)
		return err
	})
	return resolved, err
}

// SyncIncidents makes the open incidents under prefix match want: new problems open and
// ongoing ones are updated. An open incident that isn't in want resolves if over says its
// problem has ended; a source that answered only in part can't tell that for all of them.
// Nothing is written while nothing changes. With quiet, no new problem opens and no ongoing one changes.
func (s *Store) SyncIncidents(ctx context.Context, prefix string, want []Incident, over func(key string) bool, quiet bool) (changed bool, err error) {
	open, err := s.openIncidents(ctx, prefix)
	if err != nil {
		return false, err
	}
	var toOpen, toResolve []Incident
	for _, inc := range want {
		if cur, ok := open[inc.Key]; !quiet && (!ok || cur != inc) {
			toOpen = append(toOpen, inc)
		}
		delete(open, inc.Key)
	}
	for _, key := range slices.Sorted(maps.Keys(open)) {
		if over(key) {
			toResolve = append(toResolve, open[key])
		}
	}
	if len(toOpen) == 0 && len(toResolve) == 0 {
		return false, nil
	}
	err = s.incidentTx(ctx, func(tx *sql.Tx, now time.Time) error {
		for _, inc := range toOpen {
			if _, err := openIncidentTx(ctx, tx, inc, now); err != nil {
				return err
			}
		}
		for _, inc := range toResolve {
			if _, err := resolveProblemTx(ctx, tx, inc, now); err != nil {
				return err
			}
		}
		return nil
	})
	return err == nil, err
}

// resolveProblemTx ends an incident with its own words. What its message says after the first line is about
// dealing with the problem, so that is left out.
func resolveProblemTx(ctx context.Context, tx *sql.Tx, inc Incident, now time.Time) (bool, error) {
	problem, _, _ := strings.Cut(inc.Message, "\n")
	return resolveIncidentTx(ctx, tx, inc.Key, "Resolved: "+inc.Title, problem, now)
}

// ResolveOrphanIncidents closes incidents whose monitor or integration was removed or
// turned off. Nothing would ever resolve them otherwise. It sends no notification,
// because the problem wasn't fixed.
func (s *Store) ResolveOrphanIncidents(ctx context.Context) error {
	_, err := s.write.ExecContext(ctx,
		`UPDATE alert_events
		 SET resolved_at = ?, message = message || ' (no longer monitored)'
		 WHERE resolved_at IS NULL AND (
		   (source_key LIKE 'probe:%' AND NOT EXISTS (
		      SELECT 1 FROM probes p WHERE p.enabled = 1 AND alert_events.source_key = 'probe:' || p.id))
		   OR (source_key LIKE 'integration:%' AND NOT EXISTS (
		      SELECT 1 FROM integrations i WHERE i.enabled = 1 AND alert_events.source_key LIKE 'integration:' || i.id || ':%')))`,
		time.Now().UTC(),
	)
	if err != nil {
		return fmt.Errorf("resolve orphan incidents: %w", err)
	}
	return nil
}

// PruneAlerts deletes incidents that were resolved before cutoff.
func (s *Store) PruneAlerts(ctx context.Context, cutoff time.Time) error {
	_, err := s.write.ExecContext(ctx, `DELETE FROM alert_events WHERE resolved_at < ?`, cutoff.UTC())
	return err
}

func (s *Store) incidentTx(ctx context.Context, fn func(tx *sql.Tx, now time.Time) error) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin incident tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx, time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) openIncidents(ctx context.Context, prefix string) (map[string]Incident, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT source_key, severity, source, title, message FROM alert_events
		 WHERE resolved_at IS NULL AND substr(source_key, 1, length(?)) = ?`, prefix, prefix)
	if err != nil {
		return nil, fmt.Errorf("list open incidents: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]Incident)
	for rows.Next() {
		var inc Incident
		if err := rows.Scan(&inc.Key, &inc.Severity, &inc.Source, &inc.Title, &inc.Message); err != nil {
			return nil, err
		}
		out[inc.Key] = inc
	}
	return out, rows.Err()
}

func openIncidentTx(ctx context.Context, tx *sql.Tx, inc Incident, now time.Time) (notified bool, err error) {
	var id int64
	var severity string
	err = tx.QueryRowContext(ctx,
		`SELECT id, severity FROM alert_events WHERE source_key = ? AND resolved_at IS NULL ORDER BY id DESC LIMIT 1`, inc.Key,
	).Scan(&id, &severity)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO alert_events (source_key, severity, source, title, message, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			inc.Key, inc.Severity, inc.Source, inc.Title, inc.Message, now,
		); err != nil {
			return false, fmt.Errorf("open incident %q: %w", inc.Key, err)
		}
		return true, queueDeliveriesTx(ctx, tx, inc.Severity, inc.Title, inc.Message, now)
	case err != nil:
		return false, fmt.Errorf("look up incident %q: %w", inc.Key, err)
	}

	worse := inc.Severity == "critical" && severity != "critical"
	if _, err := tx.ExecContext(ctx,
		`UPDATE alert_events SET severity = ?, title = ?, message = ?,
		        acknowledged = CASE WHEN ? THEN 0 ELSE acknowledged END
		 WHERE id = ?`,
		inc.Severity, inc.Title, inc.Message, worse, id,
	); err != nil {
		return false, fmt.Errorf("update incident %q: %w", inc.Key, err)
	}
	if !worse {
		return false, nil
	}
	return true, queueDeliveriesTx(ctx, tx, inc.Severity, inc.Title, inc.Message, now)
}

func resolveIncidentTx(ctx context.Context, tx *sql.Tx, key, title, message string, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE alert_events SET resolved_at = ? WHERE source_key = ? AND resolved_at IS NULL`, now, key)
	if err != nil {
		return false, fmt.Errorf("resolve incident %q: %w", key, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	return true, queueDeliveriesTx(ctx, tx, "info", title, message, now)
}

func queueDeliveriesTx(ctx context.Context, tx *sql.Tx, severity, title, message string, now time.Time) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO alert_deliveries (webhook_id, severity, title, message, next_attempt_at, created_at)
		 SELECT id, ?, ?, ?, ?, ? FROM alert_webhooks WHERE enabled = 1`,
		severity, title, message, now, now,
	); err != nil {
		return fmt.Errorf("queue notifications: %w", err)
	}
	return nil
}

// AlertDelivery is one queued notification for one webhook.
type AlertDelivery struct {
	ID        int64
	Webhook   AlertWebhook
	Severity  string
	Title     string
	Message   string
	Attempts  int
	CreatedAt time.Time
}

// DueAlertDeliveries returns the oldest queued notification of each webhook, if it is due.
// Later ones wait behind it, so a recovery never arrives before the problem it ends.
func (s *Store) DueAlertDeliveries(ctx context.Context, now time.Time) ([]AlertDelivery, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT d.id, d.severity, d.title, d.message, d.attempts, d.created_at, w.id, w.name, w.kind, w.url, w.home_url
		 FROM alert_deliveries d JOIN alert_webhooks w ON w.id = d.webhook_id
		 WHERE d.id = (SELECT MIN(id) FROM alert_deliveries WHERE webhook_id = d.webhook_id)
		   AND d.next_attempt_at <= ?
		 ORDER BY d.id`, now.UTC())
	if err != nil {
		return nil, fmt.Errorf("list due notifications: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []AlertDelivery
	for rows.Next() {
		var d AlertDelivery
		if err := rows.Scan(&d.ID, &d.Severity, &d.Title, &d.Message, &d.Attempts, &d.CreatedAt,
			&d.Webhook.ID, &d.Webhook.Name, &d.Webhook.Kind, &d.Webhook.URL, &d.Webhook.HomeURL); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// FinishAlertDelivery removes d from the queue. A non-empty lastErr records that it was
// given up on rather than delivered. Then the decisions it held are told again.
func (s *Store) FinishAlertDelivery(ctx context.Context, d AlertDelivery, lastErr string) error {
	return s.incidentTx(ctx, func(tx *sql.Tx, _ time.Time) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM alert_deliveries WHERE id = ?`, d.ID); err != nil {
			return err
		}
		if lastErr != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM told_decisions WHERE delivery_id = ?`, d.ID); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE alert_webhooks SET last_error = ? WHERE id = ?`, lastErr, d.Webhook.ID)
		return err
	})
}

// RetryAlertDelivery keeps d queued until next and records why it failed.
func (s *Store) RetryAlertDelivery(ctx context.Context, d AlertDelivery, lastErr string, next time.Time) error {
	return s.incidentTx(ctx, func(tx *sql.Tx, _ time.Time) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE alert_deliveries SET attempts = attempts + 1, next_attempt_at = ? WHERE id = ?`, next.UTC(), d.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE alert_webhooks SET last_error = ? WHERE id = ?`, lastErr, d.Webhook.ID)
		return err
	})
}
