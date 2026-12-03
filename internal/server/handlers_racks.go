package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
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

func normalizeInspectorTab(tab string) string {
	switch strings.TrimSpace(tab) {
	case "ports", "drives", "devices", "outlets", "arcus", "settings":
		return strings.TrimSpace(tab)
	default:
		return "overview"
	}
}

func parsePortIDsCSV(raw string) []int64 {
	var out []int64
	seen := make(map[int64]bool)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil || id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func (s *Server) renderDeviceInspectorHTMX(w http.ResponseWriter, r *http.Request, devID int64, viewFace, tab, okMsg, errMsg string, dirty bool) {
	data, err := s.buildDeviceInspector(r.Context(), devID, okMsg, errMsg)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.ViewFace = normalizeFaceParam(viewFace)
	data.ActiveTab = normalizeInspectorTab(tab)
	if dirty {
		triggerRackDirty(w)
	}
	s.render(w, r, http.StatusOK, views.DeviceInspectorFragment(data))
}

func (s *Server) renderPortInspectorHTMX(w http.ResponseWriter, r *http.Request, devID, portID int64, viewFace, okMsg, errMsg string, dirty bool) {
	data, err := s.buildPortInspector(r.Context(), devID, portID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.ViewFace = normalizeFaceParam(viewFace)
	if dirty {
		triggerRackDirty(w)
	}
	s.render(w, r, http.StatusOK, views.PortInspectorFragment(data, okMsg, errMsg))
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
	redirectWithMsg(w, r, "/racks", "ok", "Site created: "+st.Name)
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
			ActionResult: "Rack settings saved",
			OOBSync:      true,
		}))
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", "Rack settings saved")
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
	msg := "Switched rack to Live mode"
	if nextMode == "blueprint" {
		msg = "Switched rack to Blueprint mode — telemetry paused"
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
	redirectWithMsg(w, r, targetURL, "ok", "Created blueprint: "+cloned.Name)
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
	redirectWithMsg(w, r, "/racks", "ok", "Rack deleted")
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
		suggested = s.computeSuggestedRackCables(devs, portsByDev, cables)
	}

	totalPorts, freePorts, freeBySpeed := views.ComputeRackPortCapacity(portsByDev, cables)

	return views.RackViewData{
		Rack:             rk,
		AllRacks:         allRacks,
		Face:             face,
		Devices:          devs,
		ChildrenByParent: childrenByParent,
		Rows:             primaryRows,
		RearRows:         rearRows,
		PortsByDev:       portsByDev,
		DrivesByDev:      drivesByDev,
		Cables:           cables,
		SuggestedCables:  suggested,
		Live:             live,
		Summary:          store.SummarizeRack(rk, devs, cables, live.Devices),
		TotalPorts:       totalPorts,
		FreePorts:        freePorts,
		FreePortsBySpeed: freeBySpeed,
		Templates:        templates,
		Integrations:     ints,
		LiveDevices:      liveDevs,
		WarmingUp:        warmingUp,
		ReadOnly:         readOnly,
		Compact:          compact,
	}, nil
}

func (s *Server) computeSuggestedRackCables(devs []store.Device, portsByDev map[int64][]store.DevicePort, existing []store.Cable) []views.SuggestedCable {
	type bindKey struct {
		intID int64
		extID string
	}
	devByBind := make(map[bindKey]store.Device, len(devs))
	portLookup := make(map[int64]map[int]store.DevicePort, len(devs))
	for _, d := range devs {
		if d.IntegrationID != nil && d.ExternalID != "" {
			devByBind[bindKey{*d.IntegrationID, d.ExternalID}] = d
		}
		pm := make(map[int]store.DevicePort, len(portsByDev[d.ID]))
		for _, p := range portsByDev[d.ID] {
			pm[p.PortIdx] = p
		}
		portLookup[d.ID] = pm
	}

	occupied := make(map[int64]bool, len(existing)*2)
	for _, c := range existing {
		occupied[c.PortAID] = true
		occupied[c.PortBID] = true
	}

	var out []views.SuggestedCable
	seenPair := make(map[string]bool)
	for _, lk := range s.ints.Live().ListAllLinks() {
		devA, okA := devByBind[bindKey{lk.IntegrationID, lk.DeviceAExtID}]
		devB, okB := devByBind[bindKey{lk.IntegrationID, lk.DeviceBExtID}]
		if !okA || !okB || devA.ID == devB.ID {
			continue
		}
		portA, okPA := portLookup[devA.ID][lk.PortAIdx]
		portB, okPB := portLookup[devB.ID][lk.PortBIdx]
		if !okPA || !okPB || occupied[portA.ID] || occupied[portB.ID] {
			continue
		}
		aID, bID := portA.ID, portB.ID
		if aID > bID {
			aID, bID = bID, aID
		}
		pairKey := fmt.Sprintf("%d-%d", aID, bID)
		if seenPair[pairKey] {
			continue
		}
		seenPair[pairKey] = true

		cType := "cat6a"
		color := "#3b82f6"
		if strings.HasPrefix(portA.Kind, "sfp") || strings.HasPrefix(portB.Kind, "sfp") || portA.Kind == "qsfp" || portB.Kind == "qsfp" || lk.SpeedMbps >= 10000 {
			cType = "dac"
			color = "#a855f7"
		}
		out = append(out, views.SuggestedCable{
			PortAID:     portA.ID,
			PortBID:     portB.ID,
			DeviceAName: devA.Name,
			PortAName:   portA.Name,
			DeviceBName: devB.Name,
			PortBName:   portB.Name,
			SpeedMbps:   lk.SpeedMbps,
			CableType:   cType,
			Color:       color,
			Source:      lk.Source,
		})
	}
	return out
}

