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
	rows, err := s.db.QueryContext(ctx,
		`SELECT i.id, i.site_id, s.name, i.name, i.kind, i.base_url, i.site_ref,
		        i.api_key, i.username, i.insecure_tls, i.enabled, i.poll_interval_sec,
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
	row := s.db.QueryRowContext(ctx,
		`SELECT i.id, i.site_id, s.name, i.name, i.kind, i.base_url, i.site_ref,
		        i.api_key, i.username, i.insecure_tls, i.enabled, i.poll_interval_sec,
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
		&it.APIKey, &it.Username, &insecure, &enabled, &it.PollIntervalSec,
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

// CreateIntegration adds a new UniFi, Proxmox, TrueNAS, or Demo integration.
func (s *Store) CreateIntegration(ctx context.Context, it Integration) (Integration, error) {
	it.Name = strings.TrimSpace(it.Name)
	if it.Name == "" {
		return Integration{}, errors.New("integration name is required")
	}
	switch it.Kind {
	case "unifi", "proxmox", "truenas", "demo":
	default:
		return Integration{}, fmt.Errorf("unsupported integration kind %q", it.Kind)
	}
	if it.PollIntervalSec < 5 {
		it.PollIntervalSec = 15
	}
	insecure := boolToInt(it.InsecureTLS)
	enabled := boolToInt(it.Enabled)

	res, err := s.db.ExecContext(ctx,
		`INSERT INTO integrations (site_id, name, kind, base_url, site_ref, api_key, username, insecure_tls, enabled, poll_interval_sec)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		it.SiteID, it.Name, it.Kind, strings.TrimRight(strings.TrimSpace(it.BaseURL), "/"),
		strings.TrimSpace(it.SiteRef), strings.TrimSpace(it.APIKey), strings.TrimSpace(it.Username),
		insecure, enabled, it.PollIntervalSec,
	)
	if err != nil {
		return Integration{}, fmt.Errorf("insert integration: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetIntegration(ctx, id)
}

// UpdateIntegration updates integration settings; a blank APIKey preserves the existing stored secret.
func (s *Store) UpdateIntegration(ctx context.Context, it Integration) error {
	existing, err := s.GetIntegration(ctx, it.ID)
	if err != nil {
		return err
	}
	apiKey := strings.TrimSpace(it.APIKey)
	if apiKey == "" {
		apiKey = existing.APIKey
	}
	if it.PollIntervalSec < 5 {
		it.PollIntervalSec = 15
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE integrations
		 SET name = ?, base_url = ?, site_ref = ?, api_key = ?, username = ?,
		     insecure_tls = ?, enabled = ?, poll_interval_sec = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?`,
		strings.TrimSpace(it.Name), strings.TrimRight(strings.TrimSpace(it.BaseURL), "/"),
		strings.TrimSpace(it.SiteRef), apiKey, strings.TrimSpace(it.Username),
		boolToInt(it.InsecureTLS), boolToInt(it.Enabled), it.PollIntervalSec, it.ID,
	)
	if err != nil {
		return fmt.Errorf("update integration %d: %w", it.ID, err)
	}
	return nil
}

// DeleteIntegration deletes an integration and its cached live snapshots.
func (s *Store) DeleteIntegration(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM integrations WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete integration %d: %w", id, err)
	}
	return nil
}

// SetIntegrationSyncStatus records the timestamp and optional error of the most recent sync.
func (s *Store) SetIntegrationSyncStatus(ctx context.Context, id int64, syncErr string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE integrations SET last_sync_at = ?, last_error = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		time.Now().UTC(), syncErr, id,
	)
	return err
}

// SnapshotPayload bundles all normalized records returned by a single integration poll.
type SnapshotPayload struct {
	Devices []LiveDevice
	Ports   []LivePort
	Clients []LiveClient
	Guests  []LiveGuest
	Pools   []LivePool
}

