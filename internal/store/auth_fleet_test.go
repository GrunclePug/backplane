package store

import (
	"context"
	"encoding/base32"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTOTPRFC6238SHA1Vectors(t *testing.T) {
	// RFC 6238 Appendix B test secret for SHA-1: ASCII "12345678901234567890" (20 bytes).
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte("12345678901234567890"))
	// Official RFC 6238 SHA-1 8-digit values truncated to 6 digits (last 6 digits).
	cases := []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
		{20000000000, "353130"},
	}
	for _, tc := range cases {
		got, err := TOTPCode(secret, time.Unix(tc.unix, 0).UTC())
		if err != nil {
			t.Fatalf("TOTPCode(%d): %v", tc.unix, err)
		}
		if got != tc.want {
			t.Fatalf("TOTPCode(%d) = %q, want %q", tc.unix, got, tc.want)
		}
	}
}

func TestTOTPReplayAndSkewOrder(t *testing.T) {
	secret, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	base := time.Unix(1_700_000_010, 0).UTC()
	curStep := base.Unix() / 30
	prevCode, _ := TOTPCodeForStep(secret, curStep-1)
	curCode, _ := TOTPCodeForStep(secret, curStep)

	// Step cur-1 accepted when lastStep=0.
	step, ok := VerifyTOTP(secret, prevCode, base, 0)
	if !ok || step != curStep-1 {
		t.Fatalf("expected prevCode step %d, got (%d, %v)", curStep-1, step, ok)
	}
	// Replaying cur-1 rejected when lastStep == curStep-1.
	if _, ok := VerifyTOTP(secret, prevCode, base, step); ok {
		t.Fatal("expected replay of previous step to be rejected")
	}
	// Current step still accepted after cur-1.
	step2, ok := VerifyTOTP(secret, curCode, base, step)
	if !ok || step2 != curStep {
		t.Fatalf("expected curCode step %d, got (%d, %v)", curStep, step2, ok)
	}
	// Replaying curCode rejected.
	if _, ok := VerifyTOTP(secret, curCode, base, step2); ok {
		t.Fatal("expected replay of current step to be rejected")
	}
}

