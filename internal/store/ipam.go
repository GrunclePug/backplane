package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

// ListNetworks returns all IPAM networks with allocation counts and usable IP totals.
func (s *Store) ListNetworks(ctx context.Context) ([]Network, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT n.id, n.site_id, s.name, n.name, n.cidr, n.vlan_id, n.gateway, n.dns, n.description, n.created_at,
		        (SELECT COUNT(*) FROM ip_allocations a WHERE a.network_id = n.id)
		 FROM networks n
		 JOIN sites s ON s.id = n.site_id
		 ORDER BY n.vlan_id, n.name`,
	)
	if err != nil {
		return nil, fmt.Errorf("list networks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Network
	for rows.Next() {
		var n Network
		if err := rows.Scan(
			&n.ID, &n.SiteID, &n.SiteName, &n.Name, &n.CIDR, &n.VLANID,
			&n.Gateway, &n.DNS, &n.Description, &n.CreatedAt, &n.AllocatedCount,
		); err != nil {
			return nil, fmt.Errorf("scan network: %w", err)
		}
		n.UsableCount = cidrUsableCount(n.CIDR)
		out = append(out, n)
	}
	return out, rows.Err()
}

// GetNetwork returns a single IPAM network by ID.
func (s *Store) GetNetwork(ctx context.Context, id int64) (Network, error) {
	var n Network
	err := s.db.QueryRowContext(ctx,
		`SELECT n.id, n.site_id, s.name, n.name, n.cidr, n.vlan_id, n.gateway, n.dns, n.description, n.created_at,
		        (SELECT COUNT(*) FROM ip_allocations a WHERE a.network_id = n.id)
		 FROM networks n
		 JOIN sites s ON s.id = n.site_id
		 WHERE n.id = ?`,
		id,
	).Scan(
		&n.ID, &n.SiteID, &n.SiteName, &n.Name, &n.CIDR, &n.VLANID,
		&n.Gateway, &n.DNS, &n.Description, &n.CreatedAt, &n.AllocatedCount,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Network{}, ErrNotFound
	}
	if err != nil {
		return Network{}, fmt.Errorf("get network %d: %w", id, err)
	}
	n.UsableCount = cidrUsableCount(n.CIDR)
	return n, nil
}

// CreateNetwork validates CIDR and inserts a new IPAM subnet/VLAN.
func (s *Store) CreateNetwork(ctx context.Context, n Network) (Network, error) {
	n.Name = strings.TrimSpace(n.Name)
	n.CIDR = strings.TrimSpace(n.CIDR)
	if n.Name == "" {
		return Network{}, errors.New("network name is required")
	}
	prefix, err := netip.ParsePrefix(n.CIDR)
	if err != nil {
		return Network{}, fmt.Errorf("invalid CIDR %q: %w", n.CIDR, err)
	}
	n.CIDR = prefix.Masked().String()
	if n.VLANID < 0 || n.VLANID > 4094 {
		return Network{}, errors.New("VLAN ID must be between 0 and 4094")
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO networks (site_id, name, cidr, vlan_id, gateway, dns, description) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		n.SiteID, n.Name, n.CIDR, n.VLANID, strings.TrimSpace(n.Gateway), strings.TrimSpace(n.DNS), n.Description,
	)
	if err != nil {
		return Network{}, fmt.Errorf("insert network: %w", err)
	}
	id, _ := res.LastInsertId()
	return s.GetNetwork(ctx, id)
}

// DeleteNetwork deletes an IPAM subnet and its IP allocations.
func (s *Store) DeleteNetwork(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM networks WHERE id = ?`, id)
	return err
}

// ListIPAllocations returns all allocations in networkID ordered by IP.
func (s *Store) ListIPAllocations(ctx context.Context, networkID int64) ([]IPAllocation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT a.id, a.network_id, a.ip, a.hostname, a.mac, a.status, a.device_id,
		        COALESCE(d.name, ''), a.notes, a.last_seen_at, a.created_at
		 FROM ip_allocations a
		 LEFT JOIN devices d ON d.id = a.device_id
		 WHERE a.network_id = ?
		 ORDER BY LENGTH(a.ip), a.ip`,
		networkID,
	)
	if err != nil {
		return nil, fmt.Errorf("list ip allocations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []IPAllocation
	for rows.Next() {
		var a IPAllocation
		var devID sql.NullInt64
		var lastSeen sql.NullTime
		if err := rows.Scan(
			&a.ID, &a.NetworkID, &a.IP, &a.Hostname, &a.MAC, &a.Status,
			&devID, &a.DeviceName, &a.Notes, &lastSeen, &a.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan allocation: %w", err)
		}
		if devID.Valid {
			v := devID.Int64
			a.DeviceID = &v
		}
		if lastSeen.Valid {
			t := lastSeen.Time
			a.LastSeenAt = &t
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// UpsertIPAllocation creates or updates an IP entry inside a network after validating IP containment.
func (s *Store) UpsertIPAllocation(ctx context.Context, a IPAllocation) error {
	netw, err := s.GetNetwork(ctx, a.NetworkID)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(a.IP))
	if err != nil {
		return fmt.Errorf("invalid IP %q: %w", a.IP, err)
	}
	prefix, err := netip.ParsePrefix(netw.CIDR)
	if err != nil || !prefix.Contains(addr) {
		return fmt.Errorf("IP %s is outside subnet %s", addr, netw.CIDR)
	}
	switch a.Status {
	case "static", "dhcp", "reserved", "discovered":
	default:
		a.Status = "static"
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO ip_allocations (network_id, ip, hostname, mac, status, device_id, notes, last_seen_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(network_id, ip) DO UPDATE SET
			hostname = CASE WHEN excluded.hostname != '' THEN excluded.hostname ELSE ip_allocations.hostname END,
			mac = CASE WHEN excluded.mac != '' THEN excluded.mac ELSE ip_allocations.mac END,
			status = excluded.status,
			device_id = COALESCE(excluded.device_id, ip_allocations.device_id),
			notes = CASE WHEN excluded.notes != '' THEN excluded.notes ELSE ip_allocations.notes END,
			last_seen_at = COALESCE(excluded.last_seen_at, ip_allocations.last_seen_at)`,
		a.NetworkID, addr.String(), strings.TrimSpace(a.Hostname), strings.ToLower(strings.TrimSpace(a.MAC)),
		a.Status, a.DeviceID, a.Notes, a.LastSeenAt,
	)
	if err != nil {
		return fmt.Errorf("upsert ip allocation: %w", err)
	}
	return nil
}

