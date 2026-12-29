package server

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/integrations"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// It is 08:00 and the next nightly window opens tomorrow at 04:00.
var (
	homeNow    = time.Date(2026, 3, 10, 8, 0, 0, 0, time.Local)
	homeWindow = fleet.Window{Open: homeNow.Add(20 * time.Hour), Close: homeNow.Add(23 * time.Hour)}
)

const (
	allFeatures = `"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"`
	shaA        = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB        = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func ptr[T any](v T) *T { return &v }

// box is a machine that was just checked and is up to date, changed by edits.
func box(id int64, name string, edits ...func(*store.ManagedHostWithStatus)) store.ManagedHostWithStatus {
	h := store.ManagedHostWithStatus{
		Host: store.ManagedHost{
			ID: id, Name: name, Address: name + ".example.invalid", SSHPort: 22, SSHUser: "ops",
			Enabled: true, AllowRemoteApply: true, AllowAutoApproveCleanAUR: true,
		},
		Snapshot: &store.ManagedHostSnapshot{
			HostID: id, CheckedAt: homeNow.Add(-20 * time.Minute), CompleteAt: ptr(homeNow.Add(-20 * time.Minute)),
			Reachable: true, Answered: true, DotTracked: true, DotRepoRoot: "/opt/dot", DotCommit: shaA,
			TendVersion: "0.3.2", TendSudoProbed: true, TendSudoReady: true,
			StatusJSON: `{"schema_version":1,"dot":{"tracked":true},"plan":{"steps":[]},"doctor":{"issues":0}}`,
		},
	}
	tend("")(&h)
	for _, e := range edits {
		e(&h)
	}
	return h
}

func tend(extra string) func(*store.ManagedHostWithStatus) { return tendWith(allFeatures, extra) }

func tendWith(features, extra string) func(*store.ManagedHostWithStatus) {
	return func(h *store.ManagedHostWithStatus) {
		h.Snapshot.TendJSON = `{"schema_version":2,"tend_version":"0.3.2","features":{` + features + `}` + extra + `}`
	}
}

func snap(edit func(*store.ManagedHostSnapshot)) func(*store.ManagedHostWithStatus) {
	return func(h *store.ManagedHostWithStatus) { edit(h.Snapshot) }
}

func host(edit func(*store.ManagedHost)) func(*store.ManagedHostWithStatus) {
	return func(h *store.ManagedHostWithStatus) { edit(&h.Host) }
}

func packages(n int) func(*store.ManagedHostWithStatus) {
	return snap(func(s *store.ManagedHostSnapshot) { s.TendPackagesCount = n })
}

func review(steps int, reasons ...string) func(*store.ManagedHostWithStatus) {
	return snap(func(s *store.ManagedHostSnapshot) {
		s.PendingSteps = steps
		if len(reasons) > 0 {
			s.StatusJSON = `{"schema_version":1,"dot":{"tracked":true},"plan":{"steps":[],"review_reasons":["` + strings.Join(reasons, `","`) + `"]}}`
		}
	})
}

func gone(since time.Duration) func(*store.ManagedHostWithStatus) {
	return snap(func(s *store.ManagedHostSnapshot) {
		s.Reachable, s.Answered, s.LastError = false, false, "dial tcp: i/o timeout"
		s.UnreachableSince = ptr(homeNow.Add(-since))
	})
}

func refuses(since time.Duration, reason string) func(*store.ManagedHostWithStatus) {
	return func(h *store.ManagedHostWithStatus) {
		gone(since)(h)
		h.Snapshot.Answered, h.Snapshot.LastError = true, reason
	}
}

func job(kind, status string) func(*store.ManagedHostWithStatus) {
	return func(h *store.ManagedHostWithStatus) {
		h.ActiveJob = &store.FleetJob{ID: 9, HostID: h.Host.ID, HostName: h.Host.Name, Kind: kind, Status: status, TargetRef: "demo@" + shaA}
		if kind == "tend_restart_service" {
			h.ActiveJob.TargetRef = "syncthing"
		}
	}
}

var (
	nightly   = host(func(h *store.ManagedHost) { h.AutoUpdateSince = ptr(homeNow.Add(-240 * time.Hour)) })
	readOnly  = host(func(h *store.ManagedHost) { h.AllowRemoteApply, h.AllowAutoApproveCleanAUR = false, false })
	disabled  = host(func(h *store.ManagedHost) { h.Enabled = false })
	planned   = host(func(h *store.ManagedHost) { h.RackMode = "blueprint" })
	lostTouch = host(func(h *store.ManagedHost) { h.NeedsReconcile = true })
	noTend    = snap(func(s *store.ManagedHostSnapshot) { s.TendVersion, s.TendJSON = "", "" })
	noSudo    = snap(func(s *store.ManagedHostSnapshot) { s.TendSudoReady = false })
	proxmox   = snap(func(s *store.ManagedHostSnapshot) { s.TendProxmox, s.TendSudoReady = true, false })
	dirty     = snap(func(s *store.ManagedHostSnapshot) { s.DotDirty, s.DotDirtyFiles = true, " M zshrc\n?? new.toml" })
	badArcus  = snap(func(s *store.ManagedHostSnapshot) { s.ArcusVersion, s.SudoProbed, s.SudoReady = "0.23.0", true, false })
	reboot    = snap(func(s *store.ManagedHostSnapshot) { s.TendRebootRequired = true })
	behind    = snap(func(s *store.ManagedHostSnapshot) { s.DotBehind = 2 })
	oldTend   = snap(func(s *store.ManagedHostSnapshot) { s.TendVersion = "0.2.2" })
	fetchFail = snap(func(s *store.ManagedHostSnapshot) {
		s.DotFetchedAt, s.DotFetchError = ptr(homeNow), "fatal: unable to access the remote."
	})
)

func silent(d time.Duration) func(*store.ManagedHostWithStatus) {
	return snap(func(s *store.ManagedHostSnapshot) {
		s.TendUnknown, s.TendSilentSince = true, ptr(homeNow.Add(-d))
	})
}

func aurJSON(pkg, commit, rest string) string {
	return `{"pkgbase":"` + pkg + `","installed_version":"1.0-1","aur_version":"1.1-1","aur_commit":"` + commit + `",` + rest + `}`
}

func aur(items ...string) func(*store.ManagedHostWithStatus) {
	return tend(`,"aur_outdated":[` + strings.Join(items, ",") + `]`)
}

func services(json string) func(*store.ManagedHostWithStatus) {
	return tend(`,"advisories":{"services_pending":[` + json + `]}`)
}

func input(hosts ...store.ManagedHostWithStatus) homeInput {
	return homeInput{now: homeNow, hosts: hosts, next: homeWindow}
}

func fleetIncidentOf(id int64, kind, title, message string) store.AlertEvent {
	return store.AlertEvent{ID: 40 + id, SourceKey: fmt.Sprintf("fleet:%d:%s", id, kind), Severity: "warning", Title: title, Message: message}
}

// show writes a decision out: its kind, what it says, and what it offers.
func show(a views.HomeAsk) string {
	offers := []string{}
	add := func(ok bool, format string, args ...any) {
		if ok {
			offers = append(offers, fmt.Sprintf(format, args...))
		}
	}
	add(a.Link != "", "link=%s", a.Link)
	add(a.HostID != 0, "host=%d", a.HostID)
	add(len(a.HostIDs) > 0, "update=%v", a.HostIDs)
	add(a.AlertID != 0, "alert=%d", a.AlertID)
	add(a.Service != "", "service=%s", a.Service)
	add(a.Settle, "settle")
	add(a.CheckAgain, "check")
	add(a.Reconnect, "reconnect")
	add(len(a.Files) > 0, "files=%d", len(a.Files))
	add(a.Command != "", "command")
	add(a.AUR.PkgBase != "", "aur=%s", a.AUR.PkgBase)
	add(a.Failed != "", "failed=%s", a.Failed)
	return strings.Join([]string{a.Kind, a.Title, a.Detail, strings.Join(offers, " ")}, " | ")
}

func TestHomeDecisions(t *testing.T) {
	clean := `"clean_bump":true`
	tests := []struct {
		name string
		in   homeInput
		want []string
	}{
		{"nothing to decide", input(box(1, "pc"), box(2, "nas", nightly, packages(4))), nil},

		{"incident elsewhere", homeInput{incidents: []store.AlertEvent{{ID: 3, SourceKey: "probe:1", Title: "Router is down", Message: "No answer to ping."}}},
			[]string{"incident | Router is down | No answer to ping. | link=/probes alert=3"}},
		{"failed update offers another try", func() homeInput {
			in := input(box(1, "nas", nightly, packages(4)))
			in.incidents = []store.AlertEvent{fleetIncidentOf(1, "update", "nas wasn't updated", "The last update failed: disk full")}
			return in
		}(), []string{"incident | nas wasn't updated | The last update failed: disk full | link=/machines/1 host=1 update=[1] alert=41"}},
		{"failed update of a machine that waits for a click is offered once", func() homeInput {
			in := input(box(1, "pc", packages(4)), box(2, "laptop", packages(1)))
			in.incidents = []store.AlertEvent{fleetIncidentOf(1, "update", "pc wasn't updated", "The last update failed: disk full")}
			return in
		}(), []string{
			"incident | pc wasn't updated | The last update failed: disk full | link=/machines/1 host=1 update=[1] alert=41",
			"update | 5 updates on pc and laptop. | update=[1 2]",
		}},
		{"failed update is left alone while the next one runs", func() homeInput {
			in := input(box(1, "nas", nightly, packages(4), job("tend_run", "running")))
			in.incidents = []store.AlertEvent{fleetIncidentOf(1, "update", "nas wasn't updated", "The last update failed: disk full")}
			return in
		}(), nil},
		{"missed update without a way to run one", func() homeInput {
			in := input(box(1, "nas", nightly, readOnly))
			in.incidents = []store.AlertEvent{fleetIncidentOf(1, "update", "nas wasn't updated", "No update ran.")}
			return in
		}(), []string{"incident | nas wasn't updated | No update ran. | link=/machines/1 host=1 alert=41"}},
		{"machine that updates itself is off at night: one decision", func() homeInput {
			in := input(box(1, "nas", nightly, gone(5*time.Hour)))
			in.incidents = []store.AlertEvent{
				fleetIncidentOf(1, "contact", "Can't reach nas", "No contact since Tue 10 Mar 03:00."),
				fleetIncidentOf(1, "update", "nas wasn't updated", "No update ran. Right now it's off."),
			}
			return in
		}(), []string{"incident | Can't reach nas | No contact since Tue 10 Mar 03:00. | link=/machines/1 host=1 alert=41 check"}},
		{"missed update and a restart that went wrong", func() homeInput {
			in := input(box(1, "nas", nightly))
			in.incidents = []store.AlertEvent{
				fleetIncidentOf(1, "restart", "The restart of nas went wrong", "It isn't back."),
				fleetIncidentOf(1, "update", "nas wasn't updated", "No update ran."),
			}
			return in
		}(), []string{
			"incident | The restart of nas went wrong | It isn't back. | link=/machines/1 host=1 alert=41 check",
			"incident | nas wasn't updated | No update ran. | link=/machines/1 host=1 update=[1] alert=41"}},
		{"missed update explained by another decision", func() homeInput {
			in := input(box(1, "nas", nightly, noSudo))
			in.incidents = []store.AlertEvent{fleetIncidentOf(1, "update", "nas wasn't updated", "No update ran.")}
			return in
		}(), []string{"blocked | nas can't be updated: tend's sudo rule is missing | Connect the machine again to add the rule. | host=1 reconnect"}},
		{"acknowledged incident", homeInput{incidents: []store.AlertEvent{{ID: 3, SourceKey: "probe:1", Title: "Router is down", Acknowledged: true}}}, nil},
		{"incidents of machines that don't take part", func() homeInput {
			in := input(box(1, "old", disabled), box(2, "idea", planned))
			for id := range int64(3) {
				in.incidents = append(in.incidents, fleetIncidentOf(id+1, "contact", "Can't reach it", "No contact."))
			}
			return in
		}(), nil},

		{"lost contact", input(box(1, "pc", lostTouch, packages(3))), []string{
			"lost | Contact with pc was lost during the last change | A check couldn't tell how it ended. Have a look at the machine, then mark this as settled. | host=1 settle"}},
		{"lost contact, not checked since", input(box(1, "pc", lostTouch, func(h *store.ManagedHostWithStatus) {
			h.LatestUnknown = &store.FleetJob{FinishedAt: ptr(homeNow.Add(-time.Minute))}
		})), []string{
			"lost | Contact with pc was lost during the last change | Backplane doesn't know how it ended, and leaves the machine alone until it does. | host=1"}},
		{"lost contact, checked since", input(box(1, "pc", lostTouch, func(h *store.ManagedHostWithStatus) {
			h.LatestUnknown = &store.FleetJob{FinishedAt: ptr(homeNow.Add(-time.Hour))}
		})), []string{
			"lost | Contact with pc was lost during the last change | A check couldn't tell how it ended. Have a look at the machine, then mark this as settled. | host=1 settle"}},
		{"lost contact and still gone", input(box(1, "pc", lostTouch, gone(time.Hour))), []string{
			"lost | Contact with pc was lost during the last change | Backplane doesn't know how it ended, and leaves the machine alone until it does. It can't be reached right now. | host=1"}},

		{"answers but can't be checked", input(box(1, "pc", refuses(2*time.Hour, "ssh: handshake failed: key mismatch"))), []string{
			"blocked | Backplane can't check pc | ssh: handshake failed: key mismatch. The machine is on, but it isn't updated until this works. | host=1"}},
		{"is just starting up", input(box(1, "pc", refuses(5*time.Minute, "ssh: handshake failed: EOF"))), nil},
		{"never could be checked", input(box(1, "pc", refuses(time.Minute, "ssh: no key fits"), snap(func(s *store.ManagedHostSnapshot) { s.CompleteAt, s.ArcusVersion, s.TendVersion = nil, "", "" }))), []string{
			"blocked | Backplane can't check pc | ssh: no key fits. The machine is on, but it isn't updated until this works. | host=1"}},
		{"another host key is shown at once, and once", func() homeInput {
			in := input(box(1, "pc", refuses(time.Minute, bpssh.ErrHostKeyChanged.Error())), box(2, "nas", nightly, refuses(5*time.Hour, bpssh.ErrHostKeyChanged.Error())))
			in.incidents = []store.AlertEvent{
				fleetIncidentOf(2, "contact", "Can't check nas", "Its host key has changed."),
				fleetIncidentOf(2, "update", "nas wasn't updated", "No update ran."),
			}
			return in
		}(), []string{
			"blocked | Backplane can't check pc: its host key has changed | If you reinstalled the machine, connect it again. If not, find out what answers at pc.example.invalid. | host=1 reconnect",
			"blocked | Backplane can't check nas: its host key has changed | If you reinstalled the machine, connect it again. If not, find out what answers at nas.example.invalid. | host=2 reconnect"}},
		{"another host key after contact was lost", input(box(1, "pc", lostTouch, refuses(time.Minute, bpssh.ErrHostKeyChanged.Error()))), []string{
			"lost | Contact with pc was lost during the last change | Backplane doesn't know how it ended, and leaves the machine alone until it does. It can't be reached right now. | host=1",
			"blocked | Backplane can't check pc: its host key has changed | If you reinstalled the machine, connect it again. If not, find out what answers at pc.example.invalid. | host=1 reconnect"}},
		{"no host key on record", input(box(1, "pc", refuses(time.Minute, bpssh.ErrHostKeyUnknown.Error()))), []string{
			"blocked | Backplane can't check pc: its host key isn't known | Connect the machine again to save it. | host=1 reconnect"}},
		{"is off", input(box(1, "pc", gone(50*time.Hour), packages(4))), nil},

		{"tend missing", input(box(1, "pc", noTend)), []string{
			"blocked | pc can't be updated: tend isn't installed | Connect the machine again to install it. | host=1 reconnect"}},
		{"tend missing next to arcus", input(box(1, "pc", noTend, snap(func(s *store.ManagedHostSnapshot) { s.ArcusVersion = "0.23.0" }))), []string{
			"blocked | pc can't be updated: tend isn't installed | Install its package, then connect the machine again. | host=1 reconnect"}},
		{"tend unknown because the check was cut short", input(box(1, "pc", noTend, snap(func(s *store.ManagedHostSnapshot) { s.TendUnknown = true }))), nil},
		{"tend stopped answering", input(box(1, "pc", silent(2*time.Hour))), nil},
		{"tend hasn't answered for hours", input(box(1, "pc", silent(4*time.Hour))), []string{
			"blocked | Backplane can't check pc: tend doesn't answer | The machine isn't updated until this works. To see why, run tend check on it. | host=1"}},
		{"tend has never answered", input(box(1, "pc", noTend, silent(time.Minute))), []string{
			"blocked | Backplane can't check pc: tend doesn't answer | The machine isn't updated until this works. To see why, run tend check on it. | host=1"}},
		{"back from being off, and arcus is busy", input(box(1, "pc", snap(func(s *store.ManagedHostSnapshot) {
			s.Busy, s.TendUnknown, s.CompleteAt = true, true, nil
		}))), nil},
		{"tend too old", input(box(1, "pc", snap(func(s *store.ManagedHostSnapshot) {
			s.TendVersion, s.TendJSON, s.TendBin = "0.1.4", `{"schema_version":1,"tend_version":"0.1.4"}`, fleet.TendBinaryLocal
		}))), []string{"blocked | tend on pc is too old | It has 0.1.4. Backplane needs 0.2 or newer. Connect the machine again to update it. | host=1 reconnect"}},
		{"tend too old, from a package", input(box(1, "pc", snap(func(s *store.ManagedHostSnapshot) {
			s.TendVersion, s.TendJSON, s.TendBin = "0.1.4", `{"schema_version":1,"tend_version":"0.1.4"}`, fleet.TendBinaryPackage
		}))), []string{"blocked | tend on pc is too old | It has 0.1.4. Backplane needs 0.2 or newer. Update its package. | host=1"}},
		{"tend misconfigured", input(box(1, "pc", tend(`,"config_error":"unknown config key(s): bogus"`))), []string{
			"blocked | tend's config on pc has an error | Unknown config key(s): bogus. | host=1"}},
		{"sudo rule missing", input(box(1, "pc", noSudo)), []string{
			"blocked | pc can't be updated: tend's sudo rule is missing | Connect the machine again to add the rule. | host=1 reconnect"}},
		{"sudo rule never tested", input(box(1, "pc", noSudo, snap(func(s *store.ManagedHostSnapshot) { s.TendSudoProbed = false }))), []string{
			"blocked | tend's sudo rule on pc hasn't been tested | Checking the machine tests it. | host=1"}},
		{"arcus without its sudo rule hides nothing else", func() homeInput {
			in := input(box(1, "pc", badArcus, packages(3), review(1, "x")), box(2, "nas", nightly, badArcus))
			in.incidents = []store.AlertEvent{fleetIncidentOf(2, "update", "nas wasn't updated", "The last update failed: arcus failed")}
			return in
		}(), []string{
			"incident | nas wasn't updated | The last update failed: arcus failed | link=/machines/2 host=2 update=[2] alert=42",
			"blocked | arcus can't change the setup of pc: its sudo rule is missing or outdated | Packages still update. Connect the machine again to add the rule. | host=1 reconnect",
			"blocked | arcus can't change the setup of nas: its sudo rule is missing or outdated | Packages still update. Connect the machine again to add the rule. | host=2 reconnect",
			"arcus | pc has 1 setup change to review | X | host=1",
			"update | 3 updates on pc. Checks and updates nas too. | update=[1 2]",
		}},
		{"arcus's sudo rule works", input(box(1, "pc", badArcus, snap(func(s *store.ManagedHostSnapshot) { s.SudoReady = true }))), nil},
		{"arcus's sudo rule was never tested", input(box(1, "pc", badArcus, snap(func(s *store.ManagedHostSnapshot) { s.SudoProbed = false }))), nil},
		{"arcus's sudo rule on a read-only machine", input(box(1, "pc", badArcus, readOnly)), nil},
		{"arcus isn't part of the updates", input(box(1, "pc", badArcus, tendWith(`"packages":true`, ""))), nil},
		{"arcus isn't installed", input(box(1, "pc", badArcus, snap(func(s *store.ManagedHostSnapshot) { s.ArcusVersion = "" }))), nil},
		{"both sudo rules missing", input(box(1, "pc", badArcus, noSudo)), []string{
			"blocked | pc can't be updated: tend's sudo rule is missing | Connect the machine again to add the rule. | host=1 reconnect"}},
		{"nothing blocks a machine Backplane may not change", input(box(1, "pc", readOnly, noTend)), nil},
		{"Proxmox VE needs no sudo rule", input(box(1, "pve", proxmox, packages(12))), nil},

		{"unsaved dotfiles", input(box(1, "pc", dirty)), []string{
			"dotfiles | pc has unsaved dotfiles | Commit and push them, or throw them away. Until then, only its packages are updated. | host=1 files=2 command"}},
		{"unsaved dotfiles where Backplane may change nothing", input(box(1, "pc", dirty, readOnly)), []string{
			"dotfiles | pc has unsaved dotfiles | Commit and push them, or throw them away. | host=1 files=2 command"}},
		{"diverged dotfiles", input(box(1, "pc", snap(func(s *store.ManagedHostSnapshot) { s.DotAhead, s.DotBehind = 1, 3 }))), []string{
			"dotfiles | The dotfiles on pc have diverged | It has 1 commit of its own and misses 3. Until then, only its packages are updated. | host=1 command"}},
		{"unpushed dotfiles", input(box(1, "pc", snap(func(s *store.ManagedHostSnapshot) { s.DotAhead = 2 }))), []string{
			"dotfiles | pc has unpushed dotfiles | Push 2 commits so that every machine gets them. Until then, only its packages are updated. | host=1 command"}},
		{"dotfiles tend won't touch", input(box(1, "pc", tend(`,"dot":{"tracked":true,"blocked":"no upstream branch"}`))), []string{
			"dotfiles | The dotfiles on pc can't be updated | No upstream branch. Until then, only its packages are updated. | host=1 command"}},
		{"dotfiles that couldn't be fetched", input(box(1, "pc", fetchFail)), []string{
			"dotfiles | The dotfiles on pc couldn't be fetched | Fatal: unable to access the remote. Until then, only its packages are updated. | host=1 check"}},
		{"dotfiles without packages", input(box(1, "pc", dirty, tendWith(`"dotfiles":true`, ""))), []string{
			"dotfiles | pc has unsaved dotfiles | Commit and push them, or throw them away. | host=1 files=2 command"}},

		{"setup changes to review", input(box(1, "pc", review(2, "removes managed file: /etc/x.conf", "b", "c", "d"))), []string{
			"arcus | pc has 2 setup changes to review | Removes managed file: /etc/x.conf; b; c; and 1 more | host=1"}},
		{"setup changes an old tend can't tell apart", input(box(1, "pc", oldTend, review(1))), []string{
			"arcus | pc has 1 setup change to review | They aren't applied until you have seen them. | host=1"}},
		{"safe setup changes", input(box(1, "pc", review(3))), []string{"update | 3 setup changes on pc. | update=[1]"}},

		{"AUR change with warnings", input(box(1, "pc", aur(aurJSON("demo", shaA, `"flags":[{"group":"net","text":"runs curl"},{"group":"who","text":"new maintainer"}]`)))), []string{
			"aur | demo has 2 warnings | Runs curl; new maintainer. Your answer counts for every machine. | host=1 aur=demo"}},
		{"AUR change with a reason", input(box(1, "pc", aur(aurJSON("demo", shaA, `"clean_bump_reason":"PKGBUILD functions or tail changed"`)))), []string{
			"aur | demo has a change to review | PKGBUILD functions or tail changed. Your answer counts for every machine. | host=1 aur=demo"}},
		{"AUR change without a reason", input(box(1, "pc", aur(aurJSON("demo", shaA, `"clean_bump":false`)))), []string{
			"aur | demo has a change to review | It changed more than its version. Your answer counts for every machine. | host=1 aur=demo"}},
		{"AUR change nobody approves automatically", input(
			box(1, "pc", aur(aurJSON("demo", shaA, clean)), host(func(h *store.ManagedHost) { h.AllowAutoApproveCleanAUR = false })),
			box(2, "laptop", aur(aurJSON("demo", shaA, clean))),
		), []string{
			"aur | demo has a new version | AUR updates aren't approved automatically on pc. Your answer counts for every machine. | host=1 aur=demo",
			"update | 1 update on laptop. Checks and updates pc too. | update=[1 2]",
		}},
		{"AUR change that is approved already", func() homeInput {
			in := input(box(1, "pc", aur(aurJSON("demo", shaA, `"clean_bump":false`))))
			in.approved = map[string]bool{"demo@" + shaA: true}
			return in
		}(), []string{"update | 1 update on pc. | update=[1]"}},
		{"AUR change of a machine that is turned off in Backplane", input(
			box(1, "old", disabled, aur(aurJSON("demo", shaA, clean), aurJSON("other", shaB, `"clean_bump":false`)), host(func(h *store.ManagedHost) { h.AllowAutoApproveCleanAUR = false })),
			box(2, "pc", aur(aurJSON("demo", shaA, clean))),
		), []string{"update | 1 update on pc. | update=[2]"}},
		{"AUR change on a read-only machine next to a turned-off one", input(
			box(1, "old", disabled, aur(aurJSON("demo", shaA, `"clean_bump":false`))),
			box(2, "pc", readOnly, aur(aurJSON("demo", shaA, `"clean_bump":false`))),
		), []string{"aur | demo has a change to review | It changed more than its version. Your answer counts for every machine. | host=2 aur=demo"}},
		{"AUR change that is being approved", func() homeInput {
			in := input(box(1, "pc", aur(aurJSON("demo", shaA, `"clean_bump":false`))))
			in.actions = []store.FleetJob{{HostID: 1, Kind: "tend_approve_aur", Status: "queued", TargetRef: "demo@" + shaA}}
			return in
		}(), nil},
		{"AUR change whose approval failed", func() homeInput {
			in := input(box(1, "pc", aur(aurJSON("demo", shaA, `"clean_bump":false`))))
			in.actions = []store.FleetJob{{HostID: 1, Kind: "tend_approve_aur", Status: "failed", TargetRef: "demo@" + shaA, ErrorText: "push rejected"}}
			return in
		}(), []string{"aur | demo has a change to review | It changed more than its version. Your answer counts for every machine. | host=1 aur=demo failed=push rejected"}},

		{"service with versions", input(box(1, "pc", services(`{"name":"syncthing","have_version":"1.2","want_version":"1.3"}`))), []string{
			"restart | syncthing on pc needs a restart | 1.2 is running, 1.3 is installed. Whatever it is doing stops. | host=1 service=syncthing"}},
		{"service with a reason, and one that failed", func() homeInput {
			in := input(box(1, "pc", services(`{"name":"syncthing","reason":"its library was replaced"},{"name":"sshd"}`)))
			in.actions = []store.FleetJob{{HostID: 1, Kind: "tend_restart_service", Status: "outcome_unknown", TargetRef: "sshd"}}
			return in
		}(), []string{
			"restart | syncthing on pc needs a restart | Its library was replaced. Whatever it is doing stops. | host=1 service=syncthing",
			"restart | sshd on pc needs a restart | Whatever it is doing stops. | host=1 service=sshd failed=contact was lost, so the result is unknown",
		}},
		{"service that is restarting", func() homeInput {
			in := input(box(1, "pc", services(`{"name":"syncthing"}`)))
			in.actions = []store.FleetJob{{HostID: 1, Kind: "tend_restart_service", Status: "running", TargetRef: "syncthing"}}
			return in
		}(), nil},
		{"service on a read-only machine", input(box(1, "pc", readOnly, services(`{"name":"syncthing"}`))), nil},

		{"updates for one machine", input(box(1, "pc", packages(91), behind)), []string{
			"update | 91 updates and 2 dotfiles changes on pc. | update=[1]"}},
		{"only packages, and the reason is a decision of its own", input(box(1, "pc", dirty, packages(4))), []string{
			"dotfiles | pc has unsaved dotfiles | Commit and push them, or throw them away. Until then, only its packages are updated. | host=1 files=2 command",
			"update | 4 updates on pc. | update=[1]"}},
		{"only packages, without packages", input(box(1, "pc", behind, snap(func(s *store.ManagedHostSnapshot) { s.DotTracked, s.DotCommit = false, "" }))), nil},
		{"updates for several machines", input(
			box(1, "pc", packages(2), aur(aurJSON("demo", shaA, clean))),
			box(2, "laptop", dirty, packages(1)),
			box(3, "nas", nightly, packages(5)),
			box(4, "tablet", packages(6), gone(time.Hour)),
			box(5, "guest", readOnly, packages(7)),
			box(6, "pve", proxmox, packages(8), behind),
			box(7, "busy", packages(9), job("tend_run", "queued")),
			box(8, "idle"),
		), []string{
			"dotfiles | laptop has unsaved dotfiles | Commit and push them, or throw them away. Until then, only its packages are updated. | host=2 files=2 command",
			"update | 9 updates on pc, laptop and nas. Checks and updates idle too. | update=[1 2 3 8] Not now: tablet (it's off), guest (remote apply is off)."}},
		{"nothing can be updated now", input(box(1, "tablet", packages(6), gone(time.Hour)), box(2, "guest", readOnly, packages(7))), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.in.now.IsZero() {
				tt.in.now, tt.in.next = homeNow, homeWindow
			}
			data := buildHome(tt.in)
			var got []string
			for _, a := range data.Asks {
				if a.Kind == "update" {
					all := data.Updates[0]
					got = append(got, strings.TrimSpace(fmt.Sprintf("update | %s | update=%v %s", all.Detail, all.HostIDs, data.LeftOut)))
				} else {
					got = append(got, show(a))
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("decisions:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
			// The number in the navigation is worked out without what only the page shows.
			in := tt.in
			in.runs, in.live, in.next = nil, nil, fleet.Window{}
			if asks := buildHome(in).Asks; !reflect.DeepEqual(asks, data.Asks) {
				t.Errorf("without runs, progress and the next update: %+v", asks)
			}
		})
	}
}

func TestHomeDecisionOrder(t *testing.T) {
	in := input(
		box(1, "pc", packages(1), services(`{"name":"syncthing"}`)),
		box(2, "laptop", aur(aurJSON("demo", shaA, `"clean_bump":false`), aurJSON("risky", shaB, `"flags":[{"group":"net","text":"runs curl"}]`))),
		box(3, "desk", review(1, "removes a file")),
		box(4, "couch", dirty),
		box(5, "attic", noSudo),
		box(6, "shed", lostTouch),
		box(7, "nas", nightly),
	)
	in.incidents = []store.AlertEvent{fleetIncidentOf(7, "contact", "Can't reach nas", "No contact."), {ID: 2, SourceKey: "probe:1", Title: "Router is down"}}
	data := buildHome(in)
	var got []string
	ids := map[string]bool{}
	for _, a := range data.Asks {
		got = append(got, a.Kind)
		if ids[a.ID] {
			t.Errorf("two decisions share the id %q", a.ID)
		}
		ids[a.ID] = true
	}
	want := []string{"incident", "incident", "lost", "blocked", "dotfiles", "arcus", "aur", "aur", "restart", "update"}
	if !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	if data.Asks[6].AUR.PkgBase != "risky" {
		t.Errorf("the change with warnings doesn't come first")
	}
	if data.Headline != "Nine things need you." {
		t.Errorf("headline = %q", data.Headline)
	}
}

func TestHomeLastChecked(t *testing.T) {
	ago := func(d time.Duration) func(*store.ManagedHostWithStatus) {
		return snap(func(s *store.ManagedHostSnapshot) { s.CheckedAt = homeNow.Add(-d) })
	}
	unchecked := func(h *store.ManagedHostWithStatus) { h.Snapshot = nil }
	asked := func(d time.Duration) integrations.System {
		return integrations.System{Product: integrations.ProductTrueNAS, Name: "vault", Asked: homeNow.Add(-d)}
	}
	for _, tt := range []struct {
		name, checked string
		checking      bool
		systems       []integrations.System
		in            homeInput
	}{
		{"nothing there", "", false, nil, input()},
		{"never checked", "", false, []integrations.System{{Name: "new"}}, input(box(1, "pc", unchecked))},
		{"the one that waits longest", "Last checked today at 07:10.", false, nil, input(box(1, "pc", ago(20*time.Minute)), box(2, "nas", packages(3), ago(50*time.Minute)))},
		{"a system waits longest", "Last checked today at 07:30.", false, []integrations.System{asked(30 * time.Minute)}, input(box(1, "pc", ago(20*time.Minute)))},
		{"one that is turned off in Backplane isn't checked", "Last checked today at 07:40.", false, nil, input(box(1, "pc", ago(20*time.Minute)), box(2, "old", disabled, ago(50*time.Hour)))},
		{"checking", "Last checked today at 07:40.", true, nil, input(box(1, "pc", ago(20*time.Minute), job("status", "running")))},
		{"updating isn't checking", "Last checked today at 07:40.", false, nil, input(box(1, "pc", ago(20*time.Minute), job("tend_run", "running")))},
	} {
		tt.in.systems = tt.systems
		if d := buildHome(tt.in); d.Checked != tt.checked || d.Checking != tt.checking {
			t.Errorf("%s: %q, checking %v", tt.name, d.Checked, d.Checking)
		}
	}
}

func TestHomeHeadline(t *testing.T) {
	acked := []store.AlertEvent{
		{ID: 1, SourceKey: "probe:1", Title: "Router is down", Acknowledged: true},
		{ID: 2, SourceKey: "probe:2", Title: "The printer is out of paper", Acknowledged: true},
	}
	tests := []struct {
		name, headline string
		notes          []string
		in             homeInput
	}{
		{"no machine yet", "Add your first machine.", []string{"Run one line on it. From then on, Backplane shows what it needs and updates it."}, input()},
		{"all fine", "Everything is up to date.", nil,
			input(box(1, "pc"), box(2, "nas", nightly, snap(func(s *store.ManagedHostSnapshot) { s.CheckedAt = homeNow.Add(-50 * time.Minute) })))},
		{"all fine next to a machine that is turned off in Backplane", "Everything is up to date.", nil,
			input(box(1, "pc"), box(2, "old", disabled), box(3, "idea", planned))},
		{"updates due tonight", "Nothing needs you.", nil, input(box(1, "nas", nightly, packages(3)))},
		{"only updates", "Updates are ready.", nil, input(box(1, "pc", packages(3)))},
		{"a decision and updates while something updates", "One thing needs you.", nil,
			input(box(1, "pc", packages(3), dirty), box(2, "nas", nightly, job("tend_run", "running")))},
		{"updating", "Updating pc.", nil, input(box(1, "pc", job("tend_run", "running")), box(2, "laptop"))},
		{"updating several", "Updating pc, laptop and nas.", nil,
			input(box(1, "pc", job("tend_run", "running")), box(2, "laptop", job("tend_run", "queued")), box(3, "nas", job("tend_run", "queued")))},
		{"a check is running", "Everything is up to date.", nil, input(box(1, "pc", job("status", "running")))},
		{"one is off", "Nothing needs you.", []string{"laptop is off and gets checked when it's back."}, input(box(1, "pc"), box(2, "laptop", gone(time.Hour)))},
		{"two are off", "Nothing needs you.", []string{"pc and laptop are off and get checked when they're back."}, input(box(1, "pc", gone(time.Hour)), box(2, "laptop", gone(time.Hour)))},
		{"one that should be on isn't", "Nothing needs you.", nil, input(box(1, "nas", nightly, gone(20*time.Minute)))},
		{"restart needed", "Nothing needs you.", []string{"pc finishes updating when it restarts."}, input(box(1, "pc", reboot))},
		{"restarts needed", "Nothing needs you.", []string{"pc and laptop finish updating when they restart."}, input(box(1, "pc", reboot), box(2, "laptop", reboot))},
		{"being handled", "Nothing needs you.", []string{"You're on it: Router is down; The printer is out of paper."}, func() homeInput {
			in := input(box(1, "pc"))
			in.incidents = acked
			return in
		}()},
		{"under way", "Everything is up to date.", []string{"Approving demo.", "Restarting syncthing on pc."}, func() homeInput {
			in := input(box(1, "pc"))
			in.actions = []store.FleetJob{
				{HostID: 1, HostName: "pc", Kind: "tend_approve_aur", Status: "queued", TargetRef: "demo@" + shaA},
				{HostID: 1, HostName: "pc", Kind: "tend_restart_service", Status: "running", TargetRef: "syncthing"},
				{HostID: 1, HostName: "pc", Kind: "tend_restart_service", Status: "succeeded", TargetRef: "sshd"},
			}
			return in
		}()},
		{"arcus without its sudo rule", "One thing needs you.", nil, input(box(1, "pc", badArcus))},
		{"not checked yet", "Nothing needs you.", nil, input(box(1, "pc", func(h *store.ManagedHostWithStatus) { h.Snapshot = nil }))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := buildHome(tt.in)
			if data.Headline != tt.headline || !slices.Equal(data.Notes, tt.notes) {
				t.Errorf("got %q %q, want %q %q", data.Headline, data.Notes, tt.headline, tt.notes)
			}
		})
	}
}

func TestHomeMachineLines(t *testing.T) {
	ran := func(actor, action string, ago, took time.Duration) store.HostRuns {
		end := homeNow.Add(-ago)
		j := &store.FleetJob{Actor: actor, Action: action, Status: "succeeded", CreatedAt: end.Add(-took), StartedAt: ptr(end.Add(-took)), FinishedAt: &end}
		return store.HostRuns{Last: j, LastSucceeded: j}
	}
	open := fleet.Window{Open: homeNow.Add(-time.Hour), Close: homeNow.Add(2 * time.Hour)}
	tests := []struct {
		name, icon, status string
		m                  store.ManagedHostWithStatus
		runs               store.HostRuns
		live               *fleet.LiveStageProgress
		step, steps        int
		next               fleet.Window
	}{
		{name: "fine", icon: "ok", status: "Up to date", m: box(1, "pc")},
		{name: "updated by hand", icon: "ok", status: "Updated yesterday at 20:00", m: box(1, "pc"), runs: ran("admin", "full", 12*time.Hour, time.Minute)},
		{name: "updated at night", icon: "ok", status: "Updated itself today at 04:00", m: box(1, "nas", nightly), runs: ran(store.ActorSchedule, "full", 4*time.Hour, time.Minute)},
		{name: "updated long ago", icon: "ok", status: "Up to date", m: box(1, "nas", nightly), runs: ran(store.ActorSchedule, "full", 30*time.Hour, time.Minute)},
		{name: "updates to click", icon: "wait", status: "91 updates and 2 dotfiles changes ready", m: box(1, "pc", packages(91), behind)},
		{name: "updates tonight", icon: "ok", status: "3 updates, due at 04:00", m: box(1, "nas", nightly, packages(3))},
		{name: "updates in the open window", icon: "ok", status: "3 updates, due now", m: box(1, "nas", nightly, packages(3)), next: open},
		{name: "updates that came after tonight's run", icon: "ok", status: "3 updates, due at 07:00", m: box(1, "nas", nightly, packages(3)), next: open,
			runs: ran(store.ActorSchedule, "full", 10*time.Minute, 5*time.Minute)},
		{name: "updates tonight and something to decide", icon: "wait", status: "3 updates, due at 04:00, 1 AUR change to review",
			m: box(1, "nas", nightly, packages(3), aur(aurJSON("demo", shaA, `"clean_bump":false`)))},
		{name: "only AUR to review", icon: "wait", status: "1 AUR change to review", m: box(1, "nas", nightly, aur(aurJSON("demo", shaA, `"clean_bump":false`)))},
		{name: "updates that aren't allowed", icon: "wait", status: "3 updates, remote apply is off", m: box(1, "pc", readOnly, packages(3))},
		{name: "read-only and fine", icon: "ok", status: "Up to date", m: box(1, "pc", readOnly)},
		{name: "read-only without tend", icon: "wait", status: "tend isn't installed", m: box(1, "pc", readOnly, noTend)},
		{name: "read-only with only arcus", icon: "wait", status: "tend isn't installed, 2 dotfiles changes to get, 3 setup changes to apply", m: box(1, "pc", readOnly, noTend, behind, review(3))},
		{name: "read-only with an old tend", icon: "wait", status: "tend is too old", m: box(1, "pc", readOnly, snap(func(s *store.ManagedHostSnapshot) { s.TendJSON = `{"schema_version":1,"tend_version":"0.1.4"}` }))},
		{name: "read-only with a broken config", icon: "wait", status: "tend's config has an error", m: box(1, "pc", readOnly, tend(`,"config_error":"x"`))},
		{name: "no sudo rule", icon: "wait", status: "3 updates, tend's sudo rule is missing", m: box(1, "pc", noSudo, packages(3))},
		{name: "no sudo rule for arcus", icon: "wait", status: "arcus's sudo rule is missing or outdated", m: box(1, "pc", badArcus)},
		{name: "unsaved dotfiles", icon: "wait", status: "4 updates ready, 2 unsaved changes in the dotfiles", m: box(1, "pc", dirty, packages(4), behind)},
		{name: "no known dotfiles commit", icon: "wait", status: "The dotfiles have no known commit", m: box(1, "pc", behind, tendWith(allFeatures, ""),
			snap(func(s *store.ManagedHostSnapshot) { s.DotTracked, s.DotCommit = false, "" }))},
		{name: "couldn't look", icon: "wait", status: "Couldn't look for updates", m: box(1, "pc", tend(`,"packages_error":"mirror down"`))},
		{name: "Proxmox VE, fine", icon: "ok", status: "Up to date", m: box(1, "pve", proxmox)},
		{name: "Proxmox VE with updates", icon: "wait", status: "2 dotfiles changes, Proxmox VE is updated by hand, 12 updates to install with pveupgrade", m: box(1, "pve", proxmox, packages(12), behind)},
		{name: "review, service and restart", icon: "wait", status: "2 setup changes to review, syncthing needs a restart, finishes updating when it restarts",
			m: box(1, "pc", services(`{"name":"syncthing"}`), review(2, "x"), reboot)},
		{name: "old tend and setup changes", icon: "wait", status: "1 setup change to review", m: box(1, "pc", oldTend, review(1))},
		{name: "turned off in Backplane", icon: "off", status: "Turned off in Backplane", m: box(1, "old", disabled, packages(4))},
		{name: "planned", icon: "off", status: "Part of a planned rack", m: box(1, "idea", planned)},
		{name: "not checked", icon: "off", status: "Not checked yet", m: box(1, "pc", func(h *store.ManagedHostWithStatus) { h.Snapshot = nil })},
		{name: "first check", icon: "busy", status: "Checking", m: box(1, "pc", job("status", "running"), func(h *store.ManagedHostWithStatus) { h.Snapshot = nil })},
		{name: "off", icon: "off", status: "Off since yesterday at 22:00", m: box(1, "pc", gone(10*time.Hour))},
		{name: "off without a time", icon: "off", status: "Off", m: box(1, "pc", gone(0), snap(func(s *store.ManagedHostSnapshot) { s.UnreachableSince = nil }))},
		{name: "should be on", icon: "bad", status: "No contact since today at 03:00", m: box(1, "nas", nightly, gone(5*time.Hour))},
		{name: "can't be checked", icon: "bad", status: "Can't be checked: ssh: no key fits", m: box(1, "pc", refuses(time.Hour, "ssh: no key fits"))},
		{name: "can't be checked, no reason", icon: "bad", status: "Can't be checked", m: box(1, "pc", refuses(time.Hour, ""))},
		{name: "busy", icon: "busy", status: "Something else is running on it", m: box(1, "pc", snap(func(s *store.ManagedHostSnapshot) { s.TendLockHeld = true }))},
		{name: "tend unknown", icon: "bad", status: "tend didn't answer the last check", m: box(1, "pc", snap(func(s *store.ManagedHostSnapshot) { s.TendUnknown = true }))},
		{name: "lost", icon: "bad", status: "Lost contact during the last change", m: box(1, "pc", lostTouch)},
		{name: "queued", icon: "busy", status: "Waiting to update", m: box(1, "pc", job("tend_run", "queued"))},
		{name: "updating", icon: "busy", status: "Updating", m: box(1, "pc", job("tend_run", "running"))},
		{name: "updating, with a stage", icon: "busy", status: "Updating: packages", m: box(1, "pc", job("tend_run", "running")),
			live: &fleet.LiveStageProgress{HostID: 1, Stage: "packages", Stages: []string{"dot-pull", "packages"}}, step: 2, steps: 6},
		{name: "updating Debian", icon: "busy", status: "Updating: packages", m: box(1, "nas", job("tend_run", "running"), tendWith(`"packages":true`, "")),
			live: &fleet.LiveStageProgress{HostID: 1, Stage: "packages", Stages: []string{"packages"}}, step: 1, steps: 3},
		{name: "approving", icon: "busy", status: "Approving demo", m: box(1, "pc", job("tend_approve_aur", "running"))},
		{name: "restarting", icon: "busy", status: "Restarting syncthing", m: box(1, "pc", job("tend_restart_service", "running"))},
		{name: "getting dotfiles", icon: "busy", status: "Getting the latest dotfiles", m: box(1, "pc", job("merge_plan", "running"))},
		{name: "applying", icon: "busy", status: "Applying setup changes", m: box(1, "pc", job("apply", "running"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := input(tt.m)
			in.runs = map[int64]store.HostRuns{1: tt.runs}
			if tt.live != nil {
				in.live = map[int64]fleet.LiveStageProgress{1: *tt.live}
			}
			if !tt.next.Open.IsZero() {
				in.next = tt.next
			}
			got := buildHome(in).Machines[0]
			if got.Icon != tt.icon || got.Status != tt.status {
				t.Errorf("got %s %q, want %s %q", got.Icon, got.Status, tt.icon, tt.status)
			}
			if got.Step != tt.step || got.Steps != tt.steps {
				t.Errorf("progress = %d of %d, want %d of %d", got.Step, got.Steps, tt.step, tt.steps)
			}
		})
	}
}

func TestHomeNightlyLine(t *testing.T) {
	zone := homeWindow.Open.Format(" MST.")
	open := fleet.Window{Open: homeNow.Add(-time.Hour), Close: homeNow.Add(2 * time.Hour)}
	for _, tt := range []struct {
		name, want string
		m          store.ManagedHostWithStatus
		next       fleet.Window
	}{
		{"before the window", "Next nightly update tomorrow at 04:00" + zone, box(1, "nas", nightly), homeWindow},
		{"in the window", "Tonight's updates run until 10:00" + zone, box(1, "nas", nightly), open},
		{"no machine takes part", "", box(1, "pc"), homeWindow},
		{"only one that is turned off", "", box(1, "old", nightly, disabled), homeWindow},
	} {
		in := input(tt.m)
		in.next = tt.next
		if got := buildHome(in).Nightly; got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestHomeByClick(t *testing.T) {
	laptop := host(func(h *store.ManagedHost) { h.Tags = "laptop" })
	unchecked := func(h *store.ManagedHostWithStatus) { h.Snapshot = nil }
	for _, tt := range []struct {
		name, want string
		machines   []store.ManagedHostWithStatus
	}{
		{"one server", "nas doesn't update itself at night. Open it to change that.", []store.ManagedHostWithStatus{box(1, "nas"), box(2, "web", nightly)}},
		{"three servers", "nas, web and db don't update themselves at night. Open one to change that.", []store.ManagedHostWithStatus{box(1, "nas"), box(2, "web"), box(3, "db", gone(time.Hour))}},
		{"all update themselves", "", []store.ManagedHostWithStatus{box(1, "nas", nightly)}},
		{"machines the switch isn't for", "", []store.ManagedHostWithStatus{box(1, "e14", laptop), box(2, "pve", proxmox), box(3, "look", readOnly), box(4, "bare", noTend),
			box(5, "old", disabled), box(6, "idea", planned), box(7, "new", unchecked)}},
		{"servers that can't update at all", "", []store.ManagedHostWithStatus{box(1, "a", lostTouch), box(2, "b", noSudo), box(3, "c", tend(`,"config_error":"x"`)),
			box(4, "d", snap(func(s *store.ManagedHostSnapshot) { s.TendJSON = `{"schema_version":1,"tend_version":"0.1.4"}` })),
			box(5, "e", refuses(2*time.Hour, bpssh.ErrHostKeyChanged.Error())), box(6, "f", refuses(2*time.Hour, "ssh: no key fits"))}},
	} {
		if got := buildHome(input(tt.machines...)).ByClick; got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestHomeMachineLog(t *testing.T) {
	at := func(ago time.Duration) *time.Time { return ptr(homeNow.Add(-ago)) }
	good := &store.FleetJob{Status: "succeeded", Action: "os_only", StartedAt: at(49 * time.Hour), FinishedAt: at(48*time.Hour + 30*time.Minute)}
	for _, tt := range []struct {
		name string
		m    store.ManagedHostWithStatus
		runs store.HostRuns
		want []string
	}{
		{"never updated", box(1, "pc"), store.HostRuns{}, []string{"Today at 07:40: Checked"}},
		{"off", box(1, "pc", gone(time.Hour)), store.HostRuns{Last: good, LastSucceeded: good}, []string{"Today at 07:40: Couldn't be reached", "Sun 07:30: Updated in 30 minutes, packages only"}},
		{"refuses", box(1, "pc", refuses(time.Hour, "x")), store.HostRuns{}, []string{"Today at 07:40: Couldn't be checked"}},
		{"failed since", box(1, "pc"), store.HostRuns{Last: &store.FleetJob{Status: "failed", ErrorText: "disk full", FinishedAt: at(9 * time.Hour)}, LastSucceeded: good},
			[]string{"Today at 07:40: Checked", "Yesterday at 23:00: Update failed: disk full", "Sun 07:30: Updated in 30 minutes, packages only"}},
		{"failed without a reason", box(1, "pc"), store.HostRuns{Last: &store.FleetJob{Status: "failed", FinishedAt: at(time.Hour)}}, []string{"Today at 07:40: Checked", "Today at 07:00: Update failed"}},
		{"lost", box(1, "pc"), store.HostRuns{Last: &store.FleetJob{Status: "outcome_unknown", FinishedAt: at(time.Hour)}}, []string{"Today at 07:40: Checked", "Today at 07:00: Lost contact during the update"}},
		{"running", box(1, "pc"), store.HostRuns{Last: &store.FleetJob{Status: "running", StartedAt: at(time.Minute)}}, []string{"Today at 07:40: Checked"}},
	} {
		in := input(tt.m)
		in.runs = map[int64]store.HostRuns{1: tt.runs}
		var got []string
		for _, l := range buildHome(in).Machines[0].Log {
			got = append(got, l.At+": "+l.Text)
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

// Whatever state a machine is in, the page may not call everything up to date while something is
// left to do, and a machine that needs someone has a decision or says why on its line.
func TestHomeNeverHidesWork(t *testing.T) {
	t.Parallel()
	parts := map[string]func(*store.ManagedHostWithStatus){
		"nightly": nightly, "read-only": readOnly, "no tend": noTend, "no sudo": noSudo, "proxmox": proxmox, "dirty": dirty, "arcus sudo": badArcus,
		"reboot": reboot, "behind": behind, "old tend": oldTend, "fetch failed": fetchFail, "packages": packages(3),
		"off": gone(3 * time.Hour), "refuses": refuses(3*time.Hour, "x"), "lost": lostTouch, "updating": job("tend_run", "running"),
		"checking": job("status", "running"), "safe steps": review(2), "review": review(2, "x"),
		"locked":       snap(func(s *store.ManagedHostSnapshot) { s.TendLockHeld = true }),
		"unchecked":    func(h *store.ManagedHostWithStatus) { h.Snapshot = nil },
		"untracked":    snap(func(s *store.ManagedHostSnapshot) { s.DotTracked, s.DotCommit = false, "" }),
		"aur":          aur(aurJSON("demo", shaA, `"clean_bump":false`)),
		"clean aur":    aur(aurJSON("demo", shaA, `"clean_bump":true`)),
		"service":      services(`{"name":"syncthing"}`),
		"config error": tend(`,"config_error":"x"`),
		"old schema":   snap(func(s *store.ManagedHostSnapshot) { s.TendJSON = `{"schema_version":1,"tend_version":"0.1.4"}` }),
	}
	names := []string{}
	for n := range parts {
		names = append(names, n)
	}
	slices.Sort(names)
	check := func(edits ...string) {
		m := box(1, "pc")
		for _, e := range edits {
			if m.Snapshot == nil {
				break // nothing is known, so nothing else can be
			}
			parts[e](&m)
		}
		v := fleet.EvaluateHost(m, nil, nil)
		data := buildHome(input(m))
		line := data.Machines[0]
		if data.Headline == "Everything is up to date." && (v.State != "clean" || v.NeedsHumanAction || v.HasAutomatedWork || len(data.Asks) > 0) {
			t.Errorf("%v: up to date, but it's %s", edits, v.State)
		}
		if (v.NeedsHumanAction || v.State == "offline") && len(data.Asks) == 0 && line.Icon == "ok" {
			t.Errorf("%v: what it needs isn't on the page (line %q)", edits, line.Status)
		}
		if line.Status == "" || strings.HasSuffix(line.Status, ":") || strings.Contains(line.Status, ", ,") || strings.HasPrefix(line.Status, ",") {
			t.Errorf("%v: line %q", edits, line.Status)
		}
		for _, a := range data.Asks {
			if a.Kind == "update" {
				if all := data.Updates[0]; !line.Waiting || len(all.HostIDs) != 1 || strings.Contains(all.Detail, "Nothing") {
					t.Errorf("%v: offers an update that can't run: %+v", edits, all)
				}
				continue
			}
			if a.Title == "" || strings.Contains(a.Title, "  ") || strings.Contains(a.Detail, "..") || strings.Contains(a.Detail, " .") {
				t.Errorf("%v: decision %q %q", edits, a.Title, a.Detail)
			}
		}
	}
	for i, a := range names {
		check(a)
		for j, b := range names {
			if i != j {
				check(a, b)
			}
			for _, c := range names[max(i, j)+1:] {
				check(a, b, c)
			}
		}
	}
}
