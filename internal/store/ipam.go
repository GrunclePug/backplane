package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// ListNetworks returns all IPAM networks with allocation counts and usable IP totals.
func (s *Store) ListNetworks(ctx context.Context) ([]Network, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT n.id, n.site_id, s.name, n.name, n.cidr, n.vlan_id, n.gateway, n.dns, n.description, n.created_at,
		        (SELECT COUNT(*) FROM ip_allocations a WHERE a.network_id = n.id)
		 FROM networks n
		 JOIN sites s ON s.id = n.site_id
		 ORDER BY n.site_id, n.vlan_id, n.name`,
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
	err := s.read.QueryRowContext(ctx,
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
	res, err := s.write.ExecContext(ctx,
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
	_, err := s.write.ExecContext(ctx, `DELETE FROM networks WHERE id = ?`, id)
	return err
}

// ListIPAllocations returns all allocations in networkID ordered numerically by IP address.
func (s *Store) ListIPAllocations(ctx context.Context, networkID int64) ([]IPAllocation, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT a.id, a.network_id, a.ip, a.hostname, a.mac, a.status, a.device_id,
		        COALESCE(d.name, ''), a.notes, a.conflict_mac, a.conflict_hostname, a.last_seen_at, a.created_at
		 FROM ip_allocations a
		 LEFT JOIN devices d ON d.id = a.device_id
		 WHERE a.network_id = ?`,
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
			&devID, &a.DeviceName, &a.Notes, &a.ConflictMAC, &a.ConflictHostname, &lastSeen, &a.CreatedAt,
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b IPAllocation) int {
		aa, errA := netip.ParseAddr(a.IP)
		ab, errB := netip.ParseAddr(b.IP)
		if errA == nil && errB == nil {
			return aa.Compare(ab)
		}
		return strings.Compare(a.IP, b.IP)
	})
	return out, nil
}

// GetIPAllocation returns one IP allocation by ID.
func (s *Store) GetIPAllocation(ctx context.Context, id int64) (IPAllocation, error) {
	var a IPAllocation
	var devID sql.NullInt64
	var lastSeen sql.NullTime
	err := s.read.QueryRowContext(ctx,
		`SELECT a.id, a.network_id, a.ip, a.hostname, a.mac, a.status, a.device_id,
		        COALESCE(d.name, ''), a.notes, a.conflict_mac, a.conflict_hostname, a.last_seen_at, a.created_at
		 FROM ip_allocations a
		 LEFT JOIN devices d ON d.id = a.device_id
		 WHERE a.id = ?`,
		id,
	).Scan(
		&a.ID, &a.NetworkID, &a.IP, &a.Hostname, &a.MAC, &a.Status,
		&devID, &a.DeviceName, &a.Notes, &a.ConflictMAC, &a.ConflictHostname, &lastSeen, &a.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return IPAllocation{}, ErrNotFound
	}
	if err != nil {
		return IPAllocation{}, fmt.Errorf("get ip allocation %d: %w", id, err)
	}
	if devID.Valid {
		v := devID.Int64
		a.DeviceID = &v
	}
	if lastSeen.Valid {
		t := lastSeen.Time
		a.LastSeenAt = &t
	}
	return a, nil
}

// CreateIPAllocation adds an address to a network it belongs to. One that is already in the list
// stays as it is, and is an error.
func (s *Store) CreateIPAllocation(ctx context.Context, a IPAllocation) error {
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
	res, err := s.write.ExecContext(ctx,
		`INSERT INTO ip_allocations (network_id, ip, hostname, mac, status, device_id, notes, last_seen_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(network_id, ip) DO NOTHING`,
		a.NetworkID, addr.String(), strings.TrimSpace(a.Hostname), strings.ToLower(strings.TrimSpace(a.MAC)),
		a.Status, a.DeviceID, strings.TrimSpace(a.Notes), a.LastSeenAt,
	)
	if err != nil {
		return fmt.Errorf("create ip allocation: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%s is already in the list. Open it there to change it", addr)
	}
	return nil
}

