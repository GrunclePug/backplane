package server

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/integrations"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// tendPatience is how long tend may fail to answer before that needs a look.
const tendPatience = 3 * time.Hour

// homeInput is everything the home page is worked out from.
type homeInput struct {
	now       time.Time
	hosts     []store.ManagedHostWithStatus
	runs      map[int64]store.HostRuns
	actions   []store.FleetJob // newest approval per AUR change and restart per service, oldest first
	approved  map[string]bool
	incidents []store.AlertEvent
	live      map[int64]fleet.LiveStageProgress
	next      fleet.Window
	systems   []integrations.System
	guests    map[int64]store.LiveGuest // the virtual machines that machines are linked to, by machine
}

// homeMachine is a machine that takes part, with what is known about it.
type homeMachine struct {
	store.ManagedHostWithStatus
	v      fleet.HostVerdict
	runs   store.HostRuns
	missed bool // there is an incident because it wasn't updated
	guest  *store.LiveGuest
}

func (m homeMachine) reachable() bool { return m.Snapshot != nil && m.Snapshot.Reachable }
func (m homeMachine) nightly() bool   { return m.Host.AutoUpdateSince != nil }

// restartsItself reports whether Backplane restarts the machine at night when an update needs it.
func (m homeMachine) restartsItself() bool {
	return m.Host.AutoRestart && m.v.Features.Reboot && m.v.NeverRestarts(m.Host) == "" && !m.Host.RestartFailed()
}

// canUpdate reports whether an update can start now.
func (m homeMachine) canUpdate() bool {
	return m.v.UpdateMode != "" && !byHand(m.v) && !m.ActiveJob.Changing() && !m.Host.NeedsReconcile
}

func (m homeMachine) off() bool {
	return m.Snapshot != nil && !m.Snapshot.Reachable && !m.Snapshot.Answered
}

// homeMachines works out what can be done on each machine.
func homeMachines(in homeInput) []homeMachine {
	missed := map[int64]bool{}
	for _, a := range in.incidents {
		if id, update := fleetIncident(a.SourceKey); update {
			missed[id] = true
		}
	}
	out := make([]homeMachine, 0, len(in.hosts))
	for _, h := range in.hosts {
		var live *fleet.LiveStageProgress
		if p, ok := in.live[h.Host.ID]; ok {
			live = &p
		}
		m := homeMachine{h, fleet.EvaluateHost(h, in.approved, live), in.runs[h.Host.ID], missed[h.Host.ID], nil}
		if g, ok := in.guests[h.Host.ID]; ok {
			m.guest = &g
			noUpdateWhileDown(&m.v, m.guest)
		}
		out = append(out, m)
	}
	return out
}

