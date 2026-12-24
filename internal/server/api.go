package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/store"
)

const ctxTokenKey ctxKey = "api-token"

// apiFunc answers a request with a value to send as JSON.
type apiFunc func(r *http.Request) (any, error)

// apiRoutes adds /api/v1, for scripts and `backplane mcp`. It only takes API tokens, never the
// cookie of a browser, and nothing in it can change a machine or the setup. Fields may be added to
// v1, but not removed or given another meaning.
func (s *Server) apiRoutes() {
	read := func(pattern string, fn apiFunc) { s.mux.Handle(pattern, s.api(store.ScopeRead, http.StatusOK, fn)) }
	preview := func(pattern string, status int, fn apiFunc) {
		s.mux.Handle(pattern, s.api(store.ScopePreview, status, fn))
	}

	read("GET /api/v1/racks", s.apiRacks)
	read("GET /api/v1/racks/{id}", s.apiRack)
	read("GET /api/v1/devices", s.apiDevices)
	read("GET /api/v1/networks", s.apiNetworks)
	read("GET /api/v1/networks/{id}", s.apiNetwork)
	read("GET /api/v1/probes", s.apiProbes)
	read("GET /api/v1/incidents", s.apiIncidents)
	read("GET /api/v1/integrations", s.apiIntegrations)
	read("GET /api/v1/machines", s.apiMachines)
	read("GET /api/v1/machines/{id}", s.apiMachine)

	preview("POST /api/v1/machines/{id}/check", http.StatusAccepted, s.apiCheckMachine)
	preview("POST /api/v1/machines/{id}/preview", http.StatusAccepted, s.apiPreviewMachine)
	preview("GET /api/v1/jobs/{id}", http.StatusOK, s.apiJob) // its plan can show files of the machine

	s.mux.Handle("/api/", s.api(store.ScopeRead, http.StatusOK, func(r *http.Request) (any, error) {
		return nil, apiFail(http.StatusNotFound, "there is no %s %s", r.Method, r.URL.Path)
	}))
}

// apiError is an error whose text is meant for the caller.
type apiError struct {
	status int
	text   string
}

func (e apiError) Error() string { return e.text }

func apiFail(status int, format string, args ...any) error {
	return apiError{status, fmt.Sprintf(format, args...)}
}

type apiErrorBody struct {
	Error string `json:"error"`
}

// api runs fn for a request whose token has scope.
func (s *Server) api(scope string, status int, fn apiFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		out, err := s.answerAPI(r, scope, fn)
		if err == nil {
			writeJSON(w, status, out)
			return
		}
		status, text := apiErrorStatus(err)
		switch status {
		case http.StatusUnauthorized:
			w.Header().Set("WWW-Authenticate", `Bearer realm="backplane"`)
		case http.StatusInternalServerError:
			s.logger.Error("api request", "method", r.Method, "path", r.URL.Path, "err", err)
		}
		writeJSON(w, status, apiErrorBody{text})
	})
}

func (s *Server) answerAPI(r *http.Request, scope string, fn apiFunc) (any, error) {
	scheme, raw, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") || raw == "" {
		return nil, apiFail(http.StatusUnauthorized, "send an API token as Authorization: Bearer <token>")
	}
	token, err := s.store.UseAPIToken(r.Context(), strings.TrimSpace(raw))
	if errors.Is(err, store.ErrNotFound) {
		return nil, apiFail(http.StatusUnauthorized, "this API token is unknown, revoked or expired")
	}
	if err != nil {
		return nil, err
	}
	if !token.Allows(scope) {
		return nil, apiFail(http.StatusForbidden, "this needs an API token that may check machines and preview changes; %s may only read", token.Name)
	}
	return fn(r.WithContext(context.WithValue(r.Context(), ctxTokenKey, token)))
}

// apiErrorStatus picks the status for err and the text to send. What went wrong inside stays in the log.
func apiErrorStatus(err error) (int, string) {
	if fail, ok := errors.AsType[apiError](err); ok {
		return fail.status, fail.text
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, "not found"
	case errors.Is(err, store.ErrConflict):
		return http.StatusConflict, err.Error()
	case errors.Is(err, fleet.ErrFleetNotConfigured), errors.Is(err, fleet.ErrQueueFull), errors.Is(err, fleet.ErrShuttingDown):
		return http.StatusServiceUnavailable, err.Error()
	}
	return http.StatusInternalServerError, "something went wrong; Backplane's log says what"
}

