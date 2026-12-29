package fleet

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/config"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

// A change nobody could trace later must not reach the machine.
func TestNoRemoteChangeWithoutAuditEntry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "audit.db")
	storetest.Create(t, path)
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.ExecContext(ctx, `CREATE TRIGGER no_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}

	var ran []string
	dialer := &fakeDialer{fn: func(_ context.Context, _ bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
		ran = append(ran, cmd)
		return bpssh.ExecResult{}, errors.New("unexpected command")
	}}
	c := NewCoordinator(config.Config{SecureCookies: true}, st, dialer, nil, nil)
	defer c.Shutdown()
	host, err := st.CreateManagedHost(ctx, store.ManagedHost{Name: "app-01", Address: "app-01.lan", SSHUser: "ops", Enabled: true, AllowRemoteApply: true})
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	if err := st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: host.ID, Reachable: true, SudoReady: true, StateDir: "/home/ops/.local/state/arcus",
		DotTracked: true, DotRepoRoot: "/home/ops/dot", DotBranch: "master", DotCommit: sha,
	}, 0); err != nil {
		t.Fatal(err)
	}

	for kind, exec := range map[string]func(context.Context, store.ManagedHost, store.FleetJob, *runningHandle){
		"apply": c.execApply, "merge_plan": c.execMergePlan,
	} {
		job, err := st.CreateFleetJob(ctx, store.FleetJob{
			HostID: host.ID, Kind: kind, Actor: "admin", Status: "running", ExpectedPlanHash: strings.Repeat("b", 64),
		})
		if err != nil {
			t.Fatal(err)
		}
		if kind == "merge_plan" {
			job.TargetRef = sha
			job.PlanJSON = `{"branch":"master"}`
		}
		exec(ctx, host, job, &runningHandle{})
		got, err := st.GetFleetJob(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "failed" || !strings.Contains(got.ErrorText, "audit") {
			t.Errorf("%s ended as %q (%s), want failed because of the audit entry", kind, got.Status, got.ErrorText)
		}
	}
	if len(ran) > 0 {
		t.Errorf("reached the machine: %q", ran)
	}
}