// DeleteIPAllocation deletes an IP allocation by ID.
func (s *Store) DeleteIPAllocation(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM ip_allocations WHERE id = ?`, id)
	return err
}

// ReconcileIPAM imports discovered IPs from live UniFi devices, clients, Proxmox guests,
// and mounted rack devices into matching IPAM subnets. Returns count of records touched.
func (s *Store) ReconcileIPAM(ctx context.Context) (int, error) {
	networks, err := s.ListNetworks(ctx)
	if err != nil {
		return 0, err
	}
	type netPrefix struct {
		id     int64
		prefix netip.Prefix
	}
	var prefixes []netPrefix
	for _, n := range networks {
		if p, err := netip.ParsePrefix(n.CIDR); err == nil {
			prefixes = append(prefixes, netPrefix{id: n.ID, prefix: p})
		}
	}
	if len(prefixes) == 0 {
		return 0, nil
	}

	matchNetwork := func(rawIP string) (int64, string, bool) {
		addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
		if err != nil {
			return 0, "", false
		}
		var bestID int64
		bestBits := -1
		for _, np := range prefixes {
			if np.prefix.Contains(addr) && np.prefix.Bits() > bestBits {
				bestBits = np.prefix.Bits()
				bestID = np.id
			}
		}
		if bestID == 0 {
			return 0, "", false
		}
		return bestID, addr.String(), true
	}

	now := time.Now().UTC()
	touched := 0

	upsertDiscovered := func(netID int64, ip, hostname, mac, status string, devID *int64) error {
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO ip_allocations (network_id, ip, hostname, mac, status, device_id, last_seen_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(network_id, ip) DO UPDATE SET
				hostname = CASE WHEN ip_allocations.hostname = '' THEN excluded.hostname ELSE ip_allocations.hostname END,
				mac = CASE WHEN excluded.mac != '' THEN excluded.mac ELSE ip_allocations.mac END,
				device_id = COALESCE(ip_allocations.device_id, excluded.device_id),
				last_seen_at = excluded.last_seen_at`,
			netID, ip, hostname, strings.ToLower(mac), status, devID, now,
		)
		return err
	}

	// 1. Mounted rack devices with mgmt_ip.
	if devs, err := s.ListAllDevices(ctx); err == nil {
		for _, d := range devs {
			if netID, ip, ok := matchNetwork(d.MgmtIP); ok {
				id := d.ID
				if err := upsertDiscovered(netID, ip, d.Name, d.MAC, "static", &id); err == nil {
					touched++
				}
			}
		}
	}

	// 2. Live devices (UniFi / Proxmox / TrueNAS).
	if liveDevs, err := s.ListLiveDevices(ctx, 0); err == nil {
		for _, ld := range liveDevs {
			if netID, ip, ok := matchNetwork(ld.IP); ok {
				if err := upsertDiscovered(netID, ip, ld.Name, ld.MAC, "discovered", nil); err == nil {
					touched++
				}
			}
		}
	}

	// 3. Live UniFi clients.
	if clients, err := s.ListLiveClients(ctx); err == nil {
		for _, c := range clients {
			if netID, ip, ok := matchNetwork(c.IP); ok {
				name := c.Hostname
				if name == "" {
					name = c.Name
				}
				if err := upsertDiscovered(netID, ip, name, c.MAC, "dhcp", nil); err == nil {
					touched++
				}
			}
		}
	}

	// 4. Live Proxmox VMs/LXCs.
	if guests, err := s.ListLiveGuests(ctx, 0, ""); err == nil {
		for _, g := range guests {
			if netID, ip, ok := matchNetwork(g.IP); ok {
				if err := upsertDiscovered(netID, ip, g.Name, "", "discovered", nil); err == nil {
					touched++
				}
			}
		}
	}

	return touched, nil
}

func cidrUsableCount(cidr string) int {
	p, err := netip.ParsePrefix(cidr)
	if err != nil || !p.Addr().Is4() {
		return 0
	}
	hostBits := 32 - p.Bits()
	if hostBits <= 0 {
		return 1
	}
	if hostBits == 1 {
		return 2
	}
	if hostBits > 24 {
		return 1 << 24
	}
	return (1 << hostBits) - 2
}
