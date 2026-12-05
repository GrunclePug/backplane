package server

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) handleFleetAURFragment(w http.ResponseWriter, r *http.Request) {
	data, err := s.buildFleetPageData(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.FleetPendingAURCard(data))
}

func (s *Server) handleFleetTendRunHost(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/fleet?host=%d", hostID), "err", "Invalid form submission")
		return
	}
	dest := fleetReturnDest(r, hostID)
	mode := strings.TrimSpace(r.FormValue("mode"))
	var skipPackages bool
	switch mode {
	case "full":
		skipPackages = false
	case "no_packages":
		skipPackages = true
	default:
		redirectWithMsg(w, r, dest, "err", "Invalid update mode")
		return
	}
	dotRev := strings.TrimSpace(r.FormValue("dot_rev"))
	if dotRev != "" {
		if err := store.ValidateHexSHA(dotRev, 40); err != nil {
			redirectWithMsg(w, r, dest, "err", "Invalid pinned dot commit SHA")
			return
		}
	}
	var previewJobID int64
	if rawPID := strings.TrimSpace(r.FormValue("preview_job_id")); rawPID != "" && !skipPackages {
		if id, pErr := parseID(rawPID); pErr == nil && id > 0 {
			previewJobID = id
		}
	}
	if !s.fleet.Configured() {
		redirectWithMsg(w, r, dest, "err", fleet.ErrFleetNotConfigured.Error())
		return
	}
	if !s.cfg.FleetMutationTransportAllowed() {
		http.Error(w, fleet.ErrInsecureTransport.Error(), http.StatusForbidden)
		return
	}
	host, hErr := s.store.GetManagedHost(r.Context(), hostID)
	if hErr != nil {
		redirectWithMsg(w, r, dest, "err", "Host not found")
		return
	}
	if !host.Enabled || !host.AllowRemoteApply || host.NeedsReconcile || host.RackMode == "blueprint" {
		redirectWithMsg(w, r, dest, "err", "Host is not eligible for remote system updates")
		return
	}
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}

	job, err := s.fleet.EnqueueTendRun(r.Context(), hostID, sess.Username, sess.TokenHash, "", dotRev, skipPackages, previewJobID)
	if err != nil {
		if fleetErrStatus(err) == http.StatusForbidden {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		redirectWithMsg(w, r, dest, "err", err.Error())
		return
	}
	label := "Full Update"
	if skipPackages {
		label = "Update (no packages)"
	}
	redirectWithMsg(w, r, dest, "ok", fmt.Sprintf("Queued %s job #%d", label, job.ID))
}

func (s *Server) handleFleetTendRestartService(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	serviceName := strings.TrimSpace(r.FormValue("service"))
	s.handleFleetRestartServiceName(w, r, serviceName)
}

func (s *Server) handleFleetRestartT3Host(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.handleFleetRestartServiceName(w, r, "t3code")
}

func (s *Server) handleFleetRestartServiceName(w http.ResponseWriter, r *http.Request, serviceName string) {
	sess := currentSession(r)
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dest := fleetReturnDest(r, hostID)
	if err := store.ValidateTendServiceName(serviceName); err != nil {
		redirectWithMsg(w, r, dest, "err", "Invalid service name")
		return
	}
	if !s.fleet.Configured() {
		redirectWithMsg(w, r, dest, "err", fleet.ErrFleetNotConfigured.Error())
		return
	}
	if !s.cfg.FleetMutationTransportAllowed() {
		http.Error(w, fleet.ErrInsecureTransport.Error(), http.StatusForbidden)
		return
	}
	host, hErr := s.store.GetManagedHost(r.Context(), hostID)
	if hErr != nil {
		redirectWithMsg(w, r, dest, "err", "Host not found")
		return
	}
	if !host.Enabled || !host.AllowRemoteApply || host.NeedsReconcile || host.RackMode == "blueprint" {
		redirectWithMsg(w, r, dest, "err", "Host is not eligible for remote service restart")
		return
	}
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}
	job, err := s.fleet.EnqueueRestartService(r.Context(), hostID, sess.Username, sess.TokenHash, serviceName)
	if err != nil {
		if fleetErrStatus(err) == http.StatusForbidden {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		redirectWithMsg(w, r, dest, "err", err.Error())
		return
	}
	redirectWithMsg(w, r, dest, "ok", fmt.Sprintf("Queued Restart %s job #%d", serviceName, job.ID))
}

