package views

import (
	"strings"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestContainersRunning(t *testing.T) {
	tests := []struct {
		name   string
		states string
		want   string
	}{
		{"all", "running running", "2 running"},
		{"one ended by itself", "running exited", "1 running"},
		{"one failed", "running crashed exited", "1 of 2 running"},
		{"one isn't healthy", "starting running", "1 of 2 running"},
		{"all stopped", "exited exited", "0 running"},
		{"the host is gone", "stale stale", "2 not seen lately"},
		{"one of the hosts is gone", "stale running", "1 of 2 running"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cs []store.LiveContainer
			for s := range strings.FieldsSeq(tt.states) {
				cs = append(cs, store.LiveContainer{State: s, Stale: s == "stale"})
			}
			if number, rest := containersRunning(cs); number+" "+rest != tt.want {
				t.Fatalf("containersRunning = %q %q, want %q", number, rest, tt.want)
			}
		})
	}
}

func TestContainersTile(t *testing.T) {
	render := func(cs ...store.LiveContainer) string {
		var b strings.Builder
		if err := containersTile(cs).Render(t.Context(), &b); err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(b.String()), " ")
	}
	web := store.LiveContainer{Host: "nas-01", Project: "ai", Name: "tailscale", State: "running"}
	db := store.LiveContainer{Host: "nas-01", Project: "photos", Name: "photos-db", State: "crashed"}
	page := render(web, db)
	if strings.Index(page, "photos-db") > strings.Index(page, "tailscale") || !strings.Contains(page, "Stopped with an error") {
		t.Errorf("what failed doesn't come first: %s", page)
	}
	if !strings.Contains(page, "ai </span>") || strings.Contains(page, "nas-01") {
		t.Errorf("want the project and no host: %s", page)
	}
	if page := render(web, store.LiveContainer{Host: "nas-01", Name: "never", State: "created"}); strings.Index(page, "never") > strings.Index(page, "tailscale") {
		t.Errorf("one that never started comes last: %s", page)
	}
	db.Host = "nas-02"
	if page := render(web, db); !strings.Contains(page, "ai on nas-01") || !strings.Contains(page, "on nas-02") {
		t.Errorf("two hosts can't be told apart: %s", page)
	}
}
