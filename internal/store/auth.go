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
	maxChallengeAttempt = 5
	activityTouchWindow = 30 * time.Second
	// dummyHash is verified when a username is not found so login latency stays constant.
	dummyHash = "pbkdf2-sha256$210000$000102030405060708090a0b0c0d0e0f$0000000000000000000000000000000000000000000000000000000000000000"
)

var (
	// ErrInvalidCredentials is returned when username/password/PIN verification fails.
	ErrInvalidCredentials = errors.New("invalid credentials")
	// ErrTOTPRequired is returned when an action requires a TOTP 2FA verification code.
	ErrTOTPRequired = errors.New("two-factor verification code required")
	// ErrTOTPNotConfigured is returned when toggling or removing 2FA without an enrolled secret.
	ErrTOTPNotConfigured = errors.New("two-factor authentication is not set up")
	// ErrTOTPInvalid is returned when a TOTP or recovery code is invalid or already used.
	ErrTOTPInvalid = errors.New("invalid verification code")
	// ErrChallengeExpired is returned when a 2FA login or enrollment challenge does not exist or expired.
	ErrChallengeExpired = errors.New("verification challenge expired")
	// ErrChallengeExhausted is returned when a 2FA challenge exceeded its attempt limit.
	ErrChallengeExhausted = errors.New("too many failed verification attempts")
	// ErrSessionLocked is returned when an operation requires an unlocked session.
	ErrSessionLocked = errors.New("session is locked")
	// ErrPINLockedOut is returned after too many failed PIN unlock attempts; password or 2FA is required.
	ErrPINLockedOut = errors.New("too many failed PIN attempts; unlock with password or 2FA")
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
	return derivePBKDF2Hash(password)
}

// ValidatePINFormat validates a 4 to 8 ASCII digit quick-unlock PIN.
func ValidatePINFormat(pin string) error {
	if len(pin) < 4 || len(pin) > 8 {
		return errors.New("PIN must be 4 to 8 digits")
	}
	for i := range len(pin) {
		if pin[i] < '0' || pin[i] > '9' {
			return errors.New("PIN must contain digits 0-9 only")
		}
	}
	return nil
}

// HashPIN derives a salted PBKDF2-SHA256 hash for a 4 to 8 digit quick-unlock PIN.
func HashPIN(pin string) (string, error) {
	if err := ValidatePINFormat(pin); err != nil {
		return "", err
	}
	return derivePBKDF2Hash(pin)
}

