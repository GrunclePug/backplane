package server

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) handleIntegrationsPage(w http.ResponseWriter, r *http.Request) {
	sites, _ := s.store.ListSites(r.Context())
	racks, _ := s.store.ListRacks(r.Context())
	ints, err := s.store.ListIntegrations(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	liveDevs, _ := s.store.ListLiveDevices(r.Context(), 0)
	clients, _ := s.store.ListLiveClients(r.Context())

	s.render(w, r, http.StatusOK, views.IntegrationsPage(
		s.pageMeta(r, "Integrations", "integrations"),
		sites, racks, ints, liveDevs, clients,
	))
}

func (s *Server) handleCreateIntegration(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	siteID, _ := strconv.ParseInt(r.FormValue("site_id"), 10, 64)
	pollSec, _ := strconv.Atoi(r.FormValue("poll_interval_sec"))

	it, err := s.store.CreateIntegration(r.Context(), store.Integration{
		SiteID:          siteID,
		Name:            r.FormValue("name"),
		Kind:            r.FormValue("kind"),
		BaseURL:         r.FormValue("base_url"),
		SiteRef:         r.FormValue("site_ref"),
		Username:        r.FormValue("username"),
		APIKey:          r.FormValue("api_key"),
		InsecureTLS:     r.FormValue("insecure_tls") == "1",
		Enabled:         true,
		PollIntervalSec: pollSec,
	})
	if err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "create_integration", it.Kind, it.Name, it.BaseURL, "ok")

	if err := s.ints.SyncOne(r.Context(), it); err != nil {
		redirectWithMsg(w, r, "/integrations", "err", fmt.Sprintf("Saved %s, initial sync failed: %v", it.Name, err))
		return
	}
	redirectWithMsg(w, r, "/integrations", "ok", "Connected and synced "+it.Name)
}

func (s *Server) handleSyncAllIntegrations(w http.ResponseWriter, r *http.Request) {
	s.ints.SyncAll(r.Context(), true)
	redirectWithMsg(w, r, "/integrations", "ok", "Synced all enabled integrations")
}

func (s *Server) handleSyncOneIntegration(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	it, err := s.store.GetIntegration(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.ints.SyncOne(r.Context(), it); err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}
	redirectWithMsg(w, r, "/integrations", "ok", "Synced "+it.Name)
}

func (s *Server) handleDeleteIntegration(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	it, _ := s.store.GetIntegration(r.Context(), id)
	if err := s.store.DeleteIntegration(r.Context(), id); err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "delete_integration", it.Kind, it.Name, "", "ok")
	redirectWithMsg(w, r, "/integrations", "ok", "Deleted "+it.Name)
}

func (s *Server) handleMountLiveDevice(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	intID, _ := strconv.ParseInt(r.FormValue("integration_id"), 10, 64)
	rackID, _ := strconv.ParseInt(r.FormValue("rack_id"), 10, 64)
	extID := r.FormValue("external_id")

	liveDevs, err := s.store.ListLiveDevices(r.Context(), intID)
	if err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}
	var target *store.LiveDevice
	for i := range liveDevs {
		if liveDevs[i].ExternalID == extID {
			target = &liveDevs[i]
			break
		}
	}
	if target == nil {
		redirectWithMsg(w, r, "/integrations", "err", "live device not found")
		return
	}

	uHeight := 1
	category := "switch"
	faceStyle := "unifi_silver"
	mfr := "Ubiquiti"
	switch target.Kind {
	case "proxmox_node":
		uHeight = 2
		category = "server"
		faceStyle = "server_dark"
		mfr = "Proxmox"
	case "truenas_host":
		uHeight = 4
		category = "nas"
		faceStyle = "server_dark"
		mfr = "TrueNAS"
	}

	uPos, err := s.store.FindFreeSlot(r.Context(), rackID, uHeight, "front")
	if err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}

	var ports []store.TemplatePort
	if livePorts, err := s.store.ListLivePortsForDevice(r.Context(), intID, extID); err == nil {
		for i := 1; i <= len(livePorts); i++ {
			if lp, ok := livePorts[i]; ok {
				kind := "rj45"
				if lp.Connector == "SFP+" || lp.Connector == "SFP" {
					kind = "sfp_plus"
				}
				ports = append(ports, store.TemplatePort{
					Idx:  lp.PortIdx,
					Name: lp.Name,
					Kind: kind,
					PoE:  lp.PoEEnabled,
				})
			}
		}
	}

	dev, err := s.store.CreateDevice(r.Context(), store.Device{
		RackID:        rackID,
		Name:          target.Name,
		Manufacturer:  mfr,
		Model:         target.Model,
		Category:      category,
		UPosition:     uPos,
		UHeight:       uHeight,
		Face:          "front",
		FaceStyle:     faceStyle,
		MgmtIP:        target.IP,
		MAC:           target.MAC,
		IntegrationID: &intID,
		ExternalID:    extID,
	}, ports)
	if err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "mount_live_device", "device", dev.Name, fmt.Sprintf("rack:%d U%d", rackID, uPos), "ok")
	http.Redirect(w, r, fmt.Sprintf("/racks/%d", rackID), http.StatusSeeOther)
}