// ReplaceIntegrationSnapshot atomically replaces cached live telemetry for an integration.
func (s *Store) ReplaceIntegrationSnapshot(ctx context.Context, integrationID int64, snap SnapshotPayload) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()

	for _, table := range []string{"live_ports", "live_devices", "live_clients", "live_guests", "live_pools"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE integration_id = ?", integrationID); err != nil {
			return fmt.Errorf("clear %s: %w", table, err)
		}
	}

	for _, d := range snap.Devices {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO live_devices (
				integration_id, external_id, name, model, kind, mac, ip, state, firmware,
				uptime_sec, cpu_pct, mem_pct, temp_c, poe_total_w, uplink_tx_bps, uplink_rx_bps, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			integrationID, d.ExternalID, d.Name, d.Model, d.Kind, strings.ToLower(d.MAC), d.IP,
			d.State, d.Firmware, d.UptimeSec, d.CPUPct, d.MemPct, d.TempC, d.PoETotalW,
			d.UplinkTxBps, d.UplinkRxBps, now,
		); err != nil {
			return fmt.Errorf("insert live_device %s: %w", d.ExternalID, err)
		}
	}

	for _, p := range snap.Ports {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO live_ports (
				integration_id, device_external_id, port_idx, name, connector, state,
				speed_mbps, max_speed_mbps, poe_enabled, poe_active, poe_power_w, poe_standard,
				tx_bps, rx_bps, vlan, connected_client_name, connected_client_ip, connected_client_mac, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			integrationID, p.DeviceExternalID, p.PortIdx, p.Name, p.Connector, p.State,
			p.SpeedMbps, p.MaxSpeedMbps, boolToInt(p.PoEEnabled), boolToInt(p.PoEActive),
			p.PoEPowerW, p.PoEStandard, p.TxBps, p.RxBps, p.VLAN,
			p.ConnectedClientName, p.ConnectedClientIP, strings.ToLower(p.ConnectedClientMAC), now,
		); err != nil {
			return fmt.Errorf("insert live_port %s/%d: %w", p.DeviceExternalID, p.PortIdx, err)
		}
	}

	for _, c := range snap.Clients {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO live_clients (
				integration_id, client_id, name, hostname, mac, ip, connection_type,
				uplink_device_id, uplink_port_idx, vlan, tx_bps, rx_bps, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			integrationID, c.ClientID, c.Name, c.Hostname, strings.ToLower(c.MAC), c.IP,
			c.ConnectionType, c.UplinkDeviceID, c.UplinkPortIdx, c.VLAN, c.TxBps, c.RxBps, now,
		); err != nil {
			return fmt.Errorf("insert live_client %s: %w", c.ClientID, err)
		}
	}

	for _, g := range snap.Guests {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO live_guests (
				integration_id, node_name, guest_type, vmid, name, status,
				cpu_pct, mem_used_bytes, mem_max_bytes, uptime_sec, ip, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			integrationID, g.NodeName, g.GuestType, g.VMID, g.Name, g.Status,
			g.CPUPct, g.MemUsedBytes, g.MemMaxBytes, g.UptimeSec, g.IP, now,
		); err != nil {
			return fmt.Errorf("insert live_guest %s/%d: %w", g.NodeName, g.VMID, err)
		}
	}

	for _, pl := range snap.Pools {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO live_pools (
				integration_id, pool_name, status, healthy, used_bytes, total_bytes, alerts_count, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			integrationID, pl.PoolName, pl.Status, boolToInt(pl.Healthy), pl.UsedBytes, pl.TotalBytes, pl.AlertsCount, now,
		); err != nil {
			return fmt.Errorf("insert live_pool %s: %w", pl.PoolName, err)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE integrations SET last_sync_at = ?, last_error = '', updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		now, integrationID,
	); err != nil {
		return fmt.Errorf("mark sync time: %w", err)
	}

	return tx.Commit()
}

