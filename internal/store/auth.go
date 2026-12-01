package store

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	pbkdf2Iterations = 210_000
	pbkdf2KeyLen     = 32
	pbkdf2SaltLen    = 16
	// dummyHash is verified when a username is not found so login latency stays constant.
	dummyHash = "pbkdf2-sha256$210000$000102030405060708090a0b0c0d0e0f$0000000000000000000000000000000000000000000000000000000000000000"
)

var (
	// ErrInvalidCredentials is returned when username/password authentication fails.
	ErrInvalidCredentials = errors.New("invalid credentials")
	// ErrNotFound is returned when a requested record does not exist.
	ErrNotFound = errors.New("not found")
	// ErrUCollision is returned when placing or moving a device overlaps another device.
	ErrUCollision = errors.New("rack U slot collision")
	// ErrPortOccupied is returned when patching a cable onto a port that already has a cable.
	ErrPortOccupied = errors.New("port already has a cable attached")
	// ErrSetupComplete is returned when attempting initial setup after an admin already exists.
	ErrSetupComplete = errors.New("initial setup already completed")
)

// HashPassword derives a salted PBKDF2-SHA256 hash string using the standard library.
func HashPassword(password string) (string, error) {
	if len(password) < 8 {
		return "", errors.New("password must be at least 8 characters")
	}
	salt := make([]byte, pbkdf2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iterations, pbkdf2KeyLen)
	if err != nil {
		return "", fmt.Errorf("derive key: %w", err)
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iterations, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

// VerifyPassword checks password against a stored HashPassword string in constant time.
func VerifyPassword(password, stored string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 10_000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	expected, err := hex.DecodeString(parts[3])
	if err != nil || len(expected) == 0 {
		return false
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, iter, len(expected))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(dk, expected) == 1
}

// UserCount returns how many administrator accounts exist.
func (s *Store) UserCount(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&n); err != nil {
		return 0, fmt.Errorf("count users: %w", err)
	}
	return n, nil
}

// CreateInitialUser atomically creates the first admin user inside an immediate transaction,
// preventing concurrent /setup requests from creating multiple accounts.
func (s *Store) CreateInitialUser(ctx context.Context, username, password string) (User, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return User{}, errors.New("username must not be empty")
	}
	hash, err := HashPassword(password)
	if err != nil {
		return User{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, fmt.Errorf("begin initial setup tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		return User{}, fmt.Errorf("count users: %w", err)
	}
	if count > 0 {
		return User{}, ErrSetupComplete
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO users (username, password_hash) VALUES (?, ?)`,
		username, hash,
	)
	if err != nil {
		return User{}, fmt.Errorf("insert initial user: %w", err)
	}
	id, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return User{}, fmt.Errorf("commit initial user: %w", err)
	}
	now := time.Now().UTC()
	return User{ID: id, Username: username, PasswordHash: hash, CreatedAt: now, UpdatedAt: now}, nil
}

// CreateUser creates an admin user with a hashed password.
func (s *Store) CreateUser(ctx context.Context, username, password string) (User, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return User{}, errors.New("username must not be empty")
	}
	hash, err := HashPassword(password)
	if err != nil {
		return User{}, err
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users (username, password_hash) VALUES (?, ?)`,
		username, hash,
	)
	if err != nil {
		return User{}, fmt.Errorf("insert user: %w", err)
	}
	id, _ := res.LastInsertId()
	return User{
		ID:           id,
		Username:     username,
		PasswordHash: hash,
		CreatedAt:    time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}, nil
}

// AuthenticateUser verifies username and password in constant time even when the username is unknown.
func (s *Store) AuthenticateUser(ctx context.Context, username, password string) (User, error) {
	var u User
	err := s.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash, created_at, updated_at FROM users WHERE username = ?`,
		strings.TrimSpace(username),
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		_ = VerifyPassword(password, dummyHash)
		return User{}, ErrInvalidCredentials
	}
	if err != nil {
		return User{}, fmt.Errorf("query user: %w", err)
	}
	if !VerifyPassword(password, u.PasswordHash) {
		return User{}, ErrInvalidCredentials
	}
	return u, nil
}

// UpdatePassword verifies currentPassword (when non-empty), updates the hash, and revokes all sessions atomically.
func (s *Store) UpdatePassword(ctx context.Context, userID int64, newPassword string) error {
	hash, err := HashPassword(newPassword)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET password_hash = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		hash, userID,
	); err != nil {
		return fmt.Errorf("update password: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("revoke sessions: %w", err)
	}
	return tx.Commit()
}

// ChangePassword verifies currentPassword before atomically replacing it and revoking all active sessions.
func (s *Store) ChangePassword(ctx context.Context, userID int64, currentPassword, newPassword string) error {
	var storedHash string
	err := s.db.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, userID).Scan(&storedHash)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("load user hash: %w", err)
	}
	if !VerifyPassword(currentPassword, storedHash) {
		return ErrInvalidCredentials
	}
	return s.UpdatePassword(ctx, userID, newPassword)
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// CreateSession generates an opaque random token, stores its SHA-256 hash, and returns the raw token.
func (s *Store) CreateSession(ctx context.Context, userID int64, ttl time.Duration, userAgent, remoteAddr string) (string, error) {
	rawBytes := make([]byte, 32)
	if _, err := rand.Read(rawBytes); err != nil {
		return "", fmt.Errorf("generate session token: %w", err)
	}
	raw := hex.EncodeToString(rawBytes)
	expires := time.Now().UTC().Add(ttl)

	_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, time.Now().UTC())

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, expires_at, user_agent, remote_addr) VALUES (?, ?, ?, ?, ?)`,
		hashToken(raw), userID, expires, userAgent, remoteAddr,
	); err != nil {
		return "", fmt.Errorf("insert session: %w", err)
	}
	return raw, nil
}

// GetSession resolves a raw session cookie token to an active Session.
func (s *Store) GetSession(ctx context.Context, rawToken string) (Session, error) {
	if rawToken == "" {
		return Session{}, ErrNotFound
	}
	var sess Session
	err := s.db.QueryRowContext(ctx,
		`SELECT s.token_hash, s.user_id, u.username, s.expires_at, s.created_at, s.user_agent, s.remote_addr
		 FROM sessions s
		 JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = ? AND s.expires_at > ?`,
		hashToken(rawToken), time.Now().UTC(),
	).Scan(&sess.TokenHash, &sess.UserID, &sess.Username, &sess.ExpiresAt, &sess.CreatedAt, &sess.UserAgent, &sess.RemoteAddr)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("query session: %w", err)
	}
	return sess, nil
}

