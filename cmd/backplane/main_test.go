package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRunListenFailureExitsNonZero covers a fatal ListenAndServe error (the
// port is already taken): run must drain and return a non-zero status.
func TestRunListenFailureExitsNonZero(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	dir := t.TempDir()
	args := []string{
		"--env", filepath.Join(dir, "missing.env"),
		"--addr", ln.Addr().String(),
		"--db", filepath.Join(dir, "backplane.db"),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(ctx, args, &stdout, &stderr) }()

	select {
	case code := <-done:
		if code == 0 {
			t.Fatalf("run exit code = 0, want non-zero; stderr:\n%s", stderr.String())
		}
		if !strings.Contains(stderr.String(), "http server failed") {
			t.Errorf("stderr missing listener failure:\n%s", stderr.String())
		}
	case <-ctx.Done():
		t.Fatal("run did not return after listener failure")
	}
}

// TestRunCancelExitsZero covers the normal path: a signal (parent context
// cancel) drains the server and returns status 0.
func TestRunCancelExitsZero(t *testing.T) {
	// run binds its own address, so a free port found here can be taken before
	// run listens on it; retry on a new port if run exits before it is healthy.
	for attempt := range 3 {
		if runUntilHealthyThenCancel(t) {
			return
		}
		t.Logf("attempt %d: run exited before becoming healthy, retrying on a new port", attempt+1)
	}
	t.Fatal("run never became healthy")
}

// runUntilHealthyThenCancel starts run on a free port, waits for its own
// /healthz, cancels it, and expects exit status 0. It returns false if run
// exited early (for example, because another process took the port).
func runUntilHealthyThenCancel(t *testing.T) bool {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	dir := t.TempDir()
	args := []string{
		"--env", filepath.Join(dir, "missing.env"),
		"--addr", addr,
		"--db", filepath.Join(dir, "backplane.db"),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(ctx, args, &stdout, &stderr) }()

	// Wait until this run's server answers /healthz (checked by its body, not
	// just the status, so another listener on the port can't satisfy it).
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case <-done:
			return false
		default:
		}
		resp, err := client.Get("http://" + addr + "/healthz")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && strings.Contains(string(body), `"version":"dev"`) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("server never became healthy")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("run exit code = %d, want 0; stderr:\n%s", code, stderr.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after cancel")
	}
	return true
}

func TestRunBadFlagExitsTwo(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"--no-such-flag"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if code := run(context.Background(), []string{"--help"}, &stdout, &stderr); code != 0 {
		t.Fatalf("--help exit code = %d, want 0", code)
	}
}
