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
	"unicode"
)

var (
	arcusTargetRefRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
)

// ValidateManagedHostFields checks host name, SSH address, SSH user, and SSH port bounds.
func ValidateManagedHostFields(name, address, sshUser string, sshPort int) error {
	name = strings.TrimSpace(name)
	address = strings.TrimSpace(address)
	sshUser = strings.TrimSpace(sshUser)

	if name == "" || len(name) > 64 || hasControlChar(name) {
		return errors.New("host name must be 1..64 printable characters")
	}
	if address == "" || len(address) > 253 || strings.HasPrefix(address, "-") || hasSpaceOrControl(address) {
		return errors.New("address must be a non-empty hostname or IP without whitespace, control characters, or a leading '-'")
	}
	if sshUser == "" || len(sshUser) > 64 || strings.HasPrefix(sshUser, "-") || hasSpaceOrControl(sshUser) {
		return errors.New("ssh_user must be non-empty without whitespace, control characters, or a leading '-'")
	}
	if sshPort < 1 || sshPort > 65535 {
		return errors.New("ssh_port must be between 1 and 65535")
	}
	return nil
}

// ValidateArcusTargetRef validates an arcus module or profile name against arcus's grammar.
func ValidateArcusTargetRef(ref string) error {
	if !arcusTargetRefRe.MatchString(ref) {
		return fmt.Errorf("invalid arcus target %q", ref)
	}
	return nil
}

