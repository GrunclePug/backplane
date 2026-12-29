package integrations

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/backplane/internal/store"
)

const (
	updatesEvery  = 30 * time.Minute
	updatesLimit  = 20 * time.Second // for one question to an integration
	updatesMaxAge = time.Hour
	rebootDue     = 30 * 24 * time.Hour // how long a node may run while a newer kernel is on offer
)

const (
	ProductTrueNAS = "TrueNAS"
	ProductProxmox = "Proxmox"
)

// System is a TrueNAS or a Proxmox VE node, with its last answer to whether an update is out.
type System struct {
	IntegrationID int64
	Product       string
	Name          string // of the integration until the system has told its own
	Page          string // where its updates are installed, empty if the address has no host

	Installed string // version
	Version   string // newer version on offer
	Packages  bool   // routine updates are waiting
	Due       bool   // a newer kernel is on offer, and the node has been up for long
	Restart   bool   // an update is installed and finishes with a restart

	Answered time.Time // when it gave this answer, zero if it never did
	Asked    time.Time // when the last question ended, zero before the first
	Problem  string    // why the last question failed
	Unknown  string    // why nobody can tell if an update is out, empty while the answer counts
}

// UpdateReporter is an optional interface for providers of systems that Backplane doesn't update
// itself. Updates opens a connection of its own. A system that couldn't be asked has a Problem.
type UpdateReporter interface {
	Updates(ctx context.Context, cfg store.Integration) ([]System, error)
}

// updateWatch holds the answers of one integration. It belongs to a worker, so new settings start
// with an empty one, and an answer to a question asked with the old settings goes nowhere.
type updateWatch struct {
	reporter UpdateReporter
	ctx      context.Context // ends with the worker
	asking   chan struct{}   // holds one entry while a question is on its way

	systems []System // guarded by Manager.mu, like shown
	shown   []System // as last announced
}

func newUpdateWatch(ctx context.Context, p Provider, cfg store.Integration) *updateWatch {
	r, ok := p.(UpdateReporter)
	if !ok {
		return nil
	}
	product := ProductTrueNAS
	if cfg.Kind == "proxmox" {
		product = ProductProxmox
	}
	return &updateWatch{reporter: r, ctx: ctx, asking: make(chan struct{}, 1), systems: []System{{Product: product, Name: cfg.Name, Page: updatePage(product, cfg.BaseURL, "")}}}
}

