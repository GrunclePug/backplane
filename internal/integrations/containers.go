package integrations

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
)

// maxContainers is more than a host in a homelab has. Every page that shows them draws them all, so
// an answer without a limit could keep Backplane busy.
const maxContainers = 1000

func checkCount(cs []store.LiveContainer) error {
	if len(cs) > maxContainers {
		return fmt.Errorf("%d containers are too many to show", len(cs))
	}
	return nil
}

// portRange is a run of ports that a container publishes on its host.
type portRange struct {
	ip        string // the only address it listens on, empty for all of them
	host      int
	container int
	count     int
	protocol  string
}

// portTexts writes published ports as people do: "443", "8080 → 80", "53/udp" or
// "127.0.0.1:5432". A port that is published for IPv4 and for IPv6 is there once.
func portTexts(ports []portRange) []string {
	ports = slices.Clone(ports)
	for i := range ports {
		if ip := ports[i].ip; ip == "0.0.0.0" || ip == "::" {
			ports[i].ip = ""
		}
	}
	slices.SortFunc(ports, func(a, b portRange) int {
		return cmp.Or(strings.Compare(a.protocol, b.protocol), strings.Compare(a.ip, b.ip), cmp.Compare(a.host, b.host), cmp.Compare(a.container, b.container))
	})
	ports = slices.Compact(ports)
	var runs []portRange
	for _, p := range ports {
		if n := len(runs); n > 0 {
			last := &runs[n-1]
			if p.protocol == last.protocol && p.ip == last.ip && p.host == last.host+last.count && p.container == last.container+last.count {
				last.count += p.count
				continue
			}
		}
		runs = append(runs, p)
	}
	slices.SortStableFunc(runs, func(a, b portRange) int { return cmp.Compare(a.host, b.host) })

	out := make([]string, 0, len(runs))
	for _, p := range runs {
		text := portSpan(p.host, p.count)
		if strings.Contains(p.ip, ":") {
			text = "[" + p.ip + "]:" + text
		} else if p.ip != "" {
			text = p.ip + ":" + text
		}
		if p.container != p.host {
			text += " → " + portSpan(p.container, p.count)
		}
		if p.protocol != "" && p.protocol != "tcp" {
			text += "/" + p.protocol
		}
		out = append(out, text)
	}
	return out
}

func portSpan(first, count int) string {
	if count > 1 {
		return fmt.Sprintf("%d-%d", first, first+count-1)
	}
	return fmt.Sprint(first)
}

// sortContainers puts the containers of one project next to each other, always in the same order.
func sortContainers(cs []store.LiveContainer) {
	slices.SortFunc(cs, func(a, b store.LiveContainer) int {
		return cmp.Or(naturalCompare(a.Project, b.Project), naturalCompare(a.Name, b.Name),
			naturalCompare(a.Host, b.Host), cmp.Compare(a.IntegrationID, b.IntegrationID))
	})
}
