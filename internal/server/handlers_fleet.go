package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) buildFleetHostViewData(ctx context.Context, hostID int64, sess store.Session, embedInRack bool, subTab string) (*views.FleetHostViewData, error) {
	host, err := s.store.GetManagedHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	var snapPtr *store.ManagedHostSnapshot
	var statusPtr *fleet.ArcusStatus
	var tendCheckPtr *fleet.TendCheckReport
	if snap, err := s.store.GetManagedHostSnapshot(ctx, host.ID); err == nil {
		sc := snap
		snapPtr = &sc
		if snap.StatusJSON != "" && snap.StatusJSON != "{}" {
			if parsed, pErr := fleet.ParseArcusStatus(snap.StatusJSON); pErr == nil {
				statusPtr = &parsed
			}
		}
		if snap.TendVersion != "" && snap.TendJSON != "" && snap.TendJSON != "{}" {
			if parsed, tErr := fleet.ParseTendCheck(snap.TendJSON); tErr == nil {
				tendCheckPtr = &parsed
			}
		}
	}

	recentJobs, _ := s.store.ListFleetJobs(ctx, host.ID, 25)
	var activeJob, latestPreview, latestFetch, latestUnknown *store.FleetJob
	var latestPreviewPlan *fleet.ArcusPreview
	var latestFetchRes *fleet.FetchResult

	for i := range recentJobs {
		j := recentJobs[i]
		if activeJob == nil && j.IsActiveStatus() {
			jc := j
			activeJob = &jc
		}
		if latestPreview == nil && (j.Kind == "preview" || j.Kind == "merge_plan") && j.Status == "succeeded" && j.ConsumedAt == nil && j.PlanJSON != "" &&
			j.HostConfigVersion == host.ConfigVersion && j.HostMutationSeq == host.MutationSeq {
			if parsed, pErr := fleet.ParseArcusPreview(j.PlanJSON); pErr == nil {
				jc := j
				latestPreview = &jc
				latestPreviewPlan = &parsed
			}
		}
		if latestFetch == nil && j.Kind == "fetch" && j.Status == "succeeded" && j.PlanJSON != "" && j.HostConfigVersion == host.ConfigVersion {
			var fr fleet.FetchResult
			if json.Unmarshal([]byte(j.PlanJSON), &fr) == nil {
				if snapPtr == nil || !snapPtr.DotTracked || fr.LocalCommit == snapPtr.DotCommit {
					if fr.Behind == 0 && len(fr.IncomingLog) > 0 {
						fr.Behind = len(fr.IncomingLog)
					}
					jc := j
					latestFetch = &jc
					latestFetchRes = &fr
				}
			}
		}
		if latestUnknown == nil && j.Status == "outcome_unknown" {
			jc := j
			latestUnknown = &jc
		}
	}

	var applySSH string
	if latestPreview != nil && latestPreviewPlan != nil {
		action := latestPreview.Action
		target := latestPreview.TargetRef
		force := latestPreview.ForceFlag
		if latestPreview.Kind == "merge_plan" {
			action = "apply"
			target = ""
			force = false
		}
		if cmd, err := fleet.BuildCopyableSSHCommand(host, action, target, latestPreviewPlan.PlanHash, force, latestPreviewPlan.RequiresInteractive); err == nil {
			applySSH = cmd
		}
	}
	linkable, _ := s.store.ListLinkableDevices(ctx, host.ID)
	approvedAUR, _ := s.store.ListApprovedAURCommits(ctx)

	var tendDotRev string
	if latestFetchRes != nil && store.ValidateHexSHA(latestFetchRes.UpstreamCommit, 40) == nil {
		tendDotRev = latestFetchRes.UpstreamCommit
	} else if snapPtr != nil && snapPtr.DotTracked && !snapPtr.DotDirty && store.ValidateHexSHA(snapPtr.DotCommit, 40) == nil {
		tendDotRev = snapPtr.DotCommit
	}
	var tendBoundPreviewID int64
	if latestPreview != nil && latestPreviewPlan != nil && tendDotRev != "" &&
		!latestPreviewPlan.RequiresInteractive && latestPreviewPlan.Dot.Tracked && !latestPreviewPlan.Dot.Dirty &&
		latestPreviewPlan.Dot.Commit == tendDotRev &&
		((latestPreview.Action == "" || latestPreview.Action == "apply") && latestPreview.TargetRef == "" && !latestPreview.ForceFlag || latestPreview.Kind == "merge_plan") {
		tendBoundPreviewID = latestPreview.ID
	}

	return &views.FleetHostViewData{
		Host:                 host,
		Snapshot:             snapPtr,
		Status:               statusPtr,
		TendCheck:            tendCheckPtr,
		ActiveJob:            activeJob,
		LatestPreview:        latestPreview,
		LatestPreviewPlan:    latestPreviewPlan,
		LatestFetch:          latestFetch,
		LatestFetchResult:    latestFetchRes,
		LatestUnknown:        latestUnknown,
		RecentJobs:           recentJobs,
		LinkableDevices:      linkable,
		ApplySSHCommand:      applySSH,
		DoctorFixSSHCommand:  fleet.BuildDoctorFixSSHCommand(host),
		AURUpgradeSSHCommand: fleet.BuildAURUpgradeSSHCommand(host),
		TendPinnedDotRev:     tendDotRev,
		TendBoundPreviewID:   tendBoundPreviewID,
		ApprovedAURCommits:   approvedAUR,
		FleetConfigured:      s.fleet.Configured(),
		TransportAllowed:     s.cfg.FleetMutationTransportAllowed(),
		InsecureLocalFleet:   s.cfg.InsecureLocalFleet,
		TOTPConfigured:       sess.TOTPConfigured,
		TOTPEnabled:          sess.TOTPEnabled,
		Require2FAOnFleet:    sess.Effective2FAOnFleet(),
		EmbedInRack:          embedInRack,
		ActiveSubTab:         subTab,
	}, nil
}

