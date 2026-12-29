package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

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
			if lp, ok := target.Live(lpMap); ok {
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
		Rack:              rk,
		Device:            dev,
		Port:              target,
		LivePort:          lpPtr,
		FrontCable:        frontCable,
		RearCable:         rearCable,
		CanPowerCycle:     canCycle,
		CanTogglePoE:      canTogglePoE,
		CanToggleAdmin:    canToggleAdmin,
		Require2FAOnFleet: sessionFromContext(ctx).Effective2FAOnFleet(),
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
		msg = fmt.Sprintf("Moved all ports on %s to the rear. The Rear view shows them.", dev.Name)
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
	msg := fmt.Sprintf("Added %s to %s", views.Plural(len(created), views.FormatPortKind(kind)+" port"), dev.Name)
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
	msg := fmt.Sprintf("Saved %s on %s", views.Plural(len(portIDs), "port"), dev.Name)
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
	msg := fmt.Sprintf("Removed %s from %s", views.Plural(len(portIDs), "port"), dev.Name)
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
		msg = fmt.Sprintf("Moved the port on %s to the rear. The Rear view shows it.", dev.Name)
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
	msg := "Saved the port on " + dev.Name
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