// ValidateHexSHA validates an exact-length lowercase hex digest (40 for git commits, 64 for plan hashes).
func ValidateHexSHA(raw string, wantLen int) error {
	if len(raw) != wantLen {
		return fmt.Errorf("expected %d-char hex digest, got %d", wantLen, len(raw))
	}
	for i := range len(raw) {
		c := raw[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return fmt.Errorf("invalid hex character in digest")
		}
	}
	return nil
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasSpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

const selectManagedHostCols = `
	h.id, h.name, h.address, h.ssh_port, h.ssh_user, h.host_key, h.enabled, h.allow_remote_apply, h.allow_auto_approve_clean_aur,
	h.auto_update_since, h.auto_restart, h.restart_problem, h.tags, h.notes, h.guest_integration_id, h.guest_vmid, h.device_id, COALESCE(d.name, ''), d.rack_id, COALESCE(r.name, ''), COALESCE(r.mode, ''),
	h.config_version, h.mutation_seq, h.needs_reconcile, h.created_at, h.updated_at`

const fromManagedHostJoined = `
	FROM managed_hosts h
	LEFT JOIN devices d ON d.id = h.device_id
	LEFT JOIN racks r ON r.id = d.rack_id`

func scanManagedHost(scanner interface{ Scan(...any) error }) (ManagedHost, error) {
	var h ManagedHost
	var enabled, allowApply, allowAutoAUR, autoRestart, needsRec int
	var devID, rackID, guestInt, guestVMID sql.NullInt64
	var autoSince sql.NullTime
	if err := scanner.Scan(
		&h.ID, &h.Name, &h.Address, &h.SSHPort, &h.SSHUser, &h.HostKey, &enabled, &allowApply, &allowAutoAUR,
		&autoSince, &autoRestart, &h.RestartProblem, &h.Tags, &h.Notes, &guestInt, &guestVMID, &devID, &h.DeviceName, &rackID, &h.RackName, &h.RackMode,
		&h.ConfigVersion, &h.MutationSeq, &needsRec, &h.CreatedAt, &h.UpdatedAt,
	); err != nil {
		return ManagedHost{}, err
	}
	h.Enabled = enabled != 0
	h.AllowRemoteApply = allowApply != 0
	h.AllowAutoApproveCleanAUR = h.AllowRemoteApply && allowAutoAUR != 0
	if h.AllowRemoteApply {
		h.AutoUpdateSince = utcPtr(autoSince)
		h.AutoRestart = autoRestart != 0
	}
	h.NeedsReconcile = needsRec != 0
	if devID.Valid {
		v := devID.Int64
		h.DeviceID = &v
	}
	if rackID.Valid {
		v := rackID.Int64
		h.RackID = &v
	}
	if guestInt.Valid && guestVMID.Valid { // the number stays when its integration is deleted
		h.Guest = &GuestRef{guestInt.Int64, int(guestVMID.Int64)}
	}
	return h, nil
}

// ListManagedHosts returns all registered arcus hosts ordered by name.
func (s *Store) ListManagedHosts(ctx context.Context) ([]ManagedHost, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+selectManagedHostCols+fromManagedHostJoined+` ORDER BY lower(h.name), h.id`)
	if err != nil {
		return nil, fmt.Errorf("list managed hosts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ManagedHost
	for rows.Next() {
		h, err := scanManagedHost(rows)
		if err != nil {
			return nil, fmt.Errorf("scan managed host: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// GetManagedHost returns a single ManagedHost by ID.
func (s *Store) GetManagedHost(ctx context.Context, id int64) (ManagedHost, error) {
	row := s.read.QueryRowContext(ctx, `SELECT `+selectManagedHostCols+fromManagedHostJoined+` WHERE h.id = ?`, id)
	h, err := scanManagedHost(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ManagedHost{}, ErrNotFound
	}
	if err != nil {
		return ManagedHost{}, fmt.Errorf("get managed host %d: %w", id, err)
	}
	return h, nil
}

// GetManagedHostByDeviceID returns the ManagedHost linked to a rack Device, or ErrNotFound.
func (s *Store) GetManagedHostByDeviceID(ctx context.Context, deviceID int64) (ManagedHost, error) {
	row := s.read.QueryRowContext(ctx, `SELECT `+selectManagedHostCols+fromManagedHostJoined+` WHERE h.device_id = ?`, deviceID)
	h, err := scanManagedHost(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ManagedHost{}, ErrNotFound
	}
	if err != nil {
		return ManagedHost{}, fmt.Errorf("get managed host by device %d: %w", deviceID, err)
	}
	return h, nil
}

// GetManagedHostByGuest returns the ManagedHost linked to a guest, or ErrNotFound.
func (s *Store) GetManagedHostByGuest(ctx context.Context, g GuestRef) (ManagedHost, error) {
	row := s.read.QueryRowContext(ctx, `SELECT `+selectManagedHostCols+fromManagedHostJoined+` WHERE h.guest_integration_id = ? AND h.guest_vmid = ?`, g.IntegrationID, g.VMID)
	h, err := scanManagedHost(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ManagedHost{}, ErrNotFound
	}
	if err != nil {
		return ManagedHost{}, fmt.Errorf("get managed host by guest %d: %w", g.VMID, err)
	}
	return h, nil
}

// LinkableDevice is a rack device eligible to be linked to a ManagedHost.
type LinkableDevice struct {
	DeviceID   int64
	DeviceName string
	RackID     int64
	RackName   string
	MgmtIP     string
}

// ListLinkableDevices returns devices in live racks not already linked to another ManagedHost.
func (s *Store) ListLinkableDevices(ctx context.Context, currentHostID int64) ([]LinkableDevice, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT d.id, d.name, r.id, r.name, d.mgmt_ip
		 FROM devices d
		 JOIN racks r ON r.id = d.rack_id
		 LEFT JOIN managed_hosts h ON h.device_id = d.id
		 WHERE r.mode <> 'blueprint'
		   AND (h.id IS NULL OR h.id = ?)
		 ORDER BY lower(r.name), lower(d.name)`,
		currentHostID,
	)
	if err != nil {
		return nil, fmt.Errorf("list linkable devices: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []LinkableDevice
	for rows.Next() {
		var ld LinkableDevice
		if err := rows.Scan(&ld.DeviceID, &ld.DeviceName, &ld.RackID, &ld.RackName, &ld.MgmtIP); err != nil {
			return nil, fmt.Errorf("scan linkable device: %w", err)
		}
		out = append(out, ld)
	}
	return out, rows.Err()
}

// CreateManagedHost validates and inserts a new ManagedHost.
func (s *Store) CreateManagedHost(ctx context.Context, h ManagedHost) (ManagedHost, error) {
	h.Name = strings.TrimSpace(h.Name)
	h.Address = strings.TrimSpace(h.Address)
	h.SSHUser = strings.TrimSpace(h.SSHUser)
	h.Tags = normalizeTags(h.Tags)
	if h.SSHPort == 0 {
		h.SSHPort = 22
	}
	if err := ValidateManagedHostFields(h.Name, h.Address, h.SSHUser, h.SSHPort); err != nil {
		return ManagedHost{}, err
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return ManagedHost{}, fmt.Errorf("begin create host tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	link, err := hostLinkTx(ctx, tx, h)
	if err != nil {
		return ManagedHost{}, err
	}

	if !h.AllowRemoteApply {
		h.AllowAutoApproveCleanAUR = false
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO managed_hosts (name, address, ssh_port, ssh_user, host_key, enabled, allow_remote_apply, allow_auto_approve_clean_aur, tags, notes, device_id, guest_integration_id, guest_vmid)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		h.Name, h.Address, h.SSHPort, h.SSHUser, h.HostKey, boolToInt(h.Enabled), boolToInt(h.AllowRemoteApply), boolToInt(h.AllowAutoApproveCleanAUR), h.Tags, h.Notes, link.device, link.integration, link.vmid,
	)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return ManagedHost{}, fmt.Errorf("%w: host name, SSH target, or linked device already exists", ErrConflict)
		}
		return ManagedHost{}, fmt.Errorf("insert managed host: %w", err)
	}
	id, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return ManagedHost{}, fmt.Errorf("commit create host: %w", err)
	}
	return s.GetManagedHost(ctx, id)
}

// UpdateManagedHost validates and updates an existing ManagedHost, bumping config_version
// and resetting cached sudo_probed/sudo_ready if the SSH target changes.
func (s *Store) UpdateManagedHost(ctx context.Context, h ManagedHost) (ManagedHost, error) {
	h.Name = strings.TrimSpace(h.Name)
	h.Address = strings.TrimSpace(h.Address)
	h.SSHUser = strings.TrimSpace(h.SSHUser)
	h.Tags = normalizeTags(h.Tags)
	if h.SSHPort == 0 {
		h.SSHPort = 22
	}
	if err := ValidateManagedHostFields(h.Name, h.Address, h.SSHUser, h.SSHPort); err != nil {
		return ManagedHost{}, err
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return ManagedHost{}, fmt.Errorf("begin update host tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var prevAddr, prevUser string
	var prevPort int
	err = tx.QueryRowContext(ctx,
		`SELECT address, ssh_port, ssh_user FROM managed_hosts WHERE id = ?`, h.ID,
	).Scan(&prevAddr, &prevPort, &prevUser)
	if errors.Is(err, sql.ErrNoRows) {
		return ManagedHost{}, ErrNotFound
	}
	if err != nil {
		return ManagedHost{}, fmt.Errorf("load existing host: %w", err)
	}

	link, err := hostLinkTx(ctx, tx, h)
	if err != nil {
		return ManagedHost{}, err
	}

	targetChanged := prevAddr != h.Address || prevPort != h.SSHPort || prevUser != h.SSHUser
	if targetChanged {
		if err := refuseWhileRunningTx(ctx, tx, h.ID); err != nil {
			return ManagedHost{}, err
		}
		// Never carry remote-apply or clean-AUR opt-in or stale snapshot/repo metadata onto a retargeted host.
		h.AllowRemoteApply = false
	}
	if !h.AllowRemoteApply {
		h.AllowAutoApproveCleanAUR = false
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE managed_hosts
		 SET name = ?, address = ?, ssh_port = ?, ssh_user = ?, enabled = ?, allow_remote_apply = ?, allow_auto_approve_clean_aur = ?,
		     auto_update_since = CASE WHEN NOT ? THEN NULL WHEN enabled = 0 AND auto_update_since IS NOT NULL THEN ? ELSE auto_update_since END,
		     auto_restart = auto_restart AND ?, restart_problem = CASE WHEN ? THEN restart_problem ELSE '' END, tags = ?, notes = ?, device_id = ?, guest_integration_id = ?, guest_vmid = ?, config_version = config_version + 1, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		h.Name, h.Address, h.SSHPort, h.SSHUser, boolToInt(h.Enabled), boolToInt(h.AllowRemoteApply), boolToInt(h.AllowAutoApproveCleanAUR),
		h.AllowRemoteApply, time.Now().UTC(), h.AllowRemoteApply, h.AllowRemoteApply && h.Enabled, h.Tags, h.Notes, link.device, link.integration, link.vmid, h.ID,
	); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return ManagedHost{}, fmt.Errorf("%w: host name, SSH target, or linked device already exists", ErrConflict)
		}
		return ManagedHost{}, fmt.Errorf("update managed host: %w", err)
	}
	if !h.AllowRemoteApply || !h.Enabled {
		if err := dropRestartIncidentTx(ctx, tx, h.ID, time.Now().UTC()); err != nil {
			return ManagedHost{}, err
		}
	}

	if targetChanged {
		if _, err := tx.ExecContext(ctx, `DELETE FROM managed_host_snapshots WHERE host_id = ?`, h.ID); err != nil {
			return ManagedHost{}, fmt.Errorf("clear snapshot on target change: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return ManagedHost{}, fmt.Errorf("commit update host: %w", err)
	}
	return s.GetManagedHost(ctx, h.ID)
}

// SaveHostKey records the key a host was recognised by, unless it has one by now.
func (s *Store) SaveHostKey(ctx context.Context, hostID, expectedConfigVersion int64, key string) error {
	_, err := s.write.ExecContext(ctx,
		`UPDATE managed_hosts SET host_key = ? WHERE id = ? AND config_version = ? AND host_key = ''`,
		key, hostID, expectedConfigVersion)
	if err != nil {
		return fmt.Errorf("save key of host %d: %w", hostID, err)
	}
	return nil
}

// ReconnectManagedHost points a host at the address, port, user, host key and tags in h, after a
// sign-in has worked with them. Unlike an edited address, this keeps its switches. If the host was edited since
// h was read, nothing changes.
func (s *Store) ReconnectManagedHost(ctx context.Context, h ManagedHost) (ManagedHost, error) {
	if err := ValidateManagedHostFields(h.Name, h.Address, h.SSHUser, h.SSHPort); err != nil {
		return ManagedHost{}, err
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return ManagedHost{}, fmt.Errorf("begin reconnect host tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := refuseWhileRunningTx(ctx, tx, h.ID); err != nil {
		return ManagedHost{}, err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE managed_hosts SET address = ?, ssh_port = ?, ssh_user = ?, host_key = ?, tags = ?, config_version = config_version + 1, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND config_version = ?`,
		h.Address, h.SSHPort, h.SSHUser, h.HostKey, normalizeTags(h.Tags), h.ID, h.ConfigVersion)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return ManagedHost{}, fmt.Errorf("%w: another machine has this SSH target", ErrConflict)
		}
		return ManagedHost{}, fmt.Errorf("reconnect host %d: %w", h.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ManagedHost{}, fmt.Errorf("%w: its settings have changed in the meantime", ErrConflict)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM managed_host_snapshots WHERE host_id = ?`, h.ID); err != nil {
		return ManagedHost{}, fmt.Errorf("clear snapshot of host %d: %w", h.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return ManagedHost{}, fmt.Errorf("commit reconnect host: %w", err)
	}
	return s.GetManagedHost(ctx, h.ID)
}

func refuseWhileRunningTx(ctx context.Context, tx *sql.Tx, hostID int64) error {
	var running int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM fleet_jobs WHERE host_id = ? AND status = 'running'`, hostID,
	).Scan(&running); err != nil {
		return fmt.Errorf("check running jobs: %w", err)
	}
	if running > 0 {
		return fmt.Errorf("%w: cannot change SSH target while a fleet job is running", ErrConflict)
	}
	return nil
}

// SetHostAutoUpdate turns the nightly update of a host on or off. A run that is already
// queued checks the switch again when it starts.
func (s *Store) SetHostAutoUpdate(ctx context.Context, hostID int64, on bool) error {
	if !on {
		_, err := s.write.ExecContext(ctx,
			`UPDATE managed_hosts SET auto_update_since = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, hostID)
		if err != nil {
			return fmt.Errorf("turn off nightly update of host %d: %w", hostID, err)
		}
		return nil
	}
	res, err := s.write.ExecContext(ctx,
		`UPDATE managed_hosts SET auto_update_since = COALESCE(auto_update_since, ?), updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND allow_remote_apply != 0`,
		time.Now().UTC(), hostID)
	if err != nil {
		return fmt.Errorf("turn on nightly update of host %d: %w", hostID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: turn on remote apply for this machine first", ErrConflict)
	}
	return nil
}

// DeleteManagedHost deletes a host unless it currently has a running fleet job.
func (s *Store) DeleteManagedHost(ctx context.Context, id int64) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete host tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var running int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM fleet_jobs WHERE host_id = ? AND status = 'running'`, id,
	).Scan(&running); err != nil {
		return fmt.Errorf("check running fleet jobs: %w", err)
	}
	if running > 0 {
		return fmt.Errorf("%w: cannot delete host while a fleet job is running", ErrConflict)
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM managed_hosts WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete managed host: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// ClearHostReconcile clears needs_reconcile only when no job is running and a fresh, healthy,
// non-busy snapshot exists from after the latest outcome_unknown job finished.
func (s *Store) ClearHostReconcile(ctx context.Context, hostID int64) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin reconcile tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var needsRec int
	err = tx.QueryRowContext(ctx, `SELECT needs_reconcile FROM managed_hosts WHERE id = ?`, hostID).Scan(&needsRec)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("load host reconcile state: %w", err)
	}
	if needsRec == 0 {
		return nil
	}

	var running int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM fleet_jobs WHERE host_id = ? AND status = 'running'`, hostID).Scan(&running); err != nil {
		return fmt.Errorf("check running jobs: %w", err)
	}
	if running > 0 {
		return fmt.Errorf("%w: cannot clear reconcile while a job is running", ErrConflict)
	}

	var checkedAt time.Time
	var reachable, busy, tendLockHeld, tendUnknown bool
	err = tx.QueryRowContext(ctx,
		`SELECT checked_at, reachable, busy, tend_lock_held, tend_unknown FROM managed_host_snapshots WHERE host_id = ?`,
		hostID,
	).Scan(&checkedAt, &reachable, &busy, &tendLockHeld, &tendUnknown)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: check the machine first", ErrConflict)
	}
	if err != nil {
		return fmt.Errorf("load host snapshot: %w", err)
	}
	if !reachable || busy || tendLockHeld || tendUnknown {
		return fmt.Errorf("%w: the last check got no answer from the machine or its tend, or arcus or tend is running on it", ErrConflict)
	}

	var unknownFinished sql.NullTime
	var unknownCreated time.Time
	err = tx.QueryRowContext(ctx,
		`SELECT finished_at, created_at FROM fleet_jobs
		 WHERE host_id = ? AND status = 'outcome_unknown'
		 ORDER BY COALESCE(finished_at, created_at) DESC, id DESC LIMIT 1`,
		hostID,
	).Scan(&unknownFinished, &unknownCreated)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("load latest outcome_unknown: %w", err)
	}
	if err == nil {
		latestUnknown := unknownCreated.UTC()
		if unknownFinished.Valid {
			latestUnknown = unknownFinished.Time.UTC()
		}
		if !checkedAt.UTC().After(latestUnknown) {
			return fmt.Errorf("%w: run a fresh Check after the unknown-outcome job finished", ErrConflict)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE managed_hosts SET needs_reconcile = 0, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		hostID,
	); err != nil {
		return fmt.Errorf("clear needs_reconcile: %w", err)
	}
	return tx.Commit()
}

const selectSnapshotCols = `
	host_id, checked_at, reachable, busy, sudo_probed, sudo_ready, arcus_version, arcus_bin, os_backend, state_dir,
	dot_tracked, dot_repo_root, dot_branch, dot_commit, dot_dirty, dot_dirty_files,
	dot_upstream_commit, dot_behind, dot_ahead, dot_fetched_at, dot_fetch_error, dot_incoming_json,
	pending_steps, pending_plan_hash,
	requires_interactive, doctor_issues, doctor_repairable, last_error, status_json,
	tend_version, tend_bin, tend_os_backend, tend_proxmox, tend_sudo_probed, tend_sudo_ready,
	tend_packages_count, tend_packages_major, tend_aur_count, tend_aur_flagged,
	tend_reboot_required, tend_services_pending, tend_lock_held, tend_unknown, tend_json,
	complete_at, unreachable_since, answered, tend_silent_since, restart_due_since`

// GetManagedHostSnapshot returns the latest status snapshot for hostID, or ErrNotFound.
func (s *Store) GetManagedHostSnapshot(ctx context.Context, hostID int64) (ManagedHostSnapshot, error) {
	row := s.read.QueryRowContext(ctx,
		`SELECT `+selectSnapshotCols+` FROM managed_host_snapshots WHERE host_id = ?`,
		hostID,
	)
	snap, err := scanSnapshot(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ManagedHostSnapshot{}, ErrNotFound
	}
	if err != nil {
		return ManagedHostSnapshot{}, fmt.Errorf("get host snapshot %d: %w", hostID, err)
	}
	return snap, nil
}

// UpsertManagedHostSnapshot writes the latest status snapshot.
// When snap.SudoProbed is false, previously cached (sudo_probed, sudo_ready) values are preserved,
// unless arcus is at another path now: sudo rules name it.
// Upstream dot fetch metadata is preserved when dot_commit is unchanged, reconciled to 0 behind/ahead
// when dot_commit catches up to dot_upstream_commit, and cleared when dot_commit moves to another commit.
// When expectedConfigVersion > 0, the write is silently skipped if the host was deleted or retargeted
// (config_version changed), preventing stale snapshots from overwriting a replacement host.
func (s *Store) UpsertManagedHostSnapshot(ctx context.Context, snap ManagedHostSnapshot, expectedConfigVersion int64) error {
	if snap.CheckedAt.IsZero() {
		snap.CheckedAt = time.Now().UTC()
	}
	if snap.StatusJSON == "" {
		snap.StatusJSON = "{}"
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin upsert host snapshot %d: %w", snap.HostID, err)
	}
	defer func() { _ = tx.Rollback() }()

	if expectedConfigVersion > 0 {
		var curVersion int64
		err := tx.QueryRowContext(ctx, `SELECT config_version FROM managed_hosts WHERE id = ?`, snap.HostID).Scan(&curVersion)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check host %d config_version: %w", snap.HostID, err)
		}
		if curVersion != expectedConfigVersion {
			return nil
		}
	}

	var unreachableSince any
	if !snap.Reachable {
		unreachableSince = snap.CheckedAt.UTC()
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO managed_host_snapshots (
			host_id, checked_at, reachable, busy, sudo_probed, sudo_ready, arcus_version, arcus_bin, os_backend, state_dir,
			dot_tracked, dot_repo_root, dot_branch, dot_commit, dot_dirty, dot_dirty_files,
			pending_steps, pending_plan_hash,
			requires_interactive, doctor_issues, doctor_repairable, last_error, status_json, unreachable_since, answered
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(host_id) DO UPDATE SET
			checked_at = excluded.checked_at,
			reachable = excluded.reachable,
			busy = excluded.busy,
			sudo_probed = CASE
				WHEN excluded.sudo_probed != 0 THEN excluded.sudo_probed
				WHEN excluded.busy = 0 AND excluded.arcus_bin <> '' AND excluded.arcus_bin <> managed_host_snapshots.arcus_bin THEN 0
				ELSE managed_host_snapshots.sudo_probed
			END,
			sudo_ready = CASE
				WHEN excluded.sudo_probed != 0 THEN excluded.sudo_ready
				WHEN excluded.busy = 0 AND excluded.arcus_bin <> '' AND excluded.arcus_bin <> managed_host_snapshots.arcus_bin THEN 0
				ELSE managed_host_snapshots.sudo_ready
			END,
			arcus_bin = CASE WHEN excluded.busy = 0 AND excluded.arcus_bin <> '' THEN excluded.arcus_bin ELSE managed_host_snapshots.arcus_bin END,
			arcus_version = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.arcus_version ELSE managed_host_snapshots.arcus_version END,
			os_backend = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.os_backend ELSE managed_host_snapshots.os_backend END,
			state_dir = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.state_dir ELSE managed_host_snapshots.state_dir END,
			dot_tracked = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.dot_tracked ELSE managed_host_snapshots.dot_tracked END,
			dot_repo_root = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.dot_repo_root ELSE managed_host_snapshots.dot_repo_root END,
			dot_branch = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.dot_branch ELSE managed_host_snapshots.dot_branch END,
			dot_commit = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.dot_commit ELSE managed_host_snapshots.dot_commit END,
			dot_dirty = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.dot_dirty ELSE managed_host_snapshots.dot_dirty END,
			dot_dirty_files = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.dot_dirty_files ELSE managed_host_snapshots.dot_dirty_files END,
			dot_upstream_commit = CASE
				WHEN excluded.reachable = 0 OR excluded.busy != 0 THEN managed_host_snapshots.dot_upstream_commit
				WHEN excluded.dot_tracked = 0 THEN ''
				WHEN excluded.dot_commit = managed_host_snapshots.dot_commit OR excluded.dot_commit = managed_host_snapshots.dot_upstream_commit THEN managed_host_snapshots.dot_upstream_commit
				ELSE ''
			END,
			dot_behind = CASE
				WHEN excluded.reachable = 0 OR excluded.busy != 0 THEN managed_host_snapshots.dot_behind
				WHEN excluded.dot_tracked = 0 THEN 0
				WHEN excluded.dot_commit = managed_host_snapshots.dot_commit THEN managed_host_snapshots.dot_behind
				ELSE 0
			END,
			dot_ahead = CASE
				WHEN excluded.reachable = 0 OR excluded.busy != 0 THEN managed_host_snapshots.dot_ahead
				WHEN excluded.dot_tracked = 0 THEN 0
				WHEN excluded.dot_commit = managed_host_snapshots.dot_commit THEN managed_host_snapshots.dot_ahead
				ELSE 0
			END,
			dot_fetched_at = CASE
				WHEN excluded.reachable = 0 OR excluded.busy != 0 THEN managed_host_snapshots.dot_fetched_at
				WHEN excluded.dot_tracked = 0 THEN NULL
				WHEN excluded.dot_commit = managed_host_snapshots.dot_commit OR excluded.dot_commit = managed_host_snapshots.dot_upstream_commit THEN managed_host_snapshots.dot_fetched_at
				ELSE NULL
			END,
			dot_fetch_error = CASE
				WHEN excluded.reachable = 0 OR excluded.busy != 0 THEN managed_host_snapshots.dot_fetch_error
				WHEN excluded.dot_tracked = 0 THEN ''
				WHEN excluded.dot_commit = managed_host_snapshots.dot_commit THEN managed_host_snapshots.dot_fetch_error
				ELSE ''
			END,
			dot_incoming_json = CASE
				WHEN excluded.reachable = 0 OR excluded.busy != 0 THEN managed_host_snapshots.dot_incoming_json
				WHEN excluded.dot_tracked = 0 THEN ''
				WHEN excluded.dot_commit = managed_host_snapshots.dot_commit THEN managed_host_snapshots.dot_incoming_json
				ELSE ''
			END,
			pending_steps = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.pending_steps ELSE managed_host_snapshots.pending_steps END,
			pending_plan_hash = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.pending_plan_hash ELSE managed_host_snapshots.pending_plan_hash END,
			requires_interactive = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.requires_interactive ELSE managed_host_snapshots.requires_interactive END,
			doctor_issues = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.doctor_issues ELSE managed_host_snapshots.doctor_issues END,
			doctor_repairable = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.doctor_repairable ELSE managed_host_snapshots.doctor_repairable END,
			last_error = excluded.last_error,
			answered = excluded.answered,
			status_json = CASE WHEN excluded.reachable != 0 AND excluded.busy = 0 THEN excluded.status_json ELSE managed_host_snapshots.status_json END,
			tend_lock_held = 0, -- until tend has been asked
			tend_unknown = managed_host_snapshots.tend_unknown != 0 OR managed_host_snapshots.tend_version <> '',
			complete_at = CASE WHEN excluded.reachable != 0 THEN managed_host_snapshots.complete_at ELSE NULL END,
			tend_silent_since = CASE WHEN excluded.reachable != 0 THEN managed_host_snapshots.tend_silent_since ELSE NULL END,
			unreachable_since = CASE
				WHEN excluded.reachable != 0 THEN NULL
				WHEN excluded.answered > managed_host_snapshots.answered THEN excluded.checked_at -- it was off and is back
				ELSE COALESCE(managed_host_snapshots.unreachable_since, excluded.checked_at)
			END`,
		snap.HostID, snap.CheckedAt.UTC(), boolToInt(snap.Reachable), boolToInt(snap.Busy),
		boolToInt(snap.SudoProbed), boolToInt(snap.SudoReady), snap.ArcusVersion, snap.ArcusBin, snap.OSBackend, snap.StateDir,
		boolToInt(snap.DotTracked), snap.DotRepoRoot, snap.DotBranch, snap.DotCommit, boolToInt(snap.DotDirty), snap.DotDirtyFiles,
		snap.PendingSteps, snap.PendingPlanHash, boolToInt(snap.RequiresInteractive),
		snap.DoctorIssues, snap.DoctorRepairable, snap.LastError, snap.StatusJSON, unreachableSince, boolToInt(snap.Reachable || snap.Answered),
	)
	if err != nil {
		return fmt.Errorf("upsert host snapshot %d: %w", snap.HostID, err)
	}
	return tx.Commit()
}

// MarkHostCheckComplete records that a check which began at started got everything it asked
// for and found the host free. Guarded by expectedConfigVersion like the other snapshot writes.
func (s *Store) MarkHostCheckComplete(ctx context.Context, hostID, expectedConfigVersion int64, started time.Time) error {
	_, err := s.write.ExecContext(ctx,
		`UPDATE managed_host_snapshots SET complete_at = ?
		 WHERE host_id = ? AND reachable != 0
		   AND EXISTS (SELECT 1 FROM managed_hosts WHERE id = ? AND config_version = ?)`,
		started.UTC(), hostID, hostID, expectedConfigVersion,
	)
	if err != nil {
		return fmt.Errorf("mark host %d check complete: %w", hostID, err)
	}
	return nil
}

// UpdateManagedHostDotFetch records the latest read-only upstream git fetch state onto a host's snapshot,
// guarded by expectedConfigVersion so a superseded target's fetch never contaminates a replacement host.
func (s *Store) UpdateManagedHostDotFetch(
	ctx context.Context,
	hostID, expectedConfigVersion int64,
	branch, localCommit, upstreamCommit string,
	dirty bool,
	dirtyFiles string,
	behind, ahead int,
	incomingJSON, fetchErr string,
	fetchedAt time.Time,
) error {
	if fetchedAt.IsZero() {
		fetchedAt = time.Now().UTC()
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update dot fetch %d: %w", hostID, err)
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

	if fetchErr != "" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE managed_host_snapshots SET dot_fetch_error = ? WHERE host_id = ?`,
			fetchErr, hostID,
		); err != nil {
			return fmt.Errorf("record dot fetch error %d: %w", hostID, err)
		}
		return tx.Commit()
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE managed_host_snapshots
		 SET dot_branch = CASE WHEN ? <> '' THEN ? ELSE dot_branch END,
		     dot_commit = CASE WHEN ? <> '' THEN ? ELSE dot_commit END,
		     dot_dirty = ?,
		     dot_dirty_files = ?,
		     dot_upstream_commit = ?,
		     dot_behind = ?,
		     dot_ahead = ?,
		     dot_fetched_at = ?,
		     dot_fetch_error = '',
		     dot_incoming_json = ?
		 WHERE host_id = ?`,
		branch, branch, localCommit, localCommit, boolToInt(dirty), dirtyFiles,
		upstreamCommit, behind, ahead, fetchedAt.UTC(), incomingJSON, hostID,
	); err != nil {
		return fmt.Errorf("update dot fetch %d: %w", hostID, err)
	}
	return tx.Commit()
}

// UpdateManagedHostDotPushedSHA records a newly pushed dotfiles approval SHA on a host's
// snapshot so post-approval refreshes do not wipe upstream freshness back to unfetched.
func (s *Store) UpdateManagedHostDotPushedSHA(ctx context.Context, hostID, expectedConfigVersion int64, pushedSHA string, at time.Time) error {
	if err := ValidateHexSHA(pushedSHA, 40); err != nil {
		return nil
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if expectedConfigVersion > 0 {
		var curVersion int64
		if err := tx.QueryRowContext(ctx, `SELECT config_version FROM managed_hosts WHERE id = ?`, hostID).Scan(&curVersion); err != nil || curVersion != expectedConfigVersion {
			return nil
		}
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE managed_host_snapshots
		 SET dot_commit = ?, dot_upstream_commit = ?, dot_behind = 0, dot_ahead = 0,
		     dot_fetched_at = ?, dot_fetch_error = '', dot_incoming_json = ''
		 WHERE host_id = ? AND dot_tracked != 0`,
		pushedSHA, pushedSHA, at.UTC(), hostID,
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ListManagedHostsWithStatus loads all hosts paired with their snapshot, active job, latest unconsumed preview,
// and latest outcome_unknown job.
func (s *Store) ListManagedHostsWithStatus(ctx context.Context) ([]ManagedHostWithStatus, error) {
	hosts, err := s.ListManagedHosts(ctx)
	if err != nil {
		return nil, err
	}
	snaps := make(map[int64]ManagedHostSnapshot, len(hosts))
	rows, err := s.read.QueryContext(ctx, `SELECT `+selectSnapshotCols+` FROM managed_host_snapshots`)
	if err != nil {
		return nil, fmt.Errorf("list host snapshots: %w", err)
	}
	for rows.Next() {
		snap, err := scanSnapshot(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan host snapshot: %w", err)
		}
		snaps[snap.HostID] = snap
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	activeJobs, err := s.ListActiveFleetJobs(ctx)
	if err != nil {
		return nil, err
	}
	activeByHost := make(map[int64][]FleetJob, len(activeJobs))
	for _, j := range activeJobs {
		activeByHost[j.HostID] = append(activeByHost[j.HostID], j)
	}

	previewsByHost, err := s.ListLatestUnconsumedPreviews(ctx)
	if err != nil {
		return nil, err
	}
	unknownByHost, err := s.listLatestUnknownByHost(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]ManagedHostWithStatus, 0, len(hosts))
	for _, h := range hosts {
		item := ManagedHostWithStatus{Host: h}
		if snap, ok := snaps[h.ID]; ok {
			sc := snap
			item.Snapshot = &sc
		}
		item.SetActiveJob(activeByHost[h.ID])
		if pj, ok := previewsByHost[h.ID]; ok {
			pc := pj
			item.LatestPreview = &pc
		}
		if uj, ok := unknownByHost[h.ID]; ok {
			uc := uj
			item.LatestUnknown = &uc
		}
		out = append(out, item)
	}
	return out, nil
}

const selectFleetJobCols = `
	j.id, j.host_id, COALESCE(h.name, ''), j.batch_id, j.kind, j.actor, j.session_token_hash, j.status,
	j.action, j.target_ref, j.force_flag, j.preview_job_id, j.consumed_at,
	j.host_config_version, j.host_mutation_seq, j.expected_plan_hash, j.result_plan_hash,
	j.dot_commit_before, j.dot_commit_after, j.aur_pushed_sha, j.run_id, j.plan_json, j.stdout_log, j.stderr_log, j.error_text,
	j.created_at, j.started_at, j.finished_at`

func scanFleetJob(scanner interface{ Scan(...any) error }) (FleetJob, error) {
	var j FleetJob
	var force int
	var previewID sql.NullInt64
	var consumedAt, startedAt, finishedAt sql.NullTime
	if err := scanner.Scan(
		&j.ID, &j.HostID, &j.HostName, &j.BatchID, &j.Kind, &j.Actor, &j.SessionTokenHash, &j.Status,
		&j.Action, &j.TargetRef, &force, &previewID, &consumedAt,
		&j.HostConfigVersion, &j.HostMutationSeq, &j.ExpectedPlanHash, &j.ResultPlanHash,
		&j.DotCommitBefore, &j.DotCommitAfter, &j.AURPushedSHA, &j.RunID, &j.PlanJSON, &j.StdoutLog, &j.StderrLog, &j.ErrorText,
		&j.CreatedAt, &startedAt, &finishedAt,
	); err != nil {
		return FleetJob{}, err
	}
	j.ForceFlag = force != 0
	if previewID.Valid {
		v := previewID.Int64
		j.PreviewJobID = &v
	}
	if consumedAt.Valid {
		t := consumedAt.Time.UTC()
		j.ConsumedAt = &t
	}
	if startedAt.Valid {
		t := startedAt.Time.UTC()
		j.StartedAt = &t
	}
	if finishedAt.Valid {
		t := finishedAt.Time.UTC()
		j.FinishedAt = &t
	}
	return j, nil
}

// CreateFleetJob inserts a new queued fleet job row and returns it within the same transaction.
func (s *Store) CreateFleetJob(ctx context.Context, j FleetJob) (FleetJob, error) {
	if j.Status == "" {
		j.Status = "queued"
	}
	var previewID any
	if j.PreviewJobID != nil && *j.PreviewJobID > 0 {
		previewID = *j.PreviewJobID
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return FleetJob{}, fmt.Errorf("begin create fleet job tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`INSERT INTO fleet_jobs (
			host_id, batch_id, kind, actor, session_token_hash, status,
			action, target_ref, force_flag, preview_job_id,
			host_config_version, host_mutation_seq, expected_plan_hash, dot_commit_before, run_id, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.HostID, j.BatchID, j.Kind, j.Actor, j.SessionTokenHash, j.Status,
		j.Action, j.TargetRef, boolToInt(j.ForceFlag), previewID,
		j.HostConfigVersion, j.HostMutationSeq, j.ExpectedPlanHash, j.DotCommitBefore, j.RunID, time.Now().UTC(),
	)
	if err != nil {
		return FleetJob{}, fmt.Errorf("insert fleet job: %w", err)
	}
	id, _ := res.LastInsertId()
	created, err := getFleetJobTx(ctx, tx, id)
	if err != nil {
		return FleetJob{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetJob{}, fmt.Errorf("commit create fleet job: %w", err)
	}
	return created, nil
}

// ClaimPreviewForApply atomically verifies all preview-to-apply preconditions inside a single
// BEGIN IMMEDIATE transaction, marks the preview row's consumed_at, and inserts the queued apply job.
func (s *Store) ClaimPreviewForApply(
	ctx context.Context,
	previewJobID int64,
	actor, sessionTokenHash string,
	validatePreview func(host ManagedHost, snap ManagedHostSnapshot, preview FleetJob) error,
) (FleetJob, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return FleetJob{}, fmt.Errorf("begin claim preview tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()

	// 1. Re-verify submitting session is valid and unlocked, and that no host is restarting.
	if err := verifyUnlockedSessionTx(ctx, tx, sessionTokenHash, now); err != nil {
		return FleetJob{}, err
	}
	if err := refuseDuringRestartTx(ctx, tx); err != nil {
		return FleetJob{}, err
	}

	// 2. Load preview job row.
	row := tx.QueryRowContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.id = ?`,
		previewJobID,
	)
	preview, err := scanFleetJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return FleetJob{}, ErrNotFound
	}
	if err != nil {
		return FleetJob{}, fmt.Errorf("load preview job %d: %w", previewJobID, err)
	}
	if preview.Kind != "preview" && preview.Kind != "merge_plan" {
		return FleetJob{}, fmt.Errorf("%w: job %d is not a preview job", ErrConflict, previewJobID)
	}
	if preview.Status != "succeeded" {
		return FleetJob{}, fmt.Errorf("%w: preview job %d did not succeed", ErrConflict, previewJobID)
	}
	if preview.ConsumedAt != nil {
		return FleetJob{}, fmt.Errorf("%w: preview job %d has already been applied", ErrConflict, previewJobID)
	}
	if err := ValidateHexSHA(preview.ResultPlanHash, 64); err != nil {
		return FleetJob{}, fmt.Errorf("%w: preview job %d has no valid plan hash", ErrConflict, previewJobID)
	}

	// 3. Load host and verify live/enabled/opted-in/reconcile/version/mutation_seq.
	hRow := tx.QueryRowContext(ctx, `SELECT `+selectManagedHostCols+fromManagedHostJoined+` WHERE h.id = ?`, preview.HostID)
	host, err := scanManagedHost(hRow)
	if errors.Is(err, sql.ErrNoRows) {
		return FleetJob{}, ErrNotFound
	}
	if err != nil {
		return FleetJob{}, fmt.Errorf("load host for preview: %w", err)
	}
	if !host.Enabled {
		return FleetJob{}, fmt.Errorf("%w: host %s is disabled", ErrConflict, host.Name)
	}
	if !host.AllowRemoteApply {
		return FleetJob{}, fmt.Errorf("%w: remote apply is disabled on host %s", ErrConflict, host.Name)
	}
	if host.NeedsReconcile {
		return FleetJob{}, fmt.Errorf("%w: host %s requires reconciliation before applying", ErrConflict, host.Name)
	}
	if host.RackMode == "blueprint" {
		return FleetJob{}, fmt.Errorf("%w: host %s is linked to a Blueprint rack", ErrConflict, host.Name)
	}
	if host.ConfigVersion != preview.HostConfigVersion {
		return FleetJob{}, fmt.Errorf("%w: host %s configuration changed since preview; re-preview first", ErrConflict, host.Name)
	}
	if host.MutationSeq != preview.HostMutationSeq {
		return FleetJob{}, fmt.Errorf("%w: host %s changed since preview; re-preview first", ErrConflict, host.Name)
	}

	// 4. Load snapshot and require sudo_ready = 1.
	sRow := tx.QueryRowContext(ctx,
		`SELECT `+selectSnapshotCols+` FROM managed_host_snapshots WHERE host_id = ?`,
		host.ID,
	)
	snap, err := scanSnapshot(sRow)
	if errors.Is(err, sql.ErrNoRows) || !snap.SudoReady {
		return FleetJob{}, fmt.Errorf("%w: host %s has not passed non-interactive sudo readiness check (check it first)", ErrConflict, host.Name)
	}
	if err != nil {
		return FleetJob{}, fmt.Errorf("load snapshot for preview: %w", err)
	}

	// 5. Caller-level validation of preview plan JSON (dot clean, not requires_interactive, valid action/target).
	if validatePreview != nil {
		if err := validatePreview(host, snap, preview); err != nil {
			return FleetJob{}, err
		}
	}

	// 6. Atomically claim single-use consumption on the preview row itself.
	claimRes, err := tx.ExecContext(ctx,
		`UPDATE fleet_jobs SET consumed_at = ?
		 WHERE id = ? AND consumed_at IS NULL AND status = 'succeeded' AND kind IN ('preview', 'merge_plan')`,
		now, preview.ID,
	)
	if err != nil {
		return FleetJob{}, fmt.Errorf("claim preview job %d: %w", preview.ID, err)
	}
	if n, _ := claimRes.RowsAffected(); n != 1 {
		return FleetJob{}, fmt.Errorf("%w: preview job %d was already claimed", ErrConflict, preview.ID)
	}

	action := preview.Action
	targetRef := preview.TargetRef
	if preview.Kind == "merge_plan" {
		action = "apply"
		targetRef = ""
	} else if action == "" {
		action = "apply"
	}
	insRes, err := tx.ExecContext(ctx,
		`INSERT INTO fleet_jobs (
			host_id, kind, actor, session_token_hash, status,
			action, target_ref, preview_job_id,
			host_config_version, host_mutation_seq, expected_plan_hash, dot_commit_before
		) VALUES (?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, ?)`,
		host.ID, action, actor, sessionTokenHash,
		action, targetRef, preview.ID,
		host.ConfigVersion, host.MutationSeq, preview.ResultPlanHash, snap.DotCommit,
	)
	if err != nil {
		return FleetJob{}, fmt.Errorf("insert apply job: %w", err)
	}
	newJobID, _ := insRes.LastInsertId()
	created, err := getFleetJobTx(ctx, tx, newJobID)
	if err != nil {
		return FleetJob{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetJob{}, fmt.Errorf("commit claim preview: %w", err)
	}
	return created, nil
}

func getFleetJobTx(ctx context.Context, tx *sql.Tx, id int64) (FleetJob, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.id = ?`,
		id,
	)
	j, err := scanFleetJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return FleetJob{}, ErrNotFound
	}
	if err != nil {
		return FleetJob{}, fmt.Errorf("get fleet job %d: %w", id, err)
	}
	return j, nil
}

// GetFleetJob returns a single FleetJob by ID.
func (s *Store) GetFleetJob(ctx context.Context, id int64) (FleetJob, error) {
	row := s.read.QueryRowContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.id = ?`,
		id,
	)
	j, err := scanFleetJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return FleetJob{}, ErrNotFound
	}
	if err != nil {
		return FleetJob{}, fmt.Errorf("get fleet job %d: %w", id, err)
	}
	return j, nil
}

// Actors of checks Backplane makes on its own: in the background, and after it lost contact with an
// update.
const (
	ActorPoller     = "poller"
	ActorReconciler = "reconciler"
)

// finishedOwnCheck matches checks that nobody at Backplane clicked, once they are finished.
const finishedOwnCheck = `(j.kind = 'status' AND (j.actor = '` + ActorPoller + `' OR j.` + byToken + `) AND j.status NOT IN ('queued', 'running'))`

// ListFleetJobs returns recent jobs for hostID (or across all hosts when hostID == 0), leaving out
// finished checks in the background or by an API token. The snapshot has what the last one found.
func (s *Store) ListFleetJobs(ctx context.Context, hostID int64, limit int) ([]FleetJob, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if hostID > 0 {
		rows, err = s.read.QueryContext(ctx,
			`SELECT `+selectFleetJobCols+`
			 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
			 WHERE j.host_id = ? AND NOT `+finishedOwnCheck+`
			 ORDER BY j.id DESC LIMIT ?`,
			hostID, limit,
		)
	} else {
		rows, err = s.read.QueryContext(ctx,
			`SELECT `+selectFleetJobCols+`
			 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
			 WHERE NOT `+finishedOwnCheck+`
			 ORDER BY j.id DESC LIMIT ?`,
			limit,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list fleet jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []FleetJob
	for rows.Next() {
		j, err := scanFleetJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan fleet job: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ListActiveFleetJobs returns all queued or running jobs across the fleet.
func (s *Store) ListActiveFleetJobs(ctx context.Context) ([]FleetJob, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.status IN ('queued', 'running')
		 ORDER BY CASE j.status WHEN 'running' THEN 0 ELSE 1 END, j.id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list active fleet jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []FleetJob
	for rows.Next() {
		j, err := scanFleetJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan active fleet job: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ListLatestUnconsumedPreviews returns the newest succeeded, unconsumed preview/merge_plan job per
// host. One that an API token asked for doesn't wait for anyone.
func (s *Store) ListLatestUnconsumedPreviews(ctx context.Context) (map[int64]FleetJob, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j
		 LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.id IN (
			SELECT MAX(id) FROM fleet_jobs
			WHERE kind IN ('preview', 'merge_plan') AND status = 'succeeded' AND consumed_at IS NULL AND NOT `+byToken+`
			GROUP BY host_id
		 )`,
	)
	if err != nil {
		return nil, fmt.Errorf("list latest previews: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64]FleetJob)
	for rows.Next() {
		j, err := scanFleetJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan latest preview: %w", err)
		}
		out[j.HostID] = j
	}
	return out, rows.Err()
}

func (s *Store) listLatestUnknownByHost(ctx context.Context) (map[int64]FleetJob, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j
		 LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.id IN (
			SELECT MAX(id) FROM fleet_jobs WHERE status = 'outcome_unknown' GROUP BY host_id
		 )`,
	)
	if err != nil {
		return nil, fmt.Errorf("list latest unknown jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64]FleetJob)
	for rows.Next() {
		j, err := scanFleetJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan latest unknown job: %w", err)
		}
		out[j.HostID] = j
	}
	return out, rows.Err()
}

// CreateMergePlanJob atomically verifies session elevation, TOTP, host opt-in/reconcile/live-rack
// invariants, snapshot repo paths, and that pinnedSHA matches this host's latest succeeded fetch
// at its current config_version, then inserts a queued merge_plan job row.
func (s *Store) CreateMergePlanJob(
	ctx context.Context,
	hostID int64,
	actor, sessionTokenHash, pinnedSHA string,
) (FleetJob, error) {
	if err := ValidateHexSHA(pinnedSHA, 40); err != nil {
		return FleetJob{}, fmt.Errorf("invalid pinned commit SHA: %w", err)
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return FleetJob{}, fmt.Errorf("begin create merge_plan tx: %w", err)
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
	if err != nil || !snap.DotTracked || strings.TrimSpace(snap.DotRepoRoot) == "" || strings.TrimSpace(snap.StateDir) == "" {
		return FleetJob{}, fmt.Errorf("%w: check the machine first", ErrConflict)
	}
	if snap.TendVersion != "" {
		return FleetJob{}, fmt.Errorf("%w: tend updates the dotfiles of %s, if its config.toml names them", ErrConflict, host.Name)
	}
	if snap.DotDirty {
		return FleetJob{}, fmt.Errorf("%w: host %s has uncommitted local changes in dot", ErrConflict, host.Name)
	}
	if snap.DotAhead > 0 {
		return FleetJob{}, fmt.Errorf("%w: host %s has %d unpushed local dot commit(s)", ErrConflict, host.Name, snap.DotAhead)
	}
	if snap.DotFetchedAt == nil || snap.DotUpstreamCommit == "" || strings.TrimSpace(snap.DotBranch) == "" {
		return FleetJob{}, fmt.Errorf("%w: check %s before merging its dotfiles", ErrConflict, host.Name)
	}
	if snap.DotUpstreamCommit != pinnedSHA {
		return FleetJob{}, fmt.Errorf("%w: pinned commit %s does not match %s's latest fetched upstream commit (%s)", ErrConflict, pinnedSHA[:10], host.Name, snap.DotUpstreamCommit)
	}
	metaJSON, _ := json.Marshal(struct {
		Branch string `json:"branch"`
	}{Branch: snap.DotBranch})

	res, err := tx.ExecContext(ctx,
		`INSERT INTO fleet_jobs (
			host_id, kind, actor, session_token_hash, status,
			action, target_ref, force_flag,
			host_config_version, host_mutation_seq, dot_commit_before, plan_json
		) VALUES (?, 'merge_plan', ?, ?, 'queued', 'apply', ?, 0, ?, ?, ?, ?)`,
		host.ID, actor, sessionTokenHash,
		pinnedSHA, host.ConfigVersion, host.MutationSeq, snap.DotCommit, string(metaJSON),
	)
	if err != nil {
		return FleetJob{}, fmt.Errorf("insert merge_plan job: %w", err)
	}
	newID, _ := res.LastInsertId()
	created, err := getFleetJobTx(ctx, tx, newID)
	if err != nil {
		return FleetJob{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetJob{}, fmt.Errorf("commit merge_plan job: %w", err)
	}
	return created, nil
}

// StartMutationJob atomically reloads a queued mutation job, re-verifies all security and state
// preconditions (session elevation + 2FA, host enabled/allow_remote_apply/!needs_reconcile/!blueprint,
// config_version, mutation_seq, snapshot readiness), and transitions status from queued -> running
// in one BEGIN IMMEDIATE transaction. If any precondition fails, the job is marked failed in the same tx.
func (s *Store) StartMutationJob(ctx context.Context, jobID int64) (FleetJob, ManagedHost, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return FleetJob{}, ManagedHost{}, fmt.Errorf("begin start mutation tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.id = ?`,
		jobID,
	)
	job, err := scanFleetJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return FleetJob{}, ManagedHost{}, ErrNotFound
	}
	if err != nil {
		return FleetJob{}, ManagedHost{}, fmt.Errorf("load queued mutation %d: %w", jobID, err)
	}
	if job.Status != "queued" {
		return FleetJob{}, ManagedHost{}, ErrNotFound
	}

	now := time.Now().UTC()
	failTx := func(reason error) (FleetJob, ManagedHost, error) {
		_, _ = tx.ExecContext(ctx,
			`UPDATE fleet_jobs SET status = 'failed', error_text = ?, finished_at = ? WHERE id = ? AND status = 'queued'`,
			"precondition check failed before start: "+reason.Error(), now, job.ID,
		)
		if cErr := tx.Commit(); cErr != nil {
			return FleetJob{}, ManagedHost{}, fmt.Errorf("commit failed precondition: %w", cErr)
		}
		return FleetJob{}, ManagedHost{}, reason
	}

	scheduled, err := verifyMutationAuthTx(ctx, tx, job.BatchID, job.SessionTokenHash, now)
	if err != nil {
		return failTx(err)
	}
	host, err := loadManagedHostTx(ctx, tx, job.HostID)
	if err != nil {
		return failTx(err)
	}
	if scheduled {
		if err := checkScheduledRun(host, job.Kind); err != nil {
			return failTx(err)
		}
	}
	if err := checkHostMutable(host, job.HostConfigVersion); err != nil {
		return failTx(err)
	}

	snap, snapErr := loadSnapshotTx(ctx, tx, host.ID)
	switch job.Kind {
	case "merge_plan":
		if snapErr != nil || !snap.DotTracked || strings.TrimSpace(snap.DotRepoRoot) == "" || strings.TrimSpace(snap.StateDir) == "" {
			return failTx(fmt.Errorf("%w: host snapshot missing tracked dot_repo_root or state_dir", ErrConflict))
		}
		if snap.TendVersion != "" {
			return failTx(fmt.Errorf("%w: tend updates the dotfiles of %s, if its config.toml names them", ErrConflict, host.Name))
		}
		if snap.DotDirty {
			return failTx(fmt.Errorf("%w: host %s has uncommitted local changes in dot", ErrConflict, host.Name))
		}
		if snap.DotAhead > 0 {
			return failTx(fmt.Errorf("%w: host %s has %d unpushed local dot commit(s)", ErrConflict, host.Name, snap.DotAhead))
		}
	case "tend_run":
		if snapErr != nil || strings.TrimSpace(snap.TendVersion) == "" {
			return failTx(fmt.Errorf("%w: host %s has no detected tend binary; check it first", ErrConflict, host.Name))
		}
		if host.MutationSeq != job.HostMutationSeq {
			return failTx(fmt.Errorf("%w: host %s changed since tend run was queued; refresh and retry", ErrConflict, host.Name))
		}
		tendMeta := parseTendSnapshotMeta(snap.TendJSON)
		if tendMeta.SchemaVersion < 2 {
			return failTx(fmt.Errorf("%w: host %s runs unsupported tend schema v%d; upgrade tend to v0.2+", ErrConflict, host.Name, tendMeta.SchemaVersion))
		}
		if tendMeta.ConfigError != "" {
			return failTx(fmt.Errorf("%w: host %s has a tend config error (%s); fix config.toml and check again", ErrConflict, host.Name, tendMeta.ConfigError))
		}
		if tendMeta.PackagesEnabled {
			if snap.TendProxmox {
				return failTx(fmt.Errorf("%w: host %s is Proxmox VE; run pveupgrade manually", ErrConflict, host.Name))
			}
			if !snap.TendSudoReady {
				return failTx(fmt.Errorf("%w: host %s tend sudo probe has not passed; configure tend sudoers and check again", ErrConflict, host.Name))
			}
		}
		if job.Action != "os_only" && tendMeta.DotfilesEnabled {
			if snap.DotDirty {
				return failTx(fmt.Errorf("%w: host %s has uncommitted changes in dot; clean dot or run OS packages only", ErrConflict, host.Name))
			}
			if snap.DotAhead > 0 {
				return failTx(fmt.Errorf("%w: host %s has %d unpushed local dot commit(s)", ErrConflict, host.Name, snap.DotAhead))
			}
		}
	case RestartKind:
		if err := checkRestartTx(ctx, tx, host, job); err != nil {
			return failTx(err)
		}
	case "tend_approve_aur", "tend_restart_service":
		if snapErr != nil || strings.TrimSpace(snap.TendVersion) == "" {
			return failTx(fmt.Errorf("%w: host %s has no detected tend binary; check it first", ErrConflict, host.Name))
		}
		if tendMeta := parseTendSnapshotMeta(snap.TendJSON); tendMeta.ConfigError != "" {
			return failTx(fmt.Errorf("%w: host %s has a tend config error (%s); fix config.toml and check again", ErrConflict, host.Name, tendMeta.ConfigError))
		}
	default:
		if host.MutationSeq != job.HostMutationSeq {
			return failTx(fmt.Errorf("%w: host %s changed since preview; re-preview before applying", ErrConflict, host.Name))
		}
		if snapErr != nil || !snap.SudoReady {
			return failTx(fmt.Errorf("%w: host %s sudo_ready check is not passing; check it first", ErrConflict, host.Name))
		}
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE fleet_jobs SET status = 'running', started_at = ? WHERE id = ? AND status = 'queued'`,
		now, job.ID,
	)
	if err != nil {
		return FleetJob{}, ManagedHost{}, fmt.Errorf("mark mutation %d running: %w", job.ID, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return FleetJob{}, ManagedHost{}, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return FleetJob{}, ManagedHost{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetJob{}, ManagedHost{}, fmt.Errorf("commit start mutation %d: %w", job.ID, err)
	}
	job.Status = "running"
	job.StartedAt = &now
	return job, host, nil
}

// StartReadJob atomically validates a queued read job's host is enabled and live, refreshes the job's
// recorded host_config_version and host_mutation_seq to the host's current state at execution time,
// and transitions status from queued -> running.
func (s *Store) StartReadJob(ctx context.Context, jobID int64) (FleetJob, ManagedHost, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return FleetJob{}, ManagedHost{}, fmt.Errorf("begin start read job tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx,
		`SELECT `+selectFleetJobCols+`
		 FROM fleet_jobs j LEFT JOIN managed_hosts h ON h.id = j.host_id
		 WHERE j.id = ?`,
		jobID,
	)
	job, err := scanFleetJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return FleetJob{}, ManagedHost{}, ErrNotFound
	}
	if err != nil {
		return FleetJob{}, ManagedHost{}, fmt.Errorf("load queued read job %d: %w", jobID, err)
	}
	if job.Status != "queued" {
		return FleetJob{}, ManagedHost{}, ErrNotFound
	}

	now := time.Now().UTC()
	host, err := loadManagedHostTx(ctx, tx, job.HostID)
	if err != nil || !host.Enabled || host.RackMode == "blueprint" {
		msg := "host unavailable or disabled"
		if err != nil {
			msg = err.Error()
		} else if host.RackMode == "blueprint" {
			msg = "host is linked to a Blueprint rack"
		}
		_, _ = tx.ExecContext(ctx,
			`UPDATE fleet_jobs SET status = 'failed', error_text = ?, finished_at = ? WHERE id = ? AND status = 'queued'`,
			msg, now, job.ID,
		)
		_ = tx.Commit()
		return FleetJob{}, ManagedHost{}, fmt.Errorf("%w: %s", ErrConflict, msg)
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE fleet_jobs
		 SET status = 'running', started_at = ?, host_config_version = ?, host_mutation_seq = ?
		 WHERE id = ? AND status = 'queued'`,
		now, host.ConfigVersion, host.MutationSeq, job.ID,
	)
	if err != nil {
		return FleetJob{}, ManagedHost{}, fmt.Errorf("mark read job %d running: %w", job.ID, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return FleetJob{}, ManagedHost{}, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return FleetJob{}, ManagedHost{}, err
	}
	if err := tx.Commit(); err != nil {
		return FleetJob{}, ManagedHost{}, fmt.Errorf("commit start read job %d: %w", job.ID, err)
	}
	job.Status = "running"
	job.StartedAt = &now
	job.HostConfigVersion = host.ConfigVersion
	job.HostMutationSeq = host.MutationSeq
	return job, host, nil
}

func verifyUnlockedSessionTx(ctx context.Context, tx *sql.Tx, sessionTokenHash string, now time.Time) error {
	var lockedAt, lastAct sql.NullTime
	var createdAt time.Time
	var idleMins int
	err := tx.QueryRowContext(ctx,
		`SELECT s.locked_at, s.last_activity_at, s.created_at, u.idle_lock_minutes
		 FROM sessions s
		 JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = ? AND s.expires_at > ?`,
		sessionTokenHash, now,
	).Scan(&lockedAt, &lastAct, &createdAt, &idleMins)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidCredentials
	}
	if err != nil {
		return fmt.Errorf("check session lock state: %w", err)
	}
	if lockedAt.Valid {
		return ErrSessionLocked
	}
	ref := createdAt.UTC()
	if lastAct.Valid {
		ref = lastAct.Time.UTC()
	}
	if idleMins > 0 && now.Sub(ref) >= time.Duration(idleMins)*time.Minute {
		return ErrSessionLocked
	}
	return nil
}

func loadManagedHostTx(ctx context.Context, tx *sql.Tx, hostID int64) (ManagedHost, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+selectManagedHostCols+fromManagedHostJoined+` WHERE h.id = ?`, hostID)
	h, err := scanManagedHost(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ManagedHost{}, ErrNotFound
	}
	if err != nil {
		return ManagedHost{}, fmt.Errorf("load managed host %d: %w", hostID, err)
	}
	return h, nil
}

func loadSnapshotTx(ctx context.Context, tx *sql.Tx, hostID int64) (ManagedHostSnapshot, error) {
	row := tx.QueryRowContext(ctx,
		`SELECT `+selectSnapshotCols+` FROM managed_host_snapshots WHERE host_id = ?`,
		hostID,
	)
	snap, err := scanSnapshot(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ManagedHostSnapshot{}, ErrNotFound
	}
	if err != nil {
		return ManagedHostSnapshot{}, fmt.Errorf("load snapshot %d: %w", hostID, err)
	}
	return snap, nil
}

func checkHostMutable(host ManagedHost, expectedConfigVersion int64) error {
	if !host.Enabled {
		return fmt.Errorf("%w: host %s is disabled", ErrConflict, host.Name)
	}
	if !host.AllowRemoteApply {
		return fmt.Errorf("%w: remote apply is disabled on host %s", ErrConflict, host.Name)
	}
	if host.NeedsReconcile {
		return fmt.Errorf("%w: host %s requires reconciliation before running mutations", ErrConflict, host.Name)
	}
	if host.RackMode == "blueprint" {
		return fmt.Errorf("%w: host %s is linked to a Blueprint rack", ErrConflict, host.Name)
	}
	if expectedConfigVersion > 0 && host.ConfigVersion != expectedConfigVersion {
		return fmt.Errorf("%w: host %s configuration changed since job was queued", ErrConflict, host.Name)
	}
	return nil
}

// MarkFleetJobFailedIfQueued marks a still-queued job failed (e.g. if StartMutationJob/StartReadJob
// failed before committing). Returns (false, nil) if the job is already running or terminal.
func (s *Store) MarkFleetJobFailedIfQueued(ctx context.Context, id int64, reason string) (bool, error) {
	res, err := s.write.ExecContext(ctx,
		`UPDATE fleet_jobs SET status = 'failed', error_text = ?, finished_at = ?
		 WHERE id = ? AND status = 'queued'`,
		reason, time.Now().UTC(), id,
	)
	if err != nil {
		return false, fmt.Errorf("mark queued job %d failed: %w", id, err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// MarkFleetJobCancelled cancels a queued job. Returns (false, nil) if it is already running or terminal.
func (s *Store) MarkFleetJobCancelled(ctx context.Context, id int64, reason string) (bool, error) {
	res, err := s.write.ExecContext(ctx,
		`UPDATE fleet_jobs SET status = 'cancelled', error_text = ?, finished_at = ?
		 WHERE id = ? AND status = 'queued'`,
		reason, time.Now().UTC(), id,
	)
	if err != nil {
		return false, fmt.Errorf("cancel queued job %d: %w", id, err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// FleetJobCompletion carries final fields written when a FleetJob finishes.
type FleetJobCompletion struct {
	Status                string // succeeded, failed, cancelled, outcome_unknown
	ResultPlanHash        string
	DotCommitBefore       string
	DotCommitAfter        string
	AURPushedSHA          string
	PlanJSON              string
	StdoutLog             string
	StderrLog             string
	ErrorText             string
	BumpMutationSeq       bool
	SyncJobMutationSeq    bool // true for merge_plan so its own preview matches the bumped mutation_seq
	MarkHostNeedsReconcil bool
	RestartProblem        string // what went wrong with a restart, which alerts at once
}

// CompleteFleetJob atomically records job completion, optional host mutation_seq increment,
// and needs_reconcile flagging on outcome_unknown.
func (s *Store) CompleteFleetJob(ctx context.Context, jobID int64, c FleetJobCompletion) error {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin complete job tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var hostID int64
	err = tx.QueryRowContext(ctx, `SELECT host_id FROM fleet_jobs WHERE id = ?`, jobID).Scan(&hostID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("load job %d host: %w", jobID, err)
	}

	var newSeq int64
	if c.BumpMutationSeq {
		if _, err := tx.ExecContext(ctx,
			`UPDATE managed_hosts SET mutation_seq = mutation_seq + 1, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			hostID,
		); err != nil {
			return fmt.Errorf("bump host mutation_seq: %w", err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT mutation_seq FROM managed_hosts WHERE id = ?`, hostID).Scan(&newSeq); err != nil {
			return fmt.Errorf("read bumped mutation_seq: %w", err)
		}
	}

	if c.Status == "outcome_unknown" || c.MarkHostNeedsReconcil {
		if _, err := tx.ExecContext(ctx,
			`UPDATE managed_hosts SET needs_reconcile = 1, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
			hostID,
		); err != nil {
			return fmt.Errorf("mark host needs_reconcile: %w", err)
		}
	}

	now := time.Now().UTC()
	if c.SyncJobMutationSeq && c.BumpMutationSeq {
		_, err = tx.ExecContext(ctx,
			`UPDATE fleet_jobs
			 SET status = ?, host_mutation_seq = ?, result_plan_hash = ?,
			     dot_commit_before = CASE WHEN ? <> '' THEN ? ELSE dot_commit_before END,
			     dot_commit_after = ?, aur_pushed_sha = ?, plan_json = ?, stdout_log = ?, stderr_log = ?,
			     error_text = ?, finished_at = ?
			 WHERE id = ?`,
			c.Status, newSeq, c.ResultPlanHash, c.DotCommitBefore, c.DotCommitBefore,
			c.DotCommitAfter, c.AURPushedSHA, c.PlanJSON, c.StdoutLog, c.StderrLog, c.ErrorText, now, jobID,
		)
	} else {
		_, err = tx.ExecContext(ctx,
			`UPDATE fleet_jobs
			 SET status = ?, result_plan_hash = ?,
			     dot_commit_before = CASE WHEN ? <> '' THEN ? ELSE dot_commit_before END,
			     dot_commit_after = ?, aur_pushed_sha = ?, plan_json = ?, stdout_log = ?, stderr_log = ?,
			     error_text = ?, finished_at = ?
			 WHERE id = ?`,
			c.Status, c.ResultPlanHash, c.DotCommitBefore, c.DotCommitBefore,
			c.DotCommitAfter, c.AURPushedSHA, c.PlanJSON, c.StdoutLog, c.StderrLog, c.ErrorText, now, jobID,
		)
	}
	if err != nil {
		return fmt.Errorf("complete fleet job %d: %w", jobID, err)
	}
	if c.RestartProblem != "" {
		if err := failRestartTx(ctx, tx, hostID, c.RestartProblem, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// readJobKinds are the jobs that only look at a host.
const readJobKinds = `('status', 'fetch', 'preview')`

// RecoverOrphanedFleetJobs reconciles in-flight fleet jobs left over from an ungraceful shutdown.
// A running change becomes outcome_unknown and flags needs_reconcile on its host, a running check
// becomes failed, and queued jobs become cancelled. With keepRestarts, a running restart stays as it
// is, because the schedule goes on waiting for its host.
func (s *Store) RecoverOrphanedFleetJobs(ctx context.Context, keepRestarts bool) (unknownCount int64, cancelledCount int64, err error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin orphan recovery tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	kept := ""
	if keepRestarts {
		kept = RestartKind
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE fleet_jobs
		 SET status = 'failed', error_text = 'server restarted while job was running', finished_at = ?
		 WHERE status = 'running' AND kind IN `+readJobKinds, now,
	); err != nil {
		return 0, 0, fmt.Errorf("mark orphaned running checks: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE managed_hosts
		 SET needs_reconcile = 1, mutation_seq = mutation_seq + 1, updated_at = CURRENT_TIMESTAMP
		 WHERE id IN (SELECT DISTINCT host_id FROM fleet_jobs WHERE status = 'running' AND kind <> ?)`,
		kept,
	); err != nil {
		return 0, 0, fmt.Errorf("flag orphaned running hosts: %w", err)
	}
	resU, err := tx.ExecContext(ctx,
		`UPDATE fleet_jobs
		 SET status = 'outcome_unknown', error_text = 'server restarted while job was running', finished_at = ?
		 WHERE status = 'running' AND kind <> ?`,
		now, kept,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("mark orphaned running jobs: %w", err)
	}
	unknownCount, _ = resU.RowsAffected()

	resC, err := tx.ExecContext(ctx,
		`UPDATE fleet_jobs
		 SET status = 'cancelled', error_text = 'server restarted before job started', finished_at = ?
		 WHERE status = 'queued'`,
		now,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("cancel orphaned queued jobs: %w", err)
	}
	cancelledCount, _ = resC.RowsAffected()

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit orphan recovery: %w", err)
	}
	return unknownCount, cancelledCount, nil
}

// PruneFleetJobs removes terminal (succeeded/failed/cancelled) jobs older than retention or beyond
// maxRows, and finished checks and jobs of API tokens after a day. It always keeps queued, running and outcome_unknown jobs,
// each host's latest unconsumed preview, last update, last successful update and last restart, and AUR approvals.
func (s *Store) PruneFleetJobs(ctx context.Context, retention time.Duration, maxRows int) (int64, error) {
	if maxRows <= 0 {
		maxRows = 500
	}
	now := time.Now().UTC()
	cutoff := now.Add(-retention)
	res, err := s.write.ExecContext(ctx,
		`DELETE FROM fleet_jobs
		 WHERE status IN ('succeeded', 'failed', 'cancelled')
		   AND NOT (kind = 'tend_approve_aur' AND status = 'succeeded')
		   AND id NOT IN (SELECT MAX(id) FROM fleet_jobs WHERE `+ranTendRun+` GROUP BY host_id)
		   AND id NOT IN (SELECT MAX(id) FROM fleet_jobs WHERE kind = 'tend_run' AND status = 'succeeded' GROUP BY host_id)
		   AND id NOT IN (SELECT MAX(id) FROM fleet_jobs WHERE kind = '`+RestartKind+`' GROUP BY host_id)
		   AND id NOT IN (
		       SELECT MAX(id) FROM fleet_jobs
		       WHERE kind IN ('preview', 'merge_plan') AND status = 'succeeded' AND consumed_at IS NULL AND NOT `+byToken+`
		       GROUP BY host_id
		   )
		   AND CASE WHEN kind = 'status' OR `+byToken+` THEN created_at < ?
		       ELSE created_at < ? OR id NOT IN (SELECT id FROM fleet_jobs WHERE kind <> 'status' AND NOT `+byToken+` ORDER BY id DESC LIMIT ?)
		   END`,
		now.Add(-24*time.Hour), cutoff, maxRows,
	)
	if err != nil {
		return 0, fmt.Errorf("prune fleet jobs: %w", err)
	}
	n, _ := res.RowsAffected()
	if _, err := s.write.ExecContext(ctx,
		`DELETE FROM fleet_batches
		 WHERE expires_at < ? AND id NOT IN (SELECT batch_id FROM fleet_jobs)`, cutoff,
	); err != nil {
		return n, fmt.Errorf("prune fleet batches: %w", err)
	}
	return n, nil
}

// hostLink is what a host is linked to, as the database stores it.
type hostLink struct{ device, integration, vmid any }

// hostLinkTx checks what a host is linked to: a rack device or a guest, or nothing.
func hostLinkTx(ctx context.Context, tx *sql.Tx, h ManagedHost) (hostLink, error) {
	switch {
	case h.DeviceID != nil && h.Guest != nil:
		return hostLink{}, errors.New("a machine is either a device in a rack or a virtual machine")
	case h.DeviceID != nil && *h.DeviceID > 0:
		return hostLink{device: *h.DeviceID}, checkLinkableDeviceTx(ctx, tx, *h.DeviceID, h.ID)
	case h.Guest != nil:
		return hostLink{integration: h.Guest.IntegrationID, vmid: h.Guest.VMID}, checkLinkableGuestTx(ctx, tx, *h.Guest, h.ID)
	}
	return hostLink{}, nil
}

func checkLinkableGuestTx(ctx context.Context, tx *sql.Tx, g GuestRef, currentHostID int64) error {
	var kind string
	err := tx.QueryRowContext(ctx, `SELECT kind FROM integrations WHERE id = ?`, g.IntegrationID).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: the integration of this virtual machine is gone", ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("check integration of guest: %w", err)
	}
	if !HasGuests(kind) || g.VMID <= 0 {
		return errors.New("this isn't a virtual machine or container")
	}
	var other string
	err = tx.QueryRowContext(ctx,
		`SELECT name FROM managed_hosts WHERE guest_integration_id = ? AND guest_vmid = ? AND id <> ?`,
		g.IntegrationID, g.VMID, currentHostID,
	).Scan(&other)
	if err == nil {
		return fmt.Errorf("%w: %s is linked to this virtual machine already", ErrConflict, other)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check guest link uniqueness: %w", err)
	}
	return nil
}

func checkLinkableDeviceTx(ctx context.Context, tx *sql.Tx, deviceID, currentHostID int64) error {
	var rackMode string
	err := tx.QueryRowContext(ctx,
		`SELECT r.mode FROM devices d JOIN racks r ON r.id = d.rack_id WHERE d.id = ?`,
		deviceID,
	).Scan(&rackMode)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: linked rack device not found", ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("check device rack mode: %w", err)
	}
	if NormalizeRackMode(rackMode) == "blueprint" {
		return fmt.Errorf("%w: cannot link a managed host to a Blueprint rack device", ErrConflict)
	}
	var existingHostID int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM managed_hosts WHERE device_id = ?`, deviceID).Scan(&existingHostID)
	if err == nil && existingHostID != currentHostID {
		return fmt.Errorf("%w: rack device is already linked to another managed host", ErrConflict)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check device link uniqueness: %w", err)
	}
	return nil
}

func scanSnapshot(scanner interface{ Scan(...any) error }) (ManagedHostSnapshot, error) {
	var snap ManagedHostSnapshot
	var reachable, busy, sudoProbed, sudoReady, dotTracked, dotDirty, reqInt int
	var tendProxmox, tendSudoProbed, tendSudoReady, tendReboot, tendLockHeld, tendUnknown, answered int
	var dotFetchedAt, completeAt, unreachableSince, tendSilentSince, restartDueSince sql.NullTime
	if err := scanner.Scan(
		&snap.HostID, &snap.CheckedAt, &reachable, &busy, &sudoProbed, &sudoReady,
		&snap.ArcusVersion, &snap.ArcusBin, &snap.OSBackend, &snap.StateDir,
		&dotTracked, &snap.DotRepoRoot, &snap.DotBranch, &snap.DotCommit, &dotDirty, &snap.DotDirtyFiles,
		&snap.DotUpstreamCommit, &snap.DotBehind, &snap.DotAhead, &dotFetchedAt, &snap.DotFetchError, &snap.DotIncomingJSON,
		&snap.PendingSteps, &snap.PendingPlanHash, &reqInt,
		&snap.DoctorIssues, &snap.DoctorRepairable, &snap.LastError, &snap.StatusJSON,
		&snap.TendVersion, &snap.TendBin, &snap.TendOSBackend, &tendProxmox, &tendSudoProbed, &tendSudoReady,
		&snap.TendPackagesCount, &snap.TendPackagesMajor, &snap.TendAURCount, &snap.TendAURFlagged,
		&tendReboot, &snap.TendServicesPending, &tendLockHeld, &tendUnknown, &snap.TendJSON,
		&completeAt, &unreachableSince, &answered, &tendSilentSince, &restartDueSince,
	); err != nil {
		return ManagedHostSnapshot{}, err
	}
	snap.Reachable = reachable != 0
	snap.Busy = busy != 0
	snap.SudoProbed = sudoProbed != 0
	snap.SudoReady = sudoReady != 0
	snap.DotTracked = dotTracked != 0
	snap.DotDirty = dotDirty != 0
	snap.RequiresInteractive = reqInt != 0
	snap.TendProxmox = tendProxmox != 0
	snap.TendSudoProbed = tendSudoProbed != 0
	snap.TendSudoReady = tendSudoReady != 0
	snap.TendRebootRequired = tendReboot != 0
	snap.TendLockHeld = tendLockHeld != 0
	snap.TendUnknown = tendUnknown != 0
	snap.Answered = answered != 0
	snap.DotFetchedAt = utcPtr(dotFetchedAt)
	snap.CompleteAt = utcPtr(completeAt)
	snap.UnreachableSince = utcPtr(unreachableSince)
	snap.TendSilentSince = utcPtr(tendSilentSince)
	snap.RestartDueSince = utcPtr(restartDueSince)
	return snap, nil
}

func utcPtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	u := t.Time.UTC()
	return &u
}

func normalizeTags(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	seen := make(map[string]bool)
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		t := strings.TrimSpace(p)
		if t == "" || seen[strings.ToLower(t)] {
			continue
		}
		seen[strings.ToLower(t)] = true
		out = append(out, t)
	}
	return strings.Join(out, ", ")
}
