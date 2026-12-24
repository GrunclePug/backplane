package integrations

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// Standard SNMP MIB OIDs polled by SNMPProvider.
const (
	oidSysDescr    = "1.3.6.1.2.1.1.1.0"
	oidSysObjectID = "1.3.6.1.2.1.1.2.0"
	oidSysUpTime   = "1.3.6.1.2.1.1.3.0"
	oidSysName     = "1.3.6.1.2.1.1.5.0"

	// ENTITY-MIB
	oidEntPhysSoftwareRev = "1.3.6.1.2.1.47.1.1.1.1.10"
	oidEntPhysModelName   = "1.3.6.1.2.1.47.1.1.1.1.13"

	// UCD-SNMP-MIB (Linux / FreeBSD / OPNsense)
	oidUCDMemTotalReal = "1.3.6.1.4.1.2021.4.5.0"
	oidUCDMemAvailReal = "1.3.6.1.4.1.2021.4.6.0"
	oidUCDMemBuffer    = "1.3.6.1.4.1.2021.4.14.0"
	oidUCDMemCached    = "1.3.6.1.4.1.2021.4.15.0"
	oidUCDSSCPUIdle    = "1.3.6.1.4.1.2021.11.11.0"

	// LM-SENSORS-MIB (millidegrees C) & MikroTik health
	oidLMTempValue     = "1.3.6.1.4.1.2021.13.16.2.1.3"
	oidMikroTikTemp    = "1.3.6.1.4.1.14988.1.1.3.10.0"
	oidMikroTikCPUTemp = "1.3.6.1.4.1.14988.1.1.3.11.0"

	// HOST-RESOURCES-MIB
	oidHRStorageType       = "1.3.6.1.2.1.25.2.3.1.2"
	oidHRStorageDescr      = "1.3.6.1.2.1.25.2.3.1.3"
	oidHRStorageAllocUnits = "1.3.6.1.2.1.25.2.3.1.4"
	oidHRStorageSize       = "1.3.6.1.2.1.25.2.3.1.5"
	oidHRStorageUsed       = "1.3.6.1.2.1.25.2.3.1.6"
	oidHRStorageRAMType    = "1.3.6.1.2.1.25.2.1.2"
	oidHRStorageFixedDisk  = "1.3.6.1.2.1.25.2.1.4"
	oidHRProcessorLoad     = "1.3.6.1.2.1.25.3.3.1.2"

	// IF-MIB & ifXTable
	oidIFDescr       = "1.3.6.1.2.1.2.2.1.2"
	oidIFType        = "1.3.6.1.2.1.2.2.1.3"
	oidIFSpeed       = "1.3.6.1.2.1.2.2.1.5"
	oidIFPhysAddress = "1.3.6.1.2.1.2.2.1.6"
	oidIFAdminStatus = "1.3.6.1.2.1.2.2.1.7"
	oidIFOperStatus  = "1.3.6.1.2.1.2.2.1.8"
	oidIFInOctets    = "1.3.6.1.2.1.2.2.1.10"
	oidIFOutOctets   = "1.3.6.1.2.1.2.2.1.16"
	oidIFName        = "1.3.6.1.2.1.31.1.1.1.1"
	oidIFHCInOctets  = "1.3.6.1.2.1.31.1.1.1.6"
	oidIFHCOutOctets = "1.3.6.1.2.1.31.1.1.1.10"
	oidIFHighSpeed   = "1.3.6.1.2.1.31.1.1.1.15"
	oidIFAlias       = "1.3.6.1.2.1.31.1.1.1.18"

	// POWER-ETHERNET-MIB (RFC 3621)
	oidPethPsePortAdminEnable  = "1.3.6.1.2.1.105.1.1.1.3"
	oidPethPsePortDetectStatus = "1.3.6.1.2.1.105.1.1.1.6"
	oidPethMainPseConsumption  = "1.3.6.1.2.1.105.1.3.1.1.4"

	// LLDP-MIB (IEEE 802.1AB)
	oidLLDPRemChassisID = "1.0.8802.1.1.2.1.4.1.1.5"
	oidLLDPRemPortID    = "1.0.8802.1.1.2.1.4.1.1.7"
	oidLLDPRemPortDesc  = "1.0.8802.1.1.2.1.4.1.1.8"
	oidLLDPRemSysName   = "1.0.8802.1.1.2.1.4.1.1.9"
	oidLLDPLocPortID    = "1.0.8802.1.1.2.1.3.7.1.3"
	oidLLDPLocPortDesc  = "1.0.8802.1.1.2.1.3.7.1.4"

	// UPS-MIB (RFC 1628)
	oidUPSIdentModel  = "1.3.6.1.2.1.33.1.1.2.0"
	oidUPSOutputPower = "1.3.6.1.2.1.33.1.4.4.1.4.1"
)

