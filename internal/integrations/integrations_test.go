package integrations

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestUniFiProviderPollAndActions(t *testing.T) {
	var poeCycled, restarted bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/proxy/network/integration/v1/sites":
			_, _ = w.Write([]byte(`{"data":[{"id":"site-1","name":"Default"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/proxy/network/integration/v1/sites/site-1/devices":
			_, _ = w.Write([]byte(`{"data":[{"id":"dev-1","name":"sw-main","model":"USW-Pro-Max-24-PoE","macAddress":"02:00:5e:00:00:01","ipAddress":"192.0.2.2","state":"ONLINE","firmwareVersion":"7.1.26"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/proxy/network/integration/v1/sites/site-1/devices/dev-1":
			_, _ = w.Write([]byte(`{"id":"dev-1","interfaces":{"ports":[{"idx":1,"state":"UP","connector":"RJ45","speedMbps":2500,"maxSpeedMbps":2500,"poe":{"standard":"802.3at","enabled":true,"state":"UP","powerWatts":12.4}}]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/proxy/network/integration/v1/sites/site-1/devices/dev-1/statistics/latest":
			_, _ = w.Write([]byte(`{"uptimeSec":86400,"cpuUtilizationPct":18.5,"memoryUtilizationPct":42.1,"uplink":{"txRateBps":5000000,"rxRateBps":12000000}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/proxy/network/integration/v1/sites/site-1/clients":
			_, _ = w.Write([]byte(`{"data":[{"id":"cli-1","name":"ap-office","type":"WIRED","macAddress":"02:00:5e:00:00:21","ipAddress":"192.0.2.21","uplinkDeviceId":"dev-1","uplinkPortIdx":1}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/proxy/network/integration/v1/sites/site-1/devices/dev-1/interfaces/ports/1/actions":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["action"] == "POWER_CYCLE" {
				poeCycled = true
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/proxy/network/integration/v1/sites/site-1/devices/dev-1/actions":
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

	cfg := store.Integration{ID: 1, Kind: "unifi", BaseURL: srv.URL, APIKey: "test-key"}
	prov := &UniFiProvider{}

	snap, err := prov.Poll(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unifi poll: %v", err)
	}
	if len(snap.Devices) != 1 || snap.Devices[0].State != "online" || snap.Devices[0].PoETotalW != 12.4 {
		t.Fatalf("unexpected devices: %+v", snap.Devices)
	}
	if len(snap.Ports) != 1 || snap.Ports[0].ConnectedClientName != "ap-office" || snap.Ports[0].SpeedMbps != 2500 {
		t.Fatalf("unexpected ports: %+v", snap.Ports)
	}

	if _, err := prov.ExecuteAction(context.Background(), cfg, ActionRequest{Action: "power_cycle_port", ExternalID: "dev-1", PortIdx: 1}); err != nil {
		t.Fatalf("power cycle: %v", err)
	}
	if _, err := prov.ExecuteAction(context.Background(), cfg, ActionRequest{Action: "restart_device", ExternalID: "dev-1"}); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if !poeCycled || !restarted {
		t.Fatalf("expected poeCycled=true and restarted=true, got %v/%v", poeCycled, restarted)
	}
}

func TestProxmoxAndTrueNASProviders(t *testing.T) {
	var rebooted bool
	pveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "PVEAPIToken=root@pam!bp=secret") {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes":
			_, _ = w.Write([]byte(`{"data":[{"node":"pve1","status":"online","cpu":0.25,"mem":8000,"maxmem":16000,"uptime":5000}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes/pve1/qemu":
			_, _ = w.Write([]byte(`{"data":[{"vmid":101,"name":"apps","status":"running","cpu":0.12,"mem":2000,"maxmem":4000,"uptime":3000}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes/pve1/lxc":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api2/json/nodes/pve1/qemu/101/status/reboot":
			rebooted = true
			_, _ = w.Write([]byte(`{"data":"UPID:ok"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pveSrv.Close()

	pve := &ProxmoxProvider{}
	pveCfg := store.Integration{ID: 2, Kind: "proxmox", BaseURL: pveSrv.URL, Username: "root@pam!bp", APIKey: "secret"}
	snap, err := pve.Poll(context.Background(), pveCfg)
	if err != nil {
		t.Fatalf("proxmox poll: %v", err)
	}
	if len(snap.Devices) != 1 || len(snap.Guests) != 1 || snap.Guests[0].VMID != 101 {
		t.Fatalf("unexpected proxmox snap: %+v", snap)
	}
	if _, err := pve.ExecuteAction(context.Background(), pveCfg, ActionRequest{Action: "vm_reboot", ExternalID: "pve1", GuestType: "qemu", VMID: 101}); err != nil {
		t.Fatalf("proxmox reboot: %v", err)
	}
	if !rebooted {
		t.Fatal("expected proxmox reboot endpoint to be called")
	}

	tnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tn-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v2.0/system/info":
			_, _ = w.Write([]byte(`{"hostname":"nas-01","version":"TrueNAS-25.04","uptime_seconds":10000,"physmem":68719476736}`))
		case "/api/v2.0/pool":
			_, _ = w.Write([]byte(`[{"name":"tank","status":"ONLINE","healthy":true,"allocated":1000,"size":4000}]`))
		case "/api/v2.0/alert/list":
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer tnSrv.Close()

	tn := &TrueNASProvider{}
	tnSnap, err := tn.Poll(context.Background(), store.Integration{ID: 3, Kind: "truenas", BaseURL: tnSrv.URL, APIKey: "tn-key"})
	if err != nil || len(tnSnap.Pools) != 1 || tnSnap.Pools[0].PoolName != "tank" {
		t.Fatalf("truenas poll unexpected: snap=%+v err=%v", tnSnap, err)
	}
}

func TestDemoProviderStateChanges(t *testing.T) {
	d := NewDemoProvider()
	cfg := store.Integration{ID: 9, Kind: "demo"}

	if _, err := d.ExecuteAction(context.Background(), cfg, ActionRequest{Action: "power_cycle_port", ExternalID: "demo-sw-24", PortIdx: 1}); err != nil {
		t.Fatalf("demo poe cycle: %v", err)
	}
	if _, err := d.ExecuteAction(context.Background(), cfg, ActionRequest{Action: "vm_shutdown", VMID: 101}); err != nil {
		t.Fatalf("demo vm stop: %v", err)
	}

	snap, err := d.Poll(context.Background(), cfg)
	if err != nil {
		t.Fatalf("demo poll: %v", err)
	}
	for _, p := range snap.Ports {
		if p.DeviceExternalID == "demo-sw-24" && p.PortIdx == 1 && p.State != "DOWN" {
			t.Fatalf("expected cycled port 1 to be DOWN, got %s", p.State)
		}
	}
	for _, g := range snap.Guests {
		if g.VMID == 101 && g.Status != "stopped" {
			t.Fatalf("expected VM 101 to be stopped, got %s", g.Status)
		}
	}
}

func TestWOLValidation(t *testing.T) {
	if err := SendWOL("not-a-mac", "127.0.0.1:9"); err == nil {
		t.Fatal("expected error for invalid MAC")
	}
}
