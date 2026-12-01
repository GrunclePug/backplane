package server

import (
	"fmt"
	"net/http"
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
	if selected != nil {
		allocs, _ = s.store.ListIPAllocations(r.Context(), selected.ID)
	}

	s.render(w, r, http.StatusOK, views.IPAMPage(
		s.pageMeta(r, "IPAM & VLANs", "ipam"),
		sites, networks, selected, allocs, devices,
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
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "create_network", "ipam", netw.Name, netw.CIDR, "ok")
	http.Redirect(w, r, fmt.Sprintf("/ipam?network=%d", netw.ID), http.StatusSeeOther)
}

func (s *Server) handleDeleteNetwork(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = s.store.DeleteNetwork(r.Context(), id)
	redirectWithMsg(w, r, "/ipam", "ok", "Subnet deleted")
}

func (s *Server) handleUpsertAllocation(w http.ResponseWriter, r *http.Request) {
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
	err = s.store.UpsertIPAllocation(r.Context(), store.IPAllocation{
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

func (s *Server) handleDeleteAllocation(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = s.store.DeleteIPAllocation(r.Context(), id)
	target := "/ipam"
	if netQ := r.URL.Query().Get("network"); netQ != "" {
		target = "/ipam?network=" + netQ
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) handleReconcileIPAM(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.ReconcileIPAM(r.Context())
	if err != nil {
		redirectWithMsg(w, r, "/ipam", "err", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "reconcile_ipam", "ipam", "all", fmt.Sprintf("%d addresses reconciled", n), "ok")
	redirectWithMsg(w, r, "/ipam", "ok", fmt.Sprintf("Reconciled %d IP entries from live inventory", n))
}