func derivePBKDF2Hash(secret string) (string, error) {
	salt := make([]byte, pbkdf2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	dk, err := pbkdf2.Key(sha256.New, secret, salt, pbkdf2Iterations, pbkdf2KeyLen)
	if err != nil {
		return "", fmt.Errorf("derive key: %w", err)
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iterations, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

// VerifyPassword checks password or PIN against a stored PBKDF2-SHA256 hash string in constant time.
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

const selectUserCols = `
	id, username, password_hash, totp_secret, totp_configured, totp_enabled, totp_last_step,
	totp_on_login, totp_on_unlock, totp_on_fleet, totp_on_sensitive,
	pin_hash, pin_len, idle_lock_minutes, created_at, updated_at`

func scanUser(scanner interface{ Scan(...any) error }) (User, error) {
	var u User
	var totpCfg, totpEn, onLogin, onUnlock, onFleet, onSens int
	if err := scanner.Scan(
		&u.ID, &u.Username, &u.PasswordHash, &u.TOTPSecret, &totpCfg, &totpEn, &u.TOTPLastStep,
		&onLogin, &onUnlock, &onFleet, &onSens,
		&u.PINHash, &u.PINLen, &u.IdleLockMinutes, &u.CreatedAt, &u.UpdatedAt,
	); err != nil {
		return User{}, err
	}
	u.TOTPConfigured = totpCfg != 0 || u.TOTPSecret != ""
	u.TOTPEnabled = totpEn != 0 && u.TOTPConfigured
	u.TOTPOnLogin = onLogin != 0
	u.TOTPOnUnlock = onUnlock != 0
	u.TOTPOnFleet = onFleet != 0
	u.TOTPOnSensitive = onSens != 0
	return u, nil
}

const selectSessionCols = `
	s.token_hash, s.user_id, u.username,
	u.totp_configured, u.totp_enabled, u.totp_secret,
	u.totp_on_login, u.totp_on_unlock, u.totp_on_fleet, u.totp_on_sensitive,
	u.pin_hash, u.pin_len, u.idle_lock_minutes,
	s.last_activity_at, s.locked_at, s.pin_failed_attempts,
	s.expires_at, s.created_at, s.user_agent, s.remote_addr`

func scanSession(scanner interface{ Scan(...any) error }) (Session, error) {
	var sess Session
	var totpCfg, totpEn, onLogin, onUnlock, onFleet, onSens int
	var totpSecret, pinHash string
	var lastAct, lockedAt sql.NullTime
	if err := scanner.Scan(
		&sess.TokenHash, &sess.UserID, &sess.Username,
		&totpCfg, &totpEn, &totpSecret,
		&onLogin, &onUnlock, &onFleet, &onSens,
		&pinHash, &sess.PINLen, &sess.IdleLockMinutes,
		&lastAct, &lockedAt, &sess.PINFailedAttempts,
		&sess.ExpiresAt, &sess.CreatedAt, &sess.UserAgent, &sess.RemoteAddr,
	); err != nil {
		return Session{}, err
	}
	sess.TOTPConfigured = totpCfg != 0 || totpSecret != ""
	sess.TOTPEnabled = totpEn != 0 && sess.TOTPConfigured
	sess.TOTPOnLogin = onLogin != 0
	sess.TOTPOnUnlock = onUnlock != 0
	sess.TOTPOnFleet = onFleet != 0
	sess.TOTPOnSensitive = onSens != 0
	sess.HasPIN = pinHash != "" && sess.PINLen >= 4
	if lastAct.Valid {
		sess.LastActivityAt = lastAct.Time.UTC()
	} else {
		sess.LastActivityAt = sess.CreatedAt.UTC()
	}
	if lockedAt.Valid {
		t := lockedAt.Time.UTC()
		sess.LockedAt = &t
	}
	return sess, nil
}

// UserCount returns how many administrator accounts exist.
func (s *Store) UserCount(ctx context.Context) (int, error) {
	var n int
	if err := s.read.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&n); err != nil {
		return 0, fmt.Errorf("count users: %w", err)
	}
	return n, nil
}

// GetUserByID loads an administrator account by ID.
func (s *Store) GetUserByID(ctx context.Context, userID int64) (User, error) {
	u, err := scanUser(s.read.QueryRowContext(ctx, `SELECT `+selectUserCols+` FROM users WHERE id = ?`, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("query user %d: %w", userID, err)
	}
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

	tx, err := s.write.BeginTx(ctx, nil)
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
	return User{
		ID:              id,
		Username:        username,
		PasswordHash:    hash,
		TOTPOnLogin:     true,
		TOTPOnSensitive: true,
		IdleLockMinutes: 15,
		CreatedAt:       now,
		UpdatedAt:       now,
	}, nil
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
	res, err := s.write.ExecContext(ctx,
		`INSERT INTO users (username, password_hash) VALUES (?, ?)`,
		username, hash,
	)
	if err != nil {
		return User{}, fmt.Errorf("insert user: %w", err)
	}
	id, _ := res.LastInsertId()
	now := time.Now().UTC()
	return User{
		ID:              id,
		Username:        username,
		PasswordHash:    hash,
		TOTPOnLogin:     true,
		TOTPOnSensitive: true,
		IdleLockMinutes: 15,
		CreatedAt:       now,
		UpdatedAt:       now,
	}, nil
}

// AuthenticateUser verifies username and password in constant time even when the username is unknown.
func (s *Store) AuthenticateUser(ctx context.Context, username, password string) (User, error) {
	u, err := scanUser(s.read.QueryRowContext(ctx, `SELECT `+selectUserCols+` FROM users WHERE username = ?`, strings.TrimSpace(username)))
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

// BeginLogin verifies username+password outside a write transaction, then atomically re-verifies
// user auth state inside BEGIN IMMEDIATE before issuing either a session (when 2FA on login is inactive)
// or a 5-minute login_2fa challenge.
func (s *Store) BeginLogin(ctx context.Context, username, password string, ttl time.Duration, userAgent, remoteAddr string) (LoginResult, error) {
	u, err := s.AuthenticateUser(ctx, username, password)
	if err != nil {
		return LoginResult{}, err
	}

	rawToken, err := newOpaqueToken()
	if err != nil {
		return LoginResult{}, err
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return LoginResult{}, fmt.Errorf("begin login tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, u.ID)
	if errors.Is(err, ErrNotFound) {
		return LoginResult{}, ErrInvalidCredentials
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("recheck user state: %w", err)
	}
	if cur.PasswordHash != u.PasswordHash || cur.Effective2FAOnLogin() != u.Effective2FAOnLogin() {
		return LoginResult{}, ErrInvalidCredentials
	}

	now := time.Now().UTC()
	if !cur.Effective2FAOnLogin() {
		_, _ = tx.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now)
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO sessions (token_hash, user_id, expires_at, last_activity_at, user_agent, remote_addr)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			hashToken(rawToken), cur.ID, now.Add(ttl), now, userAgent, remoteAddr,
		); err != nil {
			return LoginResult{}, fmt.Errorf("insert session: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return LoginResult{}, fmt.Errorf("commit login session: %w", err)
		}
		return LoginResult{User: cur, SessionToken: rawToken}, nil
	}

	_, _ = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE expires_at <= ?`, now)
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM auth_challenges WHERE user_id = ? AND purpose = 'login_2fa'`,
		cur.ID,
	); err != nil {
		return LoginResult{}, fmt.Errorf("clear prior 2fa challenges: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO auth_challenges (token_hash, user_id, purpose, expires_at, remote_addr, user_agent)
		 VALUES (?, ?, 'login_2fa', ?, ?, ?)`,
		hashToken(rawToken), cur.ID, now.Add(loginChallengeTTL), remoteAddr, userAgent,
	); err != nil {
		return LoginResult{}, fmt.Errorf("insert 2fa challenge: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return LoginResult{}, fmt.Errorf("commit 2fa challenge: %w", err)
	}
	return LoginResult{User: cur, ChallengeToken: rawToken, Requires2FA: true}, nil
}

// PeekLoginChallenge loads an active, unexpired login_2fa challenge and its username.
func (s *Store) PeekLoginChallenge(ctx context.Context, rawChallenge string) (AuthChallenge, string, error) {
	if strings.TrimSpace(rawChallenge) == "" {
		return AuthChallenge{}, "", ErrChallengeExpired
	}
	var ch AuthChallenge
	var username string
	var sessHash sql.NullString
	err := s.read.QueryRowContext(ctx,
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
func (s *Store) CompleteLogin2FA(ctx context.Context, rawChallenge, code string, ttl time.Duration, userAgent, remoteAddr string) (User, string, string, error) {
	if strings.TrimSpace(rawChallenge) == "" {
		return User{}, "", "", ErrChallengeExpired
	}
	rawSession, err := newOpaqueToken()
	if err != nil {
		return User{}, "", "", err
	}

	tx, err := s.write.BeginTx(ctx, nil)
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

	u, err := loadUserTx(ctx, tx, ch.UserID)
	if errors.Is(err, ErrNotFound) || !u.Effective2FAOnLogin() {
		_, _ = tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE token_hash = ?`, chHash)
		_ = tx.Commit()
		return User{}, "", "", ErrInvalidCredentials
	}
	if err != nil {
		return User{}, "", "", fmt.Errorf("load user for 2fa: %w", err)
	}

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
		`INSERT INTO sessions (token_hash, user_id, expires_at, last_activity_at, user_agent, remote_addr)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		hashToken(rawSession), u.ID, now.Add(ttl), now, userAgent, remoteAddr,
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
	if u.TOTPConfigured {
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

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin enroll tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, userID)
	if err != nil {
		return "", fmt.Errorf("recheck user for enrollment: %w", err)
	}
	if cur.PasswordHash != u.PasswordHash {
		return "", ErrInvalidCredentials
	}
	if cur.TOTPConfigured {
		return "", ErrConflict
	}

	now := time.Now().UTC()
	sessHash := hashToken(currentSessionRaw)
	var sessOK int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM sessions WHERE token_hash = ? AND user_id = ? AND expires_at > ? AND locked_at IS NULL`,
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
	err := s.read.QueryRowContext(ctx,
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
	_, err := s.write.ExecContext(ctx,
		`DELETE FROM auth_challenges WHERE user_id = ? AND session_token_hash = ? AND purpose = 'enroll_2fa'`,
		userID, hashToken(currentSessionRaw),
	)
	return err
}

// ConfirmTOTPEnrollment verifies a live TOTP code against the session's pending secret, enables TOTP,
// generates 8 recovery codes, revokes all other sessions, and rotates the current session.
func (s *Store) ConfirmTOTPEnrollment(ctx context.Context, userID int64, currentSessionRaw, code string, ttl time.Duration, userAgent, remoteAddr string) (string, []string, error) {
	plainCodes, codeHashes, err := GenerateRecoveryCodes(recoveryCodeCount)
	if err != nil {
		return "", nil, err
	}
	newSessionRaw, err := newOpaqueToken()
	if err != nil {
		return "", nil, err
	}

	tx, err := s.write.BeginTx(ctx, nil)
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
		`UPDATE users
		 SET totp_secret = ?, totp_configured = 1, totp_enabled = 1, totp_last_step = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND totp_configured = 0`,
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
	if err := revokeOthersAndRotateSessionTx(ctx, tx, userID, oldSessHash, hashToken(newSessionRaw), now, now.Add(ttl), userAgent, remoteAddr); err != nil {
		return "", nil, err
	}
	if err := tx.Commit(); err != nil {
		return "", nil, fmt.Errorf("commit totp enrollment: %w", err)
	}
	return newSessionRaw, plainCodes, nil
}

// SetTOTPEnabled pauses (enable=false) or resumes (enable=true) an already-configured 2FA secret.
// Paused 2FA preserves totp_secret and recovery codes so it can be toggled back on without re-enrolling.
// Single-factor verification: requires only a TOTP code (or recovery code when pausing), never password+2FA.
func (s *Store) SetTOTPEnabled(ctx context.Context, userID int64, enable bool, code string) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin toggle totp tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, userID)
	if err != nil {
		return err
	}
	if !cur.TOTPConfigured {
		return ErrTOTPNotConfigured
	}
	if cur.TOTPEnabled == enable {
		return nil
	}

	now := time.Now().UTC()
	// When resuming, require a live TOTP code (not a recovery code) to prove the authenticator app still matches.
	if _, err := verifyTOTPOrRecoveryTx(ctx, tx, cur, code, now, !enable); err != nil {
		return err
	}

	val := 0
	if enable {
		val = 1
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET totp_enabled = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		val, userID,
	); err != nil {
		return fmt.Errorf("toggle totp_enabled: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("clear auth challenges: %w", err)
	}
	return tx.Commit()
}

// RemoveTOTP permanently removes the stored 2FA secret and recovery codes.
// Single-factor verification: when 2FA is active, verifies only a TOTP/recovery code;
// when 2FA is paused, verifies only current password.
func (s *Store) RemoveTOTP(ctx context.Context, userID int64, currentSessionRaw, credential string, ttl time.Duration, userAgent, remoteAddr string) (string, error) {
	u, err := s.GetUserByID(ctx, userID)
	if err != nil {
		return "", err
	}
	if !u.TOTPConfigured {
		return "", ErrTOTPNotConfigured
	}
	if !u.TOTPEnabled && !VerifyPassword(credential, u.PasswordHash) {
		return "", ErrInvalidCredentials
	}

	newSessionRaw, err := newOpaqueToken()
	if err != nil {
		return "", err
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin remove totp tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, userID)
	if err != nil {
		return "", err
	}
	if !cur.TOTPConfigured {
		return "", ErrTOTPNotConfigured
	}
	if cur.TOTPEnabled != u.TOTPEnabled || (!cur.TOTPEnabled && cur.PasswordHash != u.PasswordHash) {
		return "", ErrInvalidCredentials
	}
	now := time.Now().UTC()
	if cur.TOTPEnabled {
		if _, err := verifyTOTPOrRecoveryTx(ctx, tx, cur, credential, now, true); err != nil {
			return "", err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE users
		 SET totp_secret = '', totp_configured = 0, totp_enabled = 0, totp_last_step = 0, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		userID,
	); err != nil {
		return "", fmt.Errorf("remove totp: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_recovery_codes WHERE user_id = ?`, userID); err != nil {
		return "", fmt.Errorf("delete recovery codes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM auth_challenges WHERE user_id = ?`, userID); err != nil {
		return "", fmt.Errorf("delete auth challenges: %w", err)
	}
	if err := revokeOthersAndRotateSessionTx(ctx, tx, userID, hashToken(currentSessionRaw), hashToken(newSessionRaw), now, now.Add(ttl), userAgent, remoteAddr); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit remove totp: %w", err)
	}
	return newSessionRaw, nil
}

// RegenerateRecoveryCodes verifies only a live TOTP or recovery code (single-factor),
// replaces all 8 recovery codes, revokes other sessions, and rotates the current session.
func (s *Store) RegenerateRecoveryCodes(ctx context.Context, userID int64, currentSessionRaw, code string, ttl time.Duration, userAgent, remoteAddr string) (string, []string, error) {
	plainCodes, codeHashes, err := GenerateRecoveryCodes(recoveryCodeCount)
	if err != nil {
		return "", nil, err
	}
	newSessionRaw, err := newOpaqueToken()
	if err != nil {
		return "", nil, err
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, fmt.Errorf("begin regenerate recovery codes tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, userID)
	if err != nil {
		return "", nil, err
	}
	if !cur.TOTPConfigured {
		return "", nil, ErrTOTPNotConfigured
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
	if err := revokeOthersAndRotateSessionTx(ctx, tx, userID, hashToken(currentSessionRaw), hashToken(newSessionRaw), now, now.Add(ttl), userAgent, remoteAddr); err != nil {
		return "", nil, err
	}
	if err := tx.Commit(); err != nil {
		return "", nil, fmt.Errorf("commit regenerate recovery codes: %w", err)
	}
	return newSessionRaw, plainCodes, nil
}

// VerifyUserTOTPOnly atomically checks a single TOTP (or optional recovery) code for gated actions.
func (s *Store) VerifyUserTOTPOnly(ctx context.Context, userID int64, code string, allowRecovery bool) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin verify totp tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, userID)
	if err != nil {
		return err
	}
	if !cur.TOTPConfigured || !cur.TOTPEnabled {
		return ErrTOTPNotConfigured
	}
	if _, err := verifyTOTPOrRecoveryTx(ctx, tx, cur, code, time.Now().UTC(), allowRecovery); err != nil {
		return err
	}
	return tx.Commit()
}

// ValidIdleLockMinutes reports whether mins is a supported idle-lock duration (0 = Never).
func ValidIdleLockMinutes(mins int) bool {
	switch mins {
	case 0, 5, 15, 30, 60:
		return true
	default:
		return false
	}
}

// UpdateAuthPolicies saves the user's granular 2FA scope toggles and idle-lock timeout.
// When 2FA for sensitive actions is active and any protection is relaxed, a single TOTP/recovery code is required.
func (s *Store) UpdateAuthPolicies(ctx context.Context, userID int64, p AuthPolicyUpdate, totpCode string) error {
	if !ValidIdleLockMinutes(p.IdleLockMinutes) {
		return errors.New("invalid idle lock timeout")
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update auth policies tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, userID)
	if err != nil {
		return err
	}

	relaxing := (cur.TOTPOnLogin && !p.TOTPOnLogin) ||
		(cur.TOTPOnUnlock && !p.TOTPOnUnlock) ||
		(cur.TOTPOnFleet && !p.TOTPOnFleet) ||
		(cur.TOTPOnSensitive && !p.TOTPOnSensitive) ||
		(cur.IdleLockMinutes > 0 && (p.IdleLockMinutes == 0 || p.IdleLockMinutes > cur.IdleLockMinutes))

	if cur.Effective2FAOnSensitive() && relaxing {
		if strings.TrimSpace(totpCode) == "" {
			return ErrTOTPRequired
		}
		if _, err := verifyTOTPOrRecoveryTx(ctx, tx, cur, totpCode, time.Now().UTC(), true); err != nil {
			return err
		}
	}

	boolInt := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE users
		 SET totp_on_login = ?, totp_on_unlock = ?, totp_on_fleet = ?, totp_on_sensitive = ?,
		     idle_lock_minutes = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		boolInt(p.TOTPOnLogin), boolInt(p.TOTPOnUnlock), boolInt(p.TOTPOnFleet), boolInt(p.TOTPOnSensitive),
		p.IdleLockMinutes, userID,
	); err != nil {
		return fmt.Errorf("update auth policies: %w", err)
	}
	return tx.Commit()
}

// SetUserPIN configures or updates the user's 4-8 digit quick-unlock PIN.
// Single-factor verification: uses TOTP code if 2FA for sensitive actions is active, otherwise current password.
func (s *Store) SetUserPIN(ctx context.Context, userID int64, pin, credential string) error {
	if err := ValidatePINFormat(pin); err != nil {
		return err
	}
	u, err := s.GetUserByID(ctx, userID)
	if err != nil {
		return err
	}
	useTOTP := u.Effective2FAOnSensitive()
	if !useTOTP && !VerifyPassword(credential, u.PasswordHash) {
		return ErrInvalidCredentials
	}
	pinHash, err := HashPIN(pin)
	if err != nil {
		return err
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin set pin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, userID)
	if err != nil {
		return err
	}
	if cur.Effective2FAOnSensitive() != useTOTP || (!useTOTP && cur.PasswordHash != u.PasswordHash) {
		return ErrInvalidCredentials
	}
	if useTOTP {
		if _, err := verifyTOTPOrRecoveryTx(ctx, tx, cur, credential, time.Now().UTC(), true); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET pin_hash = ?, pin_len = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		pinHash, len(pin), userID,
	); err != nil {
		return fmt.Errorf("update user pin: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET pin_failed_attempts = 0 WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("reset pin attempts: %w", err)
	}
	return tx.Commit()
}

// RemoveUserPIN removes the user's quick-unlock PIN.
// Single-factor verification: uses TOTP code if 2FA for sensitive actions is active, otherwise current password.
func (s *Store) RemoveUserPIN(ctx context.Context, userID int64, credential string) error {
	u, err := s.GetUserByID(ctx, userID)
	if err != nil {
		return err
	}
	useTOTP := u.Effective2FAOnSensitive()
	if !useTOTP && !VerifyPassword(credential, u.PasswordHash) {
		return ErrInvalidCredentials
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin remove pin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := loadUserTx(ctx, tx, userID)
	if err != nil {
		return err
	}
	if cur.Effective2FAOnSensitive() != useTOTP || (!useTOTP && cur.PasswordHash != u.PasswordHash) {
		return ErrInvalidCredentials
	}
	if useTOTP {
		if _, err := verifyTOTPOrRecoveryTx(ctx, tx, cur, credential, time.Now().UTC(), true); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET pin_hash = '', pin_len = 0, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		userID,
	); err != nil {
		return fmt.Errorf("clear user pin: %w", err)
	}
	return tx.Commit()
}

// UpdatePassword updates the password hash and revokes all sessions and pending auth challenges atomically.
func (s *Store) UpdatePassword(ctx context.Context, userID int64, newPassword string) error {
	hash, err := HashPassword(newPassword)
	if err != nil {
		return err
	}
	tx, err := s.write.BeginTx(ctx, nil)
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
	err := s.read.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, userID).Scan(&storedHash)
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
	tx, err := s.write.BeginTx(ctx, nil)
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
// clears pending auth challenges, revokes all other sessions, and rotates the current session token.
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

	tx, err := s.write.BeginTx(ctx, nil)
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
	if err := revokeOthersAndRotateSessionTx(ctx, tx, userID, hashToken(currentSessionRaw), hashToken(newSessionRaw), now, now.Add(ttl), userAgent, remoteAddr); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit change password rotate: %w", err)
	}
	return newSessionRaw, nil
}

// TouchSessionActivity refreshes last_activity_at on an active, unlocked session (debounced to 30s).
func (s *Store) TouchSessionActivity(ctx context.Context, tokenHash string, now time.Time) {
	if tokenHash == "" {
		return
	}
	cutoff := now.Add(-activityTouchWindow)
	_, _ = s.write.ExecContext(ctx,
		`UPDATE sessions
		 SET last_activity_at = ?
		 WHERE token_hash = ? AND locked_at IS NULL AND expires_at > ?
		   AND (last_activity_at IS NULL OR last_activity_at < ?)`,
		now, tokenHash, now, cutoff,
	)
}

// LockSession immediately marks the current session locked on the server.
func (s *Store) LockSession(ctx context.Context, currentSessionRaw string) (bool, error) {
	if currentSessionRaw == "" {
		return false, nil
	}
	now := time.Now().UTC()
	res, err := s.write.ExecContext(ctx,
		`UPDATE sessions SET locked_at = ? WHERE token_hash = ? AND expires_at > ?`,
		now, hashToken(currentSessionRaw), now,
	)
	if err != nil {
		return false, fmt.Errorf("lock session: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// UnlockSession verifies a PIN, password, or TOTP/recovery code and unlocks the session atomically.
// When method=="pin" fails, pin_failed_attempts is incremented and remaining attempts are returned;
// after MaxPINLockAttempts failures, PIN unlock returns ErrPINLockedOut until unlocked by password or 2FA.
func (s *Store) UnlockSession(ctx context.Context, currentSessionRaw, method, credential string) (int, error) {
	if currentSessionRaw == "" {
		return 0, ErrInvalidCredentials
	}
	sess, err := s.GetSession(ctx, currentSessionRaw)
	if err != nil {
		return 0, ErrInvalidCredentials
	}
	u, err := s.GetUserByID(ctx, sess.UserID)
	if err != nil {
		return 0, ErrInvalidCredentials
	}

	method = strings.ToLower(strings.TrimSpace(method))
	if u.Effective2FAOnUnlock() && method != "totp" {
		return 0, ErrTOTPRequired
	}

	var pinMatched, passMatched bool
	switch method {
	case "pin":
		if !u.HasPIN() {
			return 0, ErrInvalidCredentials
		}
		if sess.PINLockedOut() {
			return 0, ErrPINLockedOut
		}
		pinMatched = VerifyPassword(strings.TrimSpace(credential), u.PINHash)
	case "password":
		passMatched = VerifyPassword(credential, u.PasswordHash)
		if !passMatched {
			return 0, ErrInvalidCredentials
		}
	case "totp":
		if !u.TOTPConfigured {
			return 0, ErrTOTPNotConfigured
		}
	default:
		return 0, ErrInvalidCredentials
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin unlock tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	sessHash := hashToken(currentSessionRaw)
	var failedAttempts int
	err = tx.QueryRowContext(ctx,
		`SELECT pin_failed_attempts FROM sessions WHERE token_hash = ? AND user_id = ? AND expires_at > ?`,
		sessHash, u.ID, now,
	).Scan(&failedAttempts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrInvalidCredentials
	}
	if err != nil {
		return 0, fmt.Errorf("load session for unlock: %w", err)
	}

	cur, err := loadUserTx(ctx, tx, u.ID)
	if err != nil {
		return 0, err
	}
	if cur.Effective2FAOnUnlock() && method != "totp" {
		return 0, ErrTOTPRequired
	}

	switch method {
	case "pin":
		if failedAttempts >= MaxPINLockAttempts {
			return 0, ErrPINLockedOut
		}
		if !pinMatched || cur.PINHash != u.PINHash {
			nextAttempts := failedAttempts + 1
			if _, err := tx.ExecContext(ctx,
				`UPDATE sessions SET pin_failed_attempts = ?, locked_at = COALESCE(locked_at, ?) WHERE token_hash = ?`,
				nextAttempts, now, sessHash,
			); err != nil {
				return 0, fmt.Errorf("increment pin attempts: %w", err)
			}
			if err := tx.Commit(); err != nil {
				return 0, fmt.Errorf("commit pin attempt: %w", err)
			}
			rem := MaxPINLockAttempts - nextAttempts
			if rem <= 0 {
				return 0, ErrPINLockedOut
			}
			return rem, ErrInvalidCredentials
		}
	case "password":
		if cur.PasswordHash != u.PasswordHash {
			return 0, ErrInvalidCredentials
		}
	case "totp":
		if !cur.TOTPConfigured {
			return 0, ErrTOTPNotConfigured
		}
		if _, err := verifyTOTPOrRecoveryTx(ctx, tx, cur, credential, now, true); err != nil {
			return 0, err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE sessions SET locked_at = NULL, last_activity_at = ?, pin_failed_attempts = 0 WHERE token_hash = ?`,
		now, sessHash,
	); err != nil {
		return 0, fmt.Errorf("unlock session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit unlock session: %w", err)
	}
	return MaxPINLockAttempts, nil
}

// ListUserSessions returns all unexpired sessions for userID, marking the current session.
func (s *Store) ListUserSessions(ctx context.Context, userID int64, currentSessionRaw string) ([]Session, error) {
	now := time.Now().UTC()
	curHash := ""
	if currentSessionRaw != "" {
		curHash = hashToken(currentSessionRaw)
	}
	rows, err := s.read.QueryContext(ctx,
		`SELECT `+selectSessionCols+`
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
		sess, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("scan user session: %w", err)
		}
		sess.IsCurrent = curHash != "" && sess.TokenHash == curHash
		out = append(out, sess)
	}
	return out, rows.Err()
}

// RevokeUserSession deletes a single session owned by userID and cancels the Fleet work it queued.
func (s *Store) RevokeUserSession(ctx context.Context, userID int64, targetTokenHash string) (bool, error) {
	n, err := s.revokeSessions(ctx, `user_id = ? AND token_hash = ?`, userID, targetTokenHash)
	return n > 0, err
}

// RevokeOtherSessions deletes every session belonging to userID except currentSessionRaw and
// cancels the Fleet work they queued.
func (s *Store) RevokeOtherSessions(ctx context.Context, userID int64, currentSessionRaw string) (int64, error) {
	return s.revokeSessions(ctx, `user_id = ? AND token_hash <> ?`, userID, hashToken(currentSessionRaw))
}

// revokeSessions deletes the sessions matching where. An update batch outlives its session on
// purpose, so that locking the screen doesn't stop it, but revoking means the session may be
// in someone else's hands: jobs that haven't started are cancelled with it.
func (s *Store) revokeSessions(ctx context.Context, where string, args ...any) (int64, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin revoke sessions tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE fleet_jobs SET status = 'cancelled', error_text = 'the session that started it was revoked', finished_at = ?
		 WHERE status = 'queued' AND session_token_hash IN (SELECT token_hash FROM sessions WHERE `+where+`)`,
		append([]any{time.Now().UTC()}, args...)...,
	); err != nil {
		return 0, fmt.Errorf("cancel jobs of revoked sessions: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE `+where, args...)
	if err != nil {
		return 0, fmt.Errorf("revoke sessions: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, tx.Commit()
}

// CountUnusedRecoveryCodes returns how many unused single-use recovery codes remain for userID.
func (s *Store) CountUnusedRecoveryCodes(ctx context.Context, userID int64) (int, error) {
	var n int
	if err := s.read.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM user_recovery_codes WHERE user_id = ? AND used_at IS NULL`,
		userID,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("count recovery codes: %w", err)
	}
	return n, nil
}

// ResetUser2FA disables TOTP 2FA and revokes all recovery codes, PIN, challenges, and sessions for username.
// Intended for local CLI lockout recovery (-reset-2fa <username>).
func (s *Store) ResetUser2FA(ctx context.Context, username string) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return errors.New("username is required")
	}
	tx, err := s.write.BeginTx(ctx, nil)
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
		`UPDATE users
		 SET totp_secret = '', totp_configured = 0, totp_enabled = 0, totp_last_step = 0,
		     pin_hash = '', pin_len = 0, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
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
		 VALUES ('cli', 'reset_2fa', 'user', ?, '2FA/PIN reset and all sessions revoked via -reset-2fa', 'ok')`,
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

	_, _ = s.write.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now)

	if _, err := s.write.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, expires_at, last_activity_at, user_agent, remote_addr)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		hashToken(raw), userID, expires, now, userAgent, remoteAddr,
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
	sess, err := scanSession(s.read.QueryRowContext(ctx,
		`SELECT `+selectSessionCols+`
		 FROM sessions s
		 JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = ? AND s.expires_at > ?`,
		tokenHash, time.Now().UTC(),
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("query session: %w", err)
	}
	return sess, nil
}

// IsSessionValid reports whether tokenHash still corresponds to an active, unexpired session.
func (s *Store) IsSessionValid(ctx context.Context, tokenHash string) (bool, error) {
	if tokenHash == "" {
		return false, nil
	}
	var one int
	err := s.read.QueryRowContext(ctx,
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
	if _, err := s.write.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hashToken(rawToken)); err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

func loadUserTx(ctx context.Context, tx *sql.Tx, userID int64) (User, error) {
	u, err := scanUser(tx.QueryRowContext(ctx, `SELECT `+selectUserCols+` FROM users WHERE id = ?`, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("load user tx: %w", err)
	}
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

func revokeOthersAndRotateSessionTx(ctx context.Context, tx *sql.Tx, userID int64, oldSessHash, newSessHash string, now, expiresAt time.Time, userAgent, remoteAddr string) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?`,
		userID, oldSessHash,
	); err != nil {
		return fmt.Errorf("revoke other sessions: %w", err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE sessions
		 SET token_hash = ?, expires_at = ?, last_activity_at = ?, locked_at = NULL, pin_failed_attempts = 0, user_agent = ?, remote_addr = ?
		 WHERE token_hash = ? AND user_id = ?`,
		newSessHash, expiresAt, now, userAgent, remoteAddr, oldSessHash, userID,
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
	res, err := s.write.ExecContext(ctx,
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
	_, err := s.write.ExecContext(ctx,
		`UPDATE audit_log SET status = ?, detail = ? WHERE id = ?`,
		status, detail, id,
	)
	if err != nil {
		return fmt.Errorf("update audit log %d: %w", id, err)
	}
	return nil
}

// PruneAudit deletes audit entries recorded before cutoff.
func (s *Store) PruneAudit(ctx context.Context, cutoff time.Time) error {
	_, err := s.write.ExecContext(ctx, `DELETE FROM audit_log WHERE created_at < ?`, cutoff.UTC())
	return err
}

// ListAudit returns the most recent audit entries up to limit.
func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.read.QueryContext(ctx,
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