// buildHome turns the state on record into decisions and one line per machine.
func buildHome(in homeInput) views.HomeData {
	in.now = in.now.Local()
	var data views.HomeData

	var machines []homeMachine
	var checked []store.ManagedHostWithStatus // those whose AUR changes can be asked about
	for _, m := range homeMachines(in) {
		h := m.ManagedHostWithStatus
		data.Machines = append(data.Machines, machineLine(m, in.now, in.next))
		if h.Host.Enabled && h.Host.RackMode != "blueprint" {
			machines = append(machines, m)
			if m.nightly() {
				data.Nightly, data.Clock = nightlyText(in.now, in.next)
			}
			if !h.Host.NeedsReconcile {
				checked = append(checked, h)
			}
		}
	}
	byID := make(map[int64]homeMachine, len(machines))
	for _, m := range machines {
		byID[m.Host.ID] = m
	}

	aur, restarts, underWay := latestActions(in.actions)
	var lost, blocked, dotfiles, arcus, services, overdue []views.HomeAsk
	explained := map[int64]bool{} // machines with a decision that says why no update can run
	for _, a := range in.incidents {
		if id, update := fleetIncident(a.SourceKey); id != 0 && !update && !store.IsRestartIncident(a.SourceKey) {
			explained[id] = true
		}
	}
	broken := ""
	for _, m := range machines {
		if m.Host.RestartFailed() {
			broken = m.Host.Name
		}
	}
	for _, m := range machines {
		if m.hostKeyRefused() {
			blocked = append(blocked, askHostKey(m))
			explained[m.Host.ID] = true
		}
		if m.Host.NeedsReconcile {
			lost = append(lost, askLost(m))
			explained[m.Host.ID] = true
			continue
		}
		if !m.reachable() {
			if ask, ok := askUnchecked(m, in.now); ok && !m.hostKeyRefused() {
				blocked = append(blocked, ask)
			}
			continue
		}
		if ask, ok := askBlocked(m, in.now); ok {
			blocked = append(blocked, ask)
			explained[m.Host.ID] = true
		} else if arcusSudoMissing(m) {
			// Updates still run, so this explains no missed one.
			blocked = append(blocked, views.HomeAsk{
				ID: fmt.Sprintf("blocked-%d", m.Host.ID), Kind: "blocked", HostID: m.Host.ID,
				Title:  "arcus can't change the setup of " + m.Host.Name + ": its sudo rule is missing or outdated",
				Detail: "Packages still update. Connect the machine again to add the rule.", Reconnect: true,
			})
		}
		if m.v.DotProblem != "" {
			dotfiles = append(dotfiles, askDotfiles(m))
			explained[m.Host.ID] = explained[m.Host.ID] || m.v.UpdateMode == ""
		} else if setupToReview(m.v) {
			arcus = append(arcus, askArcus(m))
		}
		if ask, ok := askOverdue(m, broken, in.now); ok {
			overdue = append(overdue, ask)
		}
		if m.Host.AllowRemoteApply && m.v.HasTend && !m.v.TendSchemaUnsupported && m.v.TendConfigError == "" {
			for _, svc := range m.v.ServicesPending {
				if job := restarts[restartKey(m.Host.ID, svc.Name)]; !job.IsActiveStatus() {
					services = append(services, askRestart(m, svc, job))
				}
			}
		}
	}

	var handled []string
	offered := map[int64]bool{} // machines whose update is offered with the incident about it
	for _, a := range in.incidents {
		id, update := fleetIncident(a.SourceKey)
		m, takesPart := byID[id]
		if id != 0 && !takesPart {
			continue // gone or turned off, so the next look at the fleet ends the incident
		}
		if a.Acknowledged {
			handled = append(handled, a.Title)
			continue
		}
		ask := views.HomeAsk{ID: fmt.Sprintf("alert-%d", a.ID), Kind: "incident", Title: a.Title, Detail: a.Message, AlertID: a.ID, Link: "/probes"}
		if id != 0 {
			if update && (explained[id] || m.ActiveJob.Changing()) || !update && m.hostKeyRefused() {
				continue
			}
			ask.Link, ask.HostID, ask.CheckAgain = machineURL(id), id, !update
			if update && m.v.UpdateMode != "" {
				ask.HostIDs, offered[id] = []int64{id}, true
			}
		}
		data.Asks = append(data.Asks, ask)
	}
	data.Asks = slices.Concat(data.Asks, lost, blocked, dotfiles, arcus)
	for _, item := range fleet.DeduplicatePendingAUR(checked, in.approved) {
		if job := aur[item.PkgBase+"@"+item.Commit]; item.NeedsManualReview() && !job.IsActiveStatus() {
			data.Asks = append(data.Asks, askAUR(item, job))
		}
	}
	data.Asks = append(data.Asks, services...)
	data.Asks = append(data.Asks, overdue...)
	if updateWaits(machines, offered) {
		data.Asks = append(data.Asks, views.HomeAsk{ID: "update", Kind: "update"})
	}
	for _, s := range in.systems {
		line := systemLine(s, in.now)
		data.Systems = append(data.Systems, line)
		if ask, ok := askSystem(s, line); ok {
			data.Asks = append(data.Asks, ask)
		}
	}
	data.ByClick = byClick(machines, in.now)
	headline(&data, in.now, machines, in.systems, underWay, handled)
	data.Lately = lately(in, machines)
	data.Updates, data.LeftOut = updateButtons(machines), leftOut(machines)
	return data
}

// latestActions splits the newest approvals and restarts by what they were for, and names those
// that are under way.
func latestActions(jobs []store.FleetJob) (aur, restarts map[string]store.FleetJob, underWay []string) {
	aur, restarts = map[string]store.FleetJob{}, map[string]store.FleetJob{}
	for _, j := range jobs {
		if j.Kind == "tend_approve_aur" {
			aur[j.TargetRef] = j
		} else {
			restarts[restartKey(j.HostID, j.TargetRef)] = j
		}
		if j.IsActiveStatus() {
			text := views.Sentence(jobText(j, fleet.HostVerdict{}))
			if j.Kind == "tend_restart_service" && j.HostName != "" {
				text += " on " + j.HostName
			}
			underWay = append(underWay, text+".")
		}
	}
	return aur, restarts, underWay
}

func restartKey(hostID int64, service string) string { return fmt.Sprintf("%d/%s", hostID, service) }

func machineURL(id int64) string { return fmt.Sprintf("/machines/%d", id) }

// fleetIncident returns the machine an incident is about, and whether it says that the machine
// wasn't updated.
func fleetIncident(key string) (hostID int64, update bool) {
	rest, ok := strings.CutPrefix(key, "fleet:")
	raw, kind, _ := strings.Cut(rest, ":")
	id, err := strconv.ParseInt(raw, 10, 64)
	if !ok || err != nil {
		return 0, false
	}
	return id, kind == "update"
}

func askLost(m homeMachine) views.HomeAsk {
	ask := views.HomeAsk{
		ID: fmt.Sprintf("lost-%d", m.Host.ID), Kind: "lost", HostID: m.Host.ID,
		Title:  "Contact with " + m.Host.Name + " was lost during the last change",
		Detail: "Backplane doesn't know how it ended, and leaves the machine alone until it does.",
	}
	if !m.reachable() {
		ask.Detail += " It can't be reached right now."
		return ask
	}
	if u, at := m.LatestUnknown, m.Snapshot.CompleteAt; at != nil && (u == nil || u.FinishedAt == nil || at.After(*u.FinishedAt)) {
		ask.Detail = "A check couldn't tell how it ended. Have a look at the machine, then mark this as settled."
		ask.Settle = true
	}
	return ask
}

