package server

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) handleIntegrationsPage(w http.ResponseWriter, r *http.Request) {
	sites, _ := s.store.ListSites(r.Context())
	racks, _ := s.store.ListRacks(r.Context())
	ints, err := s.store.ListIntegrations(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	liveDevs := s.ints.Live().ListDevices(0)
	clients := s.ints.Live().ListClients()
	snaps := s.ints.Live().AllSnapshots()

	rackNameByID := make(map[int64]string, len(racks))
	blueprintRack := make(map[int64]bool, len(racks))
	liveRacks := make([]store.Rack, 0, len(racks))
	for _, rk := range racks {
		rackNameByID[rk.ID] = rk.Name
		if rk.IsBlueprint() {
			blueprintRack[rk.ID] = true
		} else {
			liveRacks = append(liveRacks, rk)
		}
	}
	allDevs, _ := s.store.ListAllDevices(r.Context())
	devNameByID := make(map[int64]string, len(allDevs))
	for _, d := range allDevs {
		devNameByID[d.ID] = d.Name
	}
	mounted := make(map[string]views.MountedDeviceRef)
	for _, d := range allDevs {
		if blueprintRack[d.RackID] || d.IntegrationID == nil || d.ExternalID == "" {
			continue
		}
		parentName := ""
		if d.ParentDeviceID != nil {
			parentName = devNameByID[*d.ParentDeviceID]
		}
		key := views.MountedBindingKey(*d.IntegrationID, d.ExternalID)
		mounted[key] = views.MountedDeviceRef{
			RackID:     d.RackID,
			RackName:   rackNameByID[d.RackID],
			DeviceID:   d.ID,
			DeviceName: d.Name,
			ParentName: parentName,
			UPosition:  d.UPosition,
			UHeight:    d.UHeight,
		}
	}

	statuses := make(map[int64]views.IntegrationStatusView, len(snaps))
	for id, snap := range snaps {
		st := views.IntegrationStatusView{
			WarmedUp:      snap.WarmedUp,
			LastError:     snap.LastError,
			PartialErrors: snap.PartialErrors,
			Capabilities:  snap.Capabilities,
			DeviceCount:   len(snap.Devices),
			DNSRecords:    len(snap.DNSRecords),
			Leases:        len(snap.Leases),
		}
		if !snap.LastSuccessAt.IsZero() {
			t := snap.LastSuccessAt
			st.LastSuccessAt = &t
		}
		statuses[id] = st
	}

	s.render(w, r, http.StatusOK, views.IntegrationsPage(
		s.pageMeta(r, "Integrations", "integrations"),
		sites, liveRacks, ints, liveDevs, clients, statuses, mounted,
	))
}

func (s *Server) handleCreateIntegration(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	siteID, _ := strconv.ParseInt(r.FormValue("site_id"), 10, 64)
	pollSec, _ := strconv.Atoi(r.FormValue("poll_interval_sec"))

	kind := r.FormValue("kind")
	siteRef := strings.TrimSpace(r.FormValue("site_ref"))
	localPass := r.FormValue("local_password")
	if kind == "snmp" {
		if snmpVer := strings.TrimSpace(r.FormValue("snmp_version")); snmpVer != "" && siteRef == "" {
			siteRef = integrations.FormatSNMPProfile(snmpVer, r.FormValue("snmp_auth_proto"), r.FormValue("snmp_priv_proto"))
		}
		if privPass := strings.TrimSpace(r.FormValue("snmp_priv_password")); privPass != "" {
			localPass = privPass
		}
	}

	it, err := s.store.CreateIntegration(r.Context(), store.Integration{
		SiteID:          siteID,
		Name:            r.FormValue("name"),
		Kind:            kind,
		BaseURL:         r.FormValue("base_url"),
		SiteRef:         siteRef,
		Username:        r.FormValue("username"),
		APIKey:          r.FormValue("api_key"),
		LocalUsername:   r.FormValue("local_username"),
		LocalPassword:   localPass,
		InsecureTLS:     r.FormValue("insecure_tls") == "1",
		Enabled:         true,
		PollIntervalSec: pollSec,
	})
	if err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "create_integration", it.Kind, it.Name, store.SafeAddress(it.BaseURL), "ok")

	syncErr := s.ints.SyncOne(r.Context(), it)
	s.ints.ReloadIntegration(r.Context(), it.ID)
	if syncErr != nil {
		redirectWithMsg(w, r, "/integrations", "err", fmt.Sprintf("Saved %s, but it didn't answer: %v", it.Name, syncErr))
		return
	}
	redirectWithMsg(w, r, "/integrations", "ok", "Connected and synced "+it.Name)
}

