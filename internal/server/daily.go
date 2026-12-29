package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

const (
	dailyAfter    = 5 * time.Minute // the nightly window, so that the alerts about this night are out
	dailyPatience = time.Hour       // for changes that still run when the nightly window has closed
	dailyWarmup   = 5 * time.Minute // for Proxmox VE and TrueNAS to say what they have on offer
	dailyLines    = 15
)

// RunDaily tells every webhook once a day which new decisions wait on the home page. It looks once a
// minute whether the last night has been told, so a restart of Backplane neither skips nor repeats one.
func (s *Server) RunDaily(ctx context.Context) {
	started := time.Now()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if now.Sub(started) < dailyWarmup {
				continue
			}
			if err := s.tellDecisions(ctx, now); err != nil && ctx.Err() == nil {
				s.logger.Warn("daily message", "err", err)
			}
		}
	}
}

// tellDecisions queues the message about the last night, unless every webhook has had it.
func (s *Server) tellDecisions(ctx context.Context, now time.Time) error {
	night := s.fleet.LastClosed(now.Add(-dailyAfter)).Close
	hooks, err := s.store.ListAlertWebhooks(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(hooks, func(h store.AlertWebhook) bool { return h.Enabled && h.ToldAt.Before(night) }) {
		return nil
	}
	in, err := s.homeAsks(ctx)
	if err != nil {
		return err
	}
	if now.Sub(night) < dailyPatience && slices.ContainsFunc(in.hosts, func(h store.ManagedHostWithStatus) bool { return h.ActiveJob.Changing() }) {
		return nil
	}
	queued, err := s.store.TellDecisions(ctx, night, decisions(in), settledSources(in), decisionMessage)
	if err != nil {
		return err
	}
	if queued > 0 {
		s.logger.Info("daily message", "webhooks", queued)
	}
	return nil
}

func hostSource(id int64) string   { return fmt.Sprintf("host:%d", id) }
func systemSource(id int64) string { return fmt.Sprintf("integration:%d", id) }

// anyHost is the source of decisions that count for every machine.
const anyHost = "hosts"

// decisions lists what the home page asks for, apart from waiting updates, which are there most days, and
// problems, which sent an alert at once.
func decisions(in homeInput) []store.Decision {
	var out []store.Decision
	hosts := map[int64]homeMachine{}
	for _, m := range homeMachines(in) {
		hosts[m.Host.ID] = m
	}
	for _, a := range buildHome(in).Asks {
		d := store.Decision{Key: a.ID + " " + a.Title, Source: hostSource(a.HostID), Text: a.Title}
		switch a.Kind {
		case "incident", "update":
			continue
		case "arcus", "restart": // other changes, and another version, are another decision
			d.Key += " " + a.Detail
		case "aur":
			d.Source = anyHost
		case "system":
			d.Source = systemSource(a.System.IntegrationID)
		case "lost", "blocked", "dotfiles":
			// No alert names what keeps a machine from its restart.
			d.Known = !strings.HasPrefix(a.ID, "cantrestart-") && saidByAlert(in, hosts[a.HostID], a.Kind)
		}
		out = append(out, d)
	}
	return out
}

// saidByAlert reports whether an alert of this night already gave the reason that this decision is about.
// The text of an older one may have changed since it was sent.
func saidByAlert(in homeInput, m homeMachine, kind string) bool {
	why := m.v.UpdateBlocked
	switch {
	case kind == "lost":
		why = "Contact was lost"
	case kind == "dotfiles":
		why = m.v.DotProblem
	case why == m.v.DotProblem:
		why = ""
	}
	return slices.ContainsFunc(in.incidents, func(a store.AlertEvent) bool {
		id, update := fleetIncident(a.SourceKey)
		if id == 0 || id != m.Host.ID || store.IsRestartIncident(a.SourceKey) || in.now.Sub(a.CreatedAt) > 20*time.Hour {
			return false
		}
		return !update && kind == "blocked" && !m.reachable() || why != "" && strings.Contains(a.Message, why)
	})
}

// settledSources tells which sources are known well enough that a decision they don't ask for is gone. A
// source that doesn't take part any more is settled too.
func settledSources(in homeInput) func(source string) bool {
	open := map[string]bool{}
	for _, m := range homeMachines(in) {
		s := m.Snapshot
		if !m.Host.Enabled || m.Host.RackMode == "blueprint" ||
			m.reachable() && s.CompleteAt != nil && !s.Busy && !s.TendLockHeld && !s.TendUnknown && !m.Host.NeedsReconcile &&
				s.DotFetchError == "" && m.v.TendConfigError == "" && m.v.CheckError == "" {
			continue
		}
		open[hostSource(m.Host.ID)], open[anyHost] = true, true
	}
	for _, sys := range in.systems {
		if sys.Answered.IsZero() || sys.Unknown != "" || sys.Problem != "" {
			open[systemSource(sys.IntegrationID)] = true
		}
	}
	return func(source string) bool { return !open[source] }
}

func decisionMessage(texts []string) (title, text string) {
	title = "One new thing needs you"
	if len(texts) > 1 {
		title = views.Sentence(views.NumberWord(len(texts))) + " new things need you"
	}
	lines := make([]string, 0, dailyLines+1)
	for _, t := range texts[:min(len(texts), dailyLines)] {
		lines = append(lines, "• "+t)
	}
	if more := len(texts) - len(lines); more > 0 {
		lines = append(lines, fmt.Sprintf("and %d more", more))
	}
	return title, strings.Join(lines, "\n")
}