// hostKeyRefused reports whether Backplane stays away from a machine because of its host key. That
// doesn't pass by itself, so it is asked about at once.
func (m homeMachine) hostKeyRefused() bool {
	s := m.Snapshot
	return s != nil && !s.Reachable && (s.LastError == bpssh.ErrHostKeyChanged.Error() || s.LastError == bpssh.ErrHostKeyUnknown.Error())
}

func askHostKey(m homeMachine) views.HomeAsk {
	ask := views.HomeAsk{
		ID: fmt.Sprintf("key-%d", m.Host.ID), Kind: "blocked", HostID: m.Host.ID, Reconnect: true,
		Title:  "Backplane can't check " + m.Host.Name + ": " + m.Snapshot.LastError,
		Detail: "Connect the machine again to save it.",
	}
	if m.Snapshot.LastError == bpssh.ErrHostKeyChanged.Error() {
		ask.Detail = "If you reinstalled the machine, connect it again. If not, find out what answers at " + m.Host.Address + "."
	}
	return ask
}

// askUnchecked asks for a look at a machine that answers but can't be checked. One that has worked
// before gets an hour, because it may be starting up. A machine that updates itself has an incident
// for this.
func askUnchecked(m homeMachine, now time.Time) (views.HomeAsk, bool) {
	s := m.Snapshot
	workedBefore := s != nil && (s.ArcusVersion != "" || s.TendVersion != "")
	if s == nil || !s.Answered || m.nightly() ||
		workedBefore && s.UnreachableSince != nil && now.Sub(*s.UnreachableSince) < time.Hour {
		return views.HomeAsk{}, false
	}
	return views.HomeAsk{
		ID: fmt.Sprintf("blocked-%d", m.Host.ID), Kind: "blocked", HostID: m.Host.ID,
		Title:  "Backplane can't check " + m.Host.Name,
		Detail: strings.TrimSpace(views.FullStop(s.LastError) + " The machine is on, but it isn't updated until this works."),
	}, true
}

// askBlocked asks for whatever keeps updates from running on a machine at all.
func askBlocked(m homeMachine, now time.Time) (views.HomeAsk, bool) {
	v, name := m.v, m.Host.Name
	ask := views.HomeAsk{ID: fmt.Sprintf("blocked-%d", m.Host.ID), Kind: "blocked", HostID: m.Host.ID}
	switch {
	case !m.Host.AllowRemoteApply:
		return ask, false
	case m.Snapshot.TendSilentSince != nil:
		// It may pass by itself, unless tend has never answered.
		if v.HasTend && now.Sub(*m.Snapshot.TendSilentSince) < tendPatience {
			return ask, false
		}
		ask.Title = "Backplane can't check " + name + ": tend doesn't answer"
		ask.Detail = "The machine isn't updated until this works. To see why, run tend check on it."
	case !v.HasTend && (m.Snapshot.Busy || m.Snapshot.TendLockHeld || m.Snapshot.TendUnknown):
		return ask, false // the check didn't get as far as tend
	case !v.HasTend:
		ask.Title = name + " can't be updated: tend isn't installed"
		ask.Detail = "Connect the machine again to install it."
		if m.Snapshot.ArcusVersion != "" {
			ask.Detail = "Install its package, then connect the machine again."
		}
		ask.Reconnect = true
	case v.TendSchemaUnsupported:
		ask.Title = "tend on " + name + " is too old"
		ask.Detail = fmt.Sprintf("It has %s. Backplane needs 0.2 or newer.", m.Snapshot.TendVersion)
		if ask.Reconnect = m.Snapshot.TendBin != fleet.TendBinaryPackage; ask.Reconnect {
			ask.Detail += " Connect the machine again to update it."
		} else {
			ask.Detail += " Update its package."
		}
	case v.TendConfigError != "":
		ask.Title = "tend's config on " + name + " has an error"
		ask.Detail = views.FullStop(v.TendConfigError)
	case v.Features.Packages && !v.TendProxmox && !m.Snapshot.TendSudoReady:
		ask.Title = name + " can't be updated: tend's sudo rule is missing"
		ask.Detail, ask.Reconnect = "Connect the machine again to add the rule.", true
		if !m.Snapshot.TendSudoProbed {
			ask.Reconnect = false
			ask.Title = "tend's sudo rule on " + name + " hasn't been tested"
			ask.Detail = "Checking the machine tests it."
		}
	default:
		return ask, false
	}
	return ask, true
}