func (s *Server) handleFleetAURDiff(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	hostID, err := parseID(r.URL.Query().Get("host_id"))
	if err != nil || hostID <= 0 {
		http.Error(w, "invalid host_id", http.StatusBadRequest)
		return
	}
	pkgbase := strings.TrimSpace(r.URL.Query().Get("pkgbase"))
	commit := strings.TrimSpace(r.URL.Query().Get("commit"))
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		http.Error(w, "invalid commit SHA", http.StatusBadRequest)
		return
	}
	host, err := s.store.GetManagedHost(r.Context(), hostID)
	if err != nil {
		http.Error(w, "host not found", http.StatusNotFound)
		return
	}

	diff, err := s.fleet.FetchAURDiff(r.Context(), hostID, pkgbase, commit)
	if err != nil {
		s.render(w, r, http.StatusOK, views.FleetAURDiffError(err.Error()))
		return
	}
	var cached *store.AURAICacheEntry
	if entry, cerr := s.store.GetAURAICache(r.Context(), pkgbase, commit); cerr == nil {
		ec := entry
		cached = &ec
	}
	s.render(w, r, http.StatusOK, views.FleetAURDiffDrawer(views.FleetAURDiffViewData{
		Host:              host,
		Diff:              diff,
		CachedAdvice:      cached,
		SSHUpgradeCommand: fleet.BuildAURUpgradeSSHCommand(host),
		TransportAllowed:  s.cfg.FleetMutationTransportAllowed(),
		FleetConfigured:   s.fleet.Configured(),
		Require2FAOnFleet: sess.Effective2FAOnFleet(),
		CanRemoteApprove:  host.Enabled && host.AllowRemoteApply && !host.NeedsReconcile && host.RackMode != "blueprint" && s.cfg.FleetMutationTransportAllowed() && s.fleet.Configured(),
	}))
}

func (s *Server) handleFleetAURAdvise(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	hostID, err := parseID(r.FormValue("host_id"))
	if err != nil || hostID <= 0 {
		http.Error(w, "invalid host_id", http.StatusBadRequest)
		return
	}
	pkgbase := strings.TrimSpace(r.FormValue("pkgbase"))
	commit := strings.TrimSpace(r.FormValue("commit"))
	force := r.FormValue("force") == "1"
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		http.Error(w, "invalid commit SHA", http.StatusBadRequest)
		return
	}
	entry, fromCache, err := s.fleet.FetchOrRunAURAdvise(r.Context(), hostID, pkgbase, commit, force)
	if err != nil {
		s.render(w, r, http.StatusOK, views.FleetAURAdviceError(err.Error()))
		return
	}
	s.render(w, r, http.StatusOK, views.FleetAURAdviceBox(entry, fromCache))
}

func (s *Server) handleFleetAURApprove(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/fleet", "err", "Invalid form submission")
		return
	}
	dest := "/fleet"
	if ret := safeRelativeNext(r.FormValue("return_to")); ret != "" {
		dest = ret
	}
	// Validate local inputs, transport security, and host opt-in BEFORE consuming
	// a one-time 2FA code or issuing an SSH diff verification round-trip.
	hostID, err := parseID(r.FormValue("host_id"))
	if err != nil || hostID <= 0 {
		redirectWithMsg(w, r, dest, "err", "Invalid host ID")
		return
	}
	pkgbase := strings.TrimSpace(r.FormValue("pkgbase"))
	commit := strings.TrimSpace(r.FormValue("commit"))
	confirmName := strings.TrimSpace(r.FormValue("confirm_pkgbase"))
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		redirectWithMsg(w, r, dest, "err", err.Error())
		return
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		redirectWithMsg(w, r, dest, "err", "Invalid AUR commit SHA")
		return
	}
	if confirmName != pkgbase {
		redirectWithMsg(w, r, dest, "err", fmt.Sprintf("Type the exact package name %q to confirm approval", pkgbase))
		return
	}
	if !s.fleet.Configured() {
		redirectWithMsg(w, r, dest, "err", fleet.ErrFleetNotConfigured.Error())
		return
	}
	if !s.cfg.FleetMutationTransportAllowed() {
		http.Error(w, fleet.ErrInsecureTransport.Error(), http.StatusForbidden)
		return
	}
	host, hErr := s.store.GetManagedHost(r.Context(), hostID)
	if hErr != nil {
		redirectWithMsg(w, r, dest, "err", "Host not found")
		return
	}
	if !host.Enabled || !host.AllowRemoteApply || host.NeedsReconcile || host.RackMode == "blueprint" {
		redirectWithMsg(w, r, dest, "err", "Host is not eligible for remote AUR approval")
		return
	}
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}
	// Server-side fail-closed guard: never approve a truncated diff (or one omitting
	// binary/oversized files) even if a client bypasses the disabled UI button.
	diff, dErr := s.fleet.FetchAURDiff(r.Context(), hostID, pkgbase, commit)
	if dErr != nil {
		redirectWithMsg(w, r, dest, "err", "Failed to verify AUR diff before approval: "+dErr.Error())
		return
	}
	if diff.Truncated {
		redirectWithMsg(w, r, dest, "err", "Refusing remote approval: AUR diff is truncated or omits binary/oversized files. Review locally over SSH.")
		return
	}
	network := r.FormValue("network") == "1"
	job, err := s.fleet.EnqueueAURApprove(r.Context(), hostID, sess.Username, sess.TokenHash, pkgbase, commit, network, true)
	if err != nil {
		if fleetErrStatus(err) == http.StatusForbidden {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		redirectWithMsg(w, r, dest, "err", err.Error())
		return
	}
	redirectWithMsg(w, r, dest, "ok", fmt.Sprintf("Queued Approve & Install #%d for %s (%s)", job.ID, pkgbase, commit[:7]))
}