func (s *Server) handleUpdateIntegration(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	existing, err := s.store.GetIntegration(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	siteID, _ := strconv.ParseInt(r.FormValue("site_id"), 10, 64)
	if siteID <= 0 {
		siteID = existing.SiteID
	}
	pollSec, _ := strconv.Atoi(r.FormValue("poll_interval_sec"))
	if pollSec < 5 {
		pollSec = existing.PollIntervalSec
	}

	siteRef := strings.TrimSpace(r.FormValue("site_ref"))
	localPass := r.FormValue("local_password")
	if existing.Kind == "snmp" {
		if snmpVer := strings.TrimSpace(r.FormValue("snmp_version")); snmpVer != "" {
			siteRef = integrations.FormatSNMPProfile(snmpVer, r.FormValue("snmp_auth_proto"), r.FormValue("snmp_priv_proto"))
		}
		if privPass := strings.TrimSpace(r.FormValue("snmp_priv_password")); privPass != "" {
			localPass = privPass
		}
	}

	err = s.store.UpdateIntegration(r.Context(), store.Integration{
		ID:              id,
		SiteID:          siteID,
		Name:            r.FormValue("name"),
		Kind:            existing.Kind,
		BaseURL:         r.FormValue("base_url"),
		SiteRef:         siteRef,
		Username:        r.FormValue("username"),
		APIKey:          r.FormValue("api_key"),
		LocalUsername:   r.FormValue("local_username"),
		LocalPassword:   localPass,
		InsecureTLS:     r.FormValue("insecure_tls") == "1",
		Enabled:         r.FormValue("enabled") == "1",
		PollIntervalSec: pollSec,
	})
	if err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "update_integration", existing.Kind, r.FormValue("name"), store.SafeAddress(r.FormValue("base_url")), "ok")
	s.ints.ReloadIntegration(r.Context(), id)
	redirectWithMsg(w, r, "/integrations", "ok", "Saved "+r.FormValue("name"))
}

func (s *Server) handleTestIntegration(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	it, err := s.store.GetIntegration(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	snap, err := s.ints.TestConnection(r.Context(), it)
	if err != nil {
		redirectWithMsg(w, r, "/integrations", "err", fmt.Sprintf("%s didn't answer: %v", it.Name, err))
		return
	}
	msg := fmt.Sprintf("%s answers, with %s, %s, %s, %s and %s.", it.Name, views.Plural(len(snap.Devices), "device"),
		views.Plural(len(snap.Ports), "port"), views.Plural(len(snap.Guests), "guest"),
		views.Plural(len(snap.Containers), "container"), views.Plural(len(snap.Pools), "pool"))
	if it.Kind == "pihole" {
		msg = fmt.Sprintf("%s answers, with %s and %s.", it.Name, views.Plural(len(snap.DNSRecords), "DNS record"), views.Plural(len(snap.Leases), "DHCP lease"))
	}
	if len(snap.PartialErrors) > 0 {
		msg += fmt.Sprintf(" Some of it is missing: %s", snap.PartialErrors[0])
	}
	redirectWithMsg(w, r, "/integrations", "ok", msg)
}

func (s *Server) handleSyncAllIntegrations(w http.ResponseWriter, r *http.Request) {
	s.ints.SyncAllNow()
	redirectWithMsg(w, r, "/integrations", "ok", "Syncing every integration that is on")
}

func (s *Server) handleSyncOneIntegration(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	it, err := s.store.GetIntegration(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.ints.SyncOne(r.Context(), it); err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}
	redirectWithMsg(w, r, "/integrations", "ok", "Synced "+it.Name)
}

func (s *Server) handleDeleteIntegration(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	it, _ := s.store.GetIntegration(r.Context(), id)
	if err := s.store.DeleteIntegration(r.Context(), id); err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}
	s.ints.ReloadIntegration(r.Context(), id)
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "delete_integration", it.Kind, it.Name, "", "ok")
	redirectWithMsg(w, r, "/integrations", "ok", "Removed "+it.Name)
}

