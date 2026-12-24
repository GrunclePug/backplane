package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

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
		msg := "A blueprint has no live data to read"
		if isHTMX(r) {
			s.renderDeviceInspectorHTMX(w, r, devID, viewFace, activeTab, "", msg, false)
			return
		}
		redirectWithMsg(w, r, targetURL, "err", msg)
		return
	}
	if dev.IntegrationID == nil || dev.ExternalID == "" {
		msg := dev.Name + " isn't linked to an integration"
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
	msg := fmt.Sprintf("Read %s and %s from %s", views.Plural(pCnt, "port"), views.Plural(dCnt, "drive"), dev.Name)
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
	msg := fmt.Sprintf("Added %s to %s", views.Plural(count, views.DriveTypeLabel(driveType)+" drive"), dev.Name)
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