func TestAuth2FAEnrollmentLoginElevationAndRotation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t)

	u, err := st.CreateInitialUser(ctx, "admin", "initial-pass-123")
	if err != nil {
		t.Fatalf("CreateInitialUser: %v", err)
	}
	// Two active sessions to verify revocation of other sessions.
	sessA, err := st.CreateSession(ctx, u.ID, time.Hour, "browser-A", "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateSession A: %v", err)
	}
	sessB, err := st.CreateSession(ctx, u.ID, time.Hour, "browser-B", "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateSession B: %v", err)
	}

	// Start enrollment with wrong password must fail.
	if _, err := st.StartTOTPEnrollment(ctx, u.ID, "wrong-pass", sessA, "127.0.0.1", "browser-A"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials, got %v", err)
	}

	secret, err := st.StartTOTPEnrollment(ctx, u.ID, "initial-pass-123", sessA, "127.0.0.1", "browser-A")
	if err != nil {
		t.Fatalf("StartTOTPEnrollment: %v", err)
	}
	// Pending secret is visible only on sessA, not sessB.
	if got, _ := st.GetPendingTOTPEnrollment(ctx, u.ID, sessA); got != secret {
		t.Fatalf("expected pending secret on sessA, got %q", got)
	}
	if got, _ := st.GetPendingTOTPEnrollment(ctx, u.ID, sessB); got != "" {
		t.Fatalf("expected empty pending secret on sessB, got %q", got)
	}

	// Confirm enrollment with live TOTP code.
	code, err := TOTPCode(secret, time.Now().UTC())
	if err != nil {
		t.Fatalf("TOTPCode: %v", err)
	}
	sessA2, recoveryCodes, err := st.ConfirmTOTPEnrollment(ctx, u.ID, sessA, code, time.Hour, "browser-A", "127.0.0.1")
	if err != nil {
		t.Fatalf("ConfirmTOTPEnrollment: %v", err)
	}
	if len(recoveryCodes) != 8 {
		t.Fatalf("expected 8 recovery codes, got %d", len(recoveryCodes))
	}
	// Old sessA and sessB must be invalid; rotated sessA2 must be valid with TOTPEnabled=true.
	if _, err := st.GetSession(ctx, sessA); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected old sessA revoked, got %v", err)
	}
	if _, err := st.GetSession(ctx, sessB); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected other sessB revoked, got %v", err)
	}
	loadedA2, err := st.GetSession(ctx, sessA2)
	if err != nil || !loadedA2.TOTPConfigured || !loadedA2.TOTPEnabled || loadedA2.IsLocked(time.Now().UTC()) {
		t.Fatalf("unexpected sessA2: %+v err=%v", loadedA2, err)
	}

	// Login Step 1 with TOTP enabled must return a challenge, not a session.
	loginRes, err := st.BeginLogin(ctx, "admin", "initial-pass-123", time.Hour, "browser-C", "127.0.0.1")
	if err != nil || !loginRes.Requires2FA || loginRes.ChallengeToken == "" || loginRes.SessionToken != "" {
		t.Fatalf("unexpected BeginLogin result: %+v err=%v", loginRes, err)
	}

	// Replaying the same TOTP step used during enrollment must fail!
	if _, _, _, err := st.CompleteLogin2FA(ctx, loginRes.ChallengeToken, code, time.Hour, "browser-C", "127.0.0.1"); !errors.Is(err, ErrTOTPInvalid) {
		t.Fatalf("expected ErrTOTPInvalid on replayed TOTP step, got %v", err)
	}

	// Single-use recovery code succeeds once and fails on reuse.
	_, sessC, method, err := st.CompleteLogin2FA(ctx, loginRes.ChallengeToken, recoveryCodes[0], time.Hour, "browser-C", "127.0.0.1")
	if err != nil || method != "recovery" || sessC == "" {
		t.Fatalf("expected recovery login to succeed, got method=%q err=%v", method, err)
	}
	if n, _ := st.CountUnusedRecoveryCodes(ctx, u.ID); n != 7 {
		t.Fatalf("expected 7 unused recovery codes, got %d", n)
	}
	// Reuse of consumed recovery code must fail.
	loginRes2, _ := st.BeginLogin(ctx, "admin", "initial-pass-123", time.Hour, "browser-D", "127.0.0.1")
	if _, _, _, err := st.CompleteLogin2FA(ctx, loginRes2.ChallengeToken, recoveryCodes[0], time.Hour, "browser-D", "127.0.0.1"); !errors.Is(err, ErrTOTPInvalid) {
		t.Fatalf("expected consumed recovery code to fail, got %v", err)
	}

	// Set a 4-digit quick-unlock PIN using single-factor 2FA code (no password needed!).
	stepNow := time.Now().UTC().Unix() / 30
	pinCode, _ := TOTPCodeForStep(secret, stepNow+1)
	if err := st.SetUserPIN(ctx, u.ID, "4242", pinCode); err != nil {
		t.Fatalf("SetUserPIN: %v", err)
	}

	// Lock session and test 5-attempt PIN lockout falling back to password unlock!
	if lockedOK, err := st.LockSession(ctx, sessA2); err != nil || !lockedOK {
		t.Fatalf("LockSession: ok=%v err=%v", lockedOK, err)
	}
	locked, _ := st.GetSession(ctx, sessA2)
	if !locked.IsLocked(time.Now().UTC()) || !locked.HasPIN || locked.PINLen != 4 {
		t.Fatalf("expected locked session with 4-digit PIN, got %+v", locked)
	}
	for i := range MaxPINLockAttempts - 1 {
		rem, err := st.UnlockSession(ctx, sessA2, "pin", "0000")
		if !errors.Is(err, ErrInvalidCredentials) || rem != MaxPINLockAttempts-(i+1) {
			t.Fatalf("bad pin attempt %d: rem=%d err=%v", i+1, rem, err)
		}
	}
	// 5th bad PIN triggers ErrPINLockedOut, blocking even the correct PIN until password/2FA unlock.
	if _, err := st.UnlockSession(ctx, sessA2, "pin", "0000"); !errors.Is(err, ErrPINLockedOut) {
		t.Fatalf("expected ErrPINLockedOut on 5th bad PIN, got %v", err)
	}
	if _, err := st.UnlockSession(ctx, sessA2, "pin", "4242"); !errors.Is(err, ErrPINLockedOut) {
		t.Fatalf("expected correct PIN rejected while PIN locked out, got %v", err)
	}
	// Unlocking with password succeeds and resets PIN lockout!
	if _, err := st.UnlockSession(ctx, sessA2, "password", "initial-pass-123"); err != nil {
		t.Fatalf("password unlock after PIN lockout: %v", err)
	}
	unlocked, _ := st.GetSession(ctx, sessA2)
	if unlocked.IsLocked(time.Now().UTC()) || unlocked.PINLockedOut() {
		t.Fatalf("expected unlocked session with reset PIN attempts, got %+v", unlocked)
	}

	// Lock again and unlock cleanly via 4-digit PIN.
	_, _ = st.LockSession(ctx, sessA2)
	if _, err := st.UnlockSession(ctx, sessA2, "pin", "4242"); err != nil {
		t.Fatalf("valid PIN unlock failed: %v", err)
	}

	// Toggle 2FA OFF (pause) using single recovery code: keeps setup & recovery codes, skips login 2FA!
	if err := st.SetTOTPEnabled(ctx, u.ID, false, recoveryCodes[1]); err != nil {
		t.Fatalf("SetTOTPEnabled(false): %v", err)
	}
	uPaused, _ := st.GetUserByID(ctx, u.ID)
	if !uPaused.TOTPConfigured || uPaused.TOTPEnabled || uPaused.TOTPSecret == "" {
		t.Fatalf("expected paused 2FA to keep configured secret, got %+v", uPaused)
	}
	loginPaused, err := st.BeginLogin(ctx, "admin", "initial-pass-123", time.Hour, "browser-E", "127.0.0.1")
	if err != nil || loginPaused.Requires2FA || loginPaused.SessionToken == "" {
		t.Fatalf("expected paused 2FA to allow password-only login, got %+v err=%v", loginPaused, err)
	}

	// Stale/unknown session LockSession returns (false, nil).
	if lockedOK, err := st.LockSession(ctx, sessA); err != nil || lockedOK {
		t.Fatalf("expected stale LockSession to return (false, nil), got (%v, %v)", lockedOK, err)
	}

	// CLI -reset-2fa disables TOTP, clears PIN, and revokes all sessions.
	if err := st.ResetUser2FA(ctx, "admin"); err != nil {
		t.Fatalf("ResetUser2FA: %v", err)
	}
	uAfter, _ := st.GetUserByID(ctx, u.ID)
	if uAfter.TOTPConfigured || uAfter.TOTPEnabled || uAfter.TOTPSecret != "" || uAfter.HasPIN() {
		t.Fatalf("expected TOTP and PIN cleared after ResetUser2FA, got %+v", uAfter)
	}
	if _, err := st.GetSession(ctx, sessA2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected all sessions revoked after ResetUser2FA, got %v", err)
	}
}

