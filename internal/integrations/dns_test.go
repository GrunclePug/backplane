package integrations

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

func TestLocalNames(t *testing.T) {
	record := func(name, kind, value string) store.LiveDNSRecord {
		return store.LiveDNSRecord{Name: name, Type: kind, Value: value, Domain: "lan"}
	}
	ls := NewLiveStore()
	ls.ReplaceSuccess(1, 1, store.SnapshotPayload{
		DNSRecords: []store.LiveDNSRecord{
			record("nas", "A", "192.0.2.10"),
			record("nas", "A", "192.0.2.10"),
			record("nas", "AAAA", "2001:db8::10"),
			record("files.lan", "CNAME", "nas.lan"),
			record("photos.lan", "CNAME", "files.lan"),
			record("work.lan", "CNAME", "laptop.lan"),
			record("attic.lan", "CNAME", "old.lan"),
			record("www.example.com", "CNAME", "example.com"),
			record("ping.lan", "CNAME", "pong.lan"),
			record("pong.lan", "CNAME", "ping.lan"),
		},
		Leases: []store.LiveLease{{IP: "192.0.2.21", Hostname: "laptop"}, {IP: "192.0.2.22"}, {IP: "192.0.2.23", Hostname: "old", Expires: time.Unix(1675671991, 0)}},
	})
	ls.ReplaceSuccess(2, 2, store.SnapshotPayload{DNSRecords: []store.LiveDNSRecord{record("other-site", "A", "192.0.2.10")}})

	want := map[string]struct {
		addrs []string
		alias bool
	}{
		"nas":             {[]string{"192.0.2.10", "2001:db8::10"}, false},
		"files.lan":       {[]string{"192.0.2.10", "2001:db8::10"}, true},
		"photos.lan":      {[]string{"192.0.2.10", "2001:db8::10"}, true},
		"work.lan":        {[]string{"192.0.2.21"}, true},
		"attic.lan":       {nil, true}, // the lease is over
		"www.example.com": {nil, true},
		"ping.lan":        {nil, true},
		"pong.lan":        {nil, true},
	}
	names := ls.LocalNames(1)
	if len(names) != len(want) {
		t.Fatalf("names = %+v", names)
	}
	for _, n := range names {
		if w, ok := want[n.Name]; !ok || n.Alias != w.alias || !slices.Equal(n.Addrs, w.addrs) {
			t.Errorf("%s = %+v, want %+v", n.Name, n, w)
		}
	}
	if leases := ls.ListLeases(1); len(leases) != 2 || leases[0].IntegrationID != 1 {
		t.Errorf("leases = %+v", leases)
	}
	if leases := ls.ListLeases(2); len(leases) != 0 {
		t.Errorf("leases of the other site = %+v", leases)
	}
}

// Two servers are often kept the same. While one is down, its records can only be older.
func TestLocalNamesOfSilentServer(t *testing.T) {
	record := func(name, ip string) store.LiveDNSRecord {
		return store.LiveDNSRecord{Name: name, Type: "A", Value: ip, Domain: "lan"}
	}
	ls := NewLiveStore()
	ls.ReplaceSuccess(1, 1, store.SnapshotPayload{DNSRecords: []store.LiveDNSRecord{record("nas", "192.0.2.40")}})
	ls.ReplaceSuccess(2, 1, store.SnapshotPayload{DNSRecords: []store.LiveDNSRecord{
		record("nas", "192.0.2.10"), record("nas.lan", "192.0.2.10"), record("printer", "192.0.2.11"),
	}})
	check := func(what string, want ...string) {
		t.Helper()
		var got []string
		for _, n := range ls.LocalNames(1) {
			got = append(got, n.Name+" "+n.Addrs[0])
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	check("both answer", "nas 192.0.2.10", "nas 192.0.2.40", "nas.lan 192.0.2.10", "printer 192.0.2.11")
	ls.MarkFailure(2, 1, errors.New("no answer"))
	check("one is down", "nas 192.0.2.40", "printer 192.0.2.11")
	ls.MarkFailure(1, 1, errors.New("no answer"))
	check("both are down", "nas 192.0.2.10", "nas 192.0.2.40", "nas.lan 192.0.2.10", "printer 192.0.2.11")
}

func TestLocalNameIs(t *testing.T) {
	tests := []struct {
		name, domain, host string
		want               bool
	}{
		{"nas", "lan", "nas", true},
		{"nas", "lan", "NAS.lan.", true},
		{"nas.lan", "lan", "nas", true},
		{"nas.lan", "", "nas", false},
		{"nas.example.com", "lan", "nas", false}, // often a reverse proxy
		{"nas.lan", "lan", "nas-2", false},
		{"nas", "lan", "", false},
	}
	for _, tt := range tests {
		if got := (LocalName{Name: tt.name, Domain: tt.domain}).Is(tt.host); got != tt.want {
			t.Errorf("%s (domain %q) is %q: %v", tt.name, tt.domain, tt.host, got)
		}
	}
}
