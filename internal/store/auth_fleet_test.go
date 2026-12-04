package store

import (
	"context"
	"encoding/base32"
	"errors"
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
	if err != nil || !loadedA2.TOTPEnabled || loadedA2.IsElevated(time.Now().UTC()) {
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

	// Elevate session with next TOTP step (+1 within skew window) and verify queued fleet_jobs session_token_hash rewrite!
	host, err := st.CreateManagedHost(ctx, ManagedHost{
		Name: "host-a", Address: "192.0.2.10", SSHPort: 22, SSHUser: "arcus", Enabled: true, AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatalf("CreateManagedHost: %v", err)
	}
	queuedJob, err := st.CreateFleetJob(ctx, FleetJob{
		HostID:           host.ID,
		Kind:             "apply",
		Actor:            "admin",
		SessionTokenHash: loadedA2.TokenHash,
		Status:           "queued",
	})
	if err != nil {
		t.Fatalf("CreateFleetJob: %v", err)
	}

	nextCode, _ := TOTPCodeForStep(secret, time.Now().UTC().Unix()/30+1)
	sessA3, elevUntil, err := st.ElevateSession(ctx, u.ID, sessA2, "initial-pass-123", nextCode, time.Hour, "browser-A", "127.0.0.1")
	if err != nil {
		t.Fatalf("ElevateSession: %v", err)
	}
	if !elevUntil.After(time.Now().UTC().Add(14 * time.Minute)) {
		t.Fatalf("expected ~15m elevation window, got %v", elevUntil)
	}
	loadedA3, err := st.GetSession(ctx, sessA3)
	if err != nil || !loadedA3.IsElevated(time.Now().UTC()) {
		t.Fatalf("expected rotated elevated session, got %+v err=%v", loadedA3, err)
	}
	reloadedJob, err := st.GetFleetJob(ctx, queuedJob.ID)
	if err != nil {
		t.Fatalf("GetFleetJob: %v", err)
	}
	if reloadedJob.SessionTokenHash != loadedA3.TokenHash {
		t.Fatalf("expected queued job session_token_hash to be rewritten to %s, got %s", loadedA3.TokenHash, reloadedJob.SessionTokenHash)
	}

	// Lock clears elevation and reports affected row.
	if lockedOK, err := st.LockSession(ctx, sessA3); err != nil || !lockedOK {
		t.Fatalf("LockSession: ok=%v err=%v", lockedOK, err)
	}
	locked, _ := st.GetSession(ctx, sessA3)
	if locked.IsElevated(time.Now().UTC()) {
		t.Fatal("expected LockSession to clear elevated_until")
	}
	// Stale/rotated session token returns ok=false instead of silently succeeding.
	if lockedOK, err := st.LockSession(ctx, sessA2); err != nil || lockedOK {
		t.Fatalf("expected stale LockSession to return (false, nil), got (%v, %v)", lockedOK, err)
	}

	// CLI -reset-2fa disables TOTP and revokes all sessions.
	if err := st.ResetUser2FA(ctx, "admin"); err != nil {
		t.Fatalf("ResetUser2FA: %v", err)
	}
	uAfter, _ := st.GetUserByID(ctx, u.ID)
	if uAfter.TOTPEnabled || uAfter.TOTPSecret != "" {
		t.Fatalf("expected TOTP cleared after ResetUser2FA, got %+v", uAfter)
	}
	if _, err := st.GetSession(ctx, sessA3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected all sessions revoked after ResetUser2FA, got %v", err)
	}
}

func TestFleetDeviceDeleteTriggersAndPreviewConsumption(t *testing.T) {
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
	secret, _ := GenerateTOTPSecret()
	sessRaw, _ := st.CreateSession(ctx, u.ID, time.Hour, "ua", "127.0.0.1")
	_, _ = st.StartTOTPEnrollment(ctx, u.ID, "password-123", sessRaw, "127.0.0.1", "ua")
	c1, _ := TOTPCodeForStep(secret, time.Now().UTC().Unix()/30)
	_ = c1
	pending, _ := st.GetPendingTOTPEnrollment(ctx, u.ID, sessRaw)
	cEnroll, _ := TOTPCode(pending, time.Now().UTC())
	sessRaw2, _, err := st.ConfirmTOTPEnrollment(ctx, u.ID, sessRaw, cEnroll, time.Hour, "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("ConfirmTOTPEnrollment: %v", err)
	}
	cElev, _ := TOTPCodeForStep(pending, time.Now().UTC().Unix()/30+1)
	sessRaw3, _, err := st.ElevateSession(ctx, u.ID, sessRaw2, "password-123", cElev, time.Hour, "ua", "127.0.0.1")
	if err != nil {
		t.Fatalf("ElevateSession: %v", err)
	}
	sess3, _ := st.GetSession(ctx, sessRaw3)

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
	if _, err := st.db.ExecContext(ctx, `DELETE FROM fleet_jobs WHERE id = ?`, applyJob.ID); err != nil {
		t.Fatalf("delete apply job: %v", err)
	}
	if _, err := st.ClaimPreviewForApply(ctx, prevJob.ID, "admin", sess3.TokenHash, "", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected already-consumed preview to remain unclaimable even after apply row deleted, got %v", err)
	}
}

func TestBackupManagedHostsExportValidateAndImport(t *testing.T) {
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
	if err := st.UpdateManagedHostDotFetch(ctx, host.ID, host.ConfigVersion+99, "master", shaOld, shaNew, false, 3, 0, "", fetchedAt); err != nil {
		t.Fatalf("stale UpdateManagedHostDotFetch: %v", err)
	}
	snap, _ := st.GetManagedHostSnapshot(ctx, host.ID)
	if snap.DotFetchedAt != nil || snap.DotBehind != 0 {
		t.Fatalf("expected stale config_version fetch write ignored, got %+v", snap)
	}

	// Matching config_version persists behind/upstream/fetched_at.
	if err := st.UpdateManagedHostDotFetch(ctx, host.ID, host.ConfigVersion, "master", shaOld, shaNew, false, 3, 0, "", fetchedAt); err != nil {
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
	if snap.DotUpstreamCommit != "" || snap.DotFetchedAt != nil || snap.DotBehind != 0 || snap.DotAhead != 0 {
		t.Fatalf("expected unrelated commit to clear stale upstream metadata, got %+v", snap)
	}
}
