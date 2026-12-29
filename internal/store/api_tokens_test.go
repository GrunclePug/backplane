package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const tokenTestPassword = "super-secret-pass"

func makeToken(t *testing.T, st *Store, userID int64, name, scope string) string {
	t.Helper()
	raw, err := st.CreateAPIToken(context.Background(), userID, name, scope, time.Hour, tokenTestPassword)
	if err != nil {
		t.Fatalf("create token %s: %v", name, err)
	}
	return raw
}

func TestAPITokenLife(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u, err := st.CreateInitialUser(ctx, "admin", tokenTestPassword)
	if err != nil {
		t.Fatal(err)
	}

	raw := makeToken(t, st, u.ID, "laptop", ScopeRead)
	if !strings.HasPrefix(raw, "bp_") || len(raw) != 3+64 {
		t.Fatalf("token %q", raw)
	}
	var stored string
	if err := st.read.QueryRowContext(ctx, `SELECT token_hash FROM api_tokens`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != hashToken(raw) || strings.Contains(stored, raw[3:]) {
		t.Fatalf("the database keeps %q", stored)
	}

	lastUse := func() time.Time {
		t.Helper()
		list, err := st.ListAPITokens(ctx, u.ID)
		if err != nil || len(list) != 1 || list[0].LastUsedAt == nil {
			t.Fatalf("list = %+v, %v", list, err)
		}
		return *list[0].LastUsedAt
	}
	got, err := st.UseAPIToken(ctx, raw)
	if err != nil || got.Name != "laptop" || got.UserID != u.ID || got.Actor() != "api:laptop" {
		t.Fatalf("use token = %+v, %v", got, err)
	}
	// Its last use is good to the minute, so that a busy script doesn't write all the time.
	for _, tt := range []struct {
		ago   time.Duration
		moves bool
	}{{30 * time.Second, false}, {2 * time.Minute, true}} {
		before := time.Now().UTC().Add(-tt.ago)
		if _, err := st.write.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ?`, before); err != nil {
			t.Fatal(err)
		}
		if _, err := st.UseAPIToken(ctx, raw); err != nil {
			t.Fatal(err)
		}
		if moved := lastUse().After(before); moved != tt.moves {
			t.Errorf("used again after %s: noted %v, want %v", tt.ago, moved, tt.moves)
		}
	}
	for _, bad := range []string{"", "bp_", raw[3:], raw + "0", strings.ToUpper(raw), stored} {
		if _, err := st.UseAPIToken(ctx, bad); !errors.Is(err, ErrNotFound) {
			t.Errorf("use %q: %v", bad, err)
		}
	}

	if _, err := st.RevokeAPIToken(ctx, u.ID+1, got.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoked someone else's token: %v", err)
	}
	if name, err := st.RevokeAPIToken(ctx, u.ID, got.ID); err != nil || name != "laptop" {
		t.Fatalf("revoke = %q, %v", name, err)
	}
	if _, err := st.UseAPIToken(ctx, raw); !errors.Is(err, ErrNotFound) {
		t.Errorf("use a revoked token: %v", err)
	}
}

// The jobs of a user with such a name would pass for those of a token, which are soon deleted.
func TestUsernameIsNoToken(t *testing.T) {
	st := openTestStore(t)
	if _, err := st.CreateInitialUser(t.Context(), "api:me", tokenTestPassword); err == nil || errors.Is(err, ErrSetupComplete) {
		t.Errorf("a user named like a token: %v", err)
	}
	// Backplane tries the name in its environment at every start, and has to start with an old one too.
	if _, err := st.CreateInitialUser(t.Context(), "admin", tokenTestPassword); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInitialUser(t.Context(), "api:me", tokenTestPassword); !errors.Is(err, ErrSetupComplete) {
		t.Errorf("the same name after the setup: %v", err)
	}
}

func TestAPITokenExpires(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u, err := st.CreateInitialUser(ctx, "admin", tokenTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	raw := makeToken(t, st, u.ID, "laptop", ScopeRead)
	if _, err := st.write.ExecContext(ctx, `UPDATE api_tokens SET expires_at = ?`, time.Now().UTC().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UseAPIToken(ctx, raw); !errors.Is(err, ErrNotFound) {
		t.Errorf("use an expired token: %v", err)
	}
	if list, _ := st.ListAPITokens(ctx, u.ID); len(list) != 1 {
		t.Errorf("an expired token is no longer listed")
	}
}

func TestAPITokenScopes(t *testing.T) {
	for _, tt := range []struct {
		has, needs string
		want       bool
	}{
		{ScopeRead, ScopeRead, true},
		{ScopeRead, ScopePreview, false},
		{ScopePreview, ScopeRead, true},
		{ScopePreview, ScopePreview, true},
		{"", ScopeRead, false},
		{ScopePreview, "apply", false},
	} {
		if got := (APIToken{Scope: tt.has}).Allows(tt.needs); got != tt.want {
			t.Errorf("%q allows %q = %v", tt.has, tt.needs, got)
		}
	}
}

func TestCreateAPITokenRefuses(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u, err := st.CreateInitialUser(ctx, "admin", tokenTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	makeToken(t, st, u.ID, "taken", ScopeRead)
	for _, tt := range []struct {
		why, name, scope string
		ttl              time.Duration
		credential       string
		want             error
	}{
		{"wrong password", "a", ScopeRead, time.Hour, "nope", ErrInvalidCredentials},
		{"no password", "a", ScopeRead, time.Hour, "", ErrInvalidCredentials},
		{"name taken", "taken", ScopeRead, time.Hour, tokenTestPassword, ErrConflict},
		{"no name", "", ScopeRead, time.Hour, tokenTestPassword, nil},
		{"name with a space", "my laptop", ScopeRead, time.Hour, tokenTestPassword, nil},
		{"name with a line break", "laptop\n", ScopeRead, time.Hour, tokenTestPassword, nil},
		{"long name", strings.Repeat("a", 41), ScopeRead, time.Hour, tokenTestPassword, nil},
		{"unknown scope", "a", "apply", time.Hour, tokenTestPassword, nil},
		{"no lifetime", "a", ScopeRead, 0, tokenTestPassword, nil},
		{"too long", "a", ScopeRead, 2 * 366 * 24 * time.Hour, tokenTestPassword, nil},
	} {
		raw, err := st.CreateAPIToken(ctx, u.ID, tt.name, tt.scope, tt.ttl, tt.credential)
		if err == nil || raw != "" || tt.want != nil && !errors.Is(err, tt.want) {
			t.Errorf("%s: %q, %v", tt.why, raw, err)
		}
	}
	if list, _ := st.ListAPITokens(ctx, u.ID); len(list) != 1 {
		t.Errorf("%d tokens", len(list))
	}
}

func TestCreateAPITokenWithTwoFactor(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)
	u, err := st.CreateInitialUser(ctx, "admin", tokenTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(ctx, u.ID, time.Hour, "", "")
	if err != nil {
		t.Fatal(err)
	}
	secret, err := st.StartTOTPEnrollment(ctx, u.ID, tokenTestPassword, sess, "", "")
	if err != nil {
		t.Fatal(err)
	}
	step := time.Now().Unix() / 30
	enroll, _ := TOTPCodeForStep(secret, step-1)
	if _, _, err := st.ConfirmTOTPEnrollment(ctx, u.ID, sess, enroll, time.Hour, "", ""); err != nil {
		t.Fatal(err)
	}
	code, _ := TOTPCodeForStep(secret, step)
	for _, tt := range []struct {
		why, name, credential string
		want                  error
	}{
		{"the password is no longer enough", "script", tokenTestPassword, ErrTOTPInvalid},
		{"a code", "script", code, nil},
		{"the same code again", "other", code, ErrTOTPInvalid},
	} {
		if raw, err := st.CreateAPIToken(ctx, u.ID, tt.name, ScopeRead, time.Hour, tt.credential); !errors.Is(err, tt.want) || (raw == "") != (tt.want != nil) {
			t.Errorf("%s: %v, want %v", tt.why, err, tt.want)
		}
	}

	// With codes only for signing in, the password is enough again.
	next, _ := TOTPCodeForStep(secret, step+1)
	if err := st.UpdateAuthPolicies(ctx, u.ID, AuthPolicyUpdate{TOTPOnLogin: true, IdleLockMinutes: 15}, next); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateAPIToken(ctx, u.ID, "other", ScopeRead, time.Hour, tokenTestPassword); err != nil {
		t.Errorf("the password, with codes only for signing in: %v", err)
	}
}

func TestAccountRecoveryRevokesAPITokens(t *testing.T) {
	ctx := context.Background()
	for name, recoverAccount := range map[string]func(*Store, User) error{
		"new password": func(st *Store, u User) error {
			sess, err := st.CreateSession(ctx, u.ID, time.Hour, "", "")
			if err != nil {
				return err
			}
			_, err = st.ChangePasswordAndRotate(ctx, u.ID, sess, tokenTestPassword, "brand-new-secret", time.Hour, "", "")
			return err
		},
		"reset from the command line": func(st *Store, u User) error { return st.ResetUser2FA(ctx, u.Username) },
	} {
		st := openTestStore(t)
		u, err := st.CreateInitialUser(ctx, "admin", tokenTestPassword)
		if err != nil {
			t.Fatal(err)
		}
		raw := makeToken(t, st, u.ID, "laptop", ScopePreview)
		if err := recoverAccount(st, u); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := st.UseAPIToken(ctx, raw); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: the token still works: %v", name, err)
		}
	}
}

func TestConfigExportLeavesOutAPITokens(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	u, err := st.CreateInitialUser(ctx, "admin", tokenTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	raw := makeToken(t, st, u.ID, "export-canary", ScopeRead)
	bundle, err := st.ExportConfig(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{raw, hashToken(raw), "export-canary"} {
		if bytes.Contains(out, []byte(secret)) {
			t.Errorf("the export has %q", secret)
		}
	}
}

func TestJobsOfAPITokensStayInTheBackground(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)
	a, b := nightlyHost(t, st, "a"), nightlyHost(t, st, "b")
	mine := addJob(t, st, FleetJob{HostID: a.ID, Kind: "preview", Actor: "admin"}, "succeeded", true)
	checked := addJob(t, st, FleetJob{HostID: a.ID, Kind: "status", Actor: "api:script"}, "succeeded", true)
	var ids []int64
	for range keepTokenJobs + 2 {
		ids = append(ids, addJob(t, st, FleetJob{HostID: a.ID, Kind: "preview", Actor: "api:script", HostConfigVersion: a.ConfigVersion, HostMutationSeq: a.MutationSeq}, "succeeded", true))
	}
	running := addJob(t, st, FleetJob{HostID: a.ID, Kind: "status", Actor: "api:script"}, "queued", false)
	other := addJob(t, st, FleetJob{HostID: b.ID, Kind: "preview", Actor: "api:script", HostConfigVersion: b.ConfigVersion, HostMutationSeq: b.MutationSeq}, "failed", true)

	host := func() ManagedHostWithStatus {
		t.Helper()
		hosts, err := st.ListManagedHostsWithStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return hosts[0]
	}
	if h := host(); h.LatestPreview == nil || h.LatestPreview.ID != mine || h.ActiveJob == nil || h.ActiveJob.ID != running || h.Occupied() {
		t.Errorf("latest preview %+v, active job %+v, occupied %v", h.LatestPreview, h.ActiveJob, h.Occupied())
	}
	clicked := addJob(t, st, FleetJob{HostID: a.ID, Kind: "status", Actor: "admin"}, "queued", false)
	if h := host(); h.ActiveJob.ID != clicked || !h.Occupied() {
		t.Errorf("active job %+v, want the one that was clicked", h.ActiveJob)
	}

	// One that took long counts from its end.
	if _, err := st.write.ExecContext(ctx, `UPDATE fleet_jobs SET created_at = ? WHERE id = ?`, time.Now().UTC().Add(-2*time.Hour), other); err != nil {
		t.Fatal(err)
	}
	hourAgo, soon := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	for _, tt := range []struct {
		what  string
		host  int64
		kind  string
		since time.Time
		want  int64
	}{
		{"the newest preview", a.ID, "preview", hourAgo, ids[len(ids)-1]},
		{"no preview that new", a.ID, "preview", soon, 0},
		{"a check that waits, however old", a.ID, "status", soon, running},
		{"another host", b.ID, "preview", hourAgo, other},
		{"nothing of that kind", b.ID, "status", hourAgo, 0},
	} {
		j, err := st.RecentTokenJob(ctx, tt.host, tt.kind, tt.since)
		if j.ID != tt.want || (tt.want == 0) != errors.Is(err, ErrNotFound) {
			t.Errorf("%s = job %d, %v, want job %d", tt.what, j.ID, err, tt.want)
		}
	}

	if err := st.TrimTokenJobs(ctx, a.ID, "preview"); err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if _, err := st.GetFleetJob(ctx, id); (i < 2) != errors.Is(err, ErrNotFound) {
			t.Errorf("preview %d of %d: %v", i+1, len(ids), err)
		}
	}
	for _, id := range []int64{mine, checked, running, clicked, other} {
		if _, err := st.GetFleetJob(ctx, id); err != nil {
			t.Errorf("job %d: %v", id, err)
		}
	}
}
