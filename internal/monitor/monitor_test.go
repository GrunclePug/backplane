package monitor

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/store/storetest"
)

func TestHTTPSelfSignedTLSAndTCPProbes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	up := RunProbe(context.Background(), "http", srv.URL+"/ok", 2*time.Second, 200, false)
	if up.Status != "up" {
		t.Fatalf("expected HTTP up, got %+v", up)
	}
	down := RunProbe(context.Background(), "http", srv.URL+"/fail", 2*time.Second, 200, false)
	if down.Status != "down" {
		t.Fatalf("expected HTTP down on 500, got %+v", down)
	}

	// Self-signed HTTPS server fails with insecureTLS=false, succeeds with insecureTLS=true.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsSrv.Close()

	strictRes := RunProbe(context.Background(), "http", tlsSrv.URL, 2*time.Second, 200, false)
	if strictRes.Status != "down" {
		t.Fatalf("expected strict TLS probe to fail on self-signed cert, got %+v", strictRes)
	}
	skipRes := RunProbe(context.Background(), "http", tlsSrv.URL, 2*time.Second, 200, true)
	if skipRes.Status != "up" {
		t.Fatalf("expected insecureTLS probe to succeed on self-signed cert, got %+v", skipRes)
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

	tcpUp := RunProbe(context.Background(), "tcp", ln.Addr().String(), 2*time.Second, 0, false)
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

func TestFlapDampingIncidentsAndWebhookRetries(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mon.db")
	storetest.Create(t, path)
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Webhook fails once with 500, then succeeds with 204 -> verifies retry & status checking!
	var hookAttempts atomic.Int32
	var hookSuccesses atomic.Int32
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hookAttempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("temporary error"))
			return
		}
		hookSuccesses.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hookSrv.Close()

	if err := st.CreateAlertWebhook(ctx, "test", "generic", hookSrv.URL, ""); err != nil {
		t.Fatalf("create webhook: %v", err)
	}

	var targetStatus atomic.Int32
	targetStatus.Store(http.StatusServiceUnavailable)
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(targetStatus.Load()))
	}))
	defer targetSrv.Close()

	p, err := st.CreateProbe(ctx, store.Probe{
		Name: "App", GroupName: "web", Kind: "http", Target: targetSrv.URL,
		IntervalSec: 10, TimeoutMS: 2000, ExpectedStatus: 200, FailThreshold: 2, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create probe: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runner := NewRunner(st, events.NewBroker(), logger, 30*time.Second, 24*time.Hour)

	// 1st failure: below FailThreshold=2 -> NO incident, NO webhook.
	runner.CheckOne(ctx, p)
	if hookSuccesses.Load() != 0 {
		t.Fatalf("expected 0 webhooks after 1st failure (threshold 2), got %d", hookSuccesses.Load())
	}
	alerts, _ := st.ListAlerts(ctx, 10)
	if len(alerts) != 0 {
		t.Fatalf("expected 0 incidents after 1st failure, got %+v", alerts)
	}

	// 2nd consecutive failure: crosses threshold -> opens 1 incident & queues its webhook (retried past the initial 500).
	runner.CheckOne(ctx, p)
	runner.deliverDue(ctx, time.Now())
	runner.deliverDue(ctx, time.Now().Add(time.Minute))
	if hookSuccesses.Load() != 1 || hookAttempts.Load() < 2 {
		t.Fatalf("expected 1 delivered webhook after retry, got attempts=%d successes=%d", hookAttempts.Load(), hookSuccesses.Load())
	}
	alerts, _ = st.ListAlerts(ctx, 10)
	if len(alerts) != 1 || alerts[0].ResolvedAt != nil || alerts[0].Severity != "critical" {
		t.Fatalf("expected 1 open critical incident, got %+v", alerts)
	}

	// 3rd consecutive failure: incident stays open without duplicate webhook!
	runner.CheckOne(ctx, p)
	runner.deliverDue(ctx, time.Now())
	if hookSuccesses.Load() != 1 {
		t.Fatalf("expected no duplicate webhook while incident is already open, got %d", hookSuccesses.Load())
	}

	// Recovery: resolves incident and fires 1 recovery webhook.
	targetStatus.Store(http.StatusOK)
	runner.CheckOne(ctx, p)
	runner.deliverDue(ctx, time.Now())
	if hookSuccesses.Load() != 2 {
		t.Fatalf("expected recovery webhook delivered, got %d successes", hookSuccesses.Load())
	}
	alerts, _ = st.ListAlerts(ctx, 10)
	if len(alerts) != 1 || alerts[0].ResolvedAt == nil {
		t.Fatalf("expected incident marked resolved, got %+v", alerts)
	}
}

func TestOldAuditEntriesArePruned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.db")
	storetest.Create(t, path)
	st, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	for _, age := range []string{"-3 years", "-366 days", "-364 days", "-1 day", "-0 days"} {
		id, err := st.RecordAudit(t.Context(), "admin", age, "device", "switch", "", "ok")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(t.Context(), `UPDATE audit_log SET created_at = datetime('now', ?) WHERE id = ?`, age, id); err != nil {
			t.Fatal(err)
		}
	}

	r := NewRunner(st, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 30*time.Second, 24*time.Hour)
	r.Tick(t.Context(), false)
	entries, err := st.ListAudit(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, e := range entries {
		kept = append(kept, e.Action)
	}
	if got := strings.Join(kept, ", "); got != "-0 days, -1 day, -364 days" {
		t.Fatalf("kept entries: %s", got)
	}
}