func TestAuthPoliciesResumeAndRemoveTOTP(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t)

	u, err := st.CreateInitialUser(ctx, "admin", "initial-pass-123")
	if err != nil {
		t.Fatalf("CreateInitialUser: %v", err)
	}
	sess, err := st.CreateSession(ctx, u.ID, time.Hour, "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Enroll 2FA using step-1 so step+0 and step+1 remain unused for later checks.
	secret, err := st.StartTOTPEnrollment(ctx, u.ID, "initial-pass-123", sess, "127.0.0.1", "ua")
	if err != nil {
		t.Fatalf("StartTOTPEnrollment: %v", err)
	}
	stepNow := time.Now().UTC().Unix() / 30
	enrollCode, _ := TOTPCodeForStep(secret, stepNow-1)
	sess2, recoveryCodes, err := st.ConfirmTOTPEnrollment(ctx, u.ID, sess, enrollCode, time.Hour, "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("ConfirmTOTPEnrollment: %v", err)
	}

	// Set a 4-digit PIN using a recovery code (single-factor).
	if err := st.SetUserPIN(ctx, u.ID, "1357", recoveryCodes[0]); err != nil {
		t.Fatalf("SetUserPIN: %v", err)
	}

	// Tightening policies (enabling TOTPOnUnlock & TOTPOnFleet, shortening idle timeout) needs no code.
	if err := st.UpdateAuthPolicies(ctx, u.ID, AuthPolicyUpdate{
		TOTPOnLogin:     true,
		TOTPOnUnlock:    true,
		TOTPOnFleet:     true,
		TOTPOnSensitive: true,
		IdleLockMinutes: 5,
	}, ""); err != nil {
		t.Fatalf("tighten UpdateAuthPolicies: %v", err)
	}

	// While TOTPOnUnlock is active, PIN and password unlock must be rejected, and 2FA code succeeds.
	if _, err := st.LockSession(ctx, sess2); err != nil {
		t.Fatalf("LockSession: %v", err)
	}
	if _, err := st.UnlockSession(ctx, sess2, "pin", "1357"); !errors.Is(err, ErrTOTPRequired) {
		t.Fatalf("expected ErrTOTPRequired for PIN when totp_on_unlock=true, got %v", err)
	}
	if _, err := st.UnlockSession(ctx, sess2, "password", "initial-pass-123"); !errors.Is(err, ErrTOTPRequired) {
		t.Fatalf("expected ErrTOTPRequired for password when totp_on_unlock=true, got %v", err)
	}
	if _, err := st.UnlockSession(ctx, sess2, "totp", recoveryCodes[1]); err != nil {
		t.Fatalf("totp unlock failed: %v", err)
	}

	// Relaxing any policy while TOTPOnSensitive=true must fail without a code, then succeed with one.
	relaxed := AuthPolicyUpdate{
		TOTPOnLogin:     true,
		TOTPOnUnlock:    false,
		TOTPOnFleet:     false,
		TOTPOnSensitive: true,
		IdleLockMinutes: 15,
	}
	if err := st.UpdateAuthPolicies(ctx, u.ID, relaxed, ""); !errors.Is(err, ErrTOTPRequired) {
		t.Fatalf("expected ErrTOTPRequired when relaxing policies without code, got %v", err)
	}
	if err := st.UpdateAuthPolicies(ctx, u.ID, relaxed, recoveryCodes[2]); err != nil {
		t.Fatalf("relax UpdateAuthPolicies with code: %v", err)
	}

	// Pause 2FA (recovery code allowed when pausing), then resume with a live TOTP code (recovery code rejected on resume).
	if err := st.SetTOTPEnabled(ctx, u.ID, false, recoveryCodes[3]); err != nil {
		t.Fatalf("pause 2FA: %v", err)
	}
	if err := st.SetTOTPEnabled(ctx, u.ID, true, recoveryCodes[4]); !errors.Is(err, ErrTOTPInvalid) {
		t.Fatalf("expected recovery code rejected when resuming 2FA, got %v", err)
	}
	resumeCode, _ := TOTPCodeForStep(secret, stepNow)
	if err := st.SetTOTPEnabled(ctx, u.ID, true, resumeCode); err != nil {
		t.Fatalf("resume 2FA with live code: %v", err)
	}
	uResumed, _ := st.GetUserByID(ctx, u.ID)
	if !uResumed.TOTPConfigured || !uResumed.TOTPEnabled || uResumed.TOTPSecret != secret {
		t.Fatalf("expected resumed 2FA with original secret preserved, got %+v", uResumed)
	}

	// Pause again and permanently remove 2FA using only current password (single-factor while paused).
	if err := st.SetTOTPEnabled(ctx, u.ID, false, recoveryCodes[4]); err != nil {
		t.Fatalf("second pause 2FA: %v", err)
	}
	if _, err := st.RemoveTOTP(ctx, u.ID, sess2, "wrong-pass", time.Hour, "ua", "127.0.0.1"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials removing paused 2FA with wrong password, got %v", err)
	}
	sess3, err := st.RemoveTOTP(ctx, u.ID, sess2, "initial-pass-123", time.Hour, "ua", "127.0.0.1")
	if err != nil || sess3 == "" {
		t.Fatalf("RemoveTOTP while paused failed: sess=%q err=%v", sess3, err)
	}
	uRemoved, _ := st.GetUserByID(ctx, u.ID)
	if uRemoved.TOTPConfigured || uRemoved.TOTPEnabled || uRemoved.TOTPSecret != "" {
		t.Fatalf("expected 2FA cleared after RemoveTOTP, got %+v", uRemoved)
	}
	if n, _ := st.CountUnusedRecoveryCodes(ctx, u.ID); n != 0 {
		t.Fatalf("expected 0 recovery codes after RemoveTOTP, got %d", n)
	}
}

