package views

import (
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

func TestSessionAgentLabel(t *testing.T) {
	for ua, want := range map[string]string{
		"": "Unknown browser",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36":                                   "Chrome on Linux",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36 Edg/140.0.0.0":           "Edge on Windows",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:140.0) Gecko/20100101 Firefox/140.0":                                                    "Firefox on macOS",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1": "Safari on iPhone",
		"Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Mobile Safari/537.36":                         "Chrome on Android",
		"curl/8.9.1":            "curl/8.9.1",
		strings.Repeat("x", 80): strings.Repeat("x", 56) + "…",
	} {
		if got := sessionAgentLabel(ua); got != want {
			t.Errorf("sessionAgentLabel(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestBackupInterval(t *testing.T) {
	for d, want := range map[time.Duration]string{
		24 * time.Hour: "day", time.Hour: "hour", 48 * time.Hour: "2 days", 6 * time.Hour: "6 hours", 90 * time.Minute: "90 minutes", 5*time.Minute + 30*time.Second: "5m30s",
	} {
		if got := backupInterval(d); got != want {
			t.Errorf("backupInterval(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestSetupContents(t *testing.T) {
	for _, c := range []struct {
		counts store.ConfigSummaryCount
		want   string
	}{
		{store.ConfigSummaryCount{}, "There is nothing to put in it yet."},
		{store.ConfigSummaryCount{Racks: 1}, "It would hold 1 rack."},
		{store.ConfigSummaryCount{Racks: 2, Devices: 1, ManagedHosts: 3}, "It would hold 2 racks, 1 device and 3 machines."},
	} {
		if got := setupContents(c.counts); got != c.want {
			t.Errorf("setupContents(%+v) = %q, want %q", c.counts, got, c.want)
		}
	}
}
