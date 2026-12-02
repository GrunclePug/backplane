package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

type widgetConfig struct {
	RackID   int64             `json:"rack_id,omitempty"`
	DeviceID int64             `json:"device_id,omitempty"`
	Compact  bool              `json:"compact,omitempty"`
	Metric   string            `json:"metric,omitempty"`
	Unit     string            `json:"unit,omitempty"`
	Warn     float64           `json:"warn,omitempty"`
	Danger   float64           `json:"danger,omitempty"`
	Group    string            `json:"group,omitempty"`
	Links    []views.QuickLink `json:"links,omitempty"`
}

func (s *Server) handleDashboardsIndex(w http.ResponseWriter, r *http.Request) {
	dashes, err := s.store.ListDashboards(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.DashboardsIndexPage(s.pageMeta(r, "Dashboards", "dashboards"), dashes))
}

func (s *Server) handleCreateDashboard(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	d, err := s.store.CreateDashboard(r.Context(), store.Dashboard{
		Name:        r.FormValue("name"),
		Slug:        r.FormValue("slug"),
		Description: r.FormValue("description"),
		IsPublic:    r.FormValue("is_public") == "1",
		AccessToken: r.FormValue("access_token"),
		RefreshSec:  10,
		Columns:     12,
	})
	if err != nil {
		redirectWithMsg(w, r, "/dashboards", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_dashboard", "dashboard", d.Name, "/d/"+d.Slug, "ok")
	http.Redirect(w, r, fmt.Sprintf("/dashboards/%d", d.ID), http.StatusSeeOther)
}

func (s *Server) handleDashboardEditor(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := s.buildDashboardView(r.Context(), id, false)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.DashboardEditorPage(s.pageMeta(r, data.Dashboard.Name, "dashboards"), data))
}

func (s *Server) handleDashboardFragment(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := s.buildDashboardView(r.Context(), id, false)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.render(w, r, http.StatusOK, views.DashboardGridFragment(data))
}

func (s *Server) handleUpdateDashboard(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	refreshSec, _ := strconv.Atoi(r.FormValue("refresh_sec"))
	err = s.store.UpdateDashboard(r.Context(), store.Dashboard{
		ID:          id,
		Name:        r.FormValue("name"),
		Slug:        r.FormValue("slug"),
		Description: r.FormValue("description"),
		IsPublic:    r.FormValue("is_public") == "1",
		AccessToken: r.FormValue("access_token"),
		RefreshSec:  refreshSec,
		Columns:     12,
	})
	if err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/dashboards/%d", id), "err", err.Error())
		return
	}
	// Notify any open kiosk SSE streams to re-check is_public / access_token immediately.
	s.broker.Publish(fmt.Sprintf("dashboard-auth:%d", id), "recheck")
	s.broker.Publish(fmt.Sprintf("dashboard:%d", id), "updated")
	redirectWithMsg(w, r, fmt.Sprintf("/dashboards/%d", id), "ok", "Dashboard settings saved")
}

func (s *Server) handleDeleteDashboard(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.store.DeleteDashboard(r.Context(), id); err != nil {
		redirectWithMsg(w, r, "/dashboards", "err", err.Error())
		return
	}
	s.broker.Publish(fmt.Sprintf("dashboard-auth:%d", id), "deleted")
	redirectWithMsg(w, r, "/dashboards", "ok", "Dashboard deleted")
}

func parseQuickLinksLines(raw string) []views.QuickLink {
	var out []views.QuickLink
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		label := strings.TrimSpace(parts[0])
		href := "/"
		desc := ""
		if len(parts) >= 2 {
			href = strings.TrimSpace(parts[1])
		}
		if len(parts) >= 3 {
			desc = strings.TrimSpace(parts[2])
		}
		if label == "" {
			continue
		}
		out = append(out, views.QuickLink{Label: label, URL: href, Desc: desc})
	}
	return out
}

