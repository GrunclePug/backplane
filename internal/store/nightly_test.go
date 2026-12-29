package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const nightlySHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// nightlyHost adds a host that tend can update, with its switch on.
func nightlyHost(t *testing.T, st *Store, name string) ManagedHost {
	t.Helper()
	ctx := t.Context()
	h, err := st.CreateManagedHost(ctx, ManagedHost{Name: name, Address: name + ".example.invalid", SSHUser: "ops", Enabled: true, AllowRemoteApply: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{HostID: h.ID, Reachable: true, DotTracked: true, DotCommit: nightlySHA}, h.ConfigVersion); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateManagedHostTendSnapshot(ctx, h.ID, h.ConfigVersion, TendSnapshotUpdate{
		Version: "0.3.0", TendBin: TendBinaryPackage, SudoProbed: true, SudoReady: true,
		TendJSON: `{"schema_version":2,"features":{"packages":true,"dotfiles":true,"arcus":true}}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetHostAutoUpdate(ctx, h.ID, true); err != nil {
		t.Fatal(err)
	}
	return getHost(t, st, h.ID)
}

func getHost(t *testing.T, st *Store, id int64) ManagedHost {
	t.Helper()
	h, err := st.GetManagedHost(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// addJob stores a job that ended with status, started unless it never got that far.
func addJob(t *testing.T, st *Store, j FleetJob, status string, started bool) int64 {
	t.Helper()
	j.Status = "queued"
	made, err := st.CreateFleetJob(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	if started {
		if _, err := st.write.ExecContext(t.Context(), `UPDATE fleet_jobs SET started_at = ? WHERE id = ?`, time.Now().UTC(), made.ID); err != nil {
			t.Fatal(err)
		}
	}
	if status != "queued" {
		if err := st.CompleteFleetJob(t.Context(), made.ID, FleetJobCompletion{Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	return made.ID
}

func TestNightlySwitch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)
	h := nightlyHost(t, st, "a")
	if h.AutoUpdateSince == nil || time.Since(*h.AutoUpdateSince) > time.Minute {
		t.Fatalf("since = %v", h.AutoUpdateSince)
	}
	since := *h.AutoUpdateSince
	stored := func(id int64) bool {
		t.Helper()
		var on bool
		if err := st.read.QueryRowContext(ctx, `SELECT auto_update_since IS NOT NULL FROM managed_hosts WHERE id = ?`, id).Scan(&on); err != nil {
			t.Fatal(err)
		}
		return on
	}

	if err := st.SetHostAutoUpdate(ctx, h.ID, true); err != nil {
		t.Fatal(err)
	}
	h.Notes = "an edit that has nothing to do with it"
	h, err := st.UpdateManagedHost(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	if h.AutoUpdateSince == nil || !h.AutoUpdateSince.Equal(since) {
		t.Errorf("since = %v, want %v", h.AutoUpdateSince, since)
	}

	// Watched again after a pause, the machine hasn't missed the nights in between.
	h.Enabled = false
	if h, err = st.UpdateManagedHost(ctx, h); err != nil || h.AutoUpdateSince == nil {
		t.Fatalf("since = %v, %v", h.AutoUpdateSince, err)
	}
	h.Enabled = true
	if h, err = st.UpdateManagedHost(ctx, h); err != nil || h.AutoUpdateSince == nil || !h.AutoUpdateSince.After(since) {
		t.Errorf("since = %v, %v, want later than %v", h.AutoUpdateSince, err, since)
	}

	for name, edit := range map[string]func(*ManagedHost){
		"remote apply off": func(h *ManagedHost) { h.AllowRemoteApply = false },
		"other address":    func(h *ManagedHost) { h.Address = "192.0.2.44" },
		"other port":       func(h *ManagedHost) { h.SSHPort = 2222 },
		"other user":       func(h *ManagedHost) { h.SSHUser = "root" },
	} {
		t.Run(name, func(t *testing.T) {
			h := nightlyHost(t, st, "host-"+strings.ReplaceAll(name, " ", "-"))
			edit(&h)
			got, err := st.UpdateManagedHost(ctx, h)
			if err != nil {
				t.Fatal(err)
			}
			if got.AutoUpdateSince != nil || got.AllowRemoteApply || stored(h.ID) {
				t.Errorf("host = %+v, stored %v", got, stored(h.ID))
			}
			if err := st.SetHostAutoUpdate(ctx, h.ID, true); !errors.Is(err, ErrConflict) {
				t.Errorf("turned on without remote apply: %v", err)
			}
			got.AllowRemoteApply = true
			if got, err = st.UpdateManagedHost(ctx, got); err != nil || got.AutoUpdateSince != nil {
				t.Errorf("allowing remote apply again turned the switch on: %v, %v", got.AutoUpdateSince, err)
			}
		})
	}

	bundle, err := st.ExportConfig(ctx, "0.18.0")
	if err != nil {
		t.Fatal(err)
	}
	bundle.ManagedHosts = append(bundle.ManagedHosts, BackupManagedHost{Name: "new", Address: "192.0.2.45", SSHPort: 22, SSHUser: "ops", Enabled: true})
	if _, err := st.ImportConfig(ctx, bundle, ImportModeMerge); err != nil {
		t.Fatal(err)
	}
	if !stored(h.ID) {
		t.Error("merging a backup turned an existing host's switch off")
	}
	if _, err := st.ImportConfig(ctx, bundle, ImportModeReplace); err != nil {
		t.Fatal(err)
	}
	hosts, err := st.ListManagedHosts(ctx)
	if err != nil || len(hosts) == 0 {
		t.Fatal(hosts, err)
	}
	for _, h := range hosts {
		if stored(h.ID) || h.AllowRemoteApply {
			t.Errorf("%s came back from a backup able to update itself", h.Name)
		}
	}

	h = nightlyHost(t, st, "last")
	if err := st.SetHostAutoUpdate(ctx, h.ID, false); err != nil {
		t.Fatal(err)
	}
	if stored(h.ID) {
		t.Error("the switch is still on")
	}
}

// Nothing but the host's own switch stands behind a scheduled batch.
func TestScheduledBatchOnlyRunsUpdates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)
	a := nightlyHost(t, st, "a")
	manual := nightlyHost(t, st, "manual")
	if err := st.SetHostAutoUpdate(ctx, manual.ID, false); err != nil {
		t.Fatal(err)
	}
	batch, err := st.CreateScheduledBatch(ctx, "nightly-1", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	expired, err := st.CreateScheduledBatch(ctx, "nightly-0", time.Now().Add(-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	update := func(h ManagedHost, batchID, runID string) (FleetJob, error) {
		return st.CreateTendRunJob(ctx, h.ID, ActorSchedule, "", batchID, runID, nightlySHA, "full")
	}

	if _, err := update(manual, batch.ID, "r1"); !errors.Is(err, ErrConflict) {
		t.Errorf("queued on a host whose switch is off: %v", err)
	}
	if _, err := update(a, expired.ID, "r2"); !errors.Is(err, ErrSessionLocked) {
		t.Errorf("queued after the window: %v", err)
	}
	if _, err := update(a, "made-up", "r3"); err == nil {
		t.Error("queued with neither a batch nor a session")
	}
	// Not even next to a session that would do by itself.
	u, err := st.CreateInitialUser(ctx, "admin", "password-123")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateTendRunJob(ctx, a.ID, "admin", hashToken(raw), "made-up", "r3", nightlySHA, "full"); !errors.Is(err, ErrConflict) {
		t.Errorf("queued in a batch that doesn't exist: %v", err)
	}
	if _, err := st.CreateTendActionJob(ctx, a.ID, "tend_restart_service", ActorSchedule, "", "restart_service", "demo", false); err == nil {
		t.Error("restarted a service without a session")
	}
	if _, err := st.CreateMergePlanJob(ctx, a.ID, ActorSchedule, "", nightlySHA); err == nil {
		t.Error("queued a merge without a session")
	}

	job, err := update(a, batch.ID, "r4")
	if err != nil {
		t.Fatal(err)
	}
	if started, _, err := st.StartMutationJob(ctx, job.ID); err != nil || started.Status != "running" {
		t.Fatalf("start = %+v, %v", started, err)
	}
	if err := st.CompleteFleetJob(ctx, job.ID, FleetJobCompletion{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}

	refused := func(j FleetJob, want string) {
		t.Helper()
		if _, _, err := st.StartMutationJob(ctx, j.ID); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s started: %v", j.Kind, err)
		}
		got, err := st.GetFleetJob(ctx, j.ID)
		if err != nil || got.Status != "failed" || got.StartedAt != nil {
			t.Errorf("%s = %+v, %v", j.Kind, got, err)
		}
	}
	for _, kind := range []string{"apply", "on", "off", "rollback", "merge_plan", "tend_approve_aur", "tend_restart_service"} {
		j, err := st.CreateFleetJob(ctx, FleetJob{HostID: a.ID, Kind: kind, Actor: ActorSchedule, BatchID: batch.ID, HostConfigVersion: a.ConfigVersion})
		if err != nil {
			t.Fatal(err)
		}
		refused(j, "a scheduled batch can only run updates")
	}
	if job, err = update(a, batch.ID, "r5"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetHostAutoUpdate(ctx, a.ID, false); err != nil {
		t.Fatal(err)
	}
	refused(job, "nightly updates are off")
}

func TestHostRunsAndLatestActions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)
	a, b := nightlyHost(t, st, "a"), nightlyHost(t, st, "b")
	idle := nightlyHost(t, st, "idle")

	good := addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_run"}, "succeeded", true)
	bad := addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_run"}, "failed", true)
	addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_run"}, "failed", false)   // refused when it was due to start
	addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_run"}, "cancelled", true) // couldn't connect
	addJob(t, st, FleetJob{HostID: a.ID, Kind: "status"}, "succeeded", true)
	addJob(t, st, FleetJob{HostID: b.ID, Kind: "tend_run"}, "cancelled", false)
	if _, err := st.write.ExecContext(ctx, `UPDATE fleet_jobs SET created_at = ? WHERE kind = 'tend_run' AND status IN ('succeeded', 'failed') AND started_at IS NOT NULL`,
		time.Now().UTC().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	runs, err := st.ListHostRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r := runs[a.ID]; r.Last == nil || r.Last.ID != bad || r.LastSucceeded == nil || r.LastSucceeded.ID != good || time.Since(r.LastTry) > time.Minute {
		t.Errorf("a: %+v", r)
	}
	if r := runs[b.ID]; r.Last != nil || r.LastSucceeded != nil || r.LastTry.IsZero() {
		t.Errorf("b: %+v", r)
	}
	if _, ok := runs[idle.ID]; ok {
		t.Error("a host that was never updated has runs")
	}

	one, two := "demo@"+nightlySHA, "other@"+nightlySHA
	addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_approve_aur", TargetRef: one}, "failed", true)
	approved := addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_approve_aur", TargetRef: one}, "succeeded", true)
	restart := addJob(t, st, FleetJob{HostID: b.ID, Kind: "tend_restart_service", TargetRef: "web"}, "failed", true)
	waiting := addJob(t, st, FleetJob{HostID: b.ID, Kind: "tend_approve_aur", TargetRef: two}, "queued", false)
	actions, err := st.ListLatestActions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for _, j := range actions {
		got = append(got, j.ID)
	}
	if want := []int64{approved, restart, waiting}; len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("latest actions = %v, want %v", got, want)
	}
}

func TestActiveJobOfHostWithSeveral(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)
	h := nightlyHost(t, st, "a")
	status := func() ManagedHostWithStatus {
		t.Helper()
		hosts, err := st.ListManagedHostsWithStatus(ctx)
		if err != nil || len(hosts) != 1 {
			t.Fatal(hosts, err)
		}
		return hosts[0]
	}

	check, err := st.CreateFleetJob(ctx, FleetJob{HostID: h.ID, Kind: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.StartReadJob(ctx, check.ID); err != nil {
		t.Fatal(err)
	}
	// The first part of a check forgets whether tend is busy, until the last part has asked.
	if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{HostID: h.ID, Reachable: true}, h.ConfigVersion); err != nil {
		t.Fatal(err)
	}
	if s := status(); s.ActiveJob == nil || s.ActiveJob.ID != check.ID || s.ActiveJob.Changing() || s.Snapshot.TendLockHeld || s.Snapshot.TendUnknown {
		t.Errorf("during a check: job %+v, lock held %v, unknown %v", s.ActiveJob, s.Snapshot.TendLockHeld, s.Snapshot.TendUnknown)
	}
	if snap, _ := st.GetManagedHostSnapshot(ctx, h.ID); !snap.TendUnknown {
		t.Error("the stored state has to stay unknown until the check has asked")
	}

	run := addJob(t, st, FleetJob{HostID: h.ID, Kind: "tend_run"}, "queued", false)
	if s := status(); s.ActiveJob == nil || s.ActiveJob.ID != run || !s.ActiveJob.Changing() {
		t.Errorf("with an update waiting for the check: %+v", s.ActiveJob)
	}
	for _, id := range []int64{check.ID, run} {
		if err := st.CompleteFleetJob(ctx, id, FleetJobCompletion{Status: "failed"}); err != nil {
			t.Fatal(err)
		}
	}
	if s := status(); s.ActiveJob != nil || s.ActiveJob.Changing() || !s.Snapshot.TendUnknown {
		t.Errorf("after a check that didn't get to tend: %+v", s)
	}
}

func TestOpenIncidentsOrder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)
	for _, inc := range []Incident{
		{Key: "fleet:1:update", Severity: "warning", Title: "first warning"},
		{Key: "fleet:2:contact", Severity: "critical", Title: "first critical"},
		{Key: "fleet:3:update", Severity: "warning", Title: "solved"},
		{Key: "fleet:4:update", Severity: "warning", Title: "second warning"},
		{Key: "fleet:5:contact", Severity: "critical", Title: "second critical"},
	} {
		if _, err := st.OpenIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.ResolveIncident(ctx, "fleet:3:update", "solved", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.write.ExecContext(ctx, `INSERT INTO alert_events (severity, title) VALUES ('critical', 'a one-off message')`); err != nil {
		t.Fatal(err)
	}
	open, err := st.ListOpenIncidents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range open {
		got = append(got, a.Title)
	}
	if want := "first critical, second critical, first warning, second warning"; strings.Join(got, ", ") != want {
		t.Errorf("open incidents: %v", got)
	}
}

func TestPruneKeepsWhatTheHomePageNeeds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)
	a, b := nightlyHost(t, st, "a"), nightlyHost(t, st, "b")
	ref := "demo@" + nightlySHA
	for _, id := range []string{"used", "unused", "current"} {
		if _, err := st.CreateScheduledBatch(ctx, id, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	keep := map[int64]string{}
	drop := map[int64]string{}
	drop[addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_run"}, "succeeded", true)] = "older update"
	keep[addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_run", BatchID: "used"}, "succeeded", true)] = "last good update"
	drop[addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_run"}, "failed", true)] = "older failure"
	keep[addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_run"}, "failed", true)] = "last update"
	drop[addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_run"}, "failed", false)] = "refused update"
	drop[addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_run"}, "cancelled", true)] = "update that couldn't connect"
	keep[addJob(t, st, FleetJob{HostID: b.ID, Kind: "tend_run"}, "succeeded", true)] = "last update of another host"
	keep[addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_approve_aur", TargetRef: ref}, "succeeded", true)] = "approval"
	drop[addJob(t, st, FleetJob{HostID: a.ID, Kind: "tend_approve_aur", TargetRef: ref}, "failed", true)] = "failed approval"
	drop[addJob(t, st, FleetJob{HostID: a.ID, Kind: "status"}, "succeeded", true)] = "old check"
	keep[addJob(t, st, FleetJob{HostID: a.ID, Kind: "preview"}, "succeeded", true)] = "last preview"
	drop[addJob(t, st, FleetJob{HostID: a.ID, Kind: "preview", Actor: "api:script"}, "succeeded", true)] = "newer preview for an API token"
	old := time.Now().UTC().Add(-100 * 24 * time.Hour)
	if _, err := st.write.ExecContext(ctx, `UPDATE fleet_jobs SET created_at = ?`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := st.write.ExecContext(ctx, `UPDATE fleet_batches SET expires_at = ? WHERE id <> 'current'`, old); err != nil {
		t.Fatal(err)
	}
	keep[addJob(t, st, FleetJob{HostID: a.ID, Kind: "status"}, "succeeded", true)] = "new check"
	keep[addJob(t, st, FleetJob{HostID: a.ID, Kind: "preview", Actor: "api:script"}, "succeeded", true)] = "new preview for an API token"
	for _, j := range []FleetJob{{HostID: a.ID, Kind: "status"}, {HostID: a.ID, Kind: "preview", Actor: "api:script"}} {
		old := addJob(t, st, j, "succeeded", true)
		drop[old] = j.Kind + " from the day before yesterday"
		if _, err := st.write.ExecContext(ctx, `UPDATE fleet_jobs SET created_at = ? WHERE id = ?`, time.Now().UTC().Add(-48*time.Hour), old); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := st.PruneFleetJobs(ctx, 30*24*time.Hour, 500); err != nil {
		t.Fatal(err)
	}
	for id, what := range keep {
		if _, err := st.GetFleetJob(ctx, id); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	for id, what := range drop {
		if _, err := st.GetFleetJob(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s is still there (%v)", what, err)
		}
	}
	approved, err := st.ListApprovedAURCommits(ctx)
	if err != nil || !approved[ref] {
		t.Errorf("approved = %v, %v", approved, err)
	}
	var batches string
	if err := st.read.QueryRowContext(ctx, `SELECT group_concat(id) FROM (SELECT id FROM fleet_batches ORDER BY id)`).Scan(&batches); err != nil || batches != "current,used" {
		t.Errorf("batches = %q, %v", batches, err)
	}
}

func TestJobsOfAPITokensDontCountForTheLimit(t *testing.T) {
	st := openTestStore(t)
	h := nightlyHost(t, st, "a")
	older := addJob(t, st, FleetJob{HostID: h.ID, Kind: "preview", Actor: "admin"}, "failed", true)
	newer := addJob(t, st, FleetJob{HostID: h.ID, Kind: "preview", Actor: "admin"}, "failed", true)
	for range 3 {
		addJob(t, st, FleetJob{HostID: h.ID, Kind: "preview", Actor: "api:script"}, "succeeded", true)
	}
	if n, err := st.PruneFleetJobs(t.Context(), time.Hour, 1); err != nil || n != 1 {
		t.Errorf("pruned %d, %v", n, err)
	}
	if _, err := st.GetFleetJob(t.Context(), older); !errors.Is(err, ErrNotFound) {
		t.Errorf("the older job: %v", err)
	}
	if _, err := st.GetFleetJob(t.Context(), newer); err != nil {
		t.Errorf("the newer job: %v", err)
	}
}

func TestUpgradeToNightlyUpdates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "bp.db")
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	checked := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	ids := map[string]int64{}
	for name, lastErr := range map[string]string{
		"fine":    "",
		"off":     "ssh dial 192.0.2.7:22: connect: no route to host",
		"refuses": "ssh handshake 192.0.2.8:22: unable to authenticate",
	} {
		h := nightlyHost(t, st, name)
		ids[name] = h.ID
		if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{
			HostID: h.ID, CheckedAt: checked, Reachable: lastErr == "", LastError: lastErr, DotTracked: true, DotCommit: nightlySHA,
		}, h.ConfigVersion); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.write.ExecContext(ctx, `INSERT INTO fleet_batches (id, actor, authorized_at, expires_at, status) VALUES ('click', 'admin', '2026-12-01 10:00:00', '2099-12-01 12:00:00', 'running')`); err != nil {
		t.Fatal(err)
	}
	stepBack(t, st, 14)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if st, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for name, id := range ids {
		if h := getHost(t, st, id); h.AutoUpdateSince != nil || !h.AllowRemoteApply {
			t.Errorf("%s: %+v", name, h)
		}
		snap, err := st.GetManagedHostSnapshot(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if snap.CompleteAt != nil || snap.Answered != (name != "off") || (snap.UnreachableSince == nil) != (name == "fine") {
			t.Errorf("%s: complete %v, answered %v, unreachable since %v", name, snap.CompleteAt, snap.Answered, snap.UnreachableSince)
		}
		if s := snap.UnreachableSince; s != nil && !s.Equal(checked) {
			t.Errorf("%s: unreachable since %v, want %v", name, s, checked)
		}
	}
	// Batches from before belong to a session, so they still update a host whose switch is off.
	if _, err := st.CreateTendRunJob(ctx, ids["fine"], "admin", "", "click", "r1", nightlySHA, "full"); err != nil {
		t.Errorf("batch from before the upgrade: %v", err)
	}
}

func TestUpgradeKeepsWhetherTendIsBusy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := migratedDB(t)
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	type state struct{ held, unknown bool }
	want := map[int64]state{}
	for name, s := range map[string]state{"free": {}, "busy": {held: true}, "silent": {unknown: true}} {
		h := nightlyHost(t, st, name)
		want[h.ID] = s
		if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{HostID: h.ID, Reachable: true}, h.ConfigVersion); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateManagedHostTendSnapshot(ctx, h.ID, h.ConfigVersion, TendSnapshotUpdate{Version: "0.6.0", TendJSON: "{}", LockHeld: s.held}); err != nil {
			t.Fatal(err)
		}
		if s.unknown {
			if err := st.MarkManagedHostTendUnknown(ctx, h.ID, h.ConfigVersion); err != nil {
				t.Fatal(err)
			}
		}
	}
	stepBack(t, st, 17)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if st, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for id, w := range want {
		snap, err := st.GetManagedHostSnapshot(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got := (state{snap.TendLockHeld, snap.TendUnknown}); got != w {
			t.Errorf("host %d: %+v, want %+v", id, got, w)
		}
	}
}

// As long as tend may be running, a lost change isn't settled.
func TestLostChangeWaitsForTend(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)
	h := nightlyHost(t, st, "a")
	arcus := func() error {
		return st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{HostID: h.ID, Reachable: true}, h.ConfigVersion)
	}
	tend := func(version string, held bool) func() error {
		return func() error {
			return st.UpdateManagedHostTendSnapshot(ctx, h.ID, h.ConfigVersion, TendSnapshotUpdate{Version: version, TendJSON: "{}", LockHeld: held})
		}
	}
	silent := func() error { return st.MarkManagedHostTendUnknown(ctx, h.ID, h.ConfigVersion) }
	for _, tt := range []struct {
		name  string
		check []func() error
		free  bool
	}{
		{"tend is free", []func() error{arcus, tend("0.6.0", false)}, true},
		{"tend is busy", []func() error{arcus, tend("0.6.0", true)}, false},
		{"tend doesn't answer", []func() error{arcus, tend("0.6.0", false), silent}, false},
		{"tend hasn't been asked yet", []func() error{arcus, tend("0.6.0", false), arcus}, false},
		{"tend was busy and hasn't been asked since", []func() error{arcus, tend("0.6.0", true), arcus}, false},
		{"tend has never answered", []func() error{arcus, tend("", false), silent, arcus}, false},
		{"tend isn't installed", []func() error{arcus, silent, arcus, tend("", false)}, true},
	} {
		lose := func() int64 {
			t.Helper()
			id := addJob(t, st, FleetJob{HostID: h.ID, Kind: "tend_run"}, "outcome_unknown", true)
			if _, err := st.write.ExecContext(ctx, `UPDATE managed_hosts SET needs_reconcile = 1`); err != nil {
				t.Fatal(err)
			}
			return id
		}
		run := lose()
		for _, step := range tt.check {
			if err := step(); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.ClearHostReconcile(ctx, h.ID); (err == nil) != tt.free {
			t.Errorf("%s: settled by hand = %v", tt.name, err)
		}
		if _, err := st.write.ExecContext(ctx, `UPDATE managed_hosts SET needs_reconcile = 1`); err != nil {
			t.Fatal(err)
		}
		if err := st.ReconcileTendRunJob(ctx, run, h.ID, "succeeded", "", ""); err != nil {
			t.Fatal(err)
		}
		if settled := !getHost(t, st, h.ID).NeedsReconcile; settled != tt.free {
			t.Errorf("%s: settled by the report of the run = %v", tt.name, settled)
		}
	}
}

func TestTendSilentSince(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)
	h := nightlyHost(t, st, "a")
	arcus := func(reachable, busy bool) {
		t.Helper()
		if err := st.UpsertManagedHostSnapshot(ctx, ManagedHostSnapshot{HostID: h.ID, Reachable: reachable, Busy: busy}, h.ConfigVersion); err != nil {
			t.Fatal(err)
		}
	}
	silent := func() {
		t.Helper()
		if err := st.MarkManagedHostTendUnknown(ctx, h.ID, h.ConfigVersion); err != nil {
			t.Fatal(err)
		}
	}
	since := func() *time.Time {
		t.Helper()
		snap, err := st.GetManagedHostSnapshot(ctx, h.ID)
		if err != nil {
			t.Fatal(err)
		}
		return snap.TendSilentSince
	}

	arcus(true, false)
	if err := st.UpdateManagedHostTendSnapshot(ctx, h.ID, h.ConfigVersion, TendSnapshotUpdate{Version: "0.6.0", TendJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	arcus(true, true)
	if s := since(); s != nil {
		t.Errorf("silent since %v, but arcus was busy and tend wasn't asked", s)
	}

	arcus(true, false)
	silent()
	first := since()
	if first == nil {
		t.Fatal("tend didn't answer, and that isn't recorded")
	}
	arcus(true, true)
	arcus(true, false)
	silent()
	if s := since(); s == nil || !s.Equal(*first) {
		t.Errorf("silent since %v, want the first time, %v", s, first)
	}

	arcus(false, false)
	if s := since(); s != nil {
		t.Errorf("silent since %v, but the machine is off", s)
	}

	arcus(true, false)
	silent()
	if err := st.UpdateManagedHostTendSnapshot(ctx, h.ID, h.ConfigVersion, TendSnapshotUpdate{Version: "0.6.0", TendJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if s := since(); s != nil {
		t.Errorf("silent since %v, but tend has answered", s)
	}
}

func TestJobListLeavesOutBackgroundChecks(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	h := nightlyHost(t, st, "a")
	byHand := addJob(t, st, FleetJob{HostID: h.ID, Kind: "status", Actor: "admin"}, "failed", true)
	addJob(t, st, FleetJob{HostID: h.ID, Kind: "status", Actor: ActorPoller}, "succeeded", true)
	addJob(t, st, FleetJob{HostID: h.ID, Kind: "status", Actor: ActorPoller}, "failed", true)
	addJob(t, st, FleetJob{HostID: h.ID, Kind: "status", Actor: "api:script"}, "succeeded", true)
	running := addJob(t, st, FleetJob{HostID: h.ID, Kind: "status", Actor: ActorPoller}, "running", true)
	for _, id := range []int64{0, h.ID} {
		jobs, err := st.ListFleetJobs(t.Context(), id, 25)
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) != 2 || jobs[0].ID != running || jobs[1].ID != byHand {
			t.Errorf("host %d: jobs = %+v", id, jobs)
		}
	}
}