// SNMPProvider polls any SNMPv2c or SNMPv3 network switch, router, firewall, UPS/PDU,
// or Linux/BSD host using pure Go stdlib UDP + ASN.1 BER + USM crypto.
type SNMPProvider struct {
	mu      sync.Mutex
	prevNet map[int64]snmpNetSample
}

type snmpNetSample struct {
	at time.Time
	rx map[int]uint64
	tx map[int]uint64
}

func newSNMPProvider() *SNMPProvider {
	return &SNMPProvider{
		prevNet: make(map[int64]snmpNetSample),
	}
}

// SNMPProfile describes the decoded version and SNMPv3 security protocols stored in Integration.SiteRef.
type SNMPProfile struct {
	Version   string // "v2c" or "v3"
	AuthProto string // "none", "md5", "sha1", "sha224", "sha256", "sha384", "sha512"
	PrivProto string // "none", "des", "aes128", "aes192", "aes256"
}

// ParseSNMPProfile parses SiteRef (e.g. "v2c", "v3:SHA256:AES128") with sensible defaults.
func ParseSNMPProfile(siteRef, username, authPass, privPass string) SNMPProfile {
	raw := strings.TrimSpace(siteRef)
	if raw == "" {
		if strings.TrimSpace(username) != "" {
			auth := "none"
			priv := "none"
			if strings.TrimSpace(authPass) != "" {
				auth = "sha256"
				if strings.TrimSpace(privPass) != "" {
					priv = "aes128"
				}
			}
			return SNMPProfile{Version: "v3", AuthProto: auth, PrivProto: priv}
		}
		return SNMPProfile{Version: "v2c", AuthProto: "none", PrivProto: "none"}
	}
	parts := strings.Split(raw, ":")
	ver := strings.ToLower(strings.TrimSpace(parts[0]))
	if ver == "2" || ver == "2c" || ver == "v2" || ver == "v2c" {
		return SNMPProfile{Version: "v2c", AuthProto: "none", PrivProto: "none"}
	}
	auth := "sha256"
	priv := "aes128"
	if len(parts) >= 2 && strings.TrimSpace(parts[1]) != "" {
		auth = normalizeSNMPAuthName(parts[1])
	} else if strings.TrimSpace(authPass) == "" {
		auth = "none"
	}
	if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
		priv = normalizeSNMPPrivName(parts[2])
	} else if strings.TrimSpace(privPass) == "" || auth == "none" {
		priv = "none"
	}
	return SNMPProfile{Version: "v3", AuthProto: auth, PrivProto: priv}
}

// FormatSNMPProfile serializes an SNMP profile back to Integration.SiteRef.
func FormatSNMPProfile(version, authProto, privProto string) string {
	ver := strings.ToLower(strings.TrimSpace(version))
	if ver != "v3" && ver != "3" {
		return "v2c"
	}
	auth := normalizeSNMPAuthName(authProto)
	priv := normalizeSNMPPrivName(privProto)
	if auth == "none" {
		priv = "none"
	}
	return fmt.Sprintf("v3:%s:%s", auth, priv)
}

func normalizeSNMPAuthName(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none":
		return "none"
	case "md5":
		return "md5"
	case "sha", "sha1", "sha-1":
		return "sha1"
	case "sha224", "sha-224":
		return "sha224"
	case "sha256", "sha-256":
		return "sha256"
	case "sha384", "sha-384":
		return "sha384"
	case "sha512", "sha-512":
		return "sha512"
	default:
		return "sha256"
	}
}

func normalizeSNMPPrivName(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none":
		return "none"
	case "des":
		return "des"
	case "aes", "aes128", "aes-128":
		return "aes128"
	case "aes192", "aes-192":
		return "aes192"
	case "aes256", "aes-256":
		return "aes256"
	default:
		return "aes128"
	}
}

func parseSNMPTarget(raw string) (hostPort, hostOnly string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", errors.New("snmp target host or IP is required")
	}
	if strings.Contains(s, "://") {
		u, uerr := url.Parse(s)
		if uerr != nil {
			return "", "", errors.New("the snmp target isn't a valid address")
		}
		s = u.Host
	}
	s = strings.TrimSuffix(s, "/")
	if s == "" || strings.ContainsAny(s, "/@?#") {
		return "", "", errors.New("the snmp target isn't host or host:port")
	}
	if host, port, splitErr := net.SplitHostPort(s); splitErr == nil {
		if port == "" {
			port = "161"
		}
		return net.JoinHostPort(host, port), host, nil
	}
	host := strings.Trim(s, "[]")
	if host == "" {
		return "", "", errors.New("the snmp target isn't host or host:port")
	}
	return net.JoinHostPort(host, "161"), host, nil
}

