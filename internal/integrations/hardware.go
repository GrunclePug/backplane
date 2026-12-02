package integrations

import (
	"cmp"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
)

// isPhysicalDiskName reports whether dev (e.g. "nvme0n1", "sda", "vda", "mmcblk0", "ada0")
// is a whole physical block device rather than a partition or virtual device.
func isPhysicalDiskName(dev string) bool {
	d := strings.TrimPrefix(strings.TrimSpace(dev), "/dev/")
	if d == "" || strings.Contains(d, "/") {
		return false
	}
	low := strings.ToLower(d)
	for _, skip := range []string{"loop", "ram", "zram", "dm-", "md", "sr", "fd", "zd", "nbd", "rbd", "drbd", "bcache", "cd"} {
		if strings.HasPrefix(low, skip) {
			return false
		}
	}
	// NVMe namespace: nvme0n1 (no trailing p<N> partition).
	if strings.HasPrefix(low, "nvme") {
		rest := low[4:]
		cIdx := strings.IndexByte(rest, 'n')
		if cIdx <= 0 || cIdx >= len(rest)-1 {
			return false
		}
		return allDigits(rest[:cIdx]) && allDigits(rest[cIdx+1:])
	}
	// eMMC / SD card: mmcblk0 (no trailing p<N> partition).
	if strings.HasPrefix(low, "mmcblk") {
		rest := low[6:]
		return len(rest) > 0 && allDigits(rest)
	}
	// SCSI/SATA/SAS/virtio/IDE: sda..sdzz, hda..hdz, vda..vdz, xvda..xvdz (letters only, no trailing partition digits).
	for _, pref := range []string{"xvd", "sd", "hd", "vd"} {
		if strings.HasPrefix(low, pref) {
			rest := low[len(pref):]
			return len(rest) > 0 && allLetters(rest)
		}
	}
	// FreeBSD/TrueNAS CORE style: ada0, da0, nvd0 (digits only after prefix, no p/s slice suffix).
	for _, pref := range []string{"ada", "nvd", "nda", "da"} {
		if strings.HasPrefix(low, pref) {
			rest := low[len(pref):]
			return len(rest) > 0 && allDigits(rest)
		}
	}
	return false
}

// partitionToParentDisk maps a mounted device path like "/dev/nvme0n1p2" or "/dev/sda2"
// back to its whole physical disk name ("nvme0n1", "sda"), returning "" for virtual devices.
func partitionToParentDisk(devPath string) string {
	base := strings.TrimSpace(devPath)
	if strings.HasPrefix(base, "/dev/") {
		base = filepath.Base(base)
	}
	if isPhysicalDiskName(base) {
		return base
	}
	low := strings.ToLower(base)
	// nvme0n1p2 -> nvme0n1, mmcblk0p1 -> mmcblk0
	if strings.HasPrefix(low, "nvme") || strings.HasPrefix(low, "mmcblk") {
		if idx := strings.LastIndexByte(low, 'p'); idx > 0 && allDigits(low[idx+1:]) {
			cand := base[:idx]
			if isPhysicalDiskName(cand) {
				return cand
			}
		}
		return ""
	}
	// sda1 -> sda, vda2 -> vda
	trimmed := strings.TrimRight(base, "0123456789")
	if trimmed != base && isPhysicalDiskName(trimmed) {
		return trimmed
	}
	return ""
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func allLetters(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

// classifyDriveType infers canonical drive type ("nvme", "ssd", "hdd", or "disk") from name, reported type,
// bus/path hints, model string, RPM, and rotational flag (-1 unknown, 0 flash, 1 spinning).
func classifyDriveType(devName, rawType, busHint, model string, rpm int, rotational int) string {
	lowDev := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(devName), "/dev/"))
	lowRaw := strings.ToLower(strings.TrimSpace(rawType))
	lowBus := strings.ToLower(strings.TrimSpace(busHint))
	lowMod := strings.ToLower(strings.TrimSpace(model))

	if lowRaw == "nvme" || strings.HasPrefix(lowDev, "nvme") || strings.HasPrefix(lowDev, "nvd") || strings.HasPrefix(lowDev, "nda") ||
		strings.Contains(lowBus, "nvme") || strings.Contains(lowMod, "nvme") {
		return "nvme"
	}
	if lowRaw == "hdd" || rpm > 0 || rotational == 1 {
		return "hdd"
	}
	if lowRaw == "ssd" || rotational == 0 || strings.Contains(lowMod, "ssd") || strings.HasPrefix(lowDev, "mmcblk") {
		return "ssd"
	}
	return "disk"
}

