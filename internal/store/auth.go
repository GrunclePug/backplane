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
	pbkdf2Iterations    = 210_000
	pbkdf2KeyLen        = 32
	pbkdf2SaltLen       = 16
	loginChallengeTTL   = 5 * time.Minute
	enrollChallengeTTL  = 15 * time.Minute
	elevatedSessionTTL  = 15 * time.Minute
	maxChallengeAttempt = 5
	// dummyHash is verified when a username is not found so login latency stays constant.
	dummyHash = "pbkdf2-sha256$210000$000102030405060708090a0b0c0d0e0f$0000000000000000000000000000000000000000000000000000000000000000"
)

var (
	// ErrInvalidCredentials is returned when username/password authentication fails.
	ErrInvalidCredentials = errors.New("invalid credentials")
	// ErrTOTPRequired is returned when a user must enable TOTP 2FA before performing an action.
	ErrTOTPRequired = errors.New("two-factor authentication is required")
	// ErrTOTPInvalid is returned when a TOTP or recovery code is invalid or already used.
	ErrTOTPInvalid = errors.New("invalid verification code")
	// ErrChallengeExpired is returned when a 2FA login or enrollment challenge does not exist or expired.
	ErrChallengeExpired = errors.New("verification challenge expired")
	// ErrChallengeExhausted is returned when a 2FA challenge exceeded its attempt limit.
	ErrChallengeExhausted = errors.New("too many failed verification attempts")
	// ErrElevatedRequired is returned when an action requires an active elevated session.
	ErrElevatedRequired = errors.New("elevated session required")
	// ErrConflict is returned when an operation conflicts with current state (e.g. duplicate or running job).
	ErrConflict = errors.New("conflict")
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

// GetUserByID loads an administrator account by ID.
func (s *Store) GetUserByID(ctx context.Context, userID int64) (User, error) {
	var u User
	var totpEnabled int
	err := s.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash, totp_secret, totp_enabled, totp_last_step, created_at, updated_at
		 FROM users WHERE id = ?`,
		userID,
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.TOTPSecret, &totpEnabled, &u.TOTPLastStep, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("query user %d: %w", userID, err)
	}
	u.TOTPEnabled = totpEnabled != 0
	return u, nil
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
	var totpEnabled int
	err := s.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash, totp_secret, totp_enabled, totp_last_step, created_at, updated_at
		 FROM users WHERE username = ?`,
		strings.TrimSpace(username),
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.TOTPSecret, &totpEnabled, &u.TOTPLastStep, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		_ = VerifyPassword(password, dummyHash)
		return User{}, ErrInvalidCredentials
	}
	if err != nil {
		return User{}, fmt.Errorf("query user: %w", err)
	}
	u.TOTPEnabled = totpEnabled != 0
	if !VerifyPassword(password, u.PasswordHash) {
		return User{}, ErrInvalidCredentials
	}
	return u, nil
}

