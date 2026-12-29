package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	// TendBinaryPackage is the package-managed tend path (e.g., Arch own-build).
	TendBinaryPackage = "/usr/bin/tend"
	// TendBinaryLocal is the standalone release tend path (e.g., Debian/Ubuntu).
	TendBinaryLocal = "/usr/local/bin/tend"
)

var (
	tendRunIDRe       = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	tendServiceNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	aurPkgBaseNameRe  = regexp.MustCompile(`^[a-z0-9@_+][a-z0-9@._+-]*$`)
)

// ValidateTendBin ensures path is strictly one of the two allowlisted root-owned tend paths.
func ValidateTendBin(path string) error {
	switch path {
	case TendBinaryPackage, TendBinaryLocal:
		return nil
	default:
		return fmt.Errorf("invalid tend binary path %q", path)
	}
}

// ValidateTendServiceName checks that name matches tend's [[service]] name grammar.
func ValidateTendServiceName(name string) error {
	if !tendServiceNameRe.MatchString(name) {
		return fmt.Errorf("invalid tend service name %q", name)
	}
	return nil
}

type tendSnapshotMeta struct {
	SchemaVersion   int
	ConfigError     string
	PackagesEnabled bool
	DotfilesEnabled bool
	ArcusEnabled    bool
	RebootAllowed   bool  // by the machine itself
	RebootRequired  *bool // nil if tend didn't say
}

