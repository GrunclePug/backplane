package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) handleIPAMPage(w http.ResponseWriter, r *http.Request) {
	sites, _ := s.store.ListSites(r.Context())
	networks, err := s.store.ListNetworks(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	devices, _ := s.store.ListAllDevices(r.Context())

	var selected *store.Network
	selID, _ := strconv.ParseInt(r.URL.Query().Get("network"), 10, 64)
	for i := range networks {
		if networks[i].ID == selID {
			selected = &networks[i]
			break
		}
	}
	if selected == nil && len(networks) > 0 {
		selected = &networks[0]
	}

	var allocs []store.IPAllocation
	var notes views.AddressNotes
	if selected != nil {
		allocs, _ = s.store.ListIPAllocations(r.Context(), selected.ID)
		if notes, err = s.addressNotes(r.Context(), *selected, networks, devices); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	liveNets := s.ints.Live().ListNetworks()

	s.render(w, r, http.StatusOK, views.IPAMPage(
		s.pageMeta(r, "Networks", "ipam"),
		sites, networks, selected, allocs, notes, devices, len(liveNets),
	))
}

func (s *Server) handleCreateNetwork(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	siteID, _ := strconv.ParseInt(r.FormValue("site_id"), 10, 64)
	vlanID, _ := strconv.Atoi(r.FormValue("vlan_id"))
	netw, err := s.store.CreateNetwork(r.Context(), store.Network{
		SiteID:      siteID,
		Name:        r.FormValue("name"),
		CIDR:        r.FormValue("cidr"),
		VLANID:      vlanID,
		Gateway:     r.FormValue("gateway"),
		DNS:         r.FormValue("dns"),
		Description: r.FormValue("description"),
	})
	if err != nil {
		redirectWithMsg(w, r, "/ipam", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_network", "ipam", netw.Name, netw.CIDR, "ok")
	http.Redirect(w, r, fmt.Sprintf("/ipam?network=%d", netw.ID), http.StatusSeeOther)
}

func (s *Server) handleDeleteNetwork(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.store.DeleteNetwork(r.Context(), id); err != nil {
		redirectWithMsg(w, r, "/ipam", "err", err.Error())
		return
	}
	redirectWithMsg(w, r, "/ipam", "ok", "Network removed")
}

func (s *Server) handleNextFreeIP(w http.ResponseWriter, r *http.Request) {
	netID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ip, err := s.store.NextFreeIP(
		r.Context(),
		netID,
		s.ints.Live().ListDevices(0),
		s.ints.Live().ListClients(),
		s.ints.Live().ListGuests(0, ""),
		s.ints.Live().ListLeases(0),
		s.ints.Live().ListDNSRecords(),
	)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"ip": ip})
}

func (s *Server) handleCreateAllocation(w http.ResponseWriter, r *http.Request) {
	netID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	var devID *int64
	if rawDev := r.FormValue("device_id"); rawDev != "" {
		if id, err := strconv.ParseInt(rawDev, 10, 64); err == nil && id > 0 {
			devID = &id
		}
	}
	err = s.store.CreateIPAllocation(r.Context(), store.IPAllocation{
		NetworkID: netID,
		IP:        r.FormValue("ip"),
		Hostname:  r.FormValue("hostname"),
		MAC:       r.FormValue("mac"),
		Status:    r.FormValue("status"),
		DeviceID:  devID,
		Notes:     r.FormValue("notes"),
	})
	if err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/ipam?network=%d", netID), "err", err.Error())
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/ipam?network=%d", netID), http.StatusSeeOther)
}

func (s *Server) handleUpdateAllocation(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	existing, err := s.store.GetIPAllocation(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	var devID *int64
	if rawDev := r.FormValue("device_id"); rawDev != "" {
		if did, err := strconv.ParseInt(rawDev, 10, 64); err == nil && did > 0 {
			devID = &did
		}
	}
	err = s.store.UpdateIPAllocation(r.Context(), store.IPAllocation{
		ID:       id,
		Hostname: r.FormValue("hostname"),
		MAC:      r.FormValue("mac"),
		Status:   r.FormValue("status"),
		DeviceID: devID,
		Notes:    r.FormValue("notes"),
	})
	target := fmt.Sprintf("/ipam?network=%d", existing.NetworkID)
	if err != nil {
		redirectWithMsg(w, r, target, "err", err.Error())
		return
	}
	redirectWithMsg(w, r, target, "ok", "Saved "+existing.IP)
}

func (s *Server) handleClearIPConflict(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	existing, err := s.store.GetIPAllocation(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	target := fmt.Sprintf("/ipam?network=%d", existing.NetworkID)
	if err := s.store.ClearIPConflict(r.Context(), id); err != nil {
		redirectWithMsg(w, r, target, "err", err.Error())
		return
	}
	redirectWithMsg(w, r, target, "ok", "Warning cleared for "+existing.IP)
}

func (s *Server) handleDeleteAllocation(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	target := "/ipam"
	if netID, err := parseID(r.URL.Query().Get("network")); err == nil && netID > 0 {
		target = "/ipam?network=" + url.QueryEscape(strconv.FormatInt(netID, 10))
	}
	if err := s.store.DeleteIPAllocation(r.Context(), id); err != nil {
		redirectWithMsg(w, r, target, "err", err.Error())
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) handleReconcileIPAM(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.ReconcileIPAM(
		r.Context(),
		s.ints.Live().ListDevices(0),
		s.ints.Live().ListClients(),
		s.ints.Live().ListGuests(0, ""),
	)
	if err != nil {
		redirectWithMsg(w, r, "/ipam", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "reconcile_ipam", "ipam", "all", fmt.Sprintf("%d addresses reconciled", n), "ok")
	redirectWithMsg(w, r, "/ipam", "ok", fmt.Sprintf("Saved %d %s from the devices on the network", n, views.Verb(n, "address", "addresses")))
}

func (s *Server) handleSyncIPAMNetworks(w http.ResponseWriter, r *http.Request) {
	liveNets := s.ints.Live().ListNetworks()
	if len(liveNets) == 0 {
		redirectWithMsg(w, r, "/ipam", "err", "No integration has reported a network yet")
		return
	}
	created, updated, err := s.store.SyncLiveNetworks(r.Context(), liveNets)
	if err != nil {
		redirectWithMsg(w, r, "/ipam", "err", err.Error())
		return
	}
	detail := fmt.Sprintf("created=%d updated=%d", created, updated)
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "sync_ipam_networks", "ipam", "controller", detail, "ok")
	redirectWithMsg(w, r, "/ipam", "ok", fmt.Sprintf("Networks added: %d. Updated: %d.", created, updated))
}
