package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// RestartKind is the kind of the job that restarts a host at night. It lasts from the question whether
// the host may restart until it is back.
const RestartKind = "tend_reboot"

// SetHostAutoRestart turns the nightly restart of a host on or off. Turning it off ends a problem with
// the last one, because then nobody waits for that host any more.
func (s *Store) SetHostAutoRestart(ctx context.Context, hostID int64, on bool) error {
	query := `UPDATE managed_hosts SET auto_restart = 0, restart_problem = '', updated_at = CURRENT_TIMESTAMP WHERE id = ?`
	if on {
		query = `UPDATE managed_hosts SET auto_restart = 1, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND allow_remote_apply != 0`
	}
	res, err := s.write.ExecContext(ctx, query, hostID)
	if err != nil {
		return fmt.Errorf("switch nightly restart of host %d: %w", hostID, err)
	}
	if n, _ := res.RowsAffected(); on && n == 0 {
		return fmt.Errorf("%w: turn on remote apply for this machine first", ErrConflict)
	}
	return nil
}

// CreateRestartJob queues the restart of a host as part of a scheduled batch. host is what the decision
// was made with, so a change since then refuses it.
func (s *Store) CreateRestartJob(ctx context.Context, host ManagedHost, batchID string) (FleetJob, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return FleetJob{}, fmt.Errorf("begin create restart tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	if _, err := verifyMutationAuthTx(ctx, tx, batchID, "", now); err != nil {
		return FleetJob{}, err
	}
	cur, err := loadManagedHostTx(ctx, tx, host.ID)
	if err != nil {
		return FleetJob{}, err
	}
	job := FleetJob{HostConfigVersion: host.ConfigVersion, HostMutationSeq: host.MutationSeq}
	if err := checkRestartTx(ctx, tx, cur, job); err != nil {
		return FleetJob{}, err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO fleet_jobs (host_id, batch_id, kind, actor, status, host_config_version, host_mutation_seq, created_at)
		 VALUES (?, ?, ?, ?, 'queued', ?, ?, ?)`,
		cur.ID, batchID, RestartKind, ActorSchedule, cur.ConfigVersion, cur.MutationSeq, now)
	if err != nil {
		return FleetJob{}, fmt.Errorf("insert restart job: %w", err)
	}
	id, _ := res.LastInsertId()
	created, err := getFleetJobTx(ctx, tx, id)
	if err != nil {
		return FleetJob{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetJob{}, fmt.Errorf("commit restart job: %w", err)
	}
	return created, nil
}

// checkRestartTx refuses a restart unless its host allows it, needs it and hasn't changed since the
// job was planned, no other change is under way on any host, and none is still in trouble after a restart.
func checkRestartTx(ctx context.Context, tx *sql.Tx, host ManagedHost, job FleetJob) error {
	if err := checkScheduledRun(host, RestartKind); err != nil {
		return err
	}
	if err := checkHostMutable(host, job.HostConfigVersion); err != nil {
		return err
	}
	if host.MutationSeq != job.HostMutationSeq {
		return fmt.Errorf("%w: host %s has changed in the meantime", ErrConflict, host.Name)
	}
	snap, err := loadSnapshotTx(ctx, tx, host.ID)
	if err != nil {
		return err
	}
	meta := parseTendSnapshotMeta(snap.TendJSON)
	switch {
	case !snap.Reachable:
		return fmt.Errorf("%w: host %s can't be reached", ErrConflict, host.Name)
	case snap.TendProxmox:
		return fmt.Errorf("%w: host %s is Proxmox VE, which is never restarted", ErrConflict, host.Name)
	case snap.TendVersion == "" || meta.ConfigError != "" || !meta.RebootAllowed:
		return fmt.Errorf("%w: host %s doesn't allow restarts", ErrConflict, host.Name)
	case !snap.TendRebootRequired:
		return fmt.Errorf("%w: host %s needs no restart", ErrConflict, host.Name)
	}
	var name string
	err = tx.QueryRowContext(ctx,
		`SELECT h.name FROM fleet_jobs j JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.status IN ('queued', 'running') AND j.kind NOT IN `+readJobKinds+` AND j.id <> ? LIMIT 1`, job.ID,
	).Scan(&name)
	if err == nil {
		return fmt.Errorf("%w: something is changing on %s", ErrConflict, name)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("look for running changes: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+selectManagedHostCols+fromManagedHostJoined+` WHERE h.restart_problem <> ''`)
	if err != nil {
		return fmt.Errorf("look for failed restarts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		h, err := scanManagedHost(rows)
		if err != nil {
			return err
		}
		if h.RestartFailed() {
			return fmt.Errorf("%w: the restart of %s went wrong", ErrConflict, h.Name)
		}
	}
	return rows.Err()
}

// refuseDuringRestartTx refuses a change while a host restarts: the next one may depend on that host.
func refuseDuringRestartTx(ctx context.Context, tx *sql.Tx) error {
	var name string
	err := tx.QueryRowContext(ctx,
		`SELECT h.name FROM fleet_jobs j JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.status IN ('queued', 'running') AND j.kind = ? LIMIT 1`, RestartKind,
	).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look for a running restart: %w", err)
	}
	return fmt.Errorf("%w: %s is restarting, so nothing else can change until it's back", ErrConflict, name)
}

// RestartRunning reports whether a host is restarting, so that what depends on it may be gone for a
// while. A job that has lasted for longer than any restart may doesn't count.
func (s *Store) RestartRunning(ctx context.Context) (bool, error) {
	var running bool
	err := s.read.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM fleet_jobs WHERE kind = ? AND status = 'running' AND started_at > ?)`,
		RestartKind, time.Now().UTC().Add(-15*time.Minute)).Scan(&running)
	if err != nil {
		return false, fmt.Errorf("look for a running restart: %w", err)
	}
	return running, nil
}

// RestartIncident is the alert about a host whose nightly restart went wrong.
func RestartIncident(h ManagedHost) Incident {
	return Incident{
		Key: fmt.Sprintf("fleet:%d:restart", h.ID), Severity: "critical", Source: h.Name,
		Title: "The restart of " + h.Name + " went wrong",
		Message: h.RestartProblem + "\nNo machine restarts at night until a check finds this one in order. " +
			"If it's fine otherwise, restart it yourself or turn off its nightly restart.",
	}
}

// failRestartTx records what went wrong with a restart and alerts at once, unless the switch of the
// host has been turned off in the meantime.
func failRestartTx(ctx context.Context, tx *sql.Tx, hostID int64, problem string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE managed_hosts SET restart_problem = ? WHERE id = ?`, strings.TrimSpace(problem), hostID); err != nil {
		return fmt.Errorf("record failed restart: %w", err)
	}
	host, err := loadManagedHostTx(ctx, tx, hostID)
	if err != nil {
		return err
	}
	if !host.RestartFailed() {
		_, err := tx.ExecContext(ctx, `UPDATE managed_hosts SET restart_problem = '' WHERE id = ?`, hostID)
		return err
	}
	_, err = openIncidentTx(ctx, tx, RestartIncident(host), now)
	return err
}