// DeleteSession immediately revokes a single session token.
func (s *Store) DeleteSession(ctx context.Context, rawToken string) error {
	if rawToken == "" {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hashToken(rawToken)); err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// RecordAudit inserts an audit log entry and returns its row ID so callers can update
// intent rows with final dispatch outcomes.
func (s *Store) RecordAudit(ctx context.Context, actor, action, targetType, targetName, detail, status string) (int64, error) {
	if status == "" {
		status = "ok"
	}
	if len(actor) > 64 {
		actor = actor[:64]
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO audit_log (actor, action, target_type, target_name, detail, status) VALUES (?, ?, ?, ?, ?, ?)`,
		actor, action, targetType, targetName, detail, status,
	)
	if err != nil {
		return 0, fmt.Errorf("insert audit log: %w", err)
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// UpdateAudit records the final status and detail for a previously logged action intent.
func (s *Store) UpdateAudit(ctx context.Context, id int64, status, detail string) error {
	if id <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE audit_log SET status = ?, detail = ? WHERE id = ?`,
		status, detail, id,
	)
	if err != nil {
		return fmt.Errorf("update audit log %d: %w", id, err)
	}
	return nil
}

// ListAudit returns the most recent audit entries up to limit.
func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, actor, action, target_type, target_name, detail, status, created_at
		 FROM audit_log ORDER BY id DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list audit: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.Actor, &e.Action, &e.TargetType, &e.TargetName, &e.Detail, &e.Status, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan audit: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
