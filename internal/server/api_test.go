package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/grunclepug/backplane/internal/config"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

const apiPassword = "password123"

const apiPreviewJSON = `{"schema_version":1,"action":"apply","plan_hash":"` + "%s" + `","requires_interactive":false,
	"review_reasons":["changes /etc/fstab"],"dot":{"tracked":true,"commit":"%s"},"host_changes":[],
	"steps":[{"stage":9,"stage_name":"user setup","op":"link","module":"shell","root":false,"names":["zsh"],"description":"link .zshrc"}],
	"diffs":[{"path":"/etc/fstab","status":"diff","diff":"-a\n+b\n"}]}`

// apiEnv is a server with one user and an answering machine.
type apiEnv struct {
	srv  *Server
	st   *store.Store
	user store.User
	// hold keeps the machine from answering until it is closed.
	hold chan struct{}
}

func newAPIEnv(t *testing.T) *apiEnv {
	t.Helper()
	e := &apiEnv{hold: make(chan struct{})}
	dialer := &stubDialer{fn: func(ctx context.Context, _ bpssh.Target, cmd string, _ bpssh.ExecOptions) (bpssh.ExecResult, error) {
		select {
		case <-e.hold:
		case <-ctx.Done():
			return bpssh.ExecResult{}, ctx.Err()
		}
		if strings.Contains(cmd, " apply -n -json") {
			return bpssh.ExecResult{Stdout: fmt.Sprintf(apiPreviewJSON, strings.Repeat("a", 64), strings.Repeat("b", 40))}, nil
		}
		return bpssh.ExecResult{}, errors.New("connection refused")
	}}
	e.srv, e.st, _ = newConfiguredTestServer(t, config.Config{}, dialer)
	user, err := e.st.CreateInitialUser(t.Context(), "admin", apiPassword)
	if err != nil {
		t.Fatal(err)
	}
	e.user = user
	return e
}