// watchUpdates asks for updates at once and then on its own schedule, apart from the poll.
func (m *Manager) watchUpdates(w *integrationWorker) {
	m.announceUpdates(w)
	ticker := time.NewTicker(updatesEvery)
	defer ticker.Stop()
	for {
		m.askUpdates(w)
		select {
		case <-w.updates.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *Manager) askUpdates(w *integrationWorker) {
	select {
	case w.updates.asking <- struct{}{}:
		defer func() { <-w.updates.asking }()
	case <-w.updates.ctx.Done():
		return
	}
	ctx, cancel := context.WithTimeout(w.updates.ctx, updatesLimit)
	defer cancel()
	answers, err := w.updates.reporter.Updates(ctx, w.cfg)
	err = safeReason(w.cfg, err)

	m.mu.Lock()
	w.updates.systems = mergeAnswers(w.updates.systems, answers, err, time.Now())
	m.mu.Unlock()
	m.announceUpdates(w)
}

// mergeAnswers keeps the last answer of a system that couldn't be asked, unless it has said that
// it runs another version by now. A node that left its cluster has no page of its own any more.
func mergeAnswers(old, answers []System, err error, now time.Time) []System {
	if err != nil {
		answers = slices.Clone(old)
		for i := range answers {
			answers[i].Problem, answers[i].Asked = problemText(err), now
		}
		return answers
	}
	for i := range answers {
		a := &answers[i]
		if a.Problem == "" {
			a.Answered = now
		} else if j := slices.IndexFunc(old, func(o System) bool { return o.Name == a.Name && o.Page == a.Page && !o.Answered.IsZero() }); j >= 0 && (a.Installed == "" || a.Installed == old[j].Installed) {
			problem := a.Problem
			*a = old[j]
			a.Problem = problem
		}
		a.Asked = now
	}
	return answers
}

// CheckUpdates asks an integration for updates and returns its systems after the answer, or none if
// it can't be asked. Someone who leaves the page doesn't end the question, but new settings and a
// shutdown do.
func (m *Manager) CheckUpdates(id int64) []System {
	m.mu.Lock()
	w := m.workers[id]
	m.mu.Unlock()
	if w == nil || w.updates == nil {
		return nil
	}
	m.askUpdates(w)
	if w.updates.ctx.Err() != nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.systemsOf(w)
}

// Systems lists every TrueNAS and Proxmox VE node with what is known about its updates.
func (m *Manager) Systems() []System {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []System
	for _, w := range m.workers {
		out = append(out, m.systemsOf(w)...)
	}
	slices.SortFunc(out, func(a, b System) int {
		return cmp.Or(naturalCompare(a.Name, b.Name), cmp.Compare(a.IntegrationID, b.IntegrationID))
	})
	return out
}

// systemsOf judges which answers still count. The caller holds m.mu.
func (m *Manager) systemsOf(w *integrationWorker) []System {
	if w.updates == nil {
		return nil
	}
	out := slices.Clone(w.updates.systems)
	for i := range out {
		s := &out[i]
		s.IntegrationID = w.id
		polled, _ := m.live.GetLiveDevice(w.id, s.Name)
		switch {
		case s.Answered.IsZero():
			s.Unknown = s.Problem
		case polled.Firmware != "" && polled.UpdatedAt.After(s.Answered) && truenasVersion(polled.Firmware) != s.Installed:
			s.Unknown = "it runs another version than at the last check"
		case time.Since(s.Answered) > updatesMaxAge:
			s.Unknown = cmp.Or(s.Problem, "the last answer is over an hour old")
		}
	}
	return out
}

// announceUpdates sends the fleet signal if the home page would show something else than before.
func (m *Manager) announceUpdates(w *integrationWorker) {
	if w.updates == nil || m.broker == nil {
		return
	}
	m.mu.Lock()
	now := m.systemsOf(w)
	for i := range now {
		now[i].Answered, now[i].Asked = time.Time{}, time.Time{}
	}
	changed := m.workers[w.id] == w && !slices.Equal(now, w.updates.shown)
	if changed {
		w.updates.shown = now
	}
	m.mu.Unlock()
	if changed {
		m.broker.Publish("fleet", fmt.Sprintf("integration:%d:updates", w.id))
	}
}

// updatePage links to the page of a system that installs its updates. Only the host comes from the
// integration's address, and nothing but the escaped node name from the system itself.
func updatePage(product, address, node string) string {
	u, err := url.Parse(store.HostURL(strings.TrimSpace(address)))
	if err != nil || u.Host == "" {
		return ""
	}
	page := "https://" + u.Host
	if strings.EqualFold(u.Scheme, "http") {
		page = "http://" + u.Host
	}
	switch {
	case product == ProductTrueNAS:
		return page + "/ui/system/update"
	case node != "":
		// Proxmox keeps its view in the fragment: server view, the node, the task log, its Updates tab.
		return page + "/#v1:0:=" + url.QueryEscape("node/"+node) + ":4:31"
	}
	return page + "/"
}

// problemText names a failure in the middle of a sentence.
func problemText(err error) string {
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return "it didn't answer in time"
	}
	return shorten(err.Error())
}

// shorten keeps a reason that a system gave to a length that fits on the page.
func shorten(s string) string {
	if r := []rune(s); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}

// truenasVersion drops the product from versions such as "TrueNAS-25.10.7".
func truenasVersion(s string) string {
	return strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "TrueNAS-"), "SCALE-")
}

// Updates asks a TrueNAS whether its update profile offers a newer version. TrueNAS goes online
// for the answer, so it takes a moment.
func (t *TrueNASProvider) Updates(ctx context.Context, cfg store.Integration) ([]System, error) {
	wsURL, err := truenasWSURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	ws, err := dialWS(ctx, wsURL, cfg.InsecureTLS, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ws.Close() }()
	defer closeOnCancel(ctx, ws.conn)()

	id := 1
	if err := authenticateTrueNAS(ctx, ws, &id, strings.TrimSpace(cfg.Username), strings.TrimSpace(cfg.APIKey)); err != nil {
		return nil, truenasProblem(err)
	}
	var info tnSystemInfo
	if err := truenasRPCCall(ctx, ws, id+1, "system.info", nil, &info); err != nil {
		return nil, truenasProblem(err)
	}
	s := System{
		Product: ProductTrueNAS, Name: cmp.Or(strings.TrimSpace(info.Hostname), "truenas"),
		Page: updatePage(ProductTrueNAS, cfg.BaseURL, ""), Installed: truenasVersion(info.Version),
	}
	var res struct {
		Code   string `json:"code"`
		Status struct {
			NewVersion struct {
				Version string `json:"version"`
			} `json:"new_version"`
		} `json:"status"`
		Error struct {
			Name   string `json:"errname"`
			Reason string `json:"reason"`
		} `json:"error"`
	}
	err = truenasRPCCall(ctx, ws, id+2, "update.status", nil, &res)
	switch {
	case err != nil:
		s.Problem = problemText(truenasProblem(err))
	case res.Code == "NORMAL":
		s.Version = truenasVersion(res.Status.NewVersion.Version)
	case res.Error.Name == "EREBOOTREQUIRED":
		s.Restart = true
	case res.Error.Name != "ENOPKG": // which says that the update profile offers nothing newer
		s.Problem = cmp.Or(shorten(strings.TrimRight(res.Error.Reason, ". ")), "TrueNAS gave no reason")
	}
	return []System{s}, nil
}

