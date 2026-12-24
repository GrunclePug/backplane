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
	"time"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

const (
	fleetStaleRefreshThreshold = 20 * time.Minute
	fleetAutoRefreshCooldown   = 5 * time.Minute
)

func (s *Server) buildFleetHostViewData(ctx context.Context, hostID int64, sess store.Session, subTab string) (*views.FleetHostViewData, error) {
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
	var activeJob, latestPreview, latestUnknown *store.FleetJob
	var latestPreviewPlan *fleet.ArcusPreview
	var latestResiduals []string
	seenLatestTendRun := false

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
		if latestUnknown == nil && j.Status == "outcome_unknown" {
			jc := j
			latestUnknown = &jc
		}
		if !seenLatestTendRun && j.Kind == "tend_run" && (j.Status == "succeeded" || j.Status == "failed") {
			seenLatestTendRun = true
			if j.PlanJSON != "" && (snapPtr == nil || j.FinishedAt == nil || !snapPtr.CheckedAt.After(*j.FinishedAt)) {
				if rep, rErr := fleet.ParseTendRun(j.PlanJSON); rErr == nil {
					latestResiduals = fleet.TendRunResiduals(rep)
				}
			}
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

	item := store.ManagedHostWithStatus{
		Host:          host,
		Snapshot:      snapPtr,
		ActiveJob:     activeJob,
		LatestPreview: latestPreview,
		LatestUnknown: latestUnknown,
	}
	verdict := fleet.EvaluateHost(item, approvedAUR, s.fleet.LiveStageForHost(host.ID))

	var tendBoundPreviewID int64
	if latestPreview != nil && latestPreviewPlan != nil && verdict.PinnedDotRev != "" &&
		!latestPreviewPlan.RequiresInteractive && latestPreviewPlan.Dot.Tracked && !latestPreviewPlan.Dot.Dirty &&
		latestPreviewPlan.Dot.Commit == verdict.PinnedDotRev &&
		((latestPreview.Action == "" || latestPreview.Action == "apply") && latestPreview.TargetRef == "" && !latestPreview.ForceFlag || latestPreview.Kind == "merge_plan") {
		tendBoundPreviewID = latestPreview.ID
	}

	return &views.FleetHostViewData{
		Host:                 host,
		Snapshot:             snapPtr,
		Status:               statusPtr,
		TendCheck:            tendCheckPtr,
		Verdict:              verdict,
		ActiveJob:            activeJob,
		LatestPreview:        latestPreview,
		LatestPreviewPlan:    latestPreviewPlan,
		LatestUnknown:        latestUnknown,
		RecentJobs:           recentJobs,
		LatestRunResiduals:   latestResiduals,
		DotIncomingLog:       verdict.DotIncomingLog,
		LinkableDevices:      linkable,
		ApplySSHCommand:      applySSH,
		DoctorFixSSHCommand:  fleet.BuildDoctorFixSSHCommand(host),
		AURUpgradeSSHCommand: fleet.BuildAURUpgradeSSHCommand(host),
		DirtyDotSSHCommand:   verdict.DirtySSHCommand,
		TendPinnedDotRev:     verdict.PinnedDotRev,
		TendBoundPreviewID:   tendBoundPreviewID,
		ApprovedAURCommits:   approvedAUR,
		FleetConfigured:      s.fleet.Configured(),
		TransportAllowed:     s.cfg.FleetMutationTransportAllowed(),
		InsecureLocalFleet:   s.cfg.InsecureLocalFleet,
		TOTPConfigured:       sess.TOTPConfigured,
		TOTPEnabled:          sess.TOTPEnabled,
		Require2FAOnFleet:    sess.Effective2FAOnFleet(),
		ActiveSubTab:         subTab,
	}, nil
}

func (s *Server) buildFleetRackSummary(ctx context.Context, hostID int64) (*views.FleetRackSummaryData, error) {
	host, err := s.store.GetManagedHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	var snapPtr *store.ManagedHostSnapshot
	if snap, err := s.store.GetManagedHostSnapshot(ctx, host.ID); err == nil {
		sc := snap
		snapPtr = &sc
	}
	var activeJob *store.FleetJob
	if jobs, err := s.store.ListFleetJobs(ctx, host.ID, 5); err == nil {
		for i := range jobs {
			if jobs[i].IsActiveStatus() {
				jc := jobs[i]
				activeJob = &jc
				break
			}
		}
	}
	approvedAUR, _ := s.store.ListApprovedAURCommits(ctx)
	verdict := fleet.EvaluateHost(store.ManagedHostWithStatus{
		Host:      host,
		Snapshot:  snapPtr,
		ActiveJob: activeJob,
	}, approvedAUR, s.fleet.LiveStageForHost(host.ID))
	return &views.FleetRackSummaryData{
		Host:     host,
		Snapshot: snapPtr,
		Verdict:  verdict,
	}, nil
}

func (s *Server) buildFleetPageData(r *http.Request) (views.FleetPageData, error) {
	ctx := r.Context()
	sess := currentSession(r)
	allRaw, err := s.store.ListManagedHostsWithStatus(ctx)
	if err != nil {
		return views.FleetPageData{}, err
	}
	activeJobs, err := s.store.ListActiveFleetJobs(ctx)
	if err != nil {
		return views.FleetPageData{}, err
	}
	linkable, _ := s.store.ListLinkableDevices(ctx, 0)
	approvedAUR, _ := s.store.ListApprovedAURCommits(ctx)
	liveStages := s.fleet.LiveStages()

	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	tagFilter := strings.TrimSpace(r.URL.Query().Get("tag"))

	tagSet := make(map[string]bool)
	data := views.FleetPageData{
		ActiveJobs:         activeJobs,
		LiveStages:         liveStages,
		LinkableDevices:    linkable,
		ApprovedAURCommits: approvedAUR,
		FleetConfigured:    s.fleet.Configured(),
		TransportAllowed:   s.cfg.FleetMutationTransportAllowed(),
		InsecureLocalFleet: s.cfg.InsecureLocalFleet,
		TOTPConfigured:     sess.TOTPConfigured,
		TOTPEnabled:        sess.TOTPEnabled,
		Require2FAOnFleet:  sess.Effective2FAOnFleet(),
		FilterQuery:        r.URL.Query().Get("q"),
		FilterTag:          tagFilter,
	}

	allItems := make([]views.FleetHostItem, 0, len(allRaw))
	var filtered []views.FleetHostItem

	for _, raw := range allRaw {
		var livePtr *fleet.LiveStageProgress
		if lp, ok := liveStages[raw.Host.ID]; ok {
			lpc := lp
			livePtr = &lpc
		}
		v := fleet.EvaluateHost(raw, approvedAUR, livePtr)
		item := views.FleetHostItem{
			ManagedHostWithStatus: raw,
			Verdict:               v,
		}
		allItems = append(allItems, item)

		data.SummaryTotal++
		if raw.Host.Enabled && raw.Host.RackMode != "blueprint" {
			data.AllHostIDs = append(data.AllHostIDs, raw.Host.ID)
		}
		switch v.State {
		case "clean":
			data.SummaryClean++
		case "ready":
			data.SummaryReady++
		case "updating":
			data.SummaryUpdating++
		case "offline":
			data.SummaryOffline++
		case "reconcile":
			data.SummaryReconcile++
		case "dirty":
			data.SummaryDirty++
			data.SummaryNeedsYouHosts++
		case "review", "restart", "error":
			data.SummaryNeedsYouHosts++
		case "readonly":
			data.SummaryReadOnly++
		case "unchecked":
			data.SummaryUnchecked++
		case "disabled":
			data.SummaryDisabled++
		}
		if v.UpdateEligible {
			data.EligibleHosts = append(data.EligibleHosts, item)
		}
		if v.State == "dirty" {
			data.SkippedDirtyHosts = append(data.SkippedDirtyHosts, item)
			data.NeedsYouDirty = append(data.NeedsYouDirty, item)
		}
		if v.ArcusHasReview && v.State != "dirty" && v.State != "disabled" {
			data.NeedsYouReviewArcus = append(data.NeedsYouReviewArcus, item)
		}
		if (len(v.ServicesPending) > 0 || v.RebootRequired) && v.State != "disabled" {
			data.NeedsYouRestarts = append(data.NeedsYouRestarts, item)
		}
		needsTendUpgradeArcus := v.HasTend && v.Features.Arcus && v.ArcusSteps > 0 && !v.TendSafeArcusCapable && v.State != "disabled" && v.State != "offline" && v.State != "unchecked"
		if v.State == "reconcile" || v.State == "error" ||
			needsTendUpgradeArcus ||
			(v.HasTend && v.Features.Packages && v.TendProxmox && v.PackagesCount > 0) ||
			(v.HasTend && v.Features.Packages && !v.TendProxmox && raw.Host.AllowRemoteApply && raw.Snapshot != nil && raw.Snapshot.Reachable && !raw.Snapshot.TendSudoReady) {
			data.NeedsYouBlockers = append(data.NeedsYouBlockers, item)
		}
		// Deduplicate doctor findings against hosts whose pending arcus plan is
		// already in the Arcus review section or ready for automated Update
		// (the Arcus review row shows a Doctor chip so findings remain visible).
		hasPendingArcusHandled := v.ArcusHasReview || (v.UpdateEligible && v.Features.Arcus && v.ArcusSteps > 0)
		if v.DoctorIssues > 0 && !hasPendingArcusHandled && v.State != "disabled" && v.State != "offline" && v.State != "unchecked" {
			data.NeedsYouDoctor = append(data.NeedsYouDoctor, item)
		}

		for _, t := range raw.Host.TagList() {
			tagSet[t] = true
		}

		if q != "" {
			hay := strings.ToLower(raw.Host.Name + " " + raw.Host.Address + " " + raw.Host.SSHUser + " " + raw.Host.Tags + " " + raw.Host.DeviceName)
			if !strings.Contains(hay, q) {
				continue
			}
		}
		if tagFilter != "" {
			matched := false
			for _, t := range raw.Host.TagList() {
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
	data.AllHosts = allItems
	data.Hosts = filtered
	data.PendingAUR = fleet.DeduplicatePendingAURWithApprovals(allRaw, approvedAUR)
	for _, it := range data.PendingAUR {
		if it.NeedsManualReview() {
			data.SummaryAURNeedsReview++
			if len(it.Flags) > 0 {
				data.SummaryAURFlagged++
			}
		}
	}
	data.SummaryNeedsYou = data.SummaryAURNeedsReview + len(data.NeedsYouDirty) + len(data.NeedsYouReviewArcus) + len(data.NeedsYouRestarts) + len(data.NeedsYouBlockers) + len(data.NeedsYouDoctor)

	var selectedID int64
	if rawHost := strings.TrimSpace(r.URL.Query().Get("host")); rawHost != "" {
		if id, err := parseID(rawHost); err == nil && id > 0 {
			selectedID = id
		}
	} else if len(filtered) > 0 {
		selectedID = filtered[0].Host.ID
	}
	if selectedID > 0 {
		if hv, err := s.buildFleetHostViewData(ctx, selectedID, sess, r.URL.Query().Get("tab")); err == nil {
			data.SelectedHost = hv
		}
	}
	return data, nil
}

func (s *Server) maybeAutoRefreshStaleHosts(ctx context.Context, hosts []views.FleetHostItem) {
	if !s.fleet.Configured() {
		return
	}
	now := time.Now().UTC()
	for _, item := range hosts {
		h := item.Host
		if !h.Enabled || h.RackMode == "blueprint" || item.ActiveJob != nil {
			continue
		}
		stale := item.Snapshot == nil || item.Snapshot.CheckedAt.IsZero() || now.Sub(item.Snapshot.CheckedAt) > fleetStaleRefreshThreshold
		if !stale {
			continue
		}
		s.fleetAutoRefreshMu.Lock()
		last := s.fleetAutoRefreshAt[h.ID]
		if !last.IsZero() && now.Sub(last) < fleetAutoRefreshCooldown {
			s.fleetAutoRefreshMu.Unlock()
			continue
		}
		s.fleetAutoRefreshAt[h.ID] = now
		s.fleetAutoRefreshMu.Unlock()

		// Read-only stale refresh (never probes sudo on page load).
		_, _ = s.fleet.EnqueueRefresh(ctx, h.ID, "auto-refresh", "", false)
	}
}

func (s *Server) handleFleetPage(w http.ResponseWriter, r *http.Request) {
	data, err := s.buildFleetPageData(r)
	if err != nil {
		http.Error(w, "load fleet: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Header.Get("X-Backplane-Passive") == "" && r.URL.Query().Get("no_auto_refresh") != "1" {
		s.maybeAutoRefreshStaleHosts(r.Context(), data.AllHosts)
	}
	s.render(w, r, http.StatusOK, views.FleetPage(s.pageMeta(r, "Fleet", "fleet"), data))
}

func (s *Server) handleFleetLiveFragment(w http.ResponseWriter, r *http.Request) {
	data, err := s.buildFleetPageData(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	includeInspector := r.URL.Query().Get("skip_inspector") != "1"
	w.Header().Set("X-Fleet-Active-Count", strconv.Itoa(len(data.ActiveJobs)))
	s.render(w, r, http.StatusOK, views.FleetLiveOOBFragment(data, includeInspector))
}

func (s *Server) handleFleetHostInspector(w http.ResponseWriter, r *http.Request) {
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	tab := r.URL.Query().Get("tab")
	hv, err := s.buildFleetHostViewData(r.Context(), hostID, currentSession(r), tab)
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

	if allowApply && !s.verifyOptionalFleet2FA(w, r, sess, "/fleet") {
		return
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

	grantsMore := (allowApply && !existing.AllowRemoteApply) || (allowAutoAUR && !existing.AllowAutoApproveCleanAUR)
	if grantsMore && !s.verifyOptionalFleet2FA(w, r, sess, fmt.Sprintf("/fleet?host=%d&tab=settings", hostID)) {
		return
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
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), sess.Username, "fleet_clear_reconcile", "managed_host", host.Name, "reconcile flag cleared after fresh check", "ok")
	s.broker.Publish("fleet", fmt.Sprintf("host:%d:reconciled", hostID))
	fleetActionReply(w, r, dest, "ok", "Cleared reconcile flag on "+host.Name)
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
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	if _, err := s.fleet.EnqueueRefresh(r.Context(), hostID, sess.Username, "", host.AllowRemoteApply); err != nil {
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	fleetActionReply(w, r, dest, "ok", "Refreshing "+host.Name+"…")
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
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	fleetActionReply(w, r, dest, "ok", "Fetching dotfiles…")
}

func (s *Server) handleFleetPreviewHost(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		fleetActionReply(w, r, fmt.Sprintf("/fleet?host=%d", hostID), "err", "Invalid form submission")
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
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	fleetActionReply(w, r, dest, "ok", fmt.Sprintf("Queued %s preview #%d", action, job.ID))
}

func (s *Server) handleFleetMergePlanHost(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		fleetActionReply(w, r, fmt.Sprintf("/fleet?host=%d", hostID), "err", "Invalid form submission")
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
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	fleetActionReply(w, r, dest, "ok", fmt.Sprintf("Queued merge & plan #%d", job.ID))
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
		fleetActionReply(w, r, errDest, "err", err.Error())
		return
	}
	dest := fmt.Sprintf("/fleet?host=%d&tab=jobs", job.HostID)
	if retTo != "" {
		dest = retTo
	}
	fleetActionReply(w, r, dest, "ok", fmt.Sprintf("Queued apply job #%d from preview #%d", job.ID, previewJobID))
}

func (s *Server) handleFleetCancelJob(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	jobID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.fleet.CancelJob(r.Context(), jobID, sess.Username); err != nil {
		fleetActionReply(w, r, "/fleet", "err", err.Error())
		return
	}
	fleetActionReply(w, r, "/fleet", "ok", fmt.Sprintf("Cancelled job #%d", jobID))
}

func (s *Server) handleFleetDetachJob(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	jobID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.fleet.DetachJob(r.Context(), jobID, sess.Username); err != nil {
		fleetActionReply(w, r, "/fleet", "err", err.Error())
		return
	}
	fleetActionReply(w, r, "/fleet", "ok", fmt.Sprintf("Detached job #%d; host marked needs_reconcile", jobID))
}

func (s *Server) handleFleetBatchCheck(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	_ = r.ParseForm()
	dest := "/fleet"
	if ret := safeRelativeNext(r.FormValue("return_to")); ret != "" {
		dest = ret
	}
	ids := parseIDSlice(r.Form["host_ids"])
	if len(ids) == 0 {
		// Default to refreshing all enabled live hosts when invoked from the one-click Refresh all button.
		if hosts, err := s.store.ListManagedHosts(r.Context()); err == nil {
			for _, h := range hosts {
				if h.Enabled && h.RackMode != "blueprint" {
					ids = append(ids, h.ID)
				}
			}
		}
	}
	if len(ids) == 0 {
		fleetActionReply(w, r, dest, "err", "No enabled hosts to refresh")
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
	if queued == 0 && lastErr != "" {
		fleetActionReply(w, r, dest, "err", lastErr)
		return
	}
	fleetActionReply(w, r, dest, "ok", fmt.Sprintf("Refreshing %d host(s)…", queued))
}

func fleetActionReply(w http.ResponseWriter, r *http.Request, dest, level, msg string) {
	if r.Header.Get("HX-Request") == "true" {
		payload := map[string]any{
			"bpToast": map[string]any{
				"message": msg,
				"isError": level == "err",
			},
			"bpFleetDirty": true,
		}
		if b, err := json.Marshal(payload); err == nil {
			w.Header().Set("HX-Trigger", string(b))
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if msg == "" {
		http.Redirect(w, r, dest, http.StatusSeeOther)
		return
	}
	redirectWithMsg(w, r, dest, level, msg)
}

func fleetReturnDest(r *http.Request, hostID int64) string {
	if ret := safeRelativeNext(r.FormValue("return_to")); ret != "" {
		return ret
	}
	return fmt.Sprintf("/fleet?host=%d", hostID)
}

func (s *Server) verifyOptionalFleet2FA(w http.ResponseWriter, r *http.Request, sess store.Session, errDest string) bool {
	return !sess.Effective2FAOnFleet() || s.verify2FACode(w, r, sess, errDest, "fleet")
}

// verify2FACode checks the form's totp_code. When it returns false it has already replied.
func (s *Server) verify2FACode(w http.ResponseWriter, r *http.Request, sess store.Session, errDest, area string) bool {
	userKey := fmt.Sprintf("user:%d", sess.UserID)
	if allowed, _ := s.totpLimiter.Allow(userKey); !allowed {
		w.Header().Set("Retry-After", "300")
		fleetActionReply(w, r, errDest, "err", "Too many failed 2FA attempts. Wait a few minutes and try again.")
		return false
	}
	code := strings.TrimSpace(r.FormValue("totp_code"))
	if code == "" {
		fleetActionReply(w, r, errDest, "err", "Enter your 6-digit 2FA code to confirm this action.")
		return false
	}
	if err := s.store.VerifyUserTOTPOnly(r.Context(), sess.UserID, code, true); err != nil {
		s.recordAuditBestEffort(r.Context(), sess.Username, area+"_2fa", area, sess.Username, err.Error(), "denied")
		fleetActionReply(w, r, errDest, "err", "Invalid 2FA verification code.")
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
