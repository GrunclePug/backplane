package views

import (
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