// Poll queries standard SNMP MIBs (SNMPv2-MIB, UCD/HOST-RESOURCES, LM-SENSORS, IF-MIB/ifXTable,
// POWER-ETHERNET-MIB, LLDP-MIB, UPS-MIB) and normalizes the target into vendor-neutral live state.
func (p *SNMPProvider) Poll(ctx context.Context, _ *http.Client, cfg store.Integration, _ *IntegrationSnapshot) (store.SnapshotPayload, error) {
	target, hostOnly, err := parseSNMPTarget(cfg.BaseURL)
	if err != nil {
		return store.SnapshotPayload{}, err
	}
	prof := ParseSNMPProfile(cfg.SiteRef, cfg.Username, cfg.APIKey, cfg.LocalPassword)

	clientCfg := snmpClientConfig{
		Target:  target,
		Version: 2,
		Timeout: 3 * time.Second,
		Retries: 1,
	}
	if prof.Version == "v2c" {
		clientCfg.Community = strings.TrimSpace(cfg.APIKey)
		if clientCfg.Community == "" {
			clientCfg.Community = "public"
		}
	} else {
		clientCfg.Version = 3
		clientCfg.Username = strings.TrimSpace(cfg.Username)
		if clientCfg.Username == "" {
			return store.SnapshotPayload{}, errors.New("snmpv3 username is required")
		}
		clientCfg.AuthProto = snmpAuthProto(prof.AuthProto)
		clientCfg.AuthPass = strings.TrimSpace(cfg.APIKey)
		clientCfg.PrivProto = snmpPrivProto(prof.PrivProto)
		clientCfg.PrivPass = strings.TrimSpace(cfg.LocalPassword)
	}

	cli, err := dialSNMP(ctx, clientCfg)
	if err != nil {
		return store.SnapshotPayload{}, err
	}
	defer func() { _ = cli.Close() }()

	// 1. Core system identity (must succeed to confirm agent reachability & auth).
	sysVBs, err := cli.Get(ctx, oidSysDescr, oidSysObjectID, oidSysUpTime, oidSysName)
	if err != nil {
		return store.SnapshotPayload{}, fmt.Errorf("snmp system query (%s): %w", target, err)
	}

	var sysDescr, sysObjID, sysName string
	var uptimeSec int64
	for _, vb := range sysVBs {
		if vb.isEndOrMissing() {
			continue
		}
		switch vb.OID {
		case oidSysDescr:
			sysDescr = cleanSNMPText(vb.Str)
		case oidSysObjectID:
			sysObjID = strings.TrimPrefix(vb.Str, ".")
		case oidSysUpTime:
			uptimeSec = int64(vb.Uint / 100)
		case oidSysName:
			sysName = cleanSNMPText(vb.Str)
		}
	}

	// Best-effort ENTITY-MIB model & firmware.
	var entModel, entFirmware string
	if vbs, werr := cli.Walk(ctx, oidEntPhysModelName, 32); werr == nil {
		for _, vb := range vbs {
			if s := cleanSNMPText(vb.Str); s != "" {
				entModel = s
				break
			}
		}
	}
	if vbs, werr := cli.Walk(ctx, oidEntPhysSoftwareRev, 32); werr == nil {
		for _, vb := range vbs {
			if s := cleanSNMPText(vb.Str); s != "" {
				entFirmware = s
				break
			}
		}
	}

	// 2. CPU & Memory (UCD-SNMP-MIB first, HOST-RESOURCES-MIB fallback).
	var cpuPct, memPct float64
	hasCPU := false
	hasMem := false
	if ucdVBs, uerr := cli.Get(ctx, oidUCDSSCPUIdle, oidUCDMemTotalReal, oidUCDMemAvailReal, oidUCDMemBuffer, oidUCDMemCached); uerr == nil {
		var mTot, mAv, mBuf, mCache uint64
		for _, vb := range ucdVBs {
			if vb.isEndOrMissing() {
				continue
			}
			switch vb.OID {
			case oidUCDSSCPUIdle:
				cpuPct = clampPct(100.0 - float64(vb.Uint))
				hasCPU = true
			case oidUCDMemTotalReal:
				mTot = vb.Uint
			case oidUCDMemAvailReal:
				mAv = vb.Uint
			case oidUCDMemBuffer:
				mBuf = vb.Uint
			case oidUCDMemCached:
				mCache = vb.Uint
			}
		}
		if mTot > 0 {
			avail := min(mTot, mAv+mBuf+mCache)
			memPct = clampPct(100.0 * (1.0 - float64(avail)/float64(mTot)))
			hasMem = true
		}
	}

	if !hasCPU {
		if procVBs, perr := cli.Walk(ctx, oidHRProcessorLoad, 128); perr == nil && len(procVBs) > 0 {
			var sum float64
			for _, vb := range procVBs {
				sum += float64(vb.Uint)
			}
			cpuPct = clampPct(sum / float64(len(procVBs)))
			hasCPU = true
		}
	}

	// HOST-RESOURCES-MIB storage table (RAM fallback + fixed disks -> LivePool).
	var pools []store.LivePool
	if stTypes, serr := cli.Walk(ctx, oidHRStorageType, 128); serr == nil && len(stTypes) > 0 {
		type hrStorageRow struct {
			stType string
			descr  string
			unit   uint64
			size   uint64
			used   uint64
		}
		rows := map[int]*hrStorageRow{}
		getRow := func(idx int) *hrStorageRow {
			if r, ok := rows[idx]; ok {
				return r
			}
			r := &hrStorageRow{}
			rows[idx] = r
			return r
		}
		for _, vb := range stTypes {
			if idx, ok := oidLastIndex(vb.OID, oidHRStorageType); ok {
				getRow(idx).stType = strings.TrimPrefix(vb.Str, ".")
			}
		}
		for _, spec := range []struct {
			root string
			fn   func(*hrStorageRow, snmpVarBind)
		}{
			{oidHRStorageDescr, func(r *hrStorageRow, vb snmpVarBind) { r.descr = cleanSNMPText(vb.Str) }},
			{oidHRStorageAllocUnits, func(r *hrStorageRow, vb snmpVarBind) { r.unit = vb.Uint }},
			{oidHRStorageSize, func(r *hrStorageRow, vb snmpVarBind) { r.size = vb.Uint }},
			{oidHRStorageUsed, func(r *hrStorageRow, vb snmpVarBind) { r.used = vb.Uint }},
		} {
			if wvbs, werr := cli.Walk(ctx, spec.root, 128); werr == nil {
				for _, vb := range wvbs {
					if idx, ok := oidLastIndex(vb.OID, spec.root); ok {
						if r, exists := rows[idx]; exists {
							spec.fn(r, vb)
						}
					}
				}
			}
		}
		var diskIndices []int
		for idx, r := range rows {
			if r.stType == oidHRStorageRAMType && !hasMem && r.size > 0 {
				memPct = clampPct(100.0 * float64(r.used) / float64(r.size))
				hasMem = true
			}
			if r.stType == oidHRStorageFixedDisk && r.size > 0 && r.unit > 0 && isUsefulSNMPDiskDescr(r.descr) {
				diskIndices = append(diskIndices, idx)
			}
		}
		slices.Sort(diskIndices)
		for _, idx := range diskIndices {
			r := rows[idx]
			totalBytes := int64(r.size * r.unit)
			usedBytes := int64(r.used * r.unit)
			healthy := true
			status := "ONLINE"
			if totalBytes > 0 && float64(usedBytes)/float64(totalBytes) >= 0.95 {
				healthy = false
				status = "FULL"
			}
			pools = append(pools, store.LivePool{
				IntegrationID: cfg.ID,
				PoolName:      r.descr,
				Status:        status,
				Healthy:       healthy,
				UsedBytes:     usedBytes,
				TotalBytes:    totalBytes,
			})
		}
	}

	// 3. Hardware temperature (LM-SENSORS-MIB / MikroTik).
	var tempC float64
	if lmVBs, lerr := cli.Walk(ctx, oidLMTempValue, 64); lerr == nil {
		for _, vb := range lmVBs {
			c := float64(vb.Uint) / 1000.0
			if c > 0 && c < 150 && c > tempC {
				tempC = c
			}
		}
	}
	if tempC == 0 && strings.HasPrefix(sysObjID, "1.3.6.1.4.1.14988") {
		if mtVBs, merr := cli.Get(ctx, oidMikroTikCPUTemp, oidMikroTikTemp); merr == nil {
			for _, vb := range mtVBs {
				if vb.isEndOrMissing() {
					continue
				}
				c := float64(vb.Int) / 10.0
				if c > 0 && c < 150 {
					tempC = c
					break
				}
			}
		}
	}

	// 4. Interfaces (IF-MIB + ifXTable).
	type ifRow struct {
		idx       int
		descr     string
		name      string
		alias     string
		ifType    int64
		speedBps  uint64
		highMbps  uint64
		mac       string
		adminUp   bool
		operUp    bool
		inOctets  uint64
		outOctets uint64
		hasHC     bool
	}
	ifMap := map[int]*ifRow{}
	getIF := func(idx int) *ifRow {
		if r, ok := ifMap[idx]; ok {
			return r
		}
		r := &ifRow{idx: idx, adminUp: true}
		ifMap[idx] = r
		return r
	}

	walkIF := func(root string, fn func(*ifRow, snmpVarBind)) {
		if vbs, werr := cli.Walk(ctx, root, 512); werr == nil {
			for _, vb := range vbs {
				if idx, ok := oidLastIndex(vb.OID, root); ok {
					fn(getIF(idx), vb)
				}
			}
		}
	}

	walkIF(oidIFDescr, func(r *ifRow, vb snmpVarBind) { r.descr = cleanSNMPText(vb.Str) })
	walkIF(oidIFType, func(r *ifRow, vb snmpVarBind) { r.ifType = vb.Int })
	walkIF(oidIFSpeed, func(r *ifRow, vb snmpVarBind) { r.speedBps = vb.Uint })
	walkIF(oidIFPhysAddress, func(r *ifRow, vb snmpVarBind) {
		if m := formatSNMPMAC(vb.Bytes); m != "" {
			r.mac = m
		}
	})
	walkIF(oidIFAdminStatus, func(r *ifRow, vb snmpVarBind) { r.adminUp = vb.Int == 1 })
	walkIF(oidIFOperStatus, func(r *ifRow, vb snmpVarBind) { r.operUp = vb.Int == 1 })
	walkIF(oidIFInOctets, func(r *ifRow, vb snmpVarBind) {
		if !r.hasHC {
			r.inOctets = vb.Uint
		}
	})
	walkIF(oidIFOutOctets, func(r *ifRow, vb snmpVarBind) {
		if !r.hasHC {
			r.outOctets = vb.Uint
		}
	})
	// Prefer 64-bit ifXTable counters & names whenever agent supports them.
	walkIF(oidIFName, func(r *ifRow, vb snmpVarBind) { r.name = cleanSNMPText(vb.Str) })
	walkIF(oidIFHighSpeed, func(r *ifRow, vb snmpVarBind) { r.highMbps = vb.Uint })
	walkIF(oidIFAlias, func(r *ifRow, vb snmpVarBind) { r.alias = cleanSNMPText(vb.Str) })
	walkIF(oidIFHCInOctets, func(r *ifRow, vb snmpVarBind) {
		r.inOctets = vb.Uint
		r.hasHC = true
	})
	walkIF(oidIFHCOutOctets, func(r *ifRow, vb snmpVarBind) {
		r.outOctets = vb.Uint
		r.hasHC = true
	})

	// 5. Best-effort PoE (POWER-ETHERNET-MIB).
	poeAdminByPort := map[int]bool{}
	poeDeliveringByPort := map[int]bool{}
	var poeTotalW float64
	poeKnown := false
	if vbs, werr := cli.Walk(ctx, oidPethPsePortAdminEnable, 256); werr == nil {
		for _, vb := range vbs {
			if portIdx, ok := oidLastIndex(vb.OID, oidPethPsePortAdminEnable); ok {
				poeAdminByPort[portIdx] = vb.Int == 1
			}
		}
	}
	if vbs, werr := cli.Walk(ctx, oidPethPsePortDetectStatus, 256); werr == nil {
		for _, vb := range vbs {
			if portIdx, ok := oidLastIndex(vb.OID, oidPethPsePortDetectStatus); ok {
				poeDeliveringByPort[portIdx] = vb.Int == 3 // deliveringPower
			}
		}
	}
	if vbs, werr := cli.Walk(ctx, oidPethMainPseConsumption, 16); werr == nil && len(vbs) > 0 {
		for _, vb := range vbs {
			poeTotalW += float64(vb.Uint)
			poeKnown = true
		}
	}

	// 6. Best-effort LLDP neighbors (LLDP-MIB), as lldpRemEntry.<timeMark>.<localPortNum>.<remIndex>.
	type lldpRow struct{ port, index int }
	lldpRows := map[lldpRow]lldpNeighbour{}
	parseLLDP := func(root string, fn func(*lldpNeighbour, snmpVarBind)) {
		vbs, _ := cli.Walk(ctx, root, 256)
		for _, vb := range vbs {
			parts := strings.Split(strings.TrimPrefix(strings.TrimPrefix(vb.OID, root), "."), ".")
			if len(parts) < 3 {
				continue
			}
			row := lldpRow{}
			row.port, _ = strconv.Atoi(parts[1])
			row.index, _ = strconv.Atoi(parts[2])
			if row.port > 0 {
				n := lldpRows[row]
				fn(&n, vb)
				lldpRows[row] = n
			}
		}
	}
	parseLLDP(oidLLDPRemSysName, func(n *lldpNeighbour, vb snmpVarBind) { n.name = cleanSNMPText(vb.Str) })
	parseLLDP(oidLLDPRemPortDesc, func(n *lldpNeighbour, vb snmpVarBind) { n.port = cleanSNMPText(vb.Str) })
	parseLLDP(oidLLDPRemPortID, func(n *lldpNeighbour, vb snmpVarBind) {
		id := cleanSNMPText(vb.Str)
		if !isPrintable(id) {
			id = "" // the bytes of an address
		}
		n.port = lldpPortName(id, n.port)
	})
	parseLLDP(oidLLDPRemChassisID, func(n *lldpNeighbour, vb snmpVarBind) {
		n.mac = cmp.Or(formatSNMPMAC(vb.Bytes), cleanSNMPText(vb.Str))
	})
	neighboursAt := map[int][]lldpNeighbour{} // by local port number
	for _, row := range slices.SortedFunc(maps.Keys(lldpRows), func(a, b lldpRow) int { return cmp.Compare(a.index, b.index) }) {
		neighboursAt[row.port] = append(neighboursAt[row.port], lldpRows[row])
	}

	// LLDP numbers the ports its own way. The table of local ports says which interface each one is.
	lldpInterface := map[int]int{} // ifIndex by local port number
	var lldpErr error
	if len(neighboursAt) > 0 {
		for _, root := range []string{oidLLDPLocPortID, oidLLDPLocPortDesc} {
			vbs, err := cli.Walk(ctx, root, 1024)
			lldpErr = errors.Join(lldpErr, err)
			for _, vb := range vbs {
				port, ok := oidLastIndex(vb.OID, root)
				name := cleanSNMPText(vb.Str)
				if !ok || name == "" || lldpInterface[port] > 0 {
					continue
				}
				var called []int
				for _, r := range ifMap {
					if name == r.name || name == r.descr {
						called = append(called, r.idx)
					}
				}
				if len(called) == 1 {
					lldpInterface[port] = called[0]
				}
			}
		}
	}

	// 7. Best-effort UPS-MIB.
	var upsModel string
	var upsLoadW float64
	if upsVBs, uerr := cli.Get(ctx, oidUPSIdentModel, oidUPSOutputPower); uerr == nil {
		for _, vb := range upsVBs {
			if vb.isEndOrMissing() {
				continue
			}
			switch vb.OID {
			case oidUPSIdentModel:
				upsModel = cleanSNMPText(vb.Str)
			case oidUPSOutputPower:
				upsLoadW = float64(vb.Uint)
			}
		}
	}

	// Build physical LivePort list + bps deltas.
	now := time.Now()
	curRx := make(map[int]uint64, len(ifMap))
	curTx := make(map[int]uint64, len(ifMap))
	var physical []*ifRow
	for _, r := range ifMap {
		curRx[r.idx] = r.inOctets
		curTx[r.idx] = r.outOctets
		name := r.name
		if name == "" {
			name = r.descr
		}
		if !isPhysicalSNMPInterface(name, r.ifType) {
			continue
		}
		physical = append(physical, r)
	}
	slices.SortFunc(physical, func(a, b *ifRow) int { return a.idx - b.idx })

	// Without a table that names interfaces, the numbers are the ifIndexes, or else the places of the
	// interfaces. When the table didn't arrive, the neighbours wait for the next poll.
	if len(lldpInterface) == 0 && lldpErr == nil {
		byIndex := true
		for port := range neighboursAt {
			r := ifMap[port]
			byIndex = byIndex && r != nil && r.ifType != 24 // softwareLoopback
		}
		for port := range neighboursAt {
			if byIndex {
				lldpInterface[port] = port
			} else if port <= len(physical) {
				lldpInterface[port] = physical[port-1].idx
			}
		}
	}
	lldpPortsOf := map[int][]int{} // local port numbers by ifIndex
	for port, idx := range lldpInterface {
		lldpPortsOf[idx] = append(lldpPortsOf[idx], port)
	}

	p.mu.Lock()
	prevNet, hasPrevNet := p.prevNet[cfg.ID]
	p.prevNet[cfg.ID] = snmpNetSample{at: now, rx: curRx, tx: curTx}
	p.mu.Unlock()
	dt := 0.0
	if hasPrevNet {
		dt = now.Sub(prevNet.at).Seconds()
	}

	hostName := sysName
	if hostName == "" {
		hostName = hostOnly
	}
	if hostName == "" {
		hostName = cfg.Name
	}
	extID := hostName

	var (
		ports      []store.LivePort
		links      []store.DiscoveredLink
		primaryMAC string
		totalRxBps int64
		totalTxBps int64
	)

	for seqIdx, r := range physical {
		portNum := seqIdx + 1
		name := r.name
		if name == "" {
			name = r.descr
		}
		if r.alias != "" && !strings.EqualFold(r.alias, name) {
			name = fmt.Sprintf("%s (%s)", name, r.alias)
		}
		if primaryMAC == "" && r.mac != "" {
			primaryMAC = r.mac
		}
		if r.operUp && r.mac != "" {
			primaryMAC = r.mac
		}

		speedMbps := int(r.highMbps)
		if speedMbps == 0 && r.speedBps > 0 {
			speedMbps = int(r.speedBps / 1_000_000)
		}
		state := "DOWN"
		if r.operUp {
			state = "UP"
		} else {
			speedMbps = 0
		}

		var rxBps, txBps int64
		if dt > 0.5 {
			if prevR, ok := prevNet.rx[r.idx]; ok && r.inOctets >= prevR {
				rxBps = int64((float64(r.inOctets-prevR) * 8) / dt)
			}
			if prevT, ok := prevNet.tx[r.idx]; ok && r.outOctets >= prevT {
				txBps = int64((float64(r.outOctets-prevT) * 8) / dt)
			}
		}
		if r.operUp {
			totalRxBps += rxBps
			totalTxBps += txBps
		}

		connector := inferSNMPConnector(name, speedMbps)
		poeEn := poeAdminByPort[portNum] || poeAdminByPort[r.idx]
		poeAct := poeDeliveringByPort[portNum] || poeDeliveringByPort[r.idx]

		var neighbour lldpNeighbour
		if at := lldpPortsOf[r.idx]; len(at) == 1 { // two ports can't be one interface
			neighbour = theNeighbour(neighboursAt[at[0]])
		}
		if remoteID := cmp.Or(neighbour.name, neighbour.mac); remoteID != "" {
			links = append(links, store.DiscoveredLink{
				IntegrationID: cfg.ID,
				DeviceAExtID:  extID,
				PortAIdx:      portNum,
				DeviceBExtID:  remoteID,
				PortBIdx:      parseTrailingPortNum(neighbour.port),
				SpeedMbps:     speedMbps,
				Source:        "lldp",
			})
		}

		ports = append(ports, store.LivePort{
			IntegrationID:    cfg.ID,
			DeviceExternalID: extID,
			PortIdx:          portNum,
			Name:             name,
			State:            state,
			AdminDisabled:    !r.adminUp,
			SpeedMbps:        speedMbps,
			MaxSpeedMbps:     max(speedMbps, 1000),
			Connector:        connector,
			PoEEnabled:       poeEn || poeAct,
			PoEActive:        poeAct,
			RxBps:            rxBps,
			TxBps:            txBps,
			LLDPNeighborName: neighbour.name,
			LLDPNeighborPort: neighbour.port,
			LLDPNeighborMAC:  neighbour.mac,
		})
	}

	kind, productLine, model := classifySNMPDevice(sysObjID, sysDescr, entModel, upsModel, len(ports))
	if entFirmware == "" {
		entFirmware = extractFirmwareFromSysDescr(sysDescr)
	}

	ipAddr := ""
	if net.ParseIP(hostOnly) != nil {
		ipAddr = hostOnly
	}

	caps := []string{"snmp_" + prof.Version}
	if len(ports) > 0 {
		caps = append(caps, "interfaces")
	}
	if len(links) > 0 {
		caps = append(caps, "lldp_links")
	}
	if poeKnown {
		caps = append(caps, "poe")
	}
	if len(pools) > 0 {
		caps = append(caps, "storage")
	}
	if tempC > 0 {
		caps = append(caps, "sensors")
	}

	return store.SnapshotPayload{
		Capabilities: caps,
		Devices: []store.LiveDevice{
			{
				IntegrationID: cfg.ID,
				SiteID:        cfg.SiteID,
				ExternalID:    extID,
				Name:          hostName,
				Model:         model,
				Kind:          kind,
				ProductLine:   productLine,
				MAC:           primaryMAC,
				IP:            ipAddr,
				State:         "online",
				Firmware:      entFirmware,
				UptimeSec:     uptimeSec,
				CPUPct:        math.Round(cpuPct*10) / 10,
				MemPct:        math.Round(memPct*10) / 10,
				TempC:         math.Round(tempC*10) / 10,
				PoETotalW:     math.Round(poeTotalW*10) / 10,
				PoEWattsKnown: poeKnown,
				LoadW:         upsLoadW,
				LoadKnown:     upsLoadW > 0, // some answer 0 because they can't measure it
				UplinkRxBps:   totalRxBps,
				UplinkTxBps:   totalTxBps,
			},
		},
		Ports: ports,
		Pools: pools,
		Links: links,
	}, nil
}