func TestFleetDeviceDeleteTriggersAndPreviewConsumption(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t)

	site, err := st.CreateSite(ctx, "Lab", "lab", "")
	if err != nil {
		t.Fatalf("CreateSite: %v", err)
	}
	liveRack, err := st.CreateRack(ctx, Rack{SiteID: site.ID, Name: "Live Rack", UHeight: 24, Mode: "live"})
	if err != nil {
		t.Fatalf("CreateRack live: %v", err)
	}
	bpRack, err := st.CreateRack(ctx, Rack{SiteID: site.ID, Name: "BP Rack", UHeight: 24, Mode: "blueprint"})
	if err != nil {
		t.Fatalf("CreateRack blueprint: %v", err)
	}
	dev1, err := st.CreateDevice(ctx, Device{RackID: liveRack.ID, Name: "srv-1", Category: "server", UPosition: 1, UHeight: 2, Face: "front"}, nil)
	if err != nil {
		t.Fatalf("CreateDevice 1: %v", err)
	}
	dev2, err := st.CreateDevice(ctx, Device{RackID: liveRack.ID, Name: "srv-2", Category: "server", UPosition: 5, UHeight: 2, Face: "front"}, nil)
	if err != nil {
		t.Fatalf("CreateDevice 2: %v", err)
	}
	bpDev, err := st.CreateDevice(ctx, Device{RackID: bpRack.ID, Name: "bp-srv", Category: "server", UPosition: 1, UHeight: 2, Face: "front"}, nil)
	if err != nil {
		t.Fatalf("CreateDevice bp: %v", err)
	}

	// Linking a managed host to a Blueprint rack device must be refused.
	if _, err := st.CreateManagedHost(ctx, ManagedHost{
		Name: "bp-host", Address: "192.0.2.99", SSHPort: 22, SSHUser: "ops", Enabled: true, DeviceID: &bpDev.ID,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict linking host to blueprint device, got %v", err)
	}

	// Host 1 linked to dev1: DeleteDeviceInRack must bump config_version via trigger!
	h1, err := st.CreateManagedHost(ctx, ManagedHost{
		Name: "srv-1", Address: "192.0.2.11", SSHPort: 22, SSHUser: "ops", Enabled: true, DeviceID: &dev1.ID,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost h1: %v", err)
	}
	if err := st.DeleteDeviceInRack(ctx, liveRack.ID, dev1.ID); err != nil {
		t.Fatalf("DeleteDeviceInRack: %v", err)
	}
	h1After, err := st.GetManagedHost(ctx, h1.ID)
	if err != nil {
		t.Fatalf("GetManagedHost h1: %v", err)
	}
	if h1After.DeviceID != nil {
		t.Fatalf("expected DeviceID to be NULL after DeleteDeviceInRack, got %v", *h1After.DeviceID)
	}
	if h1After.ConfigVersion <= h1.ConfigVersion {
		t.Fatalf("expected DeleteDeviceInRack to bump config_version via trigger: before=%d after=%d", h1.ConfigVersion, h1After.ConfigVersion)
	}

	// Host 2 linked to dev2: DeleteRack cascade must ALSO bump config_version via trigger!
	h2, err := st.CreateManagedHost(ctx, ManagedHost{
		Name: "srv-2", Address: "192.0.2.12", SSHPort: 22, SSHUser: "ops", Enabled: true, DeviceID: &dev2.ID,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost h2: %v", err)
	}
	if err := st.DeleteRack(ctx, liveRack.ID); err != nil {
		t.Fatalf("DeleteRack: %v", err)
	}
	h2After, err := st.GetManagedHost(ctx, h2.ID)
	if err != nil {
		t.Fatalf("GetManagedHost h2: %v", err)
	}
	if h2After.DeviceID != nil || h2After.ConfigVersion <= h2.ConfigVersion {
		t.Fatalf("expected DeleteRack cascade to unlink and bump config_version: before=%d after=%d dev=%v", h2.ConfigVersion, h2After.ConfigVersion, h2After.DeviceID)
	}

	// Snapshot upsert preserves sudo_ready when sudo_probed=false and resets on SSH target change.
	if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{
		HostID: h1.ID, Reachable: true, SudoProbed: true, SudoReady: true, ArcusVersion: "0.20.0",
	}, h1After.ConfigVersion); err != nil {
		t.Fatalf("UpsertManagedHostSnapshot 1: %v", err)
	}
	if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{
		HostID: h1.ID, Reachable: true, SudoProbed: false, SudoReady: false, ArcusVersion: "0.20.1",
	}, h1After.ConfigVersion); err != nil {
		t.Fatalf("UpsertManagedHostSnapshot 2: %v", err)
	}
	snap, _ := st.GetManagedHostSnapshot(ctx, h1.ID)
	if !snap.SudoProbed || !snap.SudoReady {
		t.Fatalf("expected cached sudo_ready to be preserved when SudoProbed=false, got %+v", snap)
	}
	oldCfgVer := h1After.ConfigVersion
	h1After.Address = "192.0.2.111"
	h1After.AllowRemoteApply = true
	h1Retargeted, err := st.UpdateManagedHost(ctx, h1After)
	if err != nil {
		t.Fatalf("UpdateManagedHost target change: %v", err)
	}
	if h1Retargeted.AllowRemoteApply {
		t.Fatal("expected allow_remote_apply to be reset to false when SSH target changes")
	}
	if _, err := st.GetManagedHostSnapshot(ctx, h1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected stale snapshot deleted on SSH target change, got err=%v", err)
	}
	// A late snapshot refresh captured before the retarget (old config_version) MUST NOT recreate the snapshot.
	if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{
		HostID: h1.ID, Reachable: true, DotTracked: true, DotRepoRoot: "/stale/dot", StateDir: "/stale/state",
	}, oldCfgVer); err != nil {
		t.Fatalf("stale UpsertManagedHostSnapshot returned error: %v", err)
	}
	if _, err := st.GetManagedHostSnapshot(ctx, h1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected stale config_version snapshot write to be ignored, got err=%v", err)
	}

	// Preview consumption stored on preview.consumed_at survives pruning of apply rows!
	u, _ := st.CreateInitialUser(ctx, "admin", "password-123")
	sessRaw, _ := st.CreateSession(ctx, u.ID, time.Hour, "ua", "127.0.0.1")
	sess3, _ := st.GetSession(ctx, sessRaw)

	h1Cur, _ := st.GetManagedHost(ctx, h1.ID)
	h1Cur.AllowRemoteApply = true
	h1Cur, _ = st.UpdateManagedHost(ctx, h1Cur)
	_ = st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{
		HostID: h1Cur.ID, Reachable: true, SudoProbed: true, SudoReady: true, DotTracked: true, DotCommit: "0123456789abcdef0123456789abcdef01234567",
	}, h1Cur.ConfigVersion)

	planHash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	prevJob, err := st.CreateFleetJob(ctx, FleetJob{
		HostID:            h1Cur.ID,
		Kind:              "preview",
		Action:            "apply",
		Status:            "running",
		HostConfigVersion: h1Cur.ConfigVersion,
		HostMutationSeq:   h1Cur.MutationSeq,
	})
	if err != nil {
		t.Fatalf("CreateFleetJob preview: %v", err)
	}
	if err := st.CompleteFleetJob(ctx, prevJob.ID, FleetJobCompletion{
		Status:         "succeeded",
		ResultPlanHash: planHash,
	}); err != nil {
		t.Fatalf("CompleteFleetJob preview: %v", err)
	}

	applyJob, err := st.ClaimPreviewForApply(ctx, prevJob.ID, "admin", sess3.TokenHash, "", nil)
	if err != nil {
		t.Fatalf("ClaimPreviewForApply: %v", err)
	}
	// Mark applyJob finished and delete/prune it — preview MUST STILL be rejected because consumed_at is set on preview row!
	_ = st.CompleteFleetJob(ctx, applyJob.ID, FleetJobCompletion{Status: "succeeded"})
	if _, err := st.write.ExecContext(ctx, `DELETE FROM fleet_jobs WHERE id = ?`, applyJob.ID); err != nil {
		t.Fatalf("delete apply job: %v", err)
	}
	if _, err := st.ClaimPreviewForApply(ctx, prevJob.ID, "admin", sess3.TokenHash, "", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected already-consumed preview to remain unclaimable even after apply row deleted, got %v", err)
	}
}

