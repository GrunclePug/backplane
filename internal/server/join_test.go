package server

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	xssh "golang.org/x/crypto/ssh"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/fleet"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

// joinEnv is a Backplane with a real SSH client, for machines that run in the test process.
type joinEnv struct {
	*homeEnv
	client     xssh.PublicKey
	knownHosts string
}

func newJoinEnv(t *testing.T) *joinEnv {
	t.Helper()
	dir := t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := xssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := xssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{SecureCookies: true, SSHKeyPath: filepath.Join(dir, "key"), SSHKnownHosts: filepath.Join(dir, "known_hosts")}
	if err := errors.Join(os.WriteFile(cfg.SSHKeyPath, pem.EncodeToMemory(block), 0o600), os.WriteFile(cfg.SSHKnownHosts, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	client, err := bpssh.NewClient(cfg.SSHKeyPath, cfg.SSHKnownHosts, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return &joinEnv{newHomeEnvWith(t, cfg, client), signer.PublicKey(), cfg.SSHKnownHosts}
}

// testMachine is an SSH server without arcus and tend. Only the user "backplane" can sign in.
type testMachine struct {
	t       *testing.T
	port    int
	client  xssh.PublicKey
	keys    atomic.Pointer[[]xssh.Signer] // the ed25519 host key first
	signIns atomic.Int32
	hold    chan struct{} // if set, sign-ins wait for it
}

func (e *joinEnv) machine() *testMachine {
	e.t.Helper()
	m := &testMachine{t: e.t, client: e.client}
	m.reinstall()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = ln.Close() })
	m.port = ln.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go m.serve(conn)
		}
	}()
	return m
}

// reinstall gives the machine new host keys.
func (m *testMachine) reinstall() {
	m.t.Helper()
	_, ed, err1 := ed25519.GenerateKey(rand.Reader)
	ec, err2 := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	a, err3 := xssh.NewSignerFromKey(ed)
	b, err4 := xssh.NewSignerFromKey(ec)
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		m.t.Fatal(err)
	}
	m.keys.Store(&[]xssh.Signer{a, b})
}

func (m *testMachine) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	cfg := &xssh.ServerConfig{PublicKeyCallback: func(c xssh.ConnMetadata, key xssh.PublicKey) (*xssh.Permissions, error) {
		if c.User() != "backplane" || !bytes.Equal(key.Marshal(), m.client.Marshal()) {
			return nil, errors.New("no")
		}
		return nil, nil
	}}
	for _, k := range *m.keys.Load() {
		cfg.AddHostKey(k)
	}
	_, chans, reqs, err := xssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	go xssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, creqs, err := nc.Accept()
		if err != nil {
			return
		}
		for req := range creqs {
			_ = req.Reply(req.Type == "exec", nil)
			if req.Type != "exec" {
				continue
			}
			code := uint32(127)
			if string(req.Payload[4:]) == "true" {
				m.signIns.Add(1)
				if m.hold != nil {
					<-m.hold
				}
				code = 0
			}
			_, _ = ch.SendRequest("exit-status", false, binary.BigEndian.AppendUint32(nil, code))
			_ = ch.Close()
		}
	}
}

func (m *testMachine) hostKeys() (keys []string) {
	for _, k := range *m.keys.Load() {
		keys = append(keys, strings.TrimSpace(string(xssh.MarshalAuthorizedKey(k.PublicKey()))))
	}
	return keys
}

// form is what the script sends about the machine.
func (m *testMachine) form(code, name string) url.Values {
	return url.Values{
		"code": {code}, "name": {name}, "user": {"backplane"}, "address": {"127.0.0.1"}, "port": {strconv.Itoa(m.port)},
		"boot_id": {"00000000-0000-0000-0000-000000000000"}, "host_key": m.hostKeys(),
	}
}

