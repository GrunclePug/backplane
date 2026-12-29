package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	bpssh "github.com/grunclepug/backplane/internal/ssh"
)

const (
	// ConfigBundleVersion is the current portable JSON backup schema version.
	ConfigBundleVersion = 1

	// ImportModeMerge adds or updates imported resources alongside existing configuration.
	ImportModeMerge = "merge"
	// ImportModeReplace replaces all configuration tables while preserving users, sessions, audit log, webhooks, and built-in templates.
	ImportModeReplace = "replace"

	snapshotPrefix = "backplane-snapshot-"
	snapshotSuffix = ".db"
)

// SnapshotInfo describes a local SQLite snapshot file on disk.
type SnapshotInfo struct {
	Name      string
	SizeBytes int64
	ModTime   time.Time
}

// ConfigSummaryCount holds high-level counts of exportable configuration objects.
type ConfigSummaryCount struct {
	Sites        int
	Templates    int
	Integrations int
	Racks        int
	Devices      int
	Cables       int
	Networks     int
	Allocations  int
	Probes       int
	Dashboards   int
	Widgets      int
	ManagedHosts int
}

// ConfigBundle is a portable, secret-free JSON representation of Backplane configuration.
type ConfigBundle struct {
	FormatVersion   int                 `json:"format_version"`
	AppVersion      string              `json:"app_version,omitempty"`
	ExportedAt      time.Time           `json:"exported_at"`
	SecretsRedacted bool                `json:"secrets_redacted"`
	Sites           []BackupSite        `json:"sites"`
	Templates       []BackupTemplate    `json:"templates,omitempty"`
	Integrations    []BackupIntegration `json:"integrations,omitempty"`
	Racks           []BackupRack        `json:"racks,omitempty"`
	Networks        []BackupNetwork     `json:"networks,omitempty"`
	Probes          []BackupProbe       `json:"probes,omitempty"`
	Dashboards      []BackupDashboard   `json:"dashboards,omitempty"`
	ManagedHosts    []BackupManagedHost `json:"managed_hosts,omitempty"`
}

// BackupManagedHost represents an exported arcus managed host (allow_remote_apply is never imported enabled).
type BackupManagedHost struct {
	Name      string `json:"name"`
	Address   string `json:"address"`
	SSHPort   int    `json:"ssh_port"`
	SSHUser   string `json:"ssh_user"`
	HostKey   string `json:"host_key,omitempty"`
	Enabled   bool   `json:"enabled"`
	Tags      string `json:"tags,omitempty"`
	Notes     string `json:"notes,omitempty"`
	DeviceRef string `json:"device_ref,omitempty"`

	// The virtual machine or container it is, instead of a device.
	GuestIntegrationRef string `json:"guest_integration_ref,omitempty"`
	GuestVMID           int    `json:"guest_vmid,omitempty"`
}

// BackupSite represents a site in a portable JSON bundle.
type BackupSite struct {
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	Description string `json:"description,omitempty"`
}

// BackupTemplate represents a user-defined hardware template in a JSON bundle.
type BackupTemplate struct {
	Manufacturer string         `json:"manufacturer"`
	Model        string         `json:"model"`
	Category     string         `json:"category"`
	UHeight      int            `json:"u_height"`
	DepthMM      int            `json:"depth_mm"`
	WeightKG     float64        `json:"weight_kg"`
	WattageW     int            `json:"wattage_w"`
	FaceStyle    string         `json:"face_style"`
	Ports        []TemplatePort `json:"ports,omitempty"`
}

// BackupIntegration represents an integration shell (API keys and passwords omitted).
type BackupIntegration struct {
	Ref             string `json:"ref"`
	SiteSlug        string `json:"site_slug"`
	Name            string `json:"name"`
	Kind            string `json:"kind"`
	BaseURL         string `json:"base_url,omitempty"`
	SiteRef         string `json:"site_ref,omitempty"`
	Username        string `json:"username,omitempty"`
	LocalUsername   string `json:"local_username,omitempty"`
	InsecureTLS     bool   `json:"insecure_tls,omitempty"`
	Enabled         bool   `json:"enabled"`
	PollIntervalSec int    `json:"poll_interval_sec"`
}

// BackupRack represents a rack cabinet along with its mounted devices and patch cables.
type BackupRack struct {
	Ref           string         `json:"ref"`
	SiteSlug      string         `json:"site_slug"`
	Name          string         `json:"name"`
	Location      string         `json:"location,omitempty"`
	UHeight       int            `json:"u_height"`
	WidthMM       int            `json:"width_mm"`
	DepthMM       int            `json:"depth_mm"`
	PowerBudgetW  int            `json:"power_budget_w"`
	WeightLimitKG float64        `json:"weight_limit_kg"`
	Numbering     string         `json:"numbering"`
	Mode          string         `json:"mode,omitempty"`
	Notes         string         `json:"notes,omitempty"`
	Devices       []BackupDevice `json:"devices,omitempty"`
	Cables        []BackupCable  `json:"cables,omitempty"`
}

// BackupDevice represents a rack-mounted device and its physical ports.
type BackupDevice struct {
	Ref                  string        `json:"ref"`
	ParentRef            string        `json:"parent_ref,omitempty"`
	SlotOrder            int           `json:"slot_order,omitempty"`
	TemplateManufacturer string        `json:"template_manufacturer,omitempty"`
	TemplateModel        string        `json:"template_model,omitempty"`
	Name                 string        `json:"name"`
	Manufacturer         string        `json:"manufacturer,omitempty"`
	Model                string        `json:"model,omitempty"`
	Category             string        `json:"category"`
	UPosition            int           `json:"u_position"`
	UHeight              int           `json:"u_height"`
	Face                 string        `json:"face"`
	DepthMM              int           `json:"depth_mm"`
	WeightKG             float64       `json:"weight_kg"`
	WattageW             int           `json:"wattage_w"`
	FaceStyle            string        `json:"face_style"`
	MgmtIP               string        `json:"mgmt_ip,omitempty"`
	MgmtURL              string        `json:"mgmt_url,omitempty"`
	MAC                  string        `json:"mac,omitempty"`
	Serial               string        `json:"serial,omitempty"`
	Notes                string        `json:"notes,omitempty"`
	IntegrationRef       string        `json:"integration_ref,omitempty"`
	ExternalID           string        `json:"external_id,omitempty"`
	Ports                []BackupPort  `json:"ports,omitempty"`
	Drives               []BackupDrive `json:"drives,omitempty"`
}

// BackupDrive represents a single physical storage drive on an exported device.
type BackupDrive struct {
	SlotIdx   int    `json:"slot_idx"`
	Name      string `json:"name"`
	DriveType string `json:"drive_type"`
	Model     string `json:"model,omitempty"`
	Serial    string `json:"serial,omitempty"`
	Interface string `json:"interface,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	RPM       int    `json:"rpm,omitempty"`
	Pool      string `json:"pool,omitempty"`
	Source    string `json:"source,omitempty"`
}

// BackupPort represents a single physical port on an exported device.
type BackupPort struct {
	PortIdx    int    `json:"port_idx"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Face       string `json:"face,omitempty"`
	SpeedMbps  int    `json:"speed_mbps,omitempty"`
	PoECapable bool   `json:"poe_capable,omitempty"`
	VLANTag    string `json:"vlan_tag,omitempty"`
	Notes      string `json:"notes,omitempty"`
}

// BackupCable connects two exported ports via device refs and port indices.
type BackupCable struct {
	DeviceARef string  `json:"device_a_ref"`
	PortAIdx   int     `json:"port_a_idx"`
	PortASide  string  `json:"port_a_side,omitempty"`
	DeviceBRef string  `json:"device_b_ref"`
	PortBIdx   int     `json:"port_b_idx"`
	PortBSide  string  `json:"port_b_side,omitempty"`
	CableType  string  `json:"cable_type"`
	Color      string  `json:"color"`
	LengthM    float64 `json:"length_m"`
	Label      string  `json:"label,omitempty"`
	Notes      string  `json:"notes,omitempty"`
}

// BackupNetwork represents an IPAM subnet and its allocations.
type BackupNetwork struct {
	SiteSlug    string             `json:"site_slug"`
	Name        string             `json:"name"`
	CIDR        string             `json:"cidr"`
	VLANID      int                `json:"vlan_id"`
	Gateway     string             `json:"gateway,omitempty"`
	DNS         string             `json:"dns,omitempty"`
	Description string             `json:"description,omitempty"`
	Allocations []BackupAllocation `json:"allocations,omitempty"`
}

// BackupAllocation represents a single IPAM allocation.
type BackupAllocation struct {
	IP        string `json:"ip"`
	Hostname  string `json:"hostname,omitempty"`
	MAC       string `json:"mac,omitempty"`
	Status    string `json:"status"`
	DeviceRef string `json:"device_ref,omitempty"`
	Notes     string `json:"notes,omitempty"`
}

// BackupProbe represents an uptime probe definition.
type BackupProbe struct {
	Name           string `json:"name"`
	GroupName      string `json:"group_name"`
	Kind           string `json:"kind"`
	Target         string `json:"target"`
	TargetRedacted bool   `json:"target_redacted,omitempty"` // left out a sign-in or a query
	IntervalSec    int    `json:"interval_sec"`
	TimeoutMS      int    `json:"timeout_ms"`
	ExpectedStatus int    `json:"expected_status"`
	InsecureTLS    bool   `json:"insecure_tls,omitempty"`
	FailThreshold  int    `json:"fail_threshold"`
	DeviceRef      string `json:"device_ref,omitempty"`
	Enabled        bool   `json:"enabled"`
}

// BackupDashboard represents a custom dashboard (access token redacted) and its widgets.
type BackupDashboard struct {
	Name        string         `json:"name"`
	Slug        string         `json:"slug"`
	Description string         `json:"description,omitempty"`
	IsPublic    bool           `json:"is_public"`
	RefreshSec  int            `json:"refresh_sec"`
	Columns     int            `json:"columns"`
	Widgets     []BackupWidget `json:"widgets,omitempty"`
}

