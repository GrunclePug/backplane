package views

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/store"
)

// machineTodo is something on a machine that waits for its owner.
type machineTodo struct {
	Kind          string // config | twice | connect | dotfiles | incoming | aur | setup | service | left | note
	Bad           bool
	Title, Detail string
	Service       fleet.TendServicePending
}

// machineFact is one line of the details of a machine. Code is a hash or a command.
type machineFact struct{ Label, Text, Code, Hint string }

func (d FleetHostViewData) hasArcus() bool { return d.Snapshot != nil && d.Snapshot.ArcusVersion != "" }

func (d FleetHostViewData) hasTend() bool { return d.Snapshot != nil && d.Snapshot.TendVersion != "" }

// tendWorks reports whether what tend found can be used.
func (d FleetHostViewData) tendWorks() bool {
	return d.hasTend() && !d.Verdict.TendSchemaUnsupported && d.Verdict.TendConfigError == ""
}

func (d FleetHostViewData) hasPreview() bool {
	return d.LatestPreview != nil && d.LatestPreviewPlan != nil
}

// needsCheck reports whether a check has to come before anything else.
func (d FleetHostViewData) needsCheck() bool {
	return d.Host.NeedsReconcile || d.Snapshot == nil || !d.Snapshot.Reachable
}

func (d FleetHostViewData) off() bool {
	return d.Snapshot != nil && !d.Snapshot.Reachable && !d.Snapshot.Answered
}

// setupToReview reports whether setup changes are held back until someone has seen them.
func (d FleetHostViewData) setupToReview() bool {
	v := d.Verdict
	return v.ArcusHasReview || v.HasTend && v.Features.Arcus && v.ArcusSteps > 0 && !v.TendSafeArcusCapable
}

// setupByTend reports whether the next update applies the setup changes.
func (d FleetHostViewData) setupByTend() bool {
	v := d.Verdict
	return v.HasTend && v.Features.Arcus && v.TendSafeArcusCapable
}

func (d FleetHostViewData) aurByTend() bool {
	return d.tendWorks() && d.Snapshot.TendOSBackend == "pacman" && d.Verdict.Features.AUR == "aurlock"
}