func askDotfiles(m homeMachine) views.HomeAsk {
	v, name := m.v, m.Host.Name
	ask := views.HomeAsk{
		ID: fmt.Sprintf("dotfiles-%d", m.Host.ID), Kind: "dotfiles", HostID: m.Host.ID,
		Files: v.DotDirtyFiles, Command: v.DirtySSHCommand,
	}
	switch {
	case v.DotDirty:
		ask.Title = name + " has unsaved dotfiles"
		ask.Detail = "Commit and push them, or throw them away."
	case v.DotDiverged:
		ask.Title = "The dotfiles on " + name + " have diverged"
		ask.Detail = fmt.Sprintf("It has %s of its own and misses %d.", views.Plural(v.DotAhead, "commit"), v.DotBehind)
	case v.DotAhead > 0:
		ask.Title = name + " has unpushed dotfiles"
		ask.Detail = fmt.Sprintf("Push %s so that every machine gets them.", views.Plural(v.DotAhead, "commit"))
	case v.DotBlockedReason != "":
		ask.Title = "The dotfiles on " + name + " can't be updated"
		ask.Detail = views.FullStop(v.DotBlockedReason)
	default:
		ask.Title = "The dotfiles on " + name + " couldn't be fetched"
		ask.Detail, ask.Command, ask.CheckAgain = views.FullStop(m.Snapshot.DotFetchError), "", true
	}
	if v.UpdateMode == "os_only" {
		ask.Detail += " Until then, only its packages are updated."
	}
	return ask
}

func askArcus(m homeMachine) views.HomeAsk {
	ask := views.HomeAsk{
		ID: fmt.Sprintf("arcus-%d", m.Host.ID), Kind: "arcus", HostID: m.Host.ID,
		Title:  fmt.Sprintf("%s has %s to review", m.Host.Name, views.Plural(m.v.ArcusSteps, "setup change")),
		Detail: "They aren't applied until you have seen them.",
	}
	if r := m.v.ArcusReviewReasons; len(r) > 0 {
		ask.Detail = views.Sentence(strings.Join(r[:min(len(r), 3)], "; "))
		if len(r) > 3 {
			ask.Detail += fmt.Sprintf("; and %d more", len(r)-3)
		}
	}
	return ask
}

func askAUR(item fleet.PendingAURItem, last store.FleetJob) views.HomeAsk {
	ask := views.HomeAsk{ID: views.AURDrawerID(item.PkgBase, item.Commit), Kind: "aur", HostID: item.PrimaryHostID, AUR: item, Failed: failure(last)}
	switch {
	case len(item.Flags) > 0:
		ask.Title = item.PkgBase + " has " + views.Plural(len(item.Flags), "warning")
		texts := make([]string, len(item.Flags))
		for i, f := range item.Flags {
			texts[i] = f.Text
		}
		ask.Detail = views.FullStop(strings.Join(texts, "; "))
	case item.CleanBumpReason != "":
		ask.Title = item.PkgBase + " has a change to review"
		ask.Detail = views.FullStop(item.CleanBumpReason)
	case !item.CleanBump:
		ask.Title = item.PkgBase + " has a change to review"
		ask.Detail = "It changed more than its version."
	default:
		ask.Title = item.PkgBase + " has a new version"
		ask.Detail = "AUR updates aren't approved automatically on " + views.List(item.AutoApproveDisabledHosts) + "."
	}
	ask.Detail += " Your answer counts for every machine."
	return ask
}

func askRestart(m homeMachine, svc fleet.TendServicePending, last store.FleetJob) views.HomeAsk {
	ask := views.HomeAsk{
		ID: fmt.Sprintf("restart-%d-%s", m.Host.ID, svc.Name), Kind: "restart", HostID: m.Host.ID, Service: svc.Name,
		Title: fmt.Sprintf("%s on %s needs a restart", svc.Name, m.Host.Name), Failed: failure(last),
	}
	switch {
	case svc.HaveVersion != "" && svc.WantVersion != "":
		ask.Detail = fmt.Sprintf("%s is running, %s is installed.", svc.HaveVersion, svc.WantVersion)
	case svc.Reason != "":
		ask.Detail = views.FullStop(svc.Reason)
	}
	ask.Detail = strings.TrimSpace(ask.Detail + " Whatever it is doing stops.")
	return ask
}

// askOverdue asks for a look at a machine that should restart at night but doesn't get to it: at once if
// tend can't do it, and otherwise after a week. The question is a new one every week, so that the daily
// message repeats it. broken is a machine whose own restart went wrong, which holds up all others.
func askOverdue(m homeMachine, broken string, now time.Time) (views.HomeAsk, bool) {
	h, last := m.Host, m.runs.LastRestart
	if !h.AutoRestart || h.RestartFailed() || !m.v.RebootRequired || m.Snapshot.RestartDueSince == nil || m.v.NeverRestarts(h) != "" {
		return views.HomeAsk{}, false
	}
	since := *m.Snapshot.RestartDueSince
	weeks := int(now.Sub(since) / (7 * 24 * time.Hour))
	if last != nil && last.CreatedAt.After(since) && now.Sub(last.CreatedAt) < fleet.LastNight && fleet.RestartAnswer(last).Status == "blocked" {
		return views.HomeAsk{
			ID: fmt.Sprintf("cantrestart-%d-%d", h.ID, weeks), Kind: "blocked", HostID: h.ID, Reconnect: true,
			Title:  h.Name + " can't restart at night",
			Detail: views.FullStop(last.ErrorText) + " Correct /etc/tend/reboot.toml there, or connect the machine again if it's about a sudo rule or the key. It's asked again the next night.",
		}, true
	}
	if weeks < 1 {
		return views.HomeAsk{}, false
	}
	ask := views.HomeAsk{
		ID: fmt.Sprintf("overdue-%d-%d", h.ID, weeks), Kind: "overdue", HostID: h.ID, Link: machineURL(h.ID),
		Title:  h.Name + " still waits for the restart that finishes an update",
		Detail: "It has been due since " + since.Local().Format("2 January") + ".",
	}
	why := fleet.RestartHeldBack(m.ManagedHostWithStatus, m.runs, m.v, now)
	if broken != "" {
		why = "no machine restarts at night until a check finds " + broken + " in order"
	}
	if why != "" {
		ask.Detail += " " + views.FullStop(why)
	}
	return ask, true
}

