package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) loadProbeCards(ctx context.Context) ([]views.ProbeCardData, error) {
	probes, err := s.store.ListProbes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]views.ProbeCardData, 0, len(probes))
	for _, p := range probes {
		samples, _ := s.store.ListProbeResults(ctx, p.ID, 30)
		out = append(out, views.ProbeCardData{Probe: p, Samples: samples})
	}
	return out, nil
}

func (s *Server) handleProbesPage(w http.ResponseWriter, r *http.Request) {
	cards, err := s.loadProbeCards(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	devices, _ := s.store.ListAllDevices(r.Context())
	hooks, _ := s.store.ListAlertWebhooks(r.Context())
	alerts, _ := s.store.ListOpenIncidents(r.Context()) // the problems that go on, however old
	recent, _ := s.store.ListAlerts(r.Context(), 30)
	for _, a := range recent {
		if !slices.ContainsFunc(alerts, func(b store.AlertEvent) bool { return a.ID == b.ID }) {
			alerts = append(alerts, a)
		}
	}

	s.render(w, r, http.StatusOK, views.ProbesPage(
		s.pageMeta(r, "Monitors", "probes"),
		cards, devices, hooks, alerts,
	))
}

func (s *Server) handleProbesFragment(w http.ResponseWriter, r *http.Request) {
	cards, err := s.loadProbeCards(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.ProbesListFragment(cards))
}

func (s *Server) handleCreateProbe(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	intervalSec, _ := strconv.Atoi(r.FormValue("interval_sec"))
	expectedStatus, _ := strconv.Atoi(r.FormValue("expected_status"))
	failThreshold, _ := strconv.Atoi(r.FormValue("fail_threshold"))
	var devID *int64
	if raw := r.FormValue("device_id"); raw != "" {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id > 0 {
			devID = &id
		}
	}
	p, err := s.store.CreateProbe(r.Context(), store.Probe{
		Name:           r.FormValue("name"),
		GroupName:      r.FormValue("group_name"),
		Kind:           r.FormValue("kind"),
		Target:         r.FormValue("target"),
		IntervalSec:    intervalSec,
		TimeoutMS:      int(s.cfg.ProbeTimeout.Milliseconds()),
		ExpectedStatus: expectedStatus,
		InsecureTLS:    r.FormValue("insecure_tls") == "1",
		FailThreshold:  failThreshold,
		DeviceID:       devID,
		Enabled:        true,
	})
	if err != nil {
		redirectWithMsg(w, r, "/probes", "err", err.Error())
		return
	}
	target, _ := p.SafeTarget()
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_probe", "probe", p.Name, target, "ok")
	s.mon.TriggerCheck(p.ID)
	redirectWithMsg(w, r, "/probes", "ok", "Added "+p.Name)
}

func (s *Server) handleUpdateProbe(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	existing, err := s.store.GetProbe(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	intervalSec, _ := strconv.Atoi(r.FormValue("interval_sec"))
	expectedStatus, _ := strconv.Atoi(r.FormValue("expected_status"))
	failThreshold, _ := strconv.Atoi(r.FormValue("fail_threshold"))
	var devID *int64
	if raw := r.FormValue("device_id"); raw != "" {
		if did, err := strconv.ParseInt(raw, 10, 64); err == nil && did > 0 {
			devID = &did
		}
	}
	enabled := r.FormValue("enabled") == "1"
	p := store.Probe{
		ID:             id,
		Name:           r.FormValue("name"),
		GroupName:      r.FormValue("group_name"),
		Kind:           r.FormValue("kind"),
		Target:         r.FormValue("target"),
		IntervalSec:    intervalSec,
		TimeoutMS:      existing.TimeoutMS,
		ExpectedStatus: expectedStatus,
		InsecureTLS:    r.FormValue("insecure_tls") == "1",
		FailThreshold:  failThreshold,
		DeviceID:       devID,
		Enabled:        enabled,
	}
	if err := s.store.UpdateProbe(r.Context(), p); err != nil {
		redirectWithMsg(w, r, "/probes", "err", err.Error())
		return
	}
	target, _ := p.SafeTarget()
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "update_probe", "probe", p.Name, target, "ok")
	if enabled {
		s.mon.TriggerCheck(id)
	}
	redirectWithMsg(w, r, "/probes", "ok", "Saved "+r.FormValue("name"))
}

func (s *Server) handleRunAllProbes(w http.ResponseWriter, r *http.Request) {
	s.mon.Tick(r.Context(), true)
	redirectWithMsg(w, r, "/probes", "ok", "Checked every monitor that is on")
}

func (s *Server) handleToggleProbe(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	p, err := s.store.GetProbe(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.store.ToggleProbe(r.Context(), id, !p.Enabled); err != nil {
		redirectWithMsg(w, r, "/probes", "err", err.Error())
		return
	}
	if !p.Enabled {
		s.mon.TriggerCheck(id)
	}
	http.Redirect(w, r, "/probes", http.StatusSeeOther)
}

func (s *Server) handleDeleteProbe(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.store.DeleteProbe(r.Context(), id); err != nil {
		redirectWithMsg(w, r, "/probes", "err", err.Error())
		return
	}
	http.Redirect(w, r, "/probes", http.StatusSeeOther)
}

func (s *Server) handleCreateWebhook(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if err := s.store.CreateAlertWebhook(r.Context(), r.FormValue("name"), r.FormValue("kind"), r.FormValue("url"), s.homeURL(r)); err != nil {
		redirectWithMsg(w, r, "/probes", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_webhook", "alert", r.FormValue("name"), r.FormValue("kind"), "ok")
	redirectWithMsg(w, r, "/probes", "ok", "Alert webhook added")
}

// homeURL is the address Backplane was opened with, for the links in notifications. It's empty if that
// isn't a plain address.
func (s *Server) homeURL(r *http.Request) string {
	if !webHostRe.MatchString(r.Host) {
		return ""
	}
	if s.cfg.SecureCookies {
		return "https://" + r.Host
	}
	return "http://" + r.Host
}

func (s *Server) handleTestWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	hook, err := s.store.GetAlertWebhook(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if home := s.homeURL(r); home != "" && home != hook.HomeURL {
		if err := s.store.SetWebhookHome(r.Context(), id, home); err != nil {
			redirectWithMsg(w, r, "/probes", "err", err.Error())
			return
		}
		hook.HomeURL = home
	}
	if err := s.mon.TestWebhook(r.Context(), hook); err != nil {
		redirectWithMsg(w, r, "/probes", "err", fmt.Sprintf("Webhook %s test failed: %v", hook.Name, err))
		return
	}
	redirectWithMsg(w, r, "/probes", "ok", "Test alert delivered to "+hook.Name)
}

func (s *Server) handleDeleteWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.store.DeleteAlertWebhook(r.Context(), id); err != nil {
		redirectWithMsg(w, r, "/probes", "err", err.Error())
		return
	}
	http.Redirect(w, r, "/probes", http.StatusSeeOther)
}

func (s *Server) handleAckAlert(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.store.AcknowledgeAlert(r.Context(), id); err != nil {
		fleetActionReply(w, r, "/probes", "err", err.Error())
		return
	}
	s.broker.Publish("alerts", "acknowledged")
	fleetActionReply(w, r, "/probes", "ok", "")
}
