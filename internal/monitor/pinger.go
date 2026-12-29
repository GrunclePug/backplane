// Package monitor implements hybrid ICMP, TCP, and HTTP health probes plus webhook alerting.
package monitor

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// Result holds the outcome of a single probe execution.
type Result struct {
	Status  string // up, down, degraded
	RTTMS   float64
	LossPct float64
	Err     string
}

var (
	strictHTTPClient   = newProbeHTTPClient(false)
	insecureHTTPClient = newProbeHTTPClient(true)
)

func newProbeHTTPClient(insecureTLS bool) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 8
	tr.IdleConnTimeout = 60 * time.Second
	if insecureTLS {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
}

// RunProbe executes one check according to kind (icmp, tcp, or http).
func RunProbe(ctx context.Context, kind, target string, timeout time.Duration, expectedStatus int, insecureTLS bool) Result {
	if timeout < 500*time.Millisecond {
		timeout = 3 * time.Second
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return Result{Status: "down", LossPct: 100, Err: "empty target"}
	}

	switch kind {
	case "http":
		return checkHTTP(ctx, target, timeout, expectedStatus, insecureTLS)
	case "tcp":
		return checkTCP(ctx, target, timeout)
	case "icmp":
		return checkICMP(ctx, target, timeout)
	default:
		return Result{Status: "down", LossPct: 100, Err: fmt.Sprintf("unknown probe kind %q", kind)}
	}
}

func checkHTTP(ctx context.Context, target string, timeout time.Duration, expectedStatus int, insecureTLS bool) Result {
	if expectedStatus <= 0 {
		expectedStatus = http.StatusOK
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := strictHTTPClient
	if insecureTLS {
		client = insecureHTTPClient
	}
	address := store.WebURL(target)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, address, nil)
	if err != nil {
		return Result{Status: "down", LossPct: 100, Err: store.SafeReason(address, store.WithoutURL(err)).Error()}
	}
	start := time.Now()
	resp, err := client.Do(req)
	rtt := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		return Result{Status: "down", RTTMS: rtt, LossPct: 100, Err: store.SafeReason(address, store.WithoutURL(err)).Error()}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()

	if resp.StatusCode != expectedStatus {
		return Result{
			Status:  "down",
			RTTMS:   rtt,
			LossPct: 100,
			Err:     fmt.Sprintf("HTTP %d (expected %d)", resp.StatusCode, expectedStatus),
		}
	}
	return Result{Status: "up", RTTMS: rtt, LossPct: 0}
}

func checkTCP(ctx context.Context, target string, timeout time.Duration) Result {
	if _, _, err := net.SplitHostPort(target); err != nil || !store.PlainTarget(target) {
		return Result{Status: "down", LossPct: 100, Err: "the target isn't host:port"}
	}
	const attempts = 3
	perAttempt := max(timeout/attempts, 500*time.Millisecond)
	dialer := &net.Dialer{Timeout: perAttempt}

	okCount := 0
	var totalMS float64
	var lastErr error

	for i := range attempts {
		start := time.Now()
		conn, err := dialer.DialContext(ctx, "tcp", target)
		elapsed := float64(time.Since(start).Microseconds()) / 1000.0
		if err == nil {
			okCount++
			totalMS += elapsed
			_ = conn.Close()
		} else {
			lastErr = err
		}
		if i < attempts-1 {
			select {
			case <-ctx.Done():
				return Result{Status: "down", LossPct: 100, Err: ctx.Err().Error()}
			case <-time.After(25 * time.Millisecond):
			}
		}
	}

	loss := float64(attempts-okCount) / float64(attempts) * 100.0
	if okCount == 0 {
		errMsg := "tcp dial failed"
		if lastErr != nil {
			errMsg = lastErr.Error()
		}
		return Result{Status: "down", LossPct: 100, Err: errMsg}
	}
	status := "up"
	if loss > 0 {
		status = "degraded"
	}
	return Result{
		Status:  status,
		RTTMS:   totalMS / float64(okCount),
		LossPct: loss,
	}
}

func validateICMPHost(host string) error {
	if host == "" || strings.HasPrefix(host, "-") {
		return errors.New("invalid ICMP target")
	}
	for _, r := range host {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '-' || r == ':' {
			continue
		}
		return fmt.Errorf("invalid character %q in ICMP target", r)
	}
	return nil
}

func checkICMP(ctx context.Context, host string, timeout time.Duration) Result {
	if err := validateICMPHost(host); err != nil {
		return Result{Status: "down", LossPct: 100, Err: err.Error()}
	}
	timeoutSecs := max(int(timeout.Seconds()), 1)

	// Allow enough headroom for 3 consecutive packet timeouts plus summary output.
	pingBudget := time.Duration(3*timeoutSecs+2) * time.Second
	pingCtx, cancel := context.WithTimeout(ctx, pingBudget)
	defer cancel()

	cmd := exec.CommandContext(pingCtx, "ping", "-c", "3", "-i", "0.2", "-W", strconv.Itoa(timeoutSecs), "--", host)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	raw, err := cmd.CombinedOutput()
	loss, rttMS, parsed := parsePingOutput(string(raw))

	if err != nil && !parsed {
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = err.Error()
		}
		return Result{Status: "down", LossPct: 100, Err: msg}
	}
	if loss >= 100 {
		return Result{Status: "down", LossPct: 100, Err: "100% packet loss"}
	}
	status := "up"
	if loss > 0 {
		status = "degraded"
	}
	return Result{Status: status, RTTMS: rttMS, LossPct: loss}
}

func parsePingOutput(output string) (lossPct float64, avgRTTMS float64, parsed bool) {
	lossPct = 100
	for line := range strings.SplitSeq(output, "\n") {
		if idx := strings.Index(line, "% packet loss"); idx != -1 {
			start := idx
			for start > 0 && line[start-1] != ' ' && line[start-1] != ',' {
				start--
			}
			if v, err := strconv.ParseFloat(strings.TrimSpace(line[start:idx]), 64); err == nil {
				lossPct = v
				parsed = true
			}
		}
		if strings.Contains(line, "min/avg/max") {
			if _, rhs, ok := strings.Cut(line, "="); ok {
				vals := strings.Split(strings.TrimSpace(rhs), "/")
				if len(vals) >= 2 {
					fields := strings.Fields(vals[1])
					if len(fields) > 0 {
						if v, err := strconv.ParseFloat(fields[0], 64); err == nil {
							avgRTTMS = v
						}
					}
				}
			}
		}
	}
	return lossPct, avgRTTMS, parsed
}
