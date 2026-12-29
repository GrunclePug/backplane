package integrations

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

func TestUniFiV1PaginationSFPPlusPartialErrorsAndClassicEnrichment(t *testing.T) {
	var poeCycled, restarted bool
	var sawDevicePage2 bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate a self-hosted UniFi Network server: /proxy/network/integration/v1 returns 404,
		// while /integration/v1 serves official v1 API.
		if strings.HasPrefix(r.URL.Path, "/proxy/network/integration/v1") {
			http.NotFound(w, r)
			return
		}

		// Classic local controller login + enrichment endpoints.
		if r.Method == http.MethodPost && r.URL.Path == "/api/auth/login" {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/login" {
			http.SetCookie(w, &http.Cookie{Name: "unifises", Value: "test-session"})
			w.Header().Set("X-Csrf-Token", "csrf-123")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"meta":{"rc":"ok"}}`))
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/s/default/stat/device" {
			c, err := r.Cookie("unifises")
			if err != nil || c.Value != "test-session" {
				http.Error(w, "missing cookie", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"mac":"02:00:5e:00:00:01","port_table":[{"port_idx":1,"name":"AP Office U7","poe_power":"13.6","tx_bytes-r":125000,"rx_bytes-r":250000}]}]}`))
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/s/default/stat/sta" {
			_, _ = w.Write([]byte(`{"data":[{"mac":"02:00:5e:00:00:21","hostname":"ap-office","name":"AP Office","ip":"192.0.2.21","sw_mac":"02:00:5e:00:00:01","sw_port":1,"vlan":10,"is_wired":true},{"mac":"02:00:5e:00:00:22","hostname":"phone-1","name":"Phone","ip":"192.0.2.22","sw_mac":"02:00:5e:00:00:01","sw_port":1,"vlan":10,"is_wired":true}]}`))
			return
		}

		// Official UniFi v1 API checks.
		if r.Header.Get("X-API-Key") != "test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if limStr := r.URL.Query().Get("limit"); limStr != "" {
			if lim, err := strconv.Atoi(limStr); err == nil && lim > 200 {
				http.Error(w, "limit exceeds 200", http.StatusBadRequest)
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/integration/v1/sites":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[{"id":"11111111-2222-3333-4444-555555555555","internalReference":"default","name":"Default"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/integration/v1/sites/11111111-2222-3333-4444-555555555555/devices":
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			if offset == 0 {
				// Return a full page of 200 items when testing pagination? Simulate with totalCount=2 and check offset=0 + 1 if <200 stops,
				// OR test exact 200-item page 1 + 1-item page 2!
				items := make([]unifiDeviceSummary, 0, 200)
				items = append(items, unifiDeviceSummary{
					ID: "dev-1", Name: "sw-main", Model: "USW Pro Max 24 PoE",
					MACAddress: "02:00:5e:00:00:01", IPAddress: "192.0.2.2", State: "ONLINE", FirmwareVersion: "7.1.26",
				})
				for i := 2; i <= 200; i++ {
					items = append(items, unifiDeviceSummary{
						ID: fmt.Sprintf("dev-%d", i), Name: fmt.Sprintf("ap-%03d", i), Model: "U7 Pro",
						MACAddress: fmt.Sprintf("02:00:5e:01:%02x:%02x", i/256, i%256), IPAddress: "192.0.2.99", State: "ONLINE",
					})
				}
				_ = json.NewEncoder(w).Encode(unifiPageResp[unifiDeviceSummary]{
					Offset: 0, Limit: 200, Count: 200, TotalCount: 201, Data: items,
				})
				return
			}
			sawDevicePage2 = true
			_ = json.NewEncoder(w).Encode(unifiPageResp[unifiDeviceSummary]{
				Offset: 200, Limit: 200, Count: 1, TotalCount: 201,
				Data: []unifiDeviceSummary{{
					ID: "dev-fail", Name: "sw-flaky", Model: "USW Lite", MACAddress: "02:00:5e:00:00:99", IPAddress: "192.0.2.9", State: "ONLINE",
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/integration/v1/sites/11111111-2222-3333-4444-555555555555/devices/dev-1":
			// Real v1 response: SFPPLUS connector enum, NO powerWatts field!
			_, _ = w.Write([]byte(`{"id":"dev-1","uplink":{"deviceId":"dev-0"},"interfaces":{"ports":[
				{"idx":1,"state":"UP","connector":"RJ45","speedMbps":2500,"maxSpeedMbps":2500,"poe":{"standard":"802.3at","enabled":true,"state":"UP"}},
				{"idx":25,"state":"UP","connector":"SFPPLUS","speedMbps":10000,"maxSpeedMbps":10000}
			]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/integration/v1/sites/11111111-2222-3333-4444-555555555555/devices/dev-fail":
			http.Error(w, "device busy", http.StatusServiceUnavailable)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/statistics/latest"):
			_, _ = w.Write([]byte(`{"uptimeSec":86400,"cpuUtilizationPct":18.5,"memoryUtilizationPct":42.1,"uplink":{"txRateBps":5000000,"rxRateBps":12000000}}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/integration/v1/sites/11111111-2222-3333-4444-555555555555/devices/dev-"):
			_, _ = w.Write([]byte(`{"id":"other","interfaces":{"ports":[]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/integration/v1/sites/11111111-2222-3333-4444-555555555555/clients":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[{"id":"cli-1","name":"ap-office","type":"WIRED","macAddress":"02:00:5e:00:00:21","ipAddress":"192.0.2.21"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/integration/v1/sites/11111111-2222-3333-4444-555555555555/devices/dev-1/interfaces/ports/1/actions":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["action"] == "POWER_CYCLE" {
				poeCycled = true
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/integration/v1/sites/11111111-2222-3333-4444-555555555555/devices/dev-1/actions":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["action"] == "RESTART" {
				restarted = true
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	prov := &UniFiProvider{}
	client := newHTTPClient(true, 10*time.Second)

	// 1. V1-only poll (using SiteRef="default" internalReference resolution, NO local classic creds):
	prev := &IntegrationSnapshot{
		PortsByDev: map[string]map[int]store.LivePort{
			"dev-fail": {1: {DeviceExternalID: "dev-fail", PortIdx: 1, Name: "Cached Port 1", State: "UP"}},
		},
		Links: []store.DiscoveredLink{{DeviceAExtID: "dev-fail", DeviceBExtID: "dev-1", Source: "uplink"}},
	}
	cfgV1 := store.Integration{ID: 1, SiteID: 1, Kind: "unifi", BaseURL: srv.URL, SiteRef: "default", APIKey: "test-key"}
	snap, err := prov.Poll(context.Background(), client, cfgV1, prev)
	if err != nil {
		t.Fatalf("unifi v1 poll: %v", err)
	}
	uplinks := map[string]string{}
	for _, lk := range snap.Links {
		uplinks[lk.DeviceAExtID] = lk.DeviceBExtID
	}
	if want := map[string]string{"dev-1": "dev-0", "dev-fail": "dev-1"}; !maps.Equal(uplinks, want) {
		t.Errorf("uplinks = %v, want %v", uplinks, want)
	}
	if !sawDevicePage2 || len(snap.Devices) != 201 {
		t.Fatalf("expected 201 paginated devices (sawPage2=%v), got %d", sawDevicePage2, len(snap.Devices))
	}
	if len(snap.PartialErrors) == 0 {
		t.Fatal("expected partial error recorded for dev-fail 503")
	}

	// Verify SFPPLUS normalized to SFP+, PoEWattsKnown=false when v1 omits powerWatts, and cached port retained for dev-fail!
	var p1, p25, pCached *store.LivePort
	for i := range snap.Ports {
		p := &snap.Ports[i]
		if p.DeviceExternalID == "dev-1" && p.PortIdx == 1 {
			p1 = p
		}
		if p.DeviceExternalID == "dev-1" && p.PortIdx == 25 {
			p25 = p
		}
		if p.DeviceExternalID == "dev-fail" && p.PortIdx == 1 {
			pCached = p
		}
	}
	if p1 == nil || !p1.PoEActive || p1.PoEWattsKnown {
		t.Fatalf("expected v1 port 1 PoEActive=true, PoEWattsKnown=false, got %+v", p1)
	}
	if p25 == nil || p25.Connector != "SFP+" {
		t.Fatalf("expected SFPPLUS normalized to SFP+, got %+v", p25)
	}
	if pCached == nil || pCached.Name != "Cached Port 1" {
		t.Fatalf("expected retained previous port on partial detail failure, got %+v", pCached)
	}

	// 2. Classic local enrichment when LocalUsername + LocalPassword are explicitly configured:
	cfgClassic := cfgV1
	cfgClassic.LocalUsername = "admin"
	cfgClassic.LocalPassword = "local-pass"
	snapEnriched, err := prov.Poll(context.Background(), client, cfgClassic, nil)
	if err != nil {
		t.Fatalf("unifi enriched poll: %v", err)
	}
	var ep1 *store.LivePort
	for i := range snapEnriched.Ports {
		if snapEnriched.Ports[i].DeviceExternalID == "dev-1" && snapEnriched.Ports[i].PortIdx == 1 {
			ep1 = &snapEnriched.Ports[i]
			break
		}
	}
	if ep1 == nil || !ep1.PoEWattsKnown || ep1.PoEPowerW != 13.6 || len(ep1.ConnectedClients) != 2 || ep1.Name != "AP Office U7" {
		t.Fatalf("expected classic enrichment to populate PoE watts, custom name, and 2 wired clients, got %+v", ep1)
	}

	// 3. Actions work against self-hosted base URL too.
	if res, err := prov.ExecuteAction(context.Background(), client, cfgV1, ActionRequest{Action: "power_cycle_port", ExternalID: "dev-1", PortIdx: 1}); err != nil || res.Status != "ok" {
		t.Fatalf("power cycle: res=%+v err=%v", res, err)
	}
	if res, err := prov.ExecuteAction(context.Background(), client, cfgV1, ActionRequest{Action: "restart_device", ExternalID: "dev-1"}); err != nil || res.Status != "ok" {
		t.Fatalf("restart: res=%+v err=%v", res, err)
	}
	if !poeCycled || !restarted {
		t.Fatalf("expected poeCycled=true and restarted=true, got %v/%v", poeCycled, restarted)
	}
}

func TestCrossHostRedirectBlocksCredentialLeak(t *testing.T) {
	var leaked atomic.Bool
	otherHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "" || r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer otherHost.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherHost.URL+"/stolen", http.StatusFound)
	}))
	defer redirector.Close()

	client := newHTTPClient(true, 5*time.Second)
	prov := &UniFiProvider{}
	_, err := prov.Poll(context.Background(), client, store.Integration{ID: 1, Kind: "unifi", BaseURL: redirector.URL, APIKey: "secret-key"}, nil)
	if err == nil {
		t.Fatal("expected error refusing cross-host redirect")
	}
	if leaked.Load() {
		t.Fatal("X-API-Key leaked to cross-host redirect destination!")
	}
}

func TestProxmoxClusterResourcesFlexVMIDGuestIPsAndUPIDPolling(t *testing.T) {
	var taskPolls atomic.Int32
	pveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "PVEAPIToken=root@pam!bp=secret") {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api2/json/cluster/resources":
			if r.URL.RawQuery != "" {
				http.Error(w, "Proxmox /cluster/resources rejects comma-separated type params", http.StatusBadRequest)
				return
			}
			// Real Proxmox VE 9 shape: includes template=1 (must skip) and string vmid "102" for LXC!
			_, _ = w.Write([]byte(`{"data":[
				{"type":"node","node":"proxima","status":"online","cpu":0.25,"mem":8000,"maxmem":16000,"uptime":5000},
				{"type":"qemu","node":"proxima","vmid":101,"name":"apps","status":"running","template":0,"cpu":0.12,"mem":2000,"maxmem":4000,"uptime":3000},
				{"type":"lxc","node":"proxima","vmid":"102","name":"dns","status":"running","template":0,"cpu":0.03,"mem":500,"maxmem":1024,"uptime":2000},
				{"type":"qemu","node":"proxima","vmid":9000,"name":"ubuntu-template","status":"stopped","template":1}
			]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes/proxima/network":
			_, _ = w.Write([]byte(`{"data":[
				{"iface":"lo","type":"loopback","active":1},
				{"iface":"eno1","type":"eth","active":1,"speed":1000},
				{"iface":"enp2s0f0","type":"eth","active":1,"speed":10000,"comments":"10G SFP+ trunk"},
				{"iface":"vmbr0","type":"bridge","active":1,"cidr":"192.0.2.20/24","bridge_ports":"eno1"}
			]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes/proxima/disks/list":
			_, _ = w.Write([]byte(`{"data":[
				{"devpath":"/dev/nvme0n1","type":"nvme","model":"Samsung 990 PRO","serial":"S1","size":2000398934016,"health":"PASSED","rpm":0,"used":"ZFS"},
				{"devpath":"/dev/sda","type":"ssd","model":"Crucial MX500","serial":"S2","size":1000204886016,"health":"PASSED","rpm":"N/A","used":"LVM"},
				{"devpath":"/dev/sdb","type":"hdd","model":"WD Red Plus","serial":"S3","size":8001563222016,"health":"PASSED","rpm":5400,"used":"ZFS"}
			]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes/proxima/lxc/102/interfaces":
			_, _ = w.Write([]byte(`{"data":[{"name":"lo","inet":"127.0.0.1/8"},{"name":"eth0","inet":"192.0.2.53/24"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes/proxima/qemu/101/agent/network-get-interfaces":
			_, _ = w.Write([]byte(`{"data":{"result":[{"name":"eth0","ip-addresses":[{"ip-address-type":"ipv4","ip-address":"192.0.2.30"}]}]}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api2/json/nodes/proxima/qemu/101/status/reboot":
			_, _ = w.Write([]byte(`{"data":"UPID:proxima:001:reboot"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes/proxima/tasks/UPID:proxima:001:reboot/status":
			if taskPolls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"data":{"status":"running"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"status":"stopped","exitstatus":"OK"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api2/json/nodes/proxima/qemu/101/status/stop":
			_, _ = w.Write([]byte(`{"data":"UPID:proxima:002:fail"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes/proxima/tasks/UPID:proxima:002:fail/status":
			_, _ = w.Write([]byte(`{"data":{"status":"stopped","exitstatus":"lock timeout"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pveSrv.Close()

	pve := &ProxmoxProvider{}
	client := newHTTPClient(true, 10*time.Second)
	pveCfg := store.Integration{ID: 2, SiteID: 1, Kind: "proxmox", BaseURL: pveSrv.URL, Username: "root@pam!bp", APIKey: "secret"}

	snap, err := pve.Poll(context.Background(), client, pveCfg, nil)
	if err != nil {
		t.Fatalf("proxmox poll: %v", err)
	}
	if len(snap.Devices) != 1 || snap.Devices[0].ExternalID != "proxima" {
		t.Fatalf("unexpected proxmox nodes: %+v", snap.Devices)
	}
	if len(snap.Guests) != 2 {
		t.Fatalf("expected 2 non-template guests, got %+v", snap.Guests)
	}
	ipByVMID := map[int]string{}
	for _, g := range snap.Guests {
		ipByVMID[g.VMID] = g.IP
	}
	if ipByVMID[101] != "192.0.2.30" || ipByVMID[102] != "192.0.2.53" {
		t.Fatalf("expected guest IPs discovered for both QEMU and LXC, got %+v", ipByVMID)
	}
	if len(snap.Ports) != 2 || snap.Ports[0].Name != "eno1" || snap.Ports[0].Connector != "RJ45" || snap.Ports[1].Name != "enp2s0f0" || snap.Ports[1].Connector != "SFP+" {
		t.Fatalf("expected 2 Proxmox physical NICs (RJ45 + SFP+), got %+v", snap.Ports)
	}
	if len(snap.Drives) != 3 || snap.Drives[0].DriveType != "nvme" || snap.Drives[1].DriveType != "ssd" || snap.Drives[2].DriveType != "hdd" || snap.Drives[2].RPM != 5400 {
		t.Fatalf("expected 3 Proxmox physical drives (nvme + ssd + hdd), got %+v", snap.Drives)
	}

	// UPID polling succeeds after running -> stopped/OK transition.
	res, err := pve.ExecuteAction(context.Background(), client, pveCfg, ActionRequest{
		Action: "vm_reboot", ExternalID: "proxima", GuestType: "qemu", VMID: 101,
	})
	if err != nil || res.Status != "ok" || res.TaskID != "UPID:proxima:001:reboot" {
		t.Fatalf("expected UPID poll ok, got res=%+v err=%v", res, err)
	}

	// UPID polling surfaces non-OK exitstatus as an error!
	resFail, err := pve.ExecuteAction(context.Background(), client, pveCfg, ActionRequest{
		Action: "vm_stop", ExternalID: "proxima", GuestType: "qemu", VMID: 101,
	})
	if err == nil || resFail.Status != "error" {
		t.Fatalf("expected UPID failure error, got res=%+v err=%v", resFail, err)
	}
}

func TestTrueNASWebSocketJSONRPCAndPlaintextRefusal(t *testing.T) {
	tn := &TrueNASProvider{}

	// 1. Plain http:// or ws:// MUST be refused before sending API keys!
	for _, badURL := range []string{"http://192.0.2.10", "ws://192.0.2.10/api/current"} {
		if _, err := tn.Poll(context.Background(), nil, store.Integration{
			ID: 3, Kind: "truenas", BaseURL: badURL, APIKey: "tn-key",
		}, nil); err == nil || !strings.Contains(err.Error(), "https:// or wss://") {
			t.Fatalf("expected plaintext URL %q rejected, got %v", badURL, err)
		}
	}

	// 2. Real TLS RFC 6455 WebSocket JSON-RPC 2.0 server testing:
	//    - masked client frame verification
	//    - server Ping -> client Pong reply
	//    - fragmented 2-frame (FIN=0 + continuation) response reassembly
	//    - auth.login_ex (API_KEY_PLAIN) when Username set, auth.login_with_api_key when Username blank
	var sawPong atomic.Bool
	var authMethod, apps atomic.Value
	tnSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/current" {
			http.NotFound(w, r)
			return
		}
		key := r.Header.Get("Sec-WebSocket-Key")
		if key == "" {
			http.Error(w, "missing ws key", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		sum := sha1.Sum([]byte(key + wsGUID))
		accept := base64.StdEncoding.EncodeToString(sum[:])
		_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		_ = rw.Flush()

		for {
			op, data, err := readServerWSFrame(rw.Reader)
			if err != nil {
				return
			}
			if op == wsOpClose {
				return
			}
			if op == wsOpPong {
				sawPong.Store(true)
				continue
			}
			var req struct {
				ID     int             `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(data, &req); err != nil {
				return
			}
			var respJSON string
			switch req.Method {
			case "auth.login_ex":
				authMethod.Store("auth.login_ex")
				respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"response_type":"SUCCESS"}}`, req.ID)
			case "auth.login_with_api_key":
				authMethod.Store("auth.login_with_api_key")
				respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":true}`, req.ID)
			case "system.info":
				// Send a Ping frame right before a fragmented response to test interleaved control frames + reassembly!
				_ = writeServerWSFrame(rw.Writer, true, wsOpPing, []byte("hb"))
				_ = rw.Flush()
				full := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"hostname":"nas-01","version":"TrueNAS-25.10.7","uptime_seconds":10000,"physmem":68719476736,"cores":8,"loadavg":[1.6,1.2,1.0]}}`, req.ID)
				mid := len(full) / 2
				_ = writeServerWSFrame(rw.Writer, false, wsOpText, []byte(full[:mid]))
				_ = writeServerWSFrame(rw.Writer, true, wsOpContinuation, []byte(full[mid:]))
				_ = rw.Flush()
				continue
			case "pool.query":
				respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":[
					{"name":"tank","status":"ONLINE","status_detail":null,"healthy":true,"allocated":1000,"size":4000},
					{"name":"apps","status":"ONLINE","status_detail":"One or more devices has experienced an error resulting in data corruption.","healthy":false,"allocated":10,"size":40}]}`, req.ID)
			case "alert.list":
				respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":[
					{"uuid":"a1","klass":"SMART","level":"CRITICAL","dismissed":false,"formatted":"Device: /dev/sda,<br> 3 unreadable &amp; pending sectors"},
					{"uuid":"a2","klass":"VolumeStatus","level":"CRITICAL","dismissed":false,"formatted":"Pool apps state is ONLINE"},
					{"uuid":"a3","klass":"HasUpdate","level":"INFO","dismissed":false,"formatted":"An update is available"},
					{"uuid":"a4","klass":"CertificateIsExpiring","level":"WARNING","dismissed":true,"formatted":"Certificate expires"}]}`, req.ID)
			case "disk.query":
				respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":[
					{"name":"nvme0n1","type":"SSD","bus":"NVME","subsystem":"nvme","size":1000204886016,"model":"WD SN700","serial":"N1","rotationrate":null,"pool":"boot-pool"},
					{"name":"sda","type":"HDD","bus":"SATA","subsystem":"scsi","size":16000900661248,"model":"ST16000NM001G","serial":"H1","rotationrate":7200,"pool":"tank"},
					{"name":"sdb","type":"HDD","bus":"SATA","subsystem":"scsi","size":16000900661248,"model":"ST16000NM001G","serial":"H2","rotationrate":7200,"pool":"tank"}
				]}`, req.ID)
			case "interface.query":
				respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":[
					{"id":"enp4s0","name":"enp4s0","type":"PHYSICAL","state":{"link_state":"LINK_STATE_UP","link_address":"02:00:5e:10:aa:01","active_media_subtype":"2500Base-T","supported_media":["1000baseT","2500Base-T"],"aliases":[{"type":"INET","address":"192.0.2.10"}]}},
					{"id":"ix0","name":"ix0","type":"PHYSICAL","state":{"link_state":"LINK_STATE_DOWN","link_address":"02:00:5e:10:aa:02","active_media_subtype":"","supported_media":["1000baseT","10Gbase-SR","10Gbase-Twinax"]}},
					{"id":"br0","name":"br0","type":"BRIDGE","state":{"link_state":"LINK_STATE_UP"}}
				]}`, req.ID)
			case "app.query":
				switch apps.Load() {
				case "gone":
					return
				case "RUNNING", "UNCONFIGURED", "STOPPED":
					respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":[]}`, req.ID)
				case "flood":
					app := `{"name":"a","state":"STOPPED"}`
					respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":[%s]}`, req.ID, app+strings.Repeat(","+app, maxContainers))
				case "refused":
					respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32001,"message":"Method call error","data":{"error":13,"errname":"EACCES","reason":"Not authorized"}}}`, req.ID)
				case "broken":
					respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32001,"message":"Method call error","data":{"error":14,"errname":"EFAULT","reason":"Docker is not running"}}}`, req.ID)
				default:
					respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":[
						{"name":"photos","state":"CRASHED","active_workloads":{"container_details":[
							{"service_name":"server","image":"example/photos:2","state":"running","port_config":[
								{"container_port":3001,"protocol":"tcp","host_ports":[{"host_port":2283,"host_ip":"0.0.0.0"},{"host_port":2283,"host_ip":"::"}]}]},
							{"service_name":"db","image":"postgres:18","state":"crashed","port_config":[]}]}},
						{"name":"wiki","state":"STOPPED","active_workloads":{"container_details":[]}}]}`, req.ID)
				}
			case "docker.status":
				respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"status":%q,"description":""}}`, req.ID, apps.Load())
			default:
				respJSON = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32601,"message":"Method not found"}}`, req.ID)
			}
			_ = writeServerWSFrame(rw.Writer, true, wsOpText, []byte(respJSON))
			_ = rw.Flush()
		}
	}))
	defer tnSrv.Close()

	// Test with Username -> uses auth.login_ex (API_KEY_PLAIN).
	snap, err := tn.Poll(context.Background(), nil, store.Integration{
		ID: 3, SiteID: 1, Kind: "truenas", BaseURL: tnSrv.URL, Username: "admin", APIKey: "1-secret", InsecureTLS: true,
	}, nil)
	if err != nil {
		t.Fatalf("truenas wss poll with username: %v", err)
	}
	if authMethod.Load() != "auth.login_ex" {
		t.Fatalf("expected auth.login_ex, got %v", authMethod.Load())
	}
	if !sawPong.Load() {
		t.Fatal("expected client to respond to server Ping with Pong")
	}
	if len(snap.Devices) != 1 || snap.Devices[0].ExternalID != "nas-01" || snap.Devices[0].CPUPct != 20.0 {
		t.Fatalf("unexpected truenas device: %+v", snap.Devices)
	}
	if len(snap.Pools) != 2 || !snap.Pools[0].OK() || snap.Pools[1].OK() || snap.Pools[1].Label() != "ERRORS" || !strings.Contains(snap.Pools[1].Detail, "data corruption") {
		t.Fatalf("unexpected truenas pools: %+v", snap.Pools)
	}
	if want := []store.LiveAlert{{ID: "a1", Severity: "critical", Text: "Device: /dev/sda, 3 unreadable & pending sectors"}}; !slices.Equal(snap.Alerts, want) {
		t.Fatalf("truenas alerts = %+v, want %+v", snap.Alerts, want)
	}
	if len(snap.Drives) != 3 || snap.Drives[0].DriveType != "nvme" || snap.Drives[1].DriveType != "hdd" || snap.Drives[1].RPM != 7200 || snap.Drives[1].Pool != "tank" {
		t.Fatalf("expected 3 TrueNAS drives (1 nvme + 2 hdd), got %+v", snap.Drives)
	}
	if len(snap.Ports) != 2 || snap.Ports[0].Name != "enp4s0" || snap.Ports[0].Connector != "RJ45" || snap.Ports[0].MaxSpeedMbps != 2500 ||
		snap.Ports[1].Name != "ix0" || snap.Ports[1].Connector != "SFP+" || snap.Ports[1].MaxSpeedMbps != 10000 {
		t.Fatalf("expected 2 TrueNAS physical NICs (2.5G RJ45 + 10G SFP+ via supported_media), got %+v", snap.Ports)
	}
	if snap.Devices[0].MAC != "02:00:5e:10:aa:01" || snap.Devices[0].IP != "192.0.2.10" {
		t.Fatalf("expected TrueNAS MAC & IP populated from interface.query, got %+v", snap.Devices[0])
	}
	wantContainers := []store.LiveContainer{
		{DeviceExternalID: "nas-01", Name: "server", Project: "photos", Image: "example/photos:2", State: "running", Ports: []string{"2283 → 3001"}},
		{DeviceExternalID: "nas-01", Name: "db", Project: "photos", Image: "postgres:18", State: "crashed", Ports: []string{}},
		{DeviceExternalID: "nas-01", Name: "wiki", Project: "wiki", State: "exited"},
	}
	if !reflect.DeepEqual(snap.Containers, wantContainers) {
		t.Fatalf("containers = %+v, want %+v", snap.Containers, wantContainers)
	}

	// A key that may not see apps gets none. When they can't be read, the last ones stay as history.
	live := NewLiveStore()
	_, prev := live.ReplaceSuccess(3, 1, snap)
	for _, tt := range []struct {
		mode              string
		containers, fault int
	}{{"refused", 0, 0}, {"broken", 3, 1}, {"gone", 3, 1}, {"RUNNING", 0, 0}, {"UNCONFIGURED", 0, 0}, {"STOPPED", 3, 1}, {"flood", 3, 1}} {
		apps.Store(tt.mode)
		got, err := tn.Poll(context.Background(), nil, store.Integration{
			ID: 3, SiteID: 1, Kind: "truenas", BaseURL: tnSrv.URL, APIKey: "1-secret", InsecureTLS: true,
		}, &prev)
		if err != nil || len(got.Containers) != tt.containers || len(got.PartialErrors) != tt.fault || len(got.Pools) != 2 {
			t.Fatalf("apps %s: %v, containers %+v, partial errors %q, %d pools", tt.mode, err, got.Containers, got.PartialErrors, len(got.Pools))
		}
		_, next := live.ReplaceSuccess(3, 1, got)
		for _, c := range next.Containers["nas-01"] {
			if c.ShownState() != "stale" {
				t.Fatalf("apps %s: %+v passes for current", tt.mode, c)
			}
		}
	}

	// Test without Username -> uses auth.login_with_api_key.
	if _, err := tn.Poll(context.Background(), nil, store.Integration{
		ID: 3, SiteID: 1, Kind: "truenas", BaseURL: tnSrv.URL, APIKey: "1-secret", InsecureTLS: true,
	}, nil); err != nil {
		t.Fatalf("truenas wss poll api_key fallback: %v", err)
	}
	if authMethod.Load() != "auth.login_with_api_key" {
		t.Fatalf("expected auth.login_with_api_key, got %v", authMethod.Load())
	}
}

func readServerWSFrame(r *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	op := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	if !masked {
		return 0, nil, fmt.Errorf("client frame was not masked (RFC 6455 violation)")
	}
	n := uint64(hdr[1] & 0x7f)
	if n == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	} else if n == 127 {
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if _, err := io.ReadFull(r, mask[:]); err != nil {
		return 0, nil, err
	}
	payload := make([]byte, int(n))
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return op, payload, nil
}

func writeServerWSFrame(w *bufio.Writer, fin bool, op byte, payload []byte) error {
	b0 := op & 0x0f
	if fin {
		b0 |= 0x80
	}
	_ = w.WriteByte(b0)
	n := len(payload)
	switch {
	case n < 126:
		_ = w.WriteByte(byte(n))
	case n <= 65535:
		_ = w.WriteByte(126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		_, _ = w.Write(ext[:])
	default:
		_ = w.WriteByte(127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		_, _ = w.Write(ext[:])
	}
	_, err := w.Write(payload)
	return err
}

func TestManagerLiveStoreAuditIntentAndDemoActions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mgr.db")
	storetest.Create(t, path)
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.SeedBuiltins(ctx)
	sites, _ := st.ListSites(ctx)
	it, err := st.CreateIntegration(ctx, store.Integration{
		SiteID: sites[0].ID, Name: "Demo", Kind: "demo", BaseURL: "sim://local", Enabled: true, PollIntervalSec: 15,
	})
	if err != nil {
		t.Fatalf("create demo int: %v", err)
	}

	live := NewLiveStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := NewManager(st, live, events.NewBroker(), logger, 15*time.Second)

	if err := mgr.SyncOne(ctx, it); err != nil {
		t.Fatalf("sync demo: %v", err)
	}
	if len(live.ListDevices(it.ID)) != 8 {
		t.Fatalf("expected 8 demo devices in LiveStore, got %d", len(live.ListDevices(it.ID)))
	}

	// MarkFailure retains devices marked Stale=true instead of blanking them out.
	live.MarkFailure(it.ID, sites[0].ID, fmt.Errorf("simulated timeout"))
	devs := live.ListDevices(it.ID)
	if len(devs) != 8 || !devs[0].Stale {
		t.Fatalf("expected 8 stale devices retained on MarkFailure, got %d", len(devs))
	}

	// ExecuteAction writes audit intent and updates to ok.
	res, err := mgr.ExecuteAction(ctx, "admin", it.ID, "pve-01/101", ActionRequest{
		Action: "vm_shutdown", ExternalID: "pve-01", GuestType: "qemu", VMID: 101,
	})
	if err != nil || res.Status != "ok" {
		t.Fatalf("demo vm_shutdown failed: res=%+v err=%v", res, err)
	}
	entries, _ := st.ListAudit(ctx, 10)
	if len(entries) == 0 || entries[0].Action != "vm_shutdown" || entries[0].Status != "ok" {
		t.Fatalf("expected updated ok audit entry, got %+v", entries)
	}
}

func TestUniFiClassicEnrichmentOutletsSFPLLDPAndActions(t *testing.T) {
	var (
		gotLocateCmd     string
		gotPortPutBody   map[string]any
		gotOutletPutBody map[string]any
		gotOutletCycle   map[string]any
		gotClientAction  string
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "changed since") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: "test-session"})
			w.Header().Set("X-Csrf-Token", "csrf-123")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"unique_id":"1"}`))

		case r.URL.Path == "/proxy/network/integration/v1/sites":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[{"id":"11111111-1111-1111-1111-111111111111","internalReference":"default","name":"Default"}]}`))

		case r.URL.Path == "/proxy/network/integration/v1/sites/11111111-1111-1111-1111-111111111111/devices":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":3,"totalCount":3,"data":[
				{"id":"dev-sw","name":"sw-rack","model":"USWPM24P","macAddress":"aa:bb:cc:dd:ee:01","ipAddress":"192.0.2.2","state":"ONLINE","firmwareVersion":"7.1.26"},
				{"id":"dev-ap","name":"ap-office","model":"U7PRO","macAddress":"aa:bb:cc:dd:ee:02","ipAddress":"192.0.2.21","state":"ONLINE","firmwareVersion":"7.0.66"},
				{"id":"dev-plug","name":"plug-modem","model":"USPPLUG","macAddress":"aa:bb:cc:dd:ee:03","ipAddress":"192.0.2.29","state":"ONLINE","firmwareVersion":"2.2.2"}
			]}`))

		case r.URL.Path == "/proxy/network/integration/v1/sites/11111111-1111-1111-1111-111111111111/devices/dev-sw":
			_, _ = w.Write([]byte(`{"id":"dev-sw","name":"sw-rack","model":"USWPM24P","macAddress":"aa:bb:cc:dd:ee:01","interfaces":{"ports":[
				{"idx":1,"state":"UP","connector":"RJ45","speedMbps":2500,"maxSpeedMbps":2500,"poe":{"standard":"802.3at","enabled":true,"state":"UP"}},
				{"idx":25,"state":"UP","connector":"SFPPLUS","speedMbps":10000,"maxSpeedMbps":10000}
			]}}`))

		case r.URL.Path == "/proxy/network/integration/v1/sites/11111111-1111-1111-1111-111111111111/devices/dev-ap":
			_, _ = w.Write([]byte(`{"id":"dev-ap","name":"ap-office","model":"U7PRO","macAddress":"aa:bb:cc:dd:ee:02","interfaces":{"ports":[{"idx":1,"state":"UP","connector":"RJ45","speedMbps":2500,"maxSpeedMbps":2500}]}}`))

		case r.URL.Path == "/proxy/network/integration/v1/sites/11111111-1111-1111-1111-111111111111/devices/dev-plug":
			_, _ = w.Write([]byte(`{"id":"dev-plug","name":"plug-modem","model":"USPPLUG","macAddress":"aa:bb:cc:dd:ee:03","interfaces":{}}`))

		case strings.HasSuffix(r.URL.Path, "/statistics/latest"):
			_, _ = w.Write([]byte(`{"uptimeSec":86400,"cpuUtilizationPct":12.5,"memoryUtilizationPct":41.0}`))

		case r.URL.Path == "/proxy/network/integration/v1/sites/11111111-1111-1111-1111-111111111111/clients":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[
				{"id":"22222222-2222-2222-2222-222222222222","name":"laptop","type":"WIRELESS","macAddress":"aa:bb:cc:00:00:10","ipAddress":"192.0.2.110"}
			]}`))

		case r.URL.Path == "/proxy/network/integration/v1/sites/11111111-1111-1111-1111-111111111111/networks":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[{"id":"n1","name":"Core","enabled":true,"vlanId":10,"ipv4Configuration":{"hostIpAddress":"192.0.2.1","prefixLength":24}}]}`))

		case r.URL.Path == "/proxy/network/integration/v1/sites/11111111-1111-1111-1111-111111111111/wans":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[{"id":"wan","name":"WAN 1"}]}`))

		case r.URL.Path == "/proxy/network/integration/v1/sites/11111111-1111-1111-1111-111111111111/wifi/broadcasts":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[{"id":"w1","name":"LabWiFi","enabled":true,"securityConfiguration":{"type":"WPA3"},"broadcastingFrequenciesGHz":[5,6]}]}`))

		case r.URL.Path == "/proxy/network/api/s/default/rest/networkconf":
			_, _ = w.Write([]byte(`{"data":[{"_id":"net1","name":"Core","purpose":"corporate","vlan":10,"ip_subnet":"192.0.2.1/24","dhcpd_dns_1":"192.0.2.53"}]}`))

		case r.URL.Path == "/proxy/network/api/s/default/stat/device" || strings.HasPrefix(r.URL.Path, "/proxy/network/api/s/default/stat/device/"):
			_, _ = w.Write([]byte(`{"data":[
				{
					"_id":"mongo-sw","mac":"aa:bb:cc:dd:ee:01","model":"USWPM24P","type":"usw","locating":true,"general_temperature":44.5,"fan_level":30,"upgradable":true,
					"port_overrides":[{"port_idx":1,"name":"AP Office","poe_mode":"auto","native_networkconf_id":"net1"}],
					"port_table":[
						{"port_idx":1,"name":"AP Office","enable":true,"full_duplex":true,"poe_enable":true,"poe_power":"11.40","poe_mode":"auto","native_networkconf_id":"net1"},
						{"port_idx":25,"name":"Fiber Up","enable":true,"full_duplex":true,"sfp_found":true,"sfp_vendor":"FS.COM","sfp_part":"SFP-10GSR","sfp_temperature":"39.5","sfp_rxpower":"-3.15","sfp_txpower":"-2.20"}
					],
					"lldp_table":[{"local_port_idx":1,"chassis_id":"aa:bb:cc:dd:ee:02","port_id":"1","sys_name":"ap-office"}]
				},
				{
					"_id":"mongo-ap","mac":"aa:bb:cc:dd:ee:02","model":"U7PRO","type":"uap",
					"radio_table":[{"name":"wifi0","radio":"na","ht":80},{"name":"wifi1","radio":"6e","ht":160}],
					"radio_table_stats":[{"name":"wifi0","radio":"na","channel":36,"tx_power":20,"cu_total":14,"num_sta":3},{"name":"wifi1","radio":"6e","channel":149,"tx_power":22,"cu_total":5,"num_sta":1}]
				},
				{
					"_id":"mongo-plug","mac":"aa:bb:cc:dd:ee:03","model":"USPPLUG","type":"usp",
					"outlet_overrides":[{"index":1,"name":"Cable Modem","relay_state":true}],
					"outlet_table":[{"index":1,"name":"Cable Modem","relay_state":true,"cycle_enabled":true,"outlet_caps":3,"outlet_power":"14.2","outlet_current":"0.12","outlet_voltage":"120.5"}]
				}
			]}`))

		case r.URL.Path == "/proxy/network/api/s/default/stat/sta":
			_, _ = w.Write([]byte(`{"data":[{"mac":"aa:bb:cc:00:00:10","hostname":"laptop","ip":"192.0.2.110","ap_mac":"aa:bb:cc:dd:ee:02","essid":"LabWiFi","signal":-54,"channel":149,"radio":"6e","uptime":7200,"is_wired":false}]}`))

		case r.URL.Path == "/proxy/network/api/s/default/stat/health":
			_, _ = w.Write([]byte(`{"data":[{"subsystem":"wan","status":"ok","wan_ip":"203.0.113.10","isp_name":"Fiber ISP","latency":"5.4","tx_bytes-r":1000000,"rx_bytes-r":5000000,"gateways":["203.0.113.1"]}]}`))

		case r.Method == http.MethodPost && r.URL.Path == "/proxy/network/api/s/default/cmd/devmgr":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			switch m["cmd"] {
			case "set-locate", "unset-locate":
				gotLocateCmd = fmt.Sprint(m["cmd"])
			case "power-cycle":
				gotOutletCycle = m
			}
			_, _ = w.Write([]byte(`{"meta":{"rc":"ok"}}`))

		case r.Method == http.MethodPut && r.URL.Path == "/proxy/network/api/s/default/rest/device/mongo-sw":
			_ = json.NewDecoder(r.Body).Decode(&gotPortPutBody)
			_, _ = w.Write([]byte(`{"meta":{"rc":"ok"}}`))

		case r.Method == http.MethodPut && r.URL.Path == "/proxy/network/api/s/default/rest/device/mongo-plug":
			_ = json.NewDecoder(r.Body).Decode(&gotOutletPutBody)
			_, _ = w.Write([]byte(`{"meta":{"rc":"ok"}}`))

		case r.Method == http.MethodPost && r.URL.Path == "/proxy/network/integration/v1/sites/11111111-1111-1111-1111-111111111111/clients/22222222-2222-2222-2222-222222222222/actions":
			var m map[string]string
			_ = json.NewDecoder(r.Body).Decode(&m)
			gotClientAction = m["action"]
			_, _ = w.Write([]byte(`{}`))

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := store.Integration{
		ID:            10,
		SiteID:        1,
		Kind:          "unifi",
		BaseURL:       srv.URL,
		APIKey:        "test-key",
		LocalUsername: "localadmin",
		LocalPassword: "localpassword",
		InsecureTLS:   true,
	}
	u := &UniFiProvider{}
	snap, err := u.Poll(context.Background(), srv.Client(), cfg, nil)
	if err != nil {
		t.Fatalf("unifi poll failed: %v", err)
	}
	if len(snap.Devices) != 3 {
		t.Fatalf("expected 3 devices, got %d", len(snap.Devices))
	}
	// Verify SFP DOM, PoE watts, LLDP link, AP radios, USP-Plug outlet, WAN health, Networks, and wireless client.
	sawSFP, sawPoE := false, false
	for _, p := range snap.Ports {
		if p.DeviceExternalID == "dev-sw" && p.PortIdx == 25 && p.SFPPresent && p.SFPVendor == "FS.COM" && p.SFPRxDBm == -3.15 {
			sawSFP = true
		}
		if p.DeviceExternalID == "dev-sw" && p.PortIdx == 1 && p.PoEWattsKnown && p.PoEPowerW == 11.4 && p.NativeNetwork == "Core" && p.CanTogglePoE && p.CanToggleAdmin {
			sawPoE = true
		}
	}
	if !sawSFP || !sawPoE {
		t.Fatalf("missing classic port enrichment: sawSFP=%v sawPoE=%v", sawSFP, sawPoE)
	}
	if len(snap.Links) != 1 || snap.Links[0].Source != "lldp" {
		t.Fatalf("expected 1 LLDP discovered link, got %+v", snap.Links)
	}
	if len(snap.Radios) != 2 || snap.Radios[0].UtilizationPct != 14 {
		t.Fatalf("expected 2 enriched AP radios, got %+v", snap.Radios)
	}
	if len(snap.Outlets) != 1 || snap.Outlets[0].DeviceExternalID != "dev-plug" || snap.Outlets[0].PowerW != 14.2 {
		t.Fatalf("expected 1 USP-Plug metered outlet, got %+v", snap.Outlets)
	}
	if len(snap.WANs) != 1 || snap.WANs[0].ISP != "Fiber ISP" || snap.WANs[0].LatencyMS != 5.4 {
		t.Fatalf("expected enriched WAN health, got %+v", snap.WANs)
	}
	if len(snap.Networks) != 1 || snap.Networks[0].CIDR != "192.0.2.0/24" || snap.Networks[0].VLANID != 10 {
		t.Fatalf("expected 1 synced controller network, got %+v", snap.Networks)
	}
	if len(snap.Clients) != 1 || snap.Clients[0].SSID != "LabWiFi" || snap.Clients[0].SignalDBm != -54 {
		t.Fatalf("expected enriched wireless client, got %+v", snap.Clients)
	}

	// Test operational actions: locate, toggle PoE (preserving existing port_overrides!), outlet cycle & toggle, client reconnect.
	if _, err := u.ExecuteAction(context.Background(), srv.Client(), cfg, ActionRequest{
		Action: "locate_device", ExternalID: "dev-sw", MAC: "aa:bb:cc:dd:ee:01", Enable: false,
	}); err != nil || gotLocateCmd != "unset-locate" {
		t.Fatalf("locate_device failed: cmd=%q err=%v", gotLocateCmd, err)
	}
	if _, err := u.ExecuteAction(context.Background(), srv.Client(), cfg, ActionRequest{
		Action: "toggle_poe_port", ExternalID: "dev-sw", MAC: "aa:bb:cc:dd:ee:01", PortIdx: 1, Enable: false,
	}); err != nil {
		t.Fatalf("toggle_poe_port failed: %v", err)
	}
	ovs, _ := gotPortPutBody["port_overrides"].([]any)
	if len(ovs) != 1 || ovs[0].(map[string]any)["poe_mode"] != "off" || ovs[0].(map[string]any)["native_networkconf_id"] != "net1" {
		t.Fatalf("port_overrides did not preserve existing fields: %+v", gotPortPutBody)
	}
	if _, err := u.ExecuteAction(context.Background(), srv.Client(), cfg, ActionRequest{
		Action: "power_cycle_outlet", ExternalID: "dev-plug", MAC: "aa:bb:cc:dd:ee:03", OutletIdx: 1,
	}); err != nil || gotOutletCycle["cmd"] != "power-cycle" {
		t.Fatalf("power_cycle_outlet failed: payload=%+v err=%v", gotOutletCycle, err)
	}
	if _, err := u.ExecuteAction(context.Background(), srv.Client(), cfg, ActionRequest{
		Action: "toggle_outlet", ExternalID: "dev-plug", MAC: "aa:bb:cc:dd:ee:03", OutletIdx: 1, Enable: false,
	}); err != nil {
		t.Fatalf("toggle_outlet failed: %v", err)
	}
	oovs, _ := gotOutletPutBody["outlet_overrides"].([]any)
	if len(oovs) != 1 || oovs[0].(map[string]any)["relay_state"] != false {
		t.Fatalf("unexpected outlet_overrides PUT: %+v", gotOutletPutBody)
	}
	if _, err := u.ExecuteAction(context.Background(), srv.Client(), cfg, ActionRequest{
		Action: "reconnect_client", ClientID: "22222222-2222-2222-2222-222222222222", MAC: "aa:bb:cc:00:00:10",
	}); err != nil || gotClientAction != "RECONNECT" {
		t.Fatalf("reconnect_client failed: action=%q err=%v", gotClientAction, err)
	}

	// The last known outlets stay when the local login stops working, but only as what they were.
	_, prev := NewLiveStore().ReplaceSuccess(cfg.ID, cfg.SiteID, snap)
	lockedOut := cfg
	lockedOut.LocalPassword = "changed since"
	old, err := u.Poll(context.Background(), srv.Client(), lockedOut, &prev)
	if err != nil || len(old.PartialErrors) != 1 {
		t.Fatalf("poll without the local login: %v, %q", err, old.PartialErrors)
	}
	if len(old.Outlets) != 1 || !old.Outlets[0].RelayState || old.Outlets[0].HasMetering || old.Outlets[0].CanCycle || old.Outlets[0].CanToggle {
		t.Fatalf("outlets without the local login = %+v", old.Outlets)
	}

	// Verify v1-only (no local creds) does NOT advertise "locate" and rejects locate_device cleanly.
	v1OnlyCfg := cfg
	v1OnlyCfg.LocalUsername = ""
	v1OnlyCfg.LocalPassword = ""
	v1Snap, err := u.Poll(context.Background(), srv.Client(), v1OnlyCfg, nil)
	if err != nil {
		t.Fatalf("v1-only poll: %v", err)
	}
	for _, d := range v1Snap.Devices {
		if d.HasCapability("locate") {
			t.Fatalf("v1-only device %q must not advertise locate capability", d.Name)
		}
	}
	if _, err := u.ExecuteAction(context.Background(), srv.Client(), v1OnlyCfg, ActionRequest{
		Action: "locate_device", ExternalID: "dev-sw", MAC: "aa:bb:cc:dd:ee:01", Enable: true,
	}); err == nil || !strings.Contains(err.Error(), "local admin credentials") {
		t.Fatalf("expected clear local-creds error for v1-only locate_device, got %v", err)
	}
}

