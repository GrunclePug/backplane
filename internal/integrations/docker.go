package integrations

import (
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
)

// DockerContainer has the texts that `docker ps` prints about a container.
type DockerContainer struct {
	Name    string `json:"name"`
	Image   string `json:"image"`
	State   string `json:"state"`
	Status  string `json:"status"`
	Ports   string `json:"ports"`
	Project string `json:"project"` // of Docker Compose
}

// DockerContainers brings the list of a machine into the form that all container hosts share.
func DockerContainers(list []DockerContainer) ([]store.LiveContainer, error) {
	var cs []store.LiveContainer
	for _, d := range list {
		c := store.LiveContainer{Name: d.Name, Project: d.Project, Image: d.Image, Ports: dockerPorts(d.Ports)}
		c.State, c.Since = dockerState(d.State, d.Status)
		cs = append(cs, c)
	}
	if err := checkCount(cs); err != nil {
		return nil, err
	}
	SortContainers(cs)
	return cs, nil
}

// dockerState adds what only the status says, like "Up 3 days (unhealthy)" or "Exited (1) 2 hours ago".
func dockerState(state, status string) (shown, since string) {
	switch state {
	case "running":
		since, health, _ := strings.Cut(strings.TrimPrefix(status, "Up "), " (")
		switch health {
		case "health: starting)":
			state = "starting"
		case "unhealthy)":
			state = "unhealthy"
		}
		return state, since
	case "exited":
		code, since, _ := strings.Cut(strings.TrimPrefix(status, "Exited ("), ") ")
		switch code {
		case "0", "143": // the ends that `docker stop` asks for
		case "137": // it didn't stop when asked to, or it ran out of memory
			state = "killed"
		default:
			state = "crashed"
		}
		return state, strings.TrimSuffix(since, " ago")
	}
	return state, ""
}

// dockerPorts reads a list like "0.0.0.0:8080->80/tcp, [::]:8080->80/tcp, 443/tcp". Ports without an
// arrow aren't published.
func dockerPorts(list string) []string {
	var ports []portRange
	for text := range strings.SplitSeq(list, ", ") {
		from, to, published := strings.Cut(text, "->")
		if !published {
			continue
		}
		var p portRange
		if i := strings.LastIndex(from, ":"); i >= 0 {
			p.ip, from = strings.Trim(from[:i], "[]"), from[i+1:]
		}
		to, p.protocol, _ = strings.Cut(to, "/")
		p.host, p.count = portNumbers(from)
		p.container, _ = portNumbers(to)
		if p.count > 0 {
			ports = append(ports, p)
		}
	}
	return portTexts(ports)
}

// portNumbers reads "80" or "80-81". It returns no ports for anything else.
func portNumbers(text string) (first, count int) {
	low, high, isRange := strings.Cut(text, "-")
	if !isRange {
		high = low
	}
	first, err := strconv.Atoi(low)
	last, err2 := strconv.Atoi(high)
	if err != nil || err2 != nil || last < first {
		return 0, 0
	}
	return first, last - first + 1
}
