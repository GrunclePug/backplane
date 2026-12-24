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

// isCage reports whether a port takes a transceiver or DAC instead of a plug.
func isCage(kind string) bool {
	switch store.NormalizePortKind(kind) {
	case "sfp", "sfp_plus", "sfp28", "qsfp":
		return true
	}
	return false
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
		if store.NormalizePortKind(portA.Kind) == "power" || store.NormalizePortKind(portB.Kind) == "power" {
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

		// Only two cages take a DAC. An RJ45 or keystone end means copper, with a transceiver in the other end if needed.
		cType := "cat6a"
		color := "#3b82f6"
		if isCage(portA.Kind) && isCage(portB.Kind) {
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

func (s *Server) cableHint(ctx context.Context, rackID, cableID int64) string {
	c, err := s.store.GetCableInRack(ctx, rackID, cableID)
	if err != nil {
		return ""
	}
	return c.Hint()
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

	cableID, err := s.store.CreateCable(r.Context(), store.Cable{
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
	replyDone(w, http.StatusCreated, s.cableHint(r.Context(), rackID, cableID))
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

	hintBefore := cur.Hint()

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
		hint := s.cableHint(r.Context(), rackID, cableID)
		if hint == hintBefore {
			hint = ""
		}
		replyDone(w, http.StatusNoContent, hint)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", "Cable saved")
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
					s.renderPortInspectorHTMX(w, r, fromDev, fromPort, viewFace, "Cable removed", "", true)
					return
				}
			}
		}
		s.renderRackOverviewHTMX(w, r, rackID, viewFace, returnTab, "Cable removed", "", true)
		return
	}
	redirectWithMsg(w, r, targetURL, "ok", "Cable removed")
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
		msg := "A blueprint has no cables to suggest"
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
		msg := "Nothing to add. These ports have cables already."
		if isHTMX(r) {
			s.renderRackOverviewHTMX(w, r, rackID, viewFace, "overview", "", msg, false)
			return
		}
		redirectWithMsg(w, r, fmt.Sprintf("/racks/%d", rackID), "err", msg)
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "apply_lldp_cables", "rack", strconv.FormatInt(rackID, 10), fmt.Sprintf("applied %d suggested cable(s)", created), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	okMsg := "Added " + views.Plural(created, "cable")
	if isHTMX(r) {
		s.renderRackOverviewHTMX(w, r, rackID, viewFace, "overview", okMsg, "", true)
		return
	}
	redirectWithMsg(w, r, fmt.Sprintf("/racks/%d", rackID), "ok", okMsg)
}