func TestUniFiWatchEventsWebSocket(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/proxy/network/integration/v1/sites":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[{"id":"11111111-1111-1111-1111-111111111111","internalReference":"default","name":"Default"}]}`))
		case "/api/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: "ws-cookie"})
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/proxy/network/wss/s/default/events":
			if !strings.Contains(r.Header.Get("Cookie"), "TOKEN=ws-cookie") {
				http.Error(w, "missing cookie", http.StatusUnauthorized)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + wsGUID))
			accept := base64.StdEncoding.EncodeToString(sum[:])
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
			_ = rw.Flush()
			// Push a device:sync event frame then hold open until client disconnects.
			_ = writeServerWSFrame(rw.Writer, true, wsOpText, []byte(`{"meta":{"message":"device:sync"},"data":[]}`))
			_ = rw.Flush()
			buf := make([]byte, 64)
			_, _ = conn.Read(buf)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	notified := make(chan struct{}, 2)
	done := make(chan struct{})
	u := &UniFiProvider{}
	cfg := store.Integration{
		BaseURL:       srv.URL,
		APIKey:        "test-key",
		LocalUsername: "admin",
		LocalPassword: "password",
		InsecureTLS:   true,
	}
	go func() {
		defer close(done)
		u.WatchEvents(ctx, srv.Client(), cfg, func() {
			select {
			case notified <- struct{}{}:
			default:
			}
		})
	}()

	select {
	case <-notified:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for UniFi WebSocket event notification")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WatchEvents did not exit promptly after context cancel")
	}
}