// updateWaits reports whether an update waits for a click, other than those offered elsewhere.
func updateWaits(machines []homeMachine, offered map[int64]bool) bool {
	return slices.ContainsFunc(machines, func(m homeMachine) bool {
		return m.canUpdate() && updatesCount(m.v) > 0 && !m.nightly() && !offered[m.Host.ID]
	})
}

// updateButtons are the two that start updates on many machines at once: on all of them, and on
// those nobody sits in front of. Without a laptop or a desktop the second would be the first.
func updateButtons(machines []homeMachine) []views.HomeUpdate {
	all, safe := views.HomeUpdate{Title: "Update all"}, views.HomeUpdate{Title: "Update safe", Safe: true}
	var allOf, safeOf []homeMachine
	personal := false
	for _, m := range machines {
		if byHand(m.v) {
			continue
		}
		allOf = append(allOf, m)
		if m.v.Form(m.Host) == "" {
			safeOf = append(safeOf, m)
		} else {
			personal = true
		}
	}
	if len(allOf) == 0 {
		return nil
	}
	all.HostIDs, all.Detail = canUpdate(allOf)
	if !personal {
		return []views.HomeUpdate{all}
	}
	safe.HostIDs, safe.Detail = canUpdate(safeOf)
	safe.Detail = "Servers only. " + safe.Detail
	return []views.HomeUpdate{all, safe}
}

// canUpdate picks the machines that can be updated now, and says what is known to be waiting there.
func canUpdate(machines []homeMachine) (ids []int64, detail string) {
	var names, others []string
	var text string
	total := 0
	for _, m := range machines {
		if !m.canUpdate() {
			continue
		}
		ids = append(ids, m.Host.ID)
		if n := updatesCount(m.v); n > 0 {
			names, text = append(names, m.Host.Name), updatesText(m.v)
			total += n
		} else {
			others = append(others, m.Host.Name)
		}
	}
	switch {
	case len(ids) == 0:
		return nil, "None can be updated right now."
	case len(names) == 0:
		return ids, "Nothing new at the last check."
	case len(names) > 1:
		text = views.Plural(total, "update")
	}
	detail = views.Sentence(text) + " on " + views.List(names) + "."
	if n := len(others); n > 2 {
		others = []string{views.NumberWord(n) + " others"}
	}
	if len(others) > 0 {
		detail += " Checks and updates " + views.List(others) + " too."
	}
	return ids, detail
}

// leftOut names the machines with updates that can't start now, and says why.
func leftOut(machines []homeMachine) string {
	var left []string
	for _, m := range machines {
		if updatesCount(m.v) > 0 && m.v.UpdateMode == "" && !byHand(m.v) && !m.ActiveJob.Changing() {
			left = append(left, fmt.Sprintf("%s (%s)", m.Host.Name, m.v.UpdateBlocked))
		}
	}
	if len(left) == 0 {
		return ""
	}
	return "Not now: " + strings.Join(left, ", ") + "."
}

// waiting counts what needs the user, as the headline and the navigation say it. Waiting updates have
// their buttons above the list and only count when there is nothing else.
func waiting(data views.HomeData) int {
	return max(listed(data), min(len(data.Asks), 1))
}

func listed(data views.HomeData) int {
	n := 0
	for _, a := range data.Asks {
		if a.Kind != "update" {
			n++
		}
	}
	return n
}