func (s *Server) handleMountLiveDevice(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	intID, _ := strconv.ParseInt(r.FormValue("integration_id"), 10, 64)
	rackID, _ := strconv.ParseInt(r.FormValue("rack_id"), 10, 64)
	extID := r.FormValue("external_id")

	liveDevs := s.ints.Live().ListDevices(intID)
	var target *store.LiveDevice
	for i := range liveDevs {
		if liveDevs[i].ExternalID == extID {
			target = &liveDevs[i]
			break
		}
	}
	if target == nil {
		redirectWithMsg(w, r, "/integrations", "err", "This device is gone. Sync the integration first.")
		return
	}

	targetRack, rerr := s.store.GetRack(r.Context(), rackID)
	if rerr != nil {
		redirectWithMsg(w, r, "/integrations", "err", "This rack is gone")
		return
	}
	if targetRack.IsBlueprint() {
		redirectWithMsg(w, r, "/integrations", "err", fmt.Sprintf("%s is a blueprint. Switch it to live first.", targetRack.Name))
		return
	}

	// Guard against mounting the same live device twice across live racks (ignoring blueprint racks).
	if allDevs, err := s.store.ListAllDevices(r.Context()); err == nil {
		for _, d := range allDevs {
			if d.IntegrationID != nil && *d.IntegrationID == intID && d.ExternalID == extID {
				rk, rerr := s.store.GetRack(r.Context(), d.RackID)
				if rerr == nil && rk.IsBlueprint() {
					continue
				}
				rackLabel := fmt.Sprintf("rack #%d", d.RackID)
				if rerr == nil && rk.Name != "" {
					rackLabel = rk.Name
				}
				redirectWithMsg(w, r, "/integrations", "err", fmt.Sprintf("%s is already in %s, at U%d", d.Name, rackLabel, d.UPosition))
				return
			}
		}
	}

	templates, _ := s.store.ListDeviceTemplates(r.Context())
	matchedTmpl := matchTemplateForLiveDevice(*target, templates)

	uHeight, category, faceStyle, mfr := inferMountedDeviceDefaults(*target)
	var tmplID *int64
	depthMM := 300
	weightKG := 4.0
	wattageW := 30
	var tmplPorts []store.TemplatePort
	if matchedTmpl != nil {
		id := matchedTmpl.ID
		tmplID = &id
		uHeight = max(1, matchedTmpl.UHeight)
		category = matchedTmpl.Category
		faceStyle = matchedTmpl.FaceStyle
		mfr = matchedTmpl.Manufacturer
		depthMM = matchedTmpl.DepthMM
		weightKG = matchedTmpl.WeightKG
		wattageW = matchedTmpl.WattageW
		tmplPorts = matchedTmpl.Ports
	}

	uPos, err := s.store.FindFreeSlot(r.Context(), rackID, uHeight, "front")
	if err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}

	var ports []store.TemplatePort
	if livePorts := s.ints.Live().ListPortsForDevice(intID, extID); len(livePorts) > 0 {
		// Sort port indices so non-contiguous switch port numbers are never skipped.
		indices := make([]int, 0, len(livePorts))
		for idx := range livePorts {
			indices = append(indices, idx)
		}
		slices.Sort(indices)
		for _, idx := range indices {
			lp := livePorts[idx]
			ports = append(ports, store.TemplatePort{
				Idx:       lp.PortIdx,
				Name:      lp.Name,
				Kind:      connectorToTemplatePortKind(lp.Connector),
				SpeedMbps: max(lp.MaxSpeedMbps, lp.SpeedMbps),
				PoE:       lp.PoEEnabled || lp.PoEActive,
			})
		}
		// Integrations list no power ports, so those come from the template. The index of an outlet is its number,
		// but a power supply can take any that is free.
		free := indices[len(indices)-1]
		for _, p := range tmplPorts {
			free = max(free, p.Idx)
		}
		givesPower := store.Device{Category: category}.GivesPower()
		for _, p := range tmplPorts {
			if p.Kind != "power" {
				continue
			}
			if _, taken := livePorts[p.Idx]; taken {
				if givesPower {
					continue
				}
				free++
				p.Idx = free
			}
			ports = append(ports, p)
		}
	} else if len(tmplPorts) > 0 {
		ports = tmplPorts
	}

	mgmtURL := ""
	if strings.HasPrefix(target.ConsoleURL, "http://") || strings.HasPrefix(target.ConsoleURL, "https://") {
		mgmtURL = target.ConsoleURL
	}

	dev, err := s.store.CreateDevice(r.Context(), store.Device{
		RackID:        rackID,
		TemplateID:    tmplID,
		Name:          target.Name,
		Manufacturer:  mfr,
		Model:         target.Model,
		Category:      category,
		UPosition:     uPos,
		UHeight:       uHeight,
		Face:          "front",
		DepthMM:       depthMM,
		WeightKG:      weightKG,
		WattageW:      wattageW,
		FaceStyle:     faceStyle,
		MgmtIP:        target.IP,
		MgmtURL:       mgmtURL,
		MAC:           target.MAC,
		IntegrationID: &intID,
		ExternalID:    extID,
	}, ports)
	if err != nil {
		redirectWithMsg(w, r, "/integrations", "err", err.Error())
		return
	}
	_, _, _, _ = s.ints.SyncBoundDeviceHardware(r.Context(), dev, false)
	s.recordAuditBestEffort(r.Context(), currentSession(r).Username, "mount_live_device", "device", dev.Name, fmt.Sprintf("rack:%d U%d", rackID, uPos), "ok")
	s.broker.Publish("live", fmt.Sprintf("rack:%d", rackID))
	http.Redirect(w, r, fmt.Sprintf("/racks/%d", rackID), http.StatusSeeOther)
}