// curl sends a request the way the script does, without a session.
func (e *joinEnv) curl(path string, form url.Values) (int, string) {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

var joinLineRe = regexp.MustCompile(`data-join-line>curl -fsS https://example\.com/join \| sudo sh -s -- https://example\.com ([A-Z2-7]{26})<`)

func joinPath(hostID int64) string {
	if hostID == 0 {
		return "/fleet/join"
	}
	return fmt.Sprintf("/fleet/hosts/%d/join", hostID)
}

// code asks for a line, for a new machine or for the one with this ID.
func (e *joinEnv) code(hostID int64) string {
	e.t.Helper()
	return e.codeWith(hostID, nil)
}

func (e *joinEnv) codeWith(hostID int64, form url.Values) string {
	e.t.Helper()
	rec := e.do(http.MethodPost, joinPath(hostID), form, "HX-Request")
	m := joinLineRe.FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusOK || m == nil {
		e.t.Fatalf("no line: %d %s", rec.Code, rec.Body.String())
	}
	return m[1]
}

func (e *joinEnv) hosts() []store.ManagedHost {
	e.t.Helper()
	hosts, err := e.st.ListManagedHosts(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	return hosts
}

// join adds a machine and returns it.
func (e *joinEnv) join(m *testMachine, name string) store.ManagedHost {
	e.t.Helper()
	if status, answer := e.curl("/join", m.form(e.code(0), name)); status != http.StatusOK {
		e.t.Fatalf("join: %d %s", status, answer)
	}
	e.settle()
	for _, h := range e.hosts() {
		if h.SSHPort == m.port {
			return h
		}
	}
	e.t.Fatal("the machine wasn't added")
	return store.ManagedHost{}
}

// settle waits until no check runs.
func (e *joinEnv) settle() {
	e.t.Helper()
	for range 500 {
		jobs, err := e.st.ListFleetJobs(e.t.Context(), 0, 100)
		if err != nil {
			e.t.Fatal(err)
		}
		busy := false
		for _, j := range jobs {
			busy = busy || j.IsActiveStatus()
		}
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatal("a check doesn't end")
}

const badCode = "This code is wrong, used or expired, so Backplane changed nothing. Get a new line from it."

func TestJoin(t *testing.T) {
	e := newJoinEnv(t)
	m := e.machine()
	code := e.code(0)

	// The script asks first. That changes nothing and leaves the code as it was.
	for range 2 {
		if status, answer := e.curl("/join/check", m.form(code, "nas.lan")); status != http.StatusOK {
			t.Fatalf("check: %d %s", status, answer)
		}
	}
	if n := len(e.hosts()); n != 0 || m.signIns.Load() != 0 {
		t.Fatalf("asking added %d machines and signed in %d times", n, m.signIns.Load())
	}

	status, answer := e.curl("/join", m.form(code, "nas.lan"))
	if status != http.StatusOK || answer != "Added nas. Backplane is checking it now." {
		t.Fatalf("join: %d %s", status, answer)
	}
	e.settle()
	hosts := e.hosts()
	if len(hosts) != 1 {
		t.Fatalf("machines: %+v", hosts)
	}
	h := hosts[0]
	if h.Name != "nas" || h.Address != "127.0.0.1" || h.SSHPort != m.port || h.SSHUser != "backplane" || h.HostKey != m.hostKeys()[0] ||
		!h.Enabled || !h.AllowRemoteApply || h.AllowAutoApproveCleanAUR || h.AutoUpdateSince != nil || h.Tags != "" {
		t.Errorf("saved %+v", h)
	}
	jobs, err := e.st.ListFleetJobs(t.Context(), h.ID, 10)
	if err != nil || len(jobs) != 1 || jobs[0].Kind != "status" || jobs[0].TargetRef != "probe-sudo" || jobs[0].Actor != "admin" {
		t.Errorf("first check: %+v %v", jobs, err)
	}
	if e.audited("fleet_join_code") != 1 || e.audited("fleet_create_host") != 1 {
		t.Error("joining isn't in the audit log")
	}
	entries, _ := e.st.ListAudit(t.Context(), 100)
	for _, a := range entries {
		if strings.Contains(fmt.Sprint(a), code) {
			t.Errorf("the audit log has the code: %+v", a)
		}
	}

	// Used, wrong, missing and expired codes get the same answer and add nothing.
	e.srv.joinCodes.put("EXPIRED", joinCode{expires: time.Now().Add(-time.Second)})
	other := e.machine()
	for _, c := range []string{code, "WRONG", "", "EXPIRED"} {
		for _, path := range []string{"/join/check", "/join"} {
			if status, answer := e.curl(path, other.form(c, "other")); status != http.StatusForbidden || answer != badCode {
				t.Errorf("%s with code %q: %d %s", path, c, status, answer)
			}
		}
	}
	if n := len(e.hosts()); n != 1 {
		t.Errorf("%d machines after bad codes", n)
	}
}

func TestJoinNamesAndController(t *testing.T) {
	e := newJoinEnv(t)
	if h := e.join(e.machine(), "nas"); h.Name != "nas" {
		t.Errorf("first is called %s", h.Name)
	}
	if h := e.join(e.machine(), "NAS.example"); h.Name != "NAS-2" {
		t.Errorf("second is called %s", h.Name)
	}
	if h := e.join(e.machine(), "nas"); h.Name != "nas-3" {
		t.Errorf("third is called %s", h.Name)
	}

	own, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Skip("no boot ID here")
	}
	m := e.machine()
	form := m.form(e.code(0), "box")
	form.Set("boot_id", strings.TrimSpace(string(own)))
	if status, answer := e.curl("/join", form); status != http.StatusOK {
		t.Fatalf("join: %d %s", status, answer)
	}
	if h := e.hosts()[0]; h.Name != "box" || h.Tags != "controller" {
		t.Errorf("Backplane's own machine: %+v", h)
	}
}

func TestJoinRefuses(t *testing.T) {
	e := newJoinEnv(t)
	m := e.machine()
	code := e.code(0)
	for name, change := range map[string]func(url.Values){
		"name":            func(f url.Values) { f.Set("name", "a b") },
		"no name":         func(f url.Values) { f.Del("name") },
		"user":            func(f url.Values) { f.Set("user", "x;id") },
		"option as user":  func(f url.Values) { f.Set("user", "-oProxyCommand=id") },
		"address":         func(f url.Values) { f.Set("address", "nas.example") },
		"port":            func(f url.Values) { f.Set("port", "0") },
		"no host key":     func(f url.Values) { f.Del("host_key") },
		"no ed25519":      func(f url.Values) { f["host_key"] = f["host_key"][1:] },
		"broken host key": func(f url.Values) { f.Set("host_key", "ssh-ed25519 AAAA") },
	} {
		form := m.form(code, "nas")
		change(form)
		if status, answer := e.curl("/join", form); status != http.StatusConflict {
			t.Errorf("%s: %d %s", name, status, answer)
		}
	}

	// Backplane signs in with exactly what the machine sent. The same code works when that is put right.
	for want, change := range map[string]func(url.Values){
		"unable to authenticate":         func(f url.Values) { f.Set("user", "ops") },
		"connection refused":             func(f url.Values) { f.Set("port", strconv.Itoa(closedPort(t))) },
		"another machine answers there.": func(f url.Values) { f["host_key"] = e.machine().hostKeys() },
	} {
		form := m.form(code, "nas")
		change(form)
		status, answer := e.curl("/join", form)
		if status != http.StatusConflict || !strings.Contains(answer, want) || !strings.Contains(answer, "Nothing was saved.") {
			t.Errorf("want %q: %d %s", want, status, answer)
		}
	}
	if n := len(e.hosts()); n != 0 {
		t.Fatalf("%d machines were added", n)
	}
	if status, answer := e.curl("/join", m.form(code, "nas")); status != http.StatusOK {
		t.Errorf("the code doesn't work any more: %d %s", status, answer)
	}
}

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestJoinOneRequestPerCode(t *testing.T) {
	e := newJoinEnv(t)
	m := e.machine()
	m.hold = make(chan struct{})
	code := e.code(0)
	first := make(chan int)
	go func() {
		status, _ := e.curl("/join", m.form(code, "nas"))
		first <- status
	}()
	for m.signIns.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	if status, answer := e.curl("/join", e.machine().form(code, "other")); status != http.StatusForbidden || answer != badCode {
		t.Errorf("second request: %d %s", status, answer)
	}
	close(m.hold)
	if status := <-first; status != http.StatusOK {
		t.Errorf("first request: %d", status)
	}
	if hosts := e.hosts(); len(hosts) != 1 || hosts[0].Name != "nas" {
		t.Errorf("machines: %+v", hosts)
	}
}

// The owner says that a machine is a laptop while Backplane signs in to connect it again.
func TestJoinKeepsAnEdit(t *testing.T) {
	e := newJoinEnv(t)
	m := e.machine()
	m.hold = make(chan struct{}, 1)
	m.hold <- struct{}{} // for the first time
	h := e.join(m, "nas")
	code := e.codeWith(h.ID, url.Values{"nights": {"1"}})
	type answer struct {
		status int
		text   string
	}
	done := make(chan answer)
	go func() {
		status, text := e.curl("/join", m.form(code, "nas"))
		done <- answer{status, text}
	}()
	for m.signIns.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	h, err := e.st.GetManagedHost(t.Context(), h.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.Tags = "work-laptop"
	if h, err = e.st.UpdateManagedHost(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	close(m.hold)
	if a := <-done; a.status != http.StatusConflict || !strings.Contains(a.text, "its settings have changed in the meantime") {
		t.Errorf("%d %s", a.status, a.text)
	}
	if h, err = e.st.GetManagedHost(t.Context(), h.ID); err != nil || h.Tags != "work-laptop" || h.AutoRestart || h.AutoUpdateSince != nil {
		t.Errorf("the machine is %+v, %v", h, err)
	}
}

func TestJoinKnownMachine(t *testing.T) {
	e := newJoinEnv(t)
	nas, pc, old := e.machine(), e.machine(), e.machine()
	e.join(nas, "nas")
	hPC := e.join(pc, "pc")
	// This one was added before host keys were saved. known_hosts has only its ECDSA key.
	if _, err := e.st.CreateManagedHost(t.Context(), store.ManagedHost{Name: "old", Address: "localhost", SSHPort: old.port, SSHUser: "backplane"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.knownHosts, fmt.Appendf(nil, "[localhost]:%d %s\n", old.port, old.hostKeys()[1]), 0o600); err != nil {
		t.Fatal(err)
	}
	before := e.hosts()

	knows, address := "Backplane already knows this machine as %s,", "Backplane knows %s at this address,"
	refused := func(what string, form url.Values, say, name string) {
		t.Helper()
		for _, path := range []string{"/join/check", "/join"} {
			status, answer := e.curl(path, form)
			if status != http.StatusConflict || !strings.HasPrefix(answer, fmt.Sprintf(say, name)) {
				t.Errorf("%s, %s: %d %s", what, path, status, answer)
			}
		}
	}
	refused("new code", nas.form(e.code(0), "nas"), knows, "nas")
	refused("new code, host key from known_hosts", old.form(e.code(0), "old"), knows, "old")
	refused("line of pc on nas", nas.form(e.code(hPC.ID), "nas"), knows, "nas")
	refused("line of pc on old", old.form(e.code(hPC.ID), "old"), knows, "old")
	nas.reinstall()
	refused("new code after a reinstallation", nas.form(e.code(0), "nas"), address, "nas")
	refused("line of pc on the reinstalled nas", nas.form(e.code(hPC.ID), "nas"), address, "nas")
	old.reinstall()
	refused("new code after a reinstallation, known by name", old.form(e.code(0), "old"), address, "old")

	if err := os.Remove(e.knownHosts); err != nil {
		t.Fatal(err)
	}
	if status, answer := e.curl("/join", e.machine().form(e.code(0), "new")); status != http.StatusInternalServerError {
		t.Errorf("without a readable known_hosts: %d %s", status, answer)
	}
	if after := e.hosts(); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("machines changed:\n%+v\n%+v", before, after)
	}
}

func TestConnectAgain(t *testing.T) {
	ctx := t.Context()
	e := newJoinEnv(t)
	m := e.machine()
	h := e.join(m, "nas")
	site, _ := e.st.CreateSite(ctx, "Lab", "lab", "")
	rack, _ := e.st.CreateRack(ctx, store.Rack{SiteID: site.ID, Name: "Core", UHeight: 24, Mode: "live"})
	dev, err := e.st.CreateDevice(ctx, store.Device{RackID: rack.ID, Name: "nas", Category: "server", UPosition: 1, UHeight: 1, Face: "front"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.Address, h.Tags, h.Notes, h.DeviceID, h.AllowAutoApproveCleanAUR = "localhost", "server", "in the attic", &dev.ID, true
	if _, err := e.st.UpdateManagedHost(ctx, h); err != nil {
		t.Fatal(err)
	}
	h.AllowRemoteApply = true // the address change reset it
	if h, err = e.st.UpdateManagedHost(ctx, h); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetHostAutoUpdate(ctx, h.ID, true); err != nil {
		t.Fatal(err)
	}
	jobsBefore, _ := e.st.ListFleetJobs(ctx, h.ID, 100)

	// A reinstalled machine is refused, and the home page shows it at once.
	m.reinstall()
	if out := e.post(fmt.Sprintf("/fleet/hosts/%d/check", h.ID), nil); !strings.HasPrefix(out, "ok: ") {
		t.Fatal(out)
	}
	e.settle()
	link := fmt.Sprintf(`href="/machines/%d?tab=settings"`, h.ID)
	if body := e.do(http.MethodGet, "/", nil).Body.String(); !strings.Contains(body, "Backplane can&#39;t check nas: its host key has changed") || !strings.Contains(body, link) {
		t.Error("the home page doesn't show the changed host key")
	}

	// A running job keeps it as it is. The code still works afterwards.
	code := e.code(h.ID)
	job, err := e.st.CreateFleetJob(ctx, store.FleetJob{HostID: h.ID, Kind: "status", Actor: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.StartReadJob(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/join/check", "/join"} {
		if status, answer := e.curl(path, m.form(code, "whatever")); status != http.StatusConflict || !strings.HasPrefix(answer, "Backplane is working on nas right now") {
			t.Errorf("%s while a job runs: %d %s", path, status, answer)
		}
	}
	if err := e.st.CompleteFleetJob(ctx, job.ID, store.FleetJobCompletion{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}

	status, answer := e.curl("/join", m.form(code, "whatever"))
	if status != http.StatusOK || answer != "Connected nas again. Backplane is checking it now." {
		t.Fatalf("connect again: %d %s", status, answer)
	}
	e.settle()
	got, err := e.st.GetManagedHost(ctx, h.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.HostKey != m.hostKeys()[0] || got.HostKey == h.HostKey || got.ConfigVersion <= h.ConfigVersion {
		t.Errorf("host key or version didn't change: %+v", got)
	}
	if got.Name != "nas" || got.Address != "localhost" || got.Tags != "server" || got.Notes != h.Notes || got.DeviceID == nil || *got.DeviceID != dev.ID ||
		!got.Enabled || !got.AllowRemoteApply || !got.AllowAutoApproveCleanAUR || got.AutoUpdateSince == nil {
		t.Errorf("it lost something: %+v", got)
	}
	if jobs, _ := e.st.ListFleetJobs(ctx, h.ID, 100); len(jobs) != len(jobsBefore)+3 {
		t.Errorf("history: %d jobs before, %d after", len(jobsBefore), len(jobs))
	}
	if e.audited("fleet_reconnect_host") != 1 {
		t.Error("it isn't in the audit log")
	}

	// Backplane used another login before, where its key may still work.
	got.SSHUser = "ops"
	if _, err := e.st.UpdateManagedHost(ctx, got); err != nil {
		t.Fatal(err)
	}
	if status, answer := e.curl("/join", m.form(e.code(h.ID), "nas")); status != http.StatusOK || !strings.Contains(answer, "remove that line from ~ops/.ssh/authorized_keys.") {
		t.Errorf("after another login: %d %s", status, answer)
	}
	e.settle()
	if got, err = e.st.GetManagedHost(ctx, h.ID); err != nil || got.SSHUser != m.form("", "").Get("user") {
		t.Fatalf("after another login: %+v %v", got, err)
	}

	// It moved: the old address doesn't answer with its host key, so the new one counts.
	moved := e.machine()
	moved.keys.Store(m.keys.Load())
	m.reinstall()
	form := moved.form(e.code(h.ID), "nas")
	if _, err := e.st.UpdateManagedHost(ctx, func() store.ManagedHost { got.Address = "nas.invalid"; return got }()); err != nil {
		t.Fatal(err)
	}
	if status, answer := e.curl("/join", form); status != http.StatusOK {
		t.Fatalf("after it moved: %d %s", status, answer)
	}
	e.settle()
	if got, _ = e.st.GetManagedHost(ctx, h.ID); got.Address != "127.0.0.1" || got.SSHPort != moved.port {
		t.Errorf("after it moved: %+v", got)
	}

	// Its code is worth nothing once the machine is deleted.
	code = e.code(h.ID)
	if err := e.st.DeleteManagedHost(ctx, h.ID); err != nil {
		t.Fatal(err)
	}
	if status, answer := e.curl("/join", moved.form(code, "nas")); status != http.StatusConflict || len(e.hosts()) != 0 {
		t.Errorf("after it was deleted: %d %s", status, answer)
	}
}

// With the box ticked, the machine gets its /etc/tend/reboot.toml and both switches.
func TestJoinForNights(t *testing.T) {
	ctx := t.Context()
	e := newJoinEnv(t)
	const text = "# é\nenabled = true\n\n[[busy]]\nname = \"backup\"\nrun = [\"false\"]"
	nights := func(text string) url.Values { return url.Values{"nights": {"1"}, "reboot_file": {text}} }

	m := e.machine()
	code := e.codeWith(0, nights("\r\n"+strings.ReplaceAll(text, "\n", "\r\n")+"\r\n"))
	if status, answer := e.curl("/join/check", m.form(code, "nas")); status != http.StatusOK || answer != "This machine may join.\nIt restarts at night.\n"+text {
		t.Fatalf("check: %d %q", status, answer)
	}
	status, answer := e.curl("/join", m.form(code, "nas"))
	if status != http.StatusOK || answer != "Added nas. It updates itself every night, and restarts when an update needs it. Backplane is checking it now." {
		t.Fatalf("join: %d %s", status, answer)
	}
	e.settle()
	h := e.hosts()[0]
	if h.AutoUpdateSince == nil || !h.AutoRestart || e.audited("fleet_nightly_on") != 1 || e.audited("fleet_restarts_on") != 1 {
		t.Errorf("the switches: %+v", h)
	}

	// An empty box changes no file, so the script hears that there is no text.
	if _, answer := e.curl("/join/check", m.form(e.codeWith(h.ID, nights(" ")), "nas")); answer != "This machine may join.\nIt restarts at night." {
		t.Errorf("without a text: %q", answer)
	}
	// Without the tick, the text counts for nothing and the switches stay as they are.
	code = e.codeWith(h.ID, url.Values{"reboot_file": {"no matter what"}})
	if _, answer := e.curl("/join/check", m.form(code, "nas")); answer != "This machine may join." {
		t.Errorf("without the tick: %q", answer)
	}
	if err := e.st.SetHostAutoUpdate(ctx, h.ID, false); err != nil {
		t.Fatal(err)
	}
	if status, answer := e.curl("/join", m.form(code, "nas")); status != http.StatusOK || strings.Contains(answer, "night") {
		t.Errorf("join without the tick: %d %q", status, answer)
	}
	e.settle()
	if h, _ = e.st.GetManagedHost(ctx, h.ID); h.AutoUpdateSince != nil || !h.AutoRestart {
		t.Errorf("without the tick, the switches changed: %+v", h)
	}

	for name, text := range map[string]string{
		"not switched on": "[[busy]]\nname = \"backup\"\nrun = [\"false\"]",
		"switched off":    "enabled = false",
		"a comment":       "# enabled = true",
		"control":         "enabled = true\x1b[2J",
		"not UTF-8":       "enabled = true\xff",
		"too long":        "enabled = true\n#" + strings.Repeat("x", 8<<10),
	} {
		if out := e.post("/fleet/join", nights(text)); !strings.HasPrefix(out, "err: The text for reboot.toml") {
			t.Errorf("%s: %s", name, out)
		}
	}

	// Some machines can't be looked after at night, and the page of each says why.
	refused := func(why string) {
		t.Helper()
		if out := e.post(joinPath(h.ID), nights("")); out != "err: "+why {
			t.Errorf("%s: %s", why, out)
		}
		page := html.UnescapeString(e.do(http.MethodGet, fmt.Sprintf("/machines/%d?tab=settings", h.ID), nil).Body.String())
		if !strings.Contains(page, why) || strings.Contains(page, `name="nights"`) {
			t.Errorf("the page doesn't say %q, or has the box anyway", why)
		}
		e.code(h.ID) // connecting it again works all the same
	}
	code = e.codeWith(h.ID, nights(""))
	h.Tags = "work-laptop"
	if h, err := e.st.UpdateManagedHost(ctx, h); err != nil || h.Tags == "" {
		t.Fatal(h, err)
	}
	for _, path := range []string{"/join/check", "/join"} { // with a line from before it was one
		if status, answer := e.curl(path, m.form(code, "nas")); status != http.StatusConflict || !strings.Contains(answer, "laptop") {
			t.Errorf("%s of a laptop: %d %q", path, status, answer)
		}
	}
	refused("Backplane can't look after nas at night, because it's a laptop.")
	h.Tags, h.AllowRemoteApply = "", false
	if _, err := e.st.UpdateManagedHost(ctx, h); err != nil {
		t.Fatal(err)
	}
	refused("Backplane can only look after nas at night when remote apply is allowed above.")
}

func TestJoinCodeNeedsPermission(t *testing.T) {
	e := newJoinEnv(t)
	h := e.join(e.machine(), "nas")
	paths := []string{"/fleet/join", fmt.Sprintf("/fleet/hosts/%d/join", h.ID)}

	code := e.enable2FA()
	for _, path := range paths {
		if out := e.post(path, nil); !strings.Contains(out, "Enter your 6-digit 2FA code") {
			t.Errorf("%s without a 2FA code: %s", path, out)
		}
	}
	if out := e.post(paths[0], url.Values{"totp_code": {code()}}); !strings.HasPrefix(out, "200: ") || !strings.Contains(out, "data-join-line") {
		t.Errorf("with a 2FA code: %s", out)
	}
	if rec := e.do(http.MethodPost, "/fleet/hosts/999/join", nil); rec.Code != http.StatusNotFound {
		t.Errorf("a machine that doesn't exist: %d", rec.Code)
	}

	// The address ends up in a command that runs as root.
	for _, host := range []string{"x;id", "$(id)", "a b", "-x", "[::1]:80"} {
		req := httptest.NewRequest(http.MethodPost, "/fleet/join", nil)
		req.Host = host
		req.AddCookie(e.cookie)
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), "data-join-line") {
			t.Errorf("a line for the host %q", host)
		}
	}

	e.cookie = nil
	if rec := e.do(http.MethodPost, "/fleet/join", nil); rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "data-join-line") {
		t.Errorf("without a session: %d", rec.Code)
	}

	plain := newHomeEnv(t, false, nil)
	for _, path := range []string{"/join", "/join/check"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		rec := httptest.NewRecorder()
		plain.srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s without HTTPS: %d", path, rec.Code)
		}
	}
	if rec := plain.do(http.MethodGet, "/join", nil); rec.Code != http.StatusNotFound {
		t.Errorf("the script without HTTPS: %d", rec.Code)
	}
}

// The script allows arcus where it finds it.
func TestJoinScriptFindsArcus(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	rec := newJoinEnv(t).do(http.MethodGet, "/join", nil)
	functions, _, ok := strings.Cut(rec.Body.String(), "\nmain \"$@\"")
	if !ok {
		t.Fatal("the script doesn't end with main")
	}
	const pkg, local = fleet.ArcusBinaryPackage, fleet.ArcusBinaryLocal
	for _, at := range [][]string{{pkg}, {local}, {pkg, local}, nil} {
		root := t.TempDir()
		want := ""
		for _, bin := range at {
			if err := errors.Join(os.MkdirAll(filepath.Join(root, filepath.Dir(bin)), 0o755), os.WriteFile(filepath.Join(root, bin), nil, 0o755)); err != nil {
				t.Fatal(err)
			}
			want += "ops ALL=(root) NOPASSWD: " + bin + " exec-system --proto 1 --op stage -- *\n"
		}
		script := strings.Replace(functions, "for bin in "+pkg+" "+local+";", "for bin in "+root+pkg+" "+root+local+";", 1)
		cmd := exec.Command(sh, "-s")
		cmd.Stdin = strings.NewReader(script + "\nuser=ops tend=/usr/bin/tend system='arch with arcus'\nfind_arcus\nrules | grep arcus || true\n")
		out, err := cmd.CombinedOutput()
		if got := strings.ReplaceAll(string(out), root, ""); err != nil || got != want {
			t.Errorf("arcus in %v: %v, rules\n%swant\n%s", at, err, got, want)
		}
	}
}

// Whatever stops the script before Backplane has saved the machine, reboot.toml is as it was.
func TestJoinScriptPutsRebootFileBack(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	e := newJoinEnv(t)
	functions, _, ok := strings.Cut(e.do(http.MethodGet, "/join", nil).Body.String(), "\nmain \"$@\"")
	if !ok {
		t.Fatal("the script doesn't end with main")
	}
	trap := regexp.MustCompile(`(?m)^\ttrap '(restore_nights .*)' EXIT$`).FindStringSubmatch(functions)
	if trap == nil {
		t.Fatal("main sets no trap that puts the file back")
	}
	for name, before := range map[string]string{"a file": "enabled = false\n", "a link": "link", "no file": ""} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "reboot.toml")
			switch before {
			case "":
			case "link":
				before = "enabled = false # elsewhere\n"
				err = errors.Join(os.WriteFile(filepath.Join(dir, "elsewhere"), []byte(before), 0o644), os.Symlink("elsewhere", file))
			default:
				err = os.WriteFile(file, []byte(before), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			// It's stopped while tend tries the checks in the new file.
			cmd := exec.Command(sh, "-s", dir)
			cmd.Stdin = strings.NewReader(functions + `
install() { shift 6; cp "$1" "$2"; }
undo() { :; }
as_login() { cat "$reboot_file"; kill -TERM $$; }
reboot_file=$1/reboot.toml tend=tend user=ops nights=yes aside= changed= tmp=$1/tmp
mkdir "$tmp"
echo 'enabled = true' >"$tmp/reboot.toml"
trap 'exit 130' HUP INT TERM
trap '` + trap[1] + `' EXIT
set_nights
echo done
`)
			out, err := cmd.CombinedOutput()
			if err == nil || strings.Contains(string(out), "done") {
				t.Fatalf("it wasn't stopped: %v\n%s", err, out)
			}
			got, err := os.ReadFile(file)
			if before == "" && !errors.Is(err, os.ErrNotExist) || before != "" && (err != nil || string(got) != before) {
				t.Errorf("reboot.toml is %q, %v, and was %q\n%s", got, err, before, out)
			}
			if to, _ := os.Readlink(file); name == "a link" && to != "elsewhere" {
				t.Error("the link is gone")
			}
			if left, _ := filepath.Glob(file + ".*"); len(left) != 0 {
				t.Errorf("it leaves %q", left)
			}
		})
	}
}

// The script replaces every line with Backplane's key, and never gives a limited key more than it had.
func TestJoinScriptLimitsKey(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	e := newJoinEnv(t)
	functions, _, ok := strings.Cut(e.do(http.MethodGet, "/join", nil).Body.String(), "\nmain \"$@\"")
	if !ok {
		t.Fatal("the script doesn't end with main")
	}
	key := strings.TrimSpace(string(xssh.MarshalAuthorizedKey(e.client)))
	const own, other = "ssh-ed25519 AAAAown me", "restrict ssh-ed25519 AAAAother backup"
	for _, tc := range []struct {
		name, before string
		noGate       bool
		options      string // of the new line, or empty when the script stops
		gone         string // the options that get lost
	}{
		{"new", "", false, `restrict,command="TEND gate"`, ""},
		{"from before the gate", "restrict " + key + " backplane-join", false, `restrict,command="TEND gate"`, ""},
		{"added by hand", key, false, `restrict,command="TEND gate"`, ""},
		{"added by hand, with CRLF", key + "\r", false, `restrict,command="TEND gate"`, ""},
		{"read-only", `restrict,command="TEND gate --read-only" ` + key + " backplane-join", false, `restrict,command="TEND gate --read-only"`, ""},
		{"read-only, and Backplane has a new key", `restrict,command="TEND gate --read-only" ssh-ed25519 AAAAold backplane-join`, false, `restrict,command="TEND gate --read-only"`, ""},
		{"read-only, written by hand with other spaces and CRLF", "command=\"TEND  gate   --read-only\",restrict ssh-ed25519 AAAAold\tbackplane-join\r", false, `restrict,command="TEND gate --read-only"`, ""},
		{"no gate", "restrict " + key + " backplane-join", true, "restrict", ""},
		{"no gate any more", `restrict,command="TEND gate" ` + key + " backplane-join", true, "", ""},
		{"no gate any more, written by hand with other spaces", "command=\"TEND  gate\",restrict\t" + key, true, "", ""},
		{"limits by hand", `restrict,from="192.0.2.10",command="TEND gate" ` + key + " backplane-join", false, `restrict,from="192.0.2.10",command="TEND gate"`, ""},
		{"limits in front, other options after them", `From="192.0.2.0/24,!192.0.2.9",no-pty,expiry-time="20990101",pty,command="TEND gate --read-only" ` + key, false, `restrict,From="192.0.2.0/24,!192.0.2.9",expiry-time="20990101",command="TEND gate --read-only"`, "pty"},
		{"commas, spaces and quotes in values", `environment="A=\"x, from=\\\"y\" z",from="host a,\"b\"",command="TEND gate" ` + key, false, `restrict,from="host a,\"b\"",command="TEND gate"`, "environment"},
		{"limits, and Backplane has a new key", `from="192.0.2.10" ssh-ed25519 AAAAold backplane-join`, false, `restrict,from="192.0.2.10",command="TEND gate"`, ""},
		{"limits without a gate", "\t from=\"192.0.2.10\",restrict\t" + key + "\r", true, `restrict,from="192.0.2.10"`, ""},
		{"limits in a comment", `# from="192.0.2.10" ` + key, false, `restrict,command="TEND gate"`, ""},
		{"no options, but words like them", key + ` from="192.0.2.10" backplane-join`, false, `restrict,command="TEND gate"`, ""},
		{"the same limits on every line", `from="192.0.2.10",pty ` + key + "\n" + `restrict,from="192.0.2.10" ssh-rsa AAAAold backplane-join`, false, `restrict,from="192.0.2.10",command="TEND gate"`, "pty"},
		{"two lines without limits", "restrict " + key + "\n" + key, false, `restrict,command="TEND gate"`, ""},
		{"different limits", `from="192.0.2.10" ` + key + "\n" + `from="192.0.2.11" ssh-rsa AAAAold backplane-join`, false, "", ""},
		{"limits on the first line of two", `from="192.0.2.10" ` + key + "\n" + key, false, "", ""},
		{"limits on the last line of two", key + "\n" + `from="192.0.2.10" ` + key, false, "", ""},
		{"a quote that isn't closed", `restrict,from="192.0.2.10 ` + key + " backplane-join", false, "", ""},
		{"a quote that isn't opened", `restrict,from=192.0.2.10" ` + key + " backplane-join", false, "", ""},
		{"a quote that a comment closes", `from="192.0.2.10 ` + key + ` "backplane`, false, "", ""},
		{"a limit without quotes", `from=192.0.2.10 ` + key, false, "", ""},
		{"a limit twice", `from="192.0.2.10",From="192.0.2.11" ` + key, false, "", ""},
		{"more after the end of a limit", `from="192.0.2.10"x ` + key, false, "", ""},
		{"a name that is mistyped", `restrict,form="192.0.2.10" ` + key, false, "", ""},
		{"a line that is disabled", "disabled " + key, false, "", ""},
		{"commas too many", `,restrict,,from="192.0.2.10", ` + key, false, `restrict,from="192.0.2.10",command="TEND gate"`, ""},
		{"every other option", `NO-touch-required,verify-required,no-pty,permitopen="a:1",permitlisten="1",tunnel="0",x11-forwarding,agent-forwarding,port-forwarding,user-rc, ` + key, false, `restrict,command="TEND gate"`, "agent-forwarding no-touch-required permitlisten permitopen port-forwarding tunnel user-rc verify-required x11-forwarding"},
		{"a limit after the type of the key", strings.Replace(key, " ", ` from="192.0.2.10" `, 1), false, "", ""},
		{"a limit at the type of the key", strings.Replace(key, " ", `,from="192.0.2.10" `, 1), false, "", ""},
		{"a limit between type and key", "restrict " + strings.Replace(key, " ", ` from="192.0.2.10" `, 1), false, "", ""},
		{"a limit at the end of the key", strings.TrimSpace(key) + `,from="192.0.2.10" backplane-join`, false, "", ""},
		{"no comma in front of a limit", `restrict,command="TEND gate"from="192.0.2.10" ` + key, false, "", ""},
		{"no comma after environment", `environment="A=b"from="192.0.2.10" ` + key, false, "", ""},
		{"another character instead of the comma", `restrict;from="192.0.2.10" ` + key, false, "", ""},
		{"a quote missing in the command", `command="TEND gate,from="192.0.2.10"" ` + key, false, "", ""},
		{"a flag with a value", `restrict=from="192.0.2.10" ` + key, false, "", ""},
		{"only for certificates", `cert-authority,principals="p" ` + key, false, "", ""},
		{"a command twice", `command="TEND gate",command="TEND gate" ` + key, false, "", ""},
		{"options that may be there twice", `permitopen="a:1",permitopen="b:1",environment="A=\"b\"",environment="C==",from="192.0.2.10" ` + key, false, `restrict,from="192.0.2.10",command="TEND gate"`, "environment permitopen"},
		{"an escaped quote outside of quotes", `environment=\""A=b,from=192.0.2.10" ` + key, false, "", ""},
		{"an escaped quote after a flag", `restrict\" ` + key, false, "", ""},
		{"disabled at the type of the key", strings.Replace(key, " ", "-disabled ", 1), false, "", ""},
		{"another type than the key has", "restrict " + strings.Replace(key, "ssh-ed25519", "ssh-rsa", 1), false, "", ""},
		{"an end that is there twice", `expiry-time="20990101",expiry-time="20980101" ` + key, false, `restrict,expiry-time="20990101",expiry-time="20980101",command="TEND gate"`, ""},
		{"another command", `command="/opt/wrapper" ` + key, false, "", ""},
		{"another command, and no gate", `command="/opt/wrapper" ` + key, true, "", ""},
		{"read-only that is mistyped", `restrict,command="TEND gate --raed-only" ` + key, false, "", ""},
		{"a space after a comma", `restrict, from="192.0.2.10" ` + key + " backplane-join", false, "", ""},
		{"read-only in other letters", `restrict,Command="TEND gate --read-only" ` + key + " backplane-join", false, `restrict,command="TEND gate --read-only"`, ""},
		{"no gate any more, in other letters", `COMMAND="TEND gate" ` + key, true, "", ""},
		{"words like the gate's in another option", `environment="command=gate --read-only" ` + key, false, `restrict,command="TEND gate"`, "environment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			tend, file := filepath.Join(home, "tend"), filepath.Join(home, ".ssh", "authorized_keys")
			fill := strings.NewReplacer("TEND", tend).Replace
			before := own + "\n" + fill(tc.before) + "\n" + other + "\n"
			answer := "exit 0"
			if tc.noGate {
				answer = "exit 1"
			}
			if err := errors.Join(
				os.WriteFile(tend, []byte("#!/bin/sh\n"+answer+"\n"), 0o755),
				os.Mkdir(filepath.Dir(file), 0o700),
				os.WriteFile(file, []byte(before), 0o600),
			); err != nil {
				t.Fatal(err)
			}
			run := func(steps string) (string, error) {
				cmd := exec.Command(sh, "-s", home, tend)
				cmd.Stdin = strings.NewReader(functions + "\nrunuser() { shift 3; \"$@\"; }\nuser=ops home=$1 tend=$2 tmp=$1\n" + steps)
				out, err := cmd.CombinedOutput()
				t.Logf("%s", out)
				return string(out), err
			}
			out, err := run("read_old_key\nfind_gate\nadd_key\necho \"gone:$lost\"\n")
			if (err != nil) != (tc.options == "") {
				t.Fatalf("exit: %v", err)
			}
			_, gone, _ := strings.Cut(out, "gone:")
			names := strings.Fields(gone)
			slices.Sort(names)
			if got := strings.Join(names, " "); got != tc.gone {
				t.Errorf("gone: %q, want %q", got, tc.gone)
			}
			want := before
			if tc.options != "" {
				want = own + "\n" + other + "\n" + fill(tc.options) + " " + key + " backplane-join\n"
				if tc.before == "" {
					want = own + "\n\n" + strings.TrimPrefix(want, own+"\n")
				}
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != want {
				t.Errorf("%v, got\n%swant\n%s", err, got, want)
			}
			if tc.options == "" {
				return
			}
			if _, err := run("restore_key\nforget_old_key\n"); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != before {
				t.Errorf("restored: %v, got\n%swant\n%s", err, got, before)
			}
			if left, err := filepath.Glob(file + ".*"); err != nil || len(left) > 0 {
				t.Errorf("left behind: %v %v", left, err)
			}
		})
	}
}

func TestJoinScript(t *testing.T) {
	e := newJoinEnv(t)
	e.cookie = nil // anyone may read it
	rec := e.do(http.MethodGet, "/join", nil)
	script := rec.Body.String()
	key := strings.TrimSpace(string(xssh.MarshalAuthorizedKey(e.client)))
	if rec.Code != http.StatusOK || !strings.HasPrefix(script, "#!/bin/sh\n") || !strings.Contains(script, "\nkey='"+key+"'\n") || strings.Contains(script, "@PUBLIC_KEY@") {
		t.Fatalf("script: %d %.300s", rec.Code, script)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("headers: %v", rec.Header())
	}

	// Cut off anywhere before its last line, it does nothing. Without arguments, the whole script
	// stops at its first check.
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	run := func(script string) string {
		cmd := exec.Command(sh, "-s")
		cmd.Stdin = strings.NewReader(script)
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	const started = "backplane: copy the whole line from Backplane"
	if out := run(script); !strings.Contains(out, started) {
		t.Fatalf("the whole script: %s", out)
	}
	lines := strings.SplitAfter(strings.TrimSuffix(script, "\n"), "\n")
	for n := range len(lines) - 1 {
		if out := run(strings.Join(lines[:n+1], "")); strings.Contains(out, "backplane: ") {
			t.Errorf("cut off after line %d: %s", n+1, out)
		}
	}
}