func TestWOLValidation(t *testing.T) {
	if err := SendWOL("not-a-mac", "127.0.0.1:9"); err == nil {
		t.Fatal("expected error for invalid MAC")
	}
}

func TestPollErrorsHideTheAddress(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	host := strings.TrimPrefix(gone.URL, "http://")
	for _, base := range []string{
		"http://user:s3cret@" + host + "/?key=s3cret",
		"http://user:s3%zzcret@" + host,
		"http://user:s3cret@" + host + ":bad",
		"user:s3cret@" + host,
		"s3cret:x@" + host,
		"http://s3cret.invalid/x@" + host,
		"s3cret.invalid/x@" + host,
	} {
		for kind, p := range map[string]Provider{
			"unifi": &UniFiProvider{}, "proxmox": &ProxmoxProvider{}, "snmp": newSNMPProvider(),
			"truenas": &TrueNASProvider{}, "prometheus": newPrometheusProvider(), "pihole": &PiholeProvider{},
		} {
			m := &Manager{providers: map[string]Provider{kind: p}}
			cfg := store.Integration{Name: "nas", Kind: kind, BaseURL: base, APIKey: "k", LocalUsername: "u", LocalPassword: "p"}
			if _, err := m.TestConnection(t.Context(), cfg); err == nil || strings.Contains(err.Error(), "cret") {
				t.Errorf("%s, %s: error = %v, want one without the password and the key", kind, base, err)
			}
			if w := (&integrationWorker{cfg: cfg, updates: newUpdateWatch(t.Context(), p, cfg)}); w.updates != nil {
				m.askUpdates(w)
				if s := w.updates.systems[0]; s.Problem == "" || strings.Contains(s.Problem+s.Page, "cret") {
					t.Errorf("updates of %s, %s: %+v, want a problem without the password and the key", kind, base, s)
				}
			}
			if kind != "unifi" {
				continue
			}
			_, err := (&UniFiProvider{}).loginClassic(t.Context(), http.DefaultClient, cfg, "")
			cs := &classicSession{root: unifiRootURL(base)}
			for _, err := range []error{err, cs.do(t.Context(), http.DefaultClient, http.MethodGet, "/x", nil, nil)} {
				if err == nil || strings.Contains(store.SafeReason(base, err).Error(), "cret") {
					t.Errorf("classic login, %s: error = %v, want one without the password and the key", base, err)
				}
			}
		}
	}
}