// todos lists what waits for the owner, most pressing first.
func (d FleetHostViewData) todos() []machineTodo {
	s, v := d.Snapshot, d.Verdict
	if s == nil || v.State == "disabled" {
		return nil
	}
	var out []machineTodo
	add := func(kind, title, detail string) {
		out = append(out, machineTodo{Kind: kind, Title: title, Detail: detail})
	}
	switch {
	case !d.hasTend():
		asked := s.Reachable && !s.Busy && !s.TendUnknown && !s.TendLockHeld
		if asked && d.hasArcus() && d.Host.AllowRemoteApply {
			add("connect", "tend isn't installed", "Backplane needs it to update this machine. Install its package, then connect the machine again.")
		} else if asked && !d.hasArcus() {
			add("connect", "tend isn't installed", "Backplane needs it to update this machine. Connect the machine again to install it.")
		}
	case v.TendSchemaUnsupported:
		out = append(out, machineTodo{
			Kind: "note", Bad: true, Title: "tend is too old",
			Detail: fmt.Sprintf("It has %s (schema %d). Backplane needs 0.2 or newer.", s.TendVersion, v.TendSchemaVersion),
		})
	case v.TendConfigError != "":
		out = append(out, machineTodo{Kind: "config", Bad: true, Title: "tend's config has an error", Detail: v.TendConfigError})
	}
	if warning := tendDualBinaryWarning(d.TendCheck); warning != "" {
		add("twice", "tend is installed twice", warning)
	}
	if d.TendCheck != nil && d.TendCheck.PackagesError != "" {
		add("note", "tend couldn't look for package updates", d.TendCheck.PackagesError)
	}
	if d.TendCheck != nil && d.TendCheck.AURError != "" {
		add("note", "tend couldn't look for AUR updates", d.TendCheck.AURError)
	}
	if d.tendWorks() && d.Host.AllowRemoteApply && v.Features.Packages && !v.TendProxmox && s.TendSudoProbed && !s.TendSudoReady {
		add("connect", "tend's sudo rule is missing", "Packages can't be updated without it. Connect the machine again to add it.")
	}
	if d.hasArcus() && d.Host.AllowRemoteApply && s.SudoProbed && !s.SudoReady {
		add("connect", "arcus's sudo rule is missing or outdated", "Setup changes can't be applied without it. Connect the machine again to add it.")
	}
	if d.tendWorks() && v.Features.Packages && v.TendProxmox && v.PackagesCount > 0 {
		add("note", Plural(v.PackagesCount, "update")+" to install by hand", "Proxmox VE is updated with pveupgrade on the machine itself.")
	}
	if d.hasArcus() && s.DotTracked {
		if title, detail := d.dotTrouble(); title != "" {
			add("dotfiles", title, detail)
		} else if d.dotToGet() {
			add("incoming", Plural(s.DotBehind, "dotfiles change")+" to get", d.dotRange())
		}
	}
	if d.aurByTend() && v.AURNeedsReviewCount > 0 {
		add("aur", Plural(v.AURNeedsReviewCount, "AUR change")+" to review", "Your answer counts for every machine, so the home page asks for it.")
	}
	if d.hasArcus() && v.ArcusSteps > 0 {
		switch {
		case v.ArcusHasReview:
			detail := "They aren't applied until you have seen them."
			if len(v.ArcusReviewReasons) > 0 {
				detail = FullStop(Sentence(strings.Join(v.ArcusReviewReasons, "; ")))
			}
			add("setup", Plural(v.ArcusSteps, "setup change")+" to review", detail)
		case d.setupToReview():
			add("setup", Plural(v.ArcusSteps, "setup change")+" to review", "tend 0.3 or newer would apply routine ones with an update.")
		case !d.setupByTend():
			add("setup", Plural(v.ArcusSteps, "setup change")+" to apply", "Look at them first, then apply them.")
		}
	}
	if d.tendWorks() {
		for _, svc := range v.ServicesPending {
			out = append(out, machineTodo{Kind: "service", Title: svc.Name + " needs a restart", Detail: tendServiceDetail(svc), Service: svc})
		}
		if v.RebootRequired {
			add("note", "Restart the machine to finish updating", v.RebootReason)
		}
	}
	if len(d.LatestRunResiduals) > 0 {
		add("left", "The last update left something to do", "")
	}
	return out
}

// dotTrouble says why the dotfiles can't be brought up to date, and what helps.
func (d FleetHostViewData) dotTrouble() (title, detail string) {
	s, v := d.Snapshot, d.Verdict
	switch {
	case v.DotDirty:
		title, detail = "Unsaved changes in the dotfiles", "Commit and push them, or throw them away."
	case v.DotDiverged:
		title = "The dotfiles have diverged"
		detail = fmt.Sprintf("This machine has %s of its own and misses %d. Merge them over SSH.", Plural(s.DotAhead, "commit"), s.DotBehind)
	case s.DotAhead > 0:
		title, detail = "Unpushed dotfiles", fmt.Sprintf("Push %s so that every machine gets them.", Plural(s.DotAhead, "commit"))
	case v.DotBlockedReason != "":
		title, detail = "The dotfiles can't be updated", v.DotBlockedReason
	case s.DotFetchError != "":
		title, detail = "The dotfiles couldn't be fetched", s.DotFetchError
	default:
		return "", ""
	}
	if v.UpdateMode == "os_only" {
		detail = FullStop(detail) + " Until then, only packages are updated."
	}
	return title, detail
}

// dotToGet reports whether there are new dotfiles that no update brings.
func (d FleetHostViewData) dotToGet() bool {
	return d.Snapshot.DotBehind > 0 && !(d.Verdict.HasTend && d.Verdict.Features.Dotfiles)
}

func (d FleetHostViewData) dotRange() string {
	text := "From " + shortHex(d.Snapshot.DotCommit, 7)
	if sha := upstreamCommitForMerge(d); sha != "" {
		text += " to " + shortHex(sha, 7)
	}
	if at := d.Snapshot.DotFetchedAt; at != nil {
		text += ", compared " + formatRelativeAge(*at)
	}
	return text + "."
}