func matchTemplateForLiveDevice(ld store.LiveDevice, templates []store.DeviceTemplate) *store.DeviceTemplate {
	if len(templates) == 0 {
		return nil
	}
	norm := func(s string) string {
		s = strings.ToUpper(strings.TrimSpace(s))
		s = strings.NewReplacer("-", "", " ", "", "_", "").Replace(s)
		return s
	}
	m := norm(ld.Model)
	if m == "" {
		return nil
	}

	// Canonical short UniFi / vendor model codes -> built-in template model names.
	aliasToModel := []struct {
		contains string
		model    string
	}{
		{"UDMPROMAX", "UDM Pro Max"},
		{"UDMPROSE", "UDM Pro / SE"},
		{"UDMSE", "UDM Pro / SE"},
		{"UDMPRO", "UDM Pro / SE"},
		{"UCG", "UCG Ultra / Max / Fiber"},
		{"EFG", "EFG (Enterprise Fortress Gateway)"},
		{"USWPROMAX48", "USW Pro Max 48 PoE"},
		{"USWPM48", "USW Pro Max 48 PoE"},
		{"USWPROMAX24", "USW Pro Max 24 PoE"},
		{"USWPM24", "USW Pro Max 24 PoE"},
		{"USWPROMAX16", "USW Pro Max 16 PoE"},
		{"USWPM16", "USW Pro Max 16 PoE"},
		{"USWPROHD24", "USW Pro HD 24 PoE"},
		{"USWENTERPRISE24", "USW Enterprise 24 PoE"},
		{"USWENT24", "USW Enterprise 24 PoE"},
		{"USWLITE16", "USW Lite 16 PoE"},
		{"USWLITE8", "USW Lite 8 PoE"},
		{"USWFLEX25G8", "USW Flex 2.5G 8 PoE"},
		{"USWAGGREGATIONPRO", "USW Pro Aggregation"},
		{"USWPROAGGREGATION", "USW Pro Aggregation"},
		{"USWAGGPRO", "USW Pro Aggregation"},
		{"USWAGG", "USW Aggregation (8-Port SFP+)"},
		{"USWPRO24", "USW Pro 24"},
		{"U7PRO", "U7 Pro / U7 Pro Max (AP)"},
		{"U6PRO", "U6 Pro / U6 Enterprise (AP)"},
		{"U6ENT", "U6 Pro / U6 Enterprise (AP)"},
		{"USPPDU", "USP PDU Pro"},
		{"USPPLUG", "USP Plug (Smart Power Plug)"},
		{"USPRPS", "USP RPS (Redundant Power)"},
		{"CRS309", "CRS309-1G-8S+IN"},
		{"PROXMOX", "2U Hypervisor Server"},
		{"TRUENAS", "4U Storage NAS (12-Bay)"},
	}

	findByExactModel := func(want string) *store.DeviceTemplate {
		for i := range templates {
			if strings.EqualFold(templates[i].Model, want) {
				return &templates[i]
			}
		}
		return nil
	}

	// Exact normalized match first (supports custom user templates too).
	for i := range templates {
		if norm(templates[i].Model) == m {
			return &templates[i]
		}
	}
	for _, a := range aliasToModel {
		if strings.Contains(m, a.contains) {
			if tmpl := findByExactModel(a.model); tmpl != nil {
				return tmpl
			}
		}
	}
	return nil
}