func (e *apiEnv) token(t *testing.T, name, scope string) string {
	t.Helper()
	raw, err := e.st.CreateAPIToken(t.Context(), e.user.ID, name, scope, time.Hour, apiPassword)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (e *apiEnv) machine(t *testing.T, name string) store.ManagedHost {
	t.Helper()
	h, err := e.st.CreateManagedHost(t.Context(), store.ManagedHost{Name: name, Address: name + ".example.test", SSHPort: 22, SSHUser: "ops", Enabled: true, Tags: "server", Notes: "In the hall"})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// call sends a request with token and returns the status and the body.
func (e *apiEnv) call(t *testing.T, token, method, path string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s %s: content type %q, cache %q", method, path, ct, rec.Header().Get("Cache-Control"))
	}
	return rec.Code, rec.Body.Bytes()
}

func (e *apiEnv) startJob(t *testing.T, token, path string) apiJob {
	t.Helper()
	code, body := e.call(t, token, http.MethodPost, path)
	var job apiJob
	if err := json.Unmarshal(body, &job); code != http.StatusAccepted || err != nil {
		t.Fatalf("POST %s = %d %s", path, code, body)
	}
	return job
}

func (e *apiEnv) waitJob(t *testing.T, token string, id int64) apiJobDetail {
	t.Helper()
	for range 500 {
		_, body := e.call(t, token, http.MethodGet, fmt.Sprintf("/api/v1/jobs/%d", id))
		var job apiJobDetail
		if err := json.Unmarshal(body, &job); err != nil {
			t.Fatalf("job %d: %v: %s", id, err, body)
		}
		if job.FinishedAt != nil {
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %d didn't finish", id)
	return apiJobDetail{}
}

func TestAPIAccess(t *testing.T) {
	e := newAPIEnv(t)
	close(e.hold)
	machine := e.machine(t, "web")
	read, preview := e.token(t, "reader", store.ScopeRead), e.token(t, "previewer", store.ScopePreview)
	revoked := e.token(t, "old", store.ScopePreview)
	tokens, err := e.st.ListAPITokens(t.Context(), e.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range tokens {
		if tok.Name == "old" {
			if _, err := e.st.RevokeAPIToken(t.Context(), e.user.ID, tok.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := fmt.Sprintf("/api/v1/machines/%d/check", machine.ID)

	for _, tc := range []struct {
		name, token, method, path string
		want                      int
	}{
		{"no token", "", "GET", "/api/v1/racks", 401},
		{"made up", "bp_" + strings.Repeat("0", 64), "GET", "/api/v1/racks", 401},
		{"revoked", revoked, "GET", "/api/v1/racks", 401},
		{"no token on an unknown path", "", "GET", "/api/v2/racks", 401},
		{"read", read, "GET", "/api/v1/racks", 200},
		{"read starts a check", read, "POST", check, 403},
		{"read starts a preview", read, "POST", fmt.Sprintf("/api/v1/machines/%d/preview", machine.ID), 403},
		{"read opens a job", read, "GET", "/api/v1/jobs/1", 403},
		{"preview reads", preview, "GET", "/api/v1/racks", 200},
		{"unknown path", read, "GET", "/api/v1/users", 404},
		{"unknown rack", read, "GET", "/api/v1/racks/99", 404},
		{"id that is no number", read, "GET", "/api/v1/networks/x", 404},
		{"unknown machine", read, "GET", "/api/v1/machines/99", 404},
		{"unknown machine to check", preview, "POST", "/api/v1/machines/99/check", 404},
		{"unknown job", preview, "GET", "/api/v1/jobs/99", 404},
		{"write to a rack", preview, "DELETE", "/api/v1/racks/1", 404},
	} {
		code, body := e.call(t, tc.token, tc.method, tc.path)
		var out apiErrorBody
		if err := json.Unmarshal(body, &out); code != tc.want || err != nil || (out.Error == "") != (code == 200) {
			t.Errorf("%s: %d %s, want %d", tc.name, code, body, tc.want)
		}
	}
	if jobs, err := e.st.ListFleetJobs(t.Context(), machine.ID, 10); err != nil || len(jobs) != 0 {
		t.Errorf("refused requests left jobs %v, %v", jobs, err)
	}
}

// A signed-in browser must not be a way into the API, nor a token a way into the pages.
func TestAPITokenAndSessionStayApart(t *testing.T) {
	e := newAPIEnv(t)
	token := e.token(t, "previewer", store.ScopePreview)
	session, err := e.st.CreateSession(t.Context(), e.user.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/racks", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
		t.Errorf("the API with a session cookie = %d, WWW-Authenticate %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	for _, path := range []string{"/racks", "/account", "/backups"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
			t.Errorf("%s with a token = %d to %q", path, rec.Code, rec.Header().Get("Location"))
		}
	}
}

func TestAPIStartsFewJobs(t *testing.T) {
	e := newAPIEnv(t)
	token := e.token(t, "script", store.ScopePreview)
	a, b := e.machine(t, "web"), e.machine(t, "db")

	job := e.startJob(t, token, fmt.Sprintf("/api/v1/machines/%d/preview", a.ID))
	if job.StartedBy != "api:script" || job.Kind != "preview" || job.Machine != "web" {
		t.Errorf("job = %+v", job)
	}
	other := e.startJob(t, token, fmt.Sprintf("/api/v1/machines/%d/check", b.ID))
	// Asking again gives the same job, for another token and at the same moment too.
	second := e.token(t, "second", store.ScopePreview)
	check := make(chan int64, 8)
	for i := range cap(check) {
		go func() {
			code, body := e.call(t, []string{token, second}[i%2], http.MethodPost, fmt.Sprintf("/api/v1/machines/%d/check", a.ID))
			var job apiJob
			if err := json.Unmarshal(body, &job); code != http.StatusAccepted || err != nil {
				t.Errorf("check = %d %s", code, body)
			}
			check <- job.ID
		}()
	}
	first := <-check
	for range cap(check) - 1 {
		if id := <-check; id != first || id == job.ID {
			t.Errorf("checks at the same moment are jobs %d and %d, the preview is %d", first, id, job.ID)
		}
	}
	close(e.hold)
	if got := e.waitJob(t, token, other.ID); got.Kind != "status" || got.Plan != nil {
		t.Errorf("check = %+v", got)
	}
	got := e.waitJob(t, token, job.ID)
	if got.Status != "succeeded" || got.Plan == nil || !got.Plan.NeedsReview || len(got.Plan.Steps) != 1 || got.Plan.Diffs[0].Diff != "-a\n+b\n" {
		t.Errorf("preview = %+v", got)
	}
	if again := e.startJob(t, second, fmt.Sprintf("/api/v1/machines/%d/preview", a.ID)); again.ID != job.ID || again.FinishedAt == nil {
		t.Errorf("a preview right after the last one = %+v", again)
	}
	// The machine's page keeps showing what its owner asked for.
	mine, err := e.srv.fleet.EnqueuePreview(t.Context(), a.ID, "admin", "apply", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.waitJob(t, token, mine.ID); got.StartedBy != "user" {
		t.Errorf("job of the owner = %+v", got)
	}
	theirs, err := e.srv.fleet.EnqueuePreview(t.Context(), a.ID, "api:script", "apply", "", false)
	if err != nil {
		t.Fatal(err)
	}
	e.waitJob(t, token, theirs.ID)
	page, err := e.srv.buildFleetHostViewData(t.Context(), a.ID, store.Session{}, "")
	if err != nil || page.LatestPreview == nil || page.LatestPreview.ID != mine.ID {
		t.Errorf("the machine's page shows preview %+v, want %d (%v)", page.LatestPreview, mine.ID, err)
	}

	off, err := e.st.GetManagedHost(t.Context(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	off.Enabled = false
	if _, err := e.st.UpdateManagedHost(t.Context(), off); err != nil {
		t.Fatal(err)
	}
	if code, body := e.call(t, token, "POST", fmt.Sprintf("/api/v1/machines/%d/preview", b.ID)); code != http.StatusConflict {
		t.Errorf("a preview of a machine that is switched off = %d %s", code, body)
	}
}

// A script in a loop leaves a pause between its jobs and only a few of them behind.
func TestAPIJobsInALoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newAPIEnv(t)
		close(e.hold)
		token := e.token(t, "script", store.ScopePreview)
		h := e.machine(t, "web")
		path := fmt.Sprintf("/api/v1/machines/%d/preview", h.ID)
		started := map[int64]bool{}
		for range 10 * 60 / 5 {
			started[e.startJob(t, token, path).ID] = true
			time.Sleep(5 * time.Second)
		}
		if len(started) < 10 || len(started) > 20 {
			t.Errorf("%d previews in 10 minutes", len(started))
		}
		// The last one had ended when no other was started, so it isn't among those that are trimmed.
		if jobs, err := e.st.ListFleetJobs(t.Context(), h.ID, 100); err != nil || len(jobs) != 4 {
			t.Errorf("%d jobs are left, %v", len(jobs), err)
		}
	})
}

func TestAPIWhileAMachineChanges(t *testing.T) {
	e := newAPIEnv(t)
	token := e.token(t, "script", store.ScopePreview)
	h := e.machine(t, "web")
	update, err := e.st.CreateFleetJob(t.Context(), store.FleetJob{HostID: h.ID, Kind: "tend_run", Actor: "admin", Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"check", "preview"} {
		if code, body := e.call(t, token, "POST", fmt.Sprintf("/api/v1/machines/%d/%s", h.ID, action)); code != http.StatusConflict || !strings.Contains(string(body), "web is being changed right now") {
			t.Errorf("%s during an update = %d %s", action, code, body)
		}
	}
	// One that came in just before the update doesn't take its place on the pages.
	if _, err := e.st.CreateFleetJob(t.Context(), store.FleetJob{HostID: h.ID, Kind: "status", Actor: "api:script", Status: "queued"}); err != nil {
		t.Fatal(err)
	}
	page, err := e.srv.buildFleetHostViewData(t.Context(), h.ID, store.Session{}, "")
	if err != nil || page.ActiveJob == nil || page.ActiveJob.ID != update.ID || page.Verdict.UpdateMode != "" {
		t.Errorf("the machine's page shows job %+v and offers %q (%v)", page.ActiveJob, page.Verdict.UpdateMode, err)
	}
}

// What a token found out just before a change says nothing about the machine after it.
func TestAPIAsksAgainAfterAChange(t *testing.T) {
	e := newAPIEnv(t)
	close(e.hold)
	token := e.token(t, "script", store.ScopePreview)
	h := e.machine(t, "web")
	path := fmt.Sprintf("/api/v1/machines/%d/preview", h.ID)
	first := e.startJob(t, token, path)
	e.waitJob(t, token, first.ID)

	update, err := e.st.CreateFleetJob(t.Context(), store.FleetJob{HostID: h.ID, Kind: "tend_run", Actor: "admin", Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := e.call(t, token, "POST", path); code != http.StatusConflict {
		t.Errorf("the same preview during an update = %d %s", code, body)
	}
	if err := e.st.CompleteFleetJob(t.Context(), update.ID, store.FleetJobCompletion{Status: "succeeded", BumpMutationSeq: true}); err != nil {
		t.Fatal(err)
	}
	second := e.startJob(t, token, path)
	if second.ID == first.ID {
		t.Error("the preview after an update is the one from before it")
	}
	e.waitJob(t, token, second.ID)

	if h, err = e.st.GetManagedHost(t.Context(), h.ID); err != nil {
		t.Fatal(err)
	}
	h.Address = "other.example.test"
	if _, err := e.st.UpdateManagedHost(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	if third := e.startJob(t, token, path); third.ID == second.ID {
		t.Error("the preview at a new address is the one of the old address")
	}
}

func TestAPIMachineToReview(t *testing.T) {
	m := homeMachines(homeInput{hosts: []store.ManagedHostWithStatus{box(1, "pc", oldTend, review(1))}})[0]
	if got := newAPIMachine(m, ""); got.State != "review" || !got.Updates.SetupReview {
		t.Errorf("state %q, setup needs review: %v", got.State, got.Updates.SetupReview)
	}
}

func TestAPIJobsNameNoUser(t *testing.T) {
	for _, tt := range []struct{ actor, problem, by, shown string }{
		{"admin", "cancelled by admin", "user", "cancelled"},
		{"admin", "connection refused", "user", "connection refused"},
		{"api:script", "cancelled by admin", "api:script", "cancelled"},
		{store.ActorPoller, "", "poller", ""},
		{store.ActorReconciler, "", "poller", ""},
		{store.ActorSchedule, "", "schedule", ""},
	} {
		if got := newAPIJob(store.FleetJob{Actor: tt.actor, ErrorText: tt.problem}); got.StartedBy != tt.by || got.Error != tt.shown {
			t.Errorf("%s, %q = %s, %q", tt.actor, tt.problem, got.StartedBy, got.Error)
		}
	}
}

// Tokens are for tools that run on their own, so they work while nobody has unlocked Backplane.
func TestAPIWhileLocked(t *testing.T) {
	e := newAPIEnv(t)
	token := e.token(t, "script", store.ScopeRead)
	session, err := e.st.CreateSession(t.Context(), e.user.ID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.LockSession(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	if code, body := e.call(t, token, "GET", "/api/v1/racks"); code != http.StatusOK {
		t.Errorf("the API while locked = %d %s", code, body)
	}
}

func TestAPIRackCounts(t *testing.T) {
	devices := []store.Device{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}, {ID: 5}}
	live := map[int64]store.LiveDevice{1: {State: "online"}, 2: {State: "online", Stale: true}, 3: {State: "offline"}, 4: {State: "degraded"}}
	got := newAPIRack(store.Rack{}, store.RackSummary{DeviceCount: 5}, newAPIDevices(devices, live)).Summary
	if got.Devices != 5 || got.Online != 1 || got.Offline != 2 || got.Stale != 1 {
		t.Errorf("summary = %+v", got)
	}
}

func TestAPIWithoutFleet(t *testing.T) {
	srv, st, _ := newConfiguredTestServer(t, config.Config{}, nil)
	user, err := st.CreateInitialUser(t.Context(), "admin", apiPassword)
	if err != nil {
		t.Fatal(err)
	}
	e := &apiEnv{srv: srv, st: st, user: user}
	h := e.machine(t, "web")
	if code, body := e.call(t, e.token(t, "script", store.ScopePreview), "POST", fmt.Sprintf("/api/v1/machines/%d/check", h.ID)); code != http.StatusServiceUnavailable {
		t.Errorf("check without a way to reach machines = %d %s", code, body)
	}
}

var apiTime = regexp.MustCompile(`"\d{4}-\d\d-\d\dT[^"]+"`)

// TestAPIAnswers compares every answer with testdata/api_v1.json. Fields may be added to v1; a field
// that goes away or changes breaks the scripts that use it. UPDATE_GOLDEN=1 writes the file.
func TestAPIAnswers(t *testing.T) {
	e := newAPIEnv(t)
	close(e.hold)
	e.fill(t)
	token := e.token(t, "script", store.ScopePreview)
	for _, action := range []string{"check", "preview"} {
		e.waitJob(t, token, e.startJob(t, token, "/api/v1/machines/1/"+action).ID)
	}

	var got bytes.Buffer
	got.WriteString("{")
	for i, path := range []string{
		"racks", "racks/1", "devices", "networks", "networks/1", "probes", "incidents", "integrations", "machines", "machines/1", "jobs/1", "jobs/2",
	} {
		code, body := e.call(t, token, "GET", "/api/v1/"+path)
		if code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, code, body)
		}
		if strings.Contains(string(body), "s3cret") {
			t.Errorf("%s gives away a secret: %s", path, body)
		}
		if i > 0 {
			got.WriteString(",")
		}
		fmt.Fprintf(&got, "%q:%s", path, apiTime.ReplaceAll(body, []byte(`"TIME"`)))
	}
	got.WriteString("}")
	var out bytes.Buffer
	if err := json.Indent(&out, got.Bytes(), "", "  "); err != nil {
		t.Fatal(err)
	}
	out.WriteString("\n")

	const golden = "testdata/api_v1.json"
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(golden, out.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	g, w := strings.Split(out.String(), "\n"), strings.Split(string(want), "\n")
	for i := range min(len(g), len(w)) {
		if g[i] != w[i] {
			t.Fatalf("%s:%d says\n%s\nbut the API answers\n%s", golden, i+1, w[i], g[i])
		}
	}
	if len(g) != len(w) {
		t.Fatalf("%s has %d lines, the API answers %d", golden, len(w), len(g))
	}
}

// fill stores one of everything that the API shows, with a secret wherever one can be.
func (e *apiEnv) fill(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	site, err := e.st.CreateSite(ctx, "Home", "home", "")
	ok(err)
	source, err := e.st.CreateIntegration(ctx, store.Integration{
		SiteID: site.ID, Name: "gateway", Kind: "unifi", BaseURL: "https://user:s3cret@192.0.2.1", APIKey: "s3cret", LocalUsername: "s3cret", LocalPassword: "s3cret", Enabled: true,
	})
	ok(err)
	rack, err := e.st.CreateRack(ctx, store.Rack{SiteID: site.ID, Name: "Hall", UHeight: 12, Mode: "live", Notes: "Next to the door"})
	ok(err)
	ports := []store.TemplatePort{{Idx: 1, Name: "1", Kind: "rj45", Face: "front", SpeedMbps: 1000}}
	sw, err := e.st.CreateDevice(ctx, store.Device{
		RackID: rack.ID, Name: "switch", Manufacturer: "Ubiquiti", Category: "switch", UPosition: 2, UHeight: 1, Face: "front", WattageW: 40, WeightKG: 3,
		MgmtIP: "192.0.2.2", MgmtURL: "https://user:s3cret@192.0.2.2/?key=s3cret", MAC: "02:00:00:00:00:02", IntegrationID: &source.ID, ExternalID: "sw1",
	}, ports)
	ok(err)
	nas, err := e.st.CreateDevice(ctx, store.Device{RackID: rack.ID, Name: "nas", Category: "nas", UPosition: 4, UHeight: 2, Face: "front"}, ports)
	ok(err)
	_, err = e.st.SyncDeviceHardwareFromLive(ctx, nas.ID, nil, []store.LiveDrive{{Name: "sda", DriveType: "ssd", Model: "Fast", SizeBytes: 1 << 40, Pool: "tank"}}, false)
	ok(err)
	plan, err := e.st.CreateRack(ctx, store.Rack{SiteID: site.ID, Name: "Next year", UHeight: 12, Mode: "live"})
	ok(err)
	_, err = e.st.CreateDevice(ctx, store.Device{
		RackID: plan.ID, Name: "switch", Category: "switch", UPosition: 1, UHeight: 1, Face: "front", IntegrationID: &source.ID, ExternalID: "sw2",
	}, nil)
	ok(err)
	ok(e.st.SetRackMode(ctx, plan.ID, "blueprint")) // which keeps the link of its switch
	rackPorts, err := e.st.ListRackPorts(ctx, rack.ID)
	ok(err)
	_, err = e.st.CreateCable(ctx, store.Cable{
		RackID: rack.ID, PortAID: rackPorts[sw.ID][0].ID, PortASide: "front", PortBID: rackPorts[nas.ID][0].ID, PortBSide: "front", CableType: "cat6", LengthM: 0.5, Label: "uplink",
	})
	ok(err)
	e.srv.ints.Live().ReplaceSuccess(source.ID, site.ID, store.SnapshotPayload{Devices: []store.LiveDevice{
		{ExternalID: "sw1", Name: "switch", State: "online", IP: "192.0.2.2", Firmware: "7.0.0", UpdateAvailable: true, UptimeSec: 60, CPUPct: 4, MemPct: 30, TempC: 41},
		{ExternalID: "sw2", Name: "next switch", State: "online", IP: "192.0.2.3"},
	}})

	network, err := e.st.CreateNetwork(ctx, store.Network{SiteID: site.ID, Name: "LAN", CIDR: "192.0.2.0/24", VLANID: 10, Gateway: "192.0.2.1", DNS: "192.0.2.1"})
	ok(err)
	ok(e.st.CreateIPAllocation(ctx, store.IPAllocation{NetworkID: network.ID, IP: "192.0.2.2", Hostname: "switch", MAC: "02:00:00:00:00:02", Status: "static", DeviceID: &sw.ID}))

	probe, err := e.st.CreateProbe(ctx, store.Probe{
		Name: "App", GroupName: "web", Kind: "http", Target: "https://user:s3cret@app.example.test/health?key=s3cret", ExpectedStatus: 200, DeviceID: &nas.ID, Enabled: true,
	})
	ok(err)
	ok(e.st.RecordProbeResult(ctx, probe.ID, "down", 12.5, 100, "HTTP 500 (expected 200)", 2))
	_, err = e.st.OpenIncident(ctx, store.Incident{Key: "probe:1", Severity: "critical", Source: "probe:App", Title: "App is down", Message: "https://app.example.test: HTTP 500 (expected 200)"})
	ok(err)
	ok(e.st.CreateAlertWebhook(ctx, "chat", "discord", "https://discord.example.test/s3cret", ""))

	h := e.machine(t, "web")
	ok(e.st.SaveHostKey(ctx, h.ID, h.ConfigVersion, "ssh-ed25519 s3cret"))
}
