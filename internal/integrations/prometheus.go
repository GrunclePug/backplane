package integrations

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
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

// PrometheusProvider scrapes OpenMetrics / Prometheus text exposition endpoints
// (such as node_exporter on :9100/metrics or Telegraf outputs.prometheus_client)
// using pure Go stdlib with zero external dependencies.
type PrometheusProvider struct {
	mu      sync.Mutex
	prevCPU map[int64]promCPUSample
	prevNet map[int64]promNetSample
}

type promCPUSample struct {
	at    time.Time
	idle  float64
	total float64
}

type promNetSample struct {
	at time.Time
	rx map[string]float64
	tx map[string]float64
}

func newPrometheusProvider() *PrometheusProvider {
	return &PrometheusProvider{
		prevCPU: make(map[int64]promCPUSample),
		prevNet: make(map[int64]promNetSample),
	}
}

type promSample struct {
	name   string
	labels map[string]string
	value  float64
}

func prometheusEndpointURL(baseURL string) (string, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return "", errors.New("prometheus metrics URL is required")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid prometheus URL %q: %w", raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported prometheus URL scheme %q (use http:// or https://)", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("prometheus URL host is required")
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/metrics"
	}
	return u.String(), nil
}

// Poll scrapes a /metrics endpoint and normalizes host CPU, memory, uptime, temperature,
// physical network interfaces, and mounted filesystems into Backplane's vendor-neutral models.
func (p *PrometheusProvider) Poll(ctx context.Context, client *http.Client, cfg store.Integration, _ *IntegrationSnapshot) (store.SnapshotPayload, error) {
	endpoint, err := prometheusEndpointURL(cfg.BaseURL)
	if err != nil {
		return store.SnapshotPayload{}, err
	}
	if client == nil {
		client = newHTTPClient(cfg.InsecureTLS, 12*time.Second)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return store.SnapshotPayload{}, fmt.Errorf("create metrics request: %w", err)
	}
	req.Header.Set("Accept", "application/openmetrics-text; version=1.0.0, text/plain; version=0.0.4;q=0.9, */*;q=0.1")
	if user := strings.TrimSpace(cfg.Username); user != "" {
		req.SetBasicAuth(user, strings.TrimSpace(cfg.APIKey))
	} else if key := strings.TrimSpace(cfg.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := client.Do(req)
	if err != nil {
		return store.SnapshotPayload{}, fmt.Errorf("scrape %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return store.SnapshotPayload{}, fmt.Errorf("scrape %s returned %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	samples, err := parsePromText(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return store.SnapshotPayload{}, fmt.Errorf("parse metrics from %s: %w", endpoint, err)
	}
	if len(samples) == 0 {
		return store.SnapshotPayload{}, fmt.Errorf("no metrics returned by %s", endpoint)
	}

	now := time.Now()
	parsedURL, _ := url.Parse(endpoint)
	urlHost := ""
	if parsedURL != nil {
		urlHost = parsedURL.Hostname()
	}

	var (
		nodename   string
		osPretty   string
		sysname    string
		machine    string
		kernelRel  string
		bootTime   float64
		nodeTime   float64
		hasBoot    bool
		hasTime    bool
		cpuIdle    float64
		cpuTotal   float64
		hasCPU     bool
		cpuCores   = map[string]bool{}
		load1      float64
		hasLoad1   bool
		telegrafCI float64
		hasTeleCI  bool
		memTotal   float64
		memAvail   float64
		memFree    float64
		memBuf     float64
		memCached  float64
		hasMemAv   bool
		teleMemPct float64
		hasTeleMem bool
		tempCPU    float64
		tempMax    float64
		hwLabels   = map[string]string{} // chip|sensor -> label
	)

	type netInfo struct {
		name      string
		mac       string
		duplex    string
		operState string
		up        bool
		hasUp     bool
		speedBps  float64
		rxBytes   float64
		txBytes   float64
	}
	nets := map[string]*netInfo{}
	getNet := func(dev string) *netInfo {
		if n, ok := nets[dev]; ok {
			return n
		}
		n := &netInfo{name: dev}
		nets[dev] = n
		return n
	}

	type fsInfo struct {
		mount  string
		fstype string
		size   float64
		avail  float64
		hasSz  bool
		hasAv  bool
	}
	fsByMount := map[string]*fsInfo{}
	getFS := func(mount, fstype string) *fsInfo {
		if f, ok := fsByMount[mount]; ok {
			if f.fstype == "" {
				f.fstype = fstype
			}
			return f
		}
		f := &fsInfo{mount: mount, fstype: fstype}
		fsByMount[mount] = f
		return f
	}

	// Pass 1: collect sensor labels first if present.
	for _, s := range samples {
		if s.name == "node_hwmon_sensor_label" {
			k := s.labels["chip"] + "|" + s.labels["sensor"]
			if lbl := strings.TrimSpace(s.labels["label"]); lbl != "" {
				hwLabels[k] = strings.ToLower(lbl)
			}
		}
	}

	for _, s := range samples {
		if math.IsNaN(s.value) || math.IsInf(s.value, 0) {
			continue
		}
		switch s.name {
		case "node_uname_info":
			if v := s.labels["nodename"]; v != "" {
				nodename = v
			}
			if v := s.labels["sysname"]; v != "" {
				sysname = v
			}
			if v := s.labels["machine"]; v != "" {
				machine = v
			}
			if v := s.labels["release"]; v != "" {
				kernelRel = v
			}
		case "node_os_info":
			if v := s.labels["pretty_name"]; v != "" {
				osPretty = v
			} else if v := s.labels["name"]; v != "" && osPretty == "" {
				osPretty = v
			}
		case "node_boot_time_seconds":
			bootTime = s.value
			hasBoot = true
		case "node_time_seconds":
			nodeTime = s.value
			hasTime = true
		case "node_cpu_seconds_total":
			hasCPU = true
			cpuTotal += s.value
			if s.labels["mode"] == "idle" {
				cpuIdle += s.value
			}
			if c := s.labels["cpu"]; c != "" {
				cpuCores[c] = true
			}
		case "node_load1":
			load1 = s.value
			hasLoad1 = true
		case "cpu_usage_idle":
			if s.labels["cpu"] == "cpu-total" || !hasTeleCI {
				telegrafCI = s.value
				hasTeleCI = true
			}
		case "node_memory_MemTotal_bytes":
			memTotal = s.value
		case "node_memory_MemAvailable_bytes":
			memAvail = s.value
			hasMemAv = true
		case "node_memory_MemFree_bytes":
			memFree = s.value
		case "node_memory_Buffers_bytes":
			memBuf = s.value
		case "node_memory_Cached_bytes":
			memCached = s.value
		case "mem_used_percent":
			teleMemPct = s.value
			hasTeleMem = true
		case "node_hwmon_temp_celsius":
			if s.value > 0 && s.value < 150 {
				if s.value > tempMax {
					tempMax = s.value
				}
				chip := strings.ToLower(s.labels["chip"])
				lbl := hwLabels[s.labels["chip"]+"|"+s.labels["sensor"]]
				if strings.Contains(chip, "coretemp") || strings.Contains(chip, "k10temp") || strings.Contains(chip, "zenpower") ||
					strings.Contains(lbl, "package") || strings.Contains(lbl, "tctl") || strings.Contains(lbl, "tdie") || strings.Contains(lbl, "cpu") {
					if s.value > tempCPU {
						tempCPU = s.value
					}
				}
			}
		case "node_thermal_zone_temp":
			if s.value > 0 && s.value < 150 && s.value > tempMax {
				tempMax = s.value
			}
		case "node_network_info":
			dev := s.labels["device"]
			if dev != "" && !isVirtualInterface(dev) {
				n := getNet(dev)
				if addr := strings.ToLower(strings.TrimSpace(s.labels["address"])); addr != "" && addr != "00:00:00:00:00:00" {
					n.mac = addr
				}
				if d := s.labels["duplex"]; d != "" {
					n.duplex = d
				}
				if os := s.labels["operstate"]; os != "" {
					n.operState = os
				}
			}
		case "node_network_up":
			dev := s.labels["device"]
			if dev != "" && !isVirtualInterface(dev) {
				n := getNet(dev)
				n.up = s.value >= 1
				n.hasUp = true
			}
		case "node_network_speed_bytes":
			dev := s.labels["device"]
			if dev != "" && !isVirtualInterface(dev) && s.value > 0 {
				getNet(dev).speedBps = s.value * 8
			}
		case "node_network_receive_bytes_total":
			dev := s.labels["device"]
			if dev != "" && !isVirtualInterface(dev) {
				getNet(dev).rxBytes = s.value
			}
		case "node_network_transmit_bytes_total":
			dev := s.labels["device"]
			if dev != "" && !isVirtualInterface(dev) {
				getNet(dev).txBytes = s.value
			}
		case "node_filesystem_size_bytes":
			mount := s.labels["mountpoint"]
			fstype := s.labels["fstype"]
			if isRealFilesystemMount(mount, fstype) && s.value > 0 {
				f := getFS(mount, fstype)
				f.size = s.value
				f.hasSz = true
			}
		case "node_filesystem_avail_bytes":
			mount := s.labels["mountpoint"]
			fstype := s.labels["fstype"]
			if isRealFilesystemMount(mount, fstype) && s.value >= 0 {
				f := getFS(mount, fstype)
				f.avail = s.value
				f.hasAv = true
			}
		}
	}

	// Host name & model.
	hostName := strings.TrimSpace(cfg.SiteRef)
	if hostName == "" {
		hostName = nodename
	}
	if hostName == "" {
		hostName = urlHost
	}
	if hostName == "" {
		hostName = cfg.Name
	}
	model := osPretty
	if model == "" {
		if sysname != "" && machine != "" {
			model = sysname + " " + machine
		} else if sysname != "" {
			model = sysname
		} else {
			model = "Linux Host (node_exporter)"
		}
	}

	var uptimeSec int64
	if hasBoot {
		ref := float64(now.Unix())
		if hasTime && nodeTime > bootTime {
			ref = nodeTime
		}
		if ref > bootTime {
			uptimeSec = int64(ref - bootTime)
		}
	}

	// CPU percentage from counter delta, falling back to Telegraf gauge or load1/cores on first poll.
	cpuPct := 0.0
	if hasCPU && cpuTotal > 0 {
		p.mu.Lock()
		prev, ok := p.prevCPU[cfg.ID]
		p.prevCPU[cfg.ID] = promCPUSample{at: now, idle: cpuIdle, total: cpuTotal}
		p.mu.Unlock()
		if ok && cpuTotal > prev.total {
			dTotal := cpuTotal - prev.total
			dIdle := cpuIdle - prev.idle
			if dIdle < 0 {
				dIdle = 0
			}
			cpuPct = clampPct(100.0 * (1.0 - dIdle/dTotal))
		} else if hasLoad1 && len(cpuCores) > 0 {
			cpuPct = clampPct(100.0 * load1 / float64(len(cpuCores)))
		}
	} else if hasTeleCI {
		cpuPct = clampPct(100.0 - telegrafCI)
	}

	// Memory percentage.
	memPct := 0.0
	if memTotal > 0 {
		avail := memAvail
		if !hasMemAv {
			avail = memFree + memBuf + memCached
		}
		memPct = clampPct(100.0 * (1.0 - avail/memTotal))
	} else if hasTeleMem {
		memPct = clampPct(teleMemPct)
	}

	tempC := tempCPU
	if tempC == 0 {
		tempC = tempMax
	}

	// Network interfaces & live Rx/Tx bps deltas.
	curRx := make(map[string]float64, len(nets))
	curTx := make(map[string]float64, len(nets))
	for name, n := range nets {
		curRx[name] = n.rxBytes
		curTx[name] = n.txBytes
	}
	p.mu.Lock()
	prevNet, hasPrevNet := p.prevNet[cfg.ID]
	p.prevNet[cfg.ID] = promNetSample{at: now, rx: curRx, tx: curTx}
	p.mu.Unlock()
	dt := 0.0
	if hasPrevNet {
		dt = now.Sub(prevNet.at).Seconds()
	}

	netNames := make([]string, 0, len(nets))
	for name := range nets {
		netNames = append(netNames, name)
	}
	slices.Sort(netNames)

	extID := hostName
	var ports []store.LivePort
	var primaryMAC string
	var totalRxBps, totalTxBps int64

	for i, name := range netNames {
		n := nets[name]
		if primaryMAC == "" && n.mac != "" {
			primaryMAC = n.mac
		}
		up := n.up
		if !n.hasUp {
			up = strings.EqualFold(n.operState, "up")
		}
		state := "DOWN"
		if up {
			state = "UP"
			if n.mac != "" {
				// Prefer the MAC of an UP interface for Wake-on-LAN.
				primaryMAC = n.mac
			}
		}
		speedMbps := int(math.Round(n.speedBps / 1_000_000))
		if !up {
			speedMbps = 0
		}
		var rxBps, txBps int64
		if dt > 0.5 {
			if prevR, ok := prevNet.rx[name]; ok && n.rxBytes >= prevR {
				rxBps = int64(((n.rxBytes - prevR) * 8) / dt)
			}
			if prevT, ok := prevNet.tx[name]; ok && n.txBytes >= prevT {
				txBps = int64(((n.txBytes - prevT) * 8) / dt)
			}
		}
		if up {
			totalRxBps += rxBps
			totalTxBps += txBps
		}
		connector := "RJ45"
		if speedMbps >= 10000 {
			connector = "SFP+"
		}
		ports = append(ports, store.LivePort{
			IntegrationID:    cfg.ID,
			DeviceExternalID: extID,
			PortIdx:          i + 1,
			Name:             name,
			State:            state,
			SpeedMbps:        speedMbps,
			MaxSpeedMbps:     max(speedMbps, 1000),
			FullDuplex:       strings.EqualFold(n.duplex, "full"),
			Connector:        connector,
			RxBps:            rxBps,
			TxBps:            txBps,
		})
	}

	// Real mounted filesystems -> LivePool entries for storage bars in Device Inspector.
	mountKeys := make([]string, 0, len(fsByMount))
	for m := range fsByMount {
		mountKeys = append(mountKeys, m)
	}
	slices.Sort(mountKeys)
	var pools []store.LivePool
	for _, m := range mountKeys {
		f := fsByMount[m]
		if !f.hasSz || f.size <= 0 {
			continue
		}
		used := max(0.0, f.size-f.avail)
		healthy := true
		status := "ONLINE"
		if f.hasAv && f.size > 0 && used/f.size >= 0.95 {
			healthy = false
			status = "FULL"
		}
		label := f.mount
		if f.fstype != "" {
			label = fmt.Sprintf("%s (%s)", f.mount, f.fstype)
		}
		pools = append(pools, store.LivePool{
			IntegrationID: cfg.ID,
			PoolName:      label,
			Status:        status,
			Healthy:       healthy,
			UsedBytes:     int64(used),
			TotalBytes:    int64(f.size),
		})
	}

	ipAddr := ""
	if net.ParseIP(urlHost) != nil {
		ipAddr = urlHost
	}

	caps := []string{"prometheus_metrics"}
	if len(ports) > 0 {
		caps = append(caps, "interfaces")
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
				Kind:          "prometheus_host",
				ProductLine:   "server",
				MAC:           primaryMAC,
				IP:            ipAddr,
				State:         "online",
				Firmware:      kernelRel,
				UptimeSec:     uptimeSec,
				CPUPct:        math.Round(cpuPct*10) / 10,
				MemPct:        math.Round(memPct*10) / 10,
				TempC:         math.Round(tempC*10) / 10,
				UplinkRxBps:   totalRxBps,
				UplinkTxBps:   totalTxBps,
			},
		},
		Ports: ports,
		Pools: pools,
	}, nil
}

// ExecuteAction is read-only for Prometheus /metrics scrapers.
func (p *PrometheusProvider) ExecuteAction(_ context.Context, _ *http.Client, _ store.Integration, req ActionRequest) (ActionResult, error) {
	return ActionResult{Status: "error"}, fmt.Errorf("prometheus metrics integration is read-only (action %q not supported)", req.Action)
}

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func isVirtualInterface(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" || low == "lo" || low == "lo0" {
		return true
	}
	prefixes := []string{
		"docker", "br-", "veth", "virbr", "vnet", "tun", "tap", "wg", "tailscale",
		"zt", "cni", "flannel", "cali", "kube", "podman", "sit", "ip6tnl", "gre",
		"dummy", "ifb", "vmbr", "fwbr", "fwpr", "fwln",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

func isRealFilesystemMount(mount, fstype string) bool {
	if mount == "" {
		return false
	}
	ft := strings.ToLower(strings.TrimSpace(fstype))
	switch ft {
	case "ext2", "ext3", "ext4", "xfs", "btrfs", "zfs", "bcachefs", "f2fs", "ntfs", "ntfs3", "apfs", "ufs":
	default:
		return false
	}
	skipPrefixes := []string{"/boot", "/run", "/proc", "/sys", "/dev", "/snap", "/var/lib/docker", "/var/lib/containerd"}
	for _, p := range skipPrefixes {
		if mount == p || strings.HasPrefix(mount, p+"/") {
			return false
		}
	}
	return true
}

// parsePromText parses Prometheus 0.0.4 and OpenMetrics 1.0 text exposition formats.
func parsePromText(r io.Reader) ([]promSample, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 2*1024*1024)

	var out []promSample
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sample, ok := parsePromLine(line)
		if ok {
			out = append(out, sample)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func parsePromLine(line string) (promSample, bool) {
	// Metric name runs until '{' or whitespace.
	i := 0
	for i < len(line) && line[i] != '{' && line[i] != ' ' && line[i] != '\t' {
		i++
	}
	if i == 0 {
		return promSample{}, false
	}
	name := line[:i]
	var labels map[string]string

	if i < len(line) && line[i] == '{' {
		i++ // skip '{'
		labels = make(map[string]string)
		for i < len(line) {
			for i < len(line) && (line[i] == ' ' || line[i] == '\t' || line[i] == ',') {
				i++
			}
			if i < len(line) && line[i] == '}' {
				i++
				break
			}
			kStart := i
			for i < len(line) && line[i] != '=' && line[i] != '}' {
				i++
			}
			if i >= len(line) || line[i] != '=' {
				return promSample{}, false
			}
			key := strings.TrimSpace(line[kStart:i])
			i++ // skip '='
			for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
				i++
			}
			if i >= len(line) || line[i] != '"' {
				return promSample{}, false
			}
			i++ // skip opening '"'
			var vb strings.Builder
			closed := false
			for i < len(line) {
				ch := line[i]
				if ch == '\\' && i+1 < len(line) {
					i++
					switch line[i] {
					case 'n':
						vb.WriteByte('\n')
					case '"':
						vb.WriteByte('"')
					case '\\':
						vb.WriteByte('\\')
					default:
						vb.WriteByte('\\')
						vb.WriteByte(line[i])
					}
					i++
					continue
				}
				if ch == '"' {
					i++
					closed = true
					break
				}
				vb.WriteByte(ch)
				i++
			}
			if !closed {
				return promSample{}, false
			}
			labels[key] = vb.String()
		}
	}

	rest := strings.TrimSpace(line[i:])
	if rest == "" {
		return promSample{}, false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return promSample{}, false
	}
	val, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return promSample{}, false
	}
	return promSample{name: name, labels: labels, value: val}, true
}