// work names what an update would install, or is empty.
func (d FleetHostViewData) work() (text string, n int) {
	v := d.Verdict
	if !v.HasAutomatedWork {
		return "", 0
	}
	full := v.DotProblem == "" && v.UpdateMode != "os_only"
	var pkgs, dot, setup int
	if v.Features.Packages && !v.TendProxmox {
		pkgs = v.PackagesCount
	}
	if full && v.Features.AUR == "aurlock" {
		pkgs += v.AURCleanAutoCount + v.AURApprovedInDotCount
	}
	if full && v.Features.Dotfiles {
		dot = v.DotBehind
	}
	if full && v.Features.Arcus && !d.setupToReview() {
		setup = v.ArcusSteps
	}
	var parts []string
	for _, p := range []struct {
		n    int
		noun string
	}{{pkgs, "update"}, {dot, "dotfiles change"}, {setup, "setup change"}} {
		if p.n > 0 {
			parts, n = append(parts, Plural(p.n, p.noun)), n+p.n
		}
	}
	return List(parts), n
}

// state says how the machine is: a lamp and one plain sentence.
func (d FleetHostViewData) state() (lamp, text string) {
	h, s, v := d.Host, d.Snapshot, d.Verdict
	switch {
	case !h.Enabled:
		return "off", "Turned off in Backplane, so it isn't checked or updated."
	case h.RackMode == "blueprint":
		return "off", "Part of a planned rack, so it isn't checked or updated."
	case d.ActiveJob.Changing():
		return "busy", jobDoing(*d.ActiveJob, v) + "."
	case h.NeedsReconcile:
		return "bad", "Contact was lost during the last change."
	case d.Guest != nil && GuestDown(d.Guest.Live) != "":
		if h.AutoUpdateSince != nil { // it should be on
			return "bad", Sentence(GuestDown(d.Guest.Live)) + "."
		}
		return "off", Sentence(GuestDown(d.Guest.Live)) + "."
	case s == nil && d.ActiveJob != nil:
		return "busy", "Checking it for the first time."
	case s == nil:
		return "off", "It hasn't been checked yet."
	case d.off():
		lamp, text = "off", "Off"
		if h.AutoUpdateSince != nil { // it should be on, so this may as well be the network
			lamp, text = "bad", "No contact"
		}
		if s.UnreachableSince != nil {
			text += " since " + Clock(*s.UnreachableSince, time.Now())
		}
		return lamp, text + "."
	case !s.Reachable:
		return "bad", "Backplane can't check it."
	case s.TendUnknown && !s.Busy:
		return "bad", "tend didn't answer the last check."
	case s.Busy || s.TendLockHeld:
		return "busy", "Something else is running on it."
	}
	todos := d.todos()
	lamp = "ok"
	if len(todos) > 0 {
		lamp = "wait"
	}
	if slices.ContainsFunc(todos, func(t machineTodo) bool { return t.Bad }) {
		lamp = "bad"
	}
	needs := "one thing needs you"
	if len(todos) > 1 {
		needs = NumberWord(len(todos)) + " things need you"
	}
	work, n := d.work()
	if work == "" {
		if len(todos) == 1 {
			return lamp, todos[0].Title + "."
		}
		if len(todos) > 0 {
			return lamp, Sentence(needs) + "."
		}
		return lamp, "Everything is up to date."
	}
	work += Verb(n, " is", " are")
	switch {
	case v.UpdateMode == "":
		work += " waiting"
	case h.AutoUpdateSince != nil:
		work += " ready for tonight"
	default:
		work += " ready"
	}
	if lamp == "ok" && (h.AutoUpdateSince == nil || v.UpdateMode == "") {
		lamp = "wait"
	}
	if len(todos) > 0 {
		work += ", and " + needs
	}
	return lamp, work + "."
}

// showError reports whether the error of the last check belongs at the top of the page.
func (d FleetHostViewData) showError() bool {
	return d.Snapshot != nil && d.Snapshot.LastError != "" && !d.off()
}

