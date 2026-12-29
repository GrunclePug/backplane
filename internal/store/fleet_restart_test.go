package store

import (
	"slices"
	"testing"
	"time"
)

// tendSays saves the answer of tend about a host.
func tendSays(t *testing.T, st *Store, h ManagedHost, u TendSnapshotUpdate) {
	t.Helper()
	u.Version = "0.7.0"
	if u.TendJSON == "" {
		u.TendJSON = `{"schema_version":2,"features":{"reboot":true},"advisories":{"reboot_required":` + map[bool]string{true: "true", false: "false"}[u.RebootRequired] + `}}`
	}
	if err := st.UpdateManagedHostTendSnapshot(t.Context(), h.ID, 0, u); err != nil {
		t.Fatal(err)
	}
}

func dueSince(t *testing.T, st *Store, h ManagedHost) *time.Time {
	t.Helper()
	snap, err := st.GetManagedHostSnapshot(t.Context(), h.ID)
	if err != nil {
		t.Fatal(err)
	}
	return snap.RestartDueSince
}

func TestRestartDueSince(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	h := nightlyHost(t, st, "a")
	if err := st.UpsertManagedHostSnapshot(t.Context(), ManagedHostSnapshot{HostID: h.ID, Reachable: true, CheckedAt: time.Now()}, 0); err != nil {
		t.Fatal(err)
	}
	tendSays(t, st, h, TendSnapshotUpdate{RebootRequired: true})
	first := dueSince(t, st, h)
	if first == nil {
		t.Fatal("a restart is due, but not on record")
	}
	time.Sleep(2 * time.Millisecond)

	// None of these answers says that the restart has happened.
	for name, u := range map[string]TendSnapshotUpdate{
		"still due":      {RebootRequired: true},
		"tend works":     {LockHeld: true},
		"config error":   {TendJSON: `{"schema_version":2,"config_error":"line 3","advisories":{"reboot_required":false}}`},
		"doesn't say it": {TendJSON: `{"schema_version":2,"features":{"reboot":true}}`},
	} {
		tendSays(t, st, h, u)
		if got := dueSince(t, st, h); got == nil || !got.Equal(*first) {
			t.Errorf("%s: due since %v, want %v", name, got, first)
		}
	}
	if err := st.UpdateManagedHostTendSnapshot(t.Context(), h.ID, 0, TendSnapshotUpdate{}); err != nil {
		t.Fatal(err)
	}
	if got := dueSince(t, st, h); got == nil || !got.Equal(*first) {
		t.Errorf("without tend: due since %v, want %v", got, first)
	}
	tendSays(t, st, h, TendSnapshotUpdate{RebootRequired: true})

	// It's only late from the moment Backplane may do it.
	if err := st.SetHostAutoRestart(t.Context(), h.ID, true); err != nil {
		t.Fatal(err)
	}
	second := dueSince(t, st, h)
	if second == nil || !second.After(*first) {
		t.Errorf("due since %v after the switch went on, want later than %v", second, first)
	}
	time.Sleep(2 * time.Millisecond)
	if err := st.SetHostAutoRestart(t.Context(), h.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := dueSince(t, st, h); got == nil || !got.Equal(*second) {
		t.Errorf("turning it on twice changed %v to %v", second, got)
	}
	tendSays(t, st, h, TendSnapshotUpdate{})
	if got := dueSince(t, st, h); got != nil {
		t.Errorf("due since %v, but none is due any more", got)
	}
}

func TestRestartIncidentEndsWithItsProblem(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)
	h := nightlyHost(t, st, "a")
	if err := st.SetHostAutoRestart(ctx, h.ID, true); err != nil {
		t.Fatal(err)
	}
	job := addJob(t, st, FleetJob{HostID: h.ID, Kind: RestartKind, Actor: ActorSchedule}, "queued", true)
	if err := st.CompleteFleetJob(ctx, job, FleetJobCompletion{Status: "failed", RestartProblem: "It isn't back."}); err != nil {
		t.Fatal(err)
	}
	open := func() int {
		t.Helper()
		list, err := st.ListOpenIncidents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	if changed, err := st.SyncRestartIncidents(ctx); changed || err != nil || open() != 1 {
		t.Fatalf("changed %v, %v, %d open, want the alert to stay", changed, err, open())
	}

	// Backplane says that it's over only if it knows that.
	if err := st.CreateAlertWebhook(ctx, "chat", "discord", "https://chat.invalid", ""); err != nil {
		t.Fatal(err)
	}
	told := func() (titles []string) {
		t.Helper()
		rows, err := st.read.QueryContext(ctx, `SELECT title FROM alert_deliveries ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var title string
			if err := rows.Scan(&title); err != nil {
				t.Fatal(err)
			}
			titles = append(titles, title)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return titles
	}
	for _, on := range []bool{false, true} { // too fast for a sync in between
		if err := st.SetHostAutoRestart(ctx, h.ID, on); err != nil {
			t.Fatal(err)
		}
	}
	if changed, err := st.SyncRestartIncidents(ctx); changed || err != nil || open() != 0 || len(told()) != 0 {
		t.Fatalf("switched off and on: changed %v, %v, %d open, told %q", changed, err, open(), told())
	}
	job = addJob(t, st, FleetJob{HostID: h.ID, Kind: RestartKind, Actor: ActorSchedule}, "queued", true)
	if err := st.CompleteFleetJob(ctx, job, FleetJobCompletion{Status: "failed", RestartProblem: "It isn't back."}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.write.ExecContext(ctx, `UPDATE managed_hosts SET restart_problem = ''`); err != nil { // as a good check does
		t.Fatal(err)
	}
	want := []string{"The restart of a went wrong", "Resolved: The restart of a went wrong"}
	if changed, err := st.SyncRestartIncidents(ctx); !changed || err != nil || open() != 0 || !slices.Equal(told(), want) {
		t.Fatalf("in order again: changed %v, %v, %d open, told %q, want %q", changed, err, open(), told(), want)
	}
}

func TestRestartRunning(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTestStore(t)
	h := nightlyHost(t, st, "a")
	job := addJob(t, st, FleetJob{HostID: h.ID, Kind: RestartKind, Actor: ActorSchedule}, "queued", true)
	now := time.Now().UTC()
	for _, tt := range []struct {
		name, status      string
		started, finished time.Duration // ago
		want              bool
	}{
		{"queued", "queued", 0, 0, false},
		{"running", "running", 5 * time.Minute, 0, true},
		{"running for too long", "running", 20 * time.Minute, 0, false},
		{"back a moment ago", "succeeded", 4 * time.Minute, time.Minute, true},
		{"back for a while", "succeeded", 9 * time.Minute, 6 * time.Minute, false},
		{"failed", "failed", 11 * time.Minute, time.Minute, false},
		{"was busy", "cancelled", time.Minute, time.Minute, false},
	} {
		if _, err := st.write.ExecContext(ctx, `UPDATE fleet_jobs SET status = ?, started_at = ?, finished_at = ? WHERE id = ?`,
			tt.status, now.Add(-tt.started), now.Add(-tt.finished), job); err != nil {
			t.Fatal(err)
		}
		if got, err := st.RestartRunning(ctx); err != nil || got != tt.want {
			t.Errorf("%s: %v, %v, want %v", tt.name, got, err, tt.want)
		}
	}
}