func parseTendSnapshotMeta(raw string) tendSnapshotMeta {
	// Default to Schema v2 metadata when TendJSON is empty.
	def := tendSnapshotMeta{
		SchemaVersion:   2,
		PackagesEnabled: true,
		DotfilesEnabled: true,
		ArcusEnabled:    true,
	}
	if strings.TrimSpace(raw) == "" || raw == "{}" {
		return def
	}
	var doc struct {
		SchemaVersion int    `json:"schema_version"`
		ConfigError   string `json:"config_error"`
		Features      struct {
			Packages bool   `json:"packages"`
			Dotfiles bool   `json:"dotfiles"`
			Arcus    bool   `json:"arcus"`
			AUR      string `json:"aur"`
			Reboot   bool   `json:"reboot"`
		} `json:"features"`
		Advisories struct {
			RebootRequired *bool `json:"reboot_required"`
		} `json:"advisories"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return def
	}
	if doc.SchemaVersion >= 2 {
		cfgErr := strings.TrimSpace(doc.ConfigError)
		if runes := []rune(cfgErr); len(runes) > 200 {
			cfgErr = string(runes[:199]) + "…"
		}
		return tendSnapshotMeta{
			SchemaVersion:   doc.SchemaVersion,
			ConfigError:     cfgErr,
			PackagesEnabled: doc.Features.Packages,
			DotfilesEnabled: doc.Features.Dotfiles,
			ArcusEnabled:    doc.Features.Arcus,
			RebootAllowed:   doc.Features.Reboot,
			RebootRequired:  doc.Advisories.RebootRequired,
		}
	}
	return tendSnapshotMeta{SchemaVersion: doc.SchemaVersion}
}

// ValidateTendRunID checks that id is safe as a tend --run-id value.
func ValidateTendRunID(id string) error {
	if !tendRunIDRe.MatchString(id) || id == "." || id == ".." {
		return fmt.Errorf("invalid tend run_id %q", id)
	}
	return nil
}

// ValidateAURPkgBase checks that pkgbase follows Arch/AUR package base naming rules.
func ValidateAURPkgBase(pkgbase string) error {
	if len(pkgbase) == 0 || len(pkgbase) > 128 || !aurPkgBaseNameRe.MatchString(pkgbase) {
		return fmt.Errorf("invalid AUR pkgbase %q", pkgbase)
	}
	return nil
}

// TendSnapshotUpdate holds tend check fields persisted onto managed_host_snapshots.
type TendSnapshotUpdate struct {
	Version         string
	TendBin         string
	OSBackend       string
	Proxmox         bool
	SudoProbed      bool
	SudoReady       bool
	PackagesCount   int
	PackagesMajor   int
	AURCount        int
	AURFlagged      int
	RebootRequired  bool
	ServicesPending int
	LockHeld        bool
	TendJSON        string
	DotDirtySet     bool   // true when tend check reported canonical dot readiness
	DotDirty        bool   // canonical dirty status from tend check
	DotDirtyFiles   string // newline-delimited dirty file paths from tend check
}

// UpdateManagedHostTendSnapshot updates tend status columns on a host's snapshot,
// guarded by expectedConfigVersion. When u.SudoProbed is false, previously cached
// tend_sudo_probed/tend_sudo_ready values are preserved (unless tend was uninstalled).
func (s *Store) UpdateManagedHostTendSnapshot(ctx context.Context, hostID, expectedConfigVersion int64, u TendSnapshotUpdate) error {
	if u.TendJSON == "" {
		u.TendJSON = "{}"
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update tend snapshot %d: %w", hostID, err)
	}
	defer func() { _ = tx.Rollback() }()

	if expectedConfigVersion > 0 {
		var curVersion int64
		err := tx.QueryRowContext(ctx, `SELECT config_version FROM managed_hosts WHERE id = ?`, hostID).Scan(&curVersion)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check host %d config_version: %w", hostID, err)
		}
		if curVersion != expectedConfigVersion {
			return nil
		}
	}

	if u.Version == "" {
		// Host does not have tend installed (or incompatible); clear tend fields cleanly.
		if _, err := tx.ExecContext(ctx,
			`UPDATE managed_host_snapshots
			 SET tend_version = '', tend_bin = '', tend_os_backend = '', tend_proxmox = 0,
			     tend_sudo_probed = 0, tend_sudo_ready = 0,
			     tend_packages_count = 0, tend_packages_major = 0,
			     tend_aur_count = 0, tend_aur_flagged = 0,
			     tend_reboot_required = 0, restart_due_since = NULL, tend_services_pending = 0, tend_lock_held = 0, tend_unknown = 0, tend_silent_since = NULL,
			     tend_json = '{}'
			 WHERE host_id = ?`,
			hostID,
		); err != nil {
			return fmt.Errorf("clear tend snapshot %d: %w", hostID, err)
		}
		return tx.Commit()
	}

	tendBin := u.TendBin
	if tendBin != "" && ValidateTendBin(tendBin) != nil {
		tendBin = ""
	}
	servicesPending := u.ServicesPending

	if _, err := tx.ExecContext(ctx,
		`UPDATE managed_host_snapshots
		 SET tend_version = ?,
		     tend_bin = CASE WHEN ? <> '' THEN ? ELSE tend_bin END,
		     tend_os_backend = ?,
		     tend_proxmox = ?,
		     tend_sudo_probed = CASE
		         WHEN ? != 0 THEN 1
		         WHEN ? <> '' AND ((tend_bin <> '' AND tend_bin <> ?) OR (tend_bin = '' AND tend_version <> '' AND ? <> '/usr/local/bin/tend')) THEN 0
		         ELSE tend_sudo_probed
		     END,
		     tend_sudo_ready = CASE
		         WHEN ? != 0 THEN ?
		         WHEN ? <> '' AND ((tend_bin <> '' AND tend_bin <> ?) OR (tend_bin = '' AND tend_version <> '' AND ? <> '/usr/local/bin/tend')) THEN 0
		         ELSE tend_sudo_ready
		     END,
		     tend_packages_count = ?,
		     tend_packages_major = ?,
		     tend_aur_count = ?,
		     tend_aur_flagged = ?,
		     tend_reboot_required = ?,
		     tend_services_pending = ?,
		     tend_lock_held = ?,
		     tend_unknown = 0,
		     tend_silent_since = NULL,
		     tend_json = ?,
		     dot_dirty = CASE WHEN ? != 0 THEN ? ELSE dot_dirty END,
		     dot_dirty_files = CASE WHEN ? != 0 THEN ? ELSE dot_dirty_files END
		 WHERE host_id = ?`,
		u.Version, tendBin, tendBin, u.OSBackend, boolToInt(u.Proxmox),
		boolToInt(u.SudoProbed), tendBin, tendBin, tendBin,
		boolToInt(u.SudoProbed), boolToInt(u.SudoReady), tendBin, tendBin, tendBin,
		u.PackagesCount, u.PackagesMajor, u.AURCount, u.AURFlagged,
		boolToInt(u.RebootRequired), servicesPending, boolToInt(u.LockHeld), u.TendJSON,
		boolToInt(u.DotDirtySet), boolToInt(u.DotDirty), boolToInt(u.DotDirtySet), u.DotDirtyFiles,
		hostID,
	); err != nil {
		return fmt.Errorf("update tend snapshot %d: %w", hostID, err)
	}
	// Only a clear answer ends a restart that is due and the problem with the last one. While tend works,
	// or with an error in its config, it doesn't look for one.
	meta := parseTendSnapshotMeta(u.TendJSON)
	switch {
	case u.LockHeld || meta.ConfigError != "":
	case u.RebootRequired:
		if _, err := tx.ExecContext(ctx,
			`UPDATE managed_host_snapshots SET restart_due_since = COALESCE(restart_due_since, ?) WHERE host_id = ?`, time.Now().UTC(), hostID); err != nil {
			return fmt.Errorf("record due restart of host %d: %w", hostID, err)
		}
	case meta.RebootRequired != nil:
		if _, err := tx.ExecContext(ctx, `UPDATE managed_host_snapshots SET restart_due_since = NULL WHERE host_id = ?`, hostID); err != nil {
			return fmt.Errorf("end due restart of host %d: %w", hostID, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE managed_hosts SET restart_problem = '' WHERE id = ? AND restart_problem <> ''`, hostID); err != nil {
			return fmt.Errorf("end restart problem of host %d: %w", hostID, err)
		}
	}
	return tx.Commit()
}

