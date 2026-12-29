package server

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/integrations"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// restarts is a machine that restarts itself at night and has waited for that for so long.
func restarts(due time.Duration) func(*store.ManagedHostWithStatus) {
	return func(h *store.ManagedHostWithStatus) {
		h.Host.AutoRestart = true
		tendWith(allFeatures+`,"reboot":true`, "")(h)
		reboot(h)
		h.Snapshot.RestartDueSince = ptr(homeNow.Add(-due))
	}
}

func asked(ago time.Duration, status, reason, answer string) *store.FleetJob {
	at := ptr(homeNow.Add(-ago))
	return &store.FleetJob{Kind: store.RestartKind, Status: status, ErrorText: reason, PlanJSON: answer, CreatedAt: *at, StartedAt: at, FinishedAt: ptr(at.Add(2 * time.Minute))}
}

// A restart that was refused before it began didn't go wrong.
func TestLogOfRestarts(t *testing.T) {
	began := asked(time.Hour, "failed", "It answers, but still needs a restart.", "")
	refused := asked(time.Hour, "failed", "failed to start job: nas needs no restart", "")
	refused.StartedAt = nil
	for _, tt := range []struct {
		last          *store.FleetJob
		machine, home string
	}{
		{asked(time.Hour, "succeeded", "", ""), "Restarted in 2 minutes", "nas restarted to finish an update"},
		{asked(time.Hour, "cancelled", "it was busy", ""), "Didn't restart: it was busy", ""},
		{began, "The restart went wrong: It answers, but still needs a restart.", "The restart of nas went wrong"},
		{refused, "Didn't restart: failed to start job: nas needs no restart", ""},
	} {
		m := homeMachine{ManagedHostWithStatus: box(1, "nas"), runs: store.HostRuns{LastRestart: tt.last}}
		has := func(lines []views.HomeLogLine, want string) bool {
			return slices.ContainsFunc(lines, func(l views.HomeLogLine) bool { return l.Text == want })
		}
		if got := machineLog(m, homeNow); !has(got, tt.machine) {
			t.Errorf("on the machine's page: %+v, want %q", got, tt.machine)
		}
		if got := lately(homeInput{now: homeNow}, []homeMachine{m}); tt.home != "" && !has(got, tt.home) || tt.home == "" && len(got) != 0 {
			t.Errorf("on the home page: %+v, want %q", got, tt.home)
		}
	}
}

