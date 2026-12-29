package integrations

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

// A controller whose local account comes and goes. Two switches, an access point on one of them, and
// clients of which the API knows some, but none of their ports.
func TestUniFiKeepsWhatOnlyTheLocalAccountReports(t *testing.T) {
	const (
		site    = "/proxy/network/integration/v1/sites/site-1"
		classic = "/proxy/network/api/s/default"
	)
	var (
		login, stations = true, true
		apiClients      = true
		detail          = true
		uplink          = "sw"
		clients         string
	)
	const everyone = `{"id":"c-nas","name":"nas","type":"WIRED","macAddress":"02:00:5e:00:00:10","ipAddress":"192.0.2.10","uplinkDeviceId":"sw"},
		{"id":"c-pi","name":"pi","type":"WIRED","macAddress":"02:00:5e:00:00:11","ipAddress":"192.0.2.11"},
		{"id":"c-phone","name":"phone","type":"WIRELESS","macAddress":"02:00:5e:00:00:12","ipAddress":"192.0.2.12","uplinkDeviceId":"ap"}`
	clients = everyone
	page := func(data string) string {
		return `{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[` + data + `]}`
	}
	ports := func(n int) string {
		var out []string
		for i := range n {
			out = append(out, fmt.Sprintf(`{"idx":%d,"state":"UP","connector":"RJ45","speedMbps":1000}`, i+1))
		}
		return `"interfaces":{"ports":[` + strings.Join(out, ",") + `]}`
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := ""
		switch r.URL.Path {
		case "/api/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: "session"})
			body = `{}`
		case "/proxy/network/integration/v1/sites":
			body = page(`{"id":"site-1","internalReference":"default","name":"Default"}`)
		case site + "/devices":
			body = page(`{"id":"sw","name":"sw","macAddress":"02:00:5e:00:00:01","state":"ONLINE"},
				{"id":"sw2","name":"sw2","macAddress":"02:00:5e:00:00:02","state":"ONLINE"},
				{"id":"ap","name":"ap","macAddress":"02:00:5e:00:00:03","state":"ONLINE"},
				{"id":"plug","name":"plug","macAddress":"02:00:5e:00:00:04","state":"ONLINE"}`)
		case site + "/devices/sw":
			body = `{` + ports(5) + `}`
		case site + "/devices/sw2":
			body = `{"uplink":{"deviceId":"sw"},` + ports(2) + `}`
		case site + "/devices/ap":
			if detail {
				body = `{"uplink":{"deviceId":"` + uplink + `"},` + ports(1) + `}`
			}
		case site + "/devices/plug":
			body = `{}`
		case site + "/clients":
			if apiClients {
				body = page(clients)
			}
		case classic + "/stat/device":
			body = `{"data":[
				{"mac":"02:00:5e:00:00:01","lldp_table":[
					{"local_port_idx":1,"chassis_id":"02:00:5e:00:00:03","port_id":"Port 1","sys_name":"ap"},
					{"local_port_idx":4,"chassis_id":"02:00:5e:00:00:99","port_id":"eno1","sys_name":"server"}]},
				{"mac":"02:00:5e:00:00:02","uplink":{"uplink_mac":"02:00:5e:00:00:01","uplink_remote_port":5,"port_idx":2,"speed":1000}},
				{"mac":"02:00:5e:00:00:04","outlet_table":[{"index":1,"name":"Modem","relay_state":true}]}]}`
		case classic + "/stat/sta":
			if stations {
				body = `{"data":[
					{"mac":"02:00:5e:00:00:10","name":"nas","is_wired":true,"sw_mac":"02:00:5e:00:00:01","sw_port":2},
					{"mac":"02:00:5e:00:00:11","name":"pi","is_wired":true,"sw_mac":"02:00:5e:00:00:01","sw_port":3},
					{"mac":"02:00:5e:00:00:12","name":"phone","ap_mac":"02:00:5e:00:00:03","essid":"Home"},
					{"mac":"02:00:5e:00:00:13","name":"printer","ip":"192.0.2.13","is_wired":true,"sw_mac":"02:00:5e:00:00:01","sw_port":3}]}`
			}
		}
		if strings.HasSuffix(r.URL.Path, "/statistics/latest") {
			body = `{}`
		}
		if !login && (r.URL.Path == "/api/auth/login" || strings.HasPrefix(r.URL.Path, classic)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if body == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	live := NewLiveStore()
	u := &UniFiProvider{}
	cfg := store.Integration{ID: 1, SiteID: 1, Kind: "unifi", BaseURL: srv.URL, APIKey: "k", LocalUsername: "local", LocalPassword: "p", InsecureTLS: true}
	var worked time.Time // the last poll with everything
	poll := func() IntegrationSnapshot {
		t.Helper()
		var prev *IntegrationSnapshot
		if snap, ok := live.Snapshot(cfg.ID); ok {
			prev = &snap
		}
		payload, err := u.Poll(t.Context(), srv.Client(), cfg, prev)
		if err != nil {
			t.Fatal(err)
		}
		_, next := live.ReplaceSuccess(cfg.ID, cfg.SiteID, payload)
		return next
	}
	check := func(when string, snap IntegrationSnapshot, wantLinks, wantClients string) {
		t.Helper()
		old := func(seen time.Time) string {
			switch {
			case seen.IsZero():
				return ""
			case seen.Equal(worked):
				return " (old)"
			}
			return " (from " + seen.String() + ")"
		}
		var links, clients []string
		for _, l := range snap.Links {
			links = append(links, fmt.Sprintf("%s.%d-%s.%d%s", l.DeviceAExtID, l.PortAIdx, l.DeviceBExtID, l.PortBIdx, old(l.LastSeen)))
		}
		for _, p := range snap.PortsByDev["sw"] {
			if p.LLDPNeighborName != "" {
				links = append(links, fmt.Sprintf("sw.%d>%s%s", p.PortIdx, p.LLDPNeighborName, old(p.NeighborSeen)))
			}
			for _, c := range p.ConnectedClients {
				if !slices.ContainsFunc(snap.Clients, func(o store.LiveClient) bool {
					return o.MAC == c.MAC && o.UplinkPortIdx == p.PortIdx && o.LastSeen.Equal(c.LastSeen) && o.PortSeen.Equal(c.PortSeen)
				}) {
					t.Errorf("%s: port %d has %+v, which isn't what the list says", when, p.PortIdx, c)
				}
			}
		}
		for _, c := range snap.Clients {
			clients = append(clients, fmt.Sprintf("%s%s %s.%d%s", c.Name, old(c.LastSeen), c.UplinkDeviceID, c.UplinkPortIdx, old(c.PortSeen)))
			if on := snap.PortsByDev["sw"][c.UplinkPortIdx]; c.UplinkDeviceID == "sw" && c.UplinkPortIdx > 0 && !slices.ContainsFunc(on.ConnectedClients, func(o store.LiveClient) bool { return o.MAC == c.MAC }) {
				t.Errorf("%s: %s isn't on its port", when, c.Name)
			}
		}
		slices.Sort(links)
		slices.Sort(clients)
		if got := strings.Join(links, ", "); got != wantLinks {
			t.Errorf("%s: links\n got %s\nwant %s", when, got, wantLinks)
		}
		if got := strings.Join(clients, ", "); got != wantClients {
			t.Errorf("%s: clients\n got %s\nwant %s", when, got, wantClients)
		}
		o := snap.OutletsByDev["plug"]
		if len(o) != 1 || !o[0].RelayState || o[0].CanToggle == !login || !login && !o[0].LastSeen.Equal(worked) || login && !o[0].LastSeen.IsZero() {
			t.Errorf("%s: outlets = %+v", when, o)
		}
		if (len(snap.PartialErrors) > 0) != (!login || !stations || !apiClients || !detail) {
			t.Errorf("%s: problems = %q", when, snap.PartialErrors)
		}
	}
	const (
		links   = "ap.0-sw.0, ap.1-sw.1, sw.1>ap, sw.4>server, sw.5-sw2.2, sw2.0-sw.0"
		onPorts = "nas sw.2, phone ap.0, pi sw.3, printer sw.3"

		oldLinks   = "ap.0-sw.0, ap.1-sw.1 (old), sw.1>ap (old), sw.4>server (old), sw.5-sw2.2 (old), sw2.0-sw.0"
		oldOnPorts = "nas sw.2 (old), phone ap.0, pi sw.3 (old), printer (old) sw.3"
	)
	snap := poll()
	worked = snap.LastSuccessAt
	check("everything answers", snap, links, onPorts)

	stations = false
	check("without the clients", poll(), links, oldOnPorts)
	stations = true
	snap = poll()
	worked = snap.LastSuccessAt
	check("everything answers again", snap, links, onPorts)

	login = false
	check("without the local account", poll(), oldLinks, oldOnPorts)
	check("still without it", poll(), oldLinks, oldOnPorts)
	apiClients = false
	kept := poll()
	apiClients = true
	if len(kept.Clients) != 4 || slices.ContainsFunc(kept.Clients, func(c store.LiveClient) bool { return c.LastSeen.IsZero() }) {
		t.Errorf("without either list, clients = %+v", kept.Clients)
	}
	check("with the list of the API again", poll(), oldLinks, oldOnPorts)

	// What the API says now counts more: the nas is gone, the pi is on another switch, and so is the access point.
	clients = strings.Replace(everyone, `"id":"c-nas","name":"nas","type":"WIRED","macAddress":"02:00:5e:00:00:10"`, `"id":"c-new","name":"new","type":"WIRED","macAddress":"02:00:5e:00:00:14"`, 1)
	clients = strings.Replace(clients, `"ipAddress":"192.0.2.11"`, `"ipAddress":"192.0.2.11","uplinkDeviceId":"sw2"`, 1)
	uplink = "sw2"
	movedLinks, movedClients := "ap.0-sw2.0, sw.4>server (old), sw.5-sw2.2 (old), sw2.0-sw.0", "new sw.0, phone ap.0, pi sw2.0, printer (old) sw.3"
	check("after a change", poll(), movedLinks, movedClients)
	detail = false
	moved := poll()
	detail = true
	if i := slices.IndexFunc(moved.Links, func(l store.DiscoveredLink) bool { return l.DeviceAExtID == "ap" }); i < 0 || moved.Links[i].DeviceBExtID != "sw2" || moved.Links[i].LastSeen.IsZero() {
		t.Errorf("without the details of the access point, links = %+v", moved.Links)
	}

	login, uplink, clients = true, "sw", everyone
	check("with the local account again", poll(), links, onPorts)
}

func TestFailedPollDatesClientsAndLinks(t *testing.T) {
	live := NewLiveStore()
	before := time.Now().Add(-time.Hour)
	_, first := live.ReplaceSuccess(1, 1, store.SnapshotPayload{
		Clients: []store.LiveClient{{Name: "nas"}, {Name: "printer", LastSeen: before}},
		Links:   []store.DiscoveredLink{{Source: "uplink"}, {Source: "lldp", LastSeen: before}},
	})
	for range 2 {
		snap := live.MarkFailure(1, 1, errors.New("no answer"))
		if c := snap.Clients; !c[0].LastSeen.Equal(first.LastSuccessAt) || !c[1].LastSeen.Equal(before) {
			t.Errorf("clients = %+v", c)
		}
		if l := snap.Links; !l[0].LastSeen.Equal(first.LastSuccessAt) || !l[1].LastSeen.Equal(before) {
			t.Errorf("links = %+v", l)
		}
	}
}