// MarkManagedHostTendUnknown records that tend couldn't be asked (timeout, SSH failure, truncated
// output, or parse error), so ClearHostReconcile fails closed until a fresh successful tend check
// observes lock_held=false.
func (s *Store) MarkManagedHostTendUnknown(ctx context.Context, hostID, expectedConfigVersion int64) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin mark tend unknown %d: %w", hostID, err)
	}
	defer func() { _ = tx.Rollback() }()

	if expectedConfigVersion > 0 {
		var curVersion int64
		err := tx.QueryRowContext(ctx, `SELECT config_version FROM managed_hosts WHERE id = ?`, hostID).Scan(&curVersion)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check host %d config_version: %w", hostID, err)
		}
		if curVersion != expectedConfigVersion {
			return nil
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE managed_host_snapshots SET tend_lock_held = 0, tend_unknown = 1, tend_silent_since = COALESCE(tend_silent_since, ?) WHERE host_id = ?`,
		time.Now().UTC(), hostID,
	); err != nil {
		return fmt.Errorf("mark tend unknown %d: %w", hostID, err)
	}
	return tx.Commit()
}

// CreateTendRunJob queues an update after checking who asked for it, that the host accepts
// changes, and that tend can run there. mode is "full", pinned to the clean dot commit dotRev,
// or "os_only".
func (s *Store) CreateTendRunJob(
	ctx context.Context,
	hostID int64,
	actor, sessionTokenHash, batchID, runID, dotRev, mode string,
) (FleetJob, error) {
	if err := ValidateTendRunID(runID); err != nil {
		return FleetJob{}, err
	}
	if mode == "" {
		mode = "full"
	}
	if mode != "full" && mode != "os_only" {
		return FleetJob{}, fmt.Errorf("invalid tend_run mode %q", mode)
	}
	osOnly := mode == "os_only"
	if dotRev != "" && !osOnly {
		if err := ValidateHexSHA(dotRev, 40); err != nil {
			return FleetJob{}, fmt.Errorf("invalid dot_rev: %w", err)
		}
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return FleetJob{}, fmt.Errorf("begin create tend_run tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	scheduled, err := verifyMutationAuthTx(ctx, tx, batchID, sessionTokenHash, now)
	if err != nil {
		return FleetJob{}, err
	}
	if err := refuseDuringRestartTx(ctx, tx); err != nil {
		return FleetJob{}, err
	}
	host, err := loadManagedHostTx(ctx, tx, hostID)
	if err != nil {
		return FleetJob{}, err
	}
	if scheduled {
		if err := checkScheduledRun(host, "tend_run"); err != nil {
			return FleetJob{}, err
		}
	}
	if err := checkHostMutable(host, 0); err != nil {
		return FleetJob{}, err
	}
	snap, err := loadSnapshotTx(ctx, tx, host.ID)
	if err != nil || strings.TrimSpace(snap.TendVersion) == "" {
		return FleetJob{}, fmt.Errorf("%w: host %s has no detected tend binary; install /usr/bin/tend or /usr/local/bin/tend and check again", ErrConflict, host.Name)
	}
	tendMeta := parseTendSnapshotMeta(snap.TendJSON)
	if tendMeta.SchemaVersion < 2 {
		return FleetJob{}, fmt.Errorf("%w: host %s runs unsupported tend schema v%d; upgrade tend to v0.2+", ErrConflict, host.Name, tendMeta.SchemaVersion)
	}
	if tendMeta.ConfigError != "" {
		return FleetJob{}, fmt.Errorf("%w: host %s has a tend config error (%s); fix config.toml and check again", ErrConflict, host.Name, tendMeta.ConfigError)
	}
	if osOnly && !tendMeta.PackagesEnabled {
		return FleetJob{}, fmt.Errorf("%w: host %s has OS packages disabled in tend config", ErrConflict, host.Name)
	}
	if tendMeta.PackagesEnabled {
		if snap.TendProxmox {
			return FleetJob{}, fmt.Errorf("%w: host %s is Proxmox VE; run pveupgrade manually", ErrConflict, host.Name)
		}
		if !snap.TendSudoReady {
			return FleetJob{}, fmt.Errorf("%w: tend's sudo rule on %s is missing; connect the machine again", ErrConflict, host.Name)
		}
	}

	if !osOnly && tendMeta.DotfilesEnabled {
		if snap.DotDirty {
			return FleetJob{}, fmt.Errorf("%w: host %s has uncommitted local changes in dot; clean dot or run OS packages only", ErrConflict, host.Name)
		}
		if snap.DotAhead > 0 {
			return FleetJob{}, fmt.Errorf("%w: host %s has %d unpushed local dot commit(s)", ErrConflict, host.Name, snap.DotAhead)
		}
		if err := ValidateHexSHA(dotRev, 40); err != nil {
			return FleetJob{}, fmt.Errorf("invalid dot_rev: %w", err)
		}
		// Match directly against the host's current clean snapshot (no fetch-job row fallback).
		dotRevMatched := snap.DotTracked && (snap.DotCommit == dotRev || (snap.DotUpstreamCommit != "" && snap.DotUpstreamCommit == dotRev))
		if !dotRevMatched {
			return FleetJob{}, fmt.Errorf("%w: pinned dot commit %s does not match %s's last check; check it again first", ErrConflict, dotRev[:10], host.Name)
		}
	} else {
		dotRev = ""
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO fleet_jobs (
			host_id, batch_id, kind, actor, session_token_hash, status,
			action, target_ref, force_flag,
			host_config_version, host_mutation_seq, dot_commit_before, run_id, created_at
		) VALUES (?, ?, 'tend_run', ?, ?, 'queued', ?, ?, ?, ?, ?, ?, ?, ?)`,
		host.ID, batchID, actor, sessionTokenHash,
		mode, dotRev, boolToInt(host.AllowAutoApproveCleanAUR && !osOnly),
		host.ConfigVersion, host.MutationSeq, snap.DotCommit, runID, now,
	)
	if err != nil {
		return FleetJob{}, fmt.Errorf("insert tend_run job: %w", err)
	}
	newID, _ := res.LastInsertId()
	created, err := getFleetJobTx(ctx, tx, newID)
	if err != nil {
		return FleetJob{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetJob{}, fmt.Errorf("commit tend_run job: %w", err)
	}
	return created, nil
}

