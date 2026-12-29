package server

import (
	"context"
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

func normalizeInspectorTab(tab string) string {
	switch strings.TrimSpace(tab) {
	case "ports", "drives", "devices", "outlets", "arcus", "settings":
		return strings.TrimSpace(tab)
	default:
		return "overview"
	}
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
	redirectWithMsg(w, r, targetURL, "ok", "Saved "+dev.Name)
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

	var fleetHostPtr *views.FleetRackSummaryData
	var containers []store.LiveContainer
	if !rk.IsBlueprint() {
		containers = s.containersOn(ctx, dev, liveState)
		if mh, err := s.store.GetManagedHostByDeviceID(ctx, dev.ID); err == nil {
			if sum, sErr := s.buildFleetRackSummary(ctx, mh.ID); sErr == nil {
				fleetHostPtr = sum
			}
		}
	}

	var dnsNames []string
	if !rk.IsBlueprint() {
		dnsNames = s.dnsNamesOf(rk.SiteID, dev.MgmtIP)
	}
	portsByDev, _ := s.store.ListRackPorts(ctx, dev.RackID)

	guestMachines := map[int]*views.FleetRackSummaryData{}
	if !rk.IsBlueprint() && len(liveState.Guests[dev.ID]) > 0 {
		hosts, err := s.store.ListManagedHosts(ctx)
		if err != nil {
			return views.DeviceInspectorData{}, err
		}
		for _, h := range hosts {
			if h.Guest == nil || !slices.ContainsFunc(liveState.Guests[dev.ID], func(g store.LiveGuest) bool { return g.Ref() == *h.Guest }) {
				continue
			}
			if m, err := s.buildFleetRackSummary(ctx, h.ID); err == nil { // or it was removed just now
				guestMachines[h.Guest.VMID] = m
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
		Power:             store.NewPowerMap(rackDevs, portsByDev, rackCables, liveState),
		Radios:            liveState.Radios[dev.ID],
		Guests:            liveState.Guests[dev.ID],
		GuestMachines:     guestMachines,
		Require2FAOnFleet: sessionFromContext(ctx).Effective2FAOnFleet(),
		Containers:        containers,
		Pools:             liveState.Pools[dev.ID],
		Probes:            liveState.ProbesByDev[dev.ID],
		DNSNames:          dnsNames,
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

func (s *Server) handlePlugIn(w http.ResponseWriter, r *http.Request) {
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
	portID, _ := strconv.ParseInt(r.FormValue("port_id"), 10, 64)
	outletID, _ := strconv.ParseInt(r.FormValue("outlet_id"), 10, 64)

	if err := s.store.PlugIn(r.Context(), rackID, devID, portID, outletID); err != nil {
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "overview", "", err.Error(), false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_cable", "rack", strconv.FormatInt(rackID, 10), dev.Name+" to an outlet", "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	msg := "Plugged in " + dev.Name
	if isHTMX(r) {
		s.renderDeviceInspectorHTMX(w, r, devID, viewFace, "overview", msg, "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", msg)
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
	msg := fmt.Sprintf("%s takes %dU now", dev.Name, dev.UHeight)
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
	msg := fmt.Sprintf("%s has its own place in the rack now", dev.Name)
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