func headline(data *views.HomeData, now time.Time, machines []homeMachine, systems []integrations.System, underWay, handled []string) {
	var updating, off, restart []string
	calm := len(handled) == 0
	oldest := time.Time{}
	for _, m := range machines {
		switch {
		case m.ActiveJob.Changing() && m.ActiveJob.Kind == "tend_run":
			updating = append(updating, m.Host.Name)
		case m.off() && !m.nightly():
			off = append(off, m.Host.Name)
		}
		if m.reachable() && m.v.RebootRequired && !m.restartsItself() {
			restart = append(restart, m.Host.Name)
		}
		if !m.Host.Enabled || m.Host.RackMode == "blueprint" {
			continue
		}
		data.Checking = data.Checking || m.ActiveJob != nil && m.ActiveJob.Kind == "status"
		if m.Snapshot != nil && (oldest.IsZero() || m.Snapshot.CheckedAt.Before(oldest)) {
			oldest = m.Snapshot.CheckedAt
		}
	}
	for _, line := range data.Machines {
		calm = calm && (!line.Managed || line.Icon == "ok" && !line.Pending)
	}
	for _, s := range systems {
		calm = calm && upToDate(s)
		if !s.Asked.IsZero() && (oldest.IsZero() || s.Asked.Before(oldest)) {
			oldest = s.Asked
		}
	}
	n := waiting(*data)
	switch {
	case len(data.Machines) == 0 && len(systems) == 0 && n == 0:
		data.Headline = "Add your first machine."
		data.Notes = append(data.Notes, "Run one line on it. From then on, Backplane shows what it needs and updates it.")
	case n == 1 && listed(*data) == 0:
		data.Headline = "Updates are ready."
	case n == 1:
		data.Headline = "One thing needs you."
	case n > 1:
		data.Headline = views.Sentence(views.NumberWord(n)) + " things need you."
	case len(updating) > 0:
		data.Headline = "Updating " + views.List(updating) + "."
	case calm:
		data.Headline = "Everything is up to date."
	default:
		data.Headline = "Nothing needs you."
	}
	data.Notes = append(data.Notes, underWay...)
	if len(restart) > 0 {
		data.Notes = append(data.Notes, views.List(restart)+views.Verb(len(restart), " finishes updating when it restarts.", " finish updating when they restart."))
	}
	if len(off) > 0 {
		data.Notes = append(data.Notes, views.List(off)+views.Verb(len(off), " is off and gets checked when it's back.", " are off and get checked when they're back."))
	}
	if len(handled) > 0 {
		data.Notes = append(data.Notes, "You're on it: "+strings.Join(handled, "; ")+".")
	}
	if !oldest.IsZero() {
		data.Checked = "Last checked " + views.Clock(oldest, now) + "."
	}
}

// machineLine describes one machine: a state, a line of text and what it opens to.
func machineLine(m homeMachine, now time.Time, next fleet.Window) views.HomeMachine {
	h, v, snap := m.Host, m.v, m.Snapshot
	line := views.HomeMachine{
		ID: h.ID, Name: h.Name, Nightly: m.nightly(), Restarts: views.RestartSwitchOf(h, v), CanUpdate: m.canUpdate(), Blocked: v.UpdateBlocked, Waiting: m.canUpdate() && updatesCount(v) > 0,
		RemoteApply: h.AllowRemoteApply, Managed: h.Enabled && h.RackMode != "blueprint", ByHand: byHand(v), Log: machineLog(m, now), Form: v.Form(h),
	}
	set := func(icon, text string) { line.Icon, line.Status = icon, views.Sentence(text) }
	switch {
	case !h.Enabled:
		set("off", "turned off in Backplane")
	case h.RackMode == "blueprint":
		set("off", "part of a planned rack")
	case m.ActiveJob.Changing():
		set("busy", jobText(*m.ActiveJob, v))
		line.Updating = m.ActiveJob.Kind == "tend_run"
		if m.ActiveJob.Kind == "tend_run" && v.LiveStage != nil {
			line.Step, line.Steps = stageProgress(v)
		}
	case h.NeedsReconcile:
		set("bad", "lost contact during the last change")
	case views.GuestDown(m.guest) != "":
		icon := "off"
		if m.nightly() { // it should be on
			icon = "bad"
		}
		set(icon, views.GuestDown(m.guest))
	case snap == nil && m.ActiveJob != nil:
		set("busy", "checking")
	case snap == nil:
		set("off", "not checked yet")
	case m.off():
		icon, text := "off", "off"
		if m.nightly() { // it should be on, so this may as well be the network
			icon, text = "bad", "no contact"
		}
		if snap.UnreachableSince != nil {
			text += " since " + views.Clock(*snap.UnreachableSince, now)
		}
		set(icon, text)
	case !snap.Reachable:
		set("bad", strings.TrimSuffix("can't be checked: "+snap.LastError, ": "))
	case snap.TendUnknown && !snap.Busy:
		set("bad", "tend didn't answer the last check")
	case snap.Busy || snap.TendLockHeld:
		set("busy", "something else is running on it")
	default:
		line.Icon, line.Status, line.Pending = settledLine(m, now, next)
	}
	return line
}

