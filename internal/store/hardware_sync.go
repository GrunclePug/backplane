package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// renumberPortsByName moves saved ports to the index their name now has in live, so a new
// or missing interface can't hand a port's cables to its neighbour. Ports that live doesn't
// know make room at the end. When no name matches, this is the first sync or every
// interface was renamed, and the caller's matching by position is the better guess.
func renumberPortsByName(ctx context.Context, tx *sql.Tx, saved []DevicePort, live []LivePort) (moved bool, err error) {
	idxByName := make(map[string]int, len(live))
	liveIdx := make(map[int]bool, len(live))
	free := 0
	for _, lp := range live {
		idxByName[strings.TrimSpace(lp.Name)] = lp.PortIdx
		liveIdx[lp.PortIdx] = true
		free = max(free, lp.PortIdx)
	}
	target := make(map[int64]int, len(saved))
	for _, p := range saved {
		free = max(free, p.PortIdx)
		if idx, ok := idxByName[p.Name]; ok && p.Kind != "power" {
			target[p.ID] = idx
			delete(idxByName, p.Name)
		}
	}
	if len(target) == 0 {
		return false, nil
	}
	for i := range saved {
		p := &saved[i]
		idx, known := target[p.ID]
		if !known {
			if !liveIdx[p.PortIdx] {
				continue
			}
			free++
			idx = free
		}
		if idx == p.PortIdx {
			delete(target, p.ID)
			continue
		}
		target[p.ID] = idx
		p.PortIdx = idx
		// Indexes are unique per device, so step aside first and settle below.
		if _, err := tx.ExecContext(ctx, `UPDATE device_ports SET port_idx = ? WHERE id = ?`, -p.ID, p.ID); err != nil {
			return false, fmt.Errorf("move port %d: %w", p.ID, err)
		}
	}
	for id, idx := range target {
		if _, err := tx.ExecContext(ctx, `UPDATE device_ports SET port_idx = ? WHERE id = ?`, idx, id); err != nil {
			return false, fmt.Errorf("renumber port %d: %w", id, err)
		}
	}
	return len(target) > 0, nil
}