func TestHomeRestarts(t *testing.T) {
	const day = 24 * time.Hour
	busy := asked(3*time.Hour, "cancelled", "it was busy: players: 3 people", `{"schema_version":2,"status":"busy"}`)
	blocked := asked(3*time.Hour, "cancelled", "tend can't restart it: line 3: unknown key", `{"schema_version":2,"status":"blocked","error":"line 3: unknown key"}`)
	for _, tt := range []struct {
		name         string
		m            store.ManagedHostWithStatus
		last         *store.FleetJob
		icon, status string
		asks         []string
	}{
		{"due", box(1, "nas", restarts(day)), nil, "ok", "Restarts tonight to finish an update", nil},
		{"due, but not by itself", box(1, "nas", reboot), nil, "wait", "Finishes updating when it restarts", nil},
		{"restarting", box(1, "nas", restarts(day), job(store.RestartKind, "running")), nil, "busy", "Restarting to finish an update", nil},
		{"busy for days", box(1, "nas", restarts(6*day)), busy, "ok", "Restarts tonight to finish an update", nil},
		{"busy for a week", box(1, "nas", restarts(8*day)), busy, "ok", "Restarts tonight to finish an update", []string{
			"overdue | nas still waits for the restart that finishes an update | It has been due since 2 March. It was busy: players: 3 people. | link=/machines/1 host=1"}},
		{"not asked for a week", box(1, "nas", restarts(8*day)), nil, "ok", "Restarts tonight to finish an update", []string{
			"overdue | nas still waits for the restart that finishes an update | It has been due since 2 March. | link=/machines/1 host=1"}},
		{"a laptop that got the switch", box(1, "e14", restarts(8*day), tagged("laptop")), nil, "wait", "Finishes updating when it restarts", nil},
		{"doesn't allow it", box(1, "nas", restarts(8*day), tendWith(allFeatures, "")), nil, "wait", "Finishes updating when it restarts", []string{
			"overdue | nas still waits for the restart that finishes an update | It has been due since 2 March. The machine itself doesn't allow it. | link=/machines/1 host=1"}},
		{"tend can't do it", box(1, "nas", restarts(day)), blocked, "ok", "Restarts tonight to finish an update", []string{
			"blocked | nas can't restart at night | tend can't restart it: line 3: unknown key. Correct /etc/tend/reboot.toml there, or connect the machine again if it's about a sudo rule or the key. It's asked again the next night. | host=1 reconnect"}},
		{"tend couldn't do it two nights ago", box(1, "nas", restarts(3*day)),
			asked(48*time.Hour, "cancelled", "tend can't restart it: line 3: unknown key", `{"schema_version":2,"status":"blocked"}`), "ok", "Restarts tonight to finish an update", nil},
		{"tend couldn't do an older one", box(1, "nas", restarts(time.Hour)), blocked, "ok", "Restarts tonight to finish an update", nil},
	} {
		in := input(tt.m)
		in.runs = map[int64]store.HostRuns{1: {LastRestart: tt.last}}
		data := buildHome(in)
		if got := data.Machines[0]; got.Icon != tt.icon || got.Status != tt.status {
			t.Errorf("%s: %s %q, want %s %q", tt.name, got.Icon, got.Status, tt.icon, tt.status)
		}
		var asks []string
		for _, a := range data.Asks {
			asks = append(asks, show(a))
		}
		if !slices.Equal(asks, tt.asks) {
			t.Errorf("%s: asks\n%s\nwant\n%s", tt.name, strings.Join(asks, "\n"), strings.Join(tt.asks, "\n"))
		}
	}

	broken := box(2, "web", host(func(h *store.ManagedHost) { h.AutoRestart, h.RestartProblem = true, "It isn't back." }))
	if !slices.ContainsFunc(buildHome(input(box(1, "nas", restarts(8*day)), broken)).Asks, func(a views.HomeAsk) bool {
		return a.HostID == 1 && a.Detail == "It has been due since 2 March. No machine restarts at night until a check finds web in order."
	}) {
		t.Error("the look at nas doesn't name web, whose restart went wrong")
	}
}