func (s *Server) handleCreateWidget(w http.ResponseWriter, r *http.Request) {
	dashID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	colSpan, _ := strconv.Atoi(r.FormValue("col_span"))
	rowSpan, _ := strconv.Atoi(r.FormValue("row_span"))
	rackID, _ := strconv.ParseInt(r.FormValue("rack_id"), 10, 64)
	devID, _ := strconv.ParseInt(r.FormValue("device_id"), 10, 64)
	kind := r.FormValue("kind")

	if rowSpan < 1 {
		if kind == "rack_elevation" {
			rowSpan = 4
		} else {
			rowSpan = 2
		}
	}

	cfg := widgetConfig{
		RackID:   rackID,
		DeviceID: devID,
		Compact:  true,
		Metric:   r.FormValue("metric"),
		Group:    strings.TrimSpace(r.FormValue("group")),
	}
	if kind == "quick_links" {
		if linksRaw := strings.TrimSpace(r.FormValue("links_text")); linksRaw != "" {
			cfg.Links = parseQuickLinksLines(linksRaw)
		} else {
			cfg.Links = []views.QuickLink{
				{Label: "Racks", URL: "/racks", Desc: "Server rack elevation"},
				{Label: "IPAM", URL: "/ipam", Desc: "Subnets & VLANs"},
				{Label: "Probes", URL: "/probes", Desc: "Health monitors"},
			}
		}
	}
	if kind == "metric_tile" {
		switch cfg.Metric {
		case "rack_poe_w":
			cfg.Unit = "W"
			cfg.Warn = 250
			cfg.Danger = 400
		case "device_cpu", "device_mem":
			cfg.Unit = "%"
			cfg.Warn = 75
			cfg.Danger = 90
		case "device_rx":
			cfg.Unit = "Mbps"
			cfg.Warn = 800
			cfg.Danger = 950
		}
		if v, err := strconv.ParseFloat(r.FormValue("warn"), 64); err == nil && v > 0 {
			cfg.Warn = v
		}
		if v, err := strconv.ParseFloat(r.FormValue("danger"), 64); err == nil && v > 0 {
			cfg.Danger = v
		}
	}

	rawCfg, _ := json.Marshal(cfg)
	_, err = s.store.CreateDashboardWidget(r.Context(), store.DashboardWidget{
		DashboardID: dashID,
		Title:       r.FormValue("title"),
		Kind:        kind,
		ColSpan:     colSpan,
		RowSpan:     rowSpan,
		ConfigJSON:  string(rawCfg),
	})
	if err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/dashboards/%d", dashID), "err", err.Error())
		return
	}
	s.broker.Publish(fmt.Sprintf("dashboard:%d", dashID), "updated")
	http.Redirect(w, r, fmt.Sprintf("/dashboards/%d", dashID), http.StatusSeeOther)
}

