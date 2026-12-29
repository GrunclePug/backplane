// Package server implements the HTTP routing, authentication middleware,
// SSE streaming, and HTML/HTMX handlers for backplane.
package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a-h/templ"
	"github.com/grunclepug/backplane/assets"
	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/monitor"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

const (
	sessionCookieName      = "backplane_session"
	challenge2FACookieName = "backplane_2fa_challenge"
)

type ctxKey string

const ctxSessionKey ctxKey = "session"

// Server holds shared dependencies for HTTP handlers.
type Server struct {
	cfg             config.Config
	store           *store.Store
	ints            *integrations.Manager
	mon             *monitor.Runner
	fleet           *fleet.Coordinator
	broker          *events.Broker
	logger          *slog.Logger
	version         string
	loginLimiter    *loginRateLimiter
	passwordLimiter *loginRateLimiter
	totpLimiter     *loginRateLimiter
	joinCodes       joinCodes
	apiJobs         sync.Mutex // held while the API starts a job
	mux             *http.ServeMux
	handler         http.Handler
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
		cfg:             cfg,
		store:           st,
		ints:            ints,
		mon:             mon,
		fleet:           fleet.NewCoordinator(cfg, st, nil, broker, logger),
		broker:          broker,
		logger:          logger,
		version:         version,
		loginLimiter:    newLoginRateLimiter(10, 5*time.Minute),
		passwordLimiter: newLoginRateLimiter(5, 5*time.Minute),
		totpLimiter:     newLoginRateLimiter(5, 5*time.Minute),
		mux:             http.NewServeMux(),
	}
	s.routes()

	csrf := http.NewCrossOriginProtection()
	s.handler = s.requestLogger(s.securityHeaders(csrf.Handler(s.mux)))
	return s
}

// SetFleet attaches an active fleet coordinator (with SSH transport) to the server.
func (s *Server) SetFleet(coord *fleet.Coordinator) {
	if coord != nil {
		s.fleet = coord
	}
}