// apiID reads the id in the path. One that isn't a number can't exist.
func apiID(r *http.Request) (int64, error) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		return 0, store.ErrNotFound
	}
	return id, nil
}

func (s *Server) apiRacks(r *http.Request) (any, error) {
	racks, err := s.store.ListRacks(r.Context())
	if err != nil {
		return nil, err
	}
	out := make([]apiRack, 0, len(racks))
	for _, rack := range racks {
		item, _, _, err := s.loadAPIRack(r.Context(), rack)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return apiList[apiRack]{out}, nil
}

func (s *Server) apiRack(r *http.Request) (any, error) {
	id, err := apiID(r)
	if err != nil {
		return nil, err
	}
	rack, err := s.store.GetRack(r.Context(), id)
	if err != nil {
		return nil, err
	}
	out := apiRackDetail{}
	var cables []store.Cable
	if out.apiRack, out.Devices, cables, err = s.loadAPIRack(r.Context(), rack); err != nil {
		return nil, err
	}
	ports, err := s.store.ListRackPorts(r.Context(), id)
	if err != nil {
		return nil, err
	}
	drives, err := s.store.ListRackDrives(r.Context(), id)
	if err != nil {
		return nil, err
	}
	for i := range out.Devices {
		d := &out.Devices[i]
		d.Ports, d.Drives = apiEach(ports[d.ID], newAPIPort), apiEach(drives[d.ID], newAPIDrive)
	}
	out.Cables = apiEach(cables, newAPICable)
	return out, nil
}

// loadAPIRack returns a rack with its totals, its devices without their ports, and its cables.
func (s *Server) loadAPIRack(ctx context.Context, rack store.Rack) (apiRack, []apiDevice, []store.Cable, error) {
	devices, err := s.store.ListRackDevices(ctx, rack.ID)
	if err != nil {
		return apiRack{}, nil, nil, err
	}
	cables, err := s.store.ListRackCables(ctx, rack.ID)
	if err != nil {
		return apiRack{}, nil, nil, err
	}
	var live map[int64]store.LiveDevice
	if !rack.IsBlueprint() {
		live = s.ints.Live().LoadRackLiveState(devices, nil).Devices
	}
	out := newAPIDevices(devices, live)
	return newAPIRack(rack, store.SummarizeRack(rack, devices, cables, live), out), out, cables, nil
}

func (s *Server) apiDevices(r *http.Request) (any, error) {
	devices, err := s.store.ListAllDevices(r.Context())
	if err != nil {
		return nil, err
	}
	racks, err := s.store.ListRacks(r.Context())
	if err != nil {
		return nil, err
	}
	plans := map[int64]bool{}
	for _, rack := range racks {
		plans[rack.ID] = rack.IsBlueprint()
	}
	// A device in a plan keeps its link to a live one, but says nothing about it.
	mounted := slices.DeleteFunc(slices.Clone(devices), func(d store.Device) bool { return plans[d.RackID] })
	return apiList[apiDevice]{newAPIDevices(devices, s.ints.Live().LoadRackLiveState(mounted, nil).Devices)}, nil
}

func (s *Server) apiNetworks(r *http.Request) (any, error) {
	networks, err := s.store.ListNetworks(r.Context())
	if err != nil {
		return nil, err
	}
	return apiList[apiNetwork]{apiEach(networks, newAPINetwork)}, nil
}

func (s *Server) apiNetwork(r *http.Request) (any, error) {
	id, err := apiID(r)
	if err != nil {
		return nil, err
	}
	network, err := s.store.GetNetwork(r.Context(), id)
	if err != nil {
		return nil, err
	}
	addresses, err := s.store.ListIPAllocations(r.Context(), id)
	if err != nil {
		return nil, err
	}
	return apiNetworkDetail{newAPINetwork(network), apiEach(addresses, newAPIAddress)}, nil
}

func (s *Server) apiProbes(r *http.Request) (any, error) {
	probes, err := s.store.ListProbes(r.Context())
	if err != nil {
		return nil, err
	}
	return apiList[apiProbe]{apiEach(probes, newAPIProbe)}, nil
}

func (s *Server) apiIncidents(r *http.Request) (any, error) {
	incidents, err := s.store.ListOpenIncidents(r.Context())
	if err != nil {
		return nil, err
	}
	return apiList[apiIncident]{apiEach(incidents, newAPIIncident)}, nil
}

func (s *Server) apiIntegrations(r *http.Request) (any, error) {
	integrations, err := s.store.ListIntegrations(r.Context())
	if err != nil {
		return nil, err
	}
	return apiList[apiIntegration]{apiEach(integrations, newAPIIntegration)}, nil
}

// loadAPIMachines returns every machine with the line that the home page shows for it.
func (s *Server) loadAPIMachines(ctx context.Context) ([]apiMachine, error) {
	in, err := s.loadHome(ctx)
	if err != nil {
		return nil, err
	}
	return apiEach(homeMachines(in), func(m homeMachine) apiMachine {
		return newAPIMachine(m, machineLine(m, in.now, in.next).Status)
	}), nil
}

func (s *Server) apiMachines(r *http.Request) (any, error) {
	machines, err := s.loadAPIMachines(r.Context())
	if err != nil {
		return nil, err
	}
	return apiList[apiMachine]{machines}, nil
}

// apiMachineJobs is how many of its last jobs a machine shows.
const apiMachineJobs = 10

func (s *Server) apiMachine(r *http.Request) (any, error) {
	id, err := apiID(r)
	if err != nil {
		return nil, err
	}
	machines, err := s.loadAPIMachines(r.Context())
	if err != nil {
		return nil, err
	}
	for _, m := range machines {
		if m.ID != id {
			continue
		}
		jobs, err := s.store.ListFleetJobs(r.Context(), id, apiMachineJobs)
		if err != nil {
			return nil, err
		}
		return apiMachineDetail{m, apiEach(jobs, newAPIJob)}, nil
	}
	return nil, store.ErrNotFound
}

func (s *Server) apiCheckMachine(r *http.Request) (any, error) {
	return s.startAPIJob(r, "status", func(ctx context.Context, id int64, actor string) (store.FleetJob, error) {
		return s.fleet.EnqueueRefresh(ctx, id, actor, false)
	})
}

// apiPreviewMachine asks arcus what it would change. Previews of a rollback or of turning a module
// on or off are left to the machine's page.
func (s *Server) apiPreviewMachine(r *http.Request) (any, error) {
	return s.startAPIJob(r, "preview", func(ctx context.Context, id int64, actor string) (store.FleetJob, error) {
		return s.fleet.EnqueuePreview(ctx, id, actor, "apply", "", false)
	})
}

// apiJobPause is how long a machine has peace after a job by a token, until a token can start another
// of the same kind.
const apiJobPause = 30 * time.Second

// startAPIJob queues a job, or returns the one of its kind that a token has running on the machine or
// that ended moments ago. So a script in a loop can't fill the queue that updates wait in. Nor can it
// wait for an update to end, because the checks of other machines would then wait for it.
func (s *Server) startAPIJob(r *http.Request, kind string, start func(ctx context.Context, id int64, actor string) (store.FleetJob, error)) (any, error) {
	id, err := apiID(r)
	if err != nil {
		return nil, err
	}
	s.apiJobs.Lock()
	defer s.apiJobs.Unlock()
	job, err := s.store.RecentTokenJob(r.Context(), id, kind, time.Now().Add(-apiJobPause))
	if err == nil {
		return newAPIJob(job), nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	active, err := s.store.ListActiveFleetJobs(r.Context())
	if err != nil {
		return nil, err
	}
	for _, j := range active {
		if j.HostID == id && j.Changing() {
			return nil, apiFail(http.StatusConflict, "%s is being changed right now (job %d); try again when that is done", j.HostName, j.ID)
		}
	}
	if err := s.store.TrimTokenJobs(r.Context(), id, kind); err != nil {
		return nil, err
	}
	token, _ := r.Context().Value(ctxTokenKey).(store.APIToken)
	if job, err = start(r.Context(), id, token.Actor()); err != nil {
		return nil, err
	}
	return newAPIJob(job), nil
}

func (s *Server) apiJob(r *http.Request) (any, error) {
	id, err := apiID(r)
	if err != nil {
		return nil, err
	}
	job, err := s.store.GetFleetJob(r.Context(), id)
	if err != nil {
		return nil, err
	}
	out := apiJobDetail{apiJob: newAPIJob(job)}
	if job.Kind == "preview" && job.Status == "succeeded" {
		plan, err := fleet.ParseArcusPreview(job.PlanJSON)
		if err != nil {
			return nil, err
		}
		out.Plan = newAPIPlan(plan)
	}
	return out, nil
}
