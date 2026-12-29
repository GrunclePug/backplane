package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// homeAsks loads what buildHome needs for the decisions, and nothing that only the page shows.
func (s *Server) homeAsks(ctx context.Context) (in homeInput, err error) {
	in.now, in.systems = time.Now(), s.ints.Systems()
	if in.hosts, err = s.store.ListManagedHostsWithStatus(ctx); err != nil {
		return in, err
	}
	in.guests = map[int64]store.LiveGuest{}
	for _, h := range in.hosts {
		if g := s.liveGuest(h.Host); g != nil {
			in.guests[h.Host.ID] = *g
		}
	}
	if in.actions, err = s.store.ListLatestActions(ctx); err != nil {
		return in, err
	}
	if in.approved, err = s.store.ListApprovedAURCommits(ctx); err != nil {
		return in, err
	}
	if in.runs, err = s.store.ListHostRuns(ctx); err != nil {
		return in, err
	}
	in.incidents, err = s.store.ListOpenIncidents(ctx)
	return in, err
}

// loadHome reads everything that homeInput holds.
func (s *Server) loadHome(ctx context.Context) (homeInput, error) {
	live := s.fleet.LiveStages()
	in, err := s.homeAsks(ctx)
	if err != nil {
		return in, err
	}
	in.live, in.next = live, s.fleet.NextUpdate(in.now)
	return in, nil
}

func (s *Server) homeData(ctx context.Context, sess store.Session) (views.HomeData, error) {
	in, err := s.loadHome(ctx)
	if err != nil {
		return views.HomeData{}, err
	}
	room := homeRoom{hosts: in.hosts, systems: in.systems}
	if room.racks, err = s.store.ListRacks(ctx); err != nil {
		return views.HomeData{}, err
	}
	if room.devices, err = s.store.ListAllDevices(ctx); err != nil {
		return views.HomeData{}, err
	}
	room.live = s.ints.Live().LoadRackLiveState(room.devices, nil)
	data := buildHome(in)
	placeHome(&data, room)
	data.CanChange = s.fleet.Configured() && s.cfg.FleetMutationTransportAllowed()
	data.NeedCode = sess.Effective2FAOnFleet()
	switch {
	case !s.fleet.Configured():
		data.Setup = "Backplane can't reach any machine yet: set BACKPLANE_SSH_KEY_PATH."
	case !s.cfg.FleetMutationTransportAllowed():
		data.Setup = "Backplane only looks at your machines. To add or update machines, serve it over HTTPS and set BACKPLANE_SECURE_COOKIES=true."
	case s.cfg.InsecureLocalFleet:
		data.Setup = "BACKPLANE_INSECURE_LOCAL_FLEET is on, so machines can be changed without HTTPS. Only use it for development."
	}
	return data, nil
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	data, err := s.homeData(r.Context(), currentSession(r))
	if err != nil {
		http.Error(w, "load home: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.HomePage(s.pageMetaWaiting(r, "Home", "home", waiting(data)), data))
}

func (s *Server) handleHomeFragment(w http.ResponseWriter, r *http.Request) {
	data, err := s.homeData(r.Context(), currentSession(r))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.HomeLive(data))
}

func (s *Server) handleMachine(w http.ResponseWriter, r *http.Request) {
	if data, ok := s.machineData(w, r); ok {
		s.render(w, r, http.StatusOK, views.MachinePage(s.pageMeta(r, data.Host.Name, "home"), data))
	}
}

func (s *Server) handleMachineFragment(w http.ResponseWriter, r *http.Request) {
	if data, ok := s.machineData(w, r); ok {
		s.render(w, r, http.StatusOK, views.FleetHostInspector(data))
	}
}

// machineData loads the machine in the path. When it returns false it has already replied.
func (s *Server) machineData(w http.ResponseWriter, r *http.Request) (views.FleetHostViewData, bool) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return views.FleetHostViewData{}, false
	}
	data, err := s.buildFleetHostViewData(r.Context(), id, currentSession(r), r.URL.Query().Get("tab"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		http.NotFound(w, r)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		return *data, true
	}
	return views.FleetHostViewData{}, false
}

// handleHomeRefresh checks every machine and asks every system for updates, without changing anything
// on them. A machine where something runs already is left alone.
func (s *Server) handleHomeRefresh(w http.ResponseWriter, r *http.Request) {
	hosts, err := s.store.ListManagedHostsWithStatus(r.Context())
	if err != nil {
		fleetActionReply(w, r, "/", "err", "Couldn't load the machines: "+err.Error())
		return
	}
	var failed error
	for _, h := range hosts {
		if !h.Host.Enabled || h.Host.RackMode == "blueprint" || h.Occupied() {
			continue
		}
		if _, err := s.fleet.EnqueueRefresh(r.Context(), h.Host.ID, currentSession(r).Username, h.Host.AllowRemoteApply); err != nil {
			failed = err
		}
	}
	var wg sync.WaitGroup
	asked := map[int64]bool{}
	for _, sys := range s.ints.Systems() {
		if id := sys.IntegrationID; !asked[id] {
			asked[id] = true
			wg.Go(func() { s.ints.CheckUpdates(id) })
		}
	}
	wg.Wait()
	if failed != nil {
		fleetActionReply(w, r, "/", "err", "Couldn't check every machine: "+failed.Error())
		return
	}
	fleetActionReply(w, r, "/", "ok", "") // the page shows what came of it
}