// settledLine describes a machine that was checked and has nothing running.
func settledLine(m homeMachine, now time.Time, next fleet.Window) (icon, text string, pending bool) {
	v := m.v
	var parts []string
	switch {
	case !v.HasTend:
		parts = append(parts, "tend isn't installed")
	case v.TendSchemaUnsupported:
		parts = append(parts, "tend is too old")
	case v.TendConfigError != "":
		parts = append(parts, "tend's config has an error")
	case v.UpdateBlocked != "" && (v.HasAutomatedWork || m.Host.AllowRemoteApply && !byHand(v)) && v.UpdateBlocked != v.DotProblem:
		parts = append(parts, v.UpdateBlocked)
	}
	if arcusSudoMissing(m) {
		parts = append(parts, "arcus's sudo rule is missing or outdated")
	}
	if v.CheckError != "" {
		parts = append(parts, "couldn't look for updates")
	}
	if v.DotProblem != "" {
		parts = append(parts, v.DotProblem)
	}
	if v.TendProxmox && v.PackagesCount > 0 {
		parts = append(parts, views.Plural(v.PackagesCount, "update")+" to install with pveupgrade")
	}
	if v.DotBehind > 0 && v.DotProblem == "" && !(v.HasTend && v.Features.Dotfiles) {
		parts = append(parts, views.Plural(v.DotBehind, "dotfiles change")+" to get")
	}
	if v.AURNeedsReviewCount > 0 {
		parts = append(parts, views.Plural(v.AURNeedsReviewCount, "AUR change")+" to review")
	}
	if setupToReview(v) {
		parts = append(parts, views.Plural(v.ArcusSteps, "setup change")+" to review")
	} else if v.ArcusSteps > 0 && !(v.HasTend && v.Features.Arcus) {
		parts = append(parts, views.Plural(v.ArcusSteps, "setup change")+" to apply")
	}
	for _, svc := range v.ServicesPending {
		parts = append(parts, svc.Name+" needs a restart")
	}
	if v.RebootRequired && !m.restartsItself() {
		parts = append(parts, "finishes updating when it restarts")
	}
	if len(parts) == 0 && m.missed {
		parts = append(parts, "wasn't updated")
	}
	icon = "ok"
	if len(parts) > 0 {
		icon = "wait"
	}
	if v.RebootRequired && m.restartsItself() {
		parts = append(parts, "restarts tonight to finish an update")
	}
	if work := updatesText(v); work != "" {
		switch {
		case m.nightly() && v.UpdateMode != "":
			work += ", " + due(m, now, next)
		case v.UpdateMode != "":
			icon = "wait"
			work += " ready"
		default:
			icon = "wait"
		}
		parts = append([]string{work}, parts...)
	}
	if len(parts) > 0 {
		return icon, views.Sentence(strings.Join(parts, ", ")), true
	}
	if j := m.runs.LastSucceeded; j != nil && j.FinishedAt != nil && now.Sub(*j.FinishedAt) < 20*time.Hour {
		if j.Actor == store.ActorSchedule {
			return "ok", "Updated itself " + views.Clock(*j.FinishedAt, now), false
		}
		return "ok", "Updated " + views.Clock(*j.FinishedAt, now), false
	}
	return "ok", "Up to date", false
}

// due says when the nightly update of a machine starts.
func due(m homeMachine, now time.Time, next fleet.Window) string {
	if !now.Before(next.Open) && !fleet.RanSince(m.ManagedHostWithStatus, m.runs, next.Open) {
		return "due now"
	}
	return "due at " + next.Open.Format("15:04")
}

// nightlyText says when machines update themselves, in a sentence and for the screen in a rack.
// The window that is open counts as the next.
func nightlyText(now time.Time, next fleet.Window) (string, views.HomeLogLine) {
	if !now.Before(next.Open) {
		return "Tonight's updates run until " + next.Close.Format("15:04 MST") + ".",
			views.HomeLogLine{At: next.Close.Format("15:04"), Text: "tonight's updates end"}
	}
	return "Next nightly update " + views.Clock(next.Open, now) + next.Open.Format(" MST") + ".",
		views.HomeLogLine{At: next.Open.Format("15:04"), Text: "next nightly update"}
}

// byClick names the servers that could update themselves every night but don't.
func byClick(machines []homeMachine, now time.Time) string {
	var names []string
	for _, m := range machines {
		if m.nightly() || !m.v.HasTend || !m.Host.AllowRemoteApply || m.Host.NeedsReconcile || byHand(m.v) || m.v.Form(m.Host) != "" {
			continue
		}
		// What keeps a machine from being checked or updated comes first. One that is off can wait.
		if _, blocked := askBlocked(m, now); !blocked && (m.reachable() || m.off()) {
			names = append(names, m.Host.Name)
		}
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0] + " doesn't update itself at night. Open it to change that."
	}
	return views.List(names) + " don't update themselves at night. Open one to change that."
}

// byHand reports whether Backplane never updates a machine, because Proxmox VE has its own way.
func byHand(v fleet.HostVerdict) bool { return v.TendProxmox && v.Features.Packages }

// setupToReview reports whether arcus holds changes back until someone has seen them. A tend
// that can't pick out the safe ones holds back all of them.
func setupToReview(v fleet.HostVerdict) bool {
	return v.ArcusHasReview || v.HasTend && v.Features.Arcus && v.ArcusSteps > 0 && !v.TendSafeArcusCapable
}

