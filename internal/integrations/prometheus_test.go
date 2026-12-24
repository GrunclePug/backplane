package integrations

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

func TestPrometheusNodeExporterScrapeAndDeltas(t *testing.T) {
	var pollNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer prom-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		n := pollNum.Add(1)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		if n == 1 {
			_, _ = w.Write([]byte(`
# HELP node_uname_info Labeled system information
node_uname_info{nodename="game-node",sysname="Linux",release="6.12.11-amd64",machine="x86_64"} 1
node_os_info{pretty_name="Debian GNU/Linux 13 (trixie)",name="Debian"} 1
node_boot_time_seconds 1700000000
node_time_seconds 1700086400
node_cpu_seconds_total{cpu="0",mode="idle"} 800
node_cpu_seconds_total{cpu="0",mode="user"} 200
node_load1 0.4
node_memory_MemTotal_bytes 68719476736
node_memory_MemAvailable_bytes 34359738368
node_hwmon_sensor_label{chip="platform_coretemp_0",sensor="temp1",label="Package id 0"} 1
node_hwmon_temp_celsius{chip="platform_coretemp_0",sensor="temp1"} 61.5
node_hwmon_temp_celsius{chip="nvme_nvme0",sensor="temp1"} 42.0
node_disk_info{device="nvme0n1",model="PC SN810 NVMe WDC 512GB",path="pci-0000:02:00.0-nvme-1",rotational="0",serial="SN1234"} 1
node_disk_info{device="sda",model="ST8000VN004",path="pci-0000:00:17.0-ata-1",rotational="1",serial="HD9999"} 1
node_disk_info{device="loop0",rotational="0"} 1
node_nvme_info{device="nvme0",model="PC SN810 NVMe WDC 512GB",serial="SN1234",state="live"} 1
node_disk_size_bytes{device="sda"} 8000000000000
node_network_info{device="lo",address="00:00:00:00:00:00",operstate="unknown"} 1
node_network_info{device="docker0",address="02:42:ac:11:00:01",operstate="up"} 1
node_network_info{device="enp3s0",address="02:00:5e:aa:bb:cc",duplex="full",operstate="up"} 1
node_network_up{device="enp3s0"} 1
node_network_speed_bytes{device="enp3s0"} 1250000000
node_network_receive_bytes_total{device="enp3s0"} 1000000
node_network_transmit_bytes_total{device="enp3s0"} 500000
node_filesystem_size_bytes{device="/dev/nvme0n1p2",mountpoint="/",fstype="ext4"} 500000000000
node_filesystem_avail_bytes{device="/dev/nvme0n1p2",mountpoint="/",fstype="ext4"} 250000000000
node_filesystem_size_bytes{mountpoint="/run",fstype="tmpfs"} 1000000
node_filesystem_avail_bytes{mountpoint="/run",fstype="tmpfs"} 900000
node_filesystem_size_bytes{mountpoint="/boot/efi",fstype="vfat"} 512000000
node_filesystem_avail_bytes{mountpoint="/boot/efi",fstype="vfat"} 400000000
`))
			return
		}
		// Second poll: +100s total CPU, +75s idle => 25.0% CPU; +1,000,000 Rx bytes, +250,000 Tx bytes.
		_, _ = w.Write([]byte(`
node_uname_info{nodename="game-node",sysname="Linux",release="6.12.11-amd64",machine="x86_64"} 1
node_os_info{pretty_name="Debian GNU/Linux 13 (trixie)"} 1
node_boot_time_seconds 1700000000
node_time_seconds 1700086410
node_cpu_seconds_total{cpu="0",mode="idle"} 875
node_cpu_seconds_total{cpu="0",mode="user"} 225
node_memory_MemTotal_bytes 68719476736
node_memory_MemAvailable_bytes 34359738368
node_hwmon_temp_celsius{chip="platform_coretemp_0",sensor="temp1"} 62.0
node_network_info{device="enp3s0",address="02:00:5e:aa:bb:cc",duplex="full",operstate="up"} 1
node_network_up{device="enp3s0"} 1
node_network_speed_bytes{device="enp3s0"} 1250000000
node_network_receive_bytes_total{device="enp3s0"} 2000000
node_network_transmit_bytes_total{device="enp3s0"} 750000
node_filesystem_size_bytes{mountpoint="/",fstype="ext4"} 500000000000
node_filesystem_avail_bytes{mountpoint="/",fstype="ext4"} 250000000000
`))
	}))
	defer srv.Close()

	p := newPrometheusProvider()
	cfg := store.Integration{
		ID:      41,
		SiteID:  1,
		Kind:    "prometheus",
		BaseURL: srv.URL, // auto-appends /metrics
		APIKey:  "prom-secret",
	}

	snap1, err := p.Poll(context.Background(), srv.Client(), cfg, nil)
	if err != nil {
		t.Fatalf("first scrape failed: %v", err)
	}
	if len(snap1.Devices) != 1 {
		t.Fatalf("expected 1 host, got %d", len(snap1.Devices))
	}
	d := snap1.Devices[0]
	if d.Name != "game-node" || d.Model != "Debian GNU/Linux 13 (trixie)" || d.Firmware != "6.12.11-amd64" {
		t.Fatalf("unexpected device identity: %+v", d)
	}
	if d.UptimeSec != 86400 || math.Abs(d.MemPct-50.0) > 0.2 || math.Abs(d.TempC-61.5) > 0.1 {
		t.Fatalf("unexpected telemetry: uptime=%d mem=%.1f temp=%.1f", d.UptimeSec, d.MemPct, d.TempC)
	}
	if d.MAC != "02:00:5e:aa:bb:cc" {
		t.Fatalf("expected physical NIC MAC captured for WoL, got %q", d.MAC)
	}
	if len(snap1.Ports) != 1 || snap1.Ports[0].Name != "enp3s0" || snap1.Ports[0].SpeedMbps != 10000 || snap1.Ports[0].Connector != "SFP+" {
		t.Fatalf("expected only physical enp3s0 10G port, got %+v", snap1.Ports)
	}
	if len(snap1.Pools) != 1 || snap1.Pools[0].PoolName != "/ (ext4)" || snap1.Pools[0].TotalBytes != 500000000000 {
		t.Fatalf("expected only real root filesystem pool, got %+v", snap1.Pools)
	}
	if len(snap1.Drives) != 2 {
		t.Fatalf("expected 2 physical drives (nvme0n1 + sda, excluding loop0), got %+v", snap1.Drives)
	}
	if snap1.Drives[0].Name != "nvme0n1" || snap1.Drives[0].DriveType != "nvme" || snap1.Drives[0].SizeBytes != 500000000000 || math.Abs(snap1.Drives[0].TempC-42.0) > 0.1 || snap1.Drives[0].Health != "healthy" {
		t.Fatalf("unexpected NVMe drive: %+v", snap1.Drives[0])
	}
	if snap1.Drives[1].Name != "sda" || snap1.Drives[1].DriveType != "hdd" || snap1.Drives[1].SizeBytes != 8000000000000 || snap1.Drives[1].Interface != "SATA" {
		t.Fatalf("unexpected HDD drive: %+v", snap1.Drives[1])
	}

	// Shift previous net sample back 2 seconds so dt > 0.5 for deterministic bps check.
	p.mu.Lock()
	prev := p.prevNet[cfg.ID]
	prev.at = time.Now().Add(-2 * time.Second)
	p.prevNet[cfg.ID] = prev
	p.mu.Unlock()

	snap2, err := p.Poll(context.Background(), srv.Client(), cfg, nil)
	if err != nil {
		t.Fatalf("second scrape failed: %v", err)
	}
	if math.Abs(snap2.Devices[0].CPUPct-25.0) > 0.2 {
		t.Fatalf("expected 25.0%% CPU delta on poll 2, got %.1f%%", snap2.Devices[0].CPUPct)
	}
	if snap2.Ports[0].RxBps <= 0 || snap2.Ports[0].TxBps <= 0 || snap2.Devices[0].UplinkRxBps <= 0 {
		t.Fatalf("expected positive Rx/Tx bps delta on poll 2, got port=%+v dev=%+v", snap2.Ports[0], snap2.Devices[0])
	}
}

func TestPrometheusTelegrafBasicAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, pw, ok := r.BasicAuth()
		if !ok || u != "metrics" || pw != "pass123" {
			http.Error(w, "forbidden", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("cpu_usage_idle{cpu=\"cpu-total\"} 82.5\nmem_used_percent 41.2\n"))
	}))
	defer srv.Close()

	p := newPrometheusProvider()
	snap, err := p.Poll(context.Background(), srv.Client(), store.Integration{
		ID:       42,
		SiteID:   1,
		Kind:     "prometheus",
		BaseURL:  srv.URL + "/metrics",
		SiteRef:  "telegraf-box",
		Username: "metrics",
		APIKey:   "pass123",
	}, nil)
	if err != nil {
		t.Fatalf("telegraf scrape failed: %v", err)
	}
	d := snap.Devices[0]
	if d.Name != "telegraf-box" || math.Abs(d.CPUPct-17.5) > 0.2 || math.Abs(d.MemPct-41.2) > 0.2 {
		t.Fatalf("unexpected telegraf telemetry: %+v", d)
	}
}

func TestPrometheusErrorsHideSignIn(t *testing.T) {
	refused := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nothing at "+r.URL.String(), http.StatusNotFound)
	}))
	defer refused.Close()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	for _, base := range []string{refused.URL, gone.URL, "http://127.0.0.1:bad"} {
		_, err := newPrometheusProvider().Poll(t.Context(), nil, store.Integration{
			Name: "nas", BaseURL: strings.Replace(base, "://", "://user:s3cret@", 1) + "/metrics?key=s3cret",
		}, nil)
		if err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: error = %v, want one without the sign-in and the key", base, err)
		}
	}
}
