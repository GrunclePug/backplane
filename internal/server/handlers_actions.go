package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// isRackBlueprint returns true when rackID is in blueprint mode or cannot be verified (fail-closed).
func (s *Server) isRackBlueprint(ctx context.Context, rackID int64) bool {
	rk, err := s.store.GetRack(ctx, rackID)
	if err != nil {
		return true
	}
	return rk.IsBlueprint()
}

func actionViewFace(r *http.Request) string {
	_ = r.ParseForm()
	if f := strings.TrimSpace(r.FormValue("view_face")); f != "" {
		return normalizeFaceParam(f)
	}
	return normalizeFaceParam(r.URL.Query().Get("face"))
}

func (s *Server) liveDeviceForMounted(dev store.Device) (store.LiveDevice, bool) {
	if dev.IntegrationID == nil || dev.ExternalID == "" {
		return store.LiveDevice{}, false
	}
	return s.ints.Live().GetLiveDevice(*dev.IntegrationID, dev.ExternalID)
}

// actionMAC is the address a controller action is sent to: the linked live device's when it
// is known, because the saved one can belong to hardware that has since been replaced.
func (s *Server) actionMAC(dev store.Device) string {
	if ld, ok := s.liveDeviceForMounted(dev); ok && ld.MAC != "" {
		return ld.MAC
	}
	return dev.MAC
}

func splitActionOutcome(res integrations.ActionResult, err error) (string, string) {
	if err != nil {
		return "", err.Error()
	}
	if res.Status == "unknown" {
		return "", res.Message // nobody confirmed it, so don't show it as a success
	}
	return res.Message, ""
}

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
	if s.isRackBlueprint(r.Context(), dev.RackID) {
		http.Error(w, "live actions are disabled on blueprint racks", http.StatusBadRequest)
		return
	}
	ld, hasLive := s.liveDeviceForMounted(dev)
	if !hasLive || !ld.HasCapability("restart") {
		http.Error(w, "device does not support remote restart", http.StatusBadRequest)
		return
	}
	res, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, *dev.IntegrationID, dev.Name, integrations.ActionRequest{
		Action:     "restart_device",
		ExternalID: dev.ExternalID,
		MAC:        s.actionMAC(dev),
	})
	okMsg, errStr := splitActionOutcome(res, actErr)
	data, err := s.buildDeviceInspector(r.Context(), devID, okMsg, errStr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.ViewFace = actionViewFace(r)
	data.ActiveTab = "overview"
	s.render(w, r, http.StatusOK, views.DeviceInspectorFragment(data))
}

