package monitor

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"log/slog"

	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/store"
)

func TestHTTPAndTCPProbes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	up := RunProbe(context.Background(), "http", srv.URL+"/ok", 2*time.Second, 200)
	if up.Status != "up" {
		t.Fatalf("expected HTTP up, got %+v", up)
	}

	down := RunProbe(context.Background(), "http", srv.URL+"/fail", 2*time.Second, 200)
	if down.Status != "down" {
		t.Fatalf("expected HTTP down on 500, got %+v", down)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	tcpUp := RunProbe(context.Background(), "tcp", ln.Addr().String(), 2*time.Second, 0)
	if tcpUp.Status != "up" || tcpUp.LossPct != 0 {
		t.Fatalf("expected TCP up, got %+v", tcpUp)
	}
}

func TestICMPValidationAndParsing(t *testing.T) {
	badTargets := []string{"-c", "--help", "host;rm -rf /", "127.0.0.1 && id"}
	for _, tgt := range badTargets {
		if err := validateICMPHost(tgt); err == nil {
			t.Fatalf("expected target %q to be rejected", tgt)
		}
	}

	sample := `PING 192.0.2.1 (192.0.2.1) 56(84) bytes of data.
--- 192.0.2.1 ping statistics ---
3 packets transmitted, 3 received, 0% packet loss, time 402ms
rtt min/avg/max/mdev = 0.410/0.525/0.640/0.094 ms`
	loss, rtt, parsed := parsePingOutput(sample)
	if !parsed || loss != 0 || rtt < 0.5 || rtt > 0.6 {
		t.Fatalf("unexpected parse result: loss=%v rtt=%v parsed=%v", loss, rtt, parsed)
	}
}

func TestRunnerWebhookAlertOnDown(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "mon.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	var calls atomic.Int32
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hookSrv.Close()

	if err := st.CreateAlertWebhook(ctx, "test", "generic", hookSrv.URL); err != nil {
		t.Fatalf("create webhook: %v", err)
	}

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer badSrv.Close()

	p, err := st.CreateProbe(ctx, store.Probe{
		Name: "App", GroupName: "web", Kind: "http", Target: badSrv.URL,
		IntervalSec: 10, TimeoutMS: 2000, ExpectedStatus: 200, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create probe: %v", err)
	}

	runner := NewRunner(st, events.NewBroker(), slog.Default(), 24*time.Hour)
	res := runner.CheckOne(ctx, p)
	if res.Status != "down" {
		t.Fatalf("expected down, got %+v", res)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 webhook call, got %d", calls.Load())
	}
	alerts, _ := st.ListAlerts(ctx, 10)
	if len(alerts) != 1 || alerts[0].Severity != "critical" {
		t.Fatalf("expected critical alert recorded, got %+v", alerts)
	}
}