// UpdateIPAllocation updates an existing IP allocation by ID, allowing fields to be explicitly cleared
// and resetting any conflict banner.
func (s *Store) UpdateIPAllocation(ctx context.Context, a IPAllocation) error {
	switch a.Status {
	case "static", "dhcp", "reserved", "discovered":
	default:
		a.Status = "static"
	}
	res, err := s.write.ExecContext(ctx,
		`UPDATE ip_allocations
		 SET hostname = ?, mac = ?, status = ?, device_id = ?, notes = ?,
		     conflict_mac = '', conflict_hostname = ''
		 WHERE id = ?`,
		strings.TrimSpace(a.Hostname), strings.ToLower(strings.TrimSpace(a.MAC)),
		a.Status, a.DeviceID, strings.TrimSpace(a.Notes), a.ID,
	)
	if err != nil {
		return fmt.Errorf("update ip allocation %d: %w", a.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearIPConflict clears the live conflict warning on an IP allocation.
func (s *Store) ClearIPConflict(ctx context.Context, id int64) error {
	res, err := s.write.ExecContext(ctx,
		`UPDATE ip_allocations SET conflict_mac = '', conflict_hostname = '' WHERE id = ?`,
		id,
	)
	if err != nil {
		return fmt.Errorf("clear ip conflict %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteIPAllocation deletes an IP allocation by ID.
func (s *Store) DeleteIPAllocation(ctx context.Context, id int64) error {
	_, err := s.write.ExecContext(ctx, `DELETE FROM ip_allocations WHERE id = ?`, id)
	return err
}

// NextFreeIP returns the lowest usable address of a network, IPv4 or IPv6, that nobody has. Besides
// the addresses in the list, the gateway and the DNS servers, it passes over those of devices in a
// rack and of everything live at the network's site, over those that DHCP gave out or DNS leads to
// there, and over those of connected machines, which have no site.
func (s *Store) NextFreeIP(ctx context.Context, networkID int64, liveDevs []LiveDevice, liveClients []LiveClient, liveGuests []LiveGuest, leases []LiveLease, records []LiveDNSRecord) (string, error) {
	netw, err := s.GetNetwork(ctx, networkID)
	if err != nil {
		return "", err
	}
	prefix, err := netip.ParsePrefix(netw.CIDR)
	if err != nil {
		return "", fmt.Errorf("invalid network CIDR %q: %w", netw.CIDR, err)
	}
	prefix = prefix.Masked()
	allocs, err := s.ListIPAllocations(ctx, networkID)
	if err != nil {
		return "", err
	}
	used := make(map[netip.Addr]struct{}, len(allocs)+2)
	use := func(siteID int64, raw string) {
		if ip, err := netip.ParseAddr(strings.TrimSpace(raw)); err == nil && siteID == netw.SiteID {
			used[ip] = struct{}{}
		}
	}
	use(netw.SiteID, netw.Gateway)
	for ip := range strings.SplitSeq(netw.DNS, ",") {
		use(netw.SiteID, ip)
	}
	for _, a := range allocs {
		use(netw.SiteID, a.IP)
	}
	for _, d := range liveDevs {
		use(d.SiteID, d.IP)
	}
	for _, c := range liveClients {
		use(c.SiteID, c.IP)
	}
	for _, g := range liveGuests {
		use(g.SiteID, g.IP)
	}
	for _, l := range leases {
		use(l.SiteID, l.IP)
	}
	for _, r := range records {
		use(r.SiteID, r.Value)
	}
	rows, err := s.read.QueryContext(ctx,
		`SELECT d.mgmt_ip FROM devices d JOIN racks r ON r.id = d.rack_id
		 WHERE d.mgmt_ip != '' AND r.site_id = ?
		 UNION SELECT address FROM managed_hosts`, netw.SiteID)
	if err != nil {
		return "", fmt.Errorf("query device addresses: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			return "", fmt.Errorf("scan device address: %w", err)
		}
		use(netw.SiteID, ip)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("query device addresses: %w", err)
	}

	var bcast netip.Addr
	hasBcast := false
	if prefix.Addr().Is4() && prefix.Bits() < 31 {
		bcast = ipv4Broadcast(prefix)
		hasBcast = true
	}

	cur := prefix.Addr()
	// Skip network address on standard subnets (IPv4 < /31 or IPv6 < /127).
	if (cur.Is4() && prefix.Bits() < 31) || (cur.Is6() && prefix.Bits() < 127) {
		cur = cur.Next()
	}

	const maxScan = 65536
	for steps := 0; steps < maxScan && cur.IsValid() && prefix.Contains(cur); steps++ {
		if hasBcast && cur == bcast {
			break
		}
		if _, taken := used[cur]; !taken {
			return cur.String(), nil
		}
		cur = cur.Next()
	}
	return "", fmt.Errorf("no free IP address found in %s", netw.CIDR)
}

// FindSubnetBroadcast finds the most-specific IPv4 IPAM subnet containing ipStr and returns its
// directed broadcast address (for Wake-on-LAN across routed subnets).
func (s *Store) FindSubnetBroadcast(ctx context.Context, ipStr string) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil || !addr.Is4() {
		return "", false
	}
	networks, err := s.ListNetworks(ctx)
	if err != nil {
		return "", false
	}
	var best netip.Prefix
	bestBits := -1
	for _, n := range networks {
		p, err := netip.ParsePrefix(n.CIDR)
		if err != nil || !p.Addr().Is4() || p.Bits() >= 31 {
			continue
		}
		if p.Contains(addr) && p.Bits() > bestBits {
			bestBits = p.Bits()
			best = p.Masked()
		}
	}
	if bestBits < 0 {
		return "", false
	}
	return ipv4Broadcast(best).String(), true
}

func ipv4Broadcast(prefix netip.Prefix) netip.Addr {
	b := prefix.Addr().As4()
	ipU32 := binary.BigEndian.Uint32(b[:])
	hostMask := uint32(0xffffffff) >> uint(prefix.Bits())
	bcastU32 := ipU32 | hostMask
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], bcastU32)
	return netip.AddrFrom4(out)
}

// ReconcileIPAM imports discovered IPs from mounted rack devices and live in-memory telemetry
// snapshots into matching IPAM subnets scoped strictly by site_id. Manual static/reserved
// allocations are never overwritten when a conflicting MAC appears; instead a conflict warning
// is recorded for operator review.
func (s *Store) ReconcileIPAM(ctx context.Context, liveDevs []LiveDevice, liveClients []LiveClient, liveGuests []LiveGuest) (int, error) {
	networks, err := s.ListNetworks(ctx)
	if err != nil {
		return 0, err
	}
	type netPrefix struct {
		id     int64
		siteID int64
		prefix netip.Prefix
	}
	bySite := make(map[int64][]netPrefix)
	for _, n := range networks {
		if p, err := netip.ParsePrefix(n.CIDR); err == nil {
			bySite[n.SiteID] = append(bySite[n.SiteID], netPrefix{id: n.ID, siteID: n.SiteID, prefix: p})
		}
	}
	if len(bySite) == 0 {
		return 0, nil
	}

	matchNetwork := func(siteID int64, rawIP string) (int64, string, bool) {
		addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
		if err != nil {
			return 0, "", false
		}
		candidates := bySite[siteID]
		var bestID int64
		bestBits := -1
		for _, np := range candidates {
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

	touched := 0
	upsertObserved := func(netID int64, ip, hostname, mac, status string, devID *int64, seenAt time.Time) error {
		if seenAt.IsZero() {
			seenAt = time.Now().UTC()
		}
		hostname = strings.TrimSpace(hostname)
		mac = strings.ToLower(strings.TrimSpace(mac))

		var existingID int64
		var existingStatus, existingHost, existingMAC, existingRackMode string
		err := s.read.QueryRowContext(ctx,
			`SELECT a.id, a.status, a.hostname, a.mac, COALESCE(r.mode, 'live')
			 FROM ip_allocations a
			 LEFT JOIN devices d ON d.id = a.device_id
			 LEFT JOIN racks r ON r.id = d.rack_id
			 WHERE a.network_id = ? AND a.ip = ?`,
			netID, ip,
		).Scan(&existingID, &existingStatus, &existingHost, &existingMAC, &existingRackMode)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = s.write.ExecContext(ctx,
				`INSERT INTO ip_allocations (network_id, ip, hostname, mac, status, device_id, last_seen_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
				netID, ip, hostname, mac, status, devID, seenAt,
			)
			return err
		}
		if err != nil {
			return err
		}

		// Manual "reserved" entries are ALWAYS protected (even when linked to planned Blueprint gear).
		// Active "static" entries in Live racks are also protected and flag MAC conflicts.
		// Paused "static" entries linked to Blueprint racks preserve their status & device link
		// while suppressing conflict alerts until the rack returns to Live mode.
		if existingStatus == "reserved" || (existingStatus == "static" && NormalizeRackMode(existingRackMode) != "blueprint") {
			if existingMAC != "" && mac != "" && !strings.EqualFold(existingMAC, mac) {
				_, err = s.write.ExecContext(ctx,
					`UPDATE ip_allocations
					 SET conflict_mac = ?, conflict_hostname = ?, last_seen_at = ?
					 WHERE id = ?`,
					mac, hostname, seenAt, existingID,
				)
				return err
			}
			_, err = s.write.ExecContext(ctx,
				`UPDATE ip_allocations
				 SET hostname = CASE WHEN hostname = '' THEN ? ELSE hostname END,
				     mac = CASE WHEN mac = '' THEN ? ELSE mac END,
				     device_id = COALESCE(device_id, ?),
				     conflict_mac = '',
				     conflict_hostname = '',
				     last_seen_at = ?
				 WHERE id = ?`,
				hostname, mac, devID, seenAt, existingID,
			)
			return err
		}

		if existingStatus == "static" && NormalizeRackMode(existingRackMode) == "blueprint" {
			_, err = s.write.ExecContext(ctx,
				`UPDATE ip_allocations
				 SET conflict_mac = '',
				     conflict_hostname = ''
				 WHERE id = ?`,
				existingID,
			)
			return err
		}

		_, err = s.write.ExecContext(ctx,
			`UPDATE ip_allocations
			 SET hostname = CASE WHEN ? != '' THEN ? ELSE hostname END,
			     mac = CASE WHEN ? != '' THEN ? ELSE mac END,
			     device_id = COALESCE(device_id, ?),
			     conflict_mac = '',
			     conflict_hostname = '',
			     last_seen_at = ?
			 WHERE id = ?`,
			hostname, hostname, mac, mac, devID, seenAt, existingID,
		)
		return err
	}

	// 1. Mounted live-rack devices with mgmt_ip (scoped by their rack's site_id; blueprint racks excluded).
	rows, err := s.read.QueryContext(ctx,
		`SELECT d.id, r.site_id, d.name, d.mgmt_ip, d.mac, d.updated_at
		 FROM devices d
		 JOIN racks r ON r.id = d.rack_id
		 WHERE d.mgmt_ip != '' AND r.mode != 'blueprint'`,
	)
	if err != nil {
		return 0, fmt.Errorf("query rack devices for ipam reconcile: %w", err)
	}
	type rackDevIP struct {
		id        int64
		siteID    int64
		name      string
		ip        string
		mac       string
		updatedAt time.Time
	}
	var rackDevs []rackDevIP
	for rows.Next() {
		var rd rackDevIP
		if err := rows.Scan(&rd.id, &rd.siteID, &rd.name, &rd.ip, &rd.mac, &rd.updatedAt); err != nil {
			_ = rows.Close()
			return 0, err
		}
		rackDevs = append(rackDevs, rd)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, rd := range rackDevs {
		if netID, ip, ok := matchNetwork(rd.siteID, rd.ip); ok {
			id := rd.id
			if err := upsertObserved(netID, ip, rd.name, rd.mac, "static", &id, rd.updatedAt); err != nil {
				return touched, err
			}
			touched++
		}
	}

	// 2. Live devices (UniFi / Proxmox / TrueNAS).
	for _, ld := range liveDevs {
		if netID, ip, ok := matchNetwork(ld.SiteID, ld.IP); ok {
			if err := upsertObserved(netID, ip, ld.Name, ld.MAC, "discovered", nil, ld.UpdatedAt); err != nil {
				return touched, err
			}
			touched++
		}
	}

	// 3. Live UniFi clients. The address of one that was seen earlier can belong to something else by now.
	for _, c := range liveClients {
		if !c.LastSeen.IsZero() {
			continue
		}
		if netID, ip, ok := matchNetwork(c.SiteID, c.IP); ok {
			name := c.Hostname
			if name == "" {
				name = c.Name
			}
			if err := upsertObserved(netID, ip, name, c.MAC, "dhcp", nil, c.UpdatedAt); err != nil {
				return touched, err
			}
			touched++
		}
	}

	// 4. Live Proxmox VMs/LXCs.
	for _, g := range liveGuests {
		if netID, ip, ok := matchNetwork(g.SiteID, g.IP); ok {
			if err := upsertObserved(netID, ip, g.Name, "", "discovered", nil, g.UpdatedAt); err != nil {
				return touched, err
			}
			touched++
		}
	}

	return touched, nil
}

// SyncLiveNetworks imports or updates VLANs/subnets discovered from network controllers
// (such as UniFi Network) into IPAM without deleting existing user networks or overwriting
// user-written descriptions.
func (s *Store) SyncLiveNetworks(ctx context.Context, liveNets []LiveNetwork) (created int, updated int, err error) {
	if len(liveNets) == 0 {
		return 0, 0, nil
	}
	existing, err := s.ListNetworks(ctx)
	if err != nil {
		return 0, 0, err
	}
	type netKey struct {
		siteID int64
		cidr   string
	}
	byKey := make(map[netKey]Network, len(existing))
	for _, n := range existing {
		p, err := netip.ParsePrefix(strings.TrimSpace(n.CIDR))
		if err != nil {
			continue
		}
		byKey[netKey{n.SiteID, p.Masked().String()}] = n
	}

	for _, ln := range liveNets {
		if ln.SiteID <= 0 || strings.TrimSpace(ln.CIDR) == "" {
			continue
		}
		p, err := netip.ParsePrefix(strings.TrimSpace(ln.CIDR))
		if err != nil {
			continue
		}
		cidr := p.Masked().String()
		name := strings.TrimSpace(ln.Name)
		if name == "" {
			name = cidr
		}
		vlanID := ln.VLANID
		if vlanID <= 0 {
			vlanID = 1
		}
		gw := strings.TrimSpace(ln.Gateway)
		if gw == "" && p.Addr().Is4() {
			gw = p.Addr().Next().String()
		}
		dns := strings.TrimSpace(ln.DNS)

		key := netKey{ln.SiteID, cidr}
		if cur, ok := byKey[key]; ok {
			// Update VLAN/gateway/DNS only when missing or changed from controller defaults; preserve Description.
			nextVLAN := cur.VLANID
			if ln.VLANID > 0 {
				nextVLAN = ln.VLANID
			}
			nextGW := cur.Gateway
			if nextGW == "" && gw != "" {
				nextGW = gw
			}
			nextDNS := cur.DNS
			if nextDNS == "" && dns != "" {
				nextDNS = dns
			}
			if nextVLAN != cur.VLANID || nextGW != cur.Gateway || nextDNS != cur.DNS {
				if _, err := s.write.ExecContext(ctx,
					`UPDATE networks SET vlan_id = ?, gateway = ?, dns = ? WHERE id = ?`,
					nextVLAN, nextGW, nextDNS, cur.ID,
				); err != nil {
					return created, updated, fmt.Errorf("update synced network %s: %w", cidr, err)
				}
				updated++
			}
			continue
		}

		desc := ""
		if ln.Purpose != "" {
			desc = "Synced from controller (" + ln.Purpose + ")"
		} else {
			desc = "Synced from controller"
		}
		n, err := s.CreateNetwork(ctx, Network{
			SiteID:      ln.SiteID,
			Name:        name,
			CIDR:        cidr,
			VLANID:      vlanID,
			Gateway:     gw,
			DNS:         dns,
			Description: desc,
		})
		if err != nil {
			return created, updated, fmt.Errorf("create synced network %s: %w", cidr, err)
		}
		byKey[key] = n
		created++
	}
	return created, updated, nil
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
