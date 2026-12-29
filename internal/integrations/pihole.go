package integrations

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// PiholeProvider reads the local DNS records and DHCP leases of Pi-hole 6 or newer. It never
// changes anything there, so an app password without the right to change settings is enough.
//
// It keeps its session between polls, because Pi-hole has room for only a few of them, which the
// owner's browser needs too.
type PiholeProvider struct {
	mu       sync.Mutex
	sessions map[*http.Client]piholeSession
}

type piholeSession struct{ root, sid string }

func piholeRootURL(baseURL string) (string, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		return "", errors.New("the address of the Pi-hole is required")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("the Pi-hole address isn't a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("the Pi-hole address starts with %s://, but only https:// and http:// work", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("the Pi-hole address has no host")
	}
	// People copy the address of a page of the web interface, which is next to the API.
	path, _, _ := strings.Cut(strings.TrimRight(u.Path, "/")+"/", "/admin/")
	path = strings.TrimRight(path, "/")
	for _, suffix := range []string{"/login", "/api"} {
		path = strings.TrimSuffix(path, suffix)
	}
	return u.Scheme + "://" + u.Host + path, nil
}

// Poll reads the DNS settings, which hold the local records, and the DHCP leases.
func (p *PiholeProvider) Poll(ctx context.Context, client *http.Client, cfg store.Integration, prev *IntegrationSnapshot) (store.SnapshotPayload, error) {
	root, err := piholeRootURL(cfg.BaseURL)
	if err != nil {
		return store.SnapshotPayload{}, err
	}

	var settings struct {
		Config struct {
			DNS *struct {
				Hosts        []string     `json:"hosts"`
				CNAMERecords []string     `json:"cnameRecords"`
				Domain       piholeDomain `json:"domain"`
			} `json:"dns"`
		} `json:"config"`
	}
	if err := p.get(ctx, client, cfg, root, "/api/config/dns", &settings); err != nil {
		return store.SnapshotPayload{}, err
	}
	dns := settings.Config.DNS
	if dns == nil {
		return store.SnapshotPayload{}, errors.New("the answer has no DNS settings: Pi-hole 6 or newer is needed")
	}

	snap := store.SnapshotPayload{Capabilities: []string{"dns_records"}}
	domain := dnsName(string(dns.Domain))
	for _, entry := range dns.Hosts {
		snap.DNSRecords = append(snap.DNSRecords, piholeHostRecords(entry, domain)...)
	}
	for _, entry := range dns.CNAMERecords {
		snap.DNSRecords = append(snap.DNSRecords, piholeCNAMERecords(entry, domain)...)
	}

	var dhcp struct {
		Leases []struct {
			Expires int64  `json:"expires"` // 0 for never
			Name    string `json:"name"`
			HWAddr  string `json:"hwaddr"`
			IP      string `json:"ip"`
		} `json:"leases"`
	}
	if err := p.get(ctx, client, cfg, root, "/api/dhcp/leases", &dhcp); err != nil {
		snap.PartialErrors = append(snap.PartialErrors, fmt.Sprintf("DHCP leases: %v", err))
		dhcp.Leases = nil // a part of them may be there
		if prev != nil {
			snap.Leases = prev.Leases
		}
	}
	for _, l := range dhcp.Leases {
		addr, err := netip.ParseAddr(l.IP)
		if err != nil {
			continue
		}
		lease := store.LiveLease{IP: addr.String()}
		if l.Expires > 0 {
			lease.Expires = time.Unix(l.Expires, 0)
		}
		if lease.Over() { // Pi-hole keeps listing old leases after its DHCP server was turned off
			continue
		}
		// A DHCPv6 lease has another kind of number here, and "*" stands for no name.
		if mac, err := net.ParseMAC(l.HWAddr); err == nil && len(mac) == 6 {
			lease.MAC = mac.String()
		}
		if l.Name != "*" {
			lease.Hostname = dnsName(l.Name)
		}
		snap.Leases = append(snap.Leases, lease)
	}
	return snap, nil
}