func TestRefusalLeavesOutASignIn(t *testing.T) {
	const (
		key      = "7f3a9c2e-5b71-4d8e-9a60-c01be2d4f583"
		password = "a?>b&c<d~~?e"
		noRole   = `{"data":null,"message":"Permission check failed (/, Sys.Audit)\\n"}`
	)
	login := base64.StdEncoding.EncodeToString([]byte("admin:" + password))
	basic := http.Header{"Authorization": {"Basic " + login}}
	pve := http.Header{"Authorization": {"PVEAPIToken=root@pam!backplane=" + key}}
	session := http.Header{"Cookie": {"lb=1; stay=e; TOKEN=" + key}, "X-Csrf-Token": {"csrf-token-1"}}
	for _, tc := range []struct {
		name string
		sent http.Header
		body string
		want string
	}{
		{"a key", http.Header{"X-Api-Key": {key}}, "x-api-key: " + key, hiddenAnswer},
		{"a key where the text is cut", http.Header{"X-Api-Key": {key}}, strings.Repeat("-", 180) + key, hiddenAnswer},
		{"a key that the page cuts short", http.Header{"X-Api-Key": {key}}, "x-api-key: " + key[:20] + "...", hiddenAnswer},
		{"a token of Proxmox VE without its user", pve, "no such token: " + key, hiddenAnswer},
		{"a password", basic, "authorization: Basic " + login, hiddenAnswer},
		{"a password in JSON", basic, strings.ReplaceAll(login, "/", `\/`), hiddenAnswer},
		{"a password in a URL", basic, url.QueryEscape(login), hiddenAnswer},
		{"a password, decoded", basic, "php-auth-pw: " + password, hiddenAnswer},
		{"a password, decoded, in HTML", basic, "<td>" + html.EscapeString(password) + "</td>", hiddenAnswer},
		{"a short password", http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("admin:pw"))}}, "admin:pw", hiddenAnswer},
		{"a session", session, "cookie: lb=1; stay=e; TOKEN=" + key, hiddenAnswer},
		{"what a session sends along", session, "x-csrf-token: csrf-token-1", hiddenAnswer},
		{"a missing role", pve, noRole, noRole},
		{"a refusal of a session", session, " api.err.NoPermission 1\n", "api.err.NoPermission 1"},
		{"no sign-in", nil, "Bad Gateway", "Bad Gateway"},
		{"a long page", nil, strings.Repeat("ä", 300), strings.Repeat("ä", 200) + "…"},
	} {
		if got := refusal(&http.Response{Request: &http.Request{Header: tc.sent}}, []byte(tc.body)); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}

	busy := fakeTrueNAS(t, func(string) string {
		return `"error":{"code":-32001,"message":"Method call error","data":{"reason":"[EBUSY] Rate Limit Exceeded","trace":{"frames":[{"locals":{"params":"['` + key + `']"}}]}}}`
	})
	if _, err := (&TrueNASProvider{}).Updates(t.Context(), store.Integration{Kind: "truenas", BaseURL: busy.URL, APIKey: key, InsecureTLS: true}); err == nil || err.Error() != "[EBUSY] Rate Limit Exceeded" {
		t.Errorf("a reason of TrueNAS next to a traceback with the key: %v", err)
	}
	nas := fakeTrueNAS(t, func(string) string {
		return `"error":{"code":-32602,"message":"Invalid params","data":{"reason":"[EINVAL] ` + key + `"}}`
	})
	for _, user := range []string{"backplane", ""} { // each has a call of its own
		cfg := store.Integration{Kind: "truenas", BaseURL: nas.URL, Username: user, APIKey: key, InsecureTLS: true}
		_, pollErr := (&TrueNASProvider{}).Poll(t.Context(), nil, cfg, nil)
		_, updatesErr := (&TrueNASProvider{}).Updates(t.Context(), cfg)
		for _, err := range []error{pollErr, updatesErr} {
			if err == nil || !strings.HasSuffix(err.Error(), "jsonrpc error -32602: "+hiddenAnswer) {
				t.Errorf("TrueNAS with the user %q: %v", user, err)
			}
		}
	}
}

func TestSafeReasonSaysWhatHelps(t *testing.T) {
	refused := errors.New("connection refused")
	for _, tc := range []struct{ kind, base, want string }{
		{"prometheus", "user:pw@192.0.2.1:9100", "connection refused"},
		{"prometheus", "192.0.2.1:9100", "connection refused"},
		{"unifi", "https://user:pw@192.0.2.1", "connection refused"},
		{"pihole", "user:pw@192.0.2.1", "connection refused"},
		{"proxmox", "192.0.2.1:8006", "the address has to start with https://"},
		{"truenas", "s3cret:x@192.0.2.1", "the address has to start with https://"},
		{"snmp", "192.0.2.1:161", "connection refused"},
		{"unifi", "", "connection refused"},
	} {
		if got := safeReason(store.Integration{Kind: tc.kind, BaseURL: tc.base}, refused); got.Error() != tc.want {
			t.Errorf("%s, %q: %q, want %q", tc.kind, tc.base, got, tc.want)
		}
	}
}