func TestDecisions(t *testing.T) {
	vault := integrations.System{IntegrationID: 7, Product: integrations.ProductTrueNAS, Name: "vault", Installed: "25.10.7", Version: "25.10.9", Answered: homeNow, Asked: homeNow}
	in := input(
		box(1, "pc", dirty, packages(3)),
		box(2, "nas", nightly, noSudo),
		box(3, "web", nightly, noSudo),
		box(4, "arch", aur(aurJSON("demo", shaA, `"clean_bump":false`))),
		box(5, "slow", restarts(15*24*time.Hour)),
		box(6, "old", nightly, noSudo),
		box(7, "both", nightly, noSudo, dirty),
	)
	in.systems = []integrations.System{vault}
	alert := func(id int64, kind, message string, ago time.Duration) {
		a := fleetIncidentOf(id, kind, "wasn't updated", message)
		a.CreatedAt = homeNow.Add(-ago)
		in.incidents = append(in.incidents, a)
	}
	alert(2, "update", "No nightly update ran on Tue 10 Mar. Right now tend's sudo rule is missing.", time.Hour)
	alert(7, "update", "No nightly update ran on Tue 10 Mar. Right now tend's sudo rule is missing.", time.Hour)
	alert(3, "restart", "It isn't back after 10 minutes.", time.Hour)
	alert(6, "update", "No nightly update ran on Tue 10 Mar. Right now tend's sudo rule is missing.", 50*time.Hour)
	var got []string
	for _, d := range decisions(in) {
		got = append(got, map[bool]string{true: "known ", false: ""}[d.Known]+d.Source+": "+d.Text)
	}
	want := []string{
		"known host:2: nas can't be updated: tend's sudo rule is missing",
		"host:3: web can't be updated: tend's sudo rule is missing",
		"host:6: old can't be updated: tend's sudo rule is missing",
		"known host:7: both can't be updated: tend's sudo rule is missing",
		"host:1: pc has unsaved dotfiles",
		"host:7: both has unsaved dotfiles", // which the alert doesn't mention
		"hosts: demo has a change to review",
		"host:5: slow still waits for the restart that finishes an update",
		"integration:7: TrueNAS 25.10.9 is out for vault",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestSaidByAlert(t *testing.T) {
	sudo := "Right now tend's sudo rule is missing."
	blocked := asked(3*time.Hour, "cancelled", "tend can't restart it", `{"schema_version":2,"status":"blocked"}`)
	for _, tt := range []struct {
		name          string
		m             store.ManagedHostWithStatus
		kind, message string
		want          string // the IDs of the asks that the alert covers
	}{
		{"its own reason", box(1, "nas", nightly, noSudo), "update", sudo, "blocked-1"},
		{"another update went wrong before contact was lost", box(1, "nas", nightly, lostTouch), "update", "The last update failed: disk full.", ""},
		{"contact lost during the update", box(1, "nas", nightly, lostTouch), "update", "Contact was lost during the last update, and its result is still unknown.", "lost-1"},
		{"gone since", box(1, "nas", nightly, lostTouch, gone(2*time.Hour)), "contact", "No contact since then.", ""},
		{"another host key", box(1, "nas", nightly, refuses(2*time.Hour, bpssh.ErrHostKeyChanged.Error())), "contact", "No contact since then.", "key-1"},
		{"no restart for the same reason", box(1, "nas", nightly, noSudo, restarts(24*time.Hour), noSudo), "update", sudo, "blocked-1"},
	} {
		in := input(tt.m)
		in.runs = map[int64]store.HostRuns{1: {LastRestart: blocked}}
		in.incidents = []store.AlertEvent{fleetIncidentOf(1, tt.kind, "wasn't updated", tt.message)}
		in.incidents[0].CreatedAt = homeNow.Add(-time.Hour)
		var got []string
		for _, d := range decisions(in) {
			if d.Known {
				id, _, _ := strings.Cut(d.Key, " ")
				got = append(got, id)
			}
		}
		if s := strings.Join(got, " "); s != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, s, tt.want)
		}
	}
}

// A decision is told again when it is, and not when only the time or the place on the page is another.
func TestDecisionKeys(t *testing.T) {
	key := func(edit func(*homeInput), m store.ManagedHostWithStatus) string {
		t.Helper()
		in := input(m)
		if edit != nil {
			edit(&in)
		}
		list := decisions(in)
		if len(list) != 1 {
			t.Fatalf("%d decisions, want one", len(list))
		}
		return list[0].Key
	}
	later := func(d time.Duration) func(*homeInput) { return func(in *homeInput) { in.now = in.now.Add(d) } }
	const day = 24 * time.Hour
	if a, b := key(nil, box(1, "nas", restarts(8*day))), key(later(5*day), box(1, "nas", restarts(8*day))); a != b {
		t.Errorf("within a week: %q and %q", a, b)
	}
	if a, b := key(nil, box(1, "nas", restarts(8*day))), key(later(7*day), box(1, "nas", restarts(8*day))); a == b {
		t.Errorf("a week later it's still %q", a)
	}
	change := func(commit string) store.ManagedHostWithStatus {
		return box(1, "pc", aur(aurJSON("demo", commit, `"clean_bump":false`)))
	}
	if a, b := key(nil, change(shaA)), key(nil, change(strings.Repeat("b", 40))); a == b {
		t.Errorf("another commit has the same key %q", a)
	}
	if a, b := key(nil, box(1, "pc", review(2, "one"))), key(nil, box(1, "pc", review(2, "two"))); a == b {
		t.Errorf("other setup changes have the same key %q", a)
	}
}