// ExecuteAction is read-only for SNMP integrations.
func (p *SNMPProvider) ExecuteAction(_ context.Context, _ *http.Client, _ store.Integration, req ActionRequest) (ActionResult, error) {
	return ActionResult{Status: "error"}, fmt.Errorf("snmp integration is read-only (action %q not supported)", req.Action)
}

func oidLastIndex(oid, root string) (int, bool) {
	prefix := strings.TrimPrefix(root, ".") + "."
	clean := strings.TrimPrefix(oid, ".")
	if !strings.HasPrefix(clean, prefix) {
		return 0, false
	}
	tail := strings.TrimPrefix(clean, prefix)
	if dot := strings.LastIndexByte(tail, '.'); dot >= 0 {
		tail = tail[dot+1:]
	}
	n, err := strconv.Atoi(tail)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func formatSNMPMAC(b []byte) string {
	if len(b) != 6 {
		return ""
	}
	allZero := true
	for _, x := range b {
		if x != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return ""
	}
	h := hex.EncodeToString(b)
	return fmt.Sprintf("%s:%s:%s:%s:%s:%s", h[0:2], h[2:4], h[4:6], h[6:8], h[8:10], h[10:12])
}

func cleanSNMPText(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func isPhysicalSNMPInterface(name string, ifType int64) bool {
	if ifType == 24 || ifType == 1 || ifType == 131 || ifType == 135 || ifType == 136 || ifType == 53 {
		// softwareLoopback(24), other(1), tunnel(131), l2vlan(135), l3ipvlan(136), propVirtual(53)
		return false
	}
	if isVirtualInterface(name) {
		return false
	}
	if ifType == 0 || ifType == 6 || ifType == 62 || ifType == 69 || ifType == 71 || ifType == 117 || ifType == 161 {
		// ethernetCsmacd(6), fastEther(62), fastEtherFX(69), ieee80211(71), gigabitEthernet(117), ieee8023adLag(161)
		return true
	}
	return false
}

func inferSNMPConnector(name string, speedMbps int) string {
	low := strings.ToLower(name)
	switch {
	case strings.Contains(low, "qsfp"):
		return "QSFP+"
	case strings.Contains(low, "sfp-sfpplus"), strings.Contains(low, "sfp+"), strings.Contains(low, "tengig"), strings.Contains(low, "xe-"), speedMbps >= 10000:
		return "SFP+"
	case strings.Contains(low, "sfp"):
		return "SFP"
	default:
		return "RJ45"
	}
}

func isUsefulSNMPDiskDescr(descr string) bool {
	if descr == "" {
		return false
	}
	skip := []string{"/boot", "/run", "/dev", "/sys", "/proc", "/snap", "/var/lib/docker", "/var/lib/containerd"}
	for _, p := range skip {
		if descr == p || strings.HasPrefix(descr, p+"/") {
			return false
		}
	}
	return true
}

func classifySNMPDevice(sysObjID, sysDescr, entModel, upsModel string, portCount int) (kind, productLine, model string) {
	low := strings.ToLower(sysDescr + " " + entModel)
	if upsModel != "" || strings.HasPrefix(sysObjID, "1.3.6.1.4.1.318") ||
		strings.HasPrefix(sysObjID, "1.3.6.1.4.1.534") || strings.HasPrefix(sysObjID, "1.3.6.1.4.1.3808") ||
		strings.Contains(low, "ups") || strings.Contains(low, "pdu") {
		m := upsModel
		if m == "" {
			m = entModel
		}
		if m == "" {
			m = shortSysDescr(sysDescr, "SNMP UPS / PDU")
		}
		return "snmp_ups", "power", m
	}

	if strings.Contains(low, "opnsense") || strings.Contains(low, "pfsense") ||
		strings.Contains(low, "vyos") || strings.Contains(low, "fortigate") ||
		strings.Contains(low, "router") && !strings.Contains(low, "switch") {
		m := entModel
		if m == "" {
			m = shortSysDescr(sysDescr, "SNMP Router / Firewall")
		}
		return "snmp_router", "gateway", m
	}

	if strings.Contains(low, "switch") || strings.Contains(low, "crs") ||
		strings.Contains(low, "procurve") || strings.Contains(low, "catalyst") ||
		strings.Contains(low, "aruba") || strings.Contains(low, "nexus") ||
		strings.HasPrefix(sysObjID, "1.3.6.1.4.1.14988") || portCount >= 6 {
		m := entModel
		if m == "" {
			m = shortSysDescr(sysDescr, "SNMP Managed Switch")
		}
		return "snmp_switch", "switch", m
	}

	m := entModel
	if m == "" {
		m = shortSysDescr(sysDescr, "SNMP Host")
	}
	return "snmp_host", "server", m
}

func shortSysDescr(descr, fallback string) string {
	d := cleanSNMPText(descr)
	if d == "" {
		return fallback
	}
	if len(d) > 64 {
		return strings.TrimSpace(d[:64])
	}
	return d
}

func extractFirmwareFromSysDescr(descr string) string {
	fields := strings.Fields(descr)
	for i, f := range fields {
		if strings.EqualFold(f, "version") && i+1 < len(fields) {
			return strings.TrimRight(fields[i+1], ",;")
		}
		if strings.EqualFold(f, "linux") && i+2 < len(fields) {
			// "Linux host 6.12.115-amd64 ..."
			return fields[i+2]
		}
	}
	return ""
}

func parseTrailingPortNum(raw string) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	end := len(s)
	start := end
	for start > 0 && s[start-1] >= '0' && s[start-1] <= '9' {
		start--
	}
	if start == end {
		return 0
	}
	n, err := strconv.Atoi(s[start:end])
	if err != nil || n < 0 {
		return 0
	}
	return n
}