func (s *Server) buildFleetPageData(r *http.Request) (views.FleetPageData, error) {
	ctx := r.Context()
	sess := currentSession(r)
	allHosts, err := s.store.ListManagedHostsWithStatus(ctx)
	if err != nil {
		return views.FleetPageData{}, err
	}
	activeJobs, err := s.store.ListActiveFleetJobs(ctx)
	if err != nil {
		return views.FleetPageData{}, err
	}
	linkable, _ := s.store.ListLinkableDevices(ctx, 0)

	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	tagFilter := strings.TrimSpace(r.URL.Query().Get("tag"))

	tagSet := make(map[string]bool)
	var filtered []store.ManagedHostWithStatus
	var readyPreviews []store.FleetJob

	data := views.FleetPageData{
		ActiveJobs:         activeJobs,
		LinkableDevices:    linkable,
		FleetConfigured:    s.fleet.Configured(),
		TransportAllowed:   s.cfg.FleetMutationTransportAllowed(),
		InsecureLocalFleet: s.cfg.InsecureLocalFleet,
		TOTPConfigured:     sess.TOTPConfigured,
		TOTPEnabled:        sess.TOTPEnabled,
		Require2FAOnFleet:  sess.Effective2FAOnFleet(),
		FilterQuery:        r.URL.Query().Get("q"),
		FilterTag:          tagFilter,
	}

	for _, item := range allHosts {
		data.SummaryTotal++
		if item.Host.NeedsReconcile {
			data.SummaryReconcile++
		}
		if item.Snapshot != nil && item.Snapshot.Reachable {
			data.SummaryReachable++
			if item.Snapshot.PendingSteps > 0 {
				data.SummaryPendingHosts++
				data.SummaryPending += item.Snapshot.PendingSteps
			}
			if item.Snapshot.DoctorIssues > 0 {
				data.SummaryDoctorHosts++
				data.SummaryDoctor += item.Snapshot.DoctorIssues
			}
			if item.Snapshot.TendVersion != "" {
				if item.Snapshot.TendPackagesCount > 0 {
					data.SummaryPackagesHosts++
					data.SummaryPackagesTotal += item.Snapshot.TendPackagesCount
				}
				if item.Snapshot.TendRebootRequired || item.Snapshot.TendServicesPending > 0 || item.Snapshot.TendT3RestartPending {
					data.SummaryRestartHosts++
				}
			}
			if item.Snapshot.DotTracked {
				data.SummaryDotTracked++
				if item.Snapshot.DotBehind > 0 {
					data.SummaryDotBehind++
				}
				if item.Snapshot.DotDirty {
					data.SummaryDotDirty++
				}
				if item.Snapshot.DotFetchedAt == nil {
					data.SummaryDotUnfetched++
				}
			}
		} else if item.Snapshot != nil && !item.Snapshot.Reachable {
			data.SummaryUnreachable++
		}
		for _, t := range item.Host.TagList() {
			tagSet[t] = true
		}

		if item.Host.Enabled && item.Host.AllowRemoteApply && !item.Host.NeedsReconcile && item.Host.RackMode != "blueprint" &&
			item.Snapshot != nil && item.Snapshot.SudoReady && item.LatestPreview != nil &&
			item.LatestPreview.HostConfigVersion == item.Host.ConfigVersion &&
			item.LatestPreview.HostMutationSeq == item.Host.MutationSeq {
			if p, pErr := fleet.ParseArcusPreview(item.LatestPreview.PlanJSON); pErr == nil && p.Dot.Tracked && !p.Dot.Dirty && !p.RequiresInteractive {
				readyPreviews = append(readyPreviews, *item.LatestPreview)
			}
		}

		if q != "" {
			hay := strings.ToLower(item.Host.Name + " " + item.Host.Address + " " + item.Host.SSHUser + " " + item.Host.Tags + " " + item.Host.DeviceName)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		if tagFilter != "" {
			matched := false
			for _, t := range item.Host.TagList() {
				if strings.EqualFold(t, tagFilter) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		filtered = append(filtered, item)
	}

	allTags := make([]string, 0, len(tagSet))
	for t := range tagSet {
		allTags = append(allTags, t)
	}
	slices.Sort(allTags)

	data.AllTags = allTags
	data.Hosts = filtered
	data.ReadyBatchPreviews = readyPreviews
	approvedAUR, _ := s.store.ListApprovedAURCommits(ctx)
	data.ApprovedAURCommits = approvedAUR
	data.PendingAUR = fleet.DeduplicatePendingAURWithApprovals(allHosts, approvedAUR)
	for _, it := range data.PendingAUR {
		if it.NeedsManualReview() {
			data.SummaryAURNeedsReview++
			if len(it.Flags) > 0 {
				data.SummaryAURFlagged++
			}
		}
	}

	// Convenience: pre-fill batch Merge & Plan SHA only from succeeded fetches on opted-in hosts
	// at their current config_version (never from plan-only hosts).
	optedInCfgVer := make(map[int64]int64, len(allHosts))
	for _, item := range allHosts {
		if item.Host.Enabled && item.Host.AllowRemoteApply && item.Host.RackMode != "blueprint" {
			optedInCfgVer[item.Host.ID] = item.Host.ConfigVersion
		}
	}
	if recent, err := s.store.ListFleetJobs(ctx, 0, 30); err == nil {
		for _, j := range recent {
			cfgVer, ok := optedInCfgVer[j.HostID]
			if ok && j.Kind == "fetch" && j.Status == "succeeded" && j.HostConfigVersion == cfgVer && store.ValidateHexSHA(j.DotCommitAfter, 40) == nil {
				data.LatestBatchFetchSHA = j.DotCommitAfter
				break
			}
		}
	}

	var selectedID int64
	if rawHost := strings.TrimSpace(r.URL.Query().Get("host")); rawHost != "" {
		if id, err := parseID(rawHost); err == nil && id > 0 {
			selectedID = id
		}
	} else if len(filtered) > 0 {
		selectedID = filtered[0].Host.ID
	}
	if selectedID > 0 {
		if hv, err := s.buildFleetHostViewData(ctx, selectedID, sess, false, r.URL.Query().Get("tab")); err == nil {
			data.SelectedHost = hv
		}
	}
	return data, nil
}

func (s *Server) handleFleetPage(w http.ResponseWriter, r *http.Request) {
	data, err := s.buildFleetPageData(r)
	if err != nil {
		http.Error(w, "load fleet: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.FleetPage(s.pageMeta(r, "Fleet", "fleet"), data))
}

func (s *Server) handleFleetSummaryFragment(w http.ResponseWriter, r *http.Request) {
	data, err := s.buildFleetPageData(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.FleetSummaryStrip(data))
}

func (s *Server) handleFleetActiveJobsFragment(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.store.ListActiveFleetJobs(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("X-Fleet-Active-Count", strconv.Itoa(len(jobs)))
	s.render(w, r, http.StatusOK, views.FleetActiveJobsBanner(jobs))
}

func (s *Server) handleFleetTableFragment(w http.ResponseWriter, r *http.Request) {
	data, err := s.buildFleetPageData(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	selID := int64(0)
	if data.SelectedHost != nil {
		selID = data.SelectedHost.Host.ID
	}
	s.render(w, r, http.StatusOK, views.FleetHostTableRows(data.Hosts, selID, data.ApprovedAURCommits))
}

func (s *Server) handleFleetApprovalsFragment(w http.ResponseWriter, r *http.Request) {
	data, err := s.buildFleetPageData(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.FleetBatchApprovals(data))
}

func (s *Server) handleFleetHostInspector(w http.ResponseWriter, r *http.Request) {
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	embed := r.URL.Query().Get("embed") == "rack"
	tab := r.URL.Query().Get("tab")
	hv, err := s.buildFleetHostViewData(r.Context(), hostID, currentSession(r), embed, tab)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.FleetHostInspector(*hv))
}

func (s *Server) handleFleetCreateHost(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/fleet", "err", "Invalid form submission")
		return
	}
	port := 22
	if rawPort := strings.TrimSpace(r.FormValue("ssh_port")); rawPort != "" {
		p, err := strconv.Atoi(rawPort)
		if err != nil {
			redirectWithMsg(w, r, "/fleet", "err", "Invalid SSH port")
			return
		}
		port = p
	}
	allowApply := r.FormValue("allow_remote_apply") == "1"
	if allowApply {
		if !s.cfg.FleetMutationTransportAllowed() {
			http.Error(w, fleet.ErrInsecureTransport.Error(), http.StatusForbidden)
			return
		}
	}
	var devID *int64
	if rawDev := strings.TrimSpace(r.FormValue("device_id")); rawDev != "" {
		id, err := parseID(rawDev)
		if err != nil || id <= 0 {
			redirectWithMsg(w, r, "/fleet", "err", "Invalid linked device")
			return
		}
		devID = &id
	}

	allowAutoAUR := allowApply && r.FormValue("allow_auto_approve_clean_aur") == "1"
	host, err := s.store.CreateManagedHost(r.Context(), store.ManagedHost{
		Name:                     r.FormValue("name"),
		Address:                  r.FormValue("address"),
		SSHPort:                  port,
		SSHUser:                  r.FormValue("ssh_user"),
		Enabled:                  r.FormValue("enabled") == "1",
		AllowRemoteApply:         allowApply,
		AllowAutoApproveCleanAUR: allowAutoAUR,
		Tags:                     r.FormValue("tags"),
		Notes:                    r.FormValue("notes"),
		DeviceID:                 devID,
	})
	if err != nil {
		redirectWithMsg(w, r, "/fleet", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), sess.Username, "fleet_create_host", "managed_host", host.Name, fmt.Sprintf("%s@%s:%d allow_apply=%v allow_auto_approve_clean_aur=%v", host.SSHUser, host.Address, host.SSHPort, host.AllowRemoteApply, host.AllowAutoApproveCleanAUR), "ok")
	s.broker.Publish("fleet", fmt.Sprintf("host:%d:created", host.ID))
	redirectWithMsg(w, r, fmt.Sprintf("/fleet?host=%d", host.ID), "ok", "Added host "+host.Name)
}

func (s *Server) handleFleetUpdateHost(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	existing, err := s.store.GetManagedHost(r.Context(), hostID)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/fleet?host=%d", hostID), "err", "Invalid form submission")
		return
	}

	port := existing.SSHPort
	if rawPort := strings.TrimSpace(r.FormValue("ssh_port")); rawPort != "" {
		p, err := strconv.Atoi(rawPort)
		if err != nil {
			redirectWithMsg(w, r, fmt.Sprintf("/fleet?host=%d", hostID), "err", "Invalid SSH port")
			return
		}
		port = p
	}
	newAddr := strings.TrimSpace(r.FormValue("address"))
	newUser := strings.TrimSpace(r.FormValue("ssh_user"))
	targetChanged := existing.Address != newAddr || existing.SSHPort != port || existing.SSHUser != newUser

	allowApply := r.FormValue("allow_remote_apply") == "1"
	allowAutoAUR := allowApply && r.FormValue("allow_auto_approve_clean_aur") == "1"
	if targetChanged {
		// Never carry remote-apply or clean-AUR opt-in across an SSH target change; require fresh verification first.
		allowApply = false
		allowAutoAUR = false
	}
	if allowApply {
		if !s.cfg.FleetMutationTransportAllowed() {
			http.Error(w, fleet.ErrInsecureTransport.Error(), http.StatusForbidden)
			return
		}
	}

	var devID *int64
	if rawDev := strings.TrimSpace(r.FormValue("device_id")); rawDev != "" {
		id, err := parseID(rawDev)
		if err != nil || id <= 0 {
			redirectWithMsg(w, r, fmt.Sprintf("/fleet?host=%d", hostID), "err", "Invalid linked device")
			return
		}
		devID = &id
	}

	updated, err := s.store.UpdateManagedHost(r.Context(), store.ManagedHost{
		ID:                       hostID,
		Name:                     r.FormValue("name"),
		Address:                  newAddr,
		SSHPort:                  port,
		SSHUser:                  newUser,
		Enabled:                  r.FormValue("enabled") == "1",
		AllowRemoteApply:         allowApply,
		AllowAutoApproveCleanAUR: allowAutoAUR,
		Tags:                     r.FormValue("tags"),
		Notes:                    r.FormValue("notes"),
		DeviceID:                 devID,
	})
	if err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/fleet?host=%d&tab=settings", hostID), "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), sess.Username, "fleet_update_host", "managed_host", updated.Name, fmt.Sprintf("%s@%s:%d allow_apply=%v allow_auto_approve_clean_aur=%v", updated.SSHUser, updated.Address, updated.SSHPort, updated.AllowRemoteApply, updated.AllowAutoApproveCleanAUR), "ok")
	s.broker.Publish("fleet", fmt.Sprintf("host:%d:updated", updated.ID))
	okMsg := "Saved host " + updated.Name
	if targetChanged {
		okMsg += " (SSH target changed: snapshot cleared and remote apply reset to plan-only until re-verified)"
	}
	redirectWithMsg(w, r, fmt.Sprintf("/fleet?host=%d&tab=settings", updated.ID), "ok", okMsg)
}

func (s *Server) handleFleetDeleteHost(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	host, err := s.store.GetManagedHost(r.Context(), hostID)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.store.DeleteManagedHost(r.Context(), hostID); err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/fleet?host=%d&tab=settings", hostID), "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), sess.Username, "fleet_delete_host", "managed_host", host.Name, host.Address, "ok")
	s.broker.Publish("fleet", fmt.Sprintf("host:%d:deleted", hostID))
	redirectWithMsg(w, r, "/fleet", "ok", "Deleted host "+host.Name)
}

