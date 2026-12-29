package server

import (
	"context"
	"slices"
	"strings"

	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/store"
)

// allContainers lists the containers that integrations report and those of the machines.
func (s *Server) allContainers(ctx context.Context) []store.LiveContainer {
	return s.withMachines(s.ints.Live().ListContainers(), s.machines(ctx))
}

// containersOn lists the containers on a device: those its integration reports and those of its
// machines. Devices of a blueprint have none.
func (s *Server) containersOn(ctx context.Context, d store.Device, live store.RackLiveState) []store.LiveContainer {
	return s.withMachines(live.Containers[d.ID], machinesOn(d, live.Guests[d.ID], s.machines(ctx)))
}

func (s *Server) machines(ctx context.Context) []store.ManagedHost {
	hosts, err := s.store.ListManagedHosts(ctx)
	if err != nil {
		s.logger.Warn("list machines for their containers", "err", err)
	}
	return hosts
}

func (s *Server) withMachines(cs []store.LiveContainer, hosts []store.ManagedHost) []store.LiveContainer {
	for _, h := range hosts {
		onHost, _ := s.fleet.Docker(h)
		cs = append(cs, onHost...)
	}
	integrations.SortContainers(cs)
	return cs
}

// machinesOn finds the machines of a device, as placeHome does: the one linked to it, or else the one
// of the same name, and those that run as its guests. A name only counts where nothing is linked.
func machinesOn(d store.Device, guests []store.LiveGuest, hosts []store.ManagedHost) []store.ManagedHost {
	linked := slices.ContainsFunc(hosts, func(h store.ManagedHost) bool { return h.DeviceID != nil && *h.DeviceID == d.ID })
	var out []store.ManagedHost
	for _, h := range hosts {
		isGuest := slices.ContainsFunc(guests, func(g store.LiveGuest) bool {
			if h.Guest != nil {
				return g.Ref() == *h.Guest
			}
			taken := slices.ContainsFunc(hosts, func(h store.ManagedHost) bool { return h.Guest != nil && *h.Guest == g.Ref() })
			return !taken && g.Status == "running" && strings.EqualFold(g.Name, h.Name) // a stopped one may be a copy on another node
		})
		switch {
		case h.DeviceID != nil && *h.DeviceID == d.ID,
			h.DeviceID == nil && (isGuest || !linked && h.Guest == nil && strings.EqualFold(h.Name, d.Name)):
			out = append(out, h)
		}
	}
	return out
}