// classifyDriveInterface infers a short transport label ("NVMe", "SATA", "SAS", "USB", "eMMC", or "").
func classifyDriveInterface(devName, busHint, model string) string {
	lowDev := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(devName), "/dev/"))
	lowBus := strings.ToLower(strings.TrimSpace(busHint))
	lowMod := strings.ToLower(strings.TrimSpace(model))

	switch {
	case strings.HasPrefix(lowDev, "nvme") || strings.Contains(lowBus, "nvme") || strings.Contains(lowMod, "nvme"):
		return "NVMe"
	case strings.HasPrefix(lowDev, "mmcblk"):
		return "eMMC"
	case strings.Contains(lowBus, "usb"):
		return "USB"
	case strings.Contains(lowBus, "sas"):
		return "SAS"
	case strings.Contains(lowBus, "sata") || strings.Contains(lowBus, "ata"):
		return "SATA"
	case strings.Contains(lowBus, "scsi"):
		return "SCSI"
	default:
		return ""
	}
}

func normalizeDriveHealth(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "PASSED", "OK", "HEALTHY", "LIVE", "ONLINE":
		return "healthy"
	case "WARNING", "DEGRADED", "PREFAIL":
		return "degraded"
	case "FAILED", "FAILING", "FAULTED", "DEAD", "OFFLINE":
		return "failed"
	default:
		return "unknown"
	}
}

func driveTypeOrder(dt string) int {
	switch store.NormalizeDriveType(dt) {
	case "nvme":
		return 0
	case "ssd":
		return 1
	case "hdd":
		return 2
	default:
		return 3
	}
}

// sortLiveDrives orders drives deterministically (NVMe -> SSD -> HDD, then natural device name)
// and assigns sequential 1-based SlotIdx values.
func sortLiveDrives(drives []store.LiveDrive) {
	slices.SortFunc(drives, func(a, b store.LiveDrive) int {
		if c := cmp.Compare(driveTypeOrder(a.DriveType), driveTypeOrder(b.DriveType)); c != 0 {
			return c
		}
		return naturalCompare(a.Name, b.Name)
	})
	for i := range drives {
		drives[i].SlotIdx = i + 1
	}
}

// naturalCompare compares strings with embedded decimal numbers ordered numerically (e.g. sda2 < sda10, eno2 < eno10).
func naturalCompare(a, b string) int {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		da := a[ia] >= '0' && a[ia] <= '9'
		db := b[ib] >= '0' && b[ib] <= '9'
		if da && db {
			ja, jb := ia, ib
			for ja < len(a) && a[ja] >= '0' && a[ja] <= '9' {
				ja++
			}
			for jb < len(b) && b[jb] >= '0' && b[jb] <= '9' {
				jb++
			}
			na, errA := strconv.Atoi(a[ia:ja])
			nb, errB := strconv.Atoi(b[ib:jb])
			if errA == nil && errB == nil && na != nb {
				return cmp.Compare(na, nb)
			}
			ia, ib = ja, jb
			continue
		}
		if a[ia] != b[ib] {
			return cmp.Compare(a[ia], b[ib])
		}
		ia++
		ib++
	}
	return cmp.Compare(len(a), len(b))
}