func TestSettledSources(t *testing.T) {
	system := func(edit func(*integrations.System)) integrations.System {
		s := integrations.System{IntegrationID: 7, Name: "vault", Answered: homeNow, Asked: homeNow}
		if edit != nil {
			edit(&s)
		}
		return s
	}
	complete := snap(func(s *store.ManagedHostSnapshot) { s.CompleteAt = ptr(homeNow.Add(-time.Minute)) })
	for _, tt := range []struct {
		name   string
		host   store.ManagedHostWithStatus
		system integrations.System
		want   string
	}{
		{"all known", box(1, "pc", complete), system(nil), "host:1 hosts integration:7 host:99 integration:99"},
		{"off", box(1, "pc", complete, gone(time.Hour)), system(nil), "integration:7 host:99 integration:99"},
		{"turned off in Backplane", box(1, "pc", disabled, gone(time.Hour)), system(nil), "host:1 hosts integration:7 host:99 integration:99"},
		{"no answer from the AUR", box(1, "pc", complete, tend(`,"aur_error":"timeout"`)), system(nil), "integration:7 host:99 integration:99"},
		{"dotfiles not fetched", box(1, "pc", complete, fetchFail), system(nil), "integration:7 host:99 integration:99"},
		{"a system that wasn't asked yet", box(1, "pc", complete), system(func(s *integrations.System) { s.Answered = time.Time{} }), "host:1 hosts host:99 integration:99"},
		{"a system with a problem", box(1, "pc", complete), system(func(s *integrations.System) { s.Problem = "timeout" }), "host:1 hosts host:99 integration:99"},
	} {
		in := input(tt.host)
		in.systems = []integrations.System{tt.system}
		settled := settledSources(in)
		var got []string
		for _, source := range []string{"host:1", "hosts", "integration:7", "host:99", "integration:99"} {
			if settled(source) {
				got = append(got, source)
			}
		}
		if s := strings.Join(got, " "); s != tt.want {
			t.Errorf("%s: settled %s, want %s", tt.name, s, tt.want)
		}
	}
}

func TestDecisionMessage(t *testing.T) {
	if title, text := decisionMessage([]string{"a"}); title != "One new thing needs you" || text != "• a" {
		t.Errorf("one: %q %q", title, text)
	}
	title, text := decisionMessage(slices.Repeat([]string{"a"}, 19))
	if title != "19 new things need you" || strings.Count(text, "• a") != 15 || !strings.HasSuffix(text, "\nand 4 more") {
		t.Errorf("many: %q %q", title, text)
	}
}

// The message comes once after the window has closed, when nothing changes any more.
func TestTellDecisions(t *testing.T) {
	t.Parallel()
	e := newHomeEnv(t, true, nil)
	ctx := t.Context()
	pc := e.add(box(1, "pc", dirty))
	if err := e.st.CreateAlertWebhook(ctx, "chat", "generic", "http://127.0.0.1:1/", "https://backplane.example"); err != nil {
		t.Fatal(err)
	}
	queued := func() []store.AlertDelivery {
		t.Helper()
		due, err := e.st.DueAlertDeliveries(ctx, time.Now().Add(1000*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return due
	}
	tell := func(now time.Time) {
		t.Helper()
		if err := e.srv.tellDecisions(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	closed := e.srv.fleet.LastClosed(time.Now().Add(24 * time.Hour)).Close
	tell(closed.Add(-time.Minute))
	if n := len(queued()); n != 0 {
		t.Fatalf("%d messages before the night is over", n)
	}
	running, err := e.st.CreateFleetJob(ctx, store.FleetJob{HostID: pc.ID, Kind: "tend_restart_service", TargetRef: "x", Actor: "admin", Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	tell(closed.Add(time.Minute))
	tell(closed.Add(6 * time.Minute))
	if n := len(queued()); n != 0 {
		t.Fatalf("%d messages while something changes", n)
	}
	if err := e.st.CompleteFleetJob(context.WithoutCancel(ctx), running.ID, store.FleetJobCompletion{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	tell(closed.Add(4 * time.Minute))
	if n := len(queued()); n != 0 {
		t.Fatalf("%d messages before the alerts about this night can be out", n)
	}
	tell(closed.Add(7 * time.Minute))
	tell(closed.Add(8 * time.Minute))
	got := queued()
	if len(got) != 1 || got[0].Title != "One new thing needs you" || got[0].Message != "• pc has unsaved dotfiles" || got[0].Webhook.HomeURL != "https://backplane.example" {
		t.Fatalf("queued %+v", got)
	}
	if err := e.st.FinishAlertDelivery(ctx, got[0], ""); err != nil {
		t.Fatal(err)
	}
	tell(closed.Add(24*time.Hour + 7*time.Minute))
	if n := len(queued()); n != 0 {
		t.Fatalf("%d messages about the same thing", n)
	}
}