// BackupWidget represents a dashboard widget with portable rack/device refs.
type BackupWidget struct {
	Title     string          `json:"title"`
	Kind      string          `json:"kind"`
	ColStart  int             `json:"col_start"`
	ColSpan   int             `json:"col_span"`
	RowStart  int             `json:"row_start"`
	RowSpan   int             `json:"row_span"`
	SortOrder int             `json:"sort_order"`
	RackRef   string          `json:"rack_ref,omitempty"`
	DeviceRef string          `json:"device_ref,omitempty"`
	Config    json.RawMessage `json:"config,omitempty"`
}

// ImportSummary reports counts imported by ImportConfig.
type ImportSummary struct {
	Mode                 string
	Sites                int
	Templates            int
	Integrations         int
	RedactedIntegrations int
	Racks                int
	Devices              int
	UnlinkedDevices      int // copies of a device that is already linked to the same live device
	Ports                int
	Cables               int
	Networks             int
	Allocations          int
	Probes               int
	RedactedProbes       int
	Dashboards           int
	Widgets              int
	ManagedHosts         int
}

// VacuumInto writes a consistent, standalone SQLite hot backup of the live database
// to destPath using SQLite's VACUUM INTO statement.
func (s *Store) VacuumInto(ctx context.Context, destPath string) error {
	return vacuumInto(ctx, s.read, destPath)
}

func vacuumInto(ctx context.Context, db *sql.DB, destPath string) error {
	destPath = strings.TrimSpace(destPath)
	if destPath == "" {
		return errors.New("destination path is required")
	}
	dir := filepath.Dir(destPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create backup dir %s: %w", dir, err)
		}
	}

	stageDir, err := os.MkdirTemp(dir, ".bp-vacuum-*")
	if err != nil {
		return fmt.Errorf("create private staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()
	if err := os.Chmod(stageDir, 0o700); err != nil {
		return fmt.Errorf("chmod staging dir: %w", err)
	}
	tmpPath := filepath.Join(stageDir, "snapshot.db")

	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, tmpPath); err != nil {
		return fmt.Errorf("sqlite vacuum into: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("chmod snapshot: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("finalize snapshot: %w", err)
	}
	return nil
}

// CreateSnapshot writes a timestamped SQLite hot snapshot into backupDir and prunes older snapshots
// beyond keep (when keep > 0).
func (s *Store) CreateSnapshot(ctx context.Context, backupDir string, keep int) (SnapshotInfo, error) {
	backupDir = strings.TrimSpace(backupDir)
	if backupDir == "" {
		return SnapshotInfo{}, errors.New("local backup directory is not configured")
	}
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return SnapshotInfo{}, fmt.Errorf("create backup dir: %w", err)
	}

	stamp := time.Now().UTC().Format("20060102-150405")
	name := fmt.Sprintf("%s%s%s", snapshotPrefix, stamp, snapshotSuffix)
	dest := filepath.Join(backupDir, name)
	for i := 1; i < 1000; i++ {
		if _, err := os.Stat(dest); errors.Is(err, os.ErrNotExist) {
			break
		}
		name = fmt.Sprintf("%s%s-%d%s", snapshotPrefix, stamp, i, snapshotSuffix)
		dest = filepath.Join(backupDir, name)
	}

	if err := s.VacuumInto(ctx, dest); err != nil {
		return SnapshotInfo{}, err
	}
	st, err := os.Stat(dest)
	if err != nil {
		return SnapshotInfo{}, fmt.Errorf("stat snapshot: %w", err)
	}
	if keep > 0 {
		if err := PruneSnapshots(backupDir, keep); err != nil {
			return SnapshotInfo{}, err
		}
	}
	return SnapshotInfo{
		Name:      name,
		SizeBytes: st.Size(),
		ModTime:   st.ModTime().UTC(),
	}, nil
}

// ListSnapshots returns all backplane SQLite snapshots in backupDir sorted newest first.
func ListSnapshots(backupDir string) ([]SnapshotInfo, error) {
	backupDir = strings.TrimSpace(backupDir)
	if backupDir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(backupDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read backup dir: %w", err)
	}
	var out []SnapshotInfo
	for _, e := range entries {
		if e.IsDir() || !isValidSnapshotName(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		out = append(out, SnapshotInfo{
			Name:      e.Name(),
			SizeBytes: info.Size(),
			ModTime:   info.ModTime().UTC(),
		})
	}
	slices.SortFunc(out, func(a, b SnapshotInfo) int {
		if !a.ModTime.Equal(b.ModTime) {
			if a.ModTime.After(b.ModTime) {
				return -1
			}
			return 1
		}
		return strings.Compare(b.Name, a.Name)
	})
	return out, nil
}

// PruneSnapshots deletes the oldest backplane snapshots in backupDir so at most keep remain.
func PruneSnapshots(backupDir string, keep int) error {
	if keep < 1 || strings.TrimSpace(backupDir) == "" {
		return nil
	}
	snaps, err := ListSnapshots(backupDir)
	if err != nil {
		return err
	}
	for i := keep; i < len(snaps); i++ {
		p, err := ResolveSnapshotPath(backupDir, snaps[i].Name)
		if err != nil {
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("prune snapshot %s: %w", snaps[i].Name, err)
		}
	}
	return nil
}

// ResolveSnapshotPath validates name strictly and returns the safe path inside backupDir.
func ResolveSnapshotPath(backupDir, name string) (string, error) {
	backupDir = filepath.Clean(strings.TrimSpace(backupDir))
	if backupDir == "" || backupDir == "." {
		return "", ErrNotFound
	}
	if !isValidSnapshotName(name) {
		return "", ErrNotFound
	}
	full := filepath.Clean(filepath.Join(backupDir, name))
	rel, err := filepath.Rel(backupDir, full)
	if err != nil || rel != name || strings.HasPrefix(rel, "..") {
		return "", ErrNotFound
	}
	info, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", ErrNotFound
		}
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", ErrNotFound
	}
	return full, nil
}

