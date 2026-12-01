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
	_ = s.store.RecordAudit(r.Context(), currentSession(r).Username, "create_dashboard", "dashboard", d.Name, "/d/"+d.Slug, "ok")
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
	redirectWithMsg(w, r, fmt.Sprintf("/dashboards/%d", id), "ok", "Dashboard settings saved")
}

func (s *Server) handleDeleteDashboard(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = s.store.DeleteDashboard(r.Context(), id)
	redirectWithMsg(w, r, "/dashboards", "ok", "Dashboard deleted")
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
	rackID, _ := strconv.ParseInt(r.FormValue("rack_id"), 10, 64)
	devID, _ := strconv.ParseInt(r.FormValue("device_id"), 10, 64)
	kind := r.FormValue("kind")

	cfg := widgetConfig{
		RackID:   rackID,
		DeviceID: devID,
		Compact:  true,
		Metric:   r.FormValue("metric"),
		Group:    strings.TrimSpace(r.FormValue("group")),
	}
	if kind == "quick_links" {
		cfg.Links = []views.QuickLink{
			{Label: "Racks", URL: "/racks", Desc: "Server rack elevation"},
			{Label: "IPAM", URL: "/ipam", Desc: "Subnets & VLANs"},
			{Label: "Probes", URL: "/probes", Desc: "Health monitors"},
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
	}

	rawCfg, _ := json.Marshal(cfg)
	_, err = s.store.CreateDashboardWidget(r.Context(), store.DashboardWidget{
		DashboardID: dashID,
		Title:       r.FormValue("title"),
		Kind:        kind,
		ColSpan:     colSpan,
		RowSpan:     2,
		ConfigJSON:  string(rawCfg),
	})
	if err != nil {
		redirectWithMsg(w, r, fmt.Sprintf("/dashboards/%d", dashID), "err", err.Error())
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/dashboards/%d", dashID), http.StatusSeeOther)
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
	_ = s.store.ReorderDashboardWidget(r.Context(), dashID, wid, r.FormValue("dir"))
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
	_ = s.store.UpdateWidgetLayout(r.Context(), wid, colSpan, 2, 0)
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
	_ = s.store.DeleteDashboardWidget(r.Context(), wid)
	http.Redirect(w, r, fmt.Sprintf("/dashboards/%d", dashID), http.StatusSeeOther)
}

// --- Credential-free Public Kiosk Dashboard Routes ---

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
	sseURL := fmt.Sprintf("/d/%s/events%s", d.Slug, q)
	fragURL := fmt.Sprintf("/d/%s/fragment%s", d.Slug, q)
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

func (s *Server) handlePublicDashboardEvents(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	d, err := s.store.GetDashboardBySlug(r.Context(), slug)
	if err != nil || !checkPublicDashboardAccess(d, r) {
		http.NotFound(w, r)
		return
	}
	s.streamSSE(w, r)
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

	return views.DashboardViewData{
		Dashboard: d,
		Widgets:   resolved,
		Racks:     racks,
		Devices:   devices,
		KioskMode: kiosk,
	}, nil
}

func (s *Server) resolveWidget(ctx context.Context, w store.DashboardWidget) views.WidgetRenderData {
	out := views.WidgetRenderData{Widget: w}
	var cfg widgetConfig
	_ = json.Unmarshal([]byte(w.ConfigJSON), &cfg)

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
		live, _ := s.store.LoadRackLiveState(ctx, []store.Device{dev})
		out.PortDevice = &dev
		out.PortList = ports
		out.LivePorts = live.Ports[dev.ID]

	case "metric_tile":
		out.Metric = s.evaluateMetric(ctx, cfg)

	case "probe_group":
		probes, _ := s.store.ListProbes(ctx)
		for _, p := range probes {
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
		devs, _ := s.store.ListRackDevices(ctx, cfg.RackID)
		live, _ := s.store.LoadRackLiveState(ctx, devs)
		var total float64
		for _, ld := range live.Devices {
			total += ld.PoETotalW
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
		live, _ := s.store.LoadRackLiveState(ctx, []store.Device{dev})
		ld, ok := live.Devices[dev.ID]
		if !ok {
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
			if !p.Enabled {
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