// arcusSudoMissing reports whether tend's runs can't apply setup changes. An unprobed rule isn't
// known to be missing.
func arcusSudoMissing(m homeMachine) bool {
	s := m.Snapshot
	return m.Host.AllowRemoteApply && m.v.HasTend && m.v.Features.Arcus && s.ArcusVersion != "" && s.SudoProbed && !s.SudoReady
}

func machineLog(m homeMachine, now time.Time) []views.HomeLogLine {
	type event struct {
		at   time.Time
		text string
	}
	var events []event
	add := func(at time.Time, text string) { events = append(events, event{at, text}) }
	if s := m.Snapshot; s != nil {
		switch {
		case s.Reachable:
			add(s.CheckedAt, "Checked")
		case s.Answered:
			add(s.CheckedAt, "Couldn't be checked")
		default:
			add(s.CheckedAt, "Couldn't be reached")
		}
	}
	last, good := m.runs.Last, m.runs.LastSucceeded
	if last != nil && last.FinishedAt != nil && last.Status != "succeeded" {
		text := strings.TrimSuffix("Update failed: "+last.ErrorText, ": ")
		if last.Status == "outcome_unknown" {
			text = "Lost contact during the update"
		}
		add(*last.FinishedAt, text)
	}
	if good != nil && good.StartedAt != nil && good.FinishedAt != nil {
		text := "Updated in " + views.Minutes(good.FinishedAt.Sub(*good.StartedAt))
		if good.Action == "os_only" {
			text += ", packages only"
		}
		add(*good.FinishedAt, text)
	}
	if j := m.runs.LastRestart; j != nil && j.FinishedAt != nil {
		text := "Restarted in " + views.Minutes(j.FinishedAt.Sub(*cmp.Or(j.StartedAt, j.FinishedAt)))
		switch {
		case j.Status == "cancelled" || j.StartedAt == nil:
			text = "Didn't restart: " + j.ErrorText
		case j.Status == "failed":
			text = "The restart went wrong: " + j.ErrorText
		}
		add(*j.FinishedAt, text)
	}
	slices.SortStableFunc(events, func(a, b event) int { return b.at.Compare(a.at) })
	var out []views.HomeLogLine
	for _, e := range events {
		out = append(out, views.HomeLogLine{At: views.Sentence(views.Clock(e.at, now)), Text: e.text})
	}
	return out
}

// jobText says what a job is doing to its machine.
func jobText(j store.FleetJob, v fleet.HostVerdict) string {
	switch j.Kind {
	case "tend_run":
		if j.Status == "queued" {
			return "waiting to update"
		}
		for _, s := range v.StepperSlots() {
			if s.State == "active" {
				return "updating: " + stageNames[s.Key]
			}
		}
		return "updating"
	case "tend_approve_aur":
		pkg, _, _ := fleet.ParseTargetAUR(j.TargetRef)
		return "approving " + pkg
	case "tend_restart_service":
		return "restarting " + j.TargetRef
	case store.RestartKind:
		return "restarting to finish an update"
	case "merge_plan":
		return "getting the latest dotfiles"
	}
	return "applying setup changes"
}

var stageNames = map[string]string{
	"dot-pull": "dotfiles", "packages": "packages", "arcus": "setup", "aur": "AUR packages", "steps": "tools", "post-checks": "last checks",
}

func stageProgress(v fleet.HostVerdict) (step, steps int) {
	slots := v.StepperSlots()
	for i, s := range slots {
		if s.State == "active" {
			step = i + 1
		}
	}
	return step, len(slots)
}

// updatesText counts what an update would bring: "91 updates and 2 dotfiles changes". It is empty
// when there is nothing an update could install.
func updatesText(v fleet.HostVerdict) string {
	pkgs, dot, setup := updateParts(v)
	var parts []string
	if pkgs > 0 {
		parts = append(parts, views.Plural(pkgs, "update"))
	}
	if dot > 0 {
		parts = append(parts, views.Plural(dot, "dotfiles change"))
	}
	if setup > 0 {
		parts = append(parts, views.Plural(setup, "setup change"))
	}
	return views.List(parts)
}

func updatesCount(v fleet.HostVerdict) int {
	pkgs, dot, setup := updateParts(v)
	return pkgs + dot + setup
}

func updateParts(v fleet.HostVerdict) (pkgs, dot, setup int) {
	full := v.DotProblem == "" && v.UpdateMode != "os_only"
	if !v.HasAutomatedWork {
		return 0, 0, 0
	}
	if v.Features.Packages && !v.TendProxmox {
		pkgs = v.PackagesCount
	}
	if full && v.Features.AUR == "aurlock" {
		pkgs += v.AURCleanAutoCount + v.AURApprovedInDotCount
	}
	if full && v.Features.Dotfiles {
		dot = v.DotBehind
	}
	if full && v.Features.Arcus && !setupToReview(v) {
		setup = v.ArcusSteps
	}
	return max(pkgs, 0), max(dot, 0), max(setup, 0)
}

func failure(j store.FleetJob) string {
	switch j.Status {
	case "failed":
		return j.ErrorText
	case "outcome_unknown":
		return "contact was lost, so the result is unknown"
	}
	return ""
}
