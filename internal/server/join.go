package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/grunclepug/backplane/internal/fleet"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
	"github.com/grunclepug/backplane/internal/views"
)

// joinScript prepares a machine and then introduces it to POST /join.
//
//go:embed join.sh
var joinScript string

const joinCodeTTL = 15 * time.Minute

var (
	webHostRe  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	joinNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,59}$`)
	rebootOnRe = regexp.MustCompile(`(?m)^[ \t]*enabled[ \t]*=[ \t]*true\b`)
	joinUserRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)
)

// joinCode is what a code from "Add a machine" or "Connect again" is good for.
type joinCode struct {
	hostID  int64  // the machine to connect again, or 0 for a new one
	actor   string // who asked for the code
	expires time.Time
	nights  bool   // the machine updates and restarts itself at night from then on
	reboot  string // the text for its /etc/tend/reboot.toml, or empty to leave that to the script
}

// joinCodes holds the open codes by their hash. Only the browser ever gets the code itself.
type joinCodes struct {
	mu   sync.Mutex
	open map[[sha256.Size]byte]joinCode
}

func (c *joinCodes) put(code string, jc joinCode) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil {
		c.open = map[[sha256.Size]byte]joinCode{}
	}
	for k, old := range c.open {
		if time.Now().After(old.expires) {
			delete(c.open, k)
		}
	}
	c.open[sha256.Sum256([]byte(code))] = jc
}

// take hands a code to one request, which puts it back if it didn't use it.
func (c *joinCodes) take(code string) (joinCode, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := sha256.Sum256([]byte(code))
	jc, ok := c.open[k]
	delete(c.open, k)
	return jc, ok && time.Now().Before(jc.expires)
}

func (s *Server) canJoin() bool {
	return s.fleet.Configured() && s.cfg.FleetMutationTransportAllowed()
}

func (s *Server) handleJoinScript(w http.ResponseWriter, r *http.Request) {
	if !s.canJoin() {
		http.NotFound(w, r)
		return
	}
	key, err := bpssh.PublicKey(s.cfg.SSHKeyPath)
	if err != nil {
		s.logger.Error("join script", "err", err)
		http.Error(w, "Backplane can't read its SSH key.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(strings.Replace(joinScript, "@PUBLIC_KEY@", key, 1)))
}

// handleJoinCode replies with the line that adds a machine, or that connects the one in the path again.
func (s *Server) handleJoinCode(w http.ResponseWriter, r *http.Request) {
	sess := currentSession(r)
	dest, target := "/", "new machine"
	jc := joinCode{actor: sess.Username, expires: time.Now().Add(joinCodeTTL)}
	var host store.ManagedHost // stays empty for a new one
	if raw := r.PathValue("id"); raw != "" {
		id, err := parseID(raw)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		host, err = s.store.GetManagedHost(r.Context(), id)
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		dest, target, jc.hostID = machineURL(id)+"?tab=settings", host.Name, id
	}
	if jc.nights = r.FormValue("nights") != ""; jc.nights {
		// Browsers send line ends the way Windows writes them.
		jc.reboot = strings.TrimSpace(strings.ReplaceAll(r.FormValue("reboot_file"), "\r\n", "\n"))
		if len(jc.reboot) > views.MaxRebootFile || strings.ContainsFunc(jc.reboot, func(r rune) bool {
			return r == utf8.RuneError || unicode.IsControl(r) && r != '\n' && r != '\t'
		}) {
			fleetActionReply(w, r, dest, "err", "The text for reboot.toml is too long or isn't plain text")
			return
		}
		if jc.reboot != "" && !rebootOnRe.MatchString(jc.reboot) {
			fleetActionReply(w, r, dest, "err", "The text for reboot.toml needs the line enabled = true, or the machine never restarts")
			return
		}
		if why := s.noNights(r.Context(), host); why != "" {
			fleetActionReply(w, r, dest, "err", why)
			return
		}
	}
	if !s.fleet.Configured() {
		fleetActionReply(w, r, dest, "err", fleet.ErrFleetNotConfigured.Error())
		return
	}
	if !s.cfg.FleetMutationTransportAllowed() {
		http.Error(w, fleet.ErrInsecureTransport.Error(), http.StatusForbidden)
		return
	}
	// This address ends up in a command that runs as root.
	base := s.homeURL(r)
	if base == "" {
		fleetActionReply(w, r, dest, "err", "Open Backplane under its usual address first")
		return
	}
	if !s.verifyOptionalFleet2FA(w, r, sess, dest) {
		return
	}
	code := rand.Text()
	s.joinCodes.put(code, jc)
	s.recordAuditBestEffort(r.Context(), sess.Username, "fleet_join_code", "managed_host", target, "code for one machine", "ok")
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, r, http.StatusOK, views.JoinLine(fmt.Sprintf("curl -fsS %s/join | sudo sh -s -- %s %s", base, base, code), jc.nights))
}

// noNights says why Backplane can't look after this machine at night. About a new one, it can't know.
func (s *Server) noNights(ctx context.Context, host store.ManagedHost) string {
	if host.ID == 0 {
		return ""
	}
	h := store.ManagedHostWithStatus{Host: host}
	if snap, err := s.store.GetManagedHostSnapshot(ctx, host.ID); err == nil {
		h.Snapshot = &snap
	}
	return views.NoNights(host, fleet.EvaluateHost(h, nil, nil))
}

// handleJoin takes what the script says about its machine. The script asks /join/check before it
// changes anything, and /join when everything is ready.
func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	if !s.canJoin() {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Backplane can't read this request.", http.StatusBadRequest)
		return
	}
	code := r.PostForm.Get("code")
	jc, ok := s.joinCodes.take(code)
	if !ok {
		s.logger.Debug("join refused", "reason", "unknown code")
		http.Error(w, "This code is wrong, used or expired, so Backplane changed nothing. Get a new line from it.", http.StatusForbidden)
		return
	}
	save := r.URL.Path == "/join"
	status, answer := s.join(r.Context(), jc, r.PostForm, save)
	if !save || status != http.StatusOK {
		s.joinCodes.put(code, jc)
	}
	if status != http.StatusOK {
		s.logger.Debug("join refused", "reason", answer)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintln(w, answer)
}

// join adds the machine that sent this form, or connects a known one again. Without save, it only
// looks whether that is allowed. The script shows the answer.
func (s *Server) join(ctx context.Context, jc joinCode, form url.Values, save bool) (status int, answer string) {
	refuse := func(format string, args ...any) (int, string) {
		return http.StatusConflict, fmt.Sprintf(format, args...)
	}
	failed := func(err error) (int, string) {
		return http.StatusInternalServerError, "Something went wrong in Backplane: " + err.Error()
	}
	m, keys, problem := joiningMachine(form)
	if problem != "" {
		return refuse("%s", problem)
	}
	hosts, err := s.store.ListManagedHosts(ctx)
	if err != nil {
		return failed(err)
	}
	var old store.ManagedHost
	names := map[string]bool{}
	for _, h := range hosts {
		names[strings.ToLower(h.Name)] = true
		if h.ID == jc.hostID {
			old = h
			continue
		}
		known, err := bpssh.Knows(bpssh.Target{Address: h.Address, Port: h.SSHPort, HostKey: h.HostKey}, s.cfg.SSHKnownHosts, keys)
		if err != nil {
			return failed(err)
		}
		if known {
			return refuse("Backplane already knows this machine as %s, so nothing was changed. To connect it again, get the line from the settings of %s.", h.Name, h.Name)
		}
		if h.SSHPort == m.SSHPort && leadsTo(ctx, h.Address, m.Address) {
			return refuse("Backplane knows %s at this address, so nothing was changed. If this is %s, reinstalled, get the line from its settings. If not, correct the address of %s first.", h.Name, h.Name, h.Name)
		}
	}
	if jc.hostID != 0 && old.ID == 0 {
		return refuse("This machine was deleted in Backplane. Add it as a new one.")
	}
	if old.ID != 0 {
		// The store looks again when it saves, but by then the machine has changed.
		jobs, err := s.store.ListActiveFleetJobs(ctx)
		if err != nil {
			return failed(err)
		}
		if slices.ContainsFunc(jobs, func(j store.FleetJob) bool { return j.HostID == old.ID && j.Status == "running" }) {
			return refuse("Backplane is working on %s right now, so it changed nothing. Run the same line again when it's done.", old.Name)
		}
	}
	if jc.nights { // it may have become a laptop since the code was made
		if why := s.noNights(ctx, old); why != "" {
			return refuse("%s", why)
		}
	}
	if !save {
		answer = "This machine may join."
		if jc.nights { // the script looks for exactly this line and saves what follows
			answer += "\nIt restarts at night.\n" + jc.reboot
		}
		return http.StatusOK, answer
	}

	m.Tags = old.Tags
	if isOwnBoot(form.Get("boot_id")) {
		m.Tags += ",controller"
	}
	action, verb := "fleet_create_host", "Added %s."
	if old.ID == 0 {
		m.Enabled, m.AllowRemoteApply = true, true
		for base, n := m.Name, 2; names[strings.ToLower(m.Name)]; n++ {
			m.Name = fmt.Sprintf("%s-%d", base, n)
		}
		err = s.fleet.SignIn(ctx, m)
	} else {
		action, verb = "fleet_reconnect_host", "Connected %s again."
		// The address on record stays if it works, because it may be a name.
		reported := m.Address
		m.ID, m.Name, m.Address, m.ConfigVersion = old.ID, old.Name, old.Address, old.ConfigVersion
		if err = s.fleet.SignIn(ctx, m); err != nil && m.Address != reported {
			m.Address = reported
			err = s.fleet.SignIn(ctx, m)
		}
	}
	if err != nil {
		return refuse("Backplane can't sign in as %s at %s, port %d: %v. Nothing was saved. You can run the same line again.", m.SSHUser, m.Address, m.SSHPort, err)
	}
	ctx = context.WithoutCancel(ctx) // the code is used up now, even if the script has gone away
	if old.ID == 0 {
		m, err = s.store.CreateManagedHost(ctx, m)
	} else {
		m, err = s.store.ReconnectManagedHost(ctx, m)
	}
	if errors.Is(err, store.ErrConflict) {
		return refuse("Backplane couldn't save this machine: %v. You can run the same line again.", err)
	}
	if err != nil {
		return failed(err)
	}
	s.recordAuditBestEffort(ctx, jc.actor, action, "managed_host", m.Name,
		fmt.Sprintf("%s@%s:%d %s", m.SSHUser, m.Address, m.SSHPort, bpssh.Fingerprint(m.HostKey)), "ok")
	s.broker.Publish("fleet", fmt.Sprintf("host:%d:joined", m.ID))
	answer = fmt.Sprintf(verb, m.Name)
	if old.ID != 0 && old.SSHUser != m.SSHUser {
		answer += fmt.Sprintf(" Its key was in the login %s before and may still work there: remove that line from ~%[1]s/.ssh/authorized_keys.", old.SSHUser)
	}
	if jc.nights {
		if err := errors.Join(s.store.SetHostAutoUpdate(ctx, m.ID, true), s.store.SetHostAutoRestart(ctx, m.ID, true)); err != nil {
			answer += fmt.Sprintf(" But it isn't looked after at night: %v.", err)
		} else {
			s.recordAuditBestEffort(ctx, jc.actor, "fleet_nightly_on", "managed_host", m.Name, "", "ok")
			s.recordAuditBestEffort(ctx, jc.actor, "fleet_restarts_on", "managed_host", m.Name, "", "ok")
			answer += " It updates itself every night, and restarts when an update needs it."
		}
	}
	if _, err := s.fleet.EnqueueRefresh(ctx, m.ID, jc.actor, true); err != nil {
		s.logger.Warn("check machine after it joined", "host", m.Name, "err", err)
		return http.StatusOK, answer
	}
	return http.StatusOK, answer + " Backplane is checking it now."
}

// leadsTo reports whether an address on record, which may be a name, is this IP address.
func leadsTo(ctx context.Context, address, ip string) bool {
	if address == ip {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupHost(ctx, address)
	return err == nil && slices.Contains(ips, ip)
}

// joiningMachine reads what the script says about its machine, with all of its host keys, or says
// what is wrong with it.
func joiningMachine(form url.Values) (m store.ManagedHost, keys []string, problem string) {
	name, _, _ := strings.Cut(form.Get("name"), ".")
	port, _ := strconv.Atoi(form.Get("port"))
	m = store.ManagedHost{Name: name, Address: form.Get("address"), SSHPort: port, SSHUser: form.Get("user")}
	ip, err := netip.ParseAddr(m.Address)
	switch {
	case !joinNameRe.MatchString(m.Name):
		return m, nil, fmt.Sprintf("Backplane can't use %q as the name of a machine.", m.Name)
	case !joinUserRe.MatchString(m.SSHUser):
		return m, nil, fmt.Sprintf("Backplane can't use the login %q.", m.SSHUser)
	case err != nil || ip.Zone() != "":
		return m, nil, fmt.Sprintf("Backplane can't use the address %q.", m.Address)
	case port < 1 || port > 65535:
		return m, nil, fmt.Sprintf("Backplane can't use the SSH port %q.", form.Get("port"))
	}
	for _, raw := range form["host_key"] {
		key, err := bpssh.NormalizeHostKey(raw)
		if err != nil {
			continue // of a type Backplane can't use, so none is on record either
		}
		keys = append(keys, key)
		if strings.HasPrefix(key, "ssh-ed25519 ") {
			m.HostKey = key
		}
	}
	if m.HostKey == "" {
		return m, nil, "This machine sent no ed25519 host key."
	}
	return m, keys, ""
}

// isOwnBoot reports whether a boot ID is that of the machine Backplane runs on. A container sees
// the one of its host.
func isOwnBoot(id string) bool {
	own, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return err == nil && id != "" && strings.TrimSpace(id) == strings.TrimSpace(string(own))
}