// BeginLogin verifies username+password outside a write transaction, then atomically re-verifies
// (id, password_hash, totp_enabled) inside BEGIN IMMEDIATE before issuing either a session
// (when TOTP is disabled) or a 5-minute login_2fa challenge (when TOTP is enabled).
func (s *Store) BeginLogin(ctx context.Context, username, password string, ttl time.Duration, userAgent, remoteAddr string) (LoginResult, error) {
	u, err := s.AuthenticateUser(ctx, username, password)
	if err != nil {
		return LoginResult{}, err
	}

	rawToken, err := newOpaqueToken()
	if err != nil {
		return LoginResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LoginResult{}, fmt.Errorf("begin login tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curHash string
	var curTOTPEnabled int
	err = tx.QueryRowContext(ctx,
		`SELECT password_hash, totp_enabled FROM users WHERE id = ?`,
		u.ID,
	).Scan(&curHash, &curTOTPEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return LoginResult{}, ErrInvalidCredentials
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("recheck user state: %w", err)
	}
	if curHash != u.PasswordHash || (curTOTPEnabled != 0) != u.TOTPEnabled {
		return LoginResult{}, ErrInvalidCredentials
	}

	now := time.Now().UTC()
	if !u.TOTPEnabled {
		_, _ = tx.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO sessions (token_hash, user_id, expires_at, user_agent, remote_addr) VALUES (?, ?, ?, ?, ?)`,
			hashToken(rawToken), u.ID, now.Add(ttl), userAgent, remoteAddr,
		); err != nil {
			return LoginResult{}, fmt.Errorf("insert session: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return LoginResult{}, fmt.Errorf("commit login session: %w", err)
		}
		return LoginResult{User: u, SessionToken: rawToken}, nil
	}

	_, _ = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE expires_at <= ?`, now)
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM auth_challenges WHERE user_id = ? AND purpose = 'login_2fa'`,
		u.ID,
	); err != nil {
		return LoginResult{}, fmt.Errorf("clear prior 2fa challenges: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO auth_challenges (token_hash, user_id, purpose, expires_at, remote_addr, user_agent)
		 VALUES (?, ?, 'login_2fa', ?, ?, ?)`,
		hashToken(rawToken), u.ID, now.Add(loginChallengeTTL), remoteAddr, userAgent,
	); err != nil {
		return LoginResult{}, fmt.Errorf("insert 2fa challenge: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return LoginResult{}, fmt.Errorf("commit 2fa challenge: %w", err)
	}
	return LoginResult{User: u, ChallengeToken: rawToken, Requires2FA: true}, nil
}

// PeekLoginChallenge loads an active, unexpired login_2fa challenge and its username.
func (s *Store) PeekLoginChallenge(ctx context.Context, rawChallenge string) (AuthChallenge, string, error) {
	if strings.TrimSpace(rawChallenge) == "" {
		return AuthChallenge{}, "", ErrChallengeExpired
	}
	var ch AuthChallenge
	var username string
	var sessHash sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT c.token_hash, c.user_id, c.session_token_hash, c.purpose, c.attempts, c.expires_at, c.remote_addr, c.user_agent, c.created_at, u.username
		 FROM auth_challenges c
		 JOIN users u ON u.id = c.user_id
		 WHERE c.token_hash = ? AND c.purpose = 'login_2fa'`,
		hashToken(rawChallenge),
	).Scan(&ch.TokenHash, &ch.UserID, &sessHash, &ch.Purpose, &ch.Attempts, &ch.ExpiresAt, &ch.RemoteAddr, &ch.UserAgent, &ch.CreatedAt, &username)
	if errors.Is(err, sql.ErrNoRows) {
		return AuthChallenge{}, "", ErrChallengeExpired
	}
	if err != nil {
		return AuthChallenge{}, "", fmt.Errorf("peek login challenge: %w", err)
	}
	ch.SessionTokenHash = sessHash.String
	if !ch.ExpiresAt.After(time.Now().UTC()) {
		return AuthChallenge{}, "", ErrChallengeExpired
	}
	if ch.Attempts >= maxChallengeAttempt {
		return AuthChallenge{}, "", ErrChallengeExhausted
	}
	return ch, username, nil
}

// CompleteLogin2FA atomically validates a login_2fa challenge with either a live TOTP code
// (advancing totp_last_step) or a single-use recovery code, deletes the challenge, and creates a session.
// Returns (user, rawSessionToken, method "totp"|"recovery", err).
func (s *Store) CompleteLogin2FA(ctx context.Context, rawChallenge, code string, ttl time.Duration, userAgent, remoteAddr string) (User, string, string, error) {
	if strings.TrimSpace(rawChallenge) == "" {
		return User{}, "", "", ErrChallengeExpired
	}
	rawSession, err := newOpaqueToken()
	if err != nil {
		return User{}, "", "", err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, "", "", fmt.Errorf("begin complete 2fa tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	chHash := hashToken(rawChallenge)
	var ch AuthChallenge
	err = tx.QueryRowContext(ctx,
		`SELECT token_hash, user_id, attempts, expires_at
		 FROM auth_challenges WHERE token_hash = ? AND purpose = 'login_2fa'`,
		chHash,
	).Scan(&ch.TokenHash, &ch.UserID, &ch.Attempts, &ch.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, "", "", ErrChallengeExpired
	}
	if err != nil {
		return User{}, "", "", fmt.Errorf("load login challenge: %w", err)
	}
	if !ch.ExpiresAt.After(now) {
		_, _ = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE token_hash = ?`, chHash)
		_ = tx.Commit()
		return User{}, "", "", ErrChallengeExpired
	}
	if ch.Attempts >= maxChallengeAttempt {
		_, _ = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE token_hash = ?`, chHash)
		_ = tx.Commit()
		return User{}, "", "", ErrChallengeExhausted
	}

	if _, err := tx.ExecContext(ctx, `UPDATE auth_challenges SET attempts = attempts + 1 WHERE token_hash = ?`, chHash); err != nil {
		return User{}, "", "", fmt.Errorf("increment challenge attempts: %w", err)
	}
	nextAttempts := ch.Attempts + 1

	var u User
	var totpEnabled int
	err = tx.QueryRowContext(ctx,
		`SELECT id, username, password_hash, totp_secret, totp_enabled, totp_last_step, created_at, updated_at
		 FROM users WHERE id = ?`,
		ch.UserID,
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.TOTPSecret, &totpEnabled, &u.TOTPLastStep, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) || totpEnabled == 0 {
		_, _ = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE token_hash = ?`, chHash)
		_ = tx.Commit()
		return User{}, "", "", ErrInvalidCredentials
	}
	if err != nil {
		return User{}, "", "", fmt.Errorf("load user for 2fa: %w", err)
	}
	u.TOTPEnabled = true

	method, err := verifyTOTPOrRecoveryTx(ctx, tx, u, code, now, true)
	if err != nil {
		if errors.Is(err, ErrTOTPInvalid) {
			if nextAttempts >= maxChallengeAttempt {
				_, _ = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE token_hash = ?`, chHash)
				if cErr := tx.Commit(); cErr != nil {
					return User{}, "", "", fmt.Errorf("commit exhausted challenge: %w", cErr)
				}
				return User{}, "", "", ErrChallengeExhausted
			}
			if cErr := tx.Commit(); cErr != nil {
				return User{}, "", "", fmt.Errorf("commit challenge attempt: %w", cErr)
			}
			return User{}, "", "", ErrTOTPInvalid
		}
		return User{}, "", "", err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE token_hash = ?`, chHash); err != nil {
		return User{}, "", "", fmt.Errorf("delete consumed login challenge: %w", err)
	}
	_, _ = tx.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, expires_at, user_agent, remote_addr) VALUES (?, ?, ?, ?, ?)`,
		hashToken(rawSession), u.ID, now.Add(ttl), userAgent, remoteAddr,
	); err != nil {
		return User{}, "", "", fmt.Errorf("insert session after 2fa: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return User{}, "", "", fmt.Errorf("commit 2fa login: %w", err)
	}
	return u, rawSession, method, nil
}

// StartTOTPEnrollment verifies currentPassword and stores a pending TOTP secret bound to the current session.
func (s *Store) StartTOTPEnrollment(ctx context.Context, userID int64, currentPassword, currentSessionRaw, remoteAddr, userAgent string) (string, error) {
	u, err := s.GetUserByID(ctx, userID)
	if err != nil {
		return "", err
	}
	if !VerifyPassword(currentPassword, u.PasswordHash) {
		return "", ErrInvalidCredentials
	}
	if u.TOTPEnabled {
		return "", ErrConflict
	}

	secret, err := GenerateTOTPSecret()
	if err != nil {
		return "", err
	}
	challengeTok, err := newOpaqueToken()
	if err != nil {
		return "", err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin enroll tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curHash string
	var curEnabled int
	if err := tx.QueryRowContext(ctx, `SELECT password_hash, totp_enabled FROM users WHERE id = ?`, userID).Scan(&curHash, &curEnabled); err != nil {
		return "", fmt.Errorf("recheck user for enrollment: %w", err)
	}
	if curHash != u.PasswordHash {
		return "", ErrInvalidCredentials
	}
	if curEnabled != 0 {
		return "", ErrConflict
	}

	now := time.Now().UTC()
	sessHash := hashToken(currentSessionRaw)
	var sessOK int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM sessions WHERE token_hash = ? AND user_id = ? AND expires_at > ?`,
		sessHash, userID, now,
	).Scan(&sessOK)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrInvalidCredentials
	}
	if err != nil {
		return "", fmt.Errorf("check session for enrollment: %w", err)
	}

	_, _ = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE expires_at <= ?`, now)
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE user_id = ? AND purpose = 'enroll_2fa'`, userID); err != nil {
		return "", fmt.Errorf("clear prior enrollment: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO auth_challenges (token_hash, user_id, session_token_hash, purpose, pending_secret, expires_at, remote_addr, user_agent)
		 VALUES (?, ?, ?, 'enroll_2fa', ?, ?, ?, ?)`,
		hashToken(challengeTok), userID, sessHash, secret, now.Add(enrollChallengeTTL), remoteAddr, userAgent,
	); err != nil {
		return "", fmt.Errorf("insert enrollment challenge: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit enrollment challenge: %w", err)
	}
	return secret, nil
}

// GetPendingTOTPEnrollment returns the active pending TOTP secret bound to currentSessionRaw, or "" if none.
func (s *Store) GetPendingTOTPEnrollment(ctx context.Context, userID int64, currentSessionRaw string) (string, error) {
	if currentSessionRaw == "" {
		return "", nil
	}
	var secret string
	err := s.db.QueryRowContext(ctx,
		`SELECT pending_secret FROM auth_challenges
		 WHERE user_id = ? AND session_token_hash = ? AND purpose = 'enroll_2fa'
		   AND expires_at > ? AND attempts < ?
		 ORDER BY created_at DESC LIMIT 1`,
		userID, hashToken(currentSessionRaw), time.Now().UTC(), maxChallengeAttempt,
	).Scan(&secret)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get pending totp enrollment: %w", err)
	}
	return secret, nil
}

// CancelTOTPEnrollment deletes any pending enroll_2fa challenge for the user's current session.
func (s *Store) CancelTOTPEnrollment(ctx context.Context, userID int64, currentSessionRaw string) error {
	if currentSessionRaw == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM auth_challenges WHERE user_id = ? AND session_token_hash = ? AND purpose = 'enroll_2fa'`,
		userID, hashToken(currentSessionRaw),
	)
	return err
}