// connectorForSpeedAndHint infers a live connector label ("RJ45", "SFP", "SFP+", "SFP28", "QSFP")
// from link/max speed in Mbps and an interface/media hint string.
func connectorForSpeedAndHint(speedMbps int, hint string) string {
	low := strings.ToLower(strings.TrimSpace(hint))
	switch {
	case strings.Contains(low, "qsfp") || speedMbps >= 40000:
		return "QSFP"
	case strings.Contains(low, "sfp28") || speedMbps >= 25000:
		return "SFP28"
	case strings.Contains(low, "base-t") || strings.Contains(low, "baset") || strings.Contains(low, "twisted") || strings.Contains(low, "rj45"):
		return "RJ45"
	case strings.Contains(low, "sfp+") || strings.Contains(low, "sfp_plus") ||
		strings.Contains(low, "twinax") || strings.Contains(low, "10gbase-sr") ||
		strings.Contains(low, "10gbase-lr") || strings.Contains(low, "10gbase-cr") ||
		strings.Contains(low, "10gbase-er") || strings.Contains(low, "10gbase-kx") ||
		strings.Contains(low, "10gbase-kr") || strings.Contains(low, "fibre") ||
		strings.Contains(low, "fiber") || strings.Contains(low, "direct attach") ||
		strings.Contains(low, "dac") || strings.HasSuffix(low, "-da"):
		if speedMbps >= 25000 {
			return "SFP28"
		}
		if speedMbps >= 10000 || strings.Contains(low, "10g") || strings.Contains(low, "sfp+") {
			return "SFP+"
		}
		return "SFP"
	case strings.Contains(low, "sfp") || strings.Contains(low, "1000base-sx") || strings.Contains(low, "1000base-lx"):
		if speedMbps >= 10000 {
			return "SFP+"
		}
		return "SFP"
	case speedMbps >= 10000:
		return "SFP+"
	default:
		return "RJ45"
	}
}

// parseMediaSpeedMbps parses a speed in Mbps from a media subtype string like "2500Base-T", "10Gbase-SR", "1000baseT".
func parseMediaSpeedMbps(media string) int {
	low := strings.ToLower(strings.TrimSpace(media))
	if low == "" {
		return 0
	}
	switch {
	case strings.Contains(low, "100g") || strings.Contains(low, "100000"):
		return 100000
	case strings.Contains(low, "50g") || strings.Contains(low, "50000"):
		return 50000
	case strings.Contains(low, "40g") || strings.Contains(low, "40000"):
		return 40000
	case strings.Contains(low, "25g") || strings.Contains(low, "25000"):
		return 25000
	case strings.Contains(low, "10g") || strings.Contains(low, "10000"):
		return 10000
	case strings.Contains(low, "5000") || strings.Contains(low, "5g"):
		return 5000
	case strings.Contains(low, "2500") || strings.Contains(low, "2.5g"):
		return 2500
	case strings.Contains(low, "1000") || strings.Contains(low, "1g"):
		return 1000
	case strings.Contains(low, "100"):
		return 100
	case strings.Contains(low, "10base"):
		return 10
	default:
		return 0
	}
}

// parseMediaSubtype derives active speed, hardware max speed, and physical connector type
// from active media subtype and supported_media list (e.g. TrueNAS interface.query).
func parseMediaSubtype(active string, supported []string) (speedMbps, maxSpeedMbps int, connector string) {
	speedMbps = parseMediaSpeedMbps(active)
	maxSpeedMbps = speedMbps
	bestHint := active
	for _, s := range supported {
		sp := parseMediaSpeedMbps(s)
		if sp > maxSpeedMbps {
			maxSpeedMbps = sp
			bestHint = s
		} else if sp == maxSpeedMbps && bestHint == "" {
			bestHint = s
		}
	}
	if bestHint == "" && len(supported) > 0 {
		bestHint = supported[0]
	}
	connector = connectorForSpeedAndHint(max(maxSpeedMbps, speedMbps), bestHint)
	return speedMbps, maxSpeedMbps, connector
}