func (s *Server) handleFleetReconcileHost(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	dest := fleetReturnDest(r, hostID)
	host, err := s.store.GetManagedHost(r.Context(), hostID)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.store.ClearHostReconcile(r.Context(), hostID); err != nil {
		redirectWithMsg(w, r, dest, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), sess.Username, "fleet_clear_reconcile", "managed_host", host.Name, "reconcile flag cleared after fresh check", "ok")
	s.broker.Publish("fleet", fmt.Sprintf("host:%d:reconciled", hostID))
	redirectWithMsg(w, r, dest, "ok", "Cleared reconcile flag on "+host.Name)
}

func (s *Server) handleFleetCheckHost(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	dest := fleetReturnDest(r, hostID)
	host, err := s.store.GetManagedHost(r.Context(), hostID)
	if err != nil {
		redirectWithMsg(w, r, dest, "err", err.Error())
		return
	}
	if _, err := s.fleet.EnqueueRefresh(r.Context(), hostID, sess.Username, "", host.AllowRemoteApply); err != nil {
		redirectWithMsg(w, r, dest, "err", err.Error())
		return
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (s *Server) handleFleetFetchHost(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	dest := fleetReturnDest(r, hostID)
	if _, err := s.fleet.EnqueueFetch(r.Context(), hostID, sess.Username, ""); err != nil {
		redirectWithMsg(w, r, dest, "err", err.Error())
		return
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (s *Server) handleFleetPreviewHost(w http.ResponseWriter, r *http.Request) {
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
	action := strings.TrimSpace(r.FormValue("action"))
	if action == "" {
		action = "apply"
	}
	target := strings.TrimSpace(r.FormValue("target"))
	force := r.FormValue("force") == "1"
	job, err := s.fleet.EnqueuePreview(r.Context(), hostID, sess.Username, "", action, target, force)
	if err != nil {
		redirectWithMsg(w, r, dest, "err", err.Error())
		return
	}
	redirectWithMsg(w, r, dest, "ok", fmt.Sprintf("Queued %s preview #%d", action, job.ID))
}

func (s *Server) handleFleetMergePlanHost(w http.ResponseWriter, r *http.Request) {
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
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}
	pinnedSHA := strings.TrimSpace(r.FormValue("pinned_sha"))
	job, err := s.fleet.EnqueueMergePlan(r.Context(), hostID, sess.Username, sess.TokenHash, "", pinnedSHA)
	if err != nil {
		if fleetErrStatus(err) == http.StatusForbidden {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		redirectWithMsg(w, r, dest, "err", err.Error())
		return
	}
	redirectWithMsg(w, r, dest, "ok", fmt.Sprintf("Queued merge & plan #%d", job.ID))
}

func (s *Server) handleFleetApplyJob(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	previewJobID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	retTo := safeRelativeNext(r.FormValue("return_to"))
	errDest := "/fleet"
	if retTo != "" {
		errDest = retTo
	}
	if !s.verifyOptionalFleet2FA(w, r, sess, errDest) {
		return
	}
	job, err := s.fleet.EnqueueApplyPreview(r.Context(), previewJobID, sess.Username, sess.TokenHash, "")
	if err != nil {
		if fleetErrStatus(err) == http.StatusForbidden {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		dest := "/fleet"
		if retTo != "" {
			dest = retTo
		}
		redirectWithMsg(w, r, dest, "err", err.Error())
		return
	}
	dest := fmt.Sprintf("/fleet?host=%d&tab=jobs", job.HostID)
	if retTo != "" {
		dest = retTo
	}
	redirectWithMsg(w, r, dest, "ok", fmt.Sprintf("Queued apply job #%d from preview #%d", job.ID, previewJobID))
}

func (s *Server) handleFleetCancelJob(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	jobID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.fleet.CancelJob(r.Context(), jobID, sess.Username); err != nil {
		redirectWithMsg(w, r, "/fleet", "err", err.Error())
		return
	}
	redirectWithMsg(w, r, "/fleet", "ok", fmt.Sprintf("Cancelled job #%d", jobID))
}

func (s *Server) handleFleetDetachJob(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	jobID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.fleet.DetachJob(r.Context(), jobID, sess.Username); err != nil {
		redirectWithMsg(w, r, "/fleet", "err", err.Error())
		return
	}
	redirectWithMsg(w, r, "/fleet", "ok", fmt.Sprintf("Detached job #%d; host marked needs_reconcile", jobID))
}

func (s *Server) handleFleetBatchCheck(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/fleet", "err", "Invalid form submission")
		return
	}
	ids := parseIDSlice(r.Form["host_ids"])
	if len(ids) == 0 {
		redirectWithMsg(w, r, "/fleet", "err", "Select at least one host")
		return
	}
	batchID := newBatchID()
	queued := 0
	var lastErr string
	for _, id := range ids {
		h, err := s.store.GetManagedHost(r.Context(), id)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		if _, err := s.fleet.EnqueueRefresh(r.Context(), id, sess.Username, batchID, h.AllowRemoteApply); err != nil {
			lastErr = err.Error()
			continue
		}
		queued++
	}
	dest := "/fleet"
	if ret := safeRelativeNext(r.FormValue("return_to")); ret != "" {
		dest = ret
	}
	if queued == 0 && lastErr != "" {
		redirectWithMsg(w, r, dest, "err", lastErr)
		return
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (s *Server) handleFleetBatchFetch(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/fleet", "err", "Invalid form submission")
		return
	}
	ids := parseIDSlice(r.Form["host_ids"])
	if len(ids) == 0 {
		redirectWithMsg(w, r, "/fleet", "err", "Select at least one host")
		return
	}
	batchID := newBatchID()
	queued := 0
	var lastErr string
	for _, id := range ids {
		if _, err := s.fleet.EnqueueFetch(r.Context(), id, sess.Username, batchID); err != nil {
			lastErr = err.Error()
			continue
		}
		queued++
	}
	dest := "/fleet"
	if ret := safeRelativeNext(r.FormValue("return_to")); ret != "" {
		dest = ret
	}
	if queued == 0 && lastErr != "" {
		redirectWithMsg(w, r, dest, "err", lastErr)
		return
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (s *Server) handleFleetBatchMergePlan(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/fleet", "err", "Invalid form submission")
		return
	}
	dest := "/fleet"
	if ret := safeRelativeNext(r.FormValue("return_to")); ret != "" {
		dest = ret
	}
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}
	pinnedSHA := strings.TrimSpace(r.FormValue("pinned_sha"))
	if err := store.ValidateHexSHA(pinnedSHA, 40); err != nil {
		redirectWithMsg(w, r, dest, "err", "Enter a valid 40-char lowercase hex commit SHA to merge")
		return
	}
	ids := parseIDSlice(r.Form["host_ids"])
	if len(ids) == 0 {
		redirectWithMsg(w, r, dest, "err", "Select at least one host")
		return
	}
	batchID := newBatchID()
	queued := 0
	var lastErr error
	for _, id := range ids {
		if _, err := s.fleet.EnqueueMergePlan(r.Context(), id, sess.Username, sess.TokenHash, batchID, pinnedSHA); err != nil {
			lastErr = err
			continue
		}
		queued++
	}
	if queued == 0 && lastErr != nil {
		if fleetErrStatus(lastErr) == http.StatusForbidden {
			http.Error(w, lastErr.Error(), http.StatusForbidden)
			return
		}
		redirectWithMsg(w, r, dest, "err", lastErr.Error())
		return
	}
	redirectWithMsg(w, r, dest, "ok", fmt.Sprintf("Queued %d merge & plan job(s) pinned to %s", queued, pinnedSHA[:10]))
}

func (s *Server) handleFleetBatchApply(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	if err := r.ParseForm(); err != nil {
		redirectWithMsg(w, r, "/fleet", "err", "Invalid form submission")
		return
	}
	if !s.verifyOptionalFleet2FA(w, r, sess, "/fleet") {
		return
	}
	previewIDs := parseIDSlice(r.Form["preview_job_ids"])
	if len(previewIDs) == 0 {
		redirectWithMsg(w, r, "/fleet", "err", "Select at least one reviewed preview to apply")
		return
	}
	batchID := newBatchID()
	queued := 0
	var lastErr error
	for _, pid := range previewIDs {
		if _, err := s.fleet.EnqueueApplyPreview(r.Context(), pid, sess.Username, sess.TokenHash, batchID); err != nil {
			lastErr = err
			continue
		}
		queued++
	}
	if queued == 0 && lastErr != nil {
		if fleetErrStatus(lastErr) == http.StatusForbidden {
			http.Error(w, lastErr.Error(), http.StatusForbidden)
			return
		}
		redirectWithMsg(w, r, "/fleet", "err", lastErr.Error())
		return
	}
	redirectWithMsg(w, r, "/fleet", "ok", fmt.Sprintf("Queued %d reviewed apply job(s) sequentially", queued))
}

func fleetReturnDest(r *http.Request, hostID int64) string {
	if ret := safeRelativeNext(r.FormValue("return_to")); ret != "" {
		return ret
	}
	return fmt.Sprintf("/fleet?host=%d", hostID)
}

func (s *Server) verifyOptionalFleet2FA(w http.ResponseWriter, r *http.Request, sess store.Session, errDest string) bool {
	if !sess.Effective2FAOnFleet() {
		return true
	}
	userKey := fmt.Sprintf("user:%d", sess.UserID)
	if allowed, _ := s.totpLimiter.Allow(userKey); !allowed {
		w.Header().Set("Retry-After", "300")
		redirectWithMsg(w, r, errDest, "err", "Too many failed 2FA attempts. Wait a few minutes and try again.")
		return false
	}
	code := strings.TrimSpace(r.FormValue("totp_code"))
	if code == "" {
		redirectWithMsg(w, r, errDest, "err", "Enter your 6-digit 2FA code to confirm this remote Fleet action.")
		return false
	}
	if err := s.store.VerifyUserTOTPOnly(r.Context(), sess.UserID, code, true); err != nil {
		s.recordAuditBestEffort(r.Context(), sess.Username, "fleet_2fa", "fleet", sess.Username, err.Error(), "denied")
		redirectWithMsg(w, r, errDest, "err", "Invalid 2FA verification code.")
		return false
	}
	s.totpLimiter.Reset(userKey)
	return true
}

func fleetErrStatus(err error) int {
	if errors.Is(err, store.ErrTOTPRequired) || errors.Is(err, store.ErrSessionLocked) || errors.Is(err, fleet.ErrInsecureTransport) {
		return http.StatusForbidden
	}
	return http.StatusBadRequest
}

func parseIDSlice(raw []string) []int64 {
	seen := make(map[int64]bool, len(raw))
	var out []int64
	for _, s := range raw {
		id, err := parseID(s)
		if err != nil || id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func newBatchID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "batch-" + hex.EncodeToString(b[:])
}
