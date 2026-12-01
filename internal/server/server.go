// Package server implements the HTTP routing, authentication middleware,
// SSE streaming, and HTML/HTMX handlers for backplane.
package server

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/grunclepug/backplane/assets"
	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/monitor"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

const sessionCookieName = "backplane_session"

type ctxKey string

const ctxSessionKey ctxKey = "session"

// Server holds shared dependencies for HTTP handlers.
type Server struct {
	cfg     config.Config
	store   *store.Store
	ints    *integrations.Manager
	mon     *monitor.Runner
	broker  *events.Broker
	logger  *slog.Logger
	version string
	mux     *http.ServeMux
	handler http.Handler
}

// New wires routes and middleware into a ready-to-serve Server.
func New(
	cfg config.Config,
	st *store.Store,
	ints *integrations.Manager,
	mon *monitor.Runner,
	broker *events.Broker,
	logger *slog.Logger,
	version string,
) *Server {
	s := &Server{
		cfg:     cfg,
		store:   st,
		ints:    ints,
		mon:     mon,
		broker:  broker,
		logger:  logger,
		version: version,
		mux:     http.NewServeMux(),
	}
	s.routes()

	csrf := http.NewCrossOriginProtection()
	s.handler = s.requestLogger(csrf.Handler(s.mux))
	return s
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) routes() {
	// Public healthcheck & static assets.
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServerFS(assets.FS)))

	// Auth endpoints.
	s.mux.HandleFunc("GET /setup", s.handleSetupForm)
	s.mux.HandleFunc("POST /setup", s.handleSetupSubmit)
	s.mux.HandleFunc("GET /login", s.handleLoginForm)
	s.mux.HandleFunc("POST /login", s.handleLoginSubmit)
	s.mux.Handle("POST /logout", s.requireAuth(http.HandlerFunc(s.handleLogout)))

	// Credential-free Public Kiosk Dashboards (strictly read-only GET).
	s.mux.HandleFunc("GET /d/{slug}", s.handlePublicDashboard)
	s.mux.HandleFunc("GET /d/{slug}/fragment", s.handlePublicDashboardFragment)
	s.mux.HandleFunc("GET /d/{slug}/events", s.handlePublicDashboardEvents)

	// Authenticated routes.
	auth := func(pattern string, fn http.HandlerFunc) {
		s.mux.Handle(pattern, s.requireAuth(fn))
	}

	auth("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/racks", http.StatusSeeOther)
	})
	auth("GET /events", s.handleEvents)

	// Sites & Racks.
	auth("POST /sites", s.handleCreateSite)
	auth("GET /racks", s.handleRacksIndex)
	auth("POST /racks", s.handleCreateRack)
	auth("GET /racks/{id}", s.handleRackDetail)
	auth("GET /racks/{id}/fragment", s.handleRackFragment)
	auth("GET /racks/{id}/slot/{u}", s.handleSlotPicker)
	auth("POST /racks/{id}/delete", s.handleDeleteRack)
	auth("POST /racks/{id}/devices/from-template", s.handleMountTemplate)
	auth("POST /racks/{id}/devices/{devId}/move", s.handleMoveDevice)
	auth("POST /racks/{id}/devices/{devId}/update", s.handleUpdateDevice)
	auth("POST /racks/{id}/devices/{devId}/delete", s.handleDeleteDevice)
	auth("GET /racks/{id}/devices/{devId}/inspector", s.handleDeviceInspector)
	auth("GET /racks/{id}/devices/{devId}/ports/{portId}/inspector", s.handlePortInspector)
	auth("POST /racks/{id}/cables", s.handleCreateCable)
	auth("POST /racks/{id}/cables/{cableId}/delete", s.handleDeleteCable)

	// Audited live actions.
	auth("POST /actions/devices/{devId}/restart", s.handleActionRestartDevice)
	auth("POST /actions/devices/{devId}/wol", s.handleActionWOL)
	auth("POST /actions/devices/{devId}/ports/{portIdx}/power-cycle", s.handleActionPoECycle)
	auth("POST /actions/devices/{devId}/vm", s.handleActionProxmoxVM)

	// Integrations.
	auth("GET /integrations", s.handleIntegrationsPage)
	auth("POST /integrations", s.handleCreateIntegration)
	auth("POST /integrations/sync-all", s.handleSyncAllIntegrations)
	auth("POST /integrations/{id}/sync", s.handleSyncOneIntegration)
	auth("POST /integrations/{id}/delete", s.handleDeleteIntegration)
	auth("POST /integrations/mount", s.handleMountLiveDevice)

	// IPAM.
	auth("GET /ipam", s.handleIPAMPage)
	auth("POST /ipam/networks", s.handleCreateNetwork)
	auth("POST /ipam/networks/{id}/delete", s.handleDeleteNetwork)
	auth("POST /ipam/networks/{id}/allocations", s.handleUpsertAllocation)
	auth("POST /ipam/allocations/{id}/delete", s.handleDeleteAllocation)
	auth("POST /ipam/reconcile", s.handleReconcileIPAM)

	// Probes & Alerts.
	auth("GET /probes", s.handleProbesPage)
	auth("GET /probes/fragment", s.handleProbesFragment)
	auth("POST /probes", s.handleCreateProbe)
	auth("POST /probes/run-all", s.handleRunAllProbes)
	auth("POST /probes/{id}/toggle", s.handleToggleProbe)
	auth("POST /probes/{id}/delete", s.handleDeleteProbe)
	auth("POST /alerts/webhooks", s.handleCreateWebhook)
	auth("POST /alerts/webhooks/{id}/delete", s.handleDeleteWebhook)
	auth("POST /alerts/{id}/ack", s.handleAckAlert)

	// Dashboards.
	auth("GET /dashboards", s.handleDashboardsIndex)
	auth("POST /dashboards", s.handleCreateDashboard)
	auth("GET /dashboards/{id}", s.handleDashboardEditor)
	auth("GET /dashboards/{id}/fragment", s.handleDashboardFragment)
	auth("POST /dashboards/{id}/update", s.handleUpdateDashboard)
	auth("POST /dashboards/{id}/delete", s.handleDeleteDashboard)
	auth("POST /dashboards/{id}/widgets", s.handleCreateWidget)
	auth("POST /dashboards/{id}/widgets/{wid}/move", s.handleMoveWidget)
	auth("POST /dashboards/{id}/widgets/{wid}/resize", s.handleResizeWidget)
	auth("POST /dashboards/{id}/widgets/{wid}/delete", s.handleDeleteWidget)

	// Audit Log.
	auth("GET /audit", s.handleAuditPage)
}