// Handler returns the root http.Handler.
func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) routes() {
	// Public healthcheck & static assets.
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServerFS(assets.FS)))

	// For machines that run the line from "Add a machine". Their code stands in for a session.
	s.mux.HandleFunc("GET /join", s.handleJoinScript)
	s.mux.HandleFunc("POST /join/check", s.handleJoin)
	s.mux.HandleFunc("POST /join", s.handleJoin)

	s.apiRoutes()

	// Auth endpoints.
	s.mux.HandleFunc("GET /setup", s.handleSetupForm)
	s.mux.HandleFunc("POST /setup", s.handleSetupSubmit)
	s.mux.HandleFunc("GET /login", s.handleLoginForm)
	s.mux.HandleFunc("POST /login", s.handleLoginSubmit)
	s.mux.HandleFunc("GET /login/2fa", s.handleLogin2FAForm)
	s.mux.HandleFunc("POST /login/2fa", s.handleLogin2FASubmit)

	// Authenticated routes allowed even while session is idle-locked.
	authAllowLocked := func(pattern string, fn http.HandlerFunc) {
		s.mux.Handle(pattern, s.requireAuthMode(fn, false))
	}
	// Standard authenticated routes (enforce unlocked session).
	auth := func(pattern string, fn http.HandlerFunc) {
		s.mux.Handle(pattern, s.requireAuthMode(fn, true))
	}

	authAllowLocked("POST /logout", s.handleLogout)
	authAllowLocked("GET /lock", s.handleLockPage)
	authAllowLocked("POST /account/lock", s.handleLockSession)
	authAllowLocked("POST /account/unlock", s.handleUnlockSession)

	// Credential-free Public Kiosk Dashboards (strictly read-only GET, never idle-locked).
	s.mux.HandleFunc("GET /d/{slug}", s.handlePublicDashboard)
	s.mux.HandleFunc("GET /d/{slug}/fragment", s.handlePublicDashboardFragment)
	s.mux.HandleFunc("GET /d/{slug}/events", s.handlePublicDashboardEvents)

	auth("GET /{$}", s.handleHome)
	auth("GET /home/fragment", s.handleHomeFragment)
	auth("GET /machines/{id}", s.handleMachine)
	auth("GET /machines/{id}/fragment", s.handleMachineFragment)
	auth("GET /fleet", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/", http.StatusSeeOther) // bookmarks from before the home page
	})
	auth("POST /home/refresh", s.handleHomeRefresh)
	auth("POST /systems/{id}/check", s.handleCheckSystem)
	auth("GET /settings", s.handleSettings)
	auth("GET /events", s.handleEvents)
	auth("POST /account/activity", s.handleSessionActivity)
	auth("GET /account", s.handleAccountPage)
	auth("POST /account/password", s.handleChangePassword)
	auth("POST /account/pin", s.handleSetPIN)
	auth("POST /account/pin/remove", s.handleRemovePIN)
	auth("POST /account/policies", s.handleUpdateAuthPolicies)
	auth("POST /account/2fa/start", s.handleTOTPStart)
	auth("POST /account/2fa/cancel", s.handleTOTPCancel)
	auth("POST /account/2fa/confirm", s.handleTOTPConfirm)
	auth("POST /account/2fa/toggle", s.handleTOTPToggle)
	auth("POST /account/2fa/remove", s.handleTOTPRemove)
	auth("POST /account/2fa/disable", s.handleTOTPRemove)
	auth("POST /account/2fa/recovery", s.handleRecoveryRegenerate)
	auth("POST /account/tokens", s.handleCreateAPIToken)
	auth("POST /account/tokens/revoke", s.handleRevokeAPIToken)
	auth("POST /account/sessions/revoke", s.handleRevokeSession)
	auth("POST /account/sessions/revoke-others", s.handleRevokeOtherSessions)

	// Machines (arcus + tend).
	auth("POST /fleet/update", s.handleFleetUpdate)
	auth("GET /fleet/aur/diff", s.handleFleetAURDiff)
	auth("POST /fleet/aur/advise", s.handleFleetAURAdvise)
	auth("POST /fleet/aur/approve", s.handleFleetAURApprove)
	auth("POST /fleet/hosts/{id}/nightly", s.handleFleetNightly)
	auth("POST /fleet/hosts/{id}/restarts", s.handleFleetRestarts)
	auth("POST /fleet/hosts/{id}/check", s.handleFleetCheckHost)
	auth("POST /fleet/hosts/{id}/preview", s.handleFleetPreviewHost)
	auth("POST /fleet/hosts/{id}/tend/restart", s.handleFleetTendRestartService)
	auth("POST /fleet/jobs/{id}/cancel", s.handleFleetCancelJob)
	auth("POST /fleet/join", s.handleJoinCode)
	auth("POST /fleet/hosts/{id}/join", s.handleJoinCode)
	auth("POST /fleet/hosts/{id}/update", s.handleFleetUpdateHost)
	auth("POST /fleet/hosts/{id}/delete", s.handleFleetDeleteHost)
	auth("POST /fleet/hosts/{id}/reconcile", s.handleFleetReconcileHost)
	auth("POST /fleet/hosts/{id}/merge-plan", s.handleFleetMergePlanHost)
	auth("POST /fleet/jobs/{id}/apply", s.handleFleetApplyJob)
	auth("POST /fleet/jobs/{id}/detach", s.handleFleetDetachJob)

	// Sites, Racks & Custom Templates.
	auth("POST /sites", s.handleCreateSite)
	auth("GET /racks", s.handleRacksIndex)
	auth("POST /racks", s.handleCreateRack)
	auth("GET /racks/{id}", s.handleRackDetail)
	auth("GET /racks/{id}/fragment", s.handleRackFragment)
	auth("GET /racks/{id}/picture.svg", s.handleRackPicture)
	auth("GET /racks/{id}/overview/inspector", s.handleRackOverviewInspector)
	auth("GET /racks/{id}/settings/inspector", s.handleRackSettingsInspector)
	auth("GET /racks/{id}/slot/{u}", s.handleSlotPicker)
	auth("POST /racks/{id}/update", s.handleUpdateRack)
	auth("POST /racks/{id}/mode", s.handleSetRackMode)
	auth("POST /racks/{id}/duplicate-blueprint", s.handleDuplicateRackAsBlueprint)
	auth("POST /racks/{id}/delete", s.handleDeleteRack)
	auth("POST /racks/{id}/devices/from-template", s.handleMountTemplate)
	auth("POST /racks/{id}/devices/{devId}/move", s.handleMoveDevice)
	auth("POST /racks/{id}/devices/{devId}/resize", s.handleResizeDevice)
	auth("POST /racks/{id}/devices/{devId}/children", s.handleMountChildDevice)
	auth("POST /racks/{id}/devices/{devId}/detach", s.handleDetachChildDevice)
	auth("POST /racks/{id}/devices/{devId}/update", s.handleUpdateDevice)
	auth("POST /racks/{id}/devices/{devId}/sync-hardware", s.handleSyncDeviceHardware)
	auth("POST /racks/{id}/devices/{devId}/drives", s.handleCreateDeviceDrive)
	auth("POST /racks/{id}/devices/{devId}/drives/{driveId}/delete", s.handleDeleteDeviceDrive)
	auth("POST /racks/{id}/devices/{devId}/delete", s.handleDeleteDevice)
	auth("GET /racks/{id}/devices/{devId}/inspector", s.handleDeviceInspector)
	auth("GET /racks/{id}/devices/{devId}/ports/{portId}/inspector", s.handlePortInspector)
	auth("POST /racks/{id}/devices/{devId}/power", s.handlePlugIn)
	auth("POST /racks/{id}/devices/{devId}/ports", s.handleAddDevicePorts)
	auth("POST /racks/{id}/devices/{devId}/ports/group", s.handleUpdateDevicePortsGroup)
	auth("POST /racks/{id}/devices/{devId}/ports/group/delete", s.handleDeleteDevicePortsGroup)
	auth("POST /racks/{id}/devices/{devId}/ports/face", s.handleSetDevicePortsFace)
	auth("POST /racks/{id}/devices/{devId}/ports/{portId}/face", s.handleSetPortFace)
	auth("POST /racks/{id}/devices/{devId}/ports/{portId}/update", s.handleUpdatePort)
	auth("POST /racks/{id}/devices/{devId}/ports/{portId}/delete", s.handleDeleteDevicePort)
	auth("POST /racks/{id}/cables", s.handleCreateCable)
	auth("POST /racks/{id}/cables/apply-suggested", s.handleApplySuggestedCables)
	auth("GET /racks/{id}/cables/{cableId}/inspector", s.handleCableInspector)
	auth("POST /racks/{id}/cables/{cableId}/update", s.handleUpdateCable)
	auth("POST /racks/{id}/cables/{cableId}/delete", s.handleDeleteCable)

	auth("GET /topology", s.handleTopology)
	auth("GET /topology/fragment", s.handleTopologyFragment)

	auth("GET /templates", s.handleTemplatesPage)
	auth("POST /templates", s.handleCreateTemplate)
	auth("POST /templates/{id}/update", s.handleUpdateTemplate)
	auth("POST /templates/{id}/delete", s.handleDeleteTemplate)

	// Audited live actions (capability-driven across providers).
	auth("POST /actions/devices/{devId}/restart", s.handleActionRestartDevice)
	auth("POST /actions/devices/{devId}/locate", s.handleActionLocateDevice)
	auth("POST /actions/devices/{devId}/wol", s.handleActionWOL)
	auth("POST /actions/devices/{devId}/ports/{portIdx}/power-cycle", s.handleActionPoECycle)
	auth("POST /actions/devices/{devId}/ports/{portIdx}/poe", s.handleActionTogglePoE)
	auth("POST /actions/devices/{devId}/ports/{portIdx}/admin", s.handleActionTogglePortAdmin)
	auth("POST /actions/devices/{devId}/outlets/{outletIdx}/power-cycle", s.handleActionOutletCycle)
	auth("POST /actions/devices/{devId}/outlets/{outletIdx}/toggle", s.handleActionOutletToggle)
	auth("POST /actions/devices/{devId}/vm", s.handleActionProxmoxVM)
	auth("POST /actions/machines/{id}/vm", s.handleActionMachineVM)
	auth("POST /actions/clients/{intId}/{clientId}/reconnect", s.handleActionClientReconnect)
	auth("POST /actions/clients/{intId}/{clientId}/block", s.handleActionClientBlock)

	// Clients explorer.
	auth("GET /clients", s.handleClientsPage)

	// Integrations.
	auth("GET /integrations", s.handleIntegrationsPage)
	auth("POST /integrations", s.handleCreateIntegration)
	auth("POST /integrations/sync-all", s.handleSyncAllIntegrations)
	auth("POST /integrations/{id}/update", s.handleUpdateIntegration)
	auth("POST /integrations/{id}/test", s.handleTestIntegration)
	auth("POST /integrations/{id}/sync", s.handleSyncOneIntegration)
	auth("POST /integrations/{id}/delete", s.handleDeleteIntegration)
	auth("POST /integrations/mount", s.handleMountLiveDevice)

	// IPAM.
	auth("GET /ipam", s.handleIPAMPage)
	auth("POST /ipam/networks", s.handleCreateNetwork)
	auth("POST /ipam/networks/{id}/delete", s.handleDeleteNetwork)
	auth("GET /ipam/networks/{id}/next-ip", s.handleNextFreeIP)
	auth("POST /ipam/networks/{id}/allocations", s.handleCreateAllocation)
	auth("POST /ipam/allocations/{id}/update", s.handleUpdateAllocation)
	auth("POST /ipam/allocations/{id}/clear-conflict", s.handleClearIPConflict)
	auth("POST /ipam/allocations/{id}/delete", s.handleDeleteAllocation)
	auth("POST /ipam/reconcile", s.handleReconcileIPAM)
	auth("POST /ipam/sync-networks", s.handleSyncIPAMNetworks)

	// Probes & Alerts.
	auth("GET /probes", s.handleProbesPage)
	auth("GET /probes/fragment", s.handleProbesFragment)
	auth("POST /probes", s.handleCreateProbe)
	auth("POST /probes/run-all", s.handleRunAllProbes)
	auth("POST /probes/{id}/update", s.handleUpdateProbe)
	auth("POST /probes/{id}/toggle", s.handleToggleProbe)
	auth("POST /probes/{id}/delete", s.handleDeleteProbe)
	auth("POST /alerts/webhooks", s.handleCreateWebhook)
	auth("POST /alerts/webhooks/{id}/test", s.handleTestWebhook)
	auth("POST /alerts/webhooks/{id}/delete", s.handleDeleteWebhook)
	auth("GET /home/badge", s.handleHomeBadge)
	auth("POST /alerts/{id}/ack", s.handleAckAlert)

	// Dashboards.
	auth("GET /dashboards", s.handleDashboardsIndex)
	auth("POST /dashboards", s.handleCreateDashboard)
	auth("GET /dashboards/{id}", s.handleDashboardEditor)
	auth("GET /dashboards/{id}/fragment", s.handleDashboardFragment)
	auth("POST /dashboards/{id}/update", s.handleUpdateDashboard)
	auth("POST /dashboards/{id}/delete", s.handleDeleteDashboard)
	auth("POST /dashboards/{id}/widgets", s.handleCreateWidget)
	auth("POST /dashboards/{id}/widgets/{wid}/update", s.handleUpdateWidget)
	auth("POST /dashboards/{id}/widgets/{wid}/move", s.handleMoveWidget)
	auth("POST /dashboards/{id}/widgets/{wid}/resize", s.handleResizeWidget)
	auth("POST /dashboards/{id}/widgets/{wid}/delete", s.handleDeleteWidget)

	// Audit Log.
	auth("GET /audit", s.handleAuditPage)

	// Backups & Config Export/Import.
	auth("GET /backups", s.handleBackupsPage)
	auth("GET /backups/config.json", s.handleExportConfigJSON)
	auth("POST /backups/config/import", s.handleImportConfigJSON)
	auth("POST /backups/sqlite", s.handleDownloadSQLiteBackup)
	auth("POST /backups/snapshots", s.handleCreateSnapshot)
	auth("POST /backups/snapshots/{name}/download", s.handleDownloadSnapshot)
	auth("POST /backups/snapshots/{name}/delete", s.handleDeleteSnapshot)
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

