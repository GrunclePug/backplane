package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// toldFor is how long a decision counts as told while nobody can see whether it is still open.
const toldFor = 30 * 24 * time.Hour

// Decision is something the home page asks for, the way the daily message tells it.
type Decision struct {
	Key    string // stays the same as long as it's the same decision
	Source string // the machine or integration it comes from
	Text   string
	Known  bool // an alert has said it already, so it only counts as told
}

// TellDecisions queues a notification for every webhook that hasn't heard of some of these decisions, and
// marks the night as done. message puts the new ones into words. A decision that is gone is forgotten, so
// that it's told again if it comes back, but only when its source is settled: known well enough to tell.
func (s *Store) TellDecisions(ctx context.Context, night time.Time, open []Decision, settled func(source string) bool, message func(texts []string) (title, text string)) (queued int, err error) {
	hooks, err := s.ListAlertWebhooks(ctx)
	if err != nil {
		return 0, err
	}
	err = s.incidentTx(ctx, func(tx *sql.Tx, now time.Time) error {
		for _, h := range hooks {
			if !h.Enabled || !h.ToldAt.Before(night) {
				continue
			}
			told, err := toldDecisionsTx(ctx, tx, h.ID)
			if err != nil {
				return err
			}
			var texts []string
			var fresh []Decision
			for _, d := range open {
				if _, ok := told[d.Key]; ok {
					if _, err := tx.ExecContext(ctx, `UPDATE told_decisions SET seen_at = ? WHERE webhook_id = ? AND key = ?`, now, h.ID, d.Key); err != nil {
						return fmt.Errorf("see decision again: %w", err)
					}
					delete(told, d.Key)
					continue
				}
				fresh = append(fresh, d)
				if !d.Known {
					texts = append(texts, d.Text)
				}
			}
			for key, t := range told {
				if !settled(t.source) && now.Sub(t.seenAt) < toldFor {
					continue
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM told_decisions WHERE webhook_id = ? AND key = ?`, h.ID, key); err != nil {
					return fmt.Errorf("forget decision: %w", err)
				}
			}
			var delivery int64
			if len(texts) > 0 {
				title, text := message(texts)
				res, err := tx.ExecContext(ctx,
					`INSERT INTO alert_deliveries (webhook_id, severity, title, message, next_attempt_at, created_at) VALUES (?, 'info', ?, ?, ?, ?)`,
					h.ID, title, text, now, now)
				if err != nil {
					return fmt.Errorf("queue decisions: %w", err)
				}
				if delivery, err = res.LastInsertId(); err != nil {
					return err
				}
				queued++
			}
			for _, d := range fresh {
				id := delivery
				if d.Known {
					id = 0
				}
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO told_decisions (webhook_id, key, source, delivery_id, seen_at) VALUES (?, ?, ?, ?, ?)
					 ON CONFLICT (webhook_id, key) DO NOTHING`, h.ID, d.Key, d.Source, id, now); err != nil {
					return fmt.Errorf("record told decision: %w", err)
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE alert_webhooks SET told_at = ? WHERE id = ?`, night.UTC(), h.ID); err != nil {
				return fmt.Errorf("record told night: %w", err)
			}
		}
		return nil
	})
	return queued, err
}

type toldDecision struct {
	source string
	seenAt time.Time
}

func toldDecisionsTx(ctx context.Context, tx *sql.Tx, webhookID int64) (map[string]toldDecision, error) {
	rows, err := tx.QueryContext(ctx, `SELECT key, source, seen_at FROM told_decisions WHERE webhook_id = ?`, webhookID)
	if err != nil {
		return nil, fmt.Errorf("list told decisions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]toldDecision{}
	for rows.Next() {
		var key string
		var t toldDecision
		if err := rows.Scan(&key, &t.source, &t.seenAt); err != nil {
			return nil, err
		}
		out[key] = t
	}
	return out, rows.Err()
}