// DeleteSnapshot safely deletes a single local snapshot file from backupDir.
func DeleteSnapshot(backupDir, name string) error {
	full, err := ResolveSnapshotPath(backupDir, name)
	if err != nil {
		return err
	}
	if err := os.Remove(full); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

func isValidSnapshotName(name string) bool {
	if name == "" || filepath.Base(name) != name || strings.ContainsAny(name, "/\\") {
		return false
	}
	if !strings.HasPrefix(name, snapshotPrefix) || !strings.HasSuffix(name, snapshotSuffix) {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

// snapshotRetry is how soon a failed scheduled snapshot is tried again.
const snapshotRetry = 10 * time.Minute

// RunSnapshotLoop keeps a SQLite snapshot no older than interval in backupDir until ctx is
// canceled. The schedule follows the newest snapshot rather than the process, so restarts
// don't postpone it.
func (s *Store) RunSnapshotLoop(ctx context.Context, backupDir string, interval time.Duration, keep int, logger *slog.Logger) {
	if strings.TrimSpace(backupDir) == "" || interval <= 0 {
		return
	}
	for {
		var wait time.Duration
		if snaps, err := ListSnapshots(backupDir); err == nil && len(snaps) > 0 {
			wait = max(0, interval-time.Since(snaps[0].ModTime))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		snapCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		info, err := s.CreateSnapshot(snapCtx, backupDir, keep)
		cancel()
		if err != nil {
			logger.Warn("scheduled sqlite snapshot failed", "dir", backupDir, "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(min(interval, snapshotRetry)):
			}
			continue
		}
		logger.Info("scheduled sqlite snapshot created", "file", info.Name, "bytes", info.SizeBytes)
	}
}

// ConfigCounts returns counts of exportable configuration records.
func (s *Store) ConfigCounts(ctx context.Context) (ConfigSummaryCount, error) {
	var c ConfigSummaryCount
	queries := []struct {
		sql  string
		dest *int
	}{
		{`SELECT COUNT(*) FROM sites`, &c.Sites},
		{`SELECT COUNT(*) FROM device_templates WHERE is_builtin = 0`, &c.Templates},
		{`SELECT COUNT(*) FROM integrations`, &c.Integrations},
		{`SELECT COUNT(*) FROM racks`, &c.Racks},
		{`SELECT COUNT(*) FROM devices`, &c.Devices},
		{`SELECT COUNT(*) FROM cables`, &c.Cables},
		{`SELECT COUNT(*) FROM networks`, &c.Networks},
		{`SELECT COUNT(*) FROM ip_allocations`, &c.Allocations},
		{`SELECT COUNT(*) FROM probes`, &c.Probes},
		{`SELECT COUNT(*) FROM dashboards`, &c.Dashboards},
		{`SELECT COUNT(*) FROM dashboard_widgets`, &c.Widgets},
		{`SELECT COUNT(*) FROM managed_hosts`, &c.ManagedHosts},
	}
	for _, q := range queries {
		if err := s.read.QueryRowContext(ctx, q.sql).Scan(q.dest); err != nil {
			return ConfigSummaryCount{}, err
		}
	}
	return c, nil
}

// ExportConfig exports all structural and monitoring configuration into a portable, secret-free JSON bundle.
// Users, sessions, audit logs, webhook tokens, API keys, local passwords, and dashboard access tokens are excluded,
// and so are the sign-ins and queries of checked addresses and the sign-ins of links.
func (s *Store) ExportConfig(ctx context.Context, appVersion string) (ConfigBundle, error) {
	tx, err := s.read.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ConfigBundle{}, fmt.Errorf("begin export tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	bundle := ConfigBundle{
		FormatVersion:   ConfigBundleVersion,
		AppVersion:      appVersion,
		ExportedAt:      time.Now().UTC(),
		SecretsRedacted: true,
	}

	// 1. Sites
	siteSlugByID := make(map[int64]string)
	siteRows, err := tx.QueryContext(ctx, `SELECT id, name, slug, description FROM sites ORDER BY id`)
	if err != nil {
		return ConfigBundle{}, fmt.Errorf("export sites: %w", err)
	}
	for siteRows.Next() {
		var id int64
		var bs BackupSite
		if err := siteRows.Scan(&id, &bs.Name, &bs.Slug, &bs.Description); err != nil {
			_ = siteRows.Close()
			return ConfigBundle{}, err
		}
		siteSlugByID[id] = bs.Slug
		bundle.Sites = append(bundle.Sites, bs)
	}
	if err := siteRows.Err(); err != nil {
		_ = siteRows.Close()
		return ConfigBundle{}, err
	}
	_ = siteRows.Close()

	// 2. Templates (index all for device lookup, export user-created custom templates)
	type tmplKey struct{ Manufacturer, Model string }
	tmplByID := make(map[int64]tmplKey)
	tmplRows, err := tx.QueryContext(ctx,
		`SELECT id, manufacturer, model, category, u_height, depth_mm, weight_kg, wattage_w, face_style, ports_json, is_builtin
		 FROM device_templates ORDER BY manufacturer, model`,
	)
	if err != nil {
		return ConfigBundle{}, fmt.Errorf("export templates: %w", err)
	}
	for tmplRows.Next() {
		var id int64
		var bt BackupTemplate
		var portsJSON string
		var builtin int
		if err := tmplRows.Scan(
			&id, &bt.Manufacturer, &bt.Model, &bt.Category, &bt.UHeight,
			&bt.DepthMM, &bt.WeightKG, &bt.WattageW, &bt.FaceStyle, &portsJSON, &builtin,
		); err != nil {
			_ = tmplRows.Close()
			return ConfigBundle{}, err
		}
		tmplByID[id] = tmplKey{Manufacturer: bt.Manufacturer, Model: bt.Model}
		if builtin == 0 {
			_ = json.Unmarshal([]byte(portsJSON), &bt.Ports)
			bundle.Templates = append(bundle.Templates, bt)
		}
	}
	if err := tmplRows.Err(); err != nil {
		_ = tmplRows.Close()
		return ConfigBundle{}, err
	}
	_ = tmplRows.Close()

	// 3. Integrations (API keys & local passwords strictly omitted)
	intRefByID := make(map[int64]string)
	intRows, err := tx.QueryContext(ctx,
		`SELECT id, site_id, name, kind, base_url, site_ref, username, local_username, insecure_tls, enabled, poll_interval_sec
		 FROM integrations ORDER BY id`,
	)
	if err != nil {
		return ConfigBundle{}, fmt.Errorf("export integrations: %w", err)
	}
	for intRows.Next() {
		var id, siteID int64
		var insecure, enabled int
		var bi BackupIntegration
		if err := intRows.Scan(
			&id, &siteID, &bi.Name, &bi.Kind, &bi.BaseURL, &bi.SiteRef,
			&bi.Username, &bi.LocalUsername, &insecure, &enabled, &bi.PollIntervalSec,
		); err != nil {
			_ = intRows.Close()
			return ConfigBundle{}, err
		}
		bi.BaseURL = SafeAddress(bi.BaseURL)
		bi.Ref = fmt.Sprintf("int-%d", id)
		bi.SiteSlug = siteSlugByID[siteID]
		bi.InsecureTLS = insecure != 0
		bi.Enabled = enabled != 0
		intRefByID[id] = bi.Ref
		bundle.Integrations = append(bundle.Integrations, bi)
	}
	if err := intRows.Err(); err != nil {
		_ = intRows.Close()
		return ConfigBundle{}, err
	}
	_ = intRows.Close()

	// 4. Racks, Devices, Ports, Cables
	rackRefByID := make(map[int64]string)
	devRefByID := make(map[int64]string)
	type portLookup struct {
		DevRef  string
		PortIdx int
	}
	portByID := make(map[int64]portLookup)

	rackRows, err := tx.QueryContext(ctx,
		`SELECT id, site_id, name, location, u_height, width_mm, depth_mm, power_budget_w, weight_limit_kg, numbering, mode, notes
		 FROM racks ORDER BY id`,
	)
	if err != nil {
		return ConfigBundle{}, fmt.Errorf("export racks: %w", err)
	}
	type rackMeta struct {
		id  int64
		idx int
	}
	var racksMeta []rackMeta
	for rackRows.Next() {
		var id, siteID int64
		var br BackupRack
		if err := rackRows.Scan(
			&id, &siteID, &br.Name, &br.Location, &br.UHeight, &br.WidthMM, &br.DepthMM,
			&br.PowerBudgetW, &br.WeightLimitKG, &br.Numbering, &br.Mode, &br.Notes,
		); err != nil {
			_ = rackRows.Close()
			return ConfigBundle{}, err
		}
		br.Mode = NormalizeRackMode(br.Mode)
		br.Ref = fmt.Sprintf("rack-%d", id)
		br.SiteSlug = siteSlugByID[siteID]
		rackRefByID[id] = br.Ref
		racksMeta = append(racksMeta, rackMeta{id: id, idx: len(bundle.Racks)})
		bundle.Racks = append(bundle.Racks, br)
	}
	if err := rackRows.Err(); err != nil {
		_ = rackRows.Close()
		return ConfigBundle{}, err
	}
	_ = rackRows.Close()

	for _, rm := range racksMeta {
		devRows, err := tx.QueryContext(ctx,
			`SELECT id, parent_device_id, slot_order, template_id, name, manufacturer, model, category, u_position, u_height, face,
			        depth_mm, weight_kg, wattage_w, face_style, mgmt_ip, mgmt_url, mac, serial, notes,
			        integration_id, external_id
			 FROM devices WHERE rack_id = ? ORDER BY parent_device_id IS NOT NULL, u_position, slot_order, id`,
			rm.id,
		)
		if err != nil {
			return ConfigBundle{}, fmt.Errorf("export devices for rack %d: %w", rm.id, err)
		}
		type devMeta struct {
			id  int64
			idx int
		}
		var devsMeta []devMeta
		for devRows.Next() {
			var id int64
			var parentID, tmplID, intID sql.NullInt64
			var bd BackupDevice
			if err := devRows.Scan(
				&id, &parentID, &bd.SlotOrder, &tmplID, &bd.Name, &bd.Manufacturer, &bd.Model, &bd.Category,
				&bd.UPosition, &bd.UHeight, &bd.Face, &bd.DepthMM, &bd.WeightKG, &bd.WattageW,
				&bd.FaceStyle, &bd.MgmtIP, &bd.MgmtURL, &bd.MAC, &bd.Serial, &bd.Notes,
				&intID, &bd.ExternalID,
			); err != nil {
				_ = devRows.Close()
				return ConfigBundle{}, err
			}
			bd.MgmtURL = linkWithoutSignIn(bd.MgmtURL)
			bd.Ref = fmt.Sprintf("dev-%d", id)
			if parentID.Valid && parentID.Int64 > 0 {
				bd.ParentRef = fmt.Sprintf("dev-%d", parentID.Int64)
			}
			if tmplID.Valid {
				if tk, ok := tmplByID[tmplID.Int64]; ok {
					bd.TemplateManufacturer = tk.Manufacturer
					bd.TemplateModel = tk.Model
				}
			}
			if intID.Valid {
				bd.IntegrationRef = intRefByID[intID.Int64]
			}
			devRefByID[id] = bd.Ref
			devsMeta = append(devsMeta, devMeta{id: id, idx: len(bundle.Racks[rm.idx].Devices)})
			bundle.Racks[rm.idx].Devices = append(bundle.Racks[rm.idx].Devices, bd)
		}
		if err := devRows.Err(); err != nil {
			_ = devRows.Close()
			return ConfigBundle{}, err
		}
		_ = devRows.Close()

		for _, dm := range devsMeta {
			pRows, err := tx.QueryContext(ctx,
				`SELECT id, port_idx, name, kind, face, speed_mbps, poe_capable, vlan_tag, notes
				 FROM device_ports WHERE device_id = ? ORDER BY port_idx`,
				dm.id,
			)
			if err != nil {
				return ConfigBundle{}, fmt.Errorf("export ports for device %d: %w", dm.id, err)
			}
			devRef := devRefByID[dm.id]
			for pRows.Next() {
				var pid int64
				var poe int
				var bp BackupPort
				if err := pRows.Scan(&pid, &bp.PortIdx, &bp.Name, &bp.Kind, &bp.Face, &bp.SpeedMbps, &poe, &bp.VLANTag, &bp.Notes); err != nil {
					_ = pRows.Close()
					return ConfigBundle{}, err
				}
				bp.Face = normalizePortFace(bp.Face)
				bp.PoECapable = poe != 0
				portByID[pid] = portLookup{DevRef: devRef, PortIdx: bp.PortIdx}
				bundle.Racks[rm.idx].Devices[dm.idx].Ports = append(bundle.Racks[rm.idx].Devices[dm.idx].Ports, bp)
			}
			if err := pRows.Err(); err != nil {
				_ = pRows.Close()
				return ConfigBundle{}, err
			}
			_ = pRows.Close()

			dRows, err := tx.QueryContext(ctx,
				`SELECT slot_idx, name, drive_type, model, serial, interface, size_bytes, rpm, pool, source
				 FROM device_drives WHERE device_id = ? ORDER BY slot_idx, id`,
				dm.id,
			)
			if err != nil {
				return ConfigBundle{}, fmt.Errorf("export drives for device %d: %w", dm.id, err)
			}
			for dRows.Next() {
				var bdr BackupDrive
				if err := dRows.Scan(
					&bdr.SlotIdx, &bdr.Name, &bdr.DriveType, &bdr.Model, &bdr.Serial,
					&bdr.Interface, &bdr.SizeBytes, &bdr.RPM, &bdr.Pool, &bdr.Source,
				); err != nil {
					_ = dRows.Close()
					return ConfigBundle{}, err
				}
				bdr.DriveType = NormalizeDriveType(bdr.DriveType)
				bundle.Racks[rm.idx].Devices[dm.idx].Drives = append(bundle.Racks[rm.idx].Devices[dm.idx].Drives, bdr)
			}
			if err := dRows.Err(); err != nil {
				_ = dRows.Close()
				return ConfigBundle{}, err
			}
			_ = dRows.Close()
		}

		cRows, err := tx.QueryContext(ctx,
			`SELECT port_a_id, port_a_side, port_b_id, port_b_side, cable_type, color, length_m, label, notes
			 FROM cables WHERE rack_id = ? ORDER BY id`,
			rm.id,
		)
		if err != nil {
			return ConfigBundle{}, fmt.Errorf("export cables for rack %d: %w", rm.id, err)
		}
		for cRows.Next() {
			var paID, pbID int64
			var bc BackupCable
			if err := cRows.Scan(&paID, &bc.PortASide, &pbID, &bc.PortBSide, &bc.CableType, &bc.Color, &bc.LengthM, &bc.Label, &bc.Notes); err != nil {
				_ = cRows.Close()
				return ConfigBundle{}, err
			}
			pa, okA := portByID[paID]
			pb, okB := portByID[pbID]
			if !okA || !okB {
				continue
			}
			bc.DeviceARef = pa.DevRef
			bc.PortAIdx = pa.PortIdx
			bc.DeviceBRef = pb.DevRef
			bc.PortBIdx = pb.PortIdx
			bundle.Racks[rm.idx].Cables = append(bundle.Racks[rm.idx].Cables, bc)
		}
		if err := cRows.Err(); err != nil {
			_ = cRows.Close()
			return ConfigBundle{}, err
		}
		_ = cRows.Close()
	}

	// 5. Networks & IP Allocations
	netRows, err := tx.QueryContext(ctx,
		`SELECT id, site_id, name, cidr, vlan_id, gateway, dns, description FROM networks ORDER BY id`,
	)
	if err != nil {
		return ConfigBundle{}, fmt.Errorf("export networks: %w", err)
	}
	type netMeta struct {
		id  int64
		idx int
	}
	var netsMeta []netMeta
	for netRows.Next() {
		var id, siteID int64
		var bn BackupNetwork
		if err := netRows.Scan(&id, &siteID, &bn.Name, &bn.CIDR, &bn.VLANID, &bn.Gateway, &bn.DNS, &bn.Description); err != nil {
			_ = netRows.Close()
			return ConfigBundle{}, err
		}
		bn.SiteSlug = siteSlugByID[siteID]
		netsMeta = append(netsMeta, netMeta{id: id, idx: len(bundle.Networks)})
		bundle.Networks = append(bundle.Networks, bn)
	}
	if err := netRows.Err(); err != nil {
		_ = netRows.Close()
		return ConfigBundle{}, err
	}
	_ = netRows.Close()

	for _, nm := range netsMeta {
		aRows, err := tx.QueryContext(ctx,
			`SELECT ip, hostname, mac, status, device_id, notes FROM ip_allocations WHERE network_id = ? ORDER BY ip`,
			nm.id,
		)
		if err != nil {
			return ConfigBundle{}, fmt.Errorf("export ip allocations: %w", err)
		}
		for aRows.Next() {
			var devID sql.NullInt64
			var ba BackupAllocation
			if err := aRows.Scan(&ba.IP, &ba.Hostname, &ba.MAC, &ba.Status, &devID, &ba.Notes); err != nil {
				_ = aRows.Close()
				return ConfigBundle{}, err
			}
			if devID.Valid {
				ba.DeviceRef = devRefByID[devID.Int64]
			}
			bundle.Networks[nm.idx].Allocations = append(bundle.Networks[nm.idx].Allocations, ba)
		}
		if err := aRows.Err(); err != nil {
			_ = aRows.Close()
			return ConfigBundle{}, err
		}
		_ = aRows.Close()
		slices.SortFunc(bundle.Networks[nm.idx].Allocations, func(a, b BackupAllocation) int {
			addrA, errA := netip.ParseAddr(a.IP)
			addrB, errB := netip.ParseAddr(b.IP)
			if errA == nil && errB == nil {
				return addrA.Compare(addrB)
			}
			return strings.Compare(a.IP, b.IP)
		})
	}

	// 6. Probes
	pRows, err := tx.QueryContext(ctx,
		`SELECT name, group_name, kind, target, interval_sec, timeout_ms, expected_status, insecure_tls, fail_threshold, device_id, enabled
		 FROM probes ORDER BY id`,
	)
	if err != nil {
		return ConfigBundle{}, fmt.Errorf("export probes: %w", err)
	}
	for pRows.Next() {
		var insecure, enabled int
		var devID sql.NullInt64
		var bp BackupProbe
		if err := pRows.Scan(
			&bp.Name, &bp.GroupName, &bp.Kind, &bp.Target, &bp.IntervalSec,
			&bp.TimeoutMS, &bp.ExpectedStatus, &insecure, &bp.FailThreshold, &devID, &enabled,
		); err != nil {
			_ = pRows.Close()
			return ConfigBundle{}, err
		}
		bp.Target, bp.TargetRedacted = Probe{Name: bp.Name, Kind: bp.Kind, Target: bp.Target}.SafeTarget()
		bp.InsecureTLS = insecure != 0
		bp.Enabled = enabled != 0
		if devID.Valid {
			bp.DeviceRef = devRefByID[devID.Int64]
		}
		bundle.Probes = append(bundle.Probes, bp)
	}
	if err := pRows.Err(); err != nil {
		_ = pRows.Close()
		return ConfigBundle{}, err
	}
	_ = pRows.Close()

	// 7. Dashboards & Widgets (numeric rack_id/device_id lifted to portable refs). Access tokens
	// are secrets and stay out, so a dashboard that needs one is exported as private: restoring
	// it as public would drop the token and open it to everyone.
	dRows, err := tx.QueryContext(ctx,
		`SELECT id, name, slug, description, is_public AND access_token = '', refresh_sec, columns FROM dashboards ORDER BY id`,
	)
	if err != nil {
		return ConfigBundle{}, fmt.Errorf("export dashboards: %w", err)
	}
	type dashMeta struct {
		id  int64
		idx int
	}
	var dashesMeta []dashMeta
	for dRows.Next() {
		var id int64
		var pub int
		var bd BackupDashboard
		if err := dRows.Scan(&id, &bd.Name, &bd.Slug, &bd.Description, &pub, &bd.RefreshSec, &bd.Columns); err != nil {
			_ = dRows.Close()
			return ConfigBundle{}, err
		}
		bd.IsPublic = pub != 0
		dashesMeta = append(dashesMeta, dashMeta{id: id, idx: len(bundle.Dashboards)})
		bundle.Dashboards = append(bundle.Dashboards, bd)
	}
	if err := dRows.Err(); err != nil {
		_ = dRows.Close()
		return ConfigBundle{}, err
	}
	_ = dRows.Close()

	for _, dm := range dashesMeta {
		wRows, err := tx.QueryContext(ctx,
			`SELECT title, kind, col_start, col_span, row_start, row_span, sort_order, config_json
			 FROM dashboard_widgets WHERE dashboard_id = ? ORDER BY sort_order, id`,
			dm.id,
		)
		if err != nil {
			return ConfigBundle{}, fmt.Errorf("export widgets: %w", err)
		}
		for wRows.Next() {
			var cfgJSON string
			var bw BackupWidget
			if err := wRows.Scan(
				&bw.Title, &bw.Kind, &bw.ColStart, &bw.ColSpan, &bw.RowStart, &bw.RowSpan, &bw.SortOrder, &cfgJSON,
			); err != nil {
				_ = wRows.Close()
				return ConfigBundle{}, err
			}
			var cfgMap map[string]any
			if strings.TrimSpace(cfgJSON) != "" && json.Unmarshal([]byte(cfgJSON), &cfgMap) == nil {
				if rawRack, ok := cfgMap["rack_id"]; ok {
					if rid, ok := jsonInt64(rawRack); ok && rid > 0 {
						bw.RackRef = rackRefByID[rid]
					}
					delete(cfgMap, "rack_id")
				}
				if rawDev, ok := cfgMap["device_id"]; ok {
					if did, ok := jsonInt64(rawDev); ok && did > 0 {
						bw.DeviceRef = devRefByID[did]
					}
					delete(cfgMap, "device_id")
				}
				mapWidgetLinks(cfgMap, linkWithoutSignIn)
				if len(cfgMap) > 0 {
					if raw, err := json.Marshal(cfgMap); err == nil {
						bw.Config = raw
					}
				}
			}
			bundle.Dashboards[dm.idx].Widgets = append(bundle.Dashboards[dm.idx].Widgets, bw)
		}
		if err := wRows.Err(); err != nil {
			_ = wRows.Close()
			return ConfigBundle{}, err
		}
		_ = wRows.Close()
	}

	// 8. Managed Hosts (allow_remote_apply, snapshots, and fleet_jobs are never exported)
	mhRows, err := tx.QueryContext(ctx,
		`SELECT name, address, ssh_port, ssh_user, host_key, enabled, tags, notes, device_id, guest_integration_id, guest_vmid
		 FROM managed_hosts ORDER BY id`,
	)
	if err != nil {
		return ConfigBundle{}, fmt.Errorf("export managed hosts: %w", err)
	}
	for mhRows.Next() {
		var mh BackupManagedHost
		var enabled int
		var devID, guestInt, guestVMID sql.NullInt64
		if err := mhRows.Scan(&mh.Name, &mh.Address, &mh.SSHPort, &mh.SSHUser, &mh.HostKey, &enabled, &mh.Tags, &mh.Notes, &devID, &guestInt, &guestVMID); err != nil {
			_ = mhRows.Close()
			return ConfigBundle{}, err
		}
		mh.Enabled = enabled != 0
		if devID.Valid {
			mh.DeviceRef = devRefByID[devID.Int64]
		}
		if guestInt.Valid && guestVMID.Valid {
			mh.GuestIntegrationRef, mh.GuestVMID = intRefByID[guestInt.Int64], int(guestVMID.Int64)
		}
		bundle.ManagedHosts = append(bundle.ManagedHosts, mh)
	}
	if err := mhRows.Err(); err != nil {
		_ = mhRows.Close()
		return ConfigBundle{}, err
	}
	_ = mhRows.Close()

	return bundle, nil
}

// ValidateConfigBundle verifies structural, referential, rack collision, and IPAM invariants
// before touching the database.
func ValidateConfigBundle(b ConfigBundle) error {
	if b.FormatVersion != ConfigBundleVersion {
		return fmt.Errorf("unsupported backup format_version %d (expected %d)", b.FormatVersion, ConfigBundleVersion)
	}

	siteSlugs := make(map[string]bool, len(b.Sites))
	for i, s := range b.Sites {
		name := strings.TrimSpace(s.Name)
		slug := Slugify(s.Slug)
		if name == "" {
			return fmt.Errorf("sites[%d]: name is required", i)
		}
		if strings.TrimSpace(s.Slug) == "" {
			slug = Slugify(name)
		}
		if siteSlugs[slug] {
			return fmt.Errorf("sites[%d]: duplicate site slug %q", i, slug)
		}
		siteSlugs[slug] = true
	}

	for i, t := range b.Templates {
		if strings.TrimSpace(t.Manufacturer) == "" || strings.TrimSpace(t.Model) == "" {
			return fmt.Errorf("templates[%d]: manufacturer and model are required", i)
		}
		if t.UHeight < 1 || t.UHeight > 42 {
			return fmt.Errorf("templates[%d] (%s %s): u_height must be 1..42", i, t.Manufacturer, t.Model)
		}
	}

	intKinds := make(map[string]string, len(b.Integrations)) // by ref
	for i, it := range b.Integrations {
		if strings.TrimSpace(it.Name) == "" {
			return fmt.Errorf("integrations[%d]: name is required", i)
		}
		switch it.Kind {
		case "unifi", "proxmox", "truenas", "prometheus", "snmp", "pihole", "demo":
		default:
			return fmt.Errorf("integrations[%d] (%s): unsupported kind %q", i, it.Name, it.Kind)
		}
		if it.SiteSlug != "" && !siteSlugs[Slugify(it.SiteSlug)] {
			return fmt.Errorf("integrations[%d] (%s): references unknown site %q", i, it.Name, it.SiteSlug)
		}
		if it.Ref != "" {
			if intKinds[it.Ref] != "" {
				return fmt.Errorf("integrations[%d]: duplicate ref %q", i, it.Ref)
			}
			intKinds[it.Ref] = it.Kind
		}
	}

	rackRefs := make(map[string]bool, len(b.Racks))
	devRefs := make(map[string]bool)
	devRackMode := make(map[string]string)
	for ri, rk := range b.Racks {
		if strings.TrimSpace(rk.Name) == "" {
			return fmt.Errorf("racks[%d]: name is required", ri)
		}
		if rk.UHeight < 4 || rk.UHeight > 60 {
			return fmt.Errorf("racks[%d] (%s): u_height must be 4..60", ri, rk.Name)
		}
		if rk.SiteSlug != "" && !siteSlugs[Slugify(rk.SiteSlug)] {
			return fmt.Errorf("racks[%d] (%s): references unknown site %q", ri, rk.Name, rk.SiteSlug)
		}
		if rk.Ref != "" {
			if rackRefs[rk.Ref] {
				return fmt.Errorf("racks[%d]: duplicate ref %q", ri, rk.Ref)
			}
			rackRefs[rk.Ref] = true
		}

		rackDevPorts := make(map[string]map[int]bool, len(rk.Devices))
		for di, d := range rk.Devices {
			if strings.TrimSpace(d.Name) == "" {
				return fmt.Errorf("racks[%d].devices[%d]: name is required", ri, di)
			}
			if d.ParentRef == "" {
				if d.UHeight < 1 || d.UPosition < 1 || d.UPosition+d.UHeight-1 > rk.UHeight {
					return fmt.Errorf("racks[%d].devices[%d] (%s): U%d (%dU) exceeds rack height %dU", ri, di, d.Name, d.UPosition, d.UHeight, rk.UHeight)
				}
				face := normalizeBackupFace(d.Face)
				for prevIdx := 0; prevIdx < di; prevIdx++ {
					prev := rk.Devices[prevIdx]
					if prev.ParentRef != "" {
						continue
					}
					if facesOverlap(face, normalizeBackupFace(prev.Face)) && rangesOverlap(d.UPosition, d.UHeight, prev.UPosition, prev.UHeight) {
						return fmt.Errorf("racks[%d]: device %q (U%d %dU %s) overlaps %q (U%d %dU %s)",
							ri, d.Name, d.UPosition, d.UHeight, face, prev.Name, prev.UPosition, prev.UHeight, normalizeBackupFace(prev.Face))
					}
				}
			}
			if d.IntegrationRef != "" && intKinds[d.IntegrationRef] == "" {
				return fmt.Errorf("racks[%d].devices[%d] (%s): unknown integration_ref %q", ri, di, d.Name, d.IntegrationRef)
			}
			ref := d.Ref
			if ref == "" {
				ref = fmt.Sprintf("rack%d-dev%d", ri, di)
			}
			if devRefs[ref] {
				return fmt.Errorf("racks[%d].devices[%d]: duplicate device ref %q", ri, di, ref)
			}
			devRefs[ref] = true
			devRackMode[ref] = NormalizeRackMode(rk.Mode)

			pSet := make(map[int]bool, len(d.Ports))
			for pi, p := range d.Ports {
				if p.PortIdx < 1 {
					return fmt.Errorf("racks[%d].devices[%d].ports[%d]: port_idx must be >= 1", ri, di, pi)
				}
				if pSet[p.PortIdx] {
					return fmt.Errorf("racks[%d].devices[%d]: duplicate port_idx %d", ri, di, p.PortIdx)
				}
				pSet[p.PortIdx] = true
			}
			rackDevPorts[ref] = pSet
		}

		usedPorts := make(map[string]bool)
		for ci, c := range rk.Cables {
			portsA, okA := rackDevPorts[c.DeviceARef]
			portsB, okB := rackDevPorts[c.DeviceBRef]
			if !okA || !portsA[c.PortAIdx] {
				return fmt.Errorf("racks[%d].cables[%d]: unknown endpoint A %s:%d", ri, ci, c.DeviceARef, c.PortAIdx)
			}
			if !okB || !portsB[c.PortBIdx] {
				return fmt.Errorf("racks[%d].cables[%d]: unknown endpoint B %s:%d", ri, ci, c.DeviceBRef, c.PortBIdx)
			}
			if c.DeviceARef == c.DeviceBRef && c.PortAIdx == c.PortBIdx {
				return fmt.Errorf("racks[%d].cables[%d]: cannot connect port to itself", ri, ci)
			}
			sideA := "front"
			if strings.EqualFold(strings.TrimSpace(c.PortASide), "rear") {
				sideA = "rear"
			}
			sideB := "front"
			if strings.EqualFold(strings.TrimSpace(c.PortBSide), "rear") {
				sideB = "rear"
			}
			keyA := fmt.Sprintf("%s#%d#%s", c.DeviceARef, c.PortAIdx, sideA)
			keyB := fmt.Sprintf("%s#%d#%s", c.DeviceBRef, c.PortBIdx, sideB)
			if usedPorts[keyA] || usedPorts[keyB] {
				return fmt.Errorf("racks[%d].cables[%d]: port already has a cable attached", ri, ci)
			}
			usedPorts[keyA] = true
			usedPorts[keyB] = true
		}
	}

	for ni, n := range b.Networks {
		if strings.TrimSpace(n.Name) == "" {
			return fmt.Errorf("networks[%d]: name is required", ni)
		}
		prefix, err := netip.ParsePrefix(strings.TrimSpace(n.CIDR))
		if err != nil {
			return fmt.Errorf("networks[%d] (%s): invalid CIDR %q", ni, n.Name, n.CIDR)
		}
		if n.SiteSlug != "" && !siteSlugs[Slugify(n.SiteSlug)] {
			return fmt.Errorf("networks[%d] (%s): references unknown site %q", ni, n.Name, n.SiteSlug)
		}
		seenIP := make(map[string]bool, len(n.Allocations))
		for ai, a := range n.Allocations {
			addr, err := netip.ParseAddr(strings.TrimSpace(a.IP))
			if err != nil {
				return fmt.Errorf("networks[%d].allocations[%d]: invalid IP %q", ni, ai, a.IP)
			}
			if !prefix.Contains(addr) {
				return fmt.Errorf("networks[%d].allocations[%d]: IP %s is outside %s", ni, ai, addr, prefix)
			}
			norm := addr.String()
			if seenIP[norm] {
				return fmt.Errorf("networks[%d]: duplicate IP %s", ni, norm)
			}
			seenIP[norm] = true
		}
	}

	for pi, pr := range b.Probes {
		if strings.TrimSpace(pr.Name) == "" || strings.TrimSpace(pr.Target) == "" {
			return fmt.Errorf("probes[%d]: name and target are required", pi)
		}
		switch pr.Kind {
		case "icmp", "tcp", "http":
		default:
			return fmt.Errorf("probes[%d] (%s): unsupported kind %q", pi, pr.Name, pr.Kind)
		}
	}

	dashSlugs := make(map[string]bool, len(b.Dashboards))
	for di, d := range b.Dashboards {
		if strings.TrimSpace(d.Name) == "" {
			return fmt.Errorf("dashboards[%d]: name is required", di)
		}
		slug := Slugify(d.Slug)
		if strings.TrimSpace(d.Slug) == "" {
			slug = Slugify(d.Name)
		}
		if dashSlugs[slug] {
			return fmt.Errorf("dashboards[%d]: duplicate dashboard slug %q", di, slug)
		}
		dashSlugs[slug] = true
	}

	seenHostName := make(map[string]bool, len(b.ManagedHosts))
	seenHostTarget := make(map[string]bool, len(b.ManagedHosts))
	seenHostDev := make(map[string]bool, len(b.ManagedHosts))
	type guestKey struct {
		ref  string
		vmid int
	}
	seenHostGuest := make(map[guestKey]bool, len(b.ManagedHosts))
	for hi, mh := range b.ManagedHosts {
		name := strings.TrimSpace(mh.Name)
		addr := strings.TrimSpace(mh.Address)
		user := strings.TrimSpace(mh.SSHUser)
		port := mh.SSHPort
		if port == 0 {
			port = 22
		}
		if err := ValidateManagedHostFields(name, addr, user, port); err != nil {
			return fmt.Errorf("managed_hosts[%d] (%s): %w", hi, name, err)
		}
		if mh.HostKey != "" {
			if _, err := bpssh.NormalizeHostKey(mh.HostKey); err != nil {
				return fmt.Errorf("managed_hosts[%d] (%s): %w", hi, name, err)
			}
		}
		if seenHostName[name] {
			return fmt.Errorf("managed_hosts[%d]: duplicate host name %q", hi, name)
		}
		seenHostName[name] = true
		targetKey := fmt.Sprintf("%s\x00%d\x00%s", addr, port, user)
		if seenHostTarget[targetKey] {
			return fmt.Errorf("managed_hosts[%d] (%s): duplicate SSH target %s@%s:%d", hi, name, user, addr, port)
		}
		seenHostTarget[targetKey] = true
		if mh.DeviceRef != "" {
			if !devRefs[mh.DeviceRef] {
				return fmt.Errorf("managed_hosts[%d] (%s): unknown device_ref %q", hi, name, mh.DeviceRef)
			}
			if devRackMode[mh.DeviceRef] == "blueprint" {
				return fmt.Errorf("managed_hosts[%d] (%s): cannot link to Blueprint rack device %q", hi, name, mh.DeviceRef)
			}
			if seenHostDev[mh.DeviceRef] {
				return fmt.Errorf("managed_hosts[%d] (%s): duplicate device_ref %q", hi, name, mh.DeviceRef)
			}
			seenHostDev[mh.DeviceRef] = true
		}
		if guest := (guestKey{mh.GuestIntegrationRef, mh.GuestVMID}); guest != (guestKey{}) {
			switch {
			case mh.DeviceRef != "":
				return fmt.Errorf("managed_hosts[%d] (%s): has both a device_ref and a guest", hi, name)
			case !HasGuests(intKinds[guest.ref]) || guest.vmid <= 0:
				return fmt.Errorf("managed_hosts[%d] (%s): unknown guest %d of integration %q", hi, name, guest.vmid, guest.ref)
			case seenHostGuest[guest]:
				return fmt.Errorf("managed_hosts[%d] (%s): duplicate guest %d of integration %q", hi, name, guest.vmid, guest.ref)
			}
			seenHostGuest[guest] = true
		}
	}

	return nil
}

// ImportConfig validates and imports a ConfigBundle inside a single atomic SQLite transaction.
// In ImportModeReplace, all configuration tables are replaced while users, sessions, audit_log,
// alert_webhooks, and built-in device templates are preserved.
// In ImportModeMerge, imported resources are added alongside existing configuration.
func (s *Store) ImportConfig(ctx context.Context, bundle ConfigBundle, mode string) (ImportSummary, error) {
	if mode != ImportModeMerge && mode != ImportModeReplace {
		return ImportSummary{}, fmt.Errorf("invalid import mode %q (expected merge or replace)", mode)
	}
	if err := ValidateConfigBundle(bundle); err != nil {
		return ImportSummary{}, err
	}

	summary := ImportSummary{Mode: mode}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("begin import tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if mode == ImportModeReplace {
		var runningFleet int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM fleet_jobs WHERE status = 'running'`).Scan(&runningFleet); err != nil {
			return ImportSummary{}, fmt.Errorf("check running fleet jobs: %w", err)
		}
		if runningFleet > 0 {
			return ImportSummary{}, fmt.Errorf("%w: cannot replace configuration while fleet jobs are running", ErrConflict)
		}
		deletes := []string{
			`DELETE FROM told_decisions`,
			`DELETE FROM fleet_jobs`,
			`DELETE FROM fleet_batches`,
			`DELETE FROM managed_host_snapshots`,
			`DELETE FROM managed_hosts`,
			`DELETE FROM dashboard_widgets`,
			`DELETE FROM dashboards`,
			`DELETE FROM probes`,
			`DELETE FROM ip_allocations`,
			`DELETE FROM networks`,
			`DELETE FROM cables`,
			`DELETE FROM device_drives`,
			`DELETE FROM device_ports`,
			`DELETE FROM devices`,
			`DELETE FROM racks`,
			`DELETE FROM integrations`,
			`DELETE FROM sites`,
			`DELETE FROM device_templates WHERE is_builtin = 0`,
		}
		for _, q := range deletes {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return ImportSummary{}, fmt.Errorf("clear table before replace (%s): %w", q, err)
			}
		}
	}

	// 1. Sites
	siteIDBySlug := make(map[string]int64)
	existingSiteRows, err := tx.QueryContext(ctx, `SELECT id, slug FROM sites`)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("load existing sites: %w", err)
	}
	var fallbackSiteID int64
	for existingSiteRows.Next() {
		var id int64
		var slug string
		if err := existingSiteRows.Scan(&id, &slug); err != nil {
			_ = existingSiteRows.Close()
			return ImportSummary{}, err
		}
		siteIDBySlug[slug] = id
		if fallbackSiteID == 0 {
			fallbackSiteID = id
		}
	}
	_ = existingSiteRows.Close()

	for _, bs := range bundle.Sites {
		slug := Slugify(bs.Slug)
		if strings.TrimSpace(bs.Slug) == "" {
			slug = Slugify(bs.Name)
		}
		if id, exists := siteIDBySlug[slug]; exists {
			if fallbackSiteID == 0 {
				fallbackSiteID = id
			}
			continue
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO sites (name, slug, description) VALUES (?, ?, ?)`,
			strings.TrimSpace(bs.Name), slug, bs.Description,
		)
		if err != nil {
			return ImportSummary{}, fmt.Errorf("insert site %q: %w", bs.Name, err)
		}
		id, _ := res.LastInsertId()
		siteIDBySlug[slug] = id
		if fallbackSiteID == 0 {
			fallbackSiteID = id
		}
		summary.Sites++
	}

	ensureSiteID := func(slug string) (int64, error) {
		if slug != "" {
			if id, ok := siteIDBySlug[Slugify(slug)]; ok {
				return id, nil
			}
		}
		if fallbackSiteID != 0 {
			return fallbackSiteID, nil
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO sites (name, slug, description) VALUES ('Homelab', 'homelab', '')`)
		if err != nil {
			return 0, fmt.Errorf("create default site: %w", err)
		}
		id, _ := res.LastInsertId()
		siteIDBySlug["homelab"] = id
		fallbackSiteID = id
		summary.Sites++
		return id, nil
	}

	// 2. Templates (load existing builtin + custom, then upsert imported custom templates)
	tmplIDByKey := make(map[string]int64)
	tmplBuiltinByKey := make(map[string]bool)
	tRows, err := tx.QueryContext(ctx, `SELECT id, manufacturer, model, is_builtin FROM device_templates`)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("load templates: %w", err)
	}
	for tRows.Next() {
		var id int64
		var mfr, model string
		var builtin int
		if err := tRows.Scan(&id, &mfr, &model, &builtin); err != nil {
			_ = tRows.Close()
			return ImportSummary{}, err
		}
		k := templateLookupKey(mfr, model)
		tmplIDByKey[k] = id
		tmplBuiltinByKey[k] = builtin != 0
	}
	_ = tRows.Close()

	for _, bt := range bundle.Templates {
		k := templateLookupKey(bt.Manufacturer, bt.Model)
		if tmplBuiltinByKey[k] {
			continue
		}
		portsJSON, err := json.Marshal(bt.Ports)
		if err != nil {
			return ImportSummary{}, fmt.Errorf("marshal template ports: %w", err)
		}
		cat := strings.TrimSpace(bt.Category)
		if cat == "" {
			cat = "other"
		}
		faceStyle := strings.TrimSpace(bt.FaceStyle)
		if faceStyle == "" {
			faceStyle = "server_dark"
		}
		if existingID, exists := tmplIDByKey[k]; exists {
			_, err = tx.ExecContext(ctx,
				`UPDATE device_templates SET category = ?, u_height = ?, depth_mm = ?, weight_kg = ?, wattage_w = ?, face_style = ?, ports_json = ?
				 WHERE id = ? AND is_builtin = 0`,
				cat, bt.UHeight, bt.DepthMM, bt.WeightKG, bt.WattageW, faceStyle, string(portsJSON), existingID,
			)
			if err != nil {
				return ImportSummary{}, fmt.Errorf("update template %s %s: %w", bt.Manufacturer, bt.Model, err)
			}
			summary.Templates++
			continue
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO device_templates (manufacturer, model, category, u_height, depth_mm, weight_kg, wattage_w, face_style, ports_json, is_builtin)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
			strings.TrimSpace(bt.Manufacturer), strings.TrimSpace(bt.Model), cat, bt.UHeight,
			bt.DepthMM, bt.WeightKG, bt.WattageW, faceStyle, string(portsJSON),
		)
		if err != nil {
			return ImportSummary{}, fmt.Errorf("insert template %s %s: %w", bt.Manufacturer, bt.Model, err)
		}
		id, _ := res.LastInsertId()
		tmplIDByKey[k] = id
		summary.Templates++
	}

	// 3. Integrations (non-demo imports start disabled with clear notice since secrets were redacted)
	intIDByRef := make(map[string]int64)
	for _, bi := range bundle.Integrations {
		siteID, err := ensureSiteID(bi.SiteSlug)
		if err != nil {
			return ImportSummary{}, err
		}
		if mode == ImportModeMerge {
			var existingID int64
			err := tx.QueryRowContext(ctx,
				`SELECT id FROM integrations WHERE site_id = ? AND name = ? AND kind = ? LIMIT 1`,
				siteID, strings.TrimSpace(bi.Name), bi.Kind,
			).Scan(&existingID)
			if err == nil {
				if bi.Ref != "" {
					intIDByRef[bi.Ref] = existingID
				}
				continue
			}
		}

		pollSec := bi.PollIntervalSec
		if pollSec < 5 {
			pollSec = 15
		}
		enabled := bi.Enabled
		lastErr := ""
		if bi.Kind != "demo" {
			enabled = false
			lastErr = "A setup file has no keys. Enter the API key, check the address and turn it on."
			summary.RedactedIntegrations++
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO integrations (site_id, name, kind, base_url, site_ref, api_key, username, local_username, local_password, insecure_tls, enabled, poll_interval_sec, last_error)
			 VALUES (?, ?, ?, ?, ?, '', ?, ?, '', ?, ?, ?, ?)`,
			siteID, strings.TrimSpace(bi.Name), bi.Kind, strings.TrimSpace(bi.BaseURL), strings.TrimSpace(bi.SiteRef),
			strings.TrimSpace(bi.Username), strings.TrimSpace(bi.LocalUsername),
			boolToInt(bi.InsecureTLS), boolToInt(enabled), pollSec, lastErr,
		)
		if err != nil {
			return ImportSummary{}, fmt.Errorf("insert integration %q: %w", bi.Name, err)
		}
		id, _ := res.LastInsertId()
		if bi.Ref != "" {
			intIDByRef[bi.Ref] = id
		}
		summary.Integrations++
	}

	// 4. Racks, Devices, Ports, Cables
	rackIDByRef := make(map[string]int64)
	devIDByRef := make(map[string]int64)
	for ri, br := range bundle.Racks {
		siteID, err := ensureSiteID(br.SiteSlug)
		if err != nil {
			return ImportSummary{}, err
		}
		widthMM := br.WidthMM
		if widthMM <= 0 {
			widthMM = 600
		}
		depthMM := br.DepthMM
		if depthMM <= 0 {
			depthMM = 1000
		}
		powerW := br.PowerBudgetW
		if powerW <= 0 {
			powerW = 1800
		}
		weightKG := br.WeightLimitKG
		if weightKG <= 0 {
			weightKG = 400
		}
		numbering := br.Numbering
		if numbering != "top_down" {
			numbering = "bottom_up"
		}
		rackName := strings.TrimSpace(br.Name)
		if mode == ImportModeMerge {
			var cnt int
			_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM racks WHERE site_id = ? AND name = ?`, siteID, rackName).Scan(&cnt)
			if cnt > 0 {
				rackName = rackName + " (imported)"
			}
		}

		rackMode := NormalizeRackMode(br.Mode)
		res, err := tx.ExecContext(ctx,
			`INSERT INTO racks (site_id, name, location, u_height, width_mm, depth_mm, power_budget_w, weight_limit_kg, numbering, mode, notes)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			siteID, rackName, br.Location, br.UHeight, widthMM, depthMM, powerW, weightKG, numbering, rackMode, br.Notes,
		)
		if err != nil {
			return ImportSummary{}, fmt.Errorf("insert rack %q: %w", br.Name, err)
		}
		rackID, _ := res.LastInsertId()
		if br.Ref != "" {
			rackIDByRef[br.Ref] = rackID
		}
		summary.Racks++

		portIDByKey := make(map[string]int64)
		for di, bd := range br.Devices {
			var tmplID sql.NullInt64
			if bd.TemplateManufacturer != "" && bd.TemplateModel != "" {
				if tid, ok := tmplIDByKey[templateLookupKey(bd.TemplateManufacturer, bd.TemplateModel)]; ok {
					tmplID = sql.NullInt64{Int64: tid, Valid: true}
				}
			}
			var intID sql.NullInt64
			if bd.IntegrationRef != "" {
				if iid, ok := intIDByRef[bd.IntegrationRef]; ok {
					intID = sql.NullInt64{Int64: iid, Valid: true}
				}
			}
			externalID := strings.TrimSpace(bd.ExternalID)
			if mode == ImportModeMerge && intID.Valid && externalID != "" {
				var taken int
				if err := tx.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM devices WHERE integration_id = ? AND external_id = ?`, intID, externalID,
				).Scan(&taken); err != nil {
					return ImportSummary{}, fmt.Errorf("check live link of %q: %w", bd.Name, err)
				}
				if taken > 0 {
					intID, externalID = sql.NullInt64{}, ""
					summary.UnlinkedDevices++
				}
			}
			cat := strings.TrimSpace(bd.Category)
			if cat == "" {
				cat = "server"
			}
			face := normalizeBackupFace(bd.Face)
			faceStyle := strings.TrimSpace(bd.FaceStyle)
			if faceStyle == "" {
				faceStyle = "server_dark"
			}
			var parentID sql.NullInt64
			if bd.ParentRef != "" {
				if pid, ok := devIDByRef[bd.ParentRef]; ok {
					parentID = sql.NullInt64{Int64: pid, Valid: true}
				}
			}
			dRes, err := tx.ExecContext(ctx,
				`INSERT INTO devices (
					rack_id, parent_device_id, slot_order, template_id, name, manufacturer, model, category,
					u_position, u_height, face, depth_mm, weight_kg, wattage_w, face_style,
					mgmt_ip, mgmt_url, mac, serial, notes, integration_id, external_id
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				rackID, parentID, bd.SlotOrder, tmplID, strings.TrimSpace(bd.Name), bd.Manufacturer, bd.Model, cat,
				bd.UPosition, bd.UHeight, face, bd.DepthMM, bd.WeightKG, bd.WattageW, faceStyle,
				strings.TrimSpace(bd.MgmtIP), sanitizeSafeURL(bd.MgmtURL, false),
				strings.ToLower(strings.TrimSpace(bd.MAC)), strings.TrimSpace(bd.Serial), bd.Notes,
				intID, externalID,
			)
			if err != nil {
				return ImportSummary{}, fmt.Errorf("insert device %q: %w", bd.Name, err)
			}
			devID, _ := dRes.LastInsertId()
			ref := bd.Ref
			if ref == "" {
				ref = fmt.Sprintf("rack%d-dev%d", ri, di)
			}
			devIDByRef[ref] = devID
			summary.Devices++

			for _, bp := range bd.Ports {
				pKind := strings.TrimSpace(bp.Kind)
				if pKind == "" {
					pKind = "rj45"
				}
				pName := strings.TrimSpace(bp.Name)
				if pName == "" {
					pName = fmt.Sprintf("Port %d", bp.PortIdx)
				}
				pFace := normalizePortFace(bp.Face)
				if bp.Face == "" && bd.Category == "patch_panel" {
					pFace = "both"
				}
				pRes, err := tx.ExecContext(ctx,
					`INSERT INTO device_ports (device_id, port_idx, name, kind, face, speed_mbps, poe_capable, vlan_tag, notes)
					 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					devID, bp.PortIdx, pName, pKind, pFace, max(0, bp.SpeedMbps), boolToInt(bp.PoECapable), bp.VLANTag, bp.Notes,
				)
				if err != nil {
					return ImportSummary{}, fmt.Errorf("insert port %s:%d: %w", bd.Name, bp.PortIdx, err)
				}
				pid, _ := pRes.LastInsertId()
				portIDByKey[fmt.Sprintf("%s#%d", ref, bp.PortIdx)] = pid
				summary.Ports++
			}

			for drvIdx, bdr := range bd.Drives {
				slot := bdr.SlotIdx
				if slot <= 0 {
					slot = drvIdx + 1
				}
				dName := strings.TrimSpace(bdr.Name)
				if dName == "" {
					dName = fmt.Sprintf("disk-%d", slot)
				}
				dSrc := strings.TrimSpace(bdr.Source)
				if dSrc != "manual" {
					dSrc = "auto"
				}
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO device_drives (device_id, slot_idx, name, drive_type, model, serial, interface, size_bytes, rpm, pool, source)
					 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					devID, slot, dName, NormalizeDriveType(bdr.DriveType),
					strings.TrimSpace(bdr.Model), strings.TrimSpace(bdr.Serial), strings.TrimSpace(bdr.Interface),
					max(int64(0), bdr.SizeBytes), max(0, bdr.RPM), strings.TrimSpace(bdr.Pool), dSrc,
				); err != nil {
					return ImportSummary{}, fmt.Errorf("insert drive %s:%d: %w", bd.Name, slot, err)
				}
			}
		}

		for _, bc := range br.Cables {
			paID := portIDByKey[fmt.Sprintf("%s#%d", bc.DeviceARef, bc.PortAIdx)]
			pbID := portIDByKey[fmt.Sprintf("%s#%d", bc.DeviceBRef, bc.PortBIdx)]
			if paID == 0 || pbID == 0 {
				continue
			}
			sideA := "front"
			if strings.EqualFold(strings.TrimSpace(bc.PortASide), "rear") {
				sideA = "rear"
			}
			sideB := "front"
			if strings.EqualFold(strings.TrimSpace(bc.PortBSide), "rear") {
				sideB = "rear"
			}
			cType := strings.TrimSpace(bc.CableType)
			if cType == "" {
				cType = "cat6"
			}
			color := sanitizeHexColor(bc.Color)
			lengthM := bc.LengthM
			if lengthM <= 0 {
				lengthM = 0.5
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO cables (rack_id, port_a_id, port_a_side, port_b_id, port_b_side, cable_type, color, length_m, label, notes)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				rackID, paID, sideA, pbID, sideB, cType, color, lengthM, bc.Label, bc.Notes,
			); err != nil {
				return ImportSummary{}, fmt.Errorf("insert cable: %w", err)
			}
			summary.Cables++
		}
	}

	// 5. Networks & IP Allocations
	for _, bn := range bundle.Networks {
		siteID, err := ensureSiteID(bn.SiteSlug)
		if err != nil {
			return ImportSummary{}, err
		}
		prefix, _ := netip.ParsePrefix(strings.TrimSpace(bn.CIDR))
		cidr := prefix.Masked().String()
		vlanID := bn.VLANID
		if vlanID <= 0 {
			vlanID = 1
		}

		var netID int64
		if mode == ImportModeMerge {
			err := tx.QueryRowContext(ctx,
				`SELECT id FROM networks WHERE site_id = ? AND cidr = ? LIMIT 1`,
				siteID, cidr,
			).Scan(&netID)
			if err != nil {
				netID = 0
			}
		}
		if netID == 0 {
			res, err := tx.ExecContext(ctx,
				`INSERT INTO networks (site_id, name, cidr, vlan_id, gateway, dns, description)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				siteID, strings.TrimSpace(bn.Name), cidr, vlanID,
				strings.TrimSpace(bn.Gateway), strings.TrimSpace(bn.DNS), bn.Description,
			)
			if err != nil {
				return ImportSummary{}, fmt.Errorf("insert network %q: %w", bn.Name, err)
			}
			netID, _ = res.LastInsertId()
			summary.Networks++
		}

		for _, ba := range bn.Allocations {
			addr, _ := netip.ParseAddr(strings.TrimSpace(ba.IP))
			status := strings.TrimSpace(ba.Status)
			switch status {
			case "static", "dhcp", "reserved", "discovered":
			default:
				status = "static"
			}
			var devID sql.NullInt64
			if ba.DeviceRef != "" {
				if did, ok := devIDByRef[ba.DeviceRef]; ok {
					devID = sql.NullInt64{Int64: did, Valid: true}
				}
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO ip_allocations (network_id, ip, hostname, mac, status, device_id, notes)
				 VALUES (?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT(network_id, ip) DO UPDATE SET
					hostname = CASE WHEN excluded.hostname != '' THEN excluded.hostname ELSE ip_allocations.hostname END,
					mac = CASE WHEN excluded.mac != '' THEN excluded.mac ELSE ip_allocations.mac END,
					status = excluded.status,
					device_id = COALESCE(excluded.device_id, ip_allocations.device_id),
					notes = CASE WHEN excluded.notes != '' THEN excluded.notes ELSE ip_allocations.notes END`,
				netID, addr.String(), strings.TrimSpace(ba.Hostname), strings.ToLower(strings.TrimSpace(ba.MAC)),
				status, devID, ba.Notes,
			)
			if err != nil {
				return ImportSummary{}, fmt.Errorf("insert ip allocation %s: %w", addr, err)
			}
			summary.Allocations++
		}
	}

	// 6. Probes
	present, err := probeTargetsTx(ctx, tx)
	if err != nil {
		return ImportSummary{}, err
	}
	probes := slices.Clone(bundle.Probes)
	for i := range probes {
		probes[i].Name, probes[i].Target = strings.TrimSpace(probes[i].Name), strings.TrimSpace(probes[i].Target)
	}
	if mode == ImportModeMerge {
		probes = missingProbes(probes, present)
	}
	for _, bp := range probes {
		intervalSec := bp.IntervalSec
		if intervalSec < 5 {
			intervalSec = 30
		}
		timeoutMS := bp.TimeoutMS
		if timeoutMS < 200 {
			timeoutMS = 5000
		}
		expectedStatus := bp.ExpectedStatus
		if expectedStatus <= 0 {
			expectedStatus = 200
		}
		failThreshold := bp.FailThreshold
		if failThreshold < 1 {
			failThreshold = 2
		}
		groupName := strings.TrimSpace(bp.GroupName)
		if groupName == "" {
			groupName = "infrastructure"
		}
		var devID sql.NullInt64
		if bp.DeviceRef != "" {
			if did, ok := devIDByRef[bp.DeviceRef]; ok {
				devID = sql.NullInt64{Int64: did, Valid: true}
			}
		}
		enabled, lastErr := bp.Enabled, ""
		if bp.TargetRedacted {
			enabled = false // without its sign-in or key it would only raise false alarms
			lastErr = "A setup file has no passwords or keys. Complete the address and save it, then press Resume."
			summary.RedactedProbes++
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO probes (name, group_name, kind, target, interval_sec, timeout_ms, expected_status, insecure_tls, fail_threshold, device_id, enabled, last_error)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			bp.Name, groupName, bp.Kind, bp.Target,
			intervalSec, timeoutMS, expectedStatus, boolToInt(bp.InsecureTLS), failThreshold, devID, boolToInt(enabled), lastErr,
		); err != nil {
			return ImportSummary{}, fmt.Errorf("insert probe %q: %w", bp.Name, err)
		}
		summary.Probes++
	}

	// 7. Dashboards & Widgets (with rack_id / device_id remapping)
	for _, bd := range bundle.Dashboards {
		baseSlug := Slugify(bd.Slug)
		if strings.TrimSpace(bd.Slug) == "" {
			baseSlug = Slugify(bd.Name)
		}
		slug := uniqueDashboardSlugTx(ctx, tx, baseSlug)
		refreshSec := bd.RefreshSec
		if refreshSec < 2 {
			refreshSec = 10
		}
		cols := bd.Columns
		if cols < 4 || cols > 24 {
			cols = 12
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO dashboards (name, slug, description, is_public, access_token, refresh_sec, columns)
			 VALUES (?, ?, ?, ?, '', ?, ?)`,
			strings.TrimSpace(bd.Name), slug, bd.Description, boolToInt(bd.IsPublic), refreshSec, cols,
		)
		if err != nil {
			return ImportSummary{}, fmt.Errorf("insert dashboard %q: %w", bd.Name, err)
		}
		dashID, _ := res.LastInsertId()
		summary.Dashboards++

		for wi, bw := range bd.Widgets {
			cfgMap := make(map[string]any)
			if len(bw.Config) > 0 {
				_ = json.Unmarshal(bw.Config, &cfgMap)
			}
			delete(cfgMap, "rack_id")
			delete(cfgMap, "device_id")
			if bw.RackRef != "" {
				if rid, ok := rackIDByRef[bw.RackRef]; ok {
					cfgMap["rack_id"] = rid
				}
			}
			if bw.DeviceRef != "" {
				if did, ok := devIDByRef[bw.DeviceRef]; ok {
					cfgMap["device_id"] = did
				}
			}
			mapWidgetLinks(cfgMap, func(link string) string { return sanitizeSafeURL(link, true) })
			cfgRaw, err := json.Marshal(cfgMap)
			if err != nil {
				return ImportSummary{}, fmt.Errorf("marshal widget config: %w", err)
			}
			colStart := bw.ColStart
			if colStart < 1 {
				colStart = 1
			}
			colSpan := bw.ColSpan
			if colSpan < 2 || colSpan > 12 {
				colSpan = 4
			}
			rowStart := bw.RowStart
			if rowStart < 1 {
				rowStart = 1
			}
			rowSpan := bw.RowSpan
			if rowSpan < 1 || rowSpan > 12 {
				rowSpan = 2
			}
			sortOrder := bw.SortOrder
			if sortOrder == 0 {
				sortOrder = wi + 1
			}
			title := strings.TrimSpace(bw.Title)
			if title == "" {
				title = bw.Kind
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO dashboard_widgets (dashboard_id, title, kind, col_start, col_span, row_start, row_span, config_json, sort_order)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				dashID, title, bw.Kind, colStart, colSpan, rowStart, rowSpan, string(cfgRaw), sortOrder,
			); err != nil {
				return ImportSummary{}, fmt.Errorf("insert widget %q: %w", title, err)
			}
			summary.Widgets++
		}
	}

	// 8. Managed Hosts (always imported with allow_remote_apply = 0 and allow_auto_approve_clean_aur = 0)
	for _, mh := range bundle.ManagedHosts {
		name := strings.TrimSpace(mh.Name)
		addr := strings.TrimSpace(mh.Address)
		user := strings.TrimSpace(mh.SSHUser)
		port := mh.SSHPort
		if port == 0 {
			port = 22
		}
		if mode == ImportModeMerge {
			var existing int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM managed_hosts
				 WHERE name = ? OR (address = ? AND ssh_port = ? AND ssh_user = ?)`,
				name, addr, port, user,
			).Scan(&existing); err != nil {
				return ImportSummary{}, fmt.Errorf("check existing managed host %q: %w", name, err)
			}
			if existing > 0 {
				continue
			}
		}
		var devID sql.NullInt64
		if mh.DeviceRef != "" {
			if did, ok := devIDByRef[mh.DeviceRef]; ok {
				var inUse int
				_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM managed_hosts WHERE device_id = ?`, did).Scan(&inUse)
				if inUse == 0 {
					devID = sql.NullInt64{Int64: did, Valid: true}
				}
			}
		}
		var guestInt, guestVMID sql.NullInt64
		if iid, ok := intIDByRef[mh.GuestIntegrationRef]; ok && mh.GuestVMID > 0 {
			var inUse int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM managed_hosts WHERE guest_integration_id = ? AND guest_vmid = ?`, iid, mh.GuestVMID,
			).Scan(&inUse); err != nil {
				return ImportSummary{}, fmt.Errorf("check guest of managed host %q: %w", name, err)
			}
			if inUse == 0 {
				guestInt, guestVMID = sql.NullInt64{Int64: iid, Valid: true}, sql.NullInt64{Int64: int64(mh.GuestVMID), Valid: true}
			}
		}
		hostKey, _ := bpssh.NormalizeHostKey(mh.HostKey) // validated above
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO managed_hosts (name, address, ssh_port, ssh_user, host_key, enabled, allow_remote_apply, allow_auto_approve_clean_aur, tags, notes, device_id, guest_integration_id, guest_vmid)
			 VALUES (?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?, ?, ?)`,
			name, addr, port, user, hostKey, boolToInt(mh.Enabled), normalizeTags(mh.Tags), mh.Notes, devID, guestInt, guestVMID,
		); err != nil {
			return ImportSummary{}, fmt.Errorf("insert managed host %q: %w", name, err)
		}
		summary.ManagedHosts++
	}

	if err := tx.Commit(); err != nil {
		return ImportSummary{}, fmt.Errorf("commit config import: %w", err)
	}
	return summary, nil
}

func templateLookupKey(manufacturer, model string) string {
	return strings.ToLower(strings.TrimSpace(manufacturer)) + "\x00" + strings.ToLower(strings.TrimSpace(model))
}

func normalizeBackupFace(face string) string {
	switch strings.ToLower(strings.TrimSpace(face)) {
	case "rear":
		return "rear"
	case "full":
		return "full"
	default:
		return "front"
	}
}

func jsonInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

func uniqueDashboardSlugTx(ctx context.Context, tx *sql.Tx, base string) string {
	candidate := base
	for i := 2; i < 200; i++ {
		var count int
		_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM dashboards WHERE slug = ?`, candidate).Scan(&count)
		if count == 0 {
			return candidate
		}
		candidate = fmt.Sprintf("%s-%d", base, i)
	}
	return candidate
}

func sanitizeSafeURL(raw string, allowRelative bool) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		return ""
	}
	lower := strings.ToLower(u)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return u
	}
	if allowRelative && strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "//") {
		return u
	}
	return ""
}

// mapWidgetLinks replaces the links of a widget with what safe makes of them.
func mapWidgetLinks(cfgMap map[string]any, safe func(string) string) {
	rawLinks, ok := cfgMap["links"].([]any)
	if !ok {
		return
	}
	for _, item := range rawLinks {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if link, ok := m["url"].(string); ok {
			m["url"] = cmp.Or(safe(link), "/")
		}
	}
}

// missingProbes returns the probes of a setup file that aren't present. One whose address was
// shortened may differ from the next only in what was left out, so each present probe stands for
// one of those at most: first the ones that would be shortened to it, then one that still is short.
func missingProbes(file []BackupProbe, present []Probe) []BackupProbe {
	found, used := make([]bool, len(file)), make([]bool, len(present))
	match := func(redacted, complete bool) {
		for i, bp := range file {
			for j, p := range present {
				if found[i] || bp.TargetRedacted != redacted || redacted && used[j] || p.Name != bp.Name || p.Kind != bp.Kind {
					continue
				}
				if target, short := p.SafeTarget(); short == complete && target == bp.Target {
					found[i], used[j] = true, true
				}
			}
		}
	}
	match(false, false)
	match(true, true)
	match(true, false)
	var out []BackupProbe
	for i, bp := range file {
		if !found[i] {
			out = append(out, bp)
		}
	}
	return out
}

// probeTargetsTx returns what every probe checks: only its name, kind and target.
func probeTargetsTx(ctx context.Context, tx *sql.Tx) ([]Probe, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name, kind, target FROM probes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list probes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Probe
	for rows.Next() {
		var p Probe
		if err := rows.Scan(&p.Name, &p.Kind, &p.Target); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