func (s *Server) requireAuthMode(next http.Handler, requireUnlocked bool) http.Handler {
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
		w.Header().Set("X-Backplane-Idle-Lock", strconv.Itoa(sess.IdleLockMinutes)) // for pages from before a change
		now := time.Now().UTC()
		if requireUnlocked && sess.IsLocked(now) {
			s.respondSessionLocked(w, r, sess)
			return
		}
		if requireUnlocked && !isPassiveBackgroundRequest(r) {
			s.store.TouchSessionActivity(r.Context(), sess.TokenHash, now)
		}
		ctx := context.WithValue(r.Context(), ctxSessionKey, sess)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func isPassiveBackgroundRequest(r *http.Request) bool {
	if r.Header.Get("X-Backplane-Passive") == "1" {
		return true
	}
	p := r.URL.Path
	return p == "/events" || p == "/home/badge" ||
		strings.HasSuffix(p, "/fragment")
}

func (s *Server) respondSessionLocked(w http.ResponseWriter, r *http.Request, sess store.Session) {
	w.Header().Set("Cache-Control", "no-store")
	locked := "true"
	if sess.LockedAt == nil {
		locked = "idle" // nobody has locked it, but its time has run out
	}
	w.Header().Set("X-Backplane-Locked", locked)
	wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	if r.Method != http.MethodGet || r.Header.Get("HX-Request") == "true" || wantsJSON || r.URL.Path == "/events" {
		if wantsJSON {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusLocked)
			_, _ = w.Write([]byte(`{"locked":true,"error":"Session is locked"}` + "\n"))
			return
		}
		http.Error(w, "session is locked", http.StatusLocked)
		return
	}
	dest := "/lock"
	if cur := safeRelativeNext(r.URL.RequestURI()); cur != "" && cur != "/lock" {
		dest = "/lock?next=" + url.QueryEscape(cur)
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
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
	return sessionFromContext(r.Context())
}

func sessionFromContext(ctx context.Context) store.Session {
	if v, ok := ctx.Value(ctxSessionKey).(store.Session); ok {
		return v
	}
	return store.Session{}
}

// waiting counts the decisions on the home page.
func (s *Server) waiting(r *http.Request) int {
	in, err := s.homeAsks(r.Context())
	if err != nil {
		s.logger.Warn("count what needs the user", "err", err)
		return 0
	}
	return waiting(buildHome(in))
}

func (s *Server) handleHomeBadge(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, views.HomeBadge(s.waiting(r)))
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, views.SettingsPage(s.pageMeta(r, "Settings", "settings")))
}