func (s *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if !strings.HasPrefix(r.URL.Path, "/assets/") {
			s.logger.Debug("http request",
				"method", r.Method,
				"path", r.URL.Path,
				"dur", time.Since(start).Round(time.Millisecond),
			)
		}
	})
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count, err := s.store.UserCount(r.Context())
		if err != nil {
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}
		if count == 0 {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil || cookie.Value == "" {
			s.redirectUnauthorized(w, r)
			return
		}
		sess, err := s.store.GetSession(r.Context(), cookie.Value)
		if err != nil {
			s.redirectUnauthorized(w, r)
			return
		}
		ctx := context.WithValue(r.Context(), ctxSessionKey, sess)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) redirectUnauthorized(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", "/login")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func currentSession(r *http.Request) store.Session {
	if v, ok := r.Context().Value(ctxSessionKey).(store.Session); ok {
		return v
	}
	return store.Session{}
}

func (s *Server) pageMeta(r *http.Request, title, active string) views.PageMeta {
	sess := currentSession(r)
	return views.PageMeta{
		Title:    title,
		Active:   active,
		Username: sess.Username,
		Version:  s.version,
		SSEURL:   "/events",
		Flash:    r.URL.Query().Get("ok"),
		FlashErr: r.URL.Query().Get("err"),
	}
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := c.Render(r.Context(), w); err != nil {
		s.logger.Error("render view", "path", r.URL.Path, "err", err)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		http.Error(w, "db unhealthy", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"status":"ok","version":%q}`+"\n", s.version)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	s.streamSSE(w, r)
}

func (s *Server) streamSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := s.broker.Subscribe()
	defer unsub()

	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case ev, open := <-ch:
			if !open {
				return
			}
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Topic, ev.Payload)
			flusher.Flush()
		}
	}
}

func (s *Server) handleAuditPage(w http.ResponseWriter, r *http.Request) {
	entries, err := s.store.ListAudit(r.Context(), 150)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.AuditPage(s.pageMeta(r, "Audit Log", "audit"), entries))
}

func parseID(raw string) (int64, error) {
	return strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
}

func redirectWithMsg(w http.ResponseWriter, r *http.Request, base, key, msg string) {
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	http.Redirect(w, r, base+sep+key+"="+url.QueryEscape(msg), http.StatusSeeOther)
}

func checkPublicDashboardAccess(d store.Dashboard, r *http.Request) bool {
	if !d.IsPublic {
		return false
	}
	if d.AccessToken == "" {
		return true
	}
	provided := r.URL.Query().Get("token")
	return subtle.ConstantTimeCompare([]byte(provided), []byte(d.AccessToken)) == 1
}
