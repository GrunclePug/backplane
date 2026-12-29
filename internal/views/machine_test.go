package views

import (
	"html"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/store"
)

func TestMachineState(t *testing.T) {
	t.Parallel()
	const check = `{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman"}`
	now := time.Now()
	build := func(edit func(*store.ManagedHost, *store.ManagedHostSnapshot)) FleetHostViewData {
		h := store.ManagedHost{Name: "pc", Enabled: true, AllowRemoteApply: true}
		s := store.ManagedHostSnapshot{
			CheckedAt: now, Reachable: true, Answered: true, ArcusVersion: "0.22.0", SudoProbed: true, SudoReady: true,
			TendVersion: "0.3.0", TendOSBackend: "pacman", TendSudoProbed: true, TendSudoReady: true, TendJSON: check,
			DotTracked: true, DotCommit: "1", DotFetchedAt: &now,
		}
		edit(&h, &s)
		v := fleet.EvaluateHost(store.ManagedHostWithStatus{Host: h, Snapshot: &s}, nil, nil)
		return FleetHostViewData{Host: h, Snapshot: &s, Verdict: v}
	}
	for _, c := range []struct {
		name, lamp, text string
		edit             func(*store.ManagedHost, *store.ManagedHostSnapshot)
	}{
		{"calm", "ok", "Everything is up to date.", func(*store.ManagedHost, *store.ManagedHostSnapshot) {}},
		{"one update", "wait", "1 update is ready.", func(_ *store.ManagedHost, s *store.ManagedHostSnapshot) { s.TendPackagesCount = 1 }},
		{"at night", "ok", "3 updates are ready for tonight.", func(h *store.ManagedHost, s *store.ManagedHostSnapshot) {
			s.TendPackagesCount, h.AutoUpdateSince = 3, &now
		}},
		{"only checked", "wait", "3 updates are waiting.", func(h *store.ManagedHost, s *store.ManagedHostSnapshot) {
			s.TendPackagesCount, h.AllowRemoteApply = 3, false
		}},
		{"dirty", "wait", "2 updates are ready, and one thing needs you.", func(_ *store.ManagedHost, s *store.ManagedHostSnapshot) {
			s.TendPackagesCount, s.DotDirty = 2, true
		}},
		{"sudo rule", "wait", "tend's sudo rule is missing.", func(_ *store.ManagedHost, s *store.ManagedHostSnapshot) { s.TendSudoReady = false }},
		{"config error", "bad", "tend's config has an error.", func(_ *store.ManagedHost, s *store.ManagedHostSnapshot) {
			s.TendJSON = `{"schema_version":2,"tend_version":"0.3.0","config_error":"bogus"}`
		}},
		{"refused", "bad", "Backplane can't check it.", func(_ *store.ManagedHost, s *store.ManagedHostSnapshot) { s.Reachable = false }},
		{"off", "off", "Off.", func(_ *store.ManagedHost, s *store.ManagedHostSnapshot) { s.Reachable, s.Answered = false, false }},
		{"off at night", "bad", "No contact.", func(h *store.ManagedHost, s *store.ManagedHostSnapshot) {
			s.Reachable, s.Answered, h.AutoUpdateSince = false, false, &now
		}},
		{"lost", "bad", "Contact was lost during the last change.", func(h *store.ManagedHost, _ *store.ManagedHostSnapshot) { h.NeedsReconcile = true }},
		{"turned off", "off", "Turned off in Backplane, so it isn't checked or updated.", func(h *store.ManagedHost, _ *store.ManagedHostSnapshot) { h.Enabled = false }},
	} {
		if lamp, text := build(c.edit).state(); lamp != c.lamp || text != c.text {
			t.Errorf("%s: %s %q, want %s %q", c.name, lamp, text, c.lamp, c.text)
		}
	}
}

func TestLeftoverConfigFiles(t *testing.T) {
	const (
		left     = "Left behind by updates and removed packages."
		pacdiff  = " Run sudo pacdiff -f on the machine."
		numbered = " pacdiff skips copies that end in a number, like .pacsave.1. Delete those by hand when you no longer need them."
		more     = " The search stopped early, so there may be more. Check the machine again afterwards."
	)
	for _, tt := range []struct {
		name, check, backend string
		title, text          string
	}{
		{"one", `"pacnew_files":["/etc/a.pacnew"]`, "pacman", "Go through 1 leftover config file", left + pacdiff},
		{"a saved copy", `"pacnew_files":["/etc/a.pacnew","/etc/b.pacsave"]`, "pacman", "Go through 2 leftover config files", left + pacdiff},
		{"a numbered one among them", `"pacnew_files":["/etc/a.pacnew","/etc/b.pacsave.12"]`, "pacman", "Go through 2 leftover config files", left + pacdiff + numbered},
		{"only numbered ones", `"pacnew_files":["/etc/b.pacsave.1"]`, "pacman", "Go through 1 leftover config file", left + numbered},
		{"a number elsewhere", `"pacnew_files":["/etc/b.pacsave.1.pacnew"]`, "pacman", "Go through 1 leftover config file", left + pacdiff},
		{"cut off", `"pacnew_files":["/etc/a.pacnew","/etc/b.pacnew"],"pacnew_partial":true`, "pacman", "Go through at least 2 leftover config files", left + pacdiff + more},
		{"Debian", `"pacnew_files":["/etc/a.dpkg-dist"]`, "apt", "Go through 1 leftover config file", "Left behind by updates."},
		{"cut off before the first", `"pacnew_partial":true`, "pacman", "The search for leftover config files stopped early", "It hadn't found any yet. Check the machine again."},
	} {
		chk, err := fleet.ParseTendCheck(`{"schema_version":2,"tend_version":"0.6.0","advisories":{` + tt.check + `}}`)
		if err != nil {
			t.Fatal(err)
		}
		if got := configTitle(chk.Advisories); got != tt.title {
			t.Errorf("%s: title %q, want %q", tt.name, got, tt.title)
		}
		if got := configText(chk.Advisories, tt.backend); got != tt.text {
			t.Errorf("%s: text %q, want %q", tt.name, got, tt.text)
		}
		var page strings.Builder
		data := FleetHostViewData{TendCheck: &chk, Snapshot: &store.ManagedHostSnapshot{TendVersion: "0.6.0", TendOSBackend: tt.backend}}
		if err := machineLater(data).Render(t.Context(), &page); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{tt.title, tt.text} {
			if !strings.Contains(html.UnescapeString(page.String()), want) {
				t.Errorf("%s: the page doesn't say %q:\n%s", tt.name, want, page.String())
			}
		}
	}
}

func TestHomeNightlyHint(t *testing.T) {
	const hint = "nas is updated by hand"
	for _, canChange := range []bool{true, false} {
		var page strings.Builder
		if err := HomeLive(HomeData{ByClick: hint, CanChange: canChange}).Render(t.Context(), &page); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(page.String(), hint); got != canChange {
			t.Errorf("CanChange %v: the hint is shown: %v", canChange, got)
		}
	}
}