func (s *Server) pageMeta(r *http.Request, title, active string) views.PageMeta {
	return s.pageMetaWaiting(r, title, active, s.waiting(r))
}

func (s *Server) pageMetaWaiting(r *http.Request, title, active string, waiting int) views.PageMeta {
	sess := currentSession(r)
	inUse, err := s.store.PagesInUse(r.Context())
	if err != nil {
		s.logger.Warn("load navigation", "err", err)
	}
	return views.PageMeta{
		Title:               title,
		Active:              active,
		InUse:               inUse,
		Username:            sess.Username,
		Version:             s.version,
		SSEURL:              "/events",
		Flash:               r.URL.Query().Get("ok"),
		FlashErr:            r.URL.Query().Get("err"),
		Waiting:             waiting,
		TOTPConfigured:      sess.TOTPConfigured,
		TOTPEnabled:         sess.TOTPEnabled,
		TOTPOnLogin:         sess.TOTPOnLogin,
		TOTPOnUnlock:        sess.TOTPOnUnlock,
		TOTPOnFleet:         sess.TOTPOnFleet,
		TOTPOnSensitive:     sess.TOTPOnSensitive,
		HasPIN:              sess.HasPIN,
		PINLen:              sess.PINLen,
		PINLockedOut:        sess.PINLockedOut(),
		IdleLockMinutes:     sess.IdleLockMinutes,
		DefaultUnlockMethod: sess.DefaultUnlockMethod(),
		InsecureLocalFleet:  s.cfg.InsecureLocalFleet,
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
	tokenHash := currentSession(r).TokenHash
	authCheck := func() bool {
		sess, err := s.store.GetSessionByHash(r.Context(), tokenHash)
		return err == nil && !sess.IsLocked(time.Now().UTC())
	}
	s.streamSSE(w, r, nil, authCheck)
}

func (s *Server) streamSSE(w http.ResponseWriter, r *http.Request, topics []string, authCheck func() bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch, unsub, err := s.broker.Subscribe(topics...)
	if err != nil {
		if errors.Is(err, events.ErrTooManySubscribers) {
			http.Error(w, "too many active live streams", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "live stream unavailable", http.StatusServiceUnavailable)
		return
	}
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	if _, err := fmt.Fprint(w, ": connected\n\n"); err != nil {
		return
	}
	flusher.Flush()

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.broker.Done():
			return
		case <-keepalive.C:
			if authCheck != nil && !authCheck() {
				return
			}
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev, open := <-ch:
			if !open {
				return
			}
			if strings.HasPrefix(ev.Topic, "dashboard-auth:") || strings.HasPrefix(ev.Topic, "session-revoked:") {
				if authCheck != nil && !authCheck() {
					return
				}
				continue
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Topic, ev.Payload); err != nil {
				return
			}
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
	s.render(w, r, http.StatusOK, views.AuditPage(s.pageMeta(r, "Activity", "audit"), entries))
}

func parseID(raw string) (int64, error) {
	return strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
}

func redirectWithMsg(w http.ResponseWriter, r *http.Request, base, key, msg string) {
	pathPart, frag, hasFrag := strings.Cut(base, "#")
	sep := "?"
	if strings.Contains(pathPart, "?") {
		sep = "&"
	}
	target := pathPart + sep + key + "=" + url.QueryEscape(msg)
	if hasFrag {
		target += "#" + frag
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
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

func (s *Server) recordAuditBestEffort(ctx context.Context, actor, action, targetType, targetName, detail, status string) {
	if _, err := s.store.RecordAudit(ctx, actor, action, targetType, targetName, detail, status); err != nil {
		s.logger.Warn("record audit failed", "action", action, "target", targetName, "err", err)
	}
}