// truenasProblem says what to do about the errors that have a remedy.
func truenasProblem(err error) error {
	var rpc *jsonRPCError
	if !errors.As(err, &rpc) {
		return err
	}
	var data struct {
		Name   string `json:"errname"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(rpc.Data, &data)
	switch {
	case rpc.Code == -32601:
		return errors.New("only TrueNAS 25.10 and newer can say so")
	case data.Name == "EACCES":
		return errors.New("the API key needs the role Readonly Admin")
	case data.Reason != "":
		return errors.New(data.Reason)
	}
	return err
}

// pvePackage is an entry of /apt/versions. The list can name a package twice.
type pvePackage struct {
	Package    string `json:"Package"`
	OldVersion string `json:"OldVersion"` // installed, empty if the package isn't
	Version    string `json:"Version"`    // on offer
}

// Updates asks every node of a cluster, or the chosen one, for its packages. A node that is off or
// hangs doesn't keep the others from answering.
func (p *ProxmoxProvider) Updates(ctx context.Context, cfg store.Integration) ([]System, error) {
	client := newHTTPClient(cfg.InsecureTLS, updatesLimit)
	defer closeClientIdle(client)
	var nodes pveEnvelope[[]pveNode]
	if _, err := p.doJSON(ctx, client, cfg, http.MethodGet, "/nodes", &nodes); err != nil {
		return nil, err
	}
	chosen := strings.TrimSpace(cfg.SiteRef)
	if chosen != "" {
		nodes.Data = slices.DeleteFunc(nodes.Data, func(n pveNode) bool { return !strings.EqualFold(n.Node, chosen) })
	}
	if len(nodes.Data) == 0 {
		s := System{Product: ProductProxmox, Name: cmp.Or(chosen, cfg.Name), Page: updatePage(ProductProxmox, cfg.BaseURL, ""), Problem: "the cluster has no such node"}
		if chosen == "" {
			s.Problem = "it names no nodes"
		}
		return []System{s}, nil
	}
	systems := make([]System, len(nodes.Data))
	var wg sync.WaitGroup
	for i, n := range nodes.Data {
		wg.Go(func() { systems[i] = p.nodeUpdates(ctx, client, cfg, n) })
	}
	wg.Wait()
	return systems, nil
}

func (p *ProxmoxProvider) nodeUpdates(ctx context.Context, client *http.Client, cfg store.Integration, n pveNode) System {
	s := System{Product: ProductProxmox, Name: n.Node, Page: updatePage(ProductProxmox, cfg.BaseURL, n.Node)}
	if strings.EqualFold(n.Status, "offline") { // one that is "unknown" to the cluster may still answer
		s.Problem = "it's offline"
		return s
	}
	var pkgs pveEnvelope[[]pvePackage]
	code, err := p.doJSON(ctx, client, cfg, http.MethodGet, "/nodes/"+url.PathEscape(n.Node)+"/apt/versions", &pkgs)
	switch {
	case code == http.StatusForbidden:
		s.Problem = "the API token needs the role PVEAuditor on this node"
	case err != nil:
		s.Problem = problemText(err)
	default:
		readPackages(&s, pkgs.Data, time.Duration(n.Uptime)*time.Second)
	}
	return s
}

// pveKernelRe leaves out proxmox-kernel-helper, which isn't a kernel.
var pveKernelRe = regexp.MustCompile(`^(proxmox|pve)-kernel-\d`)

// readPackages tells a new release from routine packages. The list leaves out Debian's own
// packages, so nothing here means that a node is up to date.
func readPackages(s *System, pkgs []pvePackage, uptime time.Duration) {
	for _, pkg := range pkgs {
		if pkg.OldVersion == "" {
			continue
		}
		waiting := pkg.Version != "" && pkg.Version != pkg.OldVersion
		if pkg.Package == "pve-manager" {
			s.Installed = pkg.OldVersion
			if waiting && release(pkg.Version) != release(pkg.OldVersion) {
				s.Version = pkg.Version
			}
		}
		s.Packages = s.Packages || waiting
		s.Due = s.Due || waiting && uptime >= rebootDue && pveKernelRe.MatchString(pkg.Package)
	}
	if s.Installed == "" {
		s.Problem = "its answer names no version"
	}
}

// release returns the first two parts of a version: 9.2 of 9.2.24.
func release(version string) string {
	parts := strings.SplitN(version, ".", 3)
	return strings.Join(parts[:min(len(parts), 2)], ".")
}