// facts are the technical details, in plain words.
func (d FleetHostViewData) facts() []machineFact {
	h, s, v := d.Host, d.Snapshot, d.Verdict
	changes := "Allowed"
	if !h.AllowRemoteApply {
		changes = "Not allowed, it's only checked"
	}
	login := h.SSHUser + "@" + h.Address
	if h.SSHPort != 22 {
		login += fmt.Sprintf(", port %d", h.SSHPort)
	}
	out := []machineFact{
		{Label: "Login", Text: login},
		{Label: "Remote apply", Text: changes},
	}
	if s == nil {
		return out
	}
	add := func(label, text string) { out = append(out, machineFact{Label: label, Text: text}) }
	if d.off() && s.LastError != "" {
		add("Last answer", s.LastError)
	}
	system := s.OSBackend
	if s.TendOSBackend != "" && s.TendOSBackend != system {
		system = strings.TrimPrefix(system+", "+s.TendOSBackend, ", ")
	}
	if system != "" {
		add("System", system)
	}
	sudo := func(probed, ready bool) string {
		switch {
		case !h.AllowRemoteApply || !probed:
			return ""
		case ready:
			return ", sudo works"
		}
		return ", sudo rule missing"
	}
	if d.hasTend() {
		add("tend", s.TendVersion+sudo(s.TendSudoProbed, s.TendSudoReady))
	}
	if d.tendWorks() && v.State != "disabled" {
		switch {
		case !v.Features.Packages:
			add("Packages", "Not updated by tend")
		case v.TendProxmox:
			add("Packages", "Proxmox VE, updated by hand")
		case v.PackagesCount == 0 && v.CheckError == "":
			add("Packages", "Up to date")
		}
		if d.aurByTend() && v.AURNeedsReviewCount+v.AURCleanAutoCount+v.AURApprovedInDotCount == 0 && v.CheckError == "" {
			add("AUR", "Up to date")
		}
	}
	if d.TendCheck != nil {
		if a := d.TendCheck.Advisories; a.RebuildSkipped != "" || a.RebuildError != "" {
			add("Rebuild scan", cmp.Or(a.RebuildError, a.RebuildSkipped))
		}
	}
	if !d.hasArcus() {
		return out
	}
	add("arcus", s.ArcusVersion+sudo(s.SudoProbed, s.SudoReady))
	if !s.DotTracked {
		add("Dotfiles", "Not tracked, or not checked yet")
		return out
	}
	out = append(out, machineFact{Label: "Dotfiles", Text: dotBranchName(d) + " at", Code: shortHex(s.DotCommit, 7), Hint: s.DotCommit})
	compared := "Not compared yet. Check the machine to do it."
	if s.DotFetchedAt != nil {
		at := ", compared " + formatRelativeAge(*s.DotFetchedAt)
		switch {
		case s.DotFetchError != "":
			compared = "Couldn't be fetched " + formatRelativeAge(*s.DotFetchedAt)
		case s.DotBehind > 0 && s.DotAhead > 0:
			compared = fmt.Sprintf("%d behind and %d ahead%s", s.DotBehind, s.DotAhead, at)
		case s.DotBehind > 0:
			compared = fmt.Sprintf("%d behind%s", s.DotBehind, at)
		case s.DotAhead > 0:
			compared = fmt.Sprintf("%d ahead%s", s.DotAhead, at)
		default:
			compared = "Up to date" + at
		}
	}
	add("Upstream", compared)
	return out
}

// lately tells what happened on the machine, newest first. Checks that went well are left to the jobs.
func (d FleetHostViewData) lately() []HomeLogLine {
	var out []HomeLogLine
	for _, j := range d.RecentJobs {
		quiet := j.Status == "succeeded" && (j.Kind == "status" || j.Kind == "fetch" || j.Kind == "preview")
		if j.IsActiveStatus() || quiet || j.FinishedAt == nil {
			continue
		}
		text := jobTitle(j)
		if j.ErrorText != "" {
			text += ": " + j.ErrorText
		}
		if out = append(out, HomeLogLine{At: Sentence(Clock(*j.FinishedAt, time.Now())), Text: text}); len(out) == 6 {
			break
		}
	}
	return out
}

// jobDoing says what a queued or running job does.
func jobDoing(j store.FleetJob, v fleet.HostVerdict) string {
	switch j.Kind {
	case "status", "fetch":
		return "Checking the machine"
	case "preview":
		return "Working out the setup changes"
	case "tend_run":
		if j.Status == "queued" {
			return "Waiting to update"
		}
		for _, s := range v.StepperSlots() {
			if s.State == "active" {
				return "Updating: " + lowerFirst(stepName(s))
			}
		}
		return "Updating"
	case "tend_approve_aur":
		return "Approving " + aurJobPackage(j)
	case "tend_restart_service":
		return "Restarting " + cmp.Or(j.TargetRef, "a service")
	case store.RestartKind:
		return "Restarting to finish an update"
	case "merge_plan":
		return "Getting the latest dotfiles"
	}
	return "Applying setup changes"
}