// ExecuteAction refuses everything: the Pi-hole integration only reads.
func (p *PiholeProvider) ExecuteAction(_ context.Context, _ *http.Client, _ store.Integration, req ActionRequest) (ActionResult, error) {
	return ActionResult{Status: "error"}, fmt.Errorf("the Pi-hole integration is read-only and can't do %q", req.Action)
}

// piholeDomain is Pi-hole's own domain. The first releases of Pi-hole 6 give only its name.
type piholeDomain string

func (d *piholeDomain) UnmarshalJSON(data []byte) error {
	var name string
	if json.Unmarshal(data, &name) == nil {
		*d = piholeDomain(name)
		return nil
	}
	var object struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &object); err != nil {
		return err
	}
	*d = piholeDomain(object.Name)
	return nil
}

// piholeHostRecords reads a local record: "IP HOSTNAME [HOSTNAME ...]", as in a hosts file.
func piholeHostRecords(entry, domain string) []store.LiveDNSRecord {
	entry, _, _ = strings.Cut(entry, "#")
	fields := strings.Fields(entry)
	if len(fields) < 2 {
		return nil
	}
	addr, err := netip.ParseAddr(fields[0])
	if err != nil {
		return nil
	}
	kind := "A"
	if addr.Is6() {
		kind = "AAAA"
	}
	var out []store.LiveDNSRecord
	for _, name := range fields[1:] {
		out = append(out, store.LiveDNSRecord{Name: dnsName(name), Type: kind, Value: addr.String(), Domain: domain})
	}
	return out
}

// piholeCNAMERecords reads an alias: "<cname>,[<cname>,...]<target>[,<TTL>]".
func piholeCNAMERecords(entry, domain string) []store.LiveDNSRecord {
	entry, _, _ = strings.Cut(entry, "#")
	parts := strings.Split(entry, ",")
	for i := range parts {
		parts[i] = dnsName(parts[i])
	}
	if len(parts) >= 3 {
		if _, err := strconv.ParseUint(parts[len(parts)-1], 10, 32); err == nil {
			parts = parts[:len(parts)-1]
		}
	}
	target := parts[len(parts)-1]
	var out []store.LiveDNSRecord
	for _, name := range parts[:len(parts)-1] {
		if name != "" && target != "" {
			out = append(out, store.LiveDNSRecord{Name: name, Type: "CNAME", Value: target, Domain: domain})
		}
	}
	return out
}

// get reads path with the client's session, and logs in if there is none or if Pi-hole no longer
// accepts it.
func (p *PiholeProvider) get(ctx context.Context, client *http.Client, cfg store.Integration, root, path string, out any) error {
	if cfg.APIKey == "" { // a Pi-hole without a password lets everyone in
		err := piholeDo(ctx, client, http.MethodGet, root, path, "", nil, out)
		if errors.Is(err, errUnauthorized) {
			return fmt.Errorf("add an app password if the Pi-hole has a password: %w", err)
		}
		return err
	}
	p.mu.Lock()
	sid := p.sessions[client].sid
	p.mu.Unlock()
	if sid != "" {
		if err := piholeDo(ctx, client, http.MethodGet, root, path, sid, nil, out); !errors.Is(err, errUnauthorized) {
			return err
		}
	}
	sid, err := p.login(ctx, client, cfg, root)
	if err != nil {
		return fmt.Errorf("log in: %w", err)
	}
	return piholeDo(ctx, client, http.MethodGet, root, path, sid, nil, out)
}

