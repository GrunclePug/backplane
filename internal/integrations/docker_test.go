package integrations

import (
	"slices"
	"testing"

	"github.com/grunclepug/backplane/internal/store"
)

func TestDockerContainers(t *testing.T) {
	// As Docker 29 prints it, apart from the names.
	list := []DockerContainer{
		{"proxy", "nginx:1.29", "running", "Up 6 weeks (healthy)", "0.0.0.0:80-81->80-81/tcp, [::]:80-81->80-81/tcp, 0.0.0.0:443->8443/tcp, [::]:443->8443/tcp", "edge"},
		{"photos-db-1", "postgres:18", "running", "Up About an hour (health: starting)", "5432/tcp", "photos"},
		{"photos-web-1", "photos@sha256:0f", "running", "Up 2 minutes (unhealthy)", "127.0.0.1:9200->9200/tcp, 514/tcp, 0.0.0.0:514->514/udp, :::514->514/udp, [fd00::1]:53->53/udp", "photos"},
		{"init", "busybox", "exited", "Exited (0) 4 weeks ago", "", ""},
		{"stopped", "busybox", "exited", "Exited (143) Less than a second ago", "", ""},
		{"broken", "busybox", "exited", "Exited (1) 2 hours ago", "", ""},
		{"slow", "busybox", "exited", "Exited (137) 3 days ago", "", ""},
		{"loop", "busybox", "restarting", "Restarting (1) 5 seconds ago", "", ""},
		{"asleep", "busybox", "paused", "Up 3 days (Paused)", "", ""},
		{"new", `a "b" <c>`, "created", "Created", "", ""},
	}
	got, err := DockerContainers(list)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.LiveContainer{
		{Name: "asleep", Image: "busybox", State: "paused"},
		{Name: "broken", Image: "busybox", State: "crashed", Since: "2 hours"},
		{Name: "init", Image: "busybox", State: "exited", Since: "4 weeks"},
		{Name: "loop", Image: "busybox", State: "restarting"},
		{Name: "new", Image: `a "b" <c>`, State: "created"},
		{Name: "slow", Image: "busybox", State: "killed", Since: "3 days"},
		{Name: "stopped", Image: "busybox", State: "exited", Since: "Less than a second"},
		{Name: "proxy", Project: "edge", Image: "nginx:1.29", State: "running", Since: "6 weeks", Ports: []string{"80-81", "443 → 8443"}},
		{Name: "photos-db-1", Project: "photos", Image: "postgres:18", State: "starting", Since: "About an hour"},
		{Name: "photos-web-1", Project: "photos", Image: "photos@sha256:0f", State: "unhealthy", Since: "2 minutes",
			Ports: []string{"[fd00::1]:53/udp", "514/udp", "127.0.0.1:9200"}},
	}
	if len(got) != len(want) {
		t.Fatalf("%d containers, want %d", len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if !slices.Equal(g.Ports, w.Ports) {
			t.Errorf("%s publishes %q, want %q", w.Name, g.Ports, w.Ports)
		}
		g.Ports, w.Ports = nil, nil
		if g.Name != w.Name || g.Project != w.Project || g.Image != w.Image || g.State != w.State || g.Since != w.Since {
			t.Errorf("got  %+v\nwant %+v", g, w)
		}
	}

	if got, err := DockerContainers(nil); err != nil || len(got) != 0 {
		t.Errorf("no containers: %v, %v", got, err)
	}
	if got, err := DockerContainers(slices.Repeat(list, maxContainers/9)); err == nil {
		t.Errorf("a list of %d was accepted", len(got))
	}
}
