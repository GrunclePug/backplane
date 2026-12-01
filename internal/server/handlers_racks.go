package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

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
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "create_site", "site", st.Name, "", "ok")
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
		live, _ := s.store.LoadRackLiveState(r.Context(), devs)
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

	rk, err := s.store.CreateRack(r.Context(), store.Rack{
		SiteID:       siteID,
		Name:         r.FormValue("name"),
		Location:     r.FormValue("location"),
		UHeight:      uHeight,
		DepthMM:      depthMM,
		PowerBudgetW: powerW,
		Numbering:    r.FormValue("numbering"),
	})
	if err != nil {
		redirectWithMsg(w, r, "/racks", "err", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "create_rack", "rack", rk.Name, fmt.Sprintf("%dU", rk.UHeight), "ok")
	http.Redirect(w, r, fmt.Sprintf("/racks/%d", rk.ID), http.StatusSeeOther)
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
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "delete_rack", "rack", rk.Name, "", "ok")
	redirectWithMsg(w, r, "/racks", "ok", "Rack deleted")
}

func (s *Server) loadRackViewData(ctx context.Context, rackID int64, face string, readOnly, compact bool) (views.RackViewData, error) {
	rk, err := s.store.GetRack(ctx, rackID)
	if err != nil {
		return views.RackViewData{}, err
	}
	if face != "rear" && face != "split" {
		face = "front"
	}
	devs, err := s.store.ListRackDevices(ctx, rackID)
	if err != nil {
		return views.RackViewData{}, err
	}
	portsByDev, err := s.store.ListRackPorts(ctx, rackID)
	if err != nil {
		return views.RackViewData{}, err
	}
	cables, err := s.store.ListRackCables(ctx, rackID)
	if err != nil {
		return views.RackViewData{}, err
	}
	live, err := s.store.LoadRackLiveState(ctx, devs)
	if err != nil {
		return views.RackViewData{}, err
	}

	var templates []store.DeviceTemplate
	var ints []store.Integration
	var liveDevs []store.LiveDevice
	if !readOnly {
		templates, _ = s.store.ListDeviceTemplates(ctx)
		ints, _ = s.store.ListIntegrations(ctx)
		liveDevs, _ = s.store.ListLiveDevices(ctx, 0)
	}

	var primaryRows, rearRows []views.RackRow
	if face == "split" {
		primaryRows = views.BuildRackRows(rk, devs, "front")
		rearRows = views.BuildRackRows(rk, devs, "rear")
	} else {
		primaryRows = views.BuildRackRows(rk, devs, face)
	}

	return views.RackViewData{
		Rack:         rk,
		Face:         face,
		Devices:      devs,
		Rows:         primaryRows,
		RearRows:     rearRows,
		PortsByDev:   portsByDev,
		Cables:       cables,
		Live:         live,
		Summary:      store.SummarizeRack(rk, devs, cables, live.Devices),
		Templates:    templates,
		Integrations: ints,
		LiveDevices:  liveDevs,
		ReadOnly:     readOnly,
		Compact:      compact,
	}, nil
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
	meta := s.pageMeta(r, data.Rack.Name, "racks")
	meta.FullBleed = true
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
	s.render(w, r, http.StatusOK, views.RackElevationsLiveFragment(data))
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

	uPos, _ := strconv.Atoi(r.FormValue("u_position"))
	if uPos <= 0 {
		uPos, err = s.store.FindFreeSlot(r.Context(), rackID, tmpl.UHeight, face)
		if err != nil {
			if r.Header.Get("Content-Type") == "application/x-www-form-urlencoded" && r.Header.Get("Accept") == "*/*" {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			redirectWithMsg(w, r, fmt.Sprintf("/racks/%d?face=%s", rackID, face), "err", err.Error())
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
		if errors.Is(err, store.ErrUCollision) {
			if r.Header.Get("X-Requested-With") != "" || !strings.Contains(r.Header.Get("Accept"), "text/html") {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
		}
		redirectWithMsg(w, r, fmt.Sprintf("/racks/%d?face=%s", rackID, face), "err", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "mount_device", "device", dev.Name, fmt.Sprintf("U%d (%dU)", dev.UPosition, dev.UHeight), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))

	if !strings.Contains(r.Header.Get("Accept"), "text/html") {
		w.WriteHeader(http.StatusCreated)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/racks/%d?face=%s", rackID, face), http.StatusSeeOther)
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
	if err != nil || uPos < 1 {
		http.Error(w, "invalid u_position", http.StatusBadRequest)
		return
	}
	face := r.FormValue("face")
	if err := s.store.MoveDevice(r.Context(), devID, uPos, face); err != nil {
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
	if err != nil {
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

	if err := s.store.UpdateDevice(r.Context(), dev); err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/racks/%d", rackID), "err", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "update_device", "device", dev.Name, fmt.Sprintf("U%d", dev.UPosition), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	redirectWithMsg(w, r, fmt.Sprintf("/racks/%d", rackID), "ok", "Updated "+dev.Name)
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
	dev, _ := s.store.GetDevice(r.Context(), devID)
	if err := s.store.DeleteDevice(r.Context(), devID); err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/racks/%d", rackID), "err", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "delete_device", "device", dev.Name, "", "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	redirectWithMsg(w, r, fmt.Sprintf("/racks/%d", rackID), "ok", "Removed "+dev.Name)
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
	liveState, _ := s.store.LoadRackLiveState(ctx, []store.Device{dev})
	liveDevs, _ := s.store.ListLiveDevices(ctx, 0)
	ints, _ := s.store.ListIntegrations(ctx)

	var ldPtr *store.LiveDevice
	if ld, ok := liveState.Devices[dev.ID]; ok {
		ldPtr = &ld
	}
	var intPtr *store.Integration
	if dev.IntegrationID != nil {
		if it, err := s.store.GetIntegration(ctx, *dev.IntegrationID); err == nil {
			intPtr = &it
		}
	}

	return views.DeviceInspectorData{
		Rack:         rk,
		Device:       dev,
		Ports:        ports,
		LiveDevice:   ldPtr,
		LivePorts:    liveState.Ports[dev.ID],
		Guests:       liveState.Guests[dev.ID],
		Pools:        liveState.Pools[dev.ID],
		Integrations: ints,
		LiveDevices:  liveDevs,
		Integration:  intPtr,
		ActionResult: actionMsg,
		ActionError:  actionErr,
	}, nil
}

func (s *Server) handleDeviceInspector(w http.ResponseWriter, r *http.Request) {
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := s.buildDeviceInspector(r.Context(), devID, "", "")
	if err != nil {
		http.NotFound(w, r)
		return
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
	if dev.IntegrationID != nil && dev.ExternalID != "" {
		if lpMap, err := s.store.ListLivePortsForDevice(ctx, *dev.IntegrationID, dev.ExternalID); err == nil {
			if lp, ok := lpMap[target.PortIdx]; ok {
				lpPtr = &lp
				if lp.PoEEnabled || lp.PoEActive {
					canCycle = true
				}
			}
		}
	}
	var cablePtr *store.Cable
	if cables, err := s.store.ListRackCables(ctx, rk.ID); err == nil {
		for i := range cables {
			if cables[i].PortAID == target.ID || cables[i].PortBID == target.ID {
				cablePtr = &cables[i]
				break
			}
		}
	}

	return views.PortInspectorData{
		Rack:          rk,
		Device:        dev,
		Port:          target,
		LivePort:      lpPtr,
		Cable:         cablePtr,
		CanPowerCycle: canCycle,
	}, nil
}

func (s *Server) handlePortInspector(w http.ResponseWriter, r *http.Request) {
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
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.render(w, r, http.StatusOK, views.PortInspectorFragment(data, "", ""))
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
	portA, _ := strconv.ParseInt(r.FormValue("port_a_id"), 10, 64)
	portB, _ := strconv.ParseInt(r.FormValue("port_b_id"), 10, 64)
	lengthM, _ := strconv.ParseFloat(r.FormValue("length_m"), 64)

	_, err = s.store.CreateCable(r.Context(), store.Cable{
		RackID:    rackID,
		PortAID:   portA,
		PortBID:   portB,
		CableType: r.FormValue("cable_type"),
		Color:     r.FormValue("color"),
		LengthM:   lengthM,
		Label:     r.FormValue("label"),
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "create_cable", "rack", strconv.FormatInt(rackID, 10), r.FormValue("label"), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	w.WriteHeader(http.StatusCreated)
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
	_ = s.store.DeleteCable(r.Context(), cableID)
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	http.Redirect(w, r, fmt.Sprintf("/racks/%d", rackID), http.StatusSeeOther)
}