// handleFleetUpdate updates machines at a click. It works out for itself what can run on each of
// them, so an outdated page can't ask for the wrong thing.
func (s *Server) handleFleetUpdate(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	if err := r.ParseForm(); err != nil {
		fleetActionReply(w, r, "/", "err", "Invalid form submission")
		return
	}
	hostIDs := parseIDSlice(r.Form["host_ids"])
	if len(hostIDs) == 0 {
		fleetActionReply(w, r, "/", "err", "No machine was chosen")
		return
	}
	if !s.fleet.Configured() {
		fleetActionReply(w, r, "/", "err", fleet.ErrFleetNotConfigured.Error())
		return
	}
	if !s.cfg.FleetMutationTransportAllowed() {
		http.Error(w, fleet.ErrInsecureTransport.Error(), http.StatusForbidden)
		return
	}
	hosts, err := s.store.ListManagedHostsWithStatus(r.Context())
	if err != nil {
		fleetActionReply(w, r, "/", "err", "Couldn't load the machines: "+err.Error())
		return
	}
	approved, err := s.store.ListApprovedAURCommits(r.Context())
	if err != nil {
		fleetActionReply(w, r, "/", "err", "Couldn't load the approvals: "+err.Error())
		return
	}
	byID := make(map[int64]store.ManagedHostWithStatus, len(hosts))
	for _, h := range hosts {
		byID[h.Host.ID] = h
	}
	var targets []fleet.FleetUpdateTarget
	var left []string
	for _, id := range hostIDs {
		h, ok := byID[id]
		if !ok {
			left = append(left, fmt.Sprintf("machine %d is gone", id))
			continue
		}
		v := fleet.EvaluateHost(h, approved, nil)
		noUpdateWhileDown(&v, s.liveGuest(h.Host))
		if form := v.Form(h.Host); form != "" && r.FormValue("safe") != "" {
			left = append(left, h.Host.Name+": it's a "+form)
			continue
		}
		if v.UpdateMode == "" {
			left = append(left, h.Host.Name+": "+v.UpdateBlocked)
			continue
		}
		targets = append(targets, fleet.FleetUpdateTarget{HostID: id, Mode: v.UpdateMode, DotRev: v.PinnedDotRev})
	}
	if len(targets) == 0 {
		fleetActionReply(w, r, "/", "err", "Can't update now. "+strings.Join(left, "; "))
		return
	}
	if !s.verifyOptionalFleet2FA(w, r, sess, "/") {
		return
	}
	_, jobs, skipped, err := s.fleet.EnqueueFleetUpdate(r.Context(), targets, sess.Username, sess.TokenHash)
	if err != nil {
		if fleetErrStatus(err) == http.StatusForbidden {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		fleetActionReply(w, r, "/", "err", err.Error())
		return
	}
	names := make([]string, len(jobs))
	for i, j := range jobs {
		names[i] = j.HostName
	}
	msg := "Updating " + views.List(names)
	if left = append(left, skipped...); len(left) > 0 {
		msg += ". Left out: " + strings.Join(left, "; ")
	}
	fleetActionReply(w, r, "/", "ok", msg)
}

// nightlySwitch is something that a machine does at night if its owner has allowed it.
type nightlySwitch struct {
	set           func(ctx context.Context, hostID int64, on bool) error
	action        string // in the audit log
	turnedOn, off string // what happens from now on, after the name of the machine
	// never says why Backplane never does it to this machine.
	never func(v fleet.HostVerdict, h store.ManagedHost) string
}

func neverUpdates(v fleet.HostVerdict, _ store.ManagedHost) string {
	if byHand(v) {
		return "it runs Proxmox VE, which is updated by hand"
	}
	return ""
}

func (s *Server) handleFleetNightly(w http.ResponseWriter, r *http.Request) {
	s.switchNightly(w, r, nightlySwitch{s.store.SetHostAutoUpdate, "fleet_nightly", "updates itself every night from now on", "waits for a click again", neverUpdates})
}

func (s *Server) handleFleetRestarts(w http.ResponseWriter, r *http.Request) {
	s.switchNightly(w, r, nightlySwitch{s.store.SetHostAutoRestart, "fleet_restarts", "restarts at night when an update needs it", "isn't restarted at night any more", fleet.HostVerdict.NeverRestarts})
}

// switchNightly turns something a machine does at night on or off. Only turning it on allows Backplane
// to do more, so only that needs HTTPS and a 2FA code.
func (s *Server) switchNightly(w http.ResponseWriter, r *http.Request, sw nightlySwitch) {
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
	on := r.FormValue("on") == "1"
	if on {
		if !s.cfg.FleetMutationTransportAllowed() {
			http.Error(w, fleet.ErrInsecureTransport.Error(), http.StatusForbidden)
			return
		}
		if !host.AllowRemoteApply {
			fleetActionReply(w, r, "/", "err", "Allow remote apply for "+host.Name+" first")
			return
		}
		h := store.ManagedHostWithStatus{Host: host}
		if snap, err := s.store.GetManagedHostSnapshot(r.Context(), hostID); err == nil {
			h.Snapshot = &snap
		}
		// Nothing would ever run, and every night would end in an incident about it.
		if why := sw.never(fleet.EvaluateHost(h, nil, nil), host); why != "" {
			fleetActionReply(w, r, "/", "err", "Not for "+host.Name+": "+why)
			return
		}
		if !s.verifyOptionalFleet2FA(w, r, sess, "/") {
			return
		}
	}
	if err := sw.set(r.Context(), hostID, on); err != nil {
		fleetActionReply(w, r, "/", "err", err.Error())
		return
	}
	action, msg := sw.action+"_off", host.Name+" "+sw.off
	if on {
		action, msg = sw.action+"_on", host.Name+" "+sw.turnedOn
	}
	s.recordAuditBestEffort(r.Context(), sess.Username, action, "managed_host", host.Name, "", "ok")
	s.broker.Publish("fleet", fmt.Sprintf("host:%d:nightly", hostID))
	fleetActionReply(w, r, "/", "ok", msg)
}
