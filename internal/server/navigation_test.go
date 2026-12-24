package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/store"
)

var (
	navEntryRe   = regexp.MustCompile(`data-nav="([a-z]+)"`)
	navCurrentRe = regexp.MustCompile(`data-nav="([a-z]+)" aria-current="([a-z]+)"`)
)

func TestNavigationHasOnlyPagesInUse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := newConfiguredTestServer(t, config.Config{SecureCookies: true}, nil)
	u, err := st.CreateInitialUser(ctx, "admin", "password123")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := st.CreateSession(ctx, u.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	entries := func(html string) []string {
		var out []string
		for _, m := range navEntryRe.FindAllStringSubmatch(html, -1) {
			out = append(out, m[1])
		}
		return out
	}
	optional := map[string]string{"clients": "/clients", "dashboards": "/dashboards", "ipam": "/ipam", "probes": "/probes"}

	// With nothing set up, the menu has three entries and the settings page links to the rest.
	html := get("/settings")
	if got := entries(html); !slices.Equal(got, []string{"home", "racks", "settings"}) {
		t.Errorf("entries on an empty Backplane = %v", got)
	}
	for _, path := range []string{"/integrations", "/templates", "/audit", "/backups", "/account", "/clients", "/dashboards", "/ipam", "/probes"} {
		if !strings.Contains(html, `href="`+path+`" class="group`) {
			t.Errorf("settings page doesn't link to %s", path)
		}
	}

	// The page you are on always has an entry, and exactly one entry is current.
	for path, want := range map[string][2]string{
		"/": {"home", "page"}, "/racks": {"racks", "page"}, "/settings": {"settings", "page"},
		"/clients": {"clients", "page"}, "/dashboards": {"dashboards", "page"}, "/ipam": {"ipam", "page"}, "/probes": {"probes", "page"},
		"/integrations": {"settings", "true"}, "/templates": {"settings", "true"}, "/audit": {"settings", "true"},
		"/backups": {"settings", "true"}, "/account": {"settings", "true"},
	} {
		html := get(path)
		got := navCurrentRe.FindAllStringSubmatch(html, -1)
		if len(got) != 1 || got[0][1] != want[0] || got[0][2] != want[1] {
			t.Errorf("GET %s: current entries %v, want %v", path, got, want)
		}
		if !strings.Contains(html, "data-bp-lock-now") || !strings.Contains(html, `action="/logout"`) {
			t.Errorf("GET %s has no way to lock or sign out", path)
		}
	}

	sites, err := st.ListSites(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var site int64
	if len(sites) > 0 {
		site = sites[0].ID
	} else if created, err := st.CreateSite(ctx, "Home", "", ""); err != nil {
		t.Fatal(err)
	} else {
		site = created.ID
	}
	if _, err := st.CreateIntegration(ctx, store.Integration{SiteID: site, Name: "Demo", Kind: "demo", BaseURL: "sim://local", Enabled: true, PollIntervalSec: 15}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDashboard(ctx, store.Dashboard{Name: "Wall", Slug: "wall", RefreshSec: 5, Columns: 12}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateNetwork(ctx, store.Network{SiteID: site, Name: "LAN", CIDR: "192.0.2.0/24"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProbe(ctx, store.Probe{Name: "web", Kind: "tcp", Target: "192.0.2.1:443", IntervalSec: 60, TimeoutMS: 1000, FailThreshold: 2, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	html = get("/settings")
	if got := entries(html); !slices.Equal(got, []string{"home", "racks", "clients", "dashboards", "ipam", "probes", "settings"}) {
		t.Errorf("entries with everything in use = %v", got)
	}
	for key, path := range optional {
		if strings.Contains(html, `href="`+path+`" class="group`) {
			t.Errorf("settings page still lists %s as empty", key)
		}
	}
}
