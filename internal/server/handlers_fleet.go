package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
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
	var latestPreview *store.FleetJob
	var latestPreviewPlan *fleet.ArcusPreview
	var latestResiduals []string
	seenLatestTendRun := false

	for i := range recentJobs {
		j := recentJobs[i]
		if latestPreview == nil && !store.IsTokenActor(j.Actor) && (j.Kind == "preview" || j.Kind == "merge_plan") && j.Status == "succeeded" && j.ConsumedAt == nil && j.PlanJSON != "" &&
			j.HostConfigVersion == host.ConfigVersion && j.HostMutationSeq == host.MutationSeq {
			if parsed, pErr := fleet.ParseArcusPreview(j.PlanJSON); pErr == nil {
				jc := j
				latestPreview = &jc
				latestPreviewPlan = &parsed
			}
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
	guests, err := s.linkableGuests(ctx, host.ID)
	if err != nil {
		return nil, err
	}
	guest, err := s.machineGuest(ctx, host)
	if err != nil {
		return nil, err
	}
	approvedAUR, _ := s.store.ListApprovedAURCommits(ctx)

	item := store.ManagedHostWithStatus{
		Host:          host,
		Snapshot:      snapPtr,
		LatestPreview: latestPreview,
	}
	item.SetActiveJob(recentJobs)
	verdict := fleet.EvaluateHost(item, approvedAUR, s.fleet.LiveStageForHost(host.ID))
	noUpdateWhileDown(&verdict, s.liveGuest(host))
	containers, dockerProblem := s.machineContainers(host)

	return &views.FleetHostViewData{
		Host:                host,
		Snapshot:            snapPtr,
		Status:              statusPtr,
		TendCheck:           tendCheckPtr,
		Verdict:             verdict,
		ActiveJob:           item.ActiveJob,
		LatestPreview:       latestPreview,
		LatestPreviewPlan:   latestPreviewPlan,
		RecentJobs:          recentJobs,
		LatestRunResiduals:  latestResiduals,
		DotIncomingLog:      verdict.DotIncomingLog,
		Guest:               guest,
		LinkableDevices:     linkable,
		LinkableGuests:      guests,
		ApplySSHCommand:     applySSH,
		DoctorFixSSHCommand: fleet.BuildDoctorFixSSHCommand(host),
		DirtyDotSSHCommand:  verdict.DirtySSHCommand,
		Containers:          containers,
		DockerProblem:       dockerProblem,
		FleetConfigured:     s.fleet.Configured(),
		TransportAllowed:    s.cfg.FleetMutationTransportAllowed(),
		Require2FAOnFleet:   sess.Effective2FAOnFleet(),
		ActiveSubTab:        subTab,
	}, nil
}

// machineGuest looks up the virtual machine that a machine is linked to, if it is.
func (s *Server) machineGuest(ctx context.Context, h store.ManagedHost) (*views.MachineGuest, error) {
	if h.Guest == nil {
		return nil, nil
	}
	it, err := s.store.GetIntegration(ctx, h.Guest.IntegrationID)
	if err != nil {
		return nil, fmt.Errorf("load integration of %s: %w", h.Name, err)
	}
	g := &views.MachineGuest{Ref: *h.Guest, Integration: it, Live: s.liveGuest(h)}
	snap, _ := s.ints.Live().Snapshot(it.ID)
	g.Answered = !snap.LastSuccessAt.IsZero()
	return g, nil
}

// liveGuest is the virtual machine that a machine is linked to, or nil if it isn't listed.
func (s *Server) liveGuest(h store.ManagedHost) *store.LiveGuest {
	if h.Guest == nil {
		return nil
	}
	if g, ok := s.ints.Live().FindGuest(h.Guest.IntegrationID, "", h.Guest.VMID); ok {
		return &g
	}
	return nil
}

// noUpdateWhileDown takes back the update of a machine whose virtual machine is known not to run.
// The last check of the machine may not know that yet.
func noUpdateWhileDown(v *fleet.HostVerdict, g *store.LiveGuest) {
	if down := views.GuestDown(g); down != "" {
		v.UpdateMode, v.UpdateBlocked = "", "it's "+down
	}
}

// linkableGuests lists the virtual machines and containers that no other machine is linked to.
func (s *Server) linkableGuests(ctx context.Context, hostID int64) ([]store.LiveGuest, error) {
	hosts, err := s.store.ListManagedHosts(ctx)
	if err != nil {
		return nil, err
	}
	taken := map[store.GuestRef]bool{}
	for _, h := range hosts {
		if h.Guest != nil && h.ID != hostID {
			taken[*h.Guest] = true
		}
	}
	guests := slices.DeleteFunc(s.ints.Live().ListGuests(0, ""), func(g store.LiveGuest) bool { return taken[g.Ref()] })
	slices.SortStableFunc(guests, func(a, b store.LiveGuest) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return guests, nil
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
	item := store.ManagedHostWithStatus{Host: host, Snapshot: snapPtr}
	if jobs, err := s.store.ListFleetJobs(ctx, host.ID, 5); err == nil {
		item.SetActiveJob(jobs)
	}
	approvedAUR, _ := s.store.ListApprovedAURCommits(ctx)
	verdict := fleet.EvaluateHost(item, approvedAUR, s.fleet.LiveStageForHost(host.ID))
	return &views.FleetRackSummaryData{
		Host:     host,
		Snapshot: snapPtr,
		Verdict:  verdict,
	}, nil
}

// checkNow looks at a machine whose settings changed what Backplane has to know about it, which
// includes the sudo rules that routine checks don't test.
func (s *Server) checkNow(r *http.Request, h store.ManagedHost) {
	if !s.fleet.Configured() || !h.Enabled {
		return
	}
	if _, err := s.fleet.EnqueueRefresh(r.Context(), h.ID, currentSession(r).Username, h.AllowRemoteApply); err != nil {
		s.logger.Warn("check machine after a settings change", "host", h.Name, "err", err)
	}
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
		redirectWithMsg(w, r, machineURL(hostID), "err", "Invalid form submission")
		return
	}

	port := existing.SSHPort
	if rawPort := strings.TrimSpace(r.FormValue("ssh_port")); rawPort != "" {
		p, err := strconv.Atoi(rawPort)
		if err != nil {
			redirectWithMsg(w, r, machineURL(hostID), "err", "The SSH port has to be a number from 1 to 65535")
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

	link := existing
	if r.Form.Has("runs_on") && !views.ParseRunsOn(r.FormValue("runs_on"), &link) {
		redirectWithMsg(w, r, machineURL(hostID)+"?tab=settings", "err", "Choose again what this machine runs on")
		return
	}
	// One that is linked already may be missing from the live data for a while.
	if g := link.Guest; g != nil && (existing.Guest == nil || *existing.Guest != *g) && s.liveGuest(link) == nil {
		redirectWithMsg(w, r, machineURL(hostID)+"?tab=settings", "err", "Proxmox VE doesn't list this virtual machine right now")
		return
	}

	grantsMore := (allowApply && !existing.AllowRemoteApply) || (allowAutoAUR && !existing.AllowAutoApproveCleanAUR)
	if grantsMore && !s.verifyOptionalFleet2FA(w, r, sess, machineURL(hostID)+"?tab=settings") {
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
		DeviceID:                 link.DeviceID,
		Guest:                    link.Guest,
	})
	if err != nil {
		redirectWithMsg(w, r, machineURL(hostID)+"?tab=settings", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), sess.Username, "fleet_update_host", "managed_host", updated.Name, fmt.Sprintf("%s@%s:%d allow_apply=%v allow_auto_approve_clean_aur=%v", updated.SSHUser, updated.Address, updated.SSHPort, updated.AllowRemoteApply, updated.AllowAutoApproveCleanAUR), "ok")
	s.broker.Publish("fleet", fmt.Sprintf("host:%d:updated", updated.ID))
	s.broker.Publish("live", fmt.Sprintf("host:%d:updated", updated.ID)) // its containers may have another name or place now
	if targetChanged || updated.Enabled && !existing.Enabled || updated.AllowRemoteApply && !existing.AllowRemoteApply {
		s.checkNow(r, updated)
	}
	okMsg := "Saved host " + updated.Name
	if targetChanged {
		okMsg += " (SSH target changed: snapshot cleared and remote apply reset to plan-only until re-verified)"
	}
	redirectWithMsg(w, r, machineURL(updated.ID)+"?tab=settings", "ok", okMsg)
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
		redirectWithMsg(w, r, machineURL(hostID)+"?tab=settings", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), sess.Username, "fleet_delete_host", "managed_host", host.Name, host.Address, "ok")
	s.broker.Publish("fleet", fmt.Sprintf("host:%d:deleted", hostID))
	redirectWithMsg(w, r, "/", "ok", "Removed "+host.Name)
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
	fleetActionReply(w, r, dest, "ok", host.Name+" is settled")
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
	if _, err := s.fleet.EnqueueRefresh(r.Context(), hostID, sess.Username, host.AllowRemoteApply); err != nil {
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	fleetActionReply(w, r, dest, "ok", "Checking "+host.Name)
}

func (s *Server) handleFleetPreviewHost(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	hostID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		fleetActionReply(w, r, machineURL(hostID), "err", "Invalid form submission")
		return
	}
	dest := fleetReturnDest(r, hostID)
	action := strings.TrimSpace(r.FormValue("action"))
	if action == "" {
		action = "apply"
	}
	target := strings.TrimSpace(r.FormValue("target"))
	force := r.FormValue("force") == "1"
	job, err := s.fleet.EnqueuePreview(r.Context(), hostID, sess.Username, action, target, force)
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
		fleetActionReply(w, r, machineURL(hostID), "err", "Invalid form submission")
		return
	}
	dest := fleetReturnDest(r, hostID)
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}
	pinnedSHA := strings.TrimSpace(r.FormValue("pinned_sha"))
	job, err := s.fleet.EnqueueMergePlan(r.Context(), hostID, sess.Username, sess.TokenHash, pinnedSHA)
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
	errDest := "/"
	if retTo != "" {
		errDest = retTo
	}
	if !s.verifyOptionalFleet2FA(w, r, sess, errDest) {
		return
	}
	job, err := s.fleet.EnqueueApplyPreview(r.Context(), previewJobID, sess.Username, sess.TokenHash)
	if err != nil {
		if fleetErrStatus(err) == http.StatusForbidden {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		fleetActionReply(w, r, errDest, "err", err.Error())
		return
	}
	dest := machineURL(job.HostID) + "?tab=jobs"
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
	dest := cmp.Or(safeRelativeNext(r.FormValue("return_to")), "/")
	if err := s.fleet.CancelJob(r.Context(), jobID, sess.Username); err != nil {
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	fleetActionReply(w, r, dest, "ok", "Cancelled")
}

func (s *Server) handleFleetDetachJob(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	jobID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dest := cmp.Or(safeRelativeNext(r.FormValue("return_to")), "/")
	if err := s.fleet.DetachJob(r.Context(), jobID, sess.Username); err != nil {
		fleetActionReply(w, r, dest, "err", err.Error())
		return
	}
	fleetActionReply(w, r, dest, "ok", "Let go of it. Backplane leaves the machine alone until a check has shown how it ended.")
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
			w.Header().Set("HX-Trigger", asciiJSON(b))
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

// asciiJSON escapes every other character, because browsers read a header one byte at a time.
func asciiJSON(b []byte) string {
	var out strings.Builder
	for _, c := range utf16.Encode([]rune(string(b))) {
		if c < utf8.RuneSelf {
			out.WriteByte(byte(c))
		} else {
			fmt.Fprintf(&out, `\u%04x`, c)
		}
	}
	return out.String()
}

func fleetReturnDest(r *http.Request, hostID int64) string {
	if ret := safeRelativeNext(r.FormValue("return_to")); ret != "" {
		return ret
	}
	return machineURL(hostID)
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