func (s *Server) handleRackDetail(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := s.loadRackViewData(r.Context(), id, r.URL.Query().Get("face"), false, false)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if hp, err := strconv.ParseInt(r.URL.Query().Get("highlight_port"), 10, 64); err == nil && hp > 0 {
		data.HighlightPortID = hp
	}
	meta := s.pageMeta(r, data.Rack.Name, "racks")
	meta.FullBleed = true
	if data.Rack.IsBlueprint() {
		meta.SSEURL = ""
	}
	s.render(w, r, http.StatusOK, views.RackDetailPage(meta, data))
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

type rackTelemetryPayload struct {
	RackID        int64                    `json:"rack_id"`
	Mode          string                   `json:"mode"`
	WarmingUp     bool                     `json:"warming_up"`
	StaleCount    int                      `json:"stale_count"`
	OnlineCount   int                      `json:"online_count"`
	OfflineCount  int                      `json:"offline_count"`
	LivePoEWatts  float64                  `json:"live_poe_w"`
	PoEWattsKnown bool                     `json:"poe_w_known"`
	RatedWatts    int                      `json:"rated_w"`
	Devices       map[int64]deviceTeleJSON `json:"devices"`
	Ports         map[int64]portTeleJSON   `json:"ports"`
}

type deviceTeleJSON struct {
	State         string  `json:"state"`
	Stale         bool    `json:"stale"`
	CPUPct        float64 `json:"cpu_pct"`
	MemPct        float64 `json:"mem_pct"`
	PoETotalW     float64 `json:"poe_total_w"`
	PoEWattsKnown bool    `json:"poe_w_known"`
	UplinkRx      string  `json:"uplink_rx"`
	UplinkTx      string  `json:"uplink_tx"`
	ProbeStatus   string  `json:"probe_status,omitempty"`
}

type portTeleJSON struct {
	LEDClass  string              `json:"led_class"`
	PoEActive bool                `json:"poe_active"`
	Meta      views.PortHoverMeta `json:"meta"`
}

// handleRackTelemetryJSON serves a lightweight live delta snapshot so Rack Studio patches
// LEDs, meters, and hover tooltips in-place without tearing down DOM/zoom/patch state.
func (s *Server) handleRackTelemetryJSON(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rk, err := s.store.GetRack(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	devs, err := s.store.ListRackDevices(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if rk.IsBlueprint() {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(rackTelemetryPayload{
			RackID:  id,
			Mode:    rk.Mode,
			Devices: map[int64]deviceTeleJSON{},
			Ports:   map[int64]portTeleJSON{},
		})
		return
	}
	portsByDev, _ := s.store.ListRackPorts(r.Context(), id)
	cables, _ := s.store.ListRackCables(r.Context(), id)
	probesByDev, _ := s.store.ListProbesByRack(r.Context(), id)
	live := s.ints.Live().LoadRackLiveState(devs, probesByDev)
	summary := store.SummarizeRack(rk, devs, cables, live.Devices)

	resp := rackTelemetryPayload{
		RackID:        id,
		Mode:          rk.Mode,
		WarmingUp:     s.isAnyIntegrationWarmingUp(r.Context(), devs),
		StaleCount:    summary.StaleCount,
		OnlineCount:   summary.OnlineCount,
		OfflineCount:  summary.OfflineCount,
		LivePoEWatts:  summary.LivePoEWatts,
		PoEWattsKnown: summary.PoEWattsKnown,
		RatedWatts:    summary.RatedWatts,
		Devices:       make(map[int64]deviceTeleJSON, len(devs)),
		Ports:         make(map[int64]portTeleJSON),
	}

	for _, d := range devs {
		dt := deviceTeleJSON{
			ProbeStatus: views.ProbeRollupStatus(live.ProbesByDev[d.ID]),
		}
		if ld, ok := live.Devices[d.ID]; ok {
			dt.State = ld.State
			dt.Stale = ld.Stale
			dt.CPUPct = ld.CPUPct
			dt.MemPct = ld.MemPct
			dt.PoETotalW = ld.PoETotalW
			dt.PoEWattsKnown = ld.PoEWattsKnown
			dt.UplinkRx = views.FormatBps(ld.UplinkRxBps)
			dt.UplinkTx = views.FormatBps(ld.UplinkTxBps)
		}
		resp.Devices[d.ID] = dt

		lpMap := live.Ports[d.ID]
		for _, p := range portsByDev[d.ID] {
			var lpPtr *store.LivePort
			if lp, ok := lpMap[p.PortIdx]; ok {
				cp := lp
				lpPtr = &cp
			}
			resp.Ports[p.ID] = portTeleJSON{
				LEDClass:  views.PortLEDClass(lpPtr),
				PoEActive: lpPtr != nil && lpPtr.PoEActive,
				Meta:      views.BuildPortHoverMeta(d.Name, p, lpPtr),
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleSlotPicker(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	uPos, err := strconv.Atoi(r.PathValue("u"))
	if err != nil || uPos < 1 {
		http.Error(w, "invalid U slot", http.StatusBadRequest)
		return
	}
	rk, err := s.store.GetRack(r.Context(), rackID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	face := r.URL.Query().Get("face")
	if face != "rear" {
		face = "front"
	}
	templates, _ := s.store.ListDeviceTemplates(r.Context())
	s.render(w, r, http.StatusOK, views.SlotPickerFragment(views.SlotPickerData{
		Rack:      rk,
		UPosition: uPos,
		Face:      face,
		Templates: templates,
	}))
}

func (s *Server) handleMountTemplate(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	tmplID, err := parseID(r.FormValue("template_id"))
	if err != nil {
		http.Error(w, "invalid template_id", http.StatusBadRequest)
		return
	}
	tmpl, err := s.store.GetDeviceTemplate(r.Context(), tmplID)
	if err != nil {
		http.Error(w, "template not found", http.StatusNotFound)
		return
	}
	face := r.FormValue("face")
	if face != "rear" && face != "full" {
		face = "front"
	}
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	if r.FormValue("view_face") == "" {
		viewFace = normalizeFaceParam(face)
	}

	uPos, _ := strconv.Atoi(r.FormValue("u_position"))
	if uPos <= 0 {
		uPos, err = s.store.FindFreeSlot(r.Context(), rackID, tmpl.UHeight, face)
		if err != nil {
			if isHTMX(r) {
				s.renderRackOverviewHTMX(w, r, rackID, viewFace, "overview", "", err.Error(), false)
				return
			}
			if !strings.Contains(r.Header.Get("Accept"), "text/html") {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			redirectWithMsg(w, r, fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace)), "err", err.Error())
			return
		}
	}

	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = store.Slugify(tmpl.Model)
	}

	tid := tmpl.ID
	dev, err := s.store.CreateDevice(r.Context(), store.Device{
		RackID:       rackID,
		TemplateID:   &tid,
		Name:         name,
		Manufacturer: tmpl.Manufacturer,
		Model:        tmpl.Model,
		Category:     tmpl.Category,
		UPosition:    uPos,
		UHeight:      tmpl.UHeight,
		Face:         face,
		DepthMM:      tmpl.DepthMM,
		WeightKG:     tmpl.WeightKG,
		WattageW:     tmpl.WattageW,
		FaceStyle:    tmpl.FaceStyle,
	}, tmpl.Ports)
	if err != nil {
		if isHTMX(r) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !strings.Contains(r.Header.Get("Accept"), "text/html") {
			status := http.StatusBadRequest
			if errors.Is(err, store.ErrUCollision) {
				status = http.StatusConflict
			}
			http.Error(w, err.Error(), status)
			return
		}
		redirectWithMsg(w, r, fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace)), "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "mount_device", "device", dev.Name, fmt.Sprintf("U%d (%dU)", dev.UPosition, dev.UHeight), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))

	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, dev.ID, viewFace, "overview", fmt.Sprintf("Mounted %s at U%d", dev.Name, dev.UPosition), "", true)
		return
	}
	if !strings.Contains(r.Header.Get("Accept"), "text/html") {
		w.WriteHeader(http.StatusCreated)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace)), http.StatusSeeOther)
}

func (s *Server) handleMoveDevice(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	uPos, err := strconv.Atoi(r.FormValue("u_position"))
	swapWith, _ := strconv.ParseInt(r.FormValue("swap_with"), 10, 64)
	if (err != nil || uPos < 1) && swapWith <= 0 {
		http.Error(w, "invalid u_position", http.StatusBadRequest)
		return
	}
	face := r.FormValue("face")
	if err := s.store.SwapOrMoveDeviceInRack(r.Context(), rackID, devID, uPos, swapWith, face); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrUCollision) {
			status = http.StatusConflict
		} else if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUpdateDevice(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	dev.Name = r.FormValue("name")
	dev.MgmtIP = strings.TrimSpace(r.FormValue("mgmt_ip"))
	dev.MgmtURL = strings.TrimSpace(r.FormValue("mgmt_url"))
	dev.MAC = strings.TrimSpace(r.FormValue("mac"))
	dev.Notes = r.FormValue("notes")
	if u, err := strconv.Atoi(r.FormValue("u_position")); err == nil && u > 0 {
		dev.UPosition = u
	}
	if h, err := strconv.Atoi(r.FormValue("u_height")); err == nil && h > 0 {
		dev.UHeight = h
	}
	if f := r.FormValue("face"); f != "" {
		dev.Face = f
	}
	if watts, err := strconv.Atoi(r.FormValue("wattage_w")); err == nil && watts >= 0 {
		dev.WattageW = watts
	}

	prevIntID := int64(0)
	if dev.IntegrationID != nil {
		prevIntID = *dev.IntegrationID
	}
	prevExtID := dev.ExternalID

	rackIsBP := s.isRackBlueprint(r.Context(), rackID)
	if !rackIsBP && r.Form.Has("live_binding") {
		binding := strings.TrimSpace(r.FormValue("live_binding"))
		if binding == "" {
			dev.IntegrationID = nil
			dev.ExternalID = ""
		} else if left, right, ok := strings.Cut(binding, "|"); ok {
			if intID, err := strconv.ParseInt(left, 10, 64); err == nil {
				dev.IntegrationID = &intID
				dev.ExternalID = right
			}
		}
	}

	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	if r.FormValue("view_face") == "" && (dev.Face == "rear" || dev.Face == "front") {
		viewFace = dev.Face
	}
	activeTab := normalizeInspectorTab(r.FormValue("tab"))
	if r.FormValue("tab") == "" {
		activeTab = "settings"
	}
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))

	if err := s.store.UpdateDevice(r.Context(), dev); err != nil {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, activeTab, "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	// When binding to a live integration (or switching bindings) on a live rack, auto-sync server/NAS ports and drives.
	if !rackIsBP && dev.IntegrationID != nil && dev.ExternalID != "" {
		bindingChanged := *dev.IntegrationID != prevIntID || dev.ExternalID != prevExtID
		if bindingChanged {
			s.ints.InvalidateHardwareCache(dev.ID)
			syncPorts := dev.Category == "server" || dev.Category == "nas"
			if !syncPorts {
				if ld, ok := s.ints.Live().GetLiveDevice(*dev.IntegrationID, dev.ExternalID); ok {
					syncPorts = ld.ProductLine == "server" || ld.ProductLine == "nas"
				}
			}
			_, _, _, _ = s.ints.SyncBoundDeviceHardware(r.Context(), dev, syncPorts)
		}
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "update_device", "device", dev.Name, fmt.Sprintf("U%d", dev.UPosition), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, activeTab, "Saved "+dev.Name, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", "Updated "+dev.Name)
}

func (s *Server) handleDeleteDevice(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	parentDevID := int64(0)
	if dev.ParentDeviceID != nil {
		parentDevID = *dev.ParentDeviceID
	}
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))
	if err := s.store.DeleteDeviceInRack(r.Context(), rackID, devID); err != nil {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "settings", "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "delete_device", "device", dev.Name, "", "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	if isHTMX(r) {
		if parentDevID > 0 && r.FormValue("return_parent") == "1" {
			s.renderDeviceInspectorHTMX(w, r, parentDevID, viewFace, "devices", "Removed "+dev.Name, "", true)
			return
		}
		s.renderRackOverviewHTMX(w, r, rackID, viewFace, "overview", "Removed "+dev.Name, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", "Removed "+dev.Name)
}

func (s *Server) buildDeviceInspector(ctx context.Context, devID int64, actionMsg, actionErr string) (views.DeviceInspectorData, error) {
	dev, err := s.store.GetDevice(ctx, devID)
	if err != nil {
		return views.DeviceInspectorData{}, err
	}
	rk, err := s.store.GetRack(ctx, dev.RackID)
	if err != nil {
		return views.DeviceInspectorData{}, err
	}
	ports, _ := s.store.ListDevicePorts(ctx, dev.ID)
	drives, _ := s.store.ListDeviceDrives(ctx, dev.ID)
	rackDevs, _ := s.store.ListRackDevices(ctx, dev.RackID)
	rackCables, _ := s.store.ListRackCables(ctx, dev.RackID)

	cabledPorts := make(map[int64]bool, len(rackCables)*2)
	for _, c := range rackCables {
		cabledPorts[c.PortAID] = true
		cabledPorts[c.PortBID] = true
	}

	var liveState store.RackLiveState
	var liveDevs []store.LiveDevice
	var ints []store.Integration
	warmingUp := false
	if !rk.IsBlueprint() {
		probesByDev, _ := s.store.ListProbesByRack(ctx, dev.RackID)
		liveState = s.ints.Live().LoadRackLiveState(rackDevs, probesByDev)
		liveDevs = s.ints.Live().ListDevices(0)
		ints, _ = s.store.ListIntegrations(ctx)
		warmingUp = s.isAnyIntegrationWarmingUp(ctx, []store.Device{dev})
	}
	liveDrivesByName := make(map[string]store.LiveDrive, len(liveState.Drives[dev.ID]))
	for _, ldr := range liveState.Drives[dev.ID] {
		liveDrivesByName[ldr.Name] = ldr
	}

	poolSet := make(map[string]bool)
	for _, dr := range drives {
		if p := strings.TrimSpace(dr.Pool); p != "" {
			poolSet[p] = true
		}
	}
	for _, pl := range liveState.Pools[dev.ID] {
		if p := strings.TrimSpace(pl.PoolName); p != "" {
			poolSet[p] = true
		}
	}
	drivePools := make([]string, 0, len(poolSet))
	for p := range poolSet {
		drivePools = append(drivePools, p)
	}
	slices.Sort(drivePools)

	var parentPtr *store.Device
	var children []store.Device
	var attachable []store.Device
	var templates []store.DeviceTemplate
	childLive := make(map[int64]store.LiveDevice)

	if dev.IsHosted() {
		for i := range rackDevs {
			if rackDevs[i].ID == *dev.ParentDeviceID {
				cp := rackDevs[i]
				parentPtr = &cp
				break
			}
		}
	}
	if dev.IsContainer() {
		templates, _ = s.store.ListDeviceTemplates(ctx)
		for _, rd := range rackDevs {
			if rd.IsHosted() && *rd.ParentDeviceID == dev.ID {
				children = append(children, rd)
				if cld, ok := liveState.Devices[rd.ID]; ok {
					childLive[rd.ID] = cld
				}
			} else if !rd.IsHosted() && rd.ID != dev.ID && !rd.IsContainer() {
				attachable = append(attachable, rd)
			}
		}
	}

	var ldPtr *store.LiveDevice
	if !rk.IsBlueprint() {
		if ld, ok := liveState.Devices[dev.ID]; ok {
			ldPtr = &ld
		}
	}
	var intPtr *store.Integration
	if !rk.IsBlueprint() && dev.IntegrationID != nil {
		if it, err := s.store.GetIntegration(ctx, *dev.IntegrationID); err == nil {
			intPtr = &it
		}
	}

	var fleetHostPtr *views.FleetHostViewData
	if !rk.IsBlueprint() {
		if mh, err := s.store.GetManagedHostByDeviceID(ctx, dev.ID); err == nil {
			if hv, hvErr := s.buildFleetHostViewData(ctx, mh.ID, sessionFromContext(ctx), true, "overview"); hvErr == nil {
				fleetHostPtr = hv
			}
		}
	}

	return views.DeviceInspectorData{
		Rack:              rk,
		Device:            dev,
		ParentDevice:      parentPtr,
		Children:          children,
		ChildLive:         childLive,
		AttachableDevices: attachable,
		Templates:         templates,
		Ports:             ports,
		PortGroups:        views.GroupConsecutivePorts(ports, cabledPorts),
		CabledPortIDs:     cabledPorts,
		Drives:            drives,
		DrivePools:        drivePools,
		LiveDrives:        liveDrivesByName,
		LiveDevice:        ldPtr,
		LivePorts:         liveState.Ports[dev.ID],
		Outlets:           liveState.Outlets[dev.ID],
		Radios:            liveState.Radios[dev.ID],
		Guests:            liveState.Guests[dev.ID],
		Pools:             liveState.Pools[dev.ID],
		Probes:            liveState.ProbesByDev[dev.ID],
		Integrations:      ints,
		LiveDevices:       liveDevs,
		Integration:       intPtr,
		FleetHost:         fleetHostPtr,
		ActiveTab:         "overview",
		WarmingUp:         warmingUp,
		ActionResult:      actionMsg,
		ActionError:       actionErr,
	}, nil
}

func (s *Server) handleResizeDevice(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	activeTab := normalizeInspectorTab(r.FormValue("tab"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))

	newH := dev.UHeight
	if delta, derr := strconv.Atoi(r.FormValue("delta")); derr == nil && delta != 0 {
		newH = dev.UHeight + delta
	} else if explicit, herr := strconv.Atoi(r.FormValue("u_height")); herr == nil && explicit > 0 {
		newH = explicit
	}
	if newH < 1 {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, activeTab, "", "Device height must be at least 1U", false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", "device height must be at least 1U")
		return
	}
	dev.UHeight = newH
	if err := s.store.UpdateDevice(r.Context(), dev); err != nil {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, activeTab, "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "resize_device", "device", dev.Name, fmt.Sprintf("%dU", dev.UHeight), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := fmt.Sprintf("Resized %s to %dU", dev.Name, dev.UHeight)
	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, activeTab, msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleMountChildDevice(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	parentID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	parent, err := s.store.GetDevice(r.Context(), parentID)
	if err != nil || parent.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	activeTab := normalizeInspectorTab(r.FormValue("tab"))
	if r.FormValue("tab") == "" {
		activeTab = "devices"
	}
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))

	replyErr := func(msg string) {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, parentID, viewFace, activeTab, "", msg, false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", msg)
	}
	replyOK := func(msg string) {
		s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, parentID, viewFace, activeTab, msg, "", true)
			return
		}
		redirectWithMsg(w, r, targetURL, "ok", msg)
	}

	mode := strings.TrimSpace(r.FormValue("mode"))
	switch mode {
	case "attach":
		childID, cerr := strconv.ParseInt(r.FormValue("child_device_id"), 10, 64)
		if cerr != nil || childID <= 0 {
			replyErr("Select an existing device to attach")
			return
		}
		if err := s.store.AttachDeviceToParent(r.Context(), rackID, childID, parentID); err != nil {
			replyErr(err.Error())
			return
		}
		s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "attach_device", "device", parent.Name, fmt.Sprintf("child:%d", childID), "ok")
		replyOK("Attached device to " + parent.Name)

	case "template":
		tmplID, terr := strconv.ParseInt(r.FormValue("template_id"), 10, 64)
		if terr != nil || tmplID <= 0 {
			replyErr("Select a hardware template")
			return
		}
		tmpl, err := s.store.GetDeviceTemplate(r.Context(), tmplID)
		if err != nil {
			replyErr("Template not found")
			return
		}
		if tmpl.Category == "shelf" || tmpl.Category == "monitor" {
			replyErr("Cannot nest a shelf or monitor inside another container")
			return
		}
		name := strings.TrimSpace(r.FormValue("name"))
		if name == "" {
			name = tmpl.Model
		}
		pID := parentID
		tid := tmpl.ID
		dev, err := s.store.CreateDevice(r.Context(), store.Device{
			RackID:         rackID,
			ParentDeviceID: &pID,
			TemplateID:     &tid,
			Name:           name,
			Manufacturer:   tmpl.Manufacturer,
			Model:          tmpl.Model,
			Category:       tmpl.Category,
			DepthMM:        tmpl.DepthMM,
			WeightKG:       tmpl.WeightKG,
			WattageW:       tmpl.WattageW,
			FaceStyle:      tmpl.FaceStyle,
			MgmtIP:         strings.TrimSpace(r.FormValue("mgmt_ip")),
		}, tmpl.Ports)
		if err != nil {
			replyErr(err.Error())
			return
		}
		s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "mount_hosted_device", "device", dev.Name, "on:"+parent.Name, "ok")
		replyOK(fmt.Sprintf("Mounted %s on %s", dev.Name, parent.Name))

	default: // "custom" quick-add (e.g. ISP Modem, Raspberry Pi)
		name := strings.TrimSpace(r.FormValue("name"))
		if name == "" {
			replyErr("Device name is required")
			return
		}
		model := strings.TrimSpace(r.FormValue("model"))
		if model == "" {
			model = "Mounted Device"
		}
		cat := strings.TrimSpace(r.FormValue("category"))
		if cat == "" || cat == "shelf" || cat == "monitor" {
			cat = "server"
		}
		rj45Count, _ := strconv.Atoi(r.FormValue("rj45_count"))
		if rj45Count < 0 {
			rj45Count = 0
		}
		if rj45Count > 24 {
			rj45Count = 24
		}
		wattageW, _ := strconv.Atoi(r.FormValue("wattage_w"))
		if wattageW < 0 {
			wattageW = 0
		}
		ports := make([]store.TemplatePort, 0, rj45Count)
		for i := 1; i <= rj45Count; i++ {
			ports = append(ports, store.TemplatePort{
				Idx:  i,
				Name: fmt.Sprintf("Port %d", i),
				Kind: "rj45",
			})
		}
		pID := parentID
		dev, err := s.store.CreateDevice(r.Context(), store.Device{
			RackID:         rackID,
			ParentDeviceID: &pID,
			Name:           name,
			Manufacturer:   "Custom",
			Model:          model,
			Category:       cat,
			DepthMM:        150,
			WeightKG:       0.5,
			WattageW:       wattageW,
			FaceStyle:      "server_dark",
			MgmtIP:         strings.TrimSpace(r.FormValue("mgmt_ip")),
		}, ports)
		if err != nil {
			replyErr(err.Error())
			return
		}
		s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "mount_hosted_device", "device", dev.Name, "on:"+parent.Name, "ok")
		replyOK(fmt.Sprintf("Mounted %s on %s", dev.Name, parent.Name))
	}
}