// SyncDeviceHardwareFromLive reconciles a mounted device's stored ports (when syncPorts && len(livePorts) > 0)
// and stored auto-discovered drives (when len(liveDrives) > 0) against live integration telemetry.
// Existing port IDs, cables, port sides (front/rear/both), power outlets, and manually added drives are preserved.
// Returns changed=false with zero SQLite writes when persisted hardware already matches live state.
func (s *Store) SyncDeviceHardwareFromLive(ctx context.Context, deviceID int64, livePorts []LivePort, liveDrives []LiveDrive, syncPorts bool) (bool, error) {
	doPorts := syncPorts && len(livePorts) > 0
	doDrives := len(liveDrives) > 0
	if !doPorts && !doDrives {
		return false, nil
	}

	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin sync hardware tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var rackMode string
	var dev Device
	if err := tx.QueryRowContext(ctx,
		`SELECT r.mode, d.category FROM devices d JOIN racks r ON r.id = d.rack_id WHERE d.id = ?`,
		deviceID,
	).Scan(&rackMode, &dev.Category); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		}
		return false, err
	}
	if NormalizeRackMode(rackMode) == "blueprint" {
		return false, nil
	}

	changed := false

	if doPorts {
		sortedLive := slices.Clone(livePorts)
		slices.SortFunc(sortedLive, func(a, b LivePort) int {
			return cmp.Compare(a.PortIdx, b.PortIdx)
		})
		// Deduplicate by PortIdx (> 0).
		liveByIdx := make(map[int]LivePort, len(sortedLive))
		var cleanLive []LivePort
		for _, lp := range sortedLive {
			if lp.PortIdx <= 0 {
				continue
			}
			if _, dup := liveByIdx[lp.PortIdx]; dup {
				continue
			}
			liveByIdx[lp.PortIdx] = lp
			cleanLive = append(cleanLive, lp)
		}

		if len(cleanLive) > 0 {
			rows, err := tx.QueryContext(ctx,
				`SELECT id, port_idx, name, kind, face, speed_mbps, poe_capable
				 FROM device_ports WHERE device_id = ? ORDER BY port_idx`,
				deviceID,
			)
			if err != nil {
				return false, fmt.Errorf("query existing ports: %w", err)
			}
			var existing []DevicePort
			for rows.Next() {
				var p DevicePort
				var poe int
				if err := rows.Scan(&p.ID, &p.PortIdx, &p.Name, &p.Kind, &p.Face, &p.SpeedMbps, &poe); err != nil {
					_ = rows.Close()
					return false, err
				}
				p.Face = normalizePortFace(p.Face)
				p.PoECapable = poe != 0
				existing = append(existing, p)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return false, err
			}
			_ = rows.Close()

			if cleanLive[0].NameIsID {
				moved, err := renumberPortsByName(ctx, tx, existing, cleanLive)
				if err != nil {
					return false, err
				}
				changed = changed || moved
			}

			// Inherit prevailing face for newly inserted ports (e.g. if server ports were moved to Rear).
			// Power supplies are at the rear whatever side the network is on.
			frontCnt, rearCnt, bothCnt := 0, 0, 0
			existingByIdx := make(map[int]DevicePort, len(existing))
			for _, p := range existing {
				existingByIdx[p.PortIdx] = p
				if p.Kind == "power" {
					continue
				}
				switch p.Face {
				case "rear":
					rearCnt++
				case "both":
					bothCnt++
				default:
					frontCnt++
				}
			}
			defaultFace := "front"
			if rearCnt > frontCnt && rearCnt >= bothCnt {
				defaultFace = "rear"
			}

			// Determine which existing ports have cables attached so we NEVER prune a cabled port.
			cabledPortIDs := make(map[int64]bool)
			cRows, err := tx.QueryContext(ctx,
				`SELECT DISTINCT p.id FROM device_ports p
				 WHERE p.device_id = ?
				   AND (EXISTS (SELECT 1 FROM cables c WHERE c.port_a_id = p.id)
				     OR EXISTS (SELECT 1 FROM cables c WHERE c.port_b_id = p.id))`,
				deviceID,
			)
			if err != nil {
				return false, fmt.Errorf("query cabled ports: %w", err)
			}
			for cRows.Next() {
				var pid int64
				if err := cRows.Scan(&pid); err == nil {
					cabledPortIDs[pid] = true
				}
			}
			_ = cRows.Close()

			// 1. Prune excess non-power template/phantom ports that are NOT present in live NICs and have NO cable.
			for _, ep := range existing {
				if ep.Kind == "power" || cabledPortIDs[ep.ID] {
					continue
				}
				if _, stillPresent := liveByIdx[ep.PortIdx]; !stillPresent {
					if _, err := tx.ExecContext(ctx, `DELETE FROM device_ports WHERE id = ?`, ep.ID); err != nil {
						return false, fmt.Errorf("prune excess port %d: %w", ep.ID, err)
					}
					delete(existingByIdx, ep.PortIdx)
					changed = true
				}
			}

			// 2. Update matched ports and insert any newly discovered ports.
			free := cleanLive[len(cleanLive)-1].PortIdx
			for idx := range existingByIdx {
				free = max(free, idx)
			}
			for _, lp := range cleanLive {
				newName := strings.TrimSpace(lp.Name)
				if newName == "" {
					newName = fmt.Sprintf("Port %d", lp.PortIdx)
				}
				newKind := ConnectorToPortKind(lp.Connector)
				liveSpeed := max(lp.MaxSpeedMbps, lp.SpeedMbps)
				livePoE := lp.PoEEnabled || lp.PoEActive

				ep, ok := existingByIdx[lp.PortIdx]
				if ok && ep.Kind == "power" {
					if dev.GivesPower() {
						continue
					}
					// The index of an outlet is its number, but a power supply can make room.
					free++
					if _, err := tx.ExecContext(ctx, `UPDATE device_ports SET port_idx = ? WHERE id = ?`, free, ep.ID); err != nil {
						return false, fmt.Errorf("move power supply %d: %w", ep.ID, err)
					}
					ok = false
				}
				if ok {
					targetSpeed := ep.SpeedMbps
					if liveSpeed > 0 {
						targetSpeed = liveSpeed
					}
					targetPoE := livePoE || ep.PoECapable
					if ep.Name != newName || ep.Kind != newKind || ep.SpeedMbps != targetSpeed || ep.PoECapable != targetPoE {
						if _, err := tx.ExecContext(ctx,
							`UPDATE device_ports SET name = ?, kind = ?, speed_mbps = ?, poe_capable = ? WHERE id = ?`,
							newName, newKind, targetSpeed, boolToInt(targetPoE), ep.ID,
						); err != nil {
							return false, fmt.Errorf("update live port %d: %w", ep.ID, err)
						}
						changed = true
					}
				} else {
					if _, err := tx.ExecContext(ctx,
						`INSERT INTO device_ports (device_id, port_idx, name, kind, face, speed_mbps, poe_capable)
						 VALUES (?, ?, ?, ?, ?, ?, ?)`,
						deviceID, lp.PortIdx, newName, newKind, defaultFace, max(0, liveSpeed), boolToInt(livePoE),
					); err != nil {
						return false, fmt.Errorf("insert live port %d: %w", lp.PortIdx, err)
					}
					changed = true
				}
			}
		}
	}

	if doDrives {
		dRows, err := tx.QueryContext(ctx,
			`SELECT id, slot_idx, name, drive_type, model, serial, interface, size_bytes, rpm, pool, source
			 FROM device_drives WHERE device_id = ? ORDER BY slot_idx, id`,
			deviceID,
		)
		if err != nil {
			return false, fmt.Errorf("query existing drives: %w", err)
		}
		var existingAuto, existingManual []DeviceDrive
		for dRows.Next() {
			var d DeviceDrive
			if err := dRows.Scan(
				&d.ID, &d.SlotIdx, &d.Name, &d.DriveType, &d.Model, &d.Serial,
				&d.Interface, &d.SizeBytes, &d.RPM, &d.Pool, &d.Source,
			); err != nil {
				_ = dRows.Close()
				return false, err
			}
			d.DriveType = NormalizeDriveType(d.DriveType)
			if d.Source == "manual" {
				existingManual = append(existingManual, d)
			} else {
				existingAuto = append(existingAuto, d)
			}
		}
		if err := dRows.Err(); err != nil {
			_ = dRows.Close()
			return false, err
		}
		_ = dRows.Close()

		desired := make([]DeviceDrive, 0, len(liveDrives))
		for i, ld := range liveDrives {
			slot := i + 1
			name := strings.TrimSpace(ld.Name)
			if name == "" {
				name = fmt.Sprintf("disk-%d", slot)
			}
			desired = append(desired, DeviceDrive{
				DeviceID:  deviceID,
				SlotIdx:   slot,
				Name:      name,
				DriveType: NormalizeDriveType(ld.DriveType),
				Model:     strings.TrimSpace(ld.Model),
				Serial:    strings.TrimSpace(ld.Serial),
				Interface: strings.TrimSpace(ld.Interface),
				SizeBytes: max(int64(0), ld.SizeBytes),
				RPM:       max(0, ld.RPM),
				Pool:      strings.TrimSpace(ld.Pool),
				Source:    "auto",
			})
		}

		sameAuto := len(existingAuto) == len(desired)
		if sameAuto {
			for i := range desired {
				a, b := existingAuto[i], desired[i]
				if a.SlotIdx != b.SlotIdx || a.Name != b.Name || a.DriveType != b.DriveType ||
					a.Model != b.Model || a.Serial != b.Serial || a.Interface != b.Interface ||
					a.SizeBytes != b.SizeBytes || a.RPM != b.RPM || a.Pool != b.Pool {
					sameAuto = false
					break
				}
			}
		}

		if !sameAuto {
			// Delete old auto drives; temporarily shift manual drives to negative slots to avoid UNIQUE(device_id, slot_idx) collisions.
			if _, err := tx.ExecContext(ctx, `DELETE FROM device_drives WHERE device_id = ? AND source != 'manual'`, deviceID); err != nil {
				return false, fmt.Errorf("clear old auto drives: %w", err)
			}
			for i, m := range existingManual {
				if _, err := tx.ExecContext(ctx, `UPDATE device_drives SET slot_idx = ? WHERE id = ?`, -(i + 1), m.ID); err != nil {
					return false, fmt.Errorf("park manual drive %d: %w", m.ID, err)
				}
			}
			for _, d := range desired {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO device_drives (device_id, slot_idx, name, drive_type, model, serial, interface, size_bytes, rpm, pool, source)
					 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'auto')`,
					deviceID, d.SlotIdx, d.Name, d.DriveType, d.Model, d.Serial, d.Interface, d.SizeBytes, d.RPM, d.Pool,
				); err != nil {
					return false, fmt.Errorf("insert auto drive %s: %w", d.Name, err)
				}
			}
			for i, m := range existingManual {
				if _, err := tx.ExecContext(ctx, `UPDATE device_drives SET slot_idx = ? WHERE id = ?`, len(desired)+i+1, m.ID); err != nil {
					return false, fmt.Errorf("restore manual drive %d: %w", m.ID, err)
				}
			}
			changed = true
		}
	}

	if !changed {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