func (s *Server) handleActionLocateDevice(w http.ResponseWriter, r *http.Request) {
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
	if s.isRackBlueprint(r.Context(), dev.RackID) {
		http.Error(w, "live actions are disabled on blueprint racks", http.StatusBadRequest)
		return
	}
	ld, hasLive := s.liveDeviceForMounted(dev)
	if !hasLive || !ld.HasCapability("locate") {
		http.Error(w, "device does not support chassis locate LED", http.StatusBadRequest)
		return
	}
	_ = r.ParseForm()
	enable := !ld.Locating
	if raw := strings.TrimSpace(r.FormValue("enable")); raw != "" {
		enable = raw == "1" || strings.EqualFold(raw, "true")
	}
	res, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, *dev.IntegrationID, dev.Name, integrations.ActionRequest{
		Action:     "locate_device",
		ExternalID: dev.ExternalID,
		MAC:        s.actionMAC(dev),
		Enable:     enable,
	})
	okMsg, errStr := splitActionOutcome(res, actErr)
	data, err := s.buildDeviceInspector(r.Context(), devID, okMsg, errStr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.ViewFace = actionViewFace(r)
	data.ActiveTab = "overview"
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
	if s.isRackBlueprint(r.Context(), dev.RackID) {
		http.Error(w, "live actions are disabled on blueprint racks", http.StatusBadRequest)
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
	okMsg, errStr := splitActionOutcome(res, actErr)
	data, err := s.buildDeviceInspector(r.Context(), devID, okMsg, errStr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.ViewFace = actionViewFace(r)
	data.ActiveTab = "overview"
	s.render(w, r, http.StatusOK, views.DeviceInspectorFragment(data))
}

func (s *Server) resolveDevicePort(r *http.Request) (store.Device, int, int64, *store.LivePort, error) {
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		return store.Device{}, 0, 0, nil, store.ErrNotFound
	}
	portIdx, err := strconv.Atoi(r.PathValue("portIdx"))
	if err != nil || portIdx < 1 {
		return store.Device{}, 0, 0, nil, fmt.Errorf("invalid port index")
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.IntegrationID == nil || dev.ExternalID == "" {
		return store.Device{}, 0, 0, nil, fmt.Errorf("device not bound to an integration")
	}
	if s.isRackBlueprint(r.Context(), dev.RackID) {
		return store.Device{}, 0, 0, nil, fmt.Errorf("live actions are disabled on blueprint racks")
	}
	ports, err := s.store.ListDevicePorts(r.Context(), dev.ID)
	if err != nil {
		return store.Device{}, 0, 0, nil, err
	}
	var portID int64
	for _, p := range ports {
		if p.PortIdx == portIdx {
			portID = p.ID
			break
		}
	}
	if portID == 0 {
		return store.Device{}, 0, 0, nil, fmt.Errorf("port %d does not exist on %s", portIdx, dev.Name)
	}
	var lpPtr *store.LivePort
	if lpMap := s.ints.Live().ListPortsForDevice(*dev.IntegrationID, dev.ExternalID); lpMap != nil {
		if lp, ok := lpMap[portIdx]; ok {
			cp := lp
			lpPtr = &cp
		}
	}
	return dev, portIdx, portID, lpPtr, nil
}

func (s *Server) handleActionPoECycle(w http.ResponseWriter, r *http.Request) {
	dev, portIdx, portID, lp, err := s.resolveDevicePort(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if ld, ok := s.liveDeviceForMounted(dev); ok && !ld.HasCapability("poe_cycle") {
		http.Error(w, "device does not support PoE power cycling", http.StatusBadRequest)
		return
	}
	poeCapable := false
	if lp != nil {
		poeCapable = lp.PoEEnabled || lp.PoEActive
	} else {
		ports, _ := s.store.ListDevicePorts(r.Context(), dev.ID)
		for _, p := range ports {
			if p.PortIdx == portIdx {
				poeCapable = p.PoECapable
				break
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
		MAC:        s.actionMAC(dev),
	})
	okMsg, errStr := splitActionOutcome(res, actErr)

	data, err := s.buildPortInspector(r.Context(), dev.ID, portID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.ViewFace = actionViewFace(r)
	s.render(w, r, http.StatusOK, views.PortInspectorFragment(data, okMsg, errStr))
}

func (s *Server) handleActionTogglePoE(w http.ResponseWriter, r *http.Request) {
	dev, portIdx, portID, lp, err := s.resolveDevicePort(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if lp == nil || !lp.CanTogglePoE {
		http.Error(w, "PoE on/off toggle requires a controller integration with port override permissions", http.StatusBadRequest)
		return
	}
	_ = r.ParseForm()
	enable := strings.EqualFold(strings.TrimSpace(r.FormValue("state")), "on")
	res, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, *dev.IntegrationID, fmt.Sprintf("%s:P%d", dev.Name, portIdx), integrations.ActionRequest{
		Action:     "toggle_poe_port",
		ExternalID: dev.ExternalID,
		PortIdx:    portIdx,
		MAC:        s.actionMAC(dev),
		Enable:     enable,
	})
	okMsg, errStr := splitActionOutcome(res, actErr)

	data, err := s.buildPortInspector(r.Context(), dev.ID, portID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.ViewFace = actionViewFace(r)
	s.render(w, r, http.StatusOK, views.PortInspectorFragment(data, okMsg, errStr))
}

func (s *Server) handleActionTogglePortAdmin(w http.ResponseWriter, r *http.Request) {
	dev, portIdx, portID, lp, err := s.resolveDevicePort(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if lp == nil || !lp.CanToggleAdmin {
		http.Error(w, "port enable/disable requires a controller integration with port override permissions", http.StatusBadRequest)
		return
	}
	_ = r.ParseForm()
	enable := strings.EqualFold(strings.TrimSpace(r.FormValue("state")), "enable")
	res, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, *dev.IntegrationID, fmt.Sprintf("%s:P%d", dev.Name, portIdx), integrations.ActionRequest{
		Action:     "toggle_port_admin",
		ExternalID: dev.ExternalID,
		PortIdx:    portIdx,
		MAC:        s.actionMAC(dev),
		Enable:     enable,
	})
	okMsg, errStr := splitActionOutcome(res, actErr)

	data, err := s.buildPortInspector(r.Context(), dev.ID, portID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.ViewFace = actionViewFace(r)
	s.render(w, r, http.StatusOK, views.PortInspectorFragment(data, okMsg, errStr))
}

func (s *Server) handleActionOutletCycle(w http.ResponseWriter, r *http.Request) {
	s.handleOutletControl(w, r, "power_cycle_outlet", false)
}

func (s *Server) handleActionOutletToggle(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	enable := strings.EqualFold(strings.TrimSpace(r.FormValue("state")), "on")
	s.handleOutletControl(w, r, "toggle_outlet", enable)
}

func (s *Server) handleOutletControl(w http.ResponseWriter, r *http.Request, action string, enable bool) {
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	outletIdx, err := strconv.Atoi(r.PathValue("outletIdx"))
	if err != nil || outletIdx < 1 {
		http.Error(w, "invalid outlet index", http.StatusBadRequest)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.IntegrationID == nil || dev.ExternalID == "" {
		http.Error(w, "device not bound to an integration", http.StatusBadRequest)
		return
	}
	if s.isRackBlueprint(r.Context(), dev.RackID) {
		http.Error(w, "live actions are disabled on blueprint racks", http.StatusBadRequest)
		return
	}
	outlets := s.ints.Live().ListOutletsForDevice(*dev.IntegrationID, dev.ExternalID)
	var target *store.LiveOutlet
	for i := range outlets {
		if outlets[i].Index == outletIdx {
			target = &outlets[i]
			break
		}
	}
	if target == nil {
		http.Error(w, fmt.Sprintf("outlet %d not found on %s", outletIdx, dev.Name), http.StatusBadRequest)
		return
	}
	if action == "power_cycle_outlet" && !target.CanCycle {
		http.Error(w, "outlet does not support power cycling", http.StatusBadRequest)
		return
	}
	if action == "toggle_outlet" && !target.CanToggle {
		http.Error(w, "outlet does not support on/off switching", http.StatusBadRequest)
		return
	}
	sess := currentSession(r)
	if !s.verifyOptionalFleet2FA(w, r, sess, fmt.Sprintf("/racks/%d", dev.RackID)) {
		return
	}
	res, actErr := s.ints.ExecuteAction(r.Context(), sess.Username, *dev.IntegrationID, fmt.Sprintf("%s:Outlet%d (%s)", dev.Name, outletIdx, target.Name), integrations.ActionRequest{
		Action:     action,
		ExternalID: dev.ExternalID,
		OutletIdx:  outletIdx,
		MAC:        s.actionMAC(dev),
		Enable:     enable,
	})
	okMsg, errStr := splitActionOutcome(res, actErr)
	data, err := s.buildDeviceInspector(r.Context(), devID, okMsg, errStr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.ViewFace = actionViewFace(r)
	data.ActiveTab = "outlets"
	s.render(w, r, http.StatusOK, views.DeviceInspectorFragment(data))
}

func (s *Server) handleActionClientReconnect(w http.ResponseWriter, r *http.Request) {
	s.handleClientControl(w, r, "reconnect_client")
}

func (s *Server) handleActionClientBlock(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	action := "block_client"
	if strings.EqualFold(strings.TrimSpace(r.FormValue("state")), "unblock") {
		action = "unblock_client"
	}
	s.handleClientControl(w, r, action)
}

func (s *Server) handleClientControl(w http.ResponseWriter, r *http.Request, action string) {
	intID, err := parseID(r.PathValue("intId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	clientID := strings.TrimSpace(r.PathValue("clientId"))
	if clientID == "" {
		http.NotFound(w, r)
		return
	}
	client, ok := s.ints.Live().FindClient(intID, clientID)
	if !ok {
		redirectWithMsg(w, r, "/clients", "err", "This client is no longer on the network")
		return
	}
	if action == "reconnect_client" && !client.CanReconnect {
		redirectWithMsg(w, r, "/clients", "err", "This integration can't reconnect clients")
		return
	}
	if (action == "block_client" || action == "unblock_client") && !client.CanBlock {
		redirectWithMsg(w, r, "/clients", "err", "This integration can't block clients")
		return
	}

	targetName := client.Name
	if targetName == "" {
		targetName = client.MAC
	}
	res, actErr := s.ints.ExecuteAction(r.Context(), currentSession(r).Username, intID, targetName, integrations.ActionRequest{
		Action:   action,
		ClientID: client.ClientID,
		MAC:      client.MAC,
	})
	if actErr != nil {
		redirectWithMsg(w, r, "/clients", "err", actErr.Error())
		return
	}
	redirectWithMsg(w, r, "/clients", "ok", res.Message)
}

func (s *Server) handleActionProxmoxVM(w http.ResponseWriter, r *http.Request) {
	devID, err := parseID(r.PathValue("devId"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	dev, err := s.store.GetDevice(r.Context(), devID)
	if err != nil || dev.IntegrationID == nil || dev.ExternalID == "" {
		http.Error(w, "device not bound to a hypervisor integration", http.StatusBadRequest)
		return
	}
	if s.isRackBlueprint(r.Context(), dev.RackID) {
		http.Error(w, "live actions are disabled on blueprint racks", http.StatusBadRequest)
		return
	}
	if ld, ok := s.liveDeviceForMounted(dev); ok {
		if !ld.HasCapability("vm_control") {
			http.Error(w, "mounted device does not support VM power controls", http.StatusBadRequest)
			return
		}
	} else {
		it, err := s.store.GetIntegration(r.Context(), *dev.IntegrationID)
		if err != nil || !store.HasGuests(it.Kind) {
			http.Error(w, "device is not bound to a Proxmox host", http.StatusBadRequest)
			return
		}
	}

	_ = r.ParseForm()
	op := strings.TrimSpace(r.FormValue("op"))
	if !isPowerOp(op) {
		http.Error(w, fmt.Sprintf("unsupported VM operation %q", op), http.StatusBadRequest)
		return
	}

	vmid, err := strconv.Atoi(strings.TrimSpace(r.FormValue("vmid")))
	if err != nil || vmid <= 0 {
		http.Error(w, "invalid vmid", http.StatusBadRequest)
		return
	}

	// Derive the target node and guest type strictly from the mounted device's binding and live snapshot.
	nodeName := dev.ExternalID
	if ld, exists := s.liveDeviceForMounted(dev); exists {
		if ld.Name != "" {
			nodeName = ld.Name
		}
	}

	guest, ok := s.ints.Live().FindGuest(*dev.IntegrationID, nodeName, vmid)
	if !ok {
		http.Error(w, fmt.Sprintf("VM/CT %d is not running on bound node %s", vmid, nodeName), http.StatusBadRequest)
		return
	}

	dest := fmt.Sprintf("/racks/%d", dev.RackID)
	// The device may have been connected to another cluster since, where the number is another guest's.
	if ref := guest.Ref(); r.FormValue("runs_on") != views.RunsOn(store.ManagedHost{Guest: &ref}) {
		fleetActionReply(w, r, dest, "err", "This device has changed. Open it again to see its virtual machines")
		return
	}
	sess := currentSession(r)
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}
	okMsg, errStr := s.powerGuest(r.Context(), sess.Username, op, guest)
	data, err := s.buildDeviceInspector(r.Context(), devID, okMsg, errStr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.ViewFace = actionViewFace(r)
	data.ActiveTab = "overview"
	s.render(w, r, http.StatusOK, views.DeviceInspectorFragment(data))
}

func isPowerOp(op string) bool {
	switch op {
	case "vm_start", "vm_shutdown", "vm_stop", "vm_reboot":
		return true
	}
	return false
}

// powerGuest turns a virtual machine or container on or off. While Backplane changes the machine on
// it, or lost contact during a change, it can't be turned off, because that would cut an update short.
func (s *Server) powerGuest(ctx context.Context, actor, op string, g store.LiveGuest) (okMsg, errMsg string) {
	if op != "vm_start" {
		h, err := s.store.GetManagedHostByGuest(ctx, g.Ref())
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err.Error()
		}
		if err == nil {
			jobs, err := s.store.ListActiveFleetJobs(ctx)
			if err != nil {
				return "", err.Error()
			}
			if slices.ContainsFunc(jobs, func(j store.FleetJob) bool { return j.HostID == h.ID && j.Changing() }) {
				return "", h.Name + " is being changed right now. Wait until that is done."
			}
			if h.NeedsReconcile {
				return "", "The last change on " + h.Name + " may still be running. Check the machine first, or use Proxmox VE if it hangs."
			}
		}
	}
	return splitActionOutcome(s.ints.ExecuteAction(ctx, actor, g.IntegrationID, fmt.Sprintf("%s/%d (%s)", g.NodeName, g.VMID, g.Name), integrations.ActionRequest{
		Action:     op,
		ExternalID: g.NodeName,
		GuestType:  g.GuestType,
		VMID:       g.VMID,
	}))
}

// handleActionMachineVM turns the virtual machine that a machine is linked to on or off, on
// whatever node it is now.
func (s *Server) handleActionMachineVM(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	host, err := s.store.GetManagedHost(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	op := strings.TrimSpace(r.FormValue("op"))
	if !isPowerOp(op) {
		http.Error(w, fmt.Sprintf("unsupported VM operation %q", op), http.StatusBadRequest)
		return
	}
	dest := machineURL(id)
	if host.Guest == nil {
		fleetActionReply(w, r, dest, "err", host.Name+" isn't linked to a virtual machine")
		return
	}
	if r.FormValue("runs_on") != views.RunsOn(host) {
		fleetActionReply(w, r, dest, "err", host.Name+" is linked to another virtual machine now")
		return
	}
	guest := s.liveGuest(host)
	if guest == nil {
		fleetActionReply(w, r, dest, "err", "Proxmox VE doesn't list this virtual machine right now")
		return
	}
	sess := currentSession(r)
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}
	okMsg, errMsg := s.powerGuest(r.Context(), sess.Username, op, *guest)
	if errMsg != "" {
		fleetActionReply(w, r, dest, "err", errMsg)
		return
	}
	fleetActionReply(w, r, dest, "ok", okMsg)
}
