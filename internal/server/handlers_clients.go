package server

import (
	"net/http"
	"slices"
	"strings"

	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

func (s *Server) handleClientsPage(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	filterType := strings.TrimSpace(r.URL.Query().Get("type"))
	switch filterType {
	case "wired", "wireless", "blocked":
	default:
		filterType = "all"
	}

	ints, _ := s.store.ListIntegrations(r.Context())
	intNameByID := make(map[int64]string, len(ints))
	for _, it := range ints {
		intNameByID[it.ID] = it.Name
	}

	racks, _ := s.store.ListRacks(r.Context())
	rackNameByID := make(map[int64]string, len(racks))
	blueprintRack := make(map[int64]bool, len(racks))
	for _, rk := range racks {
		rackNameByID[rk.ID] = rk.Name
		if rk.IsBlueprint() {
			blueprintRack[rk.ID] = true
		}
	}

	// Build mounted device & port lookup so each wired client gets a clickable jump link straight to its rack port.
	// Blueprint racks are excluded so cloned planning racks never hijack live client port links.
	allDevs, _ := s.store.ListAllDevices(r.Context())
	type devBindKey struct {
		intID int64
		extID string
	}
	mountedByBind := make(map[devBindKey]store.Device, len(allDevs))
	portsByDev := make(map[int64]map[int]store.DevicePort, len(allDevs))
	for _, d := range allDevs {
		if blueprintRack[d.RackID] {
			continue
		}
		if d.IntegrationID != nil && d.ExternalID != "" {
			mountedByBind[devBindKey{*d.IntegrationID, d.ExternalID}] = d
			if plist, err := s.store.ListDevicePorts(r.Context(), d.ID); err == nil {
				pm := make(map[int]store.DevicePort, len(plist))
				for _, p := range plist {
					if p.Kind != "power" {
						pm[p.PortIdx] = p
					}
				}
				portsByDev[d.ID] = pm
			}
		}
	}

	liveDevs := s.ints.Live().ListDevices(0)
	liveDevName := make(map[devBindKey]string, len(liveDevs))
	for _, ld := range liveDevs {
		liveDevName[devBindKey{ld.IntegrationID, ld.ExternalID}] = ld.Name
	}

	clients := s.ints.Live().ListClients()
	qLower := strings.ToLower(query)

	var data views.ClientsViewData
	data.Query = query
	data.FilterType = filterType
	data.Require2FAOnFleet = currentSession(r).Effective2FAOnFleet()

	for _, c := range clients {
		data.TotalCount++
		if c.ConnectionType == "wireless" {
			data.WirelessCount++
		} else {
			data.WiredCount++
		}
		if c.IsBlocked {
			data.BlockedCount++
		}

		if filterType == "wired" && c.ConnectionType != "wired" {
			continue
		}
		if filterType == "wireless" && c.ConnectionType != "wireless" {
			continue
		}
		if filterType == "blocked" && !c.IsBlocked {
			continue
		}

		if qLower != "" {
			haystack := strings.ToLower(strings.Join([]string{
				c.Name, c.Hostname, c.IP, c.MAC, c.SSID, c.NetworkName, c.VLAN,
			}, " "))
			if !strings.Contains(haystack, qLower) {
				continue
			}
		}

		row := views.ClientRowView{
			Client:          c,
			IntegrationName: intNameByID[c.IntegrationID],
			UplinkDevName:   liveDevName[devBindKey{c.IntegrationID, c.UplinkDeviceID}],
		}
		if c.UplinkDeviceID != "" {
			if dev, ok := mountedByBind[devBindKey{c.IntegrationID, c.UplinkDeviceID}]; ok {
				row.RackID = dev.RackID
				row.RackName = rackNameByID[dev.RackID]
				row.MountedDevID = dev.ID
				if c.UplinkPortIdx > 0 {
					if dp, ok := portsByDev[dev.ID][c.UplinkPortIdx]; ok {
						row.MountedPortID = dp.ID
						row.MountedPortName = dp.Name
					}
				}
			}
		}
		data.Rows = append(data.Rows, row)
	}

	slices.SortFunc(data.Rows, func(a, b views.ClientRowView) int {
		if a.Client.IsBlocked != b.Client.IsBlocked {
			if a.Client.IsBlocked {
				return -1
			}
			return 1
		}
		if a.Client.ConnectionType != b.Client.ConnectionType {
			return strings.Compare(a.Client.ConnectionType, b.Client.ConnectionType)
		}
		return strings.Compare(strings.ToLower(a.Client.Name), strings.ToLower(b.Client.Name))
	})

	s.render(w, r, http.StatusOK, views.ClientsPage(s.pageMeta(r, "Clients", "clients"), data))
}
