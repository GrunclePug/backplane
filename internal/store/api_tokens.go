package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Scopes of an API token. Neither can change anything.
const (
	ScopeRead    = "read"    // see what the API shows
	ScopePreview = "preview" // also check machines, and preview what arcus would change on them
)

// apiTokenPrefix makes a leaked token easy to recognize.
const apiTokenPrefix = "bp_"

// apiTokenTouchEvery limits how often using a token writes to the database.
const apiTokenTouchEvery = time.Minute

// maxAPITokenTTL is the longest a token can last.
const maxAPITokenTTL = 366 * 24 * time.Hour

var apiTokenName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,39}$`)

// APIToken is what is known about a token. The token itself is only returned when it is made.
type APIToken struct {
	ID         int64
	UserID     int64
	Name       string
	Scope      string
	ExpiresAt  time.Time
	LastUsedAt *time.Time
	CreatedAt  time.Time
}

// Allows reports whether the token may do what scope covers.
func (t APIToken) Allows(scope string) bool {
	return t.Scope == scope || t.Scope == ScopePreview && scope == ScopeRead
}

const tokenActorPrefix = "api:"

// Actor names the token in jobs, so that they never look like a click of its user.
func (t APIToken) Actor() string { return tokenActorPrefix + t.Name }

// IsTokenActor reports whether a job was started with an API token.
func IsTokenActor(actor string) bool { return strings.HasPrefix(actor, tokenActorPrefix) }

// byToken is IsTokenActor in SQL.
const byToken = `actor GLOB '` + tokenActorPrefix + `*'`

// keepTokenJobs is how many finished jobs of a kind each host keeps for API tokens.
const keepTokenJobs = 3

// RecentTokenJob returns the last job of a kind that an API token started on a host, if it is still
// queued or running, or has ended after since and the host is as it was then. Otherwise the error is
// ErrNotFound.
func (s *Store) RecentTokenJob(ctx context.Context, hostID int64, kind string, since time.Time) (FleetJob, error) {
	j, err := scanFleetJob(s.read.QueryRowContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.host_id = ? AND j.kind = ? AND j.`+byToken+` AND (j.status IN ('queued', 'running')
		   OR j.finished_at >= ? AND j.host_config_version = h.config_version AND j.host_mutation_seq = h.mutation_seq)
		 ORDER BY j.id DESC LIMIT 1`, hostID, kind, since.UTC()))
	if errors.Is(err, sql.ErrNoRows) {
		return FleetJob{}, ErrNotFound
	}
	if err != nil {
		return FleetJob{}, fmt.Errorf("find job of an api token: %w", err)
	}
	return j, nil
}

// TrimTokenJobs deletes all but the last finished jobs of a kind that API tokens started on a host, so
// that a script in a loop doesn't fill the database with plans, or the host's page with its jobs.
func (s *Store) TrimTokenJobs(ctx context.Context, hostID int64, kind string) error {
	const finished = `host_id = ? AND kind = ? AND ` + byToken + ` AND status NOT IN ('queued', 'running')`
	if _, err := s.write.ExecContext(ctx,
		`DELETE FROM fleet_jobs WHERE `+finished+`
		 AND id NOT IN (SELECT id FROM fleet_jobs WHERE `+finished+` ORDER BY id DESC LIMIT ?)`, hostID, kind, hostID, kind, keepTokenJobs,
	); err != nil {
		return fmt.Errorf("trim jobs of api tokens: %w", err)
	}
	return nil
}

// CreateAPIToken makes a token once credential confirms it, and returns the only copy of it.
func (s *Store) CreateAPIToken(ctx context.Context, userID int64, name, scope string, ttl time.Duration, credential string) (string, error) {
	if !apiTokenName.MatchString(name) {
		return "", errors.New("a name has up to 40 letters, digits, dots, dashes and underscores, and starts with a letter or digit")
	}
	if scope != ScopeRead && scope != ScopePreview {
		return "", fmt.Errorf("unknown scope %q", scope)
	}
	if ttl <= 0 || ttl > maxAPITokenTTL {
		return "", errors.New("a token lasts for up to a year")
	}
	raw, err := newOpaqueToken()
	if err != nil {
		return "", err
	}
	raw = apiTokenPrefix + raw
	err = s.withCredential(ctx, userID, credential, func(tx *sql.Tx) error {
		var taken bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM api_tokens WHERE user_id = ? AND name = ?)`, userID, name,
		).Scan(&taken); err != nil {
			return fmt.Errorf("look for api token: %w", err)
		}
		if taken {
			return fmt.Errorf("%w: there is already a token named %s", ErrConflict, name)
		}
		now := time.Now().UTC()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO api_tokens (user_id, name, token_hash, scope, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			userID, name, hashToken(raw), scope, now.Add(ttl), now,
		); err != nil {
			return fmt.Errorf("insert api token: %w", err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return raw, nil
}

const selectAPITokenCols = `id, user_id, name, scope, expires_at, last_used_at, created_at`

func scanAPIToken(sc scanner) (APIToken, error) {
	var t APIToken
	var used sql.NullTime
	if err := sc.Scan(&t.ID, &t.UserID, &t.Name, &t.Scope, &t.ExpiresAt, &used, &t.CreatedAt); err != nil {
		return APIToken{}, err
	}
	t.LastUsedAt = utcPtr(used)
	return t, nil
}

// UseAPIToken finds the token a request came with and notes that it was used. A token that is
// unknown, revoked or expired is ErrNotFound.
func (s *Store) UseAPIToken(ctx context.Context, raw string) (APIToken, error) {
	now := time.Now().UTC()
	t, err := scanAPIToken(s.read.QueryRowContext(ctx,
		`SELECT `+selectAPITokenCols+` FROM api_tokens WHERE token_hash = ? AND expires_at > ?`, hashToken(raw), now))
	if errors.Is(err, sql.ErrNoRows) {
		return APIToken{}, ErrNotFound
	}
	if err != nil {
		return APIToken{}, fmt.Errorf("query api token: %w", err)
	}
	if t.LastUsedAt == nil || now.Sub(*t.LastUsedAt) >= apiTokenTouchEvery {
		_, _ = s.write.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, now, t.ID) // reading goes on without it
	}
	return t, nil
}

// ListAPITokens returns the tokens of a user, expired ones included, by name.
func (s *Store) ListAPITokens(ctx context.Context, userID int64) ([]APIToken, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT `+selectAPITokenCols+` FROM api_tokens WHERE user_id = ? ORDER BY name`, userID)
	if err != nil {
		return nil, fmt.Errorf("list api tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []APIToken
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, fmt.Errorf("scan api token: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeAPIToken deletes a token of a user and returns its name.
func (s *Store) RevokeAPIToken(ctx context.Context, userID, id int64) (string, error) {
	var name string
	err := s.write.QueryRowContext(ctx, `DELETE FROM api_tokens WHERE id = ? AND user_id = ? RETURNING name`, id, userID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("revoke api token: %w", err)
	}
	return name, nil
}

// revokeAPITokensTx deletes all tokens of a user whose account may have been in other hands.
func revokeAPITokensTx(ctx context.Context, tx *sql.Tx, userID int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM api_tokens WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("revoke api tokens: %w", err)
	}
	return nil
}
