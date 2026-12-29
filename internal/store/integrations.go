package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ListIntegrations returns all configured integrations.
func (s *Store) ListIntegrations(ctx context.Context) ([]Integration, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT i.id, i.site_id, s.name, i.name, i.kind, i.base_url, i.site_ref,
		        i.api_key, i.username, i.local_username, i.local_password,
		        i.insecure_tls, i.enabled, i.poll_interval_sec,
		        i.last_sync_at, i.last_error, i.created_at, i.updated_at
		 FROM integrations i
		 JOIN sites s ON s.id = i.site_id
		 ORDER BY i.id`,
	)
	if err != nil {
		return nil, fmt.Errorf("list integrations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Integration
	for rows.Next() {
		it, err := scanIntegration(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// GetIntegration returns a single integration by ID.
func (s *Store) GetIntegration(ctx context.Context, id int64) (Integration, error) {
	row := s.read.QueryRowContext(ctx,
		`SELECT i.id, i.site_id, s.name, i.name, i.kind, i.base_url, i.site_ref,
		        i.api_key, i.username, i.local_username, i.local_password,
		        i.insecure_tls, i.enabled, i.poll_interval_sec,
		        i.last_sync_at, i.last_error, i.created_at, i.updated_at
		 FROM integrations i
		 JOIN sites s ON s.id = i.site_id
		 WHERE i.id = ?`,
		id,
	)
	it, err := scanIntegration(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Integration{}, ErrNotFound
	}
	return it, err
}

func scanIntegration(sc scanner) (Integration, error) {
	var it Integration
	var insecure, enabled int
	var lastSync sql.NullTime
	err := sc.Scan(
		&it.ID, &it.SiteID, &it.SiteName, &it.Name, &it.Kind, &it.BaseURL, &it.SiteRef,
		&it.APIKey, &it.Username, &it.LocalUsername, &it.LocalPassword,
		&insecure, &enabled, &it.PollIntervalSec,
		&lastSync, &it.LastError, &it.CreatedAt, &it.UpdatedAt,
	)
	if err != nil {
		return Integration{}, err
	}
	it.InsecureTLS = insecure != 0
	it.Enabled = enabled != 0
	if lastSync.Valid {
		t := lastSync.Time
		it.LastSyncAt = &t
	}
	return it, nil
}

// CreateIntegration adds an integration of one of the supported kinds.
func (s *Store) CreateIntegration(ctx context.Context, it Integration) (Integration, error) {
	it.Name = strings.TrimSpace(it.Name)
	if it.Name == "" {
		return Integration{}, errors.New("integration name is required")
	}
	switch it.Kind {
	case "unifi", "proxmox", "truenas", "prometheus", "snmp", "pihole", "demo":
	default:
		return Integration{}, fmt.Errorf("unsupported integration kind %q", it.Kind)
	}
	if it.PollIntervalSec < 5 {
		it.PollIntervalSec = 15
	}
	insecure := boolToInt(it.InsecureTLS)
	enabled := boolToInt(it.Enabled)

	res, err := s.write.ExecContext(ctx,
		`INSERT INTO integrations (
			site_id, name, kind, base_url, site_ref, api_key, username,
			local_username, local_password, insecure_tls, enabled, poll_interval_sec
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		it.SiteID, it.Name, it.Kind, strings.TrimRight(strings.TrimSpace(it.BaseURL), "/"),
		strings.TrimSpace(it.SiteRef), strings.TrimSpace(it.APIKey), strings.TrimSpace(it.Username),
		strings.TrimSpace(it.LocalUsername), strings.TrimSpace(it.LocalPassword),
		insecure, enabled, it.PollIntervalSec,
	)
	if err != nil {
		return Integration{}, fmt.Errorf("insert integration: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetIntegration(ctx, id)
}

// UpdateIntegration updates integration settings; blank APIKey or LocalPassword preserves
// existing stored secrets unless LocalUsername is cleared.
func (s *Store) UpdateIntegration(ctx context.Context, it Integration) error {
	existing, err := s.GetIntegration(ctx, it.ID)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(it.Name)
	if name == "" {
		return errors.New("integration name is required")
	}
	apiKey := strings.TrimSpace(it.APIKey)
	if apiKey == "" {
		apiKey = existing.APIKey
	}
	localUser := strings.TrimSpace(it.LocalUsername)
	localPass := strings.TrimSpace(it.LocalPassword)
	if existing.Kind == "snmp" {
		// SNMPv3 stores the privacy passphrase in LocalPassword without LocalUsername.
		if localPass == "" {
			localPass = existing.LocalPassword
		}
	} else if localUser == "" {
		localPass = ""
	} else if localPass == "" {
		localPass = existing.LocalPassword
	}
	if it.PollIntervalSec < 5 {
		it.PollIntervalSec = 15
	}
	siteID := it.SiteID
	if siteID <= 0 {
		siteID = existing.SiteID
	}
	_, err = s.write.ExecContext(ctx,
		`UPDATE integrations
		 SET site_id = ?, name = ?, base_url = ?, site_ref = ?, api_key = ?, username = ?,
		     local_username = ?, local_password = ?, insecure_tls = ?, enabled = ?,
		     poll_interval_sec = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		siteID, name, strings.TrimRight(strings.TrimSpace(it.BaseURL), "/"),
		strings.TrimSpace(it.SiteRef), apiKey, strings.TrimSpace(it.Username),
		localUser, localPass, boolToInt(it.InsecureTLS), boolToInt(it.Enabled),
		it.PollIntervalSec, it.ID,
	)
	if err != nil {
		return fmt.Errorf("update integration %d: %w", it.ID, err)
	}
	return s.ResolveOrphanIncidents(ctx)
}

// HasGuests reports whether integrations of this kind list virtual machines and containers that a
// machine can be linked to.
func HasGuests(kind string) bool { return kind == "proxmox" || kind == "demo" }

// DeleteIntegration deletes an integration.
func (s *Store) DeleteIntegration(ctx context.Context, id int64) error {
	_, err := s.write.ExecContext(ctx, `DELETE FROM integrations WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete integration %d: %w", id, err)
	}
	return s.ResolveOrphanIncidents(ctx)
}

// SetIntegrationSyncStatus records the outcome of a poll and when the integration last
// answered (zero if it hasn't since startup). It changes the row only for a different outcome
// or a first answer: polls run every few seconds, and their live data stays in memory.
func (s *Store) SetIntegrationSyncStatus(ctx context.Context, id int64, lastSuccess time.Time, syncErr string) error {
	last := sql.NullTime{Time: lastSuccess, Valid: !lastSuccess.IsZero()}
	_, err := s.write.ExecContext(ctx,
		`UPDATE integrations
		 SET last_sync_at = COALESCE(?, last_sync_at), last_error = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND (last_error != ? OR (last_sync_at IS NULL AND ?))`,
		last, syncErr, id, syncErr, last.Valid,
	)
	return err
}

// SetIntegrationLastSync records when an integration last answered, for one whose live data
// is about to be dropped from memory.
func (s *Store) SetIntegrationLastSync(ctx context.Context, id int64, lastSuccess time.Time) error {
	_, err := s.write.ExecContext(ctx, `UPDATE integrations SET last_sync_at = ? WHERE id = ?`, lastSuccess, id)
	return err
}

// SnapshotPayload bundles all normalized records returned by a single integration poll.
type SnapshotPayload struct {
	Devices       []LiveDevice
	Ports         []LivePort
	Drives        []LiveDrive
	Outlets       []LiveOutlet
	Radios        []LiveRadio
	WLANs         []LiveWLAN
	WANs          []LiveWAN
	Networks      []LiveNetwork
	Links         []DiscoveredLink
	Clients       []LiveClient
	Guests        []LiveGuest
	Containers    []LiveContainer
	DNSRecords    []LiveDNSRecord
	Leases        []LiveLease
	Alerts        []LiveAlert
	Pools         []LivePool
	PartialErrors []string
	Capabilities  []string
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