// ListLiveDevices returns discovered external devices, optionally filtered by integrationID (>0).
func (s *Store) ListLiveDevices(ctx context.Context, integrationID int64) ([]LiveDevice, error) {
	query := `SELECT integration_id, external_id, name, model, kind, mac, ip, state, firmware,
	                 uptime_sec, cpu_pct, mem_pct, temp_c, poe_total_w, uplink_tx_bps, uplink_rx_bps, updated_at
	          FROM live_devices`
	var args []any
	if integrationID > 0 {
		query += ` WHERE integration_id = ?`
		args = append(args, integrationID)
	}
	query += ` ORDER BY integration_id, name`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list live devices: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []LiveDevice
	for rows.Next() {
		var d LiveDevice
		if err := rows.Scan(
			&d.IntegrationID, &d.ExternalID, &d.Name, &d.Model, &d.Kind, &d.MAC, &d.IP,
			&d.State, &d.Firmware, &d.UptimeSec, &d.CPUPct, &d.MemPct, &d.TempC,
			&d.PoETotalW, &d.UplinkTxBps, &d.UplinkRxBps, &d.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan live device: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListLivePortsForDevice returns live port snapshots keyed by port_idx.
func (s *Store) ListLivePortsForDevice(ctx context.Context, integrationID int64, externalID string) (map[int]LivePort, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT integration_id, device_external_id, port_idx, name, connector, state,
		        speed_mbps, max_speed_mbps, poe_enabled, poe_active, poe_power_w, poe_standard,
		        tx_bps, rx_bps, vlan, connected_client_name, connected_client_ip, connected_client_mac, updated_at
		 FROM live_ports WHERE integration_id = ? AND device_external_id = ? ORDER BY port_idx`,
		integrationID, externalID,
	)
	if err != nil {
		return nil, fmt.Errorf("list live ports: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int]LivePort)
	for rows.Next() {
		var p LivePort
		var poeEn, poeAct int
		if err := rows.Scan(
			&p.IntegrationID, &p.DeviceExternalID, &p.PortIdx, &p.Name, &p.Connector, &p.State,
			&p.SpeedMbps, &p.MaxSpeedMbps, &poeEn, &poeAct, &p.PoEPowerW, &p.PoEStandard,
			&p.TxBps, &p.RxBps, &p.VLAN, &p.ConnectedClientName, &p.ConnectedClientIP, &p.ConnectedClientMAC, &p.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan live port: %w", err)
		}
		p.PoEEnabled = poeEn != 0
		p.PoEActive = poeAct != 0
		out[p.PortIdx] = p
	}
	return out, rows.Err()
}

// ListLiveClients returns all live discovered network clients.
func (s *Store) ListLiveClients(ctx context.Context) ([]LiveClient, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT integration_id, client_id, name, hostname, mac, ip, connection_type,
		        uplink_device_id, uplink_port_idx, vlan, tx_bps, rx_bps, updated_at
		 FROM live_clients ORDER BY ip, name`,
	)
	if err != nil {
		return nil, fmt.Errorf("list live clients: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []LiveClient
	for rows.Next() {
		var c LiveClient
		if err := rows.Scan(
			&c.IntegrationID, &c.ClientID, &c.Name, &c.Hostname, &c.MAC, &c.IP,
			&c.ConnectionType, &c.UplinkDeviceID, &c.UplinkPortIdx, &c.VLAN, &c.TxBps, &c.RxBps, &c.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan live client: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListLiveGuests returns VMs/LXCs, optionally filtered by integrationID and nodeName.
func (s *Store) ListLiveGuests(ctx context.Context, integrationID int64, nodeName string) ([]LiveGuest, error) {
	query := `SELECT integration_id, node_name, guest_type, vmid, name, status,
	                 cpu_pct, mem_used_bytes, mem_max_bytes, uptime_sec, ip, updated_at
	          FROM live_guests WHERE 1=1`
	var args []any
	if integrationID > 0 {
		query += ` AND integration_id = ?`
		args = append(args, integrationID)
	}
	if nodeName != "" {
		query += ` AND node_name = ?`
		args = append(args, nodeName)
	}
	query += ` ORDER BY vmid`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list live guests: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []LiveGuest
	for rows.Next() {
		var g LiveGuest
		if err := rows.Scan(
			&g.IntegrationID, &g.NodeName, &g.GuestType, &g.VMID, &g.Name, &g.Status,
			&g.CPUPct, &g.MemUsedBytes, &g.MemMaxBytes, &g.UptimeSec, &g.IP, &g.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan live guest: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ListLivePools returns ZFS storage pools, optionally filtered by integrationID.
func (s *Store) ListLivePools(ctx context.Context, integrationID int64) ([]LivePool, error) {
	query := `SELECT integration_id, pool_name, status, healthy, used_bytes, total_bytes, alerts_count, updated_at
	          FROM live_pools`
	var args []any
	if integrationID > 0 {
		query += ` WHERE integration_id = ?`
		args = append(args, integrationID)
	}
	query += ` ORDER BY pool_name`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list live pools: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []LivePool
	for rows.Next() {
		var p LivePool
		var healthy int
		if err := rows.Scan(
			&p.IntegrationID, &p.PoolName, &p.Status, &healthy, &p.UsedBytes, &p.TotalBytes, &p.AlertsCount, &p.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan live pool: %w", err)
		}
		p.Healthy = healthy != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

// RackLiveState bundles all live telemetry mapped to rack device IDs.
type RackLiveState struct {
	Devices map[int64]LiveDevice
	Ports   map[int64]map[int]LivePort
	Guests  map[int64][]LiveGuest
	Pools   map[int64][]LivePool
}

// LoadRackLiveState resolves live integration snapshots for every bound device in devices.
func (s *Store) LoadRackLiveState(ctx context.Context, devices []Device) (RackLiveState, error) {
	state := RackLiveState{
		Devices: make(map[int64]LiveDevice),
		Ports:   make(map[int64]map[int]LivePort),
		Guests:  make(map[int64][]LiveGuest),
		Pools:   make(map[int64][]LivePool),
	}
	liveDevs, err := s.ListLiveDevices(ctx, 0)
	if err != nil {
		return state, err
	}
	type devKey struct {
		intID int64
		extID string
	}
	index := make(map[devKey]LiveDevice, len(liveDevs))
	for _, ld := range liveDevs {
		index[devKey{ld.IntegrationID, ld.ExternalID}] = ld
	}

	for _, d := range devices {
		if d.IntegrationID == nil || d.ExternalID == "" {
			continue
		}
		if ld, ok := index[devKey{*d.IntegrationID, d.ExternalID}]; ok {
			state.Devices[d.ID] = ld
			ports, err := s.ListLivePortsForDevice(ctx, *d.IntegrationID, d.ExternalID)
			if err == nil && len(ports) > 0 {
				state.Ports[d.ID] = ports
			}
			if ld.Kind == "proxmox_node" {
				if guests, err := s.ListLiveGuests(ctx, *d.IntegrationID, ld.Name); err == nil {
					state.Guests[d.ID] = guests
				}
			}
			if ld.Kind == "truenas_host" {
				if pools, err := s.ListLivePools(ctx, *d.IntegrationID); err == nil {
					state.Pools[d.ID] = pools
				}
			}
		}
	}
	return state, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
