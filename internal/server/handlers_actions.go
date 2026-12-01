package server

import (
	"fmt"
	"net/http"
	"strconv"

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
	msg, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, *dev.IntegrationID, dev.Name, integrations.ActionRequest{
		Action:     "restart_device",
		ExternalID: dev.ExternalID,
	})
	errStr := ""
	if actErr != nil {
		errStr = actErr.Error()
	}
	data, err := s.buildDeviceInspector(r.Context(), devID, msg, errStr)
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
	msg, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, 0, dev.Name, integrations.ActionRequest{
		Action: "wol",
		MAC:    dev.MAC,
	})
	errStr := ""
	if actErr != nil {
		errStr = actErr.Error()
	}
	data, err := s.buildDeviceInspector(r.Context(), devID, msg, errStr)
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
	msg, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, *dev.IntegrationID, fmt.Sprintf("%s:P%d", dev.Name, portIdx), integrations.ActionRequest{
		Action:     "power_cycle_port",
		ExternalID: dev.ExternalID,
		PortIdx:    portIdx,
	})
	errStr := ""
	if actErr != nil {
		errStr = actErr.Error()
	}

	ports, _ := s.store.ListDevicePorts(r.Context(), dev.ID)
	var portID int64
	for _, p := range ports {
		if p.PortIdx == portIdx {
			portID = p.ID
			break
		}
	}
	data, err := s.buildPortInspector(r.Context(), dev.ID, portID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.PortInspectorFragment(data, msg, errStr))
}

func (s *Server) handleActionProxmoxVM(w http.ResponseWriter, r *http.Request) {
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.IntegrationID == nil {
		http.Error(w, "device not bound to Proxmox integration", http.StatusBadRequest)
		return
	}
	node := r.URL.Query().Get("node")
	gtype := r.URL.Query().Get("type")
	op := r.URL.Query().Get("op")
	vmid, err := strconv.Atoi(r.URL.Query().Get("vmid"))
	if err != nil || vmid <= 0 {
		http.Error(w, "invalid vmid", http.StatusBadRequest)
		return
	}

	msg, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, *dev.IntegrationID, fmt.Sprintf("%s/%d", node, vmid), integrations.ActionRequest{
		Action:     op,
		ExternalID: node,
		GuestType:  gtype,
		VMID:       vmid,
	})
	errStr := ""
	if actErr != nil {
		errStr = actErr.Error()
	}
	data, err := s.buildDeviceInspector(r.Context(), devID, msg, errStr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, views.DeviceInspectorFragment(data))
}