func (s *Server) handleUpdateWidget(w http.ResponseWriter, r *http.Request) {
	dashID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	wid, err := parseID(r.PathValue("wid"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	existing, err := s.store.GetDashboardWidget(r.Context(), dashID, wid)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}

	var cfg widgetConfig
	_ = json.Unmarshal([]byte(existing.ConfigJSON), &cfg)

	if v, err := strconv.ParseInt(r.FormValue("rack_id"), 10, 64); err == nil && v > 0 {
		cfg.RackID = v
	}
	if v, err := strconv.ParseInt(r.FormValue("device_id"), 10, 64); err == nil && v > 0 {
		cfg.DeviceID = v
	}
	if m := strings.TrimSpace(r.FormValue("metric")); m != "" {
		cfg.Metric = m
	}
	if _, hasGroup := r.Form["group"]; hasGroup {
		cfg.Group = strings.TrimSpace(r.FormValue("group"))
	}
	if rawWarn := strings.TrimSpace(r.FormValue("warn")); rawWarn != "" {
		if v, err := strconv.ParseFloat(rawWarn, 64); err == nil {
			cfg.Warn = v
		}
	}
	if rawDanger := strings.TrimSpace(r.FormValue("danger")); rawDanger != "" {
		if v, err := strconv.ParseFloat(rawDanger, 64); err == nil {
			cfg.Danger = v
		}
	}
	if existing.Kind == "quick_links" {
		if _, hasLinks := r.Form["links_text"]; hasLinks {
			cfg.Links = parseQuickLinksLines(r.FormValue("links_text"))
		}
	}

	colSpan := existing.ColSpan
	if v, err := strconv.Atoi(r.FormValue("col_span")); err == nil && v >= 2 {
		colSpan = v
	}
	rowSpan := existing.RowSpan
	if v, err := strconv.Atoi(r.FormValue("row_span")); err == nil && v >= 1 {
		rowSpan = v
	}
	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" {
		title = existing.Title
	}
	rawCfg, _ := json.Marshal(cfg)

	err = s.store.UpdateDashboardWidget(r.Context(), store.DashboardWidget{
		ID:          wid,
		DashboardID: dashID,
		Title:       title,
		Kind:        existing.Kind,
		ColSpan:     colSpan,
		RowSpan:     rowSpan,
		ConfigJSON:  string(rawCfg),
	})
	if err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/dashboards/%d", dashID), "err", err.Error())
		return
	}
	s.broker.Publish(fmt.Sprintf("dashboard:%d", dashID), "updated")
	redirectWithMsg(w, r, fmt.Sprintf("/dashboards/%d", dashID), "ok", "Updated widget "+title)
}

