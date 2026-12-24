package server

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) handleFleetTendRestartService(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	serviceName := strings.TrimSpace(r.FormValue("service"))
	dest := fleetReturnDest(r, hostID)
	if err := store.ValidateTendServiceName(serviceName); err != nil {
		fleetActionReply(w, r, dest, "err", "Invalid service name")
		return
	}
	if !s.fleet.Configured() {
		fleetActionReply(w, r, dest, "err", fleet.ErrFleetNotConfigured.Error())
		return
	}
	if !s.cfg.FleetMutationTransportAllowed() {
		http.Error(w, fleet.ErrInsecureTransport.Error(), http.StatusForbidden)
		return
	}
	host, hErr := s.store.GetManagedHost(r.Context(), hostID)
	if hErr != nil {
		fleetActionReply(w, r, dest, "err", "Host not found")
		return
	}
	if !host.Enabled || !host.AllowRemoteApply || host.NeedsReconcile || host.RackMode == "blueprint" {
		fleetActionReply(w, r, dest, "err", "Can't restart it now: "+host.Name+" is turned off, may not be changed remotely, or lost contact during its last change")
		return
	}
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}
	if _, err := s.fleet.EnqueueRestartService(r.Context(), hostID, sess.Username, sess.TokenHash, serviceName); err != nil {
		if fleetErrStatus(err) == http.StatusForbidden {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	fleetActionReply(w, r, dest, "ok", fmt.Sprintf("Restarting %s on %s", serviceName, host.Name))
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
		s.render(w, r, http.StatusOK, views.FleetAURDiffError(err.Error(), hostID, pkgbase, commit))
		return
	}
	var cached *store.AURAICacheEntry
	if entry, cerr := s.store.GetAURAICache(r.Context(), pkgbase, commit); cerr == nil {
		ec := entry
		cached = &ec
	}
	// aurlock diff evaluates commit-vs-approved on one host without per-host
	// installed-version context (and another host in the fleet may be the one
	// reporting !CleanBump with a reason). Merge the fleet-wide deduplicated
	// status/reason so the review always matches the home page.
	if hosts, hErr := s.store.ListManagedHostsWithStatus(r.Context()); hErr == nil {
		approvedAUR, _ := s.store.ListApprovedAURCommits(r.Context())
		for _, item := range fleet.DeduplicatePendingAUR(hosts, approvedAUR) {
			if item.PkgBase == pkgbase && item.Commit == commit {
				if len(item.Flags) > 0 {
					seen := make(map[string]bool, len(diff.Flags))
					for _, fl := range diff.Flags {
						seen[fl.Group+"\x00"+fl.Text+"\x00"+fl.At] = true
					}
					for _, fl := range item.Flags {
						key := fl.Group + "\x00" + fl.Text + "\x00" + fl.At
						if !seen[key] {
							diff.Flags = append(diff.Flags, fl)
							seen[key] = true
						}
					}
				}
				if !item.CleanBump {
					diff.CleanBump = false
					if diff.CleanBumpReason == "" && item.CleanBumpReason != "" {
						diff.CleanBumpReason = item.CleanBumpReason
					}
				}
				if len(diff.Flags) > 0 {
					diff.CleanBumpReason = ""
				}
				break
			}
		}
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
		fleetActionReply(w, r, "/", "err", "Invalid form submission")
		return
	}
	dest := "/"
	if ret := safeRelativeNext(r.FormValue("return_to")); ret != "" {
		dest = ret
	}
	// Validate local inputs, transport security, host opt-in, AND full diff
	// non-truncation BEFORE consuming a one-time 2FA code.
	hostID, err := parseID(r.FormValue("host_id"))
	if err != nil || hostID <= 0 {
		fleetActionReply(w, r, dest, "err", "Invalid host ID")
		return
	}
	pkgbase := strings.TrimSpace(r.FormValue("pkgbase"))
	commit := strings.TrimSpace(r.FormValue("commit"))
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		fleetActionReply(w, r, dest, "err", "Invalid AUR commit SHA")
		return
	}
	if !s.fleet.Configured() {
		fleetActionReply(w, r, dest, "err", fleet.ErrFleetNotConfigured.Error())
		return
	}
	if !s.cfg.FleetMutationTransportAllowed() {
		http.Error(w, fleet.ErrInsecureTransport.Error(), http.StatusForbidden)
		return
	}
	host, hErr := s.store.GetManagedHost(r.Context(), hostID)
	if hErr != nil {
		fleetActionReply(w, r, dest, "err", "Host not found")
		return
	}
	if !host.Enabled || !host.AllowRemoteApply || host.NeedsReconcile || host.RackMode == "blueprint" {
		fleetActionReply(w, r, dest, "err", "Can't approve it now: "+host.Name+" is turned off, may not be changed remotely, or lost contact during its last change")
		return
	}
	// Server-side fail-closed guard BEFORE TOTP consumption so a transient SSH
	// error or truncated diff never wastes a one-time 2FA code.
	diff, dErr := s.fleet.FetchAURDiff(r.Context(), hostID, pkgbase, commit)
	if dErr != nil {
		fleetActionReply(w, r, dest, "err", "Nothing was approved: "+dErr.Error())
		return
	}
	if diff.Truncated {
		fleetActionReply(w, r, dest, "err", "Refusing remote approval: AUR diff is truncated or omits binary/oversized files. Review locally over SSH.")
		return
	}
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}
	network := r.FormValue("network") == "1"
	if _, err := s.fleet.EnqueueAURApprove(r.Context(), hostID, sess.Username, sess.TokenHash, pkgbase, commit, network); err != nil {
		if fleetErrStatus(err) == http.StatusForbidden {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	fleetActionReply(w, r, dest, "ok", "Approving "+pkgbase)
}