func (s *Server) handleDetachChildDevice(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	parentDevID := int64(0)
	if dev.ParentDeviceID != nil {
		parentDevID = *dev.ParentDeviceID
	}
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))
	if err := s.store.DetachDeviceFromParent(r.Context(), rackID, devID); err != nil {
		if isHTMX(r) {
			inspectID := devID
			tab := "overview"
			if parentDevID > 0 && r.FormValue("return_parent") == "1" {
				inspectID = parentDevID
				tab = "devices"
			}
			s.renderDeviceInspectorHTMX(w, r, inspectID, viewFace, tab, "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "detach_device", "device", dev.Name, "", "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := fmt.Sprintf("Detached %s to its own U slot", dev.Name)
	if isHTMX(r) {
		if parentDevID > 0 && r.FormValue("return_parent") == "1" {
			s.renderDeviceInspectorHTMX(w, r, parentDevID, viewFace, "devices", msg, "", true)
			return
		}
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "overview", msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleDeviceInspector(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := s.buildDeviceInspector(r.Context(), devID, "", "")
	if err != nil || data.Device.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	data.ViewFace = normalizeFaceParam(r.URL.Query().Get("face"))
	if tab := r.URL.Query().Get("tab"); tab != "" {
		data.ActiveTab = normalizeInspectorTab(tab)
	}
	s.render(w, r, http.StatusOK, views.DeviceInspectorFragment(data))
}

func (s *Server) buildPortInspector(ctx context.Context, devID, portID int64) (views.PortInspectorData, error) {
	dev, err := s.store.GetDevice(ctx, devID)
	if err != nil {
		return views.PortInspectorData{}, err
	}
	rk, err := s.store.GetRack(ctx, dev.RackID)
	if err != nil {
		return views.PortInspectorData{}, err
	}
	ports, err := s.store.ListDevicePorts(ctx, dev.ID)
	if err != nil {
		return views.PortInspectorData{}, err
	}
	var target store.DevicePort
	found := false
	for _, p := range ports {
		if p.ID == portID {
			target = p
			found = true
			break
		}
	}
	if !found {
		return views.PortInspectorData{}, store.ErrNotFound
	}

	var lpPtr *store.LivePort
	canCycle := false
	canTogglePoE := false
	canToggleAdmin := false
	if !rk.IsBlueprint() && dev.IntegrationID != nil && dev.ExternalID != "" {
		if lpMap := s.ints.Live().ListPortsForDevice(*dev.IntegrationID, dev.ExternalID); lpMap != nil {
			if lp, ok := lpMap[target.PortIdx]; ok {
				lpPtr = &lp
				if lp.PoEEnabled || lp.PoEActive {
					canCycle = true
				}
				canTogglePoE = lp.CanTogglePoE
				canToggleAdmin = lp.CanToggleAdmin
			}
		}
	}
	var frontCable, rearCable *store.Cable
	if cables, err := s.store.ListRackCables(ctx, rk.ID); err == nil {
		for i := range cables {
			c := cables[i]
			if c.PortAID == target.ID {
				cp := c
				if c.PortASide == "rear" {
					rearCable = &cp
				} else {
					frontCable = &cp
				}
			} else if c.PortBID == target.ID {
				cp := c
				if c.PortBSide == "rear" {
					rearCable = &cp
				} else {
					frontCable = &cp
				}
			}
		}
	}

	return views.PortInspectorData{
		Rack:           rk,
		Device:         dev,
		Port:           target,
		LivePort:       lpPtr,
		FrontCable:     frontCable,
		RearCable:      rearCable,
		CanPowerCycle:  canCycle,
		CanTogglePoE:   canTogglePoE,
		CanToggleAdmin: canToggleAdmin,
	}, nil
}

func (s *Server) handlePortInspector(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	portID, err := parseID(r.PathValue("portId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := s.buildPortInspector(r.Context(), devID, portID)
	if err != nil || data.Device.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	data.ViewFace = normalizeFaceParam(r.URL.Query().Get("face"))
	s.render(w, r, http.StatusOK, views.PortInspectorFragment(data, "", ""))
}

func (s *Server) handleSetDevicePortsFace(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	portFace := strings.TrimSpace(r.FormValue("port_face"))
	if portFace != "front" && portFace != "rear" && portFace != "both" {
		http.Error(w, "invalid port_face", http.StatusBadRequest)
		return
	}
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))

	if err := s.store.SetAllDevicePortsFace(r.Context(), rackID, devID, portFace); err != nil {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "move_device_ports", "device", dev.Name, portFace, "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := fmt.Sprintf("Moved all ports on %s to %s", dev.Name, views.FormatPortFaceLabel(portFace))
	if portFace == "rear" && viewFace == "front" {
		msg = fmt.Sprintf("Moved all ports on %s to Rear — switch to Rear or Split view to cable them", dev.Name)
	}
	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleAddDevicePorts(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))

	count, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("count")))
	if count <= 0 {
		count = 1
	}
	kind := strings.TrimSpace(r.FormValue("kind"))
	face := strings.TrimSpace(r.FormValue("port_face"))
	poe := r.FormValue("poe") == "1" || r.FormValue("poe") == "on"
	namePrefix := strings.TrimSpace(r.FormValue("name_prefix"))

	speedMbps := -1
	if rawSpeed := strings.TrimSpace(r.FormValue("speed_mbps")); rawSpeed != "" && rawSpeed != "default" {
		v, serr := strconv.Atoi(rawSpeed)
		if serr != nil || v < 0 || v > 400000 {
			if isHTMX(r) {
				s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", "", "Invalid port speed", false)
				return
			}
			redirectWithMsg(w, r, targetURL, "err", "invalid port speed")
			return
		}
		speedMbps = v
	}

	created, err := s.store.AddDevicePortsBatch(r.Context(), rackID, devID, count, kind, speedMbps, face, poe, namePrefix)
	if err != nil {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "add_ports", "device", dev.Name, fmt.Sprintf("%dx %s", len(created), store.NormalizePortKind(kind)), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := fmt.Sprintf("Added %d %s port(s) to %s", len(created), views.FormatPortKind(kind), dev.Name)
	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleUpdateDevicePortsGroup(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))

	portIDs := parsePortIDsCSV(r.FormValue("port_ids"))
	if len(portIDs) == 0 {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", "", "No ports selected", false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", "no ports selected")
		return
	}
	kind := strings.TrimSpace(r.FormValue("kind"))
	portFace := strings.TrimSpace(r.FormValue("port_face"))
	if portFace != "" && portFace != "front" && portFace != "rear" && portFace != "both" {
		http.Error(w, "invalid port_face", http.StatusBadRequest)
		return
	}
	speedMbps := -1
	if r.Form.Has("speed_mbps") {
		v, serr := strconv.Atoi(strings.TrimSpace(r.FormValue("speed_mbps")))
		if serr != nil || v < 0 || v > 400000 {
			if isHTMX(r) {
				s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", "", "Invalid port speed", false)
				return
			}
			redirectWithMsg(w, r, targetURL, "err", "invalid port speed")
			return
		}
		speedMbps = v
	}

	if err := s.store.UpdateDevicePortsGroup(r.Context(), rackID, devID, portIDs, kind, speedMbps, portFace); err != nil {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "update_port_group", "device", dev.Name, fmt.Sprintf("%d ports", len(portIDs)), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := fmt.Sprintf("Updated %d port(s) on %s", len(portIDs), dev.Name)
	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleDeleteDevicePortsGroup(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))
	portIDs := parsePortIDsCSV(r.FormValue("port_ids"))
	if err := s.store.DeleteDevicePortsBatch(r.Context(), rackID, devID, portIDs); err != nil {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "delete_ports", "device", dev.Name, fmt.Sprintf("%d ports", len(portIDs)), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := fmt.Sprintf("Removed %d port(s) from %s", len(portIDs), dev.Name)
	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleDeleteDevicePort(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	portID, err := parseID(r.PathValue("portId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))
	if err := s.store.DeleteDevicePort(r.Context(), rackID, devID, portID); err != nil {
		if isHTMX(r) {
			if r.FormValue("from") == "port" {
				s.renderPortInspectorHTMX(w, r, devID, portID, viewFace, "", err.Error(), false)
				return
			}
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "delete_port", "device", dev.Name, fmt.Sprintf("port:%d", portID), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := "Removed port from " + dev.Name
	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleSetPortFace(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	portID, err := parseID(r.PathValue("portId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	portFace := strings.TrimSpace(r.FormValue("port_face"))
	if portFace != "front" && portFace != "rear" && portFace != "both" {
		http.Error(w, "invalid port_face", http.StatusBadRequest)
		return
	}
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))

	if err := s.store.UpdateDevicePortFace(r.Context(), rackID, devID, portID, portFace); err != nil {
		if isHTMX(r) {
			if r.FormValue("from") == "port" {
				s.renderPortInspectorHTMX(w, r, devID, portID, viewFace, "", err.Error(), false)
				return
			}
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "move_port", "device", dev.Name, fmt.Sprintf("port:%d -> %s", portID, portFace), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := fmt.Sprintf("Moved port on %s to %s", dev.Name, views.FormatPortFaceLabel(portFace))
	if portFace == "rear" && viewFace == "front" {
		msg = fmt.Sprintf("Moved port on %s to Rear — switch to Rear or Split view to cable it", dev.Name)
	}
	if isHTMX(r) {
		if r.FormValue("from") == "port" {
			s.renderPortInspectorHTMX(w, r, devID, portID, viewFace, msg, "", true)
			return
		}
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleUpdatePort(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	portID, err := parseID(r.PathValue("portId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))

	name := strings.TrimSpace(r.FormValue("name"))
	kind := strings.TrimSpace(r.FormValue("kind"))
	portFace := strings.TrimSpace(r.FormValue("port_face"))
	if portFace != "" && portFace != "front" && portFace != "rear" && portFace != "both" {
		http.Error(w, "invalid port_face", http.StatusBadRequest)
		return
	}
	speedMbps := -1
	if r.Form.Has("speed_mbps") {
		v, serr := strconv.Atoi(strings.TrimSpace(r.FormValue("speed_mbps")))
		if serr != nil || v < 0 || v > 400000 {
			if isHTMX(r) {
				if r.FormValue("from") == "port" {
					s.renderPortInspectorHTMX(w, r, devID, portID, viewFace, "", "Invalid port speed", false)
					return
				}
				s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", "", "Invalid port speed", false)
				return
			}
			redirectWithMsg(w, r, targetURL, "err", "invalid port speed")
			return
		}
		speedMbps = v
	}

	if err := s.store.UpdateDevicePortSpec(r.Context(), rackID, devID, portID, name, kind, portFace, speedMbps); err != nil {
		if isHTMX(r) {
			if r.FormValue("from") == "port" {
				s.renderPortInspectorHTMX(w, r, devID, portID, viewFace, "", err.Error(), false)
				return
			}
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	detail := fmt.Sprintf("port:%d", portID)
	if kind != "" {
		detail += " kind=" + store.NormalizePortKind(kind)
	}
	if speedMbps >= 0 {
		if speedMbps == 0 {
			detail += " speed=auto"
		} else {
			detail += " speed=" + views.FormatPortSpeed(speedMbps)
		}
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "update_port", "device", dev.Name, detail, "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := "Updated port on " + dev.Name
	if speedMbps > 0 {
		msg = fmt.Sprintf("Set port speed on %s to %s", dev.Name, views.FormatPortSpeed(speedMbps))
	}
	if isHTMX(r) {
		if r.FormValue("from") == "port" {
			s.renderPortInspectorHTMX(w, r, devID, portID, viewFace, msg, "", true)
			return
		}
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "ports", msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleSyncDeviceHardware(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	activeTab := normalizeInspectorTab(r.FormValue("tab"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))
	if s.isRackBlueprint(r.Context(), rackID) {
		msg := "Hardware sync is disabled on blueprint racks"
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, activeTab, "", msg, false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", msg)
		return
	}
	if dev.IntegrationID == nil || dev.ExternalID == "" {
		msg := dev.Name + " is not bound to a live integration"
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, activeTab, "", msg, false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", msg)
		return
	}
	if it, ierr := s.store.GetIntegration(r.Context(), *dev.IntegrationID); ierr == nil && it.Enabled {
		_ = s.ints.SyncOne(r.Context(), it)
	}
	s.ints.InvalidateHardwareCache(dev.ID)
	pCnt, dCnt, _, err := s.ints.SyncBoundDeviceHardware(r.Context(), dev, true)
	if err != nil {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, activeTab, "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "sync_device_hardware", "device", dev.Name, fmt.Sprintf("ports:%d drives:%d", pCnt, dCnt), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := fmt.Sprintf("Synced %s: %d ports, %d drives", dev.Name, pCnt, dCnt)
	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, activeTab, msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleCreateDeviceDrive(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))

	driveType := store.NormalizeDriveType(r.FormValue("drive_type"))
	sizeGB, _ := strconv.ParseFloat(strings.TrimSpace(r.FormValue("size_gb")), 64)
	var sizeBytes int64
	if sizeGB > 0 {
		sizeBytes = int64(sizeGB * 1_000_000_000)
	}
	rpm, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("rpm")))
	count, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("count")))
	if count < 1 {
		count = 1
	}
	if count > 24 {
		count = 24
	}
	baseName := strings.TrimSpace(r.FormValue("name"))
	model := strings.TrimSpace(r.FormValue("model"))
	iface := strings.TrimSpace(r.FormValue("interface"))
	pool := strings.TrimSpace(r.FormValue("pool"))

	if _, err := s.store.CreateDeviceDrivesBatch(r.Context(), rackID, devID, store.DeviceDrive{
		Name:      baseName,
		DriveType: driveType,
		Model:     model,
		Interface: iface,
		SizeBytes: sizeBytes,
		RPM:       rpm,
		Pool:      pool,
		Source:    "manual",
	}, count); err != nil {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "drives", "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "add_drive", "device", dev.Name, fmt.Sprintf("%dx %s", count, driveType), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := fmt.Sprintf("Added %d %s drive(s) to %s", count, strings.ToUpper(driveType), dev.Name)
	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "drives", msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func (s *Server) handleDeleteDeviceDrive(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	driveID, err := parseID(r.PathValue("driveId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.RackID != rackID {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))
	if err := s.store.DeleteDeviceDrive(r.Context(), rackID, devID, driveID); err != nil {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "drives", "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "delete_drive", "device", dev.Name, fmt.Sprintf("drive:%d", driveID), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := "Removed drive from " + dev.Name
	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "drives", msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
}

func parsePortAndSide(raw, fallbackSide string) (int64, string) {
	raw = strings.TrimSpace(raw)
	if left, right, ok := strings.Cut(raw, "|"); ok {
		id, _ := strconv.ParseInt(strings.TrimSpace(left), 10, 64)
		side := strings.ToLower(strings.TrimSpace(right))
		if side != "front" && side != "rear" {
			side = fallbackSide
		}
		return id, side
	}
	id, _ := strconv.ParseInt(raw, 10, 64)
	return id, fallbackSide
}

func (s *Server) handleCreateCable(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	portA, sideA := parsePortAndSide(r.FormValue("port_a_id"), strings.TrimSpace(r.FormValue("port_a_side")))
	portB, sideB := parsePortAndSide(r.FormValue("port_b_id"), strings.TrimSpace(r.FormValue("port_b_side")))
	lengthM, _ := strconv.ParseFloat(r.FormValue("length_m"), 64)

	_, err = s.store.CreateCable(r.Context(), store.Cable{
		RackID:    rackID,
		PortAID:   portA,
		PortASide: sideA,
		PortBID:   portB,
		PortBSide: sideB,
		CableType: r.FormValue("cable_type"),
		Color:     r.FormValue("color"),
		LengthM:   lengthM,
		Label:     r.FormValue("label"),
	})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrPortOccupied) {
			status = http.StatusConflict
		}
		http.Error(w, err.Error(), status)
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_cable", "rack", strconv.FormatInt(rackID, 10), r.FormValue("label"), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) buildCableInspector(ctx context.Context, rackID, cableID int64, viewFace, okMsg, errMsg string) (views.CableInspectorData, error) {
	rk, err := s.store.GetRack(ctx, rackID)
	if err != nil {
		return views.CableInspectorData{}, err
	}
	cable, err := s.store.GetCableInRack(ctx, rackID, cableID)
	if err != nil {
		return views.CableInspectorData{}, err
	}
	devs, _ := s.store.ListRackDevices(ctx, rackID)
	portsByDev, _ := s.store.ListRackPorts(ctx, rackID)
	allCables, _ := s.store.ListRackCables(ctx, rackID)
	occupied := make(map[string]int64, len(allCables)*2)
	for _, c := range allCables {
		occupied[views.PortSideKey(c.PortAID, c.PortASide)] = c.ID
		occupied[views.PortSideKey(c.PortBID, c.PortBSide)] = c.ID
	}
	return views.CableInspectorData{
		Rack:              rk,
		Cable:             cable,
		Devices:           devs,
		PortsByDev:        portsByDev,
		OccupiedPortSides: occupied,
		ViewFace:          normalizeFaceParam(viewFace),
		ActionResult:      okMsg,
		ActionError:       errMsg,
	}, nil
}

func (s *Server) handleCableInspector(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cableID, err := parseID(r.PathValue("cableId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := s.buildCableInspector(r.Context(), rackID, cableID, r.URL.Query().Get("face"), "", "")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.render(w, r, http.StatusOK, views.CableInspectorFragment(data))
}

func (s *Server) handleUpdateCable(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cableID, err := parseID(r.PathValue("cableId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cur, err := s.store.GetCableInRack(r.Context(), rackID, cableID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}

	isHTML := strings.Contains(r.Header.Get("Accept"), "text/html")
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))

	// Support moving a single cable end directly in Patch Mode via from_port_id + to_port_id (+ sides).
	fromPortID, fromSide := parsePortAndSide(r.FormValue("from_port_id"), strings.TrimSpace(r.FormValue("from_port_side")))
	toPortID, toSide := parsePortAndSide(r.FormValue("to_port_id"), strings.TrimSpace(r.FormValue("to_port_side")))
	if fromPortID > 0 && toPortID > 0 {
		autoLabel := fmt.Sprintf("%s:%s to %s:%s", cur.DeviceAName, cur.PortAName, cur.DeviceBName, cur.PortBName)
		matchA := cur.PortAID == fromPortID && (fromSide == "" || cur.PortASide == fromSide)
		matchB := cur.PortBID == fromPortID && (fromSide == "" || cur.PortBSide == fromSide)
		switch {
		case matchA:
			cur.PortAID = toPortID
			cur.PortASide = toSide
		case matchB:
			cur.PortBID = toPortID
			cur.PortBSide = toSide
		default:
			http.Error(w, "cable is not connected to source port", http.StatusBadRequest)
			return
		}
		// Keep custom user labels intact; refresh default auto-generated endpoint labels.
		if cur.Label == "" || cur.Label == autoLabel {
			if newLbl := strings.TrimSpace(r.FormValue("label")); newLbl != "" {
				cur.Label = newLbl
			}
		}
	} else {
		if r.FormValue("port_a_id") != "" {
			if pa, sa := parsePortAndSide(r.FormValue("port_a_id"), strings.TrimSpace(r.FormValue("port_a_side"))); pa > 0 {
				cur.PortAID = pa
				cur.PortASide = sa
			}
		}
		if r.FormValue("port_b_id") != "" {
			if pb, sb := parsePortAndSide(r.FormValue("port_b_id"), strings.TrimSpace(r.FormValue("port_b_side"))); pb > 0 {
				cur.PortBID = pb
				cur.PortBSide = sb
			}
		}
		if ct := strings.TrimSpace(r.FormValue("cable_type")); ct != "" {
			cur.CableType = ct
		}
		if col := strings.TrimSpace(r.FormValue("color")); col != "" {
			cur.Color = col
		}
		if lm, err := strconv.ParseFloat(r.FormValue("length_m"), 64); err == nil && lm > 0 {
			cur.LengthM = lm
		}
		if r.Form.Has("label") {
			cur.Label = strings.TrimSpace(r.FormValue("label"))
		}
		if r.Form.Has("notes") {
			cur.Notes = strings.TrimSpace(r.FormValue("notes"))
		}
	}

	if err := s.store.UpdateCable(r.Context(), cur); err != nil {
		if isHTMX(r) {
			if data, berr := s.buildCableInspector(r.Context(), rackID, cableID, viewFace, "", err.Error()); berr == nil {
				s.render(w, r, http.StatusOK, views.CableInspectorFragment(data))
				return
			}
		}
		if !isHTML {
			status := http.StatusBadRequest
			if errors.Is(err, store.ErrPortOccupied) {
				status = http.StatusConflict
			} else if errors.Is(err, store.ErrNotFound) {
				status = http.StatusNotFound
			}
			http.Error(w, err.Error(), status)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}

	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "update_cable", "rack", strconv.FormatInt(rackID, 10), fmt.Sprintf("cable:%d", cableID), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	if isHTMX(r) {
		if data, berr := s.buildCableInspector(r.Context(), rackID, cableID, viewFace, "Saved patch cable", ""); berr == nil {
			triggerRackDirty(w)
			s.render(w, r, http.StatusOK, views.CableInspectorFragment(data))
			return
		}
	}
	if !isHTML {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", "Updated patch cable")
}

func (s *Server) handleDeleteCable(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cableID, err := parseID(r.PathValue("cableId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	returnTab := strings.TrimSpace(r.FormValue("tab"))
	targetURL := fmt.Sprintf("/racks/%d?face=%s", rackID, url.QueryEscape(viewFace))
	if err := s.store.DeleteCableInRack(r.Context(), rackID, cableID); err != nil {
		if isHTMX(r) {
			s.renderRackOverviewHTMX(w, r, rackID, viewFace, returnTab, "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "delete_cable", "rack", strconv.FormatInt(rackID, 10), fmt.Sprintf("cable:%d", cableID), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	if isHTMX(r) {
		if fromPort, _ := strconv.ParseInt(r.FormValue("return_port_id"), 10, 64); fromPort > 0 {
			if fromDev, _ := strconv.ParseInt(r.FormValue("return_device_id"), 10, 64); fromDev > 0 {
				if dev, derr := s.store.GetDevice(r.Context(), fromDev); derr == nil && dev.RackID == rackID {
					s.renderPortInspectorHTMX(w, r, fromDev, fromPort, viewFace, "Removed patch cable", "", true)
					return
				}
			}
		}
		s.renderRackOverviewHTMX(w, r, rackID, viewFace, returnTab, "Removed patch cable", "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", "Removed patch cable")
}

func (s *Server) handleApplySuggestedCables(w http.ResponseWriter, r *http.Request) {
	rackID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	viewFace := normalizeFaceParam(r.FormValue("view_face"))
	if s.isRackBlueprint(r.Context(), rackID) {
		msg := "LLDP cable suggestions are disabled on blueprint racks"
		if isHTMX(r) {
			s.renderRackOverviewHTMX(w, r, rackID, viewFace, "overview", "", msg, false)
			return
		}
		redirectWithMsg(w, r, fmt.Sprintf("/racks/%d", rackID), "err", msg)
		return
	}
	devs, err := s.store.ListRackDevices(r.Context(), rackID)
	if err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/racks/%d", rackID), "err", err.Error())
		return
	}
	portsByDev, _ := s.store.ListRackPorts(r.Context(), rackID)
	existing, _ := s.store.ListRackCables(r.Context(), rackID)
	suggestions := s.computeSuggestedRackCables(devs, portsByDev, existing)

	applyAll := r.FormValue("apply_all") == "1"
	wantA, _ := strconv.ParseInt(r.FormValue("port_a_id"), 10, 64)
	wantB, _ := strconv.ParseInt(r.FormValue("port_b_id"), 10, 64)

	created := 0
	for _, sg := range suggestions {
		if !applyAll && !((sg.PortAID == wantA && sg.PortBID == wantB) || (sg.PortAID == wantB && sg.PortBID == wantA)) {
			continue
		}
		label := fmt.Sprintf("%s:%s — %s:%s (%s)", sg.DeviceAName, sg.PortAName, sg.DeviceBName, sg.PortBName, strings.ToUpper(sg.Source))
		if _, err := s.store.CreateCable(r.Context(), store.Cable{
			RackID:    rackID,
			PortAID:   sg.PortAID,
			PortBID:   sg.PortBID,
			CableType: sg.CableType,
			Color:     sg.Color,
			LengthM:   0.5,
			Label:     label,
		}); err == nil {
			created++
		}
	}
	if created == 0 {
		msg := "No eligible suggested cables applied (ports may already be cabled)"
		if isHTMX(r) {
			s.renderRackOverviewHTMX(w, r, rackID, viewFace, "overview", "", msg, false)
			return
		}
		redirectWithMsg(w, r, fmt.Sprintf("/racks/%d", rackID), "err", msg)
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "apply_lldp_cables", "rack", strconv.FormatInt(rackID, 10), fmt.Sprintf("applied %d suggested cable(s)", created), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	okMsg := fmt.Sprintf("Applied %d LLDP-discovered cable(s)", created)
	if isHTMX(r) {
		s.renderRackOverviewHTMX(w, r, rackID, viewFace, "overview", okMsg, "", true)
		return
	}
	redirectWithMsg(w, r, fmt.Sprintf("/racks/%d", rackID), "ok", okMsg)
}

// --- Custom Hardware Template Builder (P06) ---

func (s *Server) handleTemplatesPage(w http.ResponseWriter, r *http.Request) {
	templates, err := s.store.ListDeviceTemplates(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.TemplatesPage(s.pageMeta(r, "Hardware Templates", "templates"), templates))
}

func buildTemplatePortsFromForm(r *http.Request) []store.TemplatePort {
	rj45Count, _ := strconv.Atoi(r.FormValue("rj45_count"))
	rj45PoE := r.FormValue("rj45_poe") == "1"
	sfpCount, _ := strconv.Atoi(r.FormValue("sfp_count"))
	sfpKind := r.FormValue("sfp_kind")
	if sfpKind != "sfp" && sfpKind != "sfp_plus" && sfpKind != "sfp28" && sfpKind != "qsfp" {
		sfpKind = "sfp_plus"
	}
	keystoneCount, _ := strconv.Atoi(r.FormValue("keystone_count"))
	powerCount, _ := strconv.Atoi(r.FormValue("power_count"))
	ipmi := r.FormValue("has_ipmi") == "1"

	var ports []store.TemplatePort
	idx := 1
	for i := 1; i <= min(96, max(0, rj45Count)); i++ {
		ports = append(ports, store.TemplatePort{Idx: idx, Name: fmt.Sprintf("Port %d", i), Kind: "rj45", PoE: rj45PoE})
		idx++
	}
	for i := 1; i <= min(64, max(0, sfpCount)); i++ {
		label := "SFP+"
		switch sfpKind {
		case "sfp":
			label = "SFP"
		case "sfp28":
			label = "SFP28"
		case "qsfp":
			label = "QSFP"
		}
		ports = append(ports, store.TemplatePort{Idx: idx, Name: fmt.Sprintf("%s %d", label, i), Kind: sfpKind})
		idx++
	}
	for i := 1; i <= min(96, max(0, keystoneCount)); i++ {
		ports = append(ports, store.TemplatePort{Idx: idx, Name: fmt.Sprintf("K%02d", i), Kind: "keystone", Face: "both"})
		idx++
	}
	for i := 1; i <= min(48, max(0, powerCount)); i++ {
		ports = append(ports, store.TemplatePort{Idx: idx, Name: fmt.Sprintf("Outlet %d", i), Kind: "power"})
		idx++
	}
	if ipmi {
		ports = append(ports, store.TemplatePort{Idx: idx, Name: "IPMI / BMC", Kind: "rj45"})
	}
	return ports
}

func (s *Server) handleCreateTemplate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	uHeight, _ := strconv.Atoi(r.FormValue("u_height"))
	depthMM, _ := strconv.Atoi(r.FormValue("depth_mm"))
	weightKG, _ := strconv.ParseFloat(r.FormValue("weight_kg"), 64)
	wattageW, _ := strconv.Atoi(r.FormValue("wattage_w"))

	t, err := s.store.CreateDeviceTemplate(r.Context(), store.DeviceTemplate{
		Manufacturer: r.FormValue("manufacturer"),
		Model:        r.FormValue("model"),
		Category:     r.FormValue("category"),
		UHeight:      uHeight,
		DepthMM:      depthMM,
		WeightKG:     weightKG,
		WattageW:     wattageW,
		FaceStyle:    r.FormValue("face_style"),
		Ports:        buildTemplatePortsFromForm(r),
	})
	if err != nil {
		redirectWithMsg(w, r, "/templates", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_template", "template", t.Model, fmt.Sprintf("%dU, %d ports", t.UHeight, len(t.Ports)), "ok")
	redirectWithMsg(w, r, "/templates", "ok", "Template created: "+t.Model)
}

func (s *Server) handleUpdateTemplate(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	existing, err := s.store.GetDeviceTemplate(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	existing.Manufacturer = r.FormValue("manufacturer")
	existing.Model = r.FormValue("model")
	if cat := r.FormValue("category"); cat != "" {
		existing.Category = cat
	}
	if fs := r.FormValue("face_style"); fs != "" {
		existing.FaceStyle = fs
	}
	if v, err := strconv.Atoi(r.FormValue("u_height")); err == nil && v > 0 {
		existing.UHeight = v
	}
	if v, err := strconv.Atoi(r.FormValue("depth_mm")); err == nil && v >= 0 {
		existing.DepthMM = v
	}
	if v, err := strconv.ParseFloat(r.FormValue("weight_kg"), 64); err == nil && v >= 0 {
		existing.WeightKG = v
	}
	if v, err := strconv.Atoi(r.FormValue("wattage_w")); err == nil && v >= 0 {
		existing.WattageW = v
	}
	if r.FormValue("rebuild_ports") == "1" {
		existing.Ports = buildTemplatePortsFromForm(r)
	}
	if err := s.store.UpdateDeviceTemplate(r.Context(), existing); err != nil {
		redirectWithMsg(w, r, "/templates", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "update_template", "template", existing.Model, "", "ok")
	redirectWithMsg(w, r, "/templates", "ok", "Updated template "+existing.Model)
}

func (s *Server) handleDeleteTemplate(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	tmpl, _ := s.store.GetDeviceTemplate(r.Context(), id)
	if err := s.store.DeleteDeviceTemplate(r.Context(), id); err != nil {
		redirectWithMsg(w, r, "/templates", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "delete_template", "template", tmpl.Model, "", "ok")
	redirectWithMsg(w, r, "/templates", "ok", "Template deleted")
}

func normalizeFaceParam(face string) string {
	switch face {
	case "rear", "split":
		return face
	default:
		return "front"
	}
}