func (s *Server) handleMoveWidget(w http.ResponseWriter, r *http.Request) {
	dashID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	wid, err := parseID(r.PathValue("wid"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	if err := s.store.ReorderDashboardWidget(r.Context(), dashID, wid, r.FormValue("dir")); err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/dashboards/%d", dashID), "err", err.Error())
		return
	}
	s.broker.Publish(fmt.Sprintf("dashboard:%d", dashID), "updated")
	http.Redirect(w, r, fmt.Sprintf("/dashboards/%d", dashID), http.StatusSeeOther)
}

func (s *Server) handleResizeWidget(w http.ResponseWriter, r *http.Request) {
	dashID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	wid, err := parseID(r.PathValue("wid"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	colSpan, _ := strconv.Atoi(r.FormValue("col_span"))
	if err := s.store.ResizeDashboardWidget(r.Context(), dashID, wid, colSpan); err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/dashboards/%d", dashID), "err", err.Error())
		return
	}
	s.broker.Publish(fmt.Sprintf("dashboard:%d", dashID), "updated")
	http.Redirect(w, r, fmt.Sprintf("/dashboards/%d", dashID), http.StatusSeeOther)
}

func (s *Server) handleDeleteWidget(w http.ResponseWriter, r *http.Request) {
	dashID, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	wid, err := parseID(r.PathValue("wid"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.store.DeleteDashboardWidgetInDashboard(r.Context(), dashID, wid); err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/dashboards/%d", dashID), "err", err.Error())
		return
	}
	s.broker.Publish(fmt.Sprintf("dashboard:%d", dashID), "updated")
	http.Redirect(w, r, fmt.Sprintf("/dashboards/%d", dashID), http.StatusSeeOther)
}

// --- Credential-free Public Kiosk Dashboard Routes (trusted LAN wall displays) ---

func (s *Server) handlePublicDashboard(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	d, err := s.store.GetDashboardBySlug(r.Context(), slug)
	if err != nil || !checkPublicDashboardAccess(d, r) {
		http.NotFound(w, r)
		return
	}
	data, err := s.buildDashboardView(r.Context(), d.ID, true)
	if err != nil {
		http.Error(w, "could not load dashboard", http.StatusInternalServerError)
		return
	}
	q := ""
	if d.AccessToken != "" {
		q = "?token=" + url.QueryEscape(d.AccessToken)
	}
	escSlug := url.PathEscape(d.Slug)
	sseURL := fmt.Sprintf("/d/%s/events%s", escSlug, q)
	fragURL := fmt.Sprintf("/d/%s/fragment%s", escSlug, q)
	s.render(w, r, http.StatusOK, views.KioskDashboardPage(data, sseURL, fragURL))
}

func (s *Server) handlePublicDashboardFragment(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	d, err := s.store.GetDashboardBySlug(r.Context(), slug)
	if err != nil || !checkPublicDashboardAccess(d, r) {
		http.NotFound(w, r)
		return
	}
	data, err := s.buildDashboardView(r.Context(), d.ID, true)
	if err != nil {
		http.Error(w, "could not load dashboard", http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.DashboardGridFragment(data))
}

func (s *Server) handlePublicDashboardTelemetryJSON(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	d, err := s.store.GetDashboardBySlug(r.Context(), slug)
	if err != nil || !checkPublicDashboardAccess(d, r) {
		http.NotFound(w, r)
		return
	}
	data, err := s.buildDashboardView(r.Context(), d.ID, true)
	if err != nil {
		http.Error(w, "could not load dashboard", http.StatusInternalServerError)
		return
	}
	metrics := make(map[int64]*views.MetricTileData)
	for _, wd := range data.Widgets {
		if wd.Metric != nil {
			metrics[wd.Widget.ID] = wd.Metric
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"dashboard_id": d.ID,
		"slug":         d.Slug,
		"metrics":      metrics,
	})
}

func (s *Server) handlePublicDashboardEvents(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	d, err := s.store.GetDashboardBySlug(r.Context(), slug)
	if err != nil || !checkPublicDashboardAccess(d, r) {
		http.NotFound(w, r)
		return
	}
	dashID := d.ID
	topics := []string{
		"live",
		"probes",
		"alerts",
		fmt.Sprintf("dashboard:%d", dashID),
		fmt.Sprintf("dashboard-auth:%d", dashID),
	}
	authCheck := func() bool {
		latest, err := s.store.GetDashboard(r.Context(), dashID)
		if err != nil {
			return false
		}
		return checkPublicDashboardAccess(latest, r)
	}
	s.streamSSE(w, r, topics, authCheck)
}

func (s *Server) buildDashboardView(ctx context.Context, dashID int64, kiosk bool) (views.DashboardViewData, error) {
	d, err := s.store.GetDashboard(ctx, dashID)
	if err != nil {
		return views.DashboardViewData{}, err
	}
	widgets, err := s.store.ListDashboardWidgets(ctx, dashID)
	if err != nil {
		return views.DashboardViewData{}, err
	}

	resolved := make([]views.WidgetRenderData, 0, len(widgets))
	for _, w := range widgets {
		resolved = append(resolved, s.resolveWidget(ctx, w))
	}

	var racks []store.Rack
	var devices []store.Device
	if !kiosk {
		racks, _ = s.store.ListRacks(ctx)
		devices, _ = s.store.ListAllDevices(ctx)
	}

	pubURL := "/d/" + url.PathEscape(d.Slug)
	if d.AccessToken != "" {
		pubURL += "?token=" + url.QueryEscape(d.AccessToken)
	}

	return views.DashboardViewData{
		Dashboard: d,
		Widgets:   resolved,
		Racks:     racks,
		Devices:   devices,
		KioskMode: kiosk,
		PublicURL: pubURL,
	}, nil
}

func (s *Server) resolveWidget(ctx context.Context, w store.DashboardWidget) views.WidgetRenderData {
	var cfg widgetConfig
	_ = json.Unmarshal([]byte(w.ConfigJSON), &cfg)

	out := views.WidgetRenderData{
		Widget: w,
		Edit: views.WidgetEditValues{
			RackID:    cfg.RackID,
			DeviceID:  cfg.DeviceID,
			Metric:    cfg.Metric,
			Unit:      cfg.Unit,
			Warn:      cfg.Warn,
			Danger:    cfg.Danger,
			Group:     cfg.Group,
			LinksText: views.FormatQuickLinksLines(cfg.Links),
		},
	}

	switch w.Kind {
	case "rack_elevation":
		rackID := cfg.RackID
		if rackID == 0 {
			if racks, err := s.store.ListRacks(ctx); err == nil && len(racks) > 0 {
				rackID = racks[0].ID
			}
		}
		if rackID == 0 {
			out.ErrorMsg = "No rack selected"
			return out
		}
		rd, err := s.loadRackViewData(ctx, rackID, "front", true, true)
		if err != nil {
			out.ErrorMsg = "Rack not found"
			return out
		}
		out.RackData = &rd

	case "device_ports":
		if cfg.DeviceID == 0 {
			out.ErrorMsg = "No switch/device selected"
			return out
		}
		dev, err := s.store.GetDevice(ctx, cfg.DeviceID)
		if err != nil {
			out.ErrorMsg = "Device not found"
			return out
		}
		ports, _ := s.store.ListDevicePorts(ctx, dev.ID)
		out.PortDevice = &dev
		out.PortList = ports
		if !s.isRackBlueprint(ctx, dev.RackID) {
			live := s.ints.Live().LoadRackLiveState([]store.Device{dev}, nil)
			out.LivePorts = live.Ports[dev.ID]
		}

	case "metric_tile":
		out.Metric = s.evaluateMetric(ctx, cfg)

	case "probe_group":
		probes, _ := s.store.ListProbes(ctx)
		for _, p := range probes {
			if p.BlueprintRack {
				continue
			}
			if cfg.Group != "" && !strings.EqualFold(p.GroupName, cfg.Group) {
				continue
			}
			out.Probes = append(out.Probes, p)
		}

	case "quick_links":
		out.Links = cfg.Links

	case "ipam_summary":
		nets, _ := s.store.ListNetworks(ctx)
		out.Networks = nets

	case "alerts_feed":
		alerts, _ := s.store.ListAlerts(ctx, 10)
		out.Alerts = alerts

	case "wan_health":
		out.WANs = s.ints.Live().ListWANs()

	case "wifi_overview":
		out.WLANs = s.ints.Live().ListWLANs()
		out.Radios = s.ints.Live().ListAllRadios()
		devNames := make(map[string]string)
		for _, ld := range s.ints.Live().ListDevices(0) {
			devNames[ld.ExternalID] = ld.Name
		}
		out.RadioDevNames = devNames

	case "power_outlets":
		if cfg.DeviceID > 0 {
			if dev, err := s.store.GetDevice(ctx, cfg.DeviceID); err == nil && dev.IntegrationID != nil && dev.ExternalID != "" {
				if s.isRackBlueprint(ctx, dev.RackID) {
					out.ErrorMsg = "Selected device is in a Blueprint rack (live controls disabled)"
				} else {
					out.OutletDevName = dev.Name
					out.Outlets = s.ints.Live().ListOutletsForDevice(*dev.IntegrationID, dev.ExternalID)
				}
			} else {
				out.ErrorMsg = "Selected device not bound to a controllable power integration"
			}
		} else {
			// Default to the first live device that exposes outlets (e.g. USP-PDU-Pro or USP-Plug).
			for _, ld := range s.ints.Live().ListDevices(0) {
				if outlets := s.ints.Live().ListOutletsForDevice(ld.IntegrationID, ld.ExternalID); len(outlets) > 0 {
					out.OutletDevName = ld.Name
					out.Outlets = outlets
					break
				}
			}
		}
	}
	return out
}

func (s *Server) evaluateMetric(ctx context.Context, cfg widgetConfig) *views.MetricTileData {
	evalStatus := func(val float64) string {
		if cfg.Danger > 0 && val >= cfg.Danger {
			return "danger"
		}
		if cfg.Warn > 0 && val >= cfg.Warn {
			return "warn"
		}
		return "good"
	}

	switch cfg.Metric {
	case "rack_poe_w":
		if cfg.RackID == 0 {
			return &views.MetricTileData{Value: "—", Sublabel: "No rack selected", Status: "neutral"}
		}
		if s.isRackBlueprint(ctx, cfg.RackID) {
			return &views.MetricTileData{Value: "—", Sublabel: "Blueprint rack (static plan)", Status: "neutral"}
		}
		devs, _ := s.store.ListRackDevices(ctx, cfg.RackID)
		live := s.ints.Live().LoadRackLiveState(devs, nil)
		var total float64
		known := false
		for _, ld := range live.Devices {
			if ld.PoEWattsKnown {
				known = true
				total += ld.PoETotalW
			}
		}
		if !known {
			if s.isAnyIntegrationWarmingUp(ctx, devs) {
				return &views.MetricTileData{Value: "SYNCING", Sublabel: "Waiting for first poll", Status: "neutral"}
			}
			return &views.MetricTileData{Value: "—", Sublabel: "PoE watts unavailable (v1 API)", Status: "neutral"}
		}
		return &views.MetricTileData{
			Value:    fmt.Sprintf("%.1f W", total),
			Sublabel: "Active PoE draw",
			Status:   evalStatus(total),
		}

	case "device_cpu", "device_mem", "device_rx":
		if cfg.DeviceID == 0 {
			return &views.MetricTileData{Value: "—", Sublabel: "No device selected", Status: "neutral"}
		}
		dev, err := s.store.GetDevice(ctx, cfg.DeviceID)
		if err != nil {
			return &views.MetricTileData{Value: "N/A", Sublabel: "Device missing", Status: "danger"}
		}
		if s.isRackBlueprint(ctx, dev.RackID) {
			return &views.MetricTileData{Value: "—", Sublabel: dev.Name + " (Blueprint)", Status: "neutral"}
		}
		live := s.ints.Live().LoadRackLiveState([]store.Device{dev}, nil)
		ld, ok := live.Devices[dev.ID]
		if !ok {
			if s.isAnyIntegrationWarmingUp(ctx, []store.Device{dev}) {
				return &views.MetricTileData{Value: "SYNCING", Sublabel: dev.Name + " (warming up)", Status: "neutral"}
			}
			return &views.MetricTileData{Value: "OFFLINE", Sublabel: dev.Name, Status: "danger"}
		}
		switch cfg.Metric {
		case "device_cpu":
			return &views.MetricTileData{Value: fmt.Sprintf("%.1f%%", ld.CPUPct), Sublabel: dev.Name + " CPU", Status: evalStatus(ld.CPUPct)}
		case "device_mem":
			return &views.MetricTileData{Value: fmt.Sprintf("%.1f%%", ld.MemPct), Sublabel: dev.Name + " RAM", Status: evalStatus(ld.MemPct)}
		default:
			mbps := float64(ld.UplinkRxBps) / 1_000_000.0
			return &views.MetricTileData{Value: views.FormatBps(ld.UplinkRxBps), Sublabel: dev.Name + " Uplink Rx", Status: evalStatus(mbps)}
		}

	case "probes_up":
		probes, _ := s.store.ListProbes(ctx)
		up, total := 0, 0
		for _, p := range probes {
			if !p.Enabled || p.BlueprintRack {
				continue
			}
			total++
			if p.LastStatus == "up" {
				up++
			}
		}
		st := "good"
		if total > 0 && up < total {
			st = "danger"
		}
		return &views.MetricTileData{
			Value:    fmt.Sprintf("%d / %d", up, total),
			Sublabel: "Enabled probes healthy",
			Status:   st,
		}

	default:
		return &views.MetricTileData{Value: "—", Sublabel: "Unconfigured metric", Status: "neutral"}
	}
}
