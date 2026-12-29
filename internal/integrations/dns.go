package integrations

import (
	"slices"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
)

// LocalName is a name that one local DNS server answers by itself, with the addresses it gives.
type LocalName struct {
	Name   string
	Domain string // the server's own domain, which its short names belong to
	Addrs  []string
	Alias  bool // leads to another name, not to an address
}

// Is reports whether n is the name of host. Only the server's own domain may make a difference:
// nas.example.com can be something else than nas, for example a reverse proxy in front of it.
func (n LocalName) Is(host string) bool {
	host = dnsName(host)
	return host != "" && (host == n.Name || host == otherForm(n.Name, n.Domain))
}

// otherForm is name without the server's own domain, or with it if name doesn't have it.
func otherForm(name, domain string) string {
	if domain == "" {
		return name
	}
	if short, ok := strings.CutSuffix(name, "."+domain); ok {
		return short
	}
	return name + "." + domain
}

// dnsName is how names are compared: in lower case and without the dot at the end.
func dnsName(s string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
}

// LocalNames returns the names that the DNS servers of a site answer by themselves. Of one that went
// silent, only those that no other server has count: the others may have got a new address since.
func (ls *LiveStore) LocalNames(siteID int64) []LocalName {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out, silent []LocalName
	for _, snap := range ls.snaps {
		if snap.SiteID != siteID {
			continue
		}
		names := resolveNames(snap.DNSRecords, activeLeases(snap))
		if snap.Failures > 0 {
			silent = append(silent, names...)
		} else {
			out = append(out, names...)
		}
	}
	answered := out
	for _, n := range silent {
		if !slices.ContainsFunc(answered, func(a LocalName) bool { return a.Is(n.Name) || n.Is(a.Name) }) {
			out = append(out, n)
		}
	}
	return out
}

// ListDNSRecords returns the records of every local DNS server.
func (ls *LiveStore) ListDNSRecords() []store.LiveDNSRecord {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.LiveDNSRecord
	for _, snap := range ls.snaps {
		out = append(out, snap.DNSRecords...)
	}
	return out
}

// ListLeases returns the addresses that DHCP servers have given out at a site, or at every site
// if siteID is 0.
func (ls *LiveStore) ListLeases(siteID int64) []store.LiveLease {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	var out []store.LiveLease
	for _, snap := range ls.snaps {
		if siteID == 0 || snap.SiteID == siteID {
			out = append(out, activeLeases(snap)...)
		}
	}
	return out
}

// activeLeases leaves out what ran out since the last answer of a server that is gone.
func activeLeases(snap *IntegrationSnapshot) []store.LiveLease {
	return slices.DeleteFunc(slices.Clone(snap.Leases), store.LiveLease.Over)
}

// resolveNames follows the records of one server to addresses. An alias can lead to a machine
// that is only known from its lease. Names that lead out of the local network have no address.
func resolveNames(records []store.LiveDNSRecord, leases []store.LiveLease) []LocalName {
	var names []LocalName
	seen := make(map[string]bool, len(records))
	addrs, targets, leased := make(map[string][]string), make(map[string]string), make(map[string][]string)
	for _, r := range records {
		if !seen[r.Name] {
			seen[r.Name] = true
			names = append(names, LocalName{Name: r.Name, Domain: r.Domain})
		}
		if r.Type == "CNAME" {
			targets[r.Name] = r.Value
		} else if !slices.Contains(addrs[r.Name], r.Value) {
			addrs[r.Name] = append(addrs[r.Name], r.Value)
		}
	}
	for _, l := range leases {
		leased[l.Hostname] = append(leased[l.Hostname], l.IP)
	}
	find := func(name, domain string) []string {
		for _, form := range []string{name, otherForm(name, domain)} {
			if found := slices.Concat(addrs[form], leased[form]); len(found) > 0 {
				return found
			}
		}
		return nil
	}

	for i, n := range names {
		found := addrs[n.Name]
		names[i].Alias = len(found) == 0
		name := n.Name
		for hops := 0; hops < 10 && len(found) == 0; hops++ { // aliases may form a circle
			if name = targets[name]; name == "" {
				break
			}
			found = find(name, n.Domain)
		}
		names[i].Addrs = found
	}
	return names
}