// ConfirmTOTPEnrollment verifies a live TOTP code against the session's pending secret, enables TOTP,
// generates 8 recovery codes, revokes all other sessions, clears elevated_until, and rotates the current session.
func (s *Store) ConfirmTOTPEnrollment(ctx context.Context, userID int64, currentSessionRaw, code string, ttl time.Duration, userAgent, remoteAddr string) (string, []string, error) {
	plainCodes, codeHashes, err := GenerateRecoveryCodes(recoveryCodeCount)
	if err != nil {
		return "", nil, err
	}
	newSessionRaw, err := newOpaqueToken()
	if err != nil {
		return "", nil, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, fmt.Errorf("begin confirm enroll tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	oldSessHash := hashToken(currentSessionRaw)
	var chHash, pendingSecret string
	var attempts int
	var expiresAt time.Time
	err = tx.QueryRowContext(ctx,
		`SELECT token_hash, pending_secret, attempts, expires_at
		 FROM auth_challenges
		 WHERE user_id = ? AND session_token_hash = ? AND purpose = 'enroll_2fa'
		 ORDER BY created_at DESC LIMIT 1`,
		userID, oldSessHash,
	).Scan(&chHash, &pendingSecret, &attempts, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrChallengeExpired
	}
	if err != nil {
		return "", nil, fmt.Errorf("load enrollment challenge: %w", err)
	}
	if !expiresAt.After(now) {
		_, _ = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE token_hash = ?`, chHash)
		_ = tx.Commit()
		return "", nil, ErrChallengeExpired
	}
	if attempts >= maxChallengeAttempt {
		_, _ = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE token_hash = ?`, chHash)
		_ = tx.Commit()
		return "", nil, ErrChallengeExhausted
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth_challenges SET attempts = attempts + 1 WHERE token_hash = ?`, chHash); err != nil {
		return "", nil, fmt.Errorf("increment enrollment attempts: %w", err)
	}

	step, ok := VerifyTOTP(pendingSecret, code, now, 0)
	if !ok {
		if attempts+1 >= maxChallengeAttempt {
			_, _ = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE token_hash = ?`, chHash)
			if cErr := tx.Commit(); cErr != nil {
				return "", nil, fmt.Errorf("commit exhausted enroll challenge: %w", cErr)
			}
			return "", nil, ErrChallengeExhausted
		}
		if cErr := tx.Commit(); cErr != nil {
			return "", nil, fmt.Errorf("commit failed enroll attempt: %w", cErr)
		}
		return "", nil, ErrTOTPInvalid
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE users SET totp_secret = ?, totp_enabled = 1, totp_last_step = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND totp_enabled = 0`,
		pendingSecret, step, userID,
	)
	if err != nil {
		return "", nil, fmt.Errorf("enable totp: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", nil, ErrConflict
	}

	if err := replaceRecoveryCodesTx(ctx, tx, userID, codeHashes); err != nil {
		return "", nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE user_id = ?`, userID); err != nil {
		return "", nil, fmt.Errorf("clear auth challenges: %w", err)
	}
	if err := revokeOthersAndRotateSessionTx(ctx, tx, userID, oldSessHash, hashToken(newSessionRaw), now.Add(ttl), nil, userAgent, remoteAddr); err != nil {
		return "", nil, err
	}
	if err := tx.Commit(); err != nil {
		return "", nil, fmt.Errorf("commit totp enrollment: %w", err)
	}
	return newSessionRaw, plainCodes, nil
}