func TestBackupManagedHostsExportValidateAndImport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t)

	site, _ := st.CreateSite(ctx, "Lab", "lab", "")
	rack, _ := st.CreateRack(ctx, Rack{SiteID: site.ID, Name: "Core", UHeight: 24, Mode: "live"})
	dev, _ := st.CreateDevice(ctx, Device{RackID: rack.ID, Name: "box1", Category: "server", UPosition: 1, UHeight: 2, Face: "front"}, nil)

	host, err := st.CreateManagedHost(ctx, ManagedHost{
		Name: "box1", Address: "192.0.2.20", SSHPort: 22, SSHUser: "ops",
		Enabled: true, AllowRemoteApply: true, Tags: "server,core", DeviceID: &dev.ID,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost: %v", err)
	}

	bundle, err := st.ExportConfig(ctx, "0.12.0")
	if err != nil {
		t.Fatalf("ExportConfig: %v", err)
	}
	if len(bundle.ManagedHosts) != 1 || bundle.ManagedHosts[0].DeviceRef == "" {
		t.Fatalf("expected 1 exported managed host with device_ref, got %+v", bundle.ManagedHosts)
	}

	// Duplicate SSH target in bundle must fail ValidateConfigBundle.
	bad := bundle
	bad.ManagedHosts = append([]BackupManagedHost(nil), bundle.ManagedHosts...)
	bad.ManagedHosts = append(bad.ManagedHosts, BackupManagedHost{
		Name: "box1-dup", Address: "192.0.2.20", SSHPort: 22, SSHUser: "ops", Enabled: true,
	})
	if err := ValidateConfigBundle(bad); err == nil {
		t.Fatal("expected ValidateConfigBundle to reject duplicate (address, ssh_port, ssh_user)")
	}

	// Merge import skips host with matching SSH target under a different name without altering existing allow_remote_apply.
	mergeBundle := bundle
	mergeBundle.ManagedHosts = []BackupManagedHost{
		{Name: "renamed-box1", Address: "192.0.2.20", SSHPort: 22, SSHUser: "ops", Enabled: true},
		{Name: "box2", Address: "192.0.2.21", SSHPort: 22, SSHUser: "ops", Enabled: true},
	}
	sum, err := st.ImportConfig(ctx, mergeBundle, ImportModeMerge)
	if err != nil {
		t.Fatalf("ImportConfig merge: %v", err)
	}
	if sum.ManagedHosts != 1 {
		t.Fatalf("expected 1 new merged host (skipping duplicate SSH target), got %d", sum.ManagedHosts)
	}
	existing, _ := st.GetManagedHost(ctx, host.ID)
	if !existing.AllowRemoteApply {
		t.Fatal("expected merge import to preserve existing host's allow_remote_apply")
	}

	// Replace import must refuse while a fleet job is running.
	runJob, _ := st.CreateFleetJob(ctx, FleetJob{HostID: host.ID, Kind: "status", Status: "running"})
	if _, err := st.ImportConfig(ctx, bundle, ImportModeReplace); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on replace import with running fleet job, got %v", err)
	}
	_ = st.CompleteFleetJob(ctx, runJob.ID, FleetJobCompletion{Status: "succeeded"})

	// Replace import succeeds once no job is running and ALWAYS forces allow_remote_apply = 0!
	repSum, err := st.ImportConfig(ctx, bundle, ImportModeReplace)
	if err != nil {
		t.Fatalf("ImportConfig replace: %v", err)
	}
	if repSum.ManagedHosts != 1 {
		t.Fatalf("expected 1 replaced managed host, got %d", repSum.ManagedHosts)
	}
	hosts, _ := st.ListManagedHosts(ctx)
	if len(hosts) != 1 || hosts[0].AllowRemoteApply || hosts[0].DeviceID == nil {
		t.Fatalf("expected replaced host with allow_remote_apply=false and relinked device_id, got %+v", hosts)
	}

	// Switching a linked rack to Blueprint must unlink the managed host and produce a self-validating export bundle.
	if err := st.SetRackMode(ctx, *hosts[0].RackID, "blueprint"); err != nil {
		t.Fatalf("SetRackMode blueprint: %v", err)
	}
	afterBP, _ := st.GetManagedHost(ctx, hosts[0].ID)
	if afterBP.DeviceID != nil || afterBP.ConfigVersion <= hosts[0].ConfigVersion {
		t.Fatalf("expected Blueprint transition to unlink host and bump config_version, got %+v", afterBP)
	}
	bpBundle, err := st.ExportConfig(ctx, "0.12.0")
	if err != nil {
		t.Fatalf("ExportConfig after blueprint switch: %v", err)
	}
	if err := ValidateConfigBundle(bpBundle); err != nil {
		t.Fatalf("exported bundle after Blueprint transition failed ValidateConfigBundle: %v", err)
	}

	// UpdateRack transitioning a live rack to Blueprint must ALSO unlink managed hosts and stay self-validating.
	sitesAfter, err := st.ListSites(ctx)
	if err != nil || len(sitesAfter) == 0 {
		t.Fatalf("ListSites after replace: %v (len=%d)", err, len(sitesAfter))
	}
	rack2, err := st.CreateRack(ctx, Rack{SiteID: sitesAfter[0].ID, Name: "Edge", UHeight: 24, Mode: "live"})
	if err != nil {
		t.Fatalf("CreateRack rack2: %v", err)
	}
	dev2, err := st.CreateDevice(ctx, Device{RackID: rack2.ID, Name: "edge-01", Category: "server", UPosition: 1, UHeight: 2, Face: "front"}, nil)
	if err != nil {
		t.Fatalf("CreateDevice dev2: %v", err)
	}
	hEdge, err := st.CreateManagedHost(ctx, ManagedHost{
		Name: "edge-01", Address: "192.0.2.30", SSHPort: 22, SSHUser: "ops", Enabled: true, DeviceID: &dev2.ID,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost edge-01: %v", err)
	}
	rack2.Mode = "blueprint"
	if err := st.UpdateRack(ctx, rack2); err != nil {
		t.Fatalf("UpdateRack to blueprint: %v", err)
	}
	hEdgeAfter, _ := st.GetManagedHost(ctx, hEdge.ID)
	if hEdgeAfter.DeviceID != nil || hEdgeAfter.ConfigVersion <= hEdge.ConfigVersion {
		t.Fatalf("expected UpdateRack blueprint transition to unlink host and bump config_version, got %+v", hEdgeAfter)
	}
	bpBundle2, err := st.ExportConfig(ctx, "0.12.0")
	if err != nil {
		t.Fatalf("ExportConfig after UpdateRack blueprint: %v", err)
	}
	if err := ValidateConfigBundle(bpBundle2); err != nil {
		t.Fatalf("exported bundle after UpdateRack blueprint failed ValidateConfigBundle: %v", err)
	}

	// Orphan recovery must flag needs_reconcile AND bump mutation_seq so pre-crash previews cannot be applied.
	seqBefore := hEdgeAfter.MutationSeq
	if _, err := st.CreateFleetJob(ctx, FleetJob{HostID: hEdgeAfter.ID, Kind: "apply", Status: "running"}); err != nil {
		t.Fatalf("CreateFleetJob orphan: %v", err)
	}
	unk, _, err := st.RecoverOrphanedFleetJobs(ctx)
	if err != nil || unk != 1 {
		t.Fatalf("RecoverOrphanedFleetJobs: unk=%d err=%v", unk, err)
	}
	hEdgeRec, _ := st.GetManagedHost(ctx, hEdgeAfter.ID)
	if !hEdgeRec.NeedsReconcile || hEdgeRec.MutationSeq <= seqBefore {
		t.Fatalf("expected RecoverOrphanedFleetJobs to set needs_reconcile and bump mutation_seq: before=%d after=%+v", seqBefore, hEdgeRec)
	}
}