func inferMountedDeviceDefaults(ld store.LiveDevice) (uHeight int, category, faceStyle, mfr string) {
	switch ld.Kind {
	case "proxmox_node":
		return 2, "server", "server_dark", "Proxmox"
	case "truenas_host":
		return 4, "nas", "server_dark", "TrueNAS"
	case "prometheus_host", "snmp_host":
		return 1, "server", "server_dark", "Linux"
	case "snmp_switch":
		return 1, "switch", "server_dark", "SNMP"
	case "snmp_router":
		return 1, "gateway", "server_dark", "SNMP"
	case "snmp_ups":
		return 2, "ups", "pdu", "SNMP"
	default:
		modelUpper := strings.ToUpper(ld.Model)
		switch {
		case ld.ProductLine == "plug" || strings.Contains(modelUpper, "PLUG"):
			return 1, "pdu", "unifi_silver", "Ubiquiti"
		case ld.ProductLine == "pdu" || strings.Contains(modelUpper, "PDU"):
			return 2, "pdu", "unifi_silver", "Ubiquiti"
		case ld.ProductLine == "gateway" || strings.Contains(modelUpper, "UDM") || strings.Contains(modelUpper, "UXG") || strings.Contains(modelUpper, "USG") || strings.Contains(modelUpper, "UCG") || strings.Contains(modelUpper, "EFG") || strings.Contains(modelUpper, "GATEWAY"):
			return 1, "gateway", "unifi_silver", "Ubiquiti"
		case ld.ProductLine == "ap" || strings.Contains(modelUpper, "U6") || strings.Contains(modelUpper, "U7") || strings.Contains(modelUpper, "UAP") || strings.Contains(modelUpper, "ACCESS POINT"):
			return 1, "ap", "unifi_silver", "Ubiquiti"
		default:
			return 1, "switch", "unifi_silver", "Ubiquiti"
		}
	}
}

func connectorToTemplatePortKind(connector string) string {
	switch strings.ToUpper(strings.TrimSpace(connector)) {
	case "SFPPLUS", "SFP+", "SFP_PLUS":
		return "sfp_plus"
	case "SFP28":
		return "sfp28"
	case "QSFP", "QSFP28", "QSFPPLUS", "QSFP+":
		return "qsfp"
	case "SFP":
		return "sfp"
	default:
		return "rj45"
	}
}
