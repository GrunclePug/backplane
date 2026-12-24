package server

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// --- Custom Hardware Template Builder (P06) ---

func (s *Server) handleTemplatesPage(w http.ResponseWriter, r *http.Request) {
	templates, err := s.store.ListDeviceTemplates(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.TemplatesPage(s.pageMeta(r, "Hardware templates", "templates"), templates))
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
	power := "PSU"
	if (store.Device{Category: r.FormValue("category")}).GivesPower() {
		power = "Outlet"
	}
	for i := 1; i <= min(48, max(0, powerCount)); i++ {
		ports = append(ports, store.TemplatePort{Idx: idx, Name: fmt.Sprintf("%s %d", power, i), Kind: "power"})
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
	redirectWithMsg(w, r, "/templates", "ok", "Added "+t.Model)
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
	redirectWithMsg(w, r, "/templates", "ok", "Saved "+existing.Model)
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
	redirectWithMsg(w, r, "/templates", "ok", "Template removed")
}