func TestFleetDotFreshnessPersistenceAndReconciliation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t)

	shaOld := "1111111111111111111111111111111111111111"
	shaNew := "2222222222222222222222222222222222222222"
	shaOther := "3333333333333333333333333333333333333333"

	host, err := st.CreateManagedHost(ctx, ManagedHost{
		Name: "dot-box", Address: "192.0.2.40", SSHPort: 22, SSHUser: "ops", Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost: %v", err)
	}
	if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotBranch: "master", DotCommit: shaOld,
	}, host.ConfigVersion); err != nil {
		t.Fatalf("UpsertManagedHostSnapshot initial: %v", err)
	}

	// UpdateManagedHostDotFetch with stale config_version must be ignored.
	fetchedAt := time.Now().UTC().Truncate(time.Second)
	if err := st.UpdateManagedHostDotFetch(ctx, host.ID, host.ConfigVersion+99, "master", shaOld, shaNew, false, "", 3, 0, "", "", fetchedAt); err != nil {
		t.Fatalf("stale UpdateManagedHostDotFetch: %v", err)
	}
	snap, _ := st.GetManagedHostSnapshot(ctx, host.ID)
	if snap.DotFetchedAt != nil || snap.DotBehind != 0 {
		t.Fatalf("expected stale config_version fetch write ignored, got %+v", snap)
	}

	// Matching config_version persists behind/upstream/fetched_at/incoming_json.
	if err := st.UpdateManagedHostDotFetch(ctx, host.ID, host.ConfigVersion, "master", shaOld, shaNew, false, "", 3, 0, `["2222222 commit"]`, "", fetchedAt); err != nil {
		t.Fatalf("UpdateManagedHostDotFetch: %v", err)
	}
	snap, _ = st.GetManagedHostSnapshot(ctx, host.ID)
	if snap.DotBehind != 3 || snap.DotUpstreamCommit != shaNew || snap.DotFetchedAt == nil || snap.DotBranch != "master" {
		t.Fatalf("unexpected fetched snapshot: %+v", snap)
	}

	// Subsequent offline status check at the same dot_commit preserves upstream freshness.
	if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotBranch: "master", DotCommit: shaOld, PendingSteps: 1,
	}, host.ConfigVersion); err != nil {
		t.Fatalf("UpsertManagedHostSnapshot same commit: %v", err)
	}
	snap, _ = st.GetManagedHostSnapshot(ctx, host.ID)
	if snap.DotBehind != 3 || snap.DotUpstreamCommit != shaNew || snap.DotFetchedAt == nil || snap.PendingSteps != 1 {
		t.Fatalf("expected same-commit upsert to preserve dot freshness, got %+v", snap)
	}

	// Status check after dot_commit catches up to dot_upstream_commit reconciles dot_behind to 0 while keeping DotFetchedAt.
	if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotBranch: "master", DotCommit: shaNew,
	}, host.ConfigVersion); err != nil {
		t.Fatalf("UpsertManagedHostSnapshot caught up: %v", err)
	}
	snap, _ = st.GetManagedHostSnapshot(ctx, host.ID)
	if snap.DotBehind != 0 || snap.DotAhead != 0 || snap.DotUpstreamCommit != shaNew || snap.DotFetchedAt == nil {
		t.Fatalf("expected caught-up upsert to reconcile behind=0 and keep fetched_at, got %+v", snap)
	}

	// Moving dot_commit to an unrelated commit clears stale upstream metadata so we never display stale counts.
	if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotBranch: "master", DotCommit: shaOther,
	}, host.ConfigVersion); err != nil {
		t.Fatalf("UpsertManagedHostSnapshot moved elsewhere: %v", err)
	}
	snap, _ = st.GetManagedHostSnapshot(ctx, host.ID)
	if snap.DotUpstreamCommit != "" || snap.DotFetchedAt != nil || snap.DotBehind != 0 || snap.DotAhead != 0 || snap.DotIncomingJSON != "" {
		t.Fatalf("expected unrelated commit to clear stale upstream metadata, got %+v", snap)
	}
}