// SetQueuedRunPlan changes what a queued update does: its mode and the dot commit it is pinned to.
func (s *Store) SetQueuedRunPlan(ctx context.Context, jobID int64, mode, dotRev string) error {
	if mode == "os_only" {
		dotRev = ""
	}
	_, err := s.write.ExecContext(ctx,
		`UPDATE fleet_jobs SET action = ?1, target_ref = ?2,
		     force_flag = ?1 <> 'os_only' AND (SELECT allow_auto_approve_clean_aur FROM managed_hosts WHERE id = host_id)
		 WHERE id = ?3 AND kind = 'tend_run' AND status = 'queued'`,
		mode, dotRev, jobID)
	if err != nil {
		return fmt.Errorf("plan queued update %d: %w", jobID, err)
	}
	return nil
}

// CreateTendActionJob atomically validates session + host opt-in invariants and inserts a
// queued tend_approve_aur or tend_restart_service mutation job.
func (s *Store) CreateTendActionJob(
	ctx context.Context,
	hostID int64,
	kind, actor, sessionTokenHash, action, targetRef string,
	forceFlag bool,
) (FleetJob, error) {
	if kind != "tend_approve_aur" && kind != "tend_restart_service" {
		return FleetJob{}, fmt.Errorf("unsupported tend action job kind %q", kind)
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return FleetJob{}, fmt.Errorf("begin create %s tx: %w", kind, err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	if err := verifyUnlockedSessionTx(ctx, tx, sessionTokenHash, now); err != nil {
		return FleetJob{}, err
	}
	if err := refuseDuringRestartTx(ctx, tx); err != nil {
		return FleetJob{}, err
	}
	host, err := loadManagedHostTx(ctx, tx, hostID)
	if err != nil {
		return FleetJob{}, err
	}
	if err := checkHostMutable(host, 0); err != nil {
		return FleetJob{}, err
	}
	snap, err := loadSnapshotTx(ctx, tx, host.ID)
	if err != nil || strings.TrimSpace(snap.TendVersion) == "" {
		return FleetJob{}, fmt.Errorf("%w: host %s has no detected tend binary; check it first", ErrConflict, host.Name)
	}
	if tendMeta := parseTendSnapshotMeta(snap.TendJSON); tendMeta.ConfigError != "" {
		return FleetJob{}, fmt.Errorf("%w: host %s has a tend config error (%s); fix config.toml and check again", ErrConflict, host.Name, tendMeta.ConfigError)
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO fleet_jobs (
			host_id, batch_id, kind, actor, session_token_hash, status,
			action, target_ref, force_flag,
			host_config_version, host_mutation_seq, dot_commit_before
		) VALUES (?, '', ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?)`,
		host.ID, kind, actor, sessionTokenHash,
		action, targetRef, boolToInt(forceFlag),
		host.ConfigVersion, host.MutationSeq, snap.DotCommit,
	)
	if err != nil {
		return FleetJob{}, fmt.Errorf("insert %s job: %w", kind, err)
	}
	newID, _ := res.LastInsertId()
	created, err := getFleetJobTx(ctx, tx, newID)
	if err != nil {
		return FleetJob{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetJob{}, fmt.Errorf("commit %s job: %w", kind, err)
	}
	return created, nil
}

// FindLatestUnknownTendRun returns the newest outcome_unknown tend_run job for hostID
// that carries a run_id, or ErrNotFound.
func (s *Store) FindLatestUnknownTendRun(ctx context.Context, hostID int64) (FleetJob, error) {
	row := s.read.QueryRowContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.host_id = ? AND j.kind = 'tend_run' AND j.status = 'outcome_unknown' AND j.run_id <> ''
		 ORDER BY j.id DESC LIMIT 1`,
		hostID,
	)
	j, err := scanFleetJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return FleetJob{}, ErrNotFound
	}
	if err != nil {
		return FleetJob{}, fmt.Errorf("find unknown tend_run %d: %w", hostID, err)
	}
	return j, nil
}

// ReconcileTendRunJob transitions an outcome_unknown tend_run job to a reconciled terminal
// state (succeeded/failed) after tend check --run-id observes completion, clearing
// needs_reconcile on the host if no other outcome_unknown jobs remain.
func (s *Store) ReconcileTendRunJob(ctx context.Context, jobID, hostID int64, status, errText, planJSON string) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin reconcile tend_run tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	res, err := tx.ExecContext(ctx,
		`UPDATE fleet_jobs
		 SET status = ?, error_text = ?, plan_json = CASE WHEN ? <> '' THEN ? ELSE plan_json END, finished_at = COALESCE(finished_at, ?)
		 WHERE id = ? AND host_id = ? AND status = 'outcome_unknown'`,
		status, errText, planJSON, planJSON, now, jobID, hostID,
	)
	if err != nil {
		return fmt.Errorf("reconcile tend_run job %d: %w", jobID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	var remaining int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM fleet_jobs WHERE host_id = ? AND status = 'outcome_unknown'`,
		hostID,
	).Scan(&remaining); err != nil {
		return err
	}
	if remaining == 0 {
		var free bool
		if err := tx.QueryRowContext(ctx,
			`SELECT tend_lock_held = 0 AND tend_unknown = 0 FROM managed_host_snapshots WHERE host_id = ?`, hostID,
		).Scan(&free); err == nil && free {
			if _, err := tx.ExecContext(ctx,
				`UPDATE managed_hosts SET needs_reconcile = 0, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
				hostID,
			); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// GetAURAICache retrieves a cached on-demand AI verdict for (pkgbase, commitSHA).
func (s *Store) GetAURAICache(ctx context.Context, pkgbase, commitSHA string) (AURAICacheEntry, error) {
	var e AURAICacheEntry
	err := s.read.QueryRowContext(ctx,
		`SELECT pkgbase, commit_sha, command, advice, created_at
		 FROM aur_ai_cache WHERE pkgbase = ? AND commit_sha = ?`,
		pkgbase, commitSHA,
	).Scan(&e.PkgBase, &e.CommitSHA, &e.Command, &e.Advice, &e.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AURAICacheEntry{}, ErrNotFound
	}
	if err != nil {
		return AURAICacheEntry{}, fmt.Errorf("get aur_ai_cache %s@%s: %w", pkgbase, commitSHA, err)
	}
	return e, nil
}

// PutAURAICache stores or updates a cached AI verdict for (pkgbase, commitSHA).
func (s *Store) PutAURAICache(ctx context.Context, e AURAICacheEntry) error {
	if err := ValidateAURPkgBase(e.PkgBase); err != nil {
		return err
	}
	if err := ValidateHexSHA(e.CommitSHA, 40); err != nil {
		return err
	}
	_, err := s.write.ExecContext(ctx,
		`INSERT INTO aur_ai_cache (pkgbase, commit_sha, command, advice, created_at)
		 VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(pkgbase, commit_sha) DO UPDATE SET
		     command = excluded.command,
		     advice = excluded.advice,
		     created_at = CURRENT_TIMESTAMP`,
		e.PkgBase, e.CommitSHA, e.Command, e.Advice,
	)
	if err != nil {
		return fmt.Errorf("put aur_ai_cache %s@%s: %w", e.PkgBase, e.CommitSHA, err)
	}
	return nil
}

// CreateFleetBatch records the authorization for one update of one or more hosts, after checking
// that the session asking for it is unlocked.
func (s *Store) CreateFleetBatch(ctx context.Context, id, actor, sessionTokenHash string, ttl time.Duration) (FleetBatch, error) {
	if strings.TrimSpace(id) == "" {
		return FleetBatch{}, errors.New("batch id is required")
	}
	if ttl <= 0 {
		ttl = 2 * time.Hour
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return FleetBatch{}, fmt.Errorf("begin create fleet batch: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC()
	if err := verifyUnlockedSessionTx(ctx, tx, sessionTokenHash, now); err != nil {
		return FleetBatch{}, err
	}
	b := FleetBatch{
		ID:           id,
		Actor:        actor,
		AuthorizedAt: now,
		ExpiresAt:    now.Add(ttl),
	}
	if err := insertFleetBatch(ctx, tx, b); err != nil {
		return FleetBatch{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetBatch{}, err
	}
	return b, nil
}

// CreateScheduledBatch records a batch for the nightly update, which has no session behind it.
// Its authorization is each host's own switch: see checkScheduledRun.
func (s *Store) CreateScheduledBatch(ctx context.Context, id string, expiresAt time.Time) (FleetBatch, error) {
	if strings.TrimSpace(id) == "" {
		return FleetBatch{}, errors.New("batch id is required")
	}
	b := FleetBatch{
		ID:           id,
		Actor:        ActorSchedule,
		AuthorizedAt: time.Now().UTC(),
		ExpiresAt:    expiresAt.UTC(),
		Scheduled:    true,
	}
	return b, insertFleetBatch(ctx, s.write, b)
}

func insertFleetBatch(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, b FleetBatch) error {
	if _, err := db.ExecContext(ctx,
		`INSERT INTO fleet_batches (id, actor, authorized_at, expires_at, scheduled) VALUES (?, ?, ?, ?, ?)`,
		b.ID, b.Actor, b.AuthorizedAt, b.ExpiresAt, boolToInt(b.Scheduled),
	); err != nil {
		return fmt.Errorf("insert fleet batch: %w", err)
	}
	return nil
}

// verifyMutationAuthTx accepts a change that belongs to a running batch or was asked for by an
// unlocked session. scheduled reports a batch that no session stands behind, which the caller
// has to hold to checkScheduledRun.
func verifyMutationAuthTx(ctx context.Context, tx *sql.Tx, batchID, sessionTokenHash string, now time.Time) (scheduled bool, err error) {
	if batchID == "" {
		return false, verifyUnlockedSessionTx(ctx, tx, sessionTokenHash, now)
	}
	var expiresAt time.Time
	err = tx.QueryRowContext(ctx,
		`SELECT expires_at, scheduled FROM fleet_batches WHERE id = ?`, batchID,
	).Scan(&expiresAt, &scheduled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("%w: nothing is known about update batch %s; start a new update", ErrConflict, batchID)
	}
	if err != nil {
		return false, fmt.Errorf("load fleet batch %s: %w", batchID, err)
	}
	if !now.Before(expiresAt.UTC()) {
		return false, fmt.Errorf("%w: fleet update batch authorization expired; start a new update", ErrSessionLocked)
	}
	return scheduled, nil
}

// checkScheduledRun limits a scheduled batch to updates and restarts of hosts whose switch for that is on.
func checkScheduledRun(host ManagedHost, kind string) error {
	switch {
	case kind != "tend_run" && kind != RestartKind:
		return fmt.Errorf("%w: a scheduled batch can only run updates and restarts", ErrConflict)
	case kind == "tend_run" && host.AutoUpdateSince == nil:
		return fmt.Errorf("%w: nightly updates are off for host %s", ErrConflict, host.Name)
	case kind == RestartKind && !host.AutoRestart:
		return fmt.Errorf("%w: nightly restarts are off for host %s", ErrConflict, host.Name)
	}
	return nil
}

// ActorSchedule is the actor of nightly updates and restarts.
const ActorSchedule = "schedule"

// ranTendRun matches updates that reached their host. One that was refused when it was due to
// start has no started_at, and one that couldn't connect is cancelled.
const ranTendRun = `kind = 'tend_run' AND started_at IS NOT NULL AND status <> 'cancelled'`

// HostRuns are the updates and the restart that matter for one host.
type HostRuns struct {
	LastTry       time.Time // when the newest update was queued, whether or not it got anywhere
	Last          *FleetJob // newest update that reached the host
	LastSucceeded *FleetJob
	LastRestart   *FleetJob // newest nightly restart, whether or not it got anywhere
}

// ListHostRuns returns the latest updates and the latest restart of every host that has had one.
func (s *Store) ListHostRuns(ctx context.Context) (map[int64]HostRuns, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.id IN (
		     SELECT MAX(id) FROM fleet_jobs WHERE kind = 'tend_run' GROUP BY host_id
		     UNION SELECT MAX(id) FROM fleet_jobs WHERE `+ranTendRun+` GROUP BY host_id
		     UNION SELECT MAX(id) FROM fleet_jobs WHERE kind = 'tend_run' AND status = 'succeeded' GROUP BY host_id
		     UNION SELECT MAX(id) FROM fleet_jobs WHERE kind = '`+RestartKind+`' GROUP BY host_id
		 ) ORDER BY j.id`)
	if err != nil {
		return nil, fmt.Errorf("list host runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[int64]HostRuns)
	for rows.Next() {
		j, err := scanFleetJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan host run: %w", err)
		}
		r := out[j.HostID]
		if j.Kind == RestartKind {
			r.LastRestart = &j
			out[j.HostID] = r
			continue
		}
		r.LastTry = j.CreatedAt.UTC()
		if j.StartedAt != nil && j.Status != "cancelled" {
			r.Last = &j
		}
		if j.Status == "succeeded" {
			r.LastSucceeded = &j
		}
		out[j.HostID] = r
	}
	return out, rows.Err()
}

// ListLatestActions returns the newest approval of each AUR change and restart of each service,
// oldest first, so a page can say that one is under way or has failed.
func (s *Store) ListLatestActions(ctx context.Context) ([]FleetJob, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.id IN (
		     SELECT MAX(id) FROM fleet_jobs WHERE kind IN ('tend_approve_aur', 'tend_restart_service')
		     GROUP BY kind, host_id, target_ref
		 ) ORDER BY j.id`)
	if err != nil {
		return nil, fmt.Errorf("list latest actions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []FleetJob
	for rows.Next() {
		j, err := scanFleetJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan action: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ListApprovedAURCommits returns a set of "pkgbase@commit" keys that have been
// approved and pushed to dot by a succeeded tend_approve_aur job. Used so peer
// hosts with stale pre-pull snapshots do not keep prompting for re-review.
func (s *Store) ListApprovedAURCommits(ctx context.Context) (map[string]bool, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT target_ref, aur_pushed_sha, error_text
		 FROM fleet_jobs
		 WHERE kind = 'tend_approve_aur' AND status = 'succeeded' AND target_ref != ''
		 ORDER BY id DESC LIMIT 200`,
	)
	if err != nil {
		return nil, fmt.Errorf("list approved aur commits: %w", err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var targetRef, pushedSHA, errText string
		if err := rows.Scan(&targetRef, &pushedSHA, &errText); err != nil {
			return nil, err
		}
		if pushedSHA != "" {
			out[targetRef] = true
			continue
		}
		// Backward-compatible fallback for pre-v0.15.0 succeeded approval rows.
		if strings.Contains(errText, "dot-push") {
			continue
		}
		out[targetRef] = true
	}
	return out, rows.Err()
}
