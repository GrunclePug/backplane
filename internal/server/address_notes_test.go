package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func TestCompareAddresses(t *testing.T) {
	lan := store.Network{ID: 1, CIDR: "192.0.2.0/24", Gateway: "192.0.2.1", DNS: "192.0.2.2, 192.0.2.3"}
	lan6 := store.Network{ID: 3, CIDR: "2001:db8::/64", Gateway: "2001:DB8::1"}
	atSite := []store.Network{lan, {ID: 2, CIDR: "198.51.100.0/24", Gateway: "198.51.100.1"}, lan6}
	plannedDevice := int64(9)
	alloc := func(netID int64, ip, host, mac, status string) store.IPAllocation {
		return store.IPAllocation{NetworkID: netID, IP: ip, Hostname: host, MAC: mac, Status: status}
	}
	name := func(name string, addrs ...string) integrations.LocalName {
		return integrations.LocalName{Name: name, Domain: "lan", Addrs: addrs}
	}
	nas := alloc(1, "192.0.2.10", "nas", "02:00:5e:00:00:10", "static")

	tests := []struct {
		name     string
		netw     store.Network // lan if it's left out
		allocs   []store.IPAllocation
		names    []integrations.LocalName
		leases   []store.LiveLease
		moved    []views.NameNote
		unlisted []views.UnlistedNote
		leased   []views.LeaseNote
	}{
		{name: "DNS and list agree", allocs: []store.IPAllocation{nas}, names: []integrations.LocalName{name("nas.lan", "192.0.2.10")}},
		{
			name:   "two forms of a name on two servers are one contradiction",
			allocs: []store.IPAllocation{nas},
			names:  []integrations.LocalName{name("nas.lan", "192.0.2.40"), name("nas", "192.0.2.40"), name("nas.lan", "192.0.2.40")},
			moved:  []views.NameNote{{Names: []string{"nas", "nas.lan"}, DNS: []string{"192.0.2.40"}, Host: "nas", Listed: []string{"192.0.2.10"}}},
		},
		{
			name:   "only the second server is wrong",
			allocs: []store.IPAllocation{nas},
			names:  []integrations.LocalName{name("nas.lan", "192.0.2.10"), name("nas.lan", "192.0.2.40")},
			moved:  []views.NameNote{{Names: []string{"nas.lan"}, DNS: []string{"192.0.2.40"}, Host: "nas", Listed: []string{"192.0.2.10"}}},
		},
		{
			name:   "one address in common is enough, also in another network",
			allocs: []store.IPAllocation{nas, alloc(2, "198.51.100.10", "nas", "", "static")},
			names:  []integrations.LocalName{name("nas.lan", "198.51.100.10")},
		},
		{
			name:   "a machine that is only listed with IPv4 may have IPv6 in DNS",
			allocs: []store.IPAllocation{nas},
			names:  []integrations.LocalName{name("nas.lan", "192.0.2.10", "2001:db8::10")},
		},
		{
			name:   "machines behind a reverse proxy, and a router with an address in every network",
			allocs: []store.IPAllocation{nas, alloc(1, "192.0.2.5", "proxy", "", "static"), alloc(1, "192.0.2.12", "photos", "", "static"), alloc(1, "192.0.2.1", "router", "", "static")},
			names:  []integrations.LocalName{name("proxy.lan", "192.0.2.5"), name("nas.lan", "192.0.2.5"), name("photos.lan", "192.0.2.5"), name("router.lan", "198.51.100.1")},
		},
		{
			name:   "IPv4 agrees, and one of several IPv6 addresses is listed",
			netw:   lan6,
			allocs: []store.IPAllocation{nas, alloc(3, "2001:db8::10", "nas", "", "static")},
			names:  []integrations.LocalName{name("nas.lan", "192.0.2.10", "fd00::10")},
		},
		{
			name:   "a good IPv6 address doesn't hide a wrong IPv4 address",
			allocs: []store.IPAllocation{nas, alloc(3, "2001:db8::10", "nas", "", "static")},
			names:  []integrations.LocalName{name("nas.lan", "203.0.113.10", "2001:db8::10")},
			moved:  []views.NameNote{{Names: []string{"nas.lan"}, DNS: []string{"203.0.113.10"}, Host: "nas", Listed: []string{"192.0.2.10"}}},
		},
		{
			name:   "both versions differ, and each network shows its own",
			netw:   lan6,
			allocs: []store.IPAllocation{nas, alloc(3, "2001:db8::10", "nas", "", "static")},
			names:  []integrations.LocalName{name("nas.lan", "192.0.2.40", "2001:db8::40")},
			moved:  []views.NameNote{{Names: []string{"nas.lan"}, DNS: []string{"2001:db8::40"}, Host: "nas", Listed: []string{"2001:db8::10"}}},
		},
		{
			name:     "the gateway in another spelling",
			netw:     lan6,
			names:    []integrations.LocalName{name("router.lan", "2001:db8::1"), name("cam.lan", "2001:db8::20")},
			unlisted: []views.UnlistedNote{{IP: "2001:db8::20", Names: []string{"cam.lan"}}},
		},
		{
			name:   "two servers with the same addresses in another order",
			allocs: []store.IPAllocation{nas},
			names:  []integrations.LocalName{name("nas.lan", "192.0.2.41", "192.0.2.40"), name("nas.lan", "192.0.2.40", "192.0.2.41")},
			moved:  []views.NameNote{{Names: []string{"nas.lan"}, DNS: []string{"192.0.2.40", "192.0.2.41"}, Host: "nas", Listed: []string{"192.0.2.10"}}},
		},
		{
			name:   "a contradiction in another network stays there",
			allocs: []store.IPAllocation{alloc(2, "198.51.100.10", "cam", "", "static")},
			names:  []integrations.LocalName{name("cam.lan", "198.51.100.40")},
		},
		{
			name:   "aliases and public names may lead to a proxy",
			allocs: []store.IPAllocation{nas, alloc(1, "192.0.2.5", "proxy", "", "static")},
			names: []integrations.LocalName{
				{Name: "nas.lan", Domain: "lan", Addrs: []string{"192.0.2.5"}, Alias: true},
				name("nas.example.com", "192.0.2.5"),
			},
		},
		{
			name:   "a planned device doesn't contradict what is in use",
			allocs: []store.IPAllocation{{NetworkID: 1, IP: "192.0.2.11", Hostname: "nas", MAC: "02:00:5e:00:00:11", Status: "reserved", DeviceID: &plannedDevice}},
			names:  []integrations.LocalName{name("nas.lan", "192.0.2.11"), name("nas", "192.0.2.11")},
			leases: []store.LiveLease{{IP: "192.0.2.11", MAC: "02:00:5e:00:00:99"}},
		},
		{
			name: "addresses that only DNS knows, without those of the network itself and other networks",
			names: []integrations.LocalName{
				name("printer.lan", "192.0.2.100"), name("cam.lan", "192.0.2.20"), name("camera", "192.0.2.20"),
				name("router.lan", "192.0.2.1"), name("pi.hole", "192.0.2.3"), name("far.lan", "203.0.113.9"),
			},
			unlisted: []views.UnlistedNote{{IP: "192.0.2.20", Names: []string{"cam.lan", "camera"}}, {IP: "192.0.2.100", Names: []string{"printer.lan"}}},
		},
		{
			name: "a lease for an address that belongs to someone else",
			allocs: []store.IPAllocation{
				nas,
				alloc(1, "192.0.2.21", "phone", "02:00:5e:00:00:21", "dhcp"), // may change
				alloc(1, "192.0.2.22", "tv", "02-00-5E-00-00-22", "reserved"),
				alloc(1, "192.0.2.23", "desk", "", "static"),
			},
			leases: []store.LiveLease{
				{IP: "192.0.2.10", MAC: "02:00:5e:00:00:77", Hostname: "laptop"},
				{IP: "192.0.2.10", MAC: "02:00:5e:00:00:77", Hostname: "laptop"},
				{IP: "192.0.2.10"},
				{IP: "192.0.2.10", MAC: "02:00:5e:00:00:79", Hostname: "NAS"}, // its other network card
				{IP: "192.0.2.21", MAC: "02:00:5e:00:00:78"},
				{IP: "192.0.2.22", MAC: "02:00:5e:00:00:22"},
				{IP: "192.0.2.23", MAC: "02:00:5e:00:00:23"},
			},
			leased: []views.LeaseNote{{IP: "192.0.2.10", Host: "nas", MAC: "02:00:5e:00:00:10", LeaseHost: "laptop", LeaseMAC: "02:00:5e:00:00:77"}},
		},
		{
			name:   "a conflict that the page shows already",
			allocs: []store.IPAllocation{{NetworkID: 1, IP: "192.0.2.10", MAC: "02:00:5e:00:00:10", Status: "static", ConflictMAC: "02:00:5e:00:00:77"}},
			leases: []store.LiveLease{{IP: "192.0.2.10", MAC: "02:00:5e:00:00:77"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			netw := tt.netw
			if netw.ID == 0 {
				netw = lan
			}
			got := compareAddresses(netw, atSite, tt.allocs, map[int64]bool{plannedDevice: true}, tt.names, tt.leases)
			if !reflect.DeepEqual(got.Moved, tt.moved) {
				t.Errorf("moved = %+v\nwant %+v", got.Moved, tt.moved)
			}
			if !reflect.DeepEqual(got.Unlisted, tt.unlisted) {
				t.Errorf("unlisted = %+v\nwant %+v", got.Unlisted, tt.unlisted)
			}
			if !reflect.DeepEqual(got.Leases, tt.leased) {
				t.Errorf("leases = %+v\nwant %+v", got.Leases, tt.leased)
			}
		})
	}
}

// newPihole answers like a Pi-hole 6 that knows machines of the demo network.
func newPihole(t *testing.T) *httptest.Server {
	t.Helper()
	pihole := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth":
			if body, _ := io.ReadAll(r.Body); !strings.Contains(string(body), `"PIHOLE_APP_PASSWORD"`) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"session":{"valid":true,"sid":"PIHOLE_SESSION","validity":1800}}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/auth":
			w.WriteHeader(http.StatusNoContent)
		case r.Header.Get("X-FTL-SID") != "PIHOLE_SESSION":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/api/config/dns":
			_, _ = io.WriteString(w, `{"config":{"dns":{"hosts":["192.0.2.10 nas-01.lan","192.0.2.40 pve-01.lan","192.0.2.41 printer.lan"],
				"cnameRecords":["files.lan,nas-01.lan"],"domain":{"name":"lan","local":true}}}}`)
		case r.URL.Path == "/api/dhcp/leases":
			_, _ = io.WriteString(w, `{"leases":[{"expires":0,"name":"laptop","hwaddr":"02:00:5e:00:00:77","ip":"192.0.2.10","clientid":"*"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(pihole.Close)
	return pihole
}

func TestPiholeFromTheFormToThePages(t *testing.T) {
	srv, st, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	pihole := newPihole(t)
	do := func(method, path string, form url.Values) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		out, _ := url.QueryUnescape(rec.Header().Get("Location"))
		return rec.Code, out + rec.Body.String()
	}
	wantText := func(what, got string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(strings.Join(strings.Fields(got), " "), w) {
				t.Errorf("%s doesn't say %q", what, w)
			}
		}
	}

	nets, err := st.ListNetworks(t.Context())
	if err != nil || len(nets) == 0 {
		t.Fatalf("networks: %v, %v", nets, err)
	}
	ipam := fmt.Sprintf("/ipam?network=%d", nets[0].ID)
	if _, before := do(http.MethodGet, ipam, nil); strings.Contains(before, "In DNS") || strings.Contains(before, "data-note") {
		t.Error("the page talks about DNS without a DNS server")
	}

	_, out := do(http.MethodPost, "/integrations", url.Values{
		"kind": {"pihole"}, "name": {"Pi-hole"}, "site_id": {fmt.Sprint(nets[0].SiteID)}, "base_url": {pihole.URL + "/admin"}, "api_key": {"PIHOLE_APP_PASSWORD"},
	})
	wantText("connecting", out, "Connected and synced Pi-hole")
	ints, err := st.ListIntegrations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	id := ints[len(ints)-1].ID

	_, page := do(http.MethodGet, "/integrations", nil)
	wantText("the integrations page", page, "Connected, with 4 DNS records and 1 DHCP lease.", "Backplane can read local DNS records and DHCP leases with it.")
	_, out = do(http.MethodPost, fmt.Sprintf("/integrations/%d/test", id), url.Values{})
	wantText("the test", out, "Pi-hole answers, with 4 DNS records and 1 DHCP lease.")

	_, page = do(http.MethodGet, ipam, nil)
	wantText("the network", page,
		"In DNS: files.lan, nas-01.lan",
		"DNS has another address for 1 machine", "pve-01.lan leads to 192.0.2.40, but pve-01 is listed with 192.0.2.11.",
		"DHCP gave 192.0.2.10 to another device", "laptop (02:00:5e:00:00:77) has a lease for it.",
		"1 more address in DNS", "printer.lan",
	)

	devices, err := st.ListAllDevices(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	inspector := ""
	for _, d := range devices {
		if d.Name == "nas-01" {
			inspector = fmt.Sprintf("/racks/%d/devices/%d/inspector", d.RackID, d.ID)
		}
	}
	_, device := do(http.MethodGet, inspector, nil)
	wantText("the device", device, "<dt>In DNS</dt><dd>files.lan, nas-01.lan</dd>")

	// A second Pi-hole that is kept the same says nothing new, neither twice nor as a contradiction.
	_, out = do(http.MethodPost, "/integrations", url.Values{
		"kind": {"pihole"}, "name": {"Second"}, "site_id": {fmt.Sprint(nets[0].SiteID)}, "base_url": {newPihole(t).URL}, "api_key": {"PIHOLE_APP_PASSWORD"},
	})
	wantText("connecting the second", out, "Connected and synced Second")
	if n := len(srv.ints.Live().ListDNSRecords()); n != 8 {
		t.Fatalf("%d records, want those of both", n)
	}
	if _, both := do(http.MethodGet, ipam, nil); both != page {
		t.Errorf("the network looks different with a second Pi-hole:\n%s", both)
	}
	if _, both := do(http.MethodGet, inspector, nil); strings.Count(both, "files.lan") != strings.Count(device, "files.lan") {
		t.Error("the device shows names twice with a second Pi-hole")
	}

	// Without a new password, the old one stays.
	do(http.MethodPost, fmt.Sprintf("/integrations/%d/update", id), url.Values{"name": {"DNS"}, "base_url": {pihole.URL}, "enabled": {"1"}})
	if it, err := st.GetIntegration(t.Context(), id); err != nil || it.Name != "DNS" || it.APIKey != "PIHOLE_APP_PASSWORD" {
		t.Errorf("after saving: %+v, %v", it, err)
	}

	for _, path := range []string{"/backups/config.json", "/integrations", "/audit", ipam} {
		code, body := do(http.MethodGet, path, nil)
		if code != http.StatusOK {
			t.Errorf("%s returned %d", path, code)
		}
		for _, secret := range []string{"PIHOLE_APP_PASSWORD", "PIHOLE_SESSION"} {
			if strings.Contains(body, secret) {
				t.Errorf("%s gives away %s", path, secret)
			}
		}
	}
}
