package server

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) handleFleetUpdate(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	if err := r.ParseForm(); err != nil {
		fleetActionReply(w, r, "/fleet", "err", "Invalid form submission")
		return
	}
	dest := "/fleet"
	if ret := safeRelativeNext(r.FormValue("return_to")); ret != "" {
		dest = ret
	}
	mode := strings.TrimSpace(r.FormValue("mode"))
	if mode != "full" && mode != "os_only" {
		fleetActionReply(w, r, dest, "err", "Invalid update mode")
		return
	}
	hostIDs := parseIDSlice(r.Form["host_ids"])
	if len(hostIDs) == 0 {
		fleetActionReply(w, r, dest, "err", "No hosts selected for update")
		return
	}
	if len(hostIDs) > 1 && mode != "full" {
		fleetActionReply(w, r, dest, "err", "Batch updates only support full mode")
		return
	}
	if len(hostIDs) == 1 && r.FormValue("return_to") == "" {
		dest = fmt.Sprintf("/fleet?host=%d", hostIDs[0])
	}
	if !s.fleet.Configured() {
		fleetActionReply(w, r, dest, "err", fleet.ErrFleetNotConfigured.Error())
		return
	}
	if !s.cfg.FleetMutationTransportAllowed() {
		http.Error(w, fleet.ErrInsecureTransport.Error(), http.StatusForbidden)
		return
	}

	allRaw, err := s.store.ListManagedHostsWithStatus(r.Context())
	if err != nil {
		fleetActionReply(w, r, dest, "err", "Failed to load hosts: "+err.Error())
		return
	}
	approvedAUR, _ := s.store.ListApprovedAURCommits(r.Context())
	byID := make(map[int64]store.ManagedHostWithStatus, len(allRaw))
	for _, item := range allRaw {
		byID[item.Host.ID] = item
	}

	var targets []fleet.FleetUpdateTarget
	var preSkipped []string

	if len(hostIDs) == 1 {
		item, ok := byID[hostIDs[0]]
		if !ok {
			fleetActionReply(w, r, dest, "err", "Host not found")
			return
		}
		h := item.Host
		if !h.Enabled || !h.AllowRemoteApply || h.NeedsReconcile || h.RackMode == "blueprint" {
			fleetActionReply(w, r, dest, "err", "Host is not eligible for remote system updates")
			return
		}
		v := fleet.EvaluateHost(item, approvedAUR, nil)
		if !v.HasTend {
			fleetActionReply(w, r, dest, "err", fmt.Sprintf("Host %s has no detected tend binary; run Refresh first", h.Name))
			return
		}
		if v.TendSchemaUnsupported {
			fleetActionReply(w, r, dest, "err", fmt.Sprintf("Host %s runs unsupported tend schema v%d; upgrade tend to v0.2+", h.Name, v.TendSchemaVersion))
			return
		}
		if v.TendConfigError != "" {
			fleetActionReply(w, r, dest, "err", fmt.Sprintf("Host %s has a tend config error (%s); fix config.toml and run Refresh", h.Name, v.TendConfigError))
			return
		}
		dotRev := ""
		var previewJobID int64
		if mode == "full" {
			dotRev = strings.TrimSpace(r.FormValue("dot_rev"))
			if dotRev == "" && v.Features.Dotfiles {
				dotRev = v.PinnedDotRev
			}
			if dotRev != "" {
				if err := store.ValidateHexSHA(dotRev, 40); err != nil {
					fleetActionReply(w, r, dest, "err", "Invalid pinned dot commit SHA")
					return
				}
			}
			if rawPID := strings.TrimSpace(r.FormValue("preview_job_id")); rawPID != "" {
				if id, pErr := parseID(rawPID); pErr == nil && id > 0 {
					previewJobID = id
				}
			} else if dotRev != "" {
				previewJobID = matchingPlainPreviewID(item, dotRev)
			}
		}
		targets = append(targets, fleet.FleetUpdateTarget{
			HostID:       h.ID,
			Mode:         mode,
			DotRev:       dotRev,
			PreviewJobID: previewJobID,
		})
	} else {
		for _, id := range hostIDs {
			item, ok := byID[id]
			if !ok {
				continue
			}
			v := fleet.EvaluateHost(item, approvedAUR, nil)
			if !v.CanRunTendFull {
				preSkipped = append(preSkipped, item.Host.Name)
				continue
			}
			targets = append(targets, fleet.FleetUpdateTarget{
				HostID:       item.Host.ID,
				Mode:         "full",
				DotRev:       v.PinnedDotRev,
				PreviewJobID: matchingPlainPreviewID(item, v.PinnedDotRev),
			})
		}
		if len(targets) == 0 {
			fleetActionReply(w, r, dest, "err", "No eligible clean hosts available for update")
			return
		}
	}

	// Verify TOTP ONCE for the whole batch, after local validation succeeds.
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}

	_, jobs, enqueueSkipped, err := s.fleet.EnqueueFleetUpdate(r.Context(), targets, sess.Username, sess.TokenHash)
	if err != nil {
		if fleetErrStatus(err) == http.StatusForbidden {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}

	totalSkipped := len(preSkipped) + len(enqueueSkipped)
	var msg string
	if len(jobs) == 1 {
		label := "Update"
		if mode == "os_only" {
			label = "OS packages only"
		}
		msg = fmt.Sprintf("Queued %s on %s (#%d)", label, jobs[0].HostName, jobs[0].ID)
	} else {
		msg = fmt.Sprintf("Queued Update on %d host(s)", len(jobs))
	}
	if totalSkipped > 0 {
		msg += fmt.Sprintf(" (%d skipped)", totalSkipped)
	}
	fleetActionReply(w, r, dest, "ok", msg)
}

