package store

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	totpPeriodSec     = 30
	totpDigits        = 6
	totpSecretBytes   = 20 // 160 bits per RFC 4226 / RFC 6238
	recoveryCodeCount = 8
	recoveryCodeBytes = 10 // 80 bits of entropy per recovery code
)

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateTOTPSecret generates a cryptographically random 160-bit Base32 TOTP secret.
func GenerateTOTPSecret() (string, error) {
	raw := make([]byte, totpSecretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate totp secret: %w", err)
	}
	return base32NoPad.EncodeToString(raw), nil
}

// TOTPCode computes the 6-digit RFC 6238 HMAC-SHA1 TOTP code for secret at ts.
func TOTPCode(secret string, ts time.Time) (string, error) {
	return TOTPCodeForStep(secret, ts.Unix()/totpPeriodSec)
}

// TOTPCodeForStep computes the 6-digit RFC 6238 HMAC-SHA1 TOTP code for a specific time counter step.
func TOTPCodeForStep(secret string, step int64) (string, error) {
	if step < 0 {
		return "", errors.New("totp step must be non-negative")
	}
	key, err := decodeBase32Secret(secret)
	if err != nil {
		return "", err
	}
	return hotpSHA1(key, uint64(step), totpDigits), nil
}

// VerifyTOTP checks a 6-digit TOTP code against steps [cur-1, cur, cur+1] in ascending order,
// rejecting any step <= lastStep to prevent replay within the skew window.
func VerifyTOTP(secret, code string, now time.Time, lastStep int64) (int64, bool) {
	norm := normalizeTOTPCode(code)
	if len(norm) != totpDigits {
		return 0, false
	}
	key, err := decodeBase32Secret(secret)
	if err != nil {
		return 0, false
	}
	cur := now.Unix() / totpPeriodSec
	var matched int64
	ok := false
	for delta := int64(-1); delta <= 1; delta++ {
		step := cur + delta
		if step < 0 || step <= lastStep {
			continue
		}
		expected := hotpSHA1(key, uint64(step), totpDigits)
		if subtle.ConstantTimeCompare([]byte(expected), []byte(norm)) == 1 && !ok {
			matched = step
			ok = true
		}
	}
	return matched, ok
}

// BuildOTPAuthURI returns an otpauth://totp/ URI suitable for authenticator apps.
func BuildOTPAuthURI(issuer, username, secret string) string {
	label := url.PathEscape(issuer + ":" + username)
	q := url.Values{}
	q.Set("secret", strings.ToUpper(strings.TrimSpace(secret)))
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", "6")
	q.Set("period", "30")
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// GenerateRecoveryCodes generates n single-use recovery codes (>=80 bits of entropy each)
// and their SHA-256 storage hashes.
func GenerateRecoveryCodes(n int) (plain []string, hashes []string, err error) {
	if n <= 0 {
		n = recoveryCodeCount
	}
	plain = make([]string, 0, n)
	hashes = make([]string, 0, n)
	raw := make([]byte, recoveryCodeBytes)
	for range n {
		if _, err := rand.Read(raw); err != nil {
			return nil, nil, fmt.Errorf("generate recovery code: %w", err)
		}
		enc := base32NoPad.EncodeToString(raw) // 16 Base32 chars = 80 bits
		formatted := fmt.Sprintf("%s-%s-%s-%s", enc[0:4], enc[4:8], enc[8:12], enc[12:16])
		plain = append(plain, formatted)
		hashes = append(hashes, HashRecoveryCode(formatted))
	}
	return plain, hashes, nil
}

// NormalizeRecoveryCode canonicalizes user input before hashing.
func NormalizeRecoveryCode(code string) string {
	var b strings.Builder
	b.Grow(len(code))
	for _, r := range strings.ToUpper(strings.TrimSpace(code)) {
		if (r >= 'A' && r <= 'Z') || (r >= '2' && r <= '7') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// HashRecoveryCode computes the domain-separated SHA-256 hex digest of a normalized recovery code.
func HashRecoveryCode(code string) string {
	norm := NormalizeRecoveryCode(code)
	sum := sha256.Sum256([]byte("backplane-recovery-v1:" + norm))
	return hex.EncodeToString(sum[:])
}

func decodeBase32Secret(secret string) ([]byte, error) {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= '2' && r <= '7':
			return r
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		default:
			return -1
		}
	}, secret)
	if clean == "" {
		return nil, errors.New("empty totp secret")
	}
	key, err := base32NoPad.DecodeString(clean)
	if err != nil {
		return nil, fmt.Errorf("decode totp secret: %w", err)
	}
	if len(key) < 10 {
		return nil, errors.New("totp secret too short")
	}
	return key, nil
}

func normalizeTOTPCode(code string) string {
	var b strings.Builder
	b.Grow(len(code))
	for _, r := range strings.TrimSpace(code) {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-':
			continue
		default:
			return ""
		}
	}
	return b.String()
}

func hotpSHA1(key []byte, counter uint64, digits int) string {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, code%mod)
}