// DisableTOTP requires current password AND a live TOTP code (or single-use recovery code),
// disables 2FA, clears recovery codes and challenges, revokes all other sessions, clears elevated_until,
// and rotates the current session atomically.
func (s *Store) DisableTOTP(ctx context.Context, userID int64, currentSessionRaw, currentPassword, code string, ttl time.Duration, userAgent, remoteAddr string) (string, error) {
	u, err := s.GetUserByID(ctx, userID)
	if err != nil {
		return "", err
	}
	if !VerifyPassword(currentPassword, u.PasswordHash) {
		return "", ErrInvalidCredentials
	}
	if !u.TOTPEnabled {
		return "", ErrNotFound
	}
	newSessionRaw, err := newOpaqueToken()
	if err != nil {
		return "", err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin disable totp tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, userID)
	if err != nil {
		return "", err
	}
	if cur.PasswordHash != u.PasswordHash {
		return "", ErrInvalidCredentials
	}
	if !cur.TOTPEnabled {
		return "", ErrNotFound
	}
	now := time.Now().UTC()
	if _, err := verifyTOTPOrRecoveryTx(ctx, tx, cur, code, now, true); err != nil {
		return "", err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET totp_secret = '', totp_enabled = 0, totp_last_step = 0, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		userID,
	); err != nil {
		return "", fmt.Errorf("disable totp: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_recovery_codes WHERE user_id = ?`, userID); err != nil {
		return "", fmt.Errorf("delete recovery codes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE user_id = ?`, userID); err != nil {
		return "", fmt.Errorf("delete auth challenges: %w", err)
	}
	if err := revokeOthersAndRotateSessionTx(ctx, tx, userID, hashToken(currentSessionRaw), hashToken(newSessionRaw), now.Add(ttl), nil, userAgent, remoteAddr); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit disable totp: %w", err)
	}
	return newSessionRaw, nil
}

// RegenerateRecoveryCodes requires current password AND a live TOTP code (or single-use recovery code),
// replaces all recovery codes, revokes other sessions, clears elevated_until, and rotates the current session.
func (s *Store) RegenerateRecoveryCodes(ctx context.Context, userID int64, currentSessionRaw, currentPassword, code string, ttl time.Duration, userAgent, remoteAddr string) (string, []string, error) {
	u, err := s.GetUserByID(ctx, userID)
	if err != nil {
		return "", nil, err
	}
	if !VerifyPassword(currentPassword, u.PasswordHash) {
		return "", nil, ErrInvalidCredentials
	}
	if !u.TOTPEnabled {
		return "", nil, ErrTOTPRequired
	}
	plainCodes, codeHashes, err := GenerateRecoveryCodes(recoveryCodeCount)
	if err != nil {
		return "", nil, err
	}
	newSessionRaw, err := newOpaqueToken()
	if err != nil {
		return "", nil, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, fmt.Errorf("begin regenerate recovery codes tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, userID)
	if err != nil {
		return "", nil, err
	}
	if cur.PasswordHash != u.PasswordHash {
		return "", nil, ErrInvalidCredentials
	}
	if !cur.TOTPEnabled {
		return "", nil, ErrTOTPRequired
	}
	now := time.Now().UTC()
	if _, err := verifyTOTPOrRecoveryTx(ctx, tx, cur, code, now, true); err != nil {
		return "", nil, err
	}

	if err := replaceRecoveryCodesTx(ctx, tx, userID, codeHashes); err != nil {
		return "", nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE user_id = ?`, userID); err != nil {
		return "", nil, fmt.Errorf("clear auth challenges: %w", err)
	}
	if err := revokeOthersAndRotateSessionTx(ctx, tx, userID, hashToken(currentSessionRaw), hashToken(newSessionRaw), now.Add(ttl), nil, userAgent, remoteAddr); err != nil {
		return "", nil, err
	}
	if err := tx.Commit(); err != nil {
		return "", nil, fmt.Errorf("commit regenerate recovery codes: %w", err)
	}
	return newSessionRaw, plainCodes, nil
}

// UpdatePassword updates the password hash and revokes all sessions and pending auth challenges atomically.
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
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("revoke auth challenges: %w", err)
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
	newHash, err := HashPassword(newPassword)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin change password tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curHash string
	if err := tx.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, userID).Scan(&curHash); err != nil {
		return fmt.Errorf("recheck user hash: %w", err)
	}
	if curHash != storedHash {
		return ErrInvalidCredentials
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET password_hash = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		newHash, userID,
	); err != nil {
		return fmt.Errorf("update password: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("revoke auth challenges: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("revoke sessions: %w", err)
	}
	return tx.Commit()
}

// ChangePasswordAndRotate atomically verifies currentPassword, updates the password hash,
// clears pending auth challenges, revokes all other sessions, clears elevated_until,
// and rotates the current session token.
func (s *Store) ChangePasswordAndRotate(ctx context.Context, userID int64, currentSessionRaw, currentPassword, newPassword string, ttl time.Duration, userAgent, remoteAddr string) (string, error) {
	u, err := s.GetUserByID(ctx, userID)
	if err != nil {
		return "", err
	}
	if !VerifyPassword(currentPassword, u.PasswordHash) {
		return "", ErrInvalidCredentials
	}
	newHash, err := HashPassword(newPassword)
	if err != nil {
		return "", err
	}
	newSessionRaw, err := newOpaqueToken()
	if err != nil {
		return "", err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin change password rotate tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curHash string
	if err := tx.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, userID).Scan(&curHash); err != nil {
		return "", fmt.Errorf("recheck password hash: %w", err)
	}
	if curHash != u.PasswordHash {
		return "", ErrInvalidCredentials
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET password_hash = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		newHash, userID,
	); err != nil {
		return "", fmt.Errorf("update password: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE user_id = ?`, userID); err != nil {
		return "", fmt.Errorf("clear auth challenges: %w", err)
	}
	now := time.Now().UTC()
	if err := revokeOthersAndRotateSessionTx(ctx, tx, userID, hashToken(currentSessionRaw), hashToken(newSessionRaw), now.Add(ttl), nil, userAgent, remoteAddr); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit change password rotate: %w", err)
	}
	return newSessionRaw, nil
}

// ElevateSession re-authenticates the user (password + live TOTP when TOTP is enabled; password otherwise),
// rotates the current session token (preserving cascaded auth_challenges and rewriting queued fleet_jobs),
// and grants a 15-minute elevated-action window.
func (s *Store) ElevateSession(ctx context.Context, userID int64, currentSessionRaw, password, totpCode string, ttl time.Duration, userAgent, remoteAddr string) (string, time.Time, error) {
	u, err := s.GetUserByID(ctx, userID)
	if err != nil {
		return "", time.Time{}, err
	}
	if !VerifyPassword(password, u.PasswordHash) {
		return "", time.Time{}, ErrInvalidCredentials
	}
	newSessionRaw, err := newOpaqueToken()
	if err != nil {
		return "", time.Time{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("begin elevate tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, userID)
	if err != nil {
		return "", time.Time{}, err
	}
	if cur.PasswordHash != u.PasswordHash {
		return "", time.Time{}, ErrInvalidCredentials
	}

	now := time.Now().UTC()
	if cur.TOTPEnabled {
		if _, err := verifyTOTPOrRecoveryTx(ctx, tx, cur, totpCode, now, false); err != nil {
			return "", time.Time{}, err
		}
	}

	oldSessHash := hashToken(currentSessionRaw)
	newSessHash := hashToken(newSessionRaw)
	elevatedUntil := now.Add(elevatedSessionTTL)

	res, err := tx.ExecContext(ctx,
		`UPDATE sessions
		 SET token_hash = ?, elevated_until = ?, expires_at = ?, user_agent = ?, remote_addr = ?
		 WHERE token_hash = ? AND user_id = ? AND expires_at > ?`,
		newSessHash, elevatedUntil, now.Add(ttl), userAgent, remoteAddr, oldSessHash, userID, now,
	)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("rotate elevated session: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", time.Time{}, ErrNotFound
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE fleet_jobs SET session_token_hash = ? WHERE session_token_hash = ? AND status = 'queued'`,
		newSessHash, oldSessHash,
	); err != nil {
		return "", time.Time{}, fmt.Errorf("rewrite queued fleet jobs session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", time.Time{}, fmt.Errorf("commit elevate session: %w", err)
	}
	return newSessionRaw, elevatedUntil, nil
}

// LockSession immediately clears elevated_until on the current session.
// Returns (true, nil) when the session row was found and updated, or (false, nil) if the token was stale/rotated.
func (s *Store) LockSession(ctx context.Context, currentSessionRaw string) (bool, error) {
	if currentSessionRaw == "" {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET elevated_until = NULL WHERE token_hash = ? AND expires_at > ?`,
		hashToken(currentSessionRaw), time.Now().UTC(),
	)
	if err != nil {
		return false, fmt.Errorf("lock session: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ListUserSessions returns all unexpired sessions for userID, marking the current session.
func (s *Store) ListUserSessions(ctx context.Context, userID int64, currentSessionRaw string) ([]Session, error) {
	now := time.Now().UTC()
	curHash := ""
	if currentSessionRaw != "" {
		curHash = hashToken(currentSessionRaw)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.token_hash, s.user_id, u.username, u.totp_enabled, s.elevated_until, s.expires_at, s.created_at, s.user_agent, s.remote_addr
		 FROM sessions s
		 JOIN users u ON u.id = s.user_id
		 WHERE s.user_id = ? AND s.expires_at > ?
		 ORDER BY s.created_at DESC`,
		userID, now,
	)
	if err != nil {
		return nil, fmt.Errorf("list user sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Session
	for rows.Next() {
		var sess Session
		var totpEnabled int
		var elev sql.NullTime
		if err := rows.Scan(&sess.TokenHash, &sess.UserID, &sess.Username, &totpEnabled, &elev, &sess.ExpiresAt, &sess.CreatedAt, &sess.UserAgent, &sess.RemoteAddr); err != nil {
			return nil, fmt.Errorf("scan user session: %w", err)
		}
		sess.TOTPEnabled = totpEnabled != 0
		if elev.Valid {
			t := elev.Time.UTC()
			sess.ElevatedUntil = &t
		}
		sess.IsCurrent = curHash != "" && sess.TokenHash == curHash
		out = append(out, sess)
	}
	return out, rows.Err()
}

// RevokeUserSession deletes a single session owned by userID.
func (s *Store) RevokeUserSession(ctx context.Context, userID int64, targetTokenHash string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ? AND user_id = ?`, targetTokenHash, userID)
	if err != nil {
		return false, fmt.Errorf("revoke session: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// RevokeOtherSessions deletes every session belonging to userID except currentSessionRaw.
func (s *Store) RevokeOtherSessions(ctx context.Context, userID int64, currentSessionRaw string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?`,
		userID, hashToken(currentSessionRaw),
	)
	if err != nil {
		return 0, fmt.Errorf("revoke other sessions: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// CountUnusedRecoveryCodes returns how many unused single-use recovery codes remain for userID.
func (s *Store) CountUnusedRecoveryCodes(ctx context.Context, userID int64) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM user_recovery_codes WHERE user_id = ? AND used_at IS NULL`,
		userID,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("count recovery codes: %w", err)
	}
	return n, nil
}

// ResetUser2FA disables TOTP 2FA and revokes all recovery codes, challenges, and sessions for username.
// Intended for local CLI lockout recovery (-reset-2fa <username>).
func (s *Store) ResetUser2FA(ctx context.Context, username string) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return errors.New("username is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin reset 2fa tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var userID int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE username = ?`, username).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("find user %q: %w", username, err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET totp_secret = '', totp_enabled = 0, totp_last_step = 0, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		userID,
	); err != nil {
		return fmt.Errorf("clear totp: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_recovery_codes WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("clear recovery codes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("clear auth challenges: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("clear sessions: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audit_log (actor, action, target_type, target_name, detail, status)
		 VALUES ('cli', 'reset_2fa', 'user', ?, '2FA disabled and all sessions revoked via -reset-2fa', 'ok')`,
		username,
	); err != nil {
		return fmt.Errorf("audit reset 2fa: %w", err)
	}
	return tx.Commit()
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func newOpaqueToken() (string, error) {
	rawBytes := make([]byte, 32)
	if _, err := rand.Read(rawBytes); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return hex.EncodeToString(rawBytes), nil
}

// CreateSession generates an opaque random token, stores its SHA-256 hash, and returns the raw token.
func (s *Store) CreateSession(ctx context.Context, userID int64, ttl time.Duration, userAgent, remoteAddr string) (string, error) {
	raw, err := newOpaqueToken()
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	expires := now.Add(ttl)

	_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now)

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
	return s.GetSessionByHash(ctx, hashToken(rawToken))
}

// GetSessionByHash resolves a stored SHA-256 session token hash to an active Session.
func (s *Store) GetSessionByHash(ctx context.Context, tokenHash string) (Session, error) {
	if tokenHash == "" {
		return Session{}, ErrNotFound
	}
	var sess Session
	var totpEnabled int
	var elev sql.NullTime
	err := s.db.QueryRowContext(ctx,
		`SELECT s.token_hash, s.user_id, u.username, u.totp_enabled, s.elevated_until, s.expires_at, s.created_at, s.user_agent, s.remote_addr
		 FROM sessions s
		 JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = ? AND s.expires_at > ?`,
		tokenHash, time.Now().UTC(),
	).Scan(&sess.TokenHash, &sess.UserID, &sess.Username, &totpEnabled, &elev, &sess.ExpiresAt, &sess.CreatedAt, &sess.UserAgent, &sess.RemoteAddr)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("query session: %w", err)
	}
	sess.TOTPEnabled = totpEnabled != 0
	if elev.Valid {
		t := elev.Time.UTC()
		sess.ElevatedUntil = &t
	}
	return sess, nil
}

// IsSessionValid reports whether tokenHash still corresponds to an active, unexpired session.
func (s *Store) IsSessionValid(ctx context.Context, tokenHash string) (bool, error) {
	if tokenHash == "" {
		return false, nil
	}
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM sessions WHERE token_hash = ? AND expires_at > ?`,
		tokenHash, time.Now().UTC(),
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check session valid: %w", err)
	}
	return true, nil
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

func loadUserTx(ctx context.Context, tx *sql.Tx, userID int64) (User, error) {
	var u User
	var totpEnabled int
	err := tx.QueryRowContext(ctx,
		`SELECT id, username, password_hash, totp_secret, totp_enabled, totp_last_step, created_at, updated_at
		 FROM users WHERE id = ?`,
		userID,
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.TOTPSecret, &totpEnabled, &u.TOTPLastStep, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("load user tx: %w", err)
	}
	u.TOTPEnabled = totpEnabled != 0
	return u, nil
}

func verifyTOTPOrRecoveryTx(ctx context.Context, tx *sql.Tx, u User, code string, now time.Time, allowRecovery bool) (string, error) {
	if step, ok := VerifyTOTP(u.TOTPSecret, code, now, u.TOTPLastStep); ok {
		res, err := tx.ExecContext(ctx,
			`UPDATE users SET totp_last_step = ? WHERE id = ? AND totp_last_step < ?`,
			step, u.ID, step,
		)
		if err != nil {
			return "", fmt.Errorf("advance totp step: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return "totp", nil
		}
		return "", ErrTOTPInvalid
	}
	if allowRecovery && len(NormalizeRecoveryCode(code)) >= 12 {
		res, err := tx.ExecContext(ctx,
			`UPDATE user_recovery_codes SET used_at = ? WHERE user_id = ? AND code_hash = ? AND used_at IS NULL`,
			now, u.ID, HashRecoveryCode(code),
		)
		if err != nil {
			return "", fmt.Errorf("consume recovery code: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return "recovery", nil
		}
	}
	return "", ErrTOTPInvalid
}

func replaceRecoveryCodesTx(ctx context.Context, tx *sql.Tx, userID int64, hashes []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_recovery_codes WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("delete old recovery codes: %w", err)
	}
	for _, h := range hashes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_recovery_codes (user_id, code_hash) VALUES (?, ?)`, userID, h); err != nil {
			return fmt.Errorf("insert recovery code: %w", err)
		}
	}
	return nil
}

func revokeOthersAndRotateSessionTx(ctx context.Context, tx *sql.Tx, userID int64, oldSessHash, newSessHash string, expiresAt time.Time, elevatedUntil *time.Time, userAgent, remoteAddr string) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?`,
		userID, oldSessHash,
	); err != nil {
		return fmt.Errorf("revoke other sessions: %w", err)
	}
	var elev any
	if elevatedUntil != nil {
		elev = *elevatedUntil
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE sessions
		 SET token_hash = ?, elevated_until = ?, expires_at = ?, user_agent = ?, remote_addr = ?
		 WHERE token_hash = ? AND user_id = ?`,
		newSessHash, elev, expiresAt, userAgent, remoteAddr, oldSessHash, userID,
	)
	if err != nil {
		return fmt.Errorf("rotate current session: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE fleet_jobs SET session_token_hash = ? WHERE session_token_hash = ? AND status = 'queued'`,
		newSessHash, oldSessHash,
	); err != nil {
		return fmt.Errorf("rewrite queued fleet jobs session: %w", err)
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
