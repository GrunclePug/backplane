package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

// The demo's network lists .1, .2, .3, .10, .11 and .12, and two devices in its rack have .4 and .5.
func TestNextFreeIPSkipsAddressesInUse(t *testing.T) {
	srv, st, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	ctx := t.Context()

	nets, err := st.ListNetworks(ctx)
	if err != nil || nets[0].CIDR != "192.0.2.0/24" {
		t.Fatalf("networks: %+v, %v", nets, err)
	}
	nextIP := func(networkID int64) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/ipam/networks/%d/next-ip", networkID), nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		var got struct{ IP string }
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%d %s: %v", rec.Code, rec.Body, err)
		}
		return got.IP
	}
	if got := nextIP(nets[0].ID); got != "192.0.2.6" {
		t.Errorf("next free address = %s, want 192.0.2.6: devices in the rack have .4 and .5", got)
	}

	siteID := nets[0].SiteID
	srv.ints.Live().ReplaceSuccess(99, siteID, store.SnapshotPayload{
		Devices: []store.LiveDevice{{SiteID: siteID, IP: "192.0.2.6"}},
		Clients: []store.LiveClient{{SiteID: siteID, IP: "192.0.2.7"}},
		Guests:  []store.LiveGuest{{SiteID: siteID, IP: "192.0.2.8"}},
	})
	if got := nextIP(nets[0].ID); got != "192.0.2.9" {
		t.Errorf("next free address = %s, want 192.0.2.9: a device, a client and a VM use .6 to .8", got)
	}

	if _, err := st.CreateManagedHost(ctx, store.ManagedHost{Name: "web", Address: "192.0.2.9", SSHPort: 22, SSHUser: "backplane"}); err != nil {
		t.Fatal(err)
	}
	if got := nextIP(nets[0].ID); got != "192.0.2.13" {
		t.Errorf("next free address = %s, want 192.0.2.13: a connected machine has .9", got)
	}

	srv.ints.Live().ReplaceSuccess(98, siteID, store.SnapshotPayload{
		Leases:     []store.LiveLease{{IP: "192.0.2.13"}},
		DNSRecords: []store.LiveDNSRecord{{Name: "cam", Type: "A", Value: "192.0.2.14"}, {Name: "eye", Type: "CNAME", Value: "cam"}},
	})
	if got := nextIP(nets[0].ID); got != "192.0.2.15" {
		t.Errorf("next free address = %s, want 192.0.2.15: DHCP gave out .13 and DNS leads to .14", got)
	}

	// Another site can use the same range for other machines.
	site, err := st.CreateSite(ctx, "Branch", "branch", "")
	if err != nil {
		t.Fatal(err)
	}
	branch, err := st.CreateNetwork(ctx, store.Network{SiteID: site.ID, Name: "Branch LAN", CIDR: "192.0.2.0/24", DNS: "192.0.2.1, 192.0.2.2"})
	if err != nil {
		t.Fatal(err)
	}
	if got := nextIP(branch.ID); got != "192.0.2.3" {
		t.Errorf("next free address at another site = %s, want 192.0.2.3: the DNS servers have .1 and .2", got)
	}
}

func TestAddAddressKeepsTheOneInTheList(t *testing.T) {
	srv, st, _ := newTestServer(t)
	cookie := setupAdminCookie(t, srv)
	ctx := t.Context()

	nets, err := st.ListNetworks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	find := func(ip string) store.IPAllocation {
		t.Helper()
		allocs, err := st.ListIPAllocations(ctx, nets[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range allocs {
			if a.IP == ip {
				return a
			}
		}
		return store.IPAllocation{}
	}
	add := func(ip string) (msg string) {
		t.Helper()
		form := url.Values{"ip": {ip}, "hostname": {"new-vm"}, "status": {"reserved"}}
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/ipam/networks/%d/allocations", nets[0].ID), strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		to, err := url.Parse(rec.Header().Get("Location"))
		if err != nil || rec.Code != http.StatusSeeOther {
			t.Fatalf("%d %s: %v", rec.Code, rec.Body, err)
		}
		return to.Query().Get("err")
	}

	before := find("192.0.2.10")
	if msg := add("192.0.2.10"); !strings.Contains(msg, "192.0.2.10 is already in the list") {
		t.Errorf("adding a listed address said %q", msg)
	}
	if after := find("192.0.2.10"); after.Hostname != before.Hostname || after.MAC != before.MAC || after.Status != before.Status || after.DeviceID == nil {
		t.Errorf("adding a listed address changed it: %+v, before %+v", after, before)
	}
	if msg := add("192.0.2.200"); msg != "" || find("192.0.2.200").Hostname != "new-vm" {
		t.Errorf("adding a new address said %q and saved %+v", msg, find("192.0.2.200"))
	}
}
