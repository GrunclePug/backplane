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

// RestartSettles is how long a host gets after a restart until what doesn't answer is worth an alert.
const RestartSettles = 5 * time.Minute

// SetHostAutoRestart turns the nightly restart of a host on or off. Turning it off ends a problem with
// the last one, because then nobody waits for that host any more.
func (s *Store) SetHostAutoRestart(ctx context.Context, hostID int64, on bool) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin restart switch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	host, err := loadManagedHostTx(ctx, tx, hostID)
	switch {
	case err != nil:
		return err
	case on && !host.AllowRemoteApply:
		return fmt.Errorf("%w: turn on remote apply for this machine first", ErrConflict)
	case on == host.AutoRestart:
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE managed_hosts SET auto_restart = ?, restart_problem = '', updated_at = CURRENT_TIMESTAMP WHERE id = ?`, boolToInt(on), hostID); err != nil {
		return fmt.Errorf("switch nightly restart of host %d: %w", hostID, err)
	}
	if err := dropRestartIncidentTx(ctx, tx, hostID, time.Now().UTC()); err != nil {
		return err
	}
	if on { // a restart that has been due for long only starts to be late now
		if _, err := tx.ExecContext(ctx,
			`UPDATE managed_host_snapshots SET restart_due_since = ? WHERE host_id = ? AND restart_due_since IS NOT NULL`, time.Now().UTC(), hostID); err != nil {
			return fmt.Errorf("start the wait of host %d for a restart: %w", hostID, err)
		}
	}
	return tx.Commit()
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

// RestartRunning reports whether a host is restarting or has just done so, so that what depends on it may
// be gone for a while: a host answers before all of its services do. A job that has lasted for longer than
// any restart may doesn't count, and neither does one that failed.
func (s *Store) RestartRunning(ctx context.Context) (bool, error) {
	var running bool
	now := time.Now().UTC()
	err := s.read.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM fleet_jobs WHERE kind = ?1 AND (status = 'running' AND started_at > ?2 OR status = 'succeeded' AND finished_at > ?3))`,
		RestartKind, now.Add(-20*time.Minute), now.Add(-RestartSettles)).Scan(&running)
	if err != nil {
		return false, fmt.Errorf("look for a running restart: %w", err)
	}
	return running, nil
}

// RestartFailedSince reports whether the restart of any host went wrong since then, also of one that was
// deleted or put in order in the meantime.
func (s *Store) RestartFailedSince(ctx context.Context, since time.Time) (bool, error) {
	var failed bool
	err := s.read.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM alert_events WHERE source_key LIKE 'fleet:%:restart' AND created_at >= ?)`, since.UTC()).Scan(&failed)
	if err != nil {
		return false, fmt.Errorf("look for failed restarts: %w", err)
	}
	return failed, nil
}

// RestartIncident is the alert about a host whose nightly restart went wrong.
func RestartIncident(h ManagedHost) Incident {
	return Incident{
		Key: restartKey(h.ID), Severity: "critical", Source: h.Name,
		Title: "The restart of " + h.Name + " went wrong",
		Message: h.RestartProblem + "\nNo machine restarts at night until a check finds this one in order. " +
			"If it's fine otherwise, restart it yourself or turn off its nightly restart.",
	}
}

// SyncRestartIncidents ends the alerts about restarts whose problem is over. It sends no notification about a
// host that doesn't take part any more, because nobody knows whether that one is back. It looks at the hosts
// and writes in one transaction, because a restart may fail at any moment.
func (s *Store) SyncRestartIncidents(ctx context.Context) (changed bool, err error) {
	open, err := s.openIncidents(ctx, "fleet:")
	if err != nil {
		return false, err
	}
	for key := range open {
		if !IsRestartIncident(key) {
			delete(open, key)
		}
	}
	if len(open) == 0 {
		return false, nil
	}
	err = s.incidentTx(ctx, func(tx *sql.Tx, now time.Time) error {
		for _, inc := range open {
			var id int64
			if _, err := fmt.Sscanf(inc.Key, "fleet:%d:restart", &id); err != nil {
				return fmt.Errorf("read incident key %q: %w", inc.Key, err)
			}
			host, err := loadManagedHostTx(ctx, tx, id)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if err == nil && host.RestartFailed() {
				continue
			}
			if gone := err != nil || !host.AutoRestart || !host.Enabled || host.RackMode == "blueprint"; gone {
				err = dropRestartIncidentTx(ctx, tx, id, now)
			} else {
				_, err = resolveProblemTx(ctx, tx, inc, now)
			}
			if err != nil {
				return err
			}
			changed = true
		}
		return nil
	})
	return changed && err == nil, err
}

// dropRestartIncidentTx ends the alert about the restart of a host without a word, because nobody has found out
// whether the host is in order.
func dropRestartIncidentTx(ctx context.Context, tx *sql.Tx, hostID int64, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE alert_events SET resolved_at = ? WHERE source_key = ? AND resolved_at IS NULL`,
		now, restartKey(hostID)); err != nil {
		return fmt.Errorf("drop the alert about the restart of host %d: %w", hostID, err)
	}
	return nil
}

func restartKey(hostID int64) string { return fmt.Sprintf("fleet:%d:restart", hostID) }

// IsRestartIncident reports whether an incident is about a restart that went wrong.
func IsRestartIncident(key string) bool {
	return strings.HasPrefix(key, "fleet:") && strings.HasSuffix(key, ":restart")
}

// failRestartTx records what went wrong with a restart and alerts at once. If the switch of the host has been
// turned off in the meantime, the alert ends with the next sync, because the host holds up nobody then.
func failRestartTx(ctx context.Context, tx *sql.Tx, hostID int64, problem string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `UPDATE managed_hosts SET restart_problem = ? WHERE id = ?`, strings.TrimSpace(problem), hostID); err != nil {
		return fmt.Errorf("record failed restart: %w", err)
	}
	host, err := loadManagedHostTx(ctx, tx, hostID)
	if err != nil {
		return err
	}
	if _, err := openIncidentTx(ctx, tx, RestartIncident(host), now); err != nil || host.RestartFailed() {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE managed_hosts SET restart_problem = '' WHERE id = ?`, hostID)
	return err
}
