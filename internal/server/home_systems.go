package server

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/views"
)

// systemLine describes a TrueNAS or a Proxmox VE node, which install their updates themselves.
func systemLine(s integrations.System, now time.Time) views.HomeSystem {
	line := views.HomeSystem{
		ID:            fmt.Sprintf("system-%d-%s", s.IntegrationID, url.PathEscape(s.Name)),
		IntegrationID: s.IntegrationID, Product: s.Product, Name: s.Name, Page: s.Page, Icon: "wait",
	}
	switch {
	case s.Asked.IsZero():
		line.Icon, line.Status = "off", "Not checked yet"
	case s.Unknown != "":
		line.Status = "Can't tell if an update is out: " + s.Unknown
	case s.Version != "":
		line.Status = s.Installed + ", " + s.Version + " is out"
	case s.Restart:
		line.Status = "Finishes updating when it restarts"
	case s.Packages:
		line.Status = "Newer packages are waiting"
	default:
		line.Icon, line.Status = "ok", s.Installed
	}
	add := func(at time.Time, text string) {
		line.Log = append(line.Log, views.HomeLogLine{At: views.Sentence(views.Clock(at, now)), Text: text})
	}
	if s.Problem != "" {
		add(s.Asked, "Couldn't be checked: "+s.Problem)
	}
	if !s.Answered.IsZero() {
		add(s.Answered, "Checked")
	}
	return line
}

// askSystem asks for an update that has to be installed on the system's own page.
func askSystem(s integrations.System, line views.HomeSystem) (views.HomeAsk, bool) {
	ask := views.HomeAsk{ID: line.ID, Kind: "system", System: line}
	switch {
	case s.Unknown != "":
		return ask, false
	case s.Version != "":
		ask.Title = fmt.Sprintf("%s %s is out for %s", s.Product, s.Version, s.Name)
		ask.Detail = s.Installed + " is installed."
	case s.Due:
		ask.Title = s.Name + " is due for updates"
		ask.Detail = "A newer kernel is waiting, and it has been running for over 30 days."
	default:
		return ask, false
	}
	return ask, true
}

// upToDate reports whether a system has said that nothing is waiting. A Proxmox VE node never
// does, because its answer leaves out Debian's own packages.
func upToDate(s integrations.System) bool {
	return s.Product != integrations.ProductProxmox && !s.Answered.IsZero() && s.Unknown == "" && s.Version == "" && !s.Restart
}

// handleCheckSystem asks for updates again and answers with the line as it is then.
func (s *Server) handleCheckSystem(w http.ResponseWriter, r *http.Request) {
	id, _ := parseID(r.PathValue("id"))
	systems := s.ints.CheckUpdates(id)
	if len(systems) == 0 {
		fleetActionReply(w, r, "/", "err", "This system is no longer connected, or its settings have just changed")
		return
	}
	// The first answer can bring other names than the integration's.
	if i := slices.IndexFunc(systems, func(sys integrations.System) bool { return sys.Name == r.FormValue("name") }); i >= 0 {
		systems = systems[i : i+1]
	}
	level, text := checkReply(systems, time.Now())
	fleetActionReply(w, r, "/", level, text)
}

// checkReply says what a check has found, with the reason if it failed.
func checkReply(systems []integrations.System, now time.Time) (level, text string) {
	level = "ok"
	texts := make([]string, len(systems))
	for i, sys := range systems {
		end := fmt.Sprintf("Checked %s.", views.Clock(sys.Asked, now))
		if sys.Problem != "" {
			level = "err"
			if sys.Unknown != sys.Problem { // the line doesn't give the reason
				end = fmt.Sprintf("The check %s failed: %s.", views.Clock(sys.Asked, now), sys.Problem)
			}
		}
		texts[i] = fmt.Sprintf("%s: %s. %s", sys.Name, systemLine(sys, now).Status, end)
	}
	return level, strings.Join(texts, " ")
}
