package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func isHTMX(r *http.Request) bool {
	return r.Header.Get("HX-Request") == "true"
}

func triggerRackDirty(w http.ResponseWriter) {
	w.Header().Set("HX-Trigger", `{"bpRackDirty":true}`)
}

func (s *Server) renderRackOverviewHTMX(w http.ResponseWriter, r *http.Request, rackID int64, viewFace, tab, okMsg, errMsg string, dirty bool) {
	data, err := s.loadRackViewData(r.Context(), rackID, viewFace, false, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if tab == "cables" {
		data.OverviewTab = "cables"
	} else {
		data.OverviewTab = "overview"
	}
	data.ActionResult = okMsg
	data.ActionError = errMsg
	if dirty {
		triggerRackDirty(w)
	}
	s.render(w, r, http.StatusOK, views.RackOverviewInspector(data))
}

func (s *Server) handleCreateSite(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	st, err := s.store.CreateSite(r.Context(), r.FormValue("name"), "", r.FormValue("description"))
	if err != nil {
		redirectWithMsg(w, r, "/racks", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_site", "site", st.Name, "", "ok")
	redirectWithMsg(w, r, "/racks", "ok", "Added "+st.Name)
}

func (s *Server) handleRacksIndex(w http.ResponseWriter, r *http.Request) {
	sites, err := s.store.ListSites(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	racks, err := s.store.ListRacks(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	items := make([]views.RackCardItem, 0, len(racks))
	for _, rk := range racks {
		devs, _ := s.store.ListRackDevices(r.Context(), rk.ID)
		cables, _ := s.store.ListRackCables(r.Context(), rk.ID)
		var live store.RackLiveState
		if !rk.IsBlueprint() {
			probesByDev, _ := s.store.ListProbesByRack(r.Context(), rk.ID)
			live = s.ints.Live().LoadRackLiveState(devs, probesByDev)
		}
		items = append(items, views.RackCardItem{
			Rack:    rk,
			Devices: devs,
			Summary: store.SummarizeRack(rk, devs, cables, live.Devices),
		})
	}
	s.render(w, r, http.StatusOK, views.RacksIndexPage(s.pageMeta(r, "Racks", "racks"), sites, items))
}

func (s *Server) handleCreateRack(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	siteID, _ := strconv.ParseInt(r.FormValue("site_id"), 10, 64)
	uHeight, _ := strconv.Atoi(r.FormValue("u_height"))
	depthMM, _ := strconv.Atoi(r.FormValue("depth_mm"))
	powerW, _ := strconv.Atoi(r.FormValue("power_budget_w"))
	weightLimit, _ := strconv.ParseFloat(r.FormValue("weight_limit_kg"), 64)

	rk, err := s.store.CreateRack(r.Context(), store.Rack{
		SiteID:        siteID,
		Name:          r.FormValue("name"),
		Location:      r.FormValue("location"),
		UHeight:       uHeight,
		DepthMM:       depthMM,
		PowerBudgetW:  powerW,
		WeightLimitKG: weightLimit,
		Numbering:     r.FormValue("numbering"),
		Mode:          store.NormalizeRackMode(r.FormValue("mode")),
		Notes:         r.FormValue("notes"),
	})
	if err != nil {
		redirectWithMsg(w, r, "/racks", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_rack", "rack", rk.Name, fmt.Sprintf("%dU %s", rk.UHeight, rk.Mode), "ok")
	http.Redirect(w, r, fmt.Sprintf("/racks/%d", rk.ID), http.StatusSeeOther)
}

func (s *Server) handleUpdateRack(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rk, err := s.store.GetRack(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	prevMode := rk.Mode
	rk.Name = r.FormValue("name")
	rk.Location = r.FormValue("location")
	rk.Notes = r.FormValue("notes")
	if v, err := strconv.Atoi(r.FormValue("u_height")); err == nil && v > 0 {
		rk.UHeight = v
	}
	if v, err := strconv.Atoi(r.FormValue("depth_mm")); err == nil && v > 0 {
		rk.DepthMM = v
	}
	if v, err := strconv.Atoi(r.FormValue("power_budget_w")); err == nil && v >= 0 {
		rk.PowerBudgetW = v
	}
	if v, err := strconv.ParseFloat(r.FormValue("weight_limit_kg"), 64); err == nil && v >= 0 {
		rk.WeightLimitKG = v
	}
	if num := r.FormValue("numbering"); num == "bottom_up" || num == "top_down" {
		rk.Numbering = num
	}
	if m := strings.TrimSpace(r.FormValue("mode")); m == "live" || m == "blueprint" {
		rk.Mode = m
	}

	face := normalizeFaceParam(r.FormValue("face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", id, url.QueryEscape(face))
	if err := s.store.UpdateRack(r.Context(), rk); err != nil {
		if isHTMX(r) {
			data, _ := s.loadRackViewData(r.Context(), id, face, false, false)
			s.render(w, r, http.StatusOK, views.RackSettingsFragment(views.RackSettingsData{
				Rack:        data.Rack,
				Summary:     data.Summary,
				Face:        face,
				ActionError: err.Error(),
			}))
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "update_rack", "rack", rk.Name, fmt.Sprintf("%dU %s %s", rk.UHeight, rk.Numbering, rk.Mode), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", id))
	if isHTMX(r) {
		// If mode changed, reload the studio shell cleanly so SSE & telemetry mode switch immediately.
		if prevMode != rk.Mode {
			w.Header().Set("HX-Redirect", targetURL)
			w.WriteHeader(http.StatusOK)
			return
		}
		data, _ := s.loadRackViewData(r.Context(), id, face, false, false)
		triggerRackDirty(w)
		s.render(w, r, http.StatusOK, views.RackSettingsFragment(views.RackSettingsData{
			Rack:         data.Rack,
			Summary:      data.Summary,
			Face:         face,
			ActionResult: "Rack saved",
			OOBSync:      true,
		}))
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", "Rack saved")
}

func (s *Server) handleSetRackMode(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rk, err := s.store.GetRack(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	nextMode := store.NormalizeRackMode(r.FormValue("mode"))
	face := normalizeFaceParam(r.FormValue("face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", id, url.QueryEscape(face))
	if err := s.store.SetRackMode(r.Context(), id, nextMode); err != nil {
		if isHTMX(r) {
			data, _ := s.loadRackViewData(r.Context(), id, face, false, false)
			s.render(w, r, http.StatusOK, views.RackSettingsFragment(views.RackSettingsData{
				Rack:        data.Rack,
				Summary:     data.Summary,
				Face:        face,
				ActionError: err.Error(),
			}))
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "set_rack_mode", "rack", rk.Name, nextMode, "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", id))
	msg := "The rack shows live data now"
	if nextMode == "blueprint" {
		msg = "The rack is a blueprint now, without live data"
	}
	if isHTMX(r) {
		w.Header().Set("HX-Redirect", targetURL)
		w.WriteHeader(http.StatusOK)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleDuplicateRackAsBlueprint(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	newName := strings.TrimSpace(r.FormValue("name"))
	cloned, err := s.store.DuplicateRackAsBlueprint(r.Context(), id, newName)
	if err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/racks/%d", id), "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "duplicate_blueprint", "rack", cloned.Name, fmt.Sprintf("from:%d", id), "ok")
	targetURL := fmt.Sprintf("/racks/%d", cloned.ID)
	if isHTMX(r) {
		w.Header().Set("HX-Redirect", targetURL)
		w.WriteHeader(http.StatusOK)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", "Added the blueprint "+cloned.Name)
}

func (s *Server) handleRackOverviewInspector(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := s.loadRackViewData(r.Context(), id, r.URL.Query().Get("face"), false, false)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("tab") == "cables" {
		data.OverviewTab = "cables"
	}
	s.render(w, r, http.StatusOK, views.RackOverviewInspector(data))
}

func (s *Server) handleRackSettingsInspector(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	face := normalizeFaceParam(r.URL.Query().Get("face"))
	data, err := s.loadRackViewData(r.Context(), id, face, false, false)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.render(w, r, http.StatusOK, views.RackSettingsFragment(views.RackSettingsData{
		Rack:    data.Rack,
		Summary: data.Summary,
		Face:    face,
	}))
}

func (s *Server) handleDeleteRack(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rk, _ := s.store.GetRack(r.Context(), id)
	if err := s.store.DeleteRack(r.Context(), id); err != nil {
		redirectWithMsg(w, r, "/racks", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "delete_rack", "rack", rk.Name, "", "ok")
	redirectWithMsg(w, r, "/racks", "ok", "Rack removed")
}

func (s *Server) isAnyIntegrationWarmingUp(ctx context.Context, devs []store.Device) bool {
	seen := make(map[int64]bool)
	for _, d := range devs {
		if d.IntegrationID == nil {
			continue
		}
		id := *d.IntegrationID
		if seen[id] {
			continue
		}
		seen[id] = true
		snap, ok := s.ints.Live().Snapshot(id)
		if ok && snap.WarmedUp {
			continue
		}
		if it, err := s.store.GetIntegration(ctx, id); err == nil && it.Enabled {
			return true
		}
	}
	return false
}

func (s *Server) loadRackViewData(ctx context.Context, rackID int64, face string, readOnly, compact bool) (views.RackViewData, error) {
	rk, err := s.store.GetRack(ctx, rackID)
	if err != nil {
		return views.RackViewData{}, err
	}
	face = normalizeFaceParam(face)

	devs, err := s.store.ListRackDevices(ctx, rackID)
	if err != nil {
		return views.RackViewData{}, err
	}
	portsByDev, err := s.store.ListRackPorts(ctx, rackID)
	if err != nil {
		return views.RackViewData{}, err
	}
	drivesByDev, err := s.store.ListRackDrives(ctx, rackID)
	if err != nil {
		return views.RackViewData{}, err
	}
	cables, err := s.store.ListRackCables(ctx, rackID)
	if err != nil {
		return views.RackViewData{}, err
	}

	var live store.RackLiveState
	warmingUp := false
	if !rk.IsBlueprint() {
		probesByDev, _ := s.store.ListProbesByRack(ctx, rackID)
		live = s.ints.Live().LoadRackLiveState(devs, probesByDev)
		warmingUp = s.isAnyIntegrationWarmingUp(ctx, devs)
	}

	var allRacks []store.Rack
	var templates []store.DeviceTemplate
	var ints []store.Integration
	var liveDevs []store.LiveDevice
	if !readOnly {
		allRacks, _ = s.store.ListRacks(ctx)
		templates, _ = s.store.ListDeviceTemplates(ctx)
		if !rk.IsBlueprint() {
			ints, _ = s.store.ListIntegrations(ctx)
			liveDevs = s.ints.Live().ListDevices(0)
		}
	}

	childrenByParent := make(map[int64][]store.Device)
	for _, d := range devs {
		if d.IsHosted() {
			childrenByParent[*d.ParentDeviceID] = append(childrenByParent[*d.ParentDeviceID], d)
		}
	}

	var primaryRows, rearRows []views.RackRow
	if face == "split" {
		primaryRows = views.BuildRackRows(rk, devs, "front", portsByDev)
		rearRows = views.BuildRackRows(rk, devs, "rear", portsByDev)
	} else {
		primaryRows = views.BuildRackRows(rk, devs, face, portsByDev)
	}

	var suggested []views.SuggestedCable
	if !readOnly && !rk.IsBlueprint() {
		network, err := s.siteDevices(ctx, rk.SiteID)
		if err != nil {
			return views.RackViewData{}, err
		}
		suggested = s.computeSuggestedRackCables(network, rackID, cables)
	}

	totalPorts, freePorts, freeBySpeed := views.ComputeRackPortCapacity(portsByDev, cables)

	return views.RackViewData{
		Rack:              rk,
		AllRacks:          allRacks,
		Face:              face,
		Devices:           devs,
		ChildrenByParent:  childrenByParent,
		Rows:              primaryRows,
		RearRows:          rearRows,
		PortsByDev:        portsByDev,
		DrivesByDev:       drivesByDev,
		Cables:            cables,
		SuggestedCables:   suggested,
		Live:              live,
		Summary:           store.SummarizeRack(rk, devs, cables, live.Devices),
		Power:             store.NewPowerMap(devs, portsByDev, cables, live),
		Require2FAOnFleet: sessionFromContext(ctx).Effective2FAOnFleet(),
		TotalPorts:        totalPorts,
		FreePorts:         freePorts,
		FreePortsBySpeed:  freeBySpeed,
		Templates:         templates,
		Integrations:      ints,
		LiveDevices:       liveDevs,
		WarmingUp:         warmingUp,
		ReadOnly:          readOnly,
		Compact:           compact,
	}, nil
}

func (s *Server) handleRackDetail(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	query := r.URL.Query()
	face := query.Get("face")
	port, _ := strconv.ParseInt(query.Get("highlight_port"), 10, 64)
	device, _ := strconv.ParseInt(query.Get("highlight_device"), 10, 64)
	data, err := s.loadRackViewData(r.Context(), id, face, false, false)
	if err == nil && face == "" && onlyOnRear(data, port, device) {
		data, err = s.loadRackViewData(r.Context(), id, "rear", false, false)
	}
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.HighlightPortID, data.HighlightDeviceID = port, device
	meta := s.pageMeta(r, data.Rack.Name, "racks")
	meta.FullBleed = true
	if data.Rack.IsBlueprint() {
		meta.SSEURL = ""
	}
	s.render(w, r, http.StatusOK, views.RackDetailPage(meta, data))
}

// onlyOnRear reports whether a linked port or device can't be seen from the front.
func onlyOnRear(data views.RackViewData, port, device int64) bool {
	for _, d := range data.Devices {
		if d.ID == device {
			return d.Face == "rear"
		}
		for _, p := range data.PortsByDev[d.ID] {
			if p.ID == port {
				return !p.HasFace("front")
			}
		}
	}
	return false
}

func (s *Server) handleRackFragment(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := s.loadRackViewData(r.Context(), id, r.URL.Query().Get("face"), false, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	s.render(w, r, http.StatusOK, views.RackStudioFragment(data))
}

func normalizeFaceParam(face string) string {
	switch face {
	case "rear", "split":
		return face
	default:
		return "front"
	}
}