func matchingPlainPreviewID(item store.ManagedHostWithStatus, dotRev string) int64 {
	if item.LatestPreview == nil || dotRev == "" {
		return 0
	}
	pj := item.LatestPreview
	if pj.HostConfigVersion != item.Host.ConfigVersion || pj.HostMutationSeq != item.Host.MutationSeq {
		return 0
	}
	if !((pj.Action == "" || pj.Action == "apply") && pj.TargetRef == "" && !pj.ForceFlag || pj.Kind == "merge_plan") {
		return 0
	}
	p, err := fleet.ParseArcusPreview(pj.PlanJSON)
	if err != nil || p.RequiresInteractive || !p.Dot.Tracked || p.Dot.Dirty || p.Dot.Commit != dotRev {
		return 0
	}
	return pj.ID
}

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
		fleetActionReply(w, r, dest, "err", "Host is not eligible for remote service restart")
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
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	fleetActionReply(w, r, dest, "ok", fmt.Sprintf("Queued Restart %s on %s (#%d)", serviceName, host.Name, job.ID))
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
	var osUpToDate bool
	if snap, sErr := s.store.GetManagedHostSnapshot(r.Context(), hostID); sErr == nil {
		osUpToDate = snap.TendPackagesCount == 0
	}
	// aurlock diff evaluates commit-vs-approved on one host without per-host
	// installed-version context (and another host in the fleet may be the one
	// reporting !CleanBump with a reason). Merge the fleet-wide deduplicated
	// status/reason so the drawer always matches the Needs you row.
	if hosts, hErr := s.store.ListManagedHostsWithStatus(r.Context()); hErr == nil {
		approvedAUR, _ := s.store.ListApprovedAURCommits(r.Context())
		for _, item := range fleet.DeduplicatePendingAURWithApprovals(hosts, approvedAUR) {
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
		OSUpToDate:        osUpToDate,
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
		fleetActionReply(w, r, "/fleet", "err", "Invalid form submission")
		return
	}
	dest := "/fleet"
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
	confirmName := strings.TrimSpace(r.FormValue("confirm_pkgbase"))
	if err := store.ValidateAURPkgBase(pkgbase); err != nil {
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	if err := store.ValidateHexSHA(commit, 40); err != nil {
		fleetActionReply(w, r, dest, "err", "Invalid AUR commit SHA")
		return
	}
	if confirmName != pkgbase {
		fleetActionReply(w, r, dest, "err", fmt.Sprintf("Type the exact package name %q to confirm approval", pkgbase))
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
		fleetActionReply(w, r, dest, "err", "Host is not eligible for remote AUR approval")
		return
	}
	// Server-side fail-closed guard BEFORE TOTP consumption so a transient SSH
	// error or truncated diff never wastes a one-time 2FA code.
	diff, dErr := s.fleet.FetchAURDiff(r.Context(), hostID, pkgbase, commit)
	if dErr != nil {
		fleetActionReply(w, r, dest, "err", "Failed to verify AUR diff before approval: "+dErr.Error())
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
	install := r.FormValue("install") == "1"
	job, err := s.fleet.EnqueueAURApprove(r.Context(), hostID, sess.Username, sess.TokenHash, pkgbase, commit, network, install)
	if err != nil {
		if fleetErrStatus(err) == http.StatusForbidden {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	label := "Approve"
	if install {
		label = "Approve & Install"
	}
	fleetActionReply(w, r, dest, "ok", fmt.Sprintf("Queued %s #%d for %s (%s)", label, job.ID, pkgbase, commit[:7]))
}
