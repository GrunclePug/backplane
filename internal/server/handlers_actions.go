package server

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) handleActionRestartDevice(w http.ResponseWriter, r *http.Request) {
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.IntegrationID == nil || dev.ExternalID == "" {
		http.Error(w, "device not bound to an integration", http.StatusBadRequest)
		return
	}
	it, err := s.store.GetIntegration(r.Context(), *dev.IntegrationID)
	if err != nil || (it.Kind != "unifi" && it.Kind != "demo") {
		http.Error(w, "device restart is only supported on UniFi devices", http.StatusBadRequest)
		return
	}

	res, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, *dev.IntegrationID, dev.Name, integrations.ActionRequest{
		Action:     "restart_device",
		ExternalID: dev.ExternalID,
	})
	errStr := ""
	if actErr != nil {
		errStr = actErr.Error()
	}
	data, err := s.buildDeviceInspector(r.Context(), devID, res.Message, errStr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.DeviceInspectorFragment(data))
}

func (s *Server) handleActionWOL(w http.ResponseWriter, r *http.Request) {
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
	if strings.TrimSpace(dev.MAC) == "" {
		http.Error(w, "device has no MAC address configured", http.StatusBadRequest)
		return
	}

	var bcastAddrs []string
	if bcast, ok := s.store.FindSubnetBroadcast(r.Context(), dev.MgmtIP); ok {
		bcastAddrs = append(bcastAddrs, bcast)
	}
	res, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, 0, dev.Name, integrations.ActionRequest{
		Action:         "wol",
		MAC:            dev.MAC,
		BroadcastAddrs: bcastAddrs,
	})
	errStr := ""
	if actErr != nil {
		errStr = actErr.Error()
	}
	data, err := s.buildDeviceInspector(r.Context(), devID, res.Message, errStr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.DeviceInspectorFragment(data))
}

func (s *Server) handleActionPoECycle(w http.ResponseWriter, r *http.Request) {
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	portIdx, err := strconv.Atoi(r.PathValue("portIdx"))
	if err != nil || portIdx < 1 {
		http.Error(w, "invalid port index", http.StatusBadRequest)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.IntegrationID == nil || dev.ExternalID == "" {
		http.Error(w, "device not bound to UniFi integration", http.StatusBadRequest)
		return
	}
	it, err := s.store.GetIntegration(r.Context(), *dev.IntegrationID)
	if err != nil || (it.Kind != "unifi" && it.Kind != "demo") {
		http.Error(w, "PoE power cycle is only supported on UniFi switches", http.StatusBadRequest)
		return
	}

	// Verify port exists on device and is PoE-capable before dispatching.
	ports, err := s.store.ListDevicePorts(r.Context(), dev.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var portID int64
	poeCapable := false
	for _, p := range ports {
		if p.PortIdx == portIdx {
			portID = p.ID
			poeCapable = p.PoECapable
			break
		}
	}
	if portID == 0 {
		http.Error(w, fmt.Sprintf("port %d does not exist on %s", portIdx, dev.Name), http.StatusBadRequest)
		return
	}
	if lpMap := s.ints.Live().ListPortsForDevice(*dev.IntegrationID, dev.ExternalID); lpMap != nil {
		if lp, ok := lpMap[portIdx]; ok {
			if lp.PoEEnabled || lp.PoEActive {
				poeCapable = true
			} else if !lp.PoEEnabled && !lp.PoEActive {
				poeCapable = false
			}
		}
	}
	if !poeCapable {
		http.Error(w, fmt.Sprintf("port %d on %s does not have PoE enabled", portIdx, dev.Name), http.StatusBadRequest)
		return
	}

	res, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, *dev.IntegrationID, fmt.Sprintf("%s:P%d", dev.Name, portIdx), integrations.ActionRequest{
		Action:     "power_cycle_port",
		ExternalID: dev.ExternalID,
		PortIdx:    portIdx,
	})
	errStr := ""
	if actErr != nil {
		errStr = actErr.Error()
	}

	data, err := s.buildPortInspector(r.Context(), dev.ID, portID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.PortInspectorFragment(data, res.Message, errStr))
}

func (s *Server) handleActionProxmoxVM(w http.ResponseWriter, r *http.Request) {
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.IntegrationID == nil || dev.ExternalID == "" {
		http.Error(w, "device not bound to Proxmox integration", http.StatusBadRequest)
		return
	}
	it, err := s.store.GetIntegration(r.Context(), *dev.IntegrationID)
	if err != nil || (it.Kind != "proxmox" && it.Kind != "demo") {
		http.Error(w, "device is not bound to a Proxmox host", http.StatusBadRequest)
		return
	}

	_ = r.ParseForm()
	op := strings.TrimSpace(r.FormValue("op"))
	switch op {
	case "vm_start", "vm_shutdown", "vm_stop", "vm_reboot":
	default:
		http.Error(w, fmt.Sprintf("unsupported VM operation %q", op), http.StatusBadRequest)
		return
	}

	vmid, err := strconv.Atoi(strings.TrimSpace(r.FormValue("vmid")))
	if err != nil || vmid <= 0 {
		http.Error(w, "invalid vmid", http.StatusBadRequest)
		return
	}

	// Derive the target Proxmox node and guest type strictly from the mounted device's
	// binding and live snapshot — never from client-supplied query/form strings.
	nodeName := dev.ExternalID
	if snap, ok := s.ints.Live().Snapshot(*dev.IntegrationID); ok {
		if ld, exists := snap.DevicesByExt[dev.ExternalID]; exists {
			if ld.Kind != "proxmox_node" {
				http.Error(w, "mounted device is not a Proxmox VE node", http.StatusBadRequest)
				return
			}
			if ld.Name != "" {
				nodeName = ld.Name
			}
		}
	}

	guest, ok := s.ints.Live().FindGuest(*dev.IntegrationID, nodeName, vmid)
	if !ok {
		http.Error(w, fmt.Sprintf("VM/CT %d is not running on bound node %s", vmid, nodeName), http.StatusBadRequest)
		return
	}

	res, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, *dev.IntegrationID, fmt.Sprintf("%s/%d (%s)", nodeName, guest.VMID, guest.Name), integrations.ActionRequest{
		Action:     op,
		ExternalID: nodeName,
		GuestType:  guest.GuestType,
		VMID:       guest.VMID,
	})
	errStr := ""
	if actErr != nil {
		errStr = actErr.Error()
	}
	data, err := s.buildDeviceInspector(r.Context(), devID, res.Message, errStr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.DeviceInspectorFragment(data))
}