// jobTitle names a job by what came of it.
func jobTitle(j store.FleetJob) string {
	done, noun := "Applied setup changes", "Setup changes"
	target := cmp.Or(j.TargetRef, "part of the setup")
	switch j.Kind {
	case "status":
		done, noun = "Checked", "Check"
	case "fetch":
		done, noun = "Compared the dotfiles", "Dotfiles comparison"
	case "preview":
		done, noun = "Previewed setup changes", "Preview"
		switch j.Action {
		case "on", "off":
			done, noun = "Previewed turning "+j.Action+" "+target, "Preview of turning "+j.Action+" "+target
		case "rollback":
			done, noun = "Previewed going back to "+shortHex(target, 10), "Preview of going back to "+shortHex(target, 10)
		}
	case "merge_plan":
		done, noun = "Got the latest dotfiles", "Getting the dotfiles"
	case "on", "off":
		done, noun = "Turned "+j.Kind+" "+target, "Turning "+j.Kind+" "+target
	case "rollback":
		done, noun = "Went back to "+shortHex(target, 10), "Going back to "+shortHex(target, 10)
	case "tend_run":
		done, noun = "Updated", "Update"
		if j.Actor == store.ActorSchedule {
			done, noun = "Updated itself", "Nightly update"
		}
		if j.StartedAt != nil && j.FinishedAt != nil {
			if took := j.FinishedAt.Sub(*j.StartedAt); took >= time.Minute {
				done += " in " + Plural(int(took.Round(time.Minute)/time.Minute), "minute")
			}
		}
		if j.Action == "os_only" {
			done, noun = done+", packages only", noun+" of packages only"
		}
	case "tend_approve_aur":
		done, noun = "Approved "+aurJobPackage(j), "Approval of "+aurJobPackage(j)
	case "tend_restart_service":
		svc := cmp.Or(j.TargetRef, "a service")
		done, noun = "Restarted "+svc, "Restart of "+svc
	case store.RestartKind:
		done, noun = "Restarted to finish an update", "Restart"
		if j.Status == "cancelled" { // the reason follows
			return "Didn't restart"
		}
	}
	switch j.Status {
	case "succeeded":
		return done
	case "queued":
		return noun + " is waiting"
	case "running":
		return noun + " is running"
	case "cancelled":
		return noun + " was cancelled"
	case "outcome_unknown":
		return noun + " lost contact"
	}
	return noun + " failed"
}

func jobLamp(status string) string {
	switch status {
	case "succeeded":
		return "ok"
	case "running":
		return "busy"
	case "queued", "cancelled":
		return "off"
	}
	return "bad"
}

func aurJobPackage(j store.FleetJob) string {
	if pkg, _, err := fleet.ParseTargetAUR(j.TargetRef); err == nil {
		return pkg
	}
	return "an AUR change"
}

func jobResiduals(j store.FleetJob) []string {
	if j.Kind != "tend_run" || j.PlanJSON == "" || (j.Status != "succeeded" && j.Status != "failed") {
		return nil
	}
	rep, err := fleet.ParseTendRun(j.PlanJSON)
	if err != nil {
		return nil
	}
	return fleet.TendRunResiduals(rep)
}

// stepName is what a step of an update is called on the page.
func stepName(s fleet.StepperSlot) string {
	switch s.Key {
	case "dot-pull":
		return "Dotfiles"
	case "packages":
		return "Packages"
	case "arcus":
		return "Setup"
	case "aur":
		return "AUR"
	case "steps":
		return "Tools"
	case "post-checks":
		return "Last checks"
	}
	return s.Label
}

func lowerFirst(s string) string {
	if s == "AUR" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

func formatRelativeAge(t time.Time) string {
	d := max(time.Since(t), 0)
	switch {
	case t.IsZero():
		return "never"
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return Plural(int(d.Minutes()), "minute") + " ago"
	case d < 24*time.Hour:
		return Plural(int(d.Hours()), "hour") + " ago"
	}
	return Plural(int(d.Hours()/24), "day") + " ago"
}