func TestFleetBatchAuthSurvivesIdleLockAndDirtyProxmoxGates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t)

	u, err := st.CreateInitialUser(ctx, "admin", "password123")
	if err != nil {
		t.Fatal(err)
	}
	rawTok, err := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := st.GetSession(ctx, rawTok)
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	v2JSON := `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","lock_held":false}`

	host, err := st.CreateManagedHost(ctx, ManagedHost{
		Name: "arch-clean", Address: "192.0.2.50", SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, DotTracked: true, DotBranch: "master", DotCommit: sha,
	}, host.ConfigVersion)
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, TendSnapshotUpdate{
		Version: "0.3.0", TendBin: TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, LockHeld: false, TendJSON: v2JSON,
	})

	// 1. Durable batch auth survives session idle-lock!
	batch, err := st.CreateFleetBatch(ctx, "upd-batch-1", "admin", sess.TokenHash, 2*time.Hour)
	if err != nil {
		t.Fatalf("CreateFleetBatch: %v", err)
	}
	batchJob, err := st.CreateTendRunJob(ctx, host.ID, "admin", sess.TokenHash, batch.ID, "run-batch-1", sha, "full")
	if err != nil {
		t.Fatalf("CreateTendRunJob batch: %v", err)
	}
	standaloneJob, err := st.CreateTendRunJob(ctx, host.ID, "admin", sess.TokenHash, "", "run-single-1", sha, "full")
	if err != nil {
		t.Fatalf("CreateTendRunJob standalone: %v", err)
	}
	if _, err := st.LockSession(ctx, rawTok); err != nil {
		t.Fatalf("LockSession: %v", err)
	}
	if _, _, err := st.StartMutationJob(ctx, standaloneJob.ID); !errors.Is(err, ErrSessionLocked) {
		t.Fatalf("expected standalone job to fail with ErrSessionLocked after lock, got %v", err)
	}
	if _, _, err := st.StartMutationJob(ctx, batchJob.ID); err != nil {
		t.Fatalf("expected batch job to survive idle lock, got %v", err)
	}

	if _, err := st.UnlockSession(ctx, rawTok, "password", "password123"); err != nil {
		t.Fatal(err)
	}

	// 2. Dirty dot blocks full mode, allows os_only mode!
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, TendSnapshotUpdate{
		Version: "0.3.0", TendBin: TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true,
		DotDirtySet: true, DotDirty: true, DotDirtyFiles: " M config/arcus/foo", TendJSON: v2JSON,
	})
	if _, err := st.CreateTendRunJob(ctx, host.ID, "admin", sess.TokenHash, "", "run-dirty-full", sha, "full"); err == nil {
		t.Fatal("expected full tend_run rejected on dirty dot")
	}
	if _, err := st.CreateTendRunJob(ctx, host.ID, "admin", sess.TokenHash, "", "run-dirty-os", "", "os_only"); err != nil {
		t.Fatalf("expected os_only allowed on dirty dot, got %v", err)
	}

	// 3. Proxmox blocks packages-enabled tend_run; Schema v1 blocks all tend_run.
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, TendSnapshotUpdate{
		Version: "0.3.0", TendBin: TendBinaryPackage, OSBackend: "apt", Proxmox: true, SudoProbed: true, SudoReady: true,
		DotDirtySet: true, DotDirty: false, TendJSON: v2JSON,
	})
	if _, err := st.CreateTendRunJob(ctx, host.ID, "admin", sess.TokenHash, "", "run-pve", sha, "full"); err == nil {
		t.Fatal("expected Proxmox host rejected for tend_run")
	}
	_ = st.UpdateManagedHostTendSnapshot(ctx, host.ID, host.ConfigVersion, TendSnapshotUpdate{
		Version: "0.1.0", TendBin: TendBinaryLocal, OSBackend: "pacman", Proxmox: false, SudoProbed: true, SudoReady: true,
		TendJSON: `{"schema_version":1,"tend_version":"0.1.0","lock_held":false}`,
	})
	if _, err := st.CreateTendRunJob(ctx, host.ID, "admin", sess.TokenHash, "", "run-v1", sha, "full"); err == nil {
		t.Fatal("expected Schema v1 host rejected for tend_run")
	}
}