// login opens a session and keeps it for the client. Its ID is empty when Pi-hole has no password.
func (p *PiholeProvider) login(ctx context.Context, client *http.Client, cfg store.Integration, root string) (sid string, err error) {
	// Over http, ask without the password first: Pi-hole may only be there to redirect to https.
	if strings.HasPrefix(root, "http://") {
		if err := piholeDo(ctx, client, http.MethodGet, root, "/api/auth", "", nil, nil); err != nil && !errors.Is(err, errUnauthorized) {
			return "", err
		}
	}
	var answer struct {
		Session struct {
			Valid bool   `json:"valid"`
			SID   string `json:"sid"`
		} `json:"session"`
	}
	// A login that is cut short leaves a session that nobody can end, so only the client's own
	// timeout stops it.
	err = piholeDo(context.WithoutCancel(ctx), client, http.MethodPost, root, "/api/auth", "", map[string]string{"password": cfg.APIKey}, &answer)
	if err != nil {
		return "", err
	}
	if !answer.Session.Valid {
		return "", errors.New("no session in the answer")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessions == nil {
		p.sessions = make(map[*http.Client]piholeSession)
	}
	p.sessions[client] = piholeSession{root, answer.Session.SID}
	return answer.Session.SID, nil
}

// Logout ends the client's session, if it has one, also when ctx is done.
func (p *PiholeProvider) Logout(ctx context.Context, client *http.Client) {
	p.mu.Lock()
	s := p.sessions[client]
	delete(p.sessions, client)
	p.mu.Unlock()
	if s.sid == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	// If this fails, the session ends by itself after a while.
	_ = piholeDo(ctx, client, http.MethodDelete, s.root, "/api/auth", s.sid, nil, nil)
}

// piholeDo sends one request. Its errors carry what Pi-hole says is wrong.
func piholeDo(ctx context.Context, client *http.Client, method, root, path, sid string, body, out any) error {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, root+path, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if sid != "" {
		req.Header.Set("X-FTL-SID", sid)
	}
	// Following a redirect from http to https would send the password over http every time.
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := direct.Do(req)
	if err != nil {
		return store.WithoutURL(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if to, err := resp.Location(); err == nil && resp.StatusCode/100 == 3 {
		host := to.Host
		if to.Hostname() == "pi.hole" { // what every Pi-hole calls itself, so it may lead to another one
			host = strings.TrimSuffix(req.URL.Host, ":"+req.URL.Port())
			if port := to.Port(); port != "" {
				host += ":" + port
			}
		}
		return fmt.Errorf("the address leads to %s, so use that one", shorten(to.Scheme+"://"+host+strings.TrimSuffix(to.Path, path)))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("read the answer: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return piholeError(req.URL.Path, resp.StatusCode, raw)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s is no Pi-hole 6 API: %s", req.URL.Path, shorten(err.Error()))
	}
	return nil
}

func piholeError(path string, status int, raw []byte) error {
	// Hints aren't always text, so what can't be read is left out.
	var answer struct {
		Error struct {
			Message string `json:"message"`
			Hint    any    `json:"hint"`
		} `json:"error"`
		Session struct {
			Message string `json:"message"`
			TOTP    bool   `json:"totp"`
		} `json:"session"`
	}
	_ = json.Unmarshal(raw, &answer)
	message := cmp.Or(answer.Error.Message, answer.Session.Message, http.StatusText(status))
	if hint, ok := answer.Error.Hint.(string); ok && hint != "" {
		message += " (" + hint + ")"
	}
	message = shorten(message)
	switch {
	case status == http.StatusUnauthorized:
		if answer.Session.TOTP {
			message += "; with 2FA on, Pi-hole needs an app password here"
		}
		return fmt.Errorf("%s returned %w: %s", path, errUnauthorized, message)
	case status == http.StatusBadRequest && strings.Contains(message, "2FA"):
		return errors.New("it asks for a 2FA code: use an app password instead of your own")
	case status == http.StatusNotFound && answer.Error.Message == "":
		return fmt.Errorf("%s isn't there: Pi-hole 6 or newer is needed", path)
	}
	return fmt.Errorf("%s returned %d: %s", path, status, message)
}
