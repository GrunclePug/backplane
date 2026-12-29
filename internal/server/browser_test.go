//go:build browser

// Headless Chromium tests for the htmx 4 front end, run with `make test-browser`.
// They drive an in-process server (httptest + a temporary SQLite file) through
// chromedp in an isolated, display-less browser profile.

package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/log"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/monitor"
	bpssh "github.com/grunclepug/backplane/internal/ssh"
	"github.com/grunclepug/backplane/internal/store"
)

type browserEnv struct {
	ts     *httptest.Server
	st     *store.Store
	dbPath string
	broker *events.Broker
	dialer *browserDialer
	ints   *integrations.Manager

	ctx context.Context

	mu       sync.Mutex
	problems []string
	held     map[string]*heldAnswer // by path
	down     bool                   // every request loses its connection
	replaced http.Handler           // answers instead of the server
}

// heldAnswer is an answer the server has decided on but not sent yet.
type heldAnswer struct {
	unheard bool // the request itself is held back, so the server hasn't decided anything
	status  chan int
	release chan struct{}
}

// hold keeps back the next answer to a path until its release is closed, as a slow connection would.
func (e *browserEnv) hold(path string) *heldAnswer {
	return e.holdBack(path, false)
}

func (e *browserEnv) holdBack(path string, unheard bool) *heldAnswer {
	h := &heldAnswer{unheard: unheard, status: make(chan int, 1), release: make(chan struct{})}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.held[path] = h
	return h
}

// decided waits until the server has decided on the answer.
func (h *heldAnswer) decided(t *testing.T, want int) {
	t.Helper()
	select {
	case code := <-h.status:
		if code != want {
			t.Fatalf("the server answered %d, want %d", code, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the page didn't send the request")
	}
}

func (e *browserEnv) setDown(down bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.down = down
}

// replace has another handler answer from now on, or the server again if it is nil.
func (e *browserEnv) replace(h http.Handler) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.replaced = h
}

func (e *browserEnv) serveHeld(server http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next := server
		e.mu.Lock()
		if e.replaced != nil {
			next = e.replaced
		}
		h, down := e.held[r.URL.Path], e.down
		delete(e.held, r.URL.Path)
		e.mu.Unlock()
		if down {
			panic(http.ErrAbortHandler)
		}
		if h == nil {
			next.ServeHTTP(w, r)
			return
		}
		if h.unheard {
			// The server only notices that the browser has gone once the request is read.
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			select {
			case <-h.release:
				next.ServeHTTP(w, r)
			case <-r.Context().Done():
			}
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		h.status <- rec.Code
		select {
		case <-h.release:
		case <-r.Context().Done():
			return
		}
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}

// browserDialer answers like a machine with nothing left to do. An update stays at its packages
// until the test lets it finish.
type browserDialer struct {
	stubTendDialer
	finish chan struct{}
}

func (d *browserDialer) Run(ctx context.Context, target bpssh.Target, cmd string, opts bpssh.ExecOptions) (bpssh.ExecResult, error) {
	if strings.Contains(cmd, " run --non-interactive") {
		opts.OnStderrLine("==> [dot-pull]")
		opts.OnStderrLine("==> [packages]")
		select {
		case <-d.finish:
		case <-time.After(30 * time.Second):
		}
	}
	return d.stubTendDialer.Run(ctx, target, cmd, opts)
}

// addMachine adds a machine that Backplane may update, and records what its last check found.
// tend holds more fields for the JSON of that check.
func (e *browserEnv) addMachine(t *testing.T, name string, packages int, tend string) store.ManagedHost {
	t.Helper()
	ctx, sha, now := t.Context(), strings.Repeat("1", 40), time.Now().UTC()
	h, err := e.st.CreateManagedHost(ctx, store.ManagedHost{
		Name: name, Address: name + ".example.invalid", SSHPort: 22, SSHUser: "ops", Enabled: true, AllowRemoteApply: true,
	})
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	if err := e.st.UpsertManagedHostSnapshot(ctx, store.ManagedHostSnapshot{
		HostID: h.ID, CheckedAt: now, Reachable: true, Answered: true, ArcusVersion: "0.22.0", OSBackend: "arch",
		DotTracked: true, DotRepoRoot: "/opt/dot", DotBranch: "master", DotCommit: sha,
	}, h.ConfigVersion); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpdateManagedHostDotFetch(ctx, h.ID, h.ConfigVersion, "master", sha, "", false, "", 0, 0, "", "", now); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpdateManagedHostTendSnapshot(ctx, h.ID, h.ConfigVersion, store.TendSnapshotUpdate{
		Version: "0.3.0", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, PackagesCount: packages,
		TendJSON: fmt.Sprintf(`{"schema_version":2,"tend_version":"0.3.0","features":{"packages":true,"dotfiles":true,"arcus":true,"aur":"aurlock"},"os_backend":"pacman","sudo_ready":true,"packages_count":%d%s}`, packages, tend),
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

// require2FA turns on 2FA for changes to machines, signs in again and returns the next code to use.
func (e *browserEnv) require2FA(t *testing.T, password string) string {
	t.Helper()
	ctx := t.Context()
	const userID = 1 // made by the setup page
	tok, err := e.st.CreateSession(ctx, userID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	secret, err := e.st.StartTOTPEnrollment(ctx, userID, password, tok, "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	// Codes are single use, so each step takes the next one from the accepted window.
	step := -30 * time.Second
	next := func() string {
		c, err := store.TOTPCode(secret, time.Now().UTC().Add(step))
		if err != nil {
			t.Fatal(err)
		}
		step += 30 * time.Second
		return c
	}
	if _, _, err := e.st.ConfirmTOTPEnrollment(ctx, userID, tok, next(), time.Hour, "test", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpdateAuthPolicies(ctx, userID, store.AuthPolicyUpdate{TOTPOnFleet: true, IdleLockMinutes: 15}, next()); err != nil {
		t.Fatal(err)
	}
	e.open(t, "/login")
	if eval[string](t, e, `location.pathname`) == "/login" {
		e.exec(t, fmt.Sprintf(`(() => {
			const form = document.querySelector('form[action^="/login"]');
			form.querySelector('input[name="username"]').value = "browseradmin";
			form.querySelector('input[name="password"]').value = %q;
			form.requestSubmit();
		})()`, password))
		e.waitJS(t, `location.pathname === "/" && document.readyState === "complete"`, "signed in again")
	}
	return next()
}

// findBrowser returns $CHROME_BIN or the first Chromium-family binary on PATH.
func findBrowser(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("CHROME_BIN"); p != "" {
		return p
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "helium-browser"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	t.Fatal("no Chromium-family browser found; set CHROME_BIN")
	return ""
}

func newBrowserEnv(t *testing.T) *browserEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	cfg := config.Config{
		Addr:                 "127.0.0.1:0",
		DBPath:               filepath.Join(dir, "browser.db"),
		SessionTTL:           time.Hour,
		PollInterval:         15 * time.Second,
		ProbeInterval:        30 * time.Second,
		ProbeTimeout:         2 * time.Second,
		BackupInterval:       24 * time.Hour,
		BackupKeep:           5,
		HistoryRetention:     24 * time.Hour,
		FleetReadConcurrency: 2,
		FleetUpdateAt:        4 * time.Hour,
		SecureCookies:        true, // machines can only be changed with it, and browsers accept it on 127.0.0.1
	}
	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SeedBuiltins(ctx); err != nil {
		t.Fatalf("seed builtins: %v", err)
	}
	if err := st.SeedDemoData(ctx); err != nil {
		t.Fatalf("seed demo: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	broker := events.NewBroker()
	t.Cleanup(broker.Close)
	intMgr := integrations.NewManager(st, integrations.NewLiveStore(), broker, logger, cfg.PollInterval)
	ints, _ := st.ListIntegrations(ctx)
	for _, it := range ints {
		if err := intMgr.SyncOne(ctx, it); err != nil {
			t.Fatalf("sync demo integration: %v", err)
		}
	}
	mon := monitor.NewRunner(st, broker, logger, cfg.ProbeInterval, cfg.HistoryRetention)
	srv := New(cfg, st, intMgr, mon, broker, logger, "0.0.0-browser")
	dialer := &browserDialer{finish: make(chan struct{})}
	coord := fleet.NewCoordinator(cfg, st, dialer, broker, logger)
	t.Cleanup(coord.Shutdown)
	srv.SetFleet(coord)

	env := &browserEnv{st: st, dbPath: cfg.DBPath, broker: broker, dialer: dialer, ints: intMgr, held: map[string]*heldAnswer{}}
	ts := httptest.NewUnstartedServer(env.serveHeld(srv.Handler()))
	ts.Config.ReadHeaderTimeout = 10 * time.Second
	ts.Start()
	t.Cleanup(ts.Close)

	// Isolated profile and environment: no display, session bus, or user config reaches the browser.
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	// Helium has uBlock Origin built in, and only the profile turns it off. While it starts, it holds back requests
	// and then reloads the tab, which cuts off a page that is opening.
	profile := filepath.Join(dir, "profile")
	if err := os.MkdirAll(filepath.Join(profile, "Default"), 0o700); err != nil {
		t.Fatal(err)
	}
	const noUBlock = `{"extensions":{"settings":{"blockjmkbacgjkknlgpkjjiijinjdanf":{"disable_reasons":[1]}}}}`
	if err := os.WriteFile(filepath.Join(profile, "Default", "Preferences"), []byte(noUBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(findBrowser(t)),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("disable-extensions", true),
		chromedp.Flag("disable-sync", true),
		chromedp.Flag("no-sandbox", os.Getenv("CI") != ""),
		chromedp.WindowSize(1600, 1000),
		chromedp.UserDataDir(profile),
		chromedp.NoInheritEnv,
		chromedp.Env(
			"PATH="+os.Getenv("PATH"),
			"HOME="+home,
			"TMPDIR="+dir,
			"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
			"XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
		),
	)
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	t.Cleanup(cancelAlloc)
	bctx, cancelBrowser := chromedp.NewContext(allocCtx)
	t.Cleanup(cancelBrowser)

	env.ts, env.ctx = ts, bctx
	err = chromedp.Listen(bctx, func(ev any) {
		switch ev := ev.(type) {
		case *runtime.EventExceptionThrown:
			msg := ev.ExceptionDetails.Text
			if ev.ExceptionDetails.Exception != nil {
				msg += " " + ev.ExceptionDetails.Exception.Description
			}
			env.problem("exception: " + msg)
		case *runtime.EventConsoleAPICalled:
			if ev.Type == runtime.ConsoleAPICalledTypeError || ev.Type == runtime.ConsoleAPICalledTypeWarning {
				var parts []string
				for _, a := range ev.Args {
					parts = append(parts, string(a.Value)+a.Description)
				}
				env.problem(fmt.Sprintf("console.%s: %s", ev.Type, strings.Join(parts, " ")))
			}
		case *log.EventEntryAdded:
			if ev.Entry.Level == log.EntryLevelError || ev.Entry.Level == log.EntryLevelWarning {
				env.problem(fmt.Sprintf("log %s (%s): %s %s", ev.Entry.Level, ev.Entry.Source, ev.Entry.Text, ev.Entry.URL))
			}
		}
	})
	if err != nil {
		t.Fatalf("start browser: %v", err)
	}
	if _, err := chromedp.Call(bctx, log.Enable, cdp.Empty{}); err != nil {
		t.Fatalf("enable browser log: %v", err)
	}
	return env
}

func (e *browserEnv) problem(msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.problems = append(e.problems, msg)
}

func (e *browserEnv) takeProblems() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.problems
	e.problems = nil
	return p
}

func (e *browserEnv) run(t *testing.T, actions ...chromedp.Action[chromedp.Void]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	if err := chromedp.Do(ctx, actions...); err != nil {
		t.Fatalf("browser: %v", err)
	}
}

// exec runs a JavaScript expression for its side effects.
func (e *browserEnv) exec(t *testing.T, js string) {
	t.Helper()
	e.run(t, chromedp.Evaluate[chromedp.Void](js))
}

// eval runs a JavaScript expression and decodes its JSON result.
func eval[T any](t *testing.T, e *browserEnv, js string) T {
	t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	v, err := chromedp.Run(ctx, chromedp.Evaluate[T](js))
	if err != nil {
		t.Fatalf("browser eval: %v", err)
	}
	return v
}

// waitJS polls a JavaScript expression until it is truthy.
func (e *browserEnv) waitJS(t *testing.T, js, desc string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
		ok, err := chromedp.Run(ctx, chromedp.Evaluate[bool]("Boolean("+js+")"))
		cancel()
		if err == nil && ok {
			return
		}
		if time.Now().After(deadline) {
			state, _ := chromedp.Run(e.ctx, chromedp.Evaluate[string](`JSON.stringify({path: location.pathname, ready: document.readyState, bp: document.documentElement.dataset.bpReady || "", htmx: window.htmx ? String(htmx.version) : "", body: (document.body?.innerText || "").slice(0, 300)})`))
			t.Fatalf("timed out waiting for %s (last err %v); state: %s; problems: %q", desc, err, state, e.takeProblems())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// open navigates to a path and waits for htmx 4 and app.js to finish initializing.
func (e *browserEnv) open(t *testing.T, path string) {
	t.Helper()
	e.run(t, chromedp.Navigate(e.ts.URL+path))
	e.waitJS(t, `document.readyState === "complete" && document.documentElement.dataset.bpReady === "1" && (!document.querySelector('script[src="/assets/htmx.min.js"]') || (window.htmx && htmx.version.startsWith("4.")))`, "page ready: "+path)
}

// pageLive is true once the event stream of a page is open, or if the page has none.
const pageLive = `(!document.querySelector("[data-sse-url]") || document.getElementById("sse-status-label").textContent === "Live")`

// openLive opens a page and waits for its event stream.
func (e *browserEnv) openLive(t *testing.T, path string) {
	t.Helper()
	e.open(t, path)
	if eval[string](t, e, `location.pathname`) == "/lock" { // a test before this one failed
		e.unlockPage(t)
	}
	e.waitJS(t, pageLive, "SSE connected")
}

// unlockPage enters the password on the lock page, which then leads on to the page that was asked for.
func (e *browserEnv) unlockPage(t *testing.T) {
	t.Helper()
	e.exec(t, `(() => {
		const form = document.querySelector('form[data-lock-form="password"]');
		form.querySelector('input[name="credential"]').value = "browserpass123";
		form.requestSubmit();
	})()`)
	e.waitJS(t, `location.pathname !== "/lock" && document.documentElement.dataset.bpReady === "1"`, "page behind the lock page")
}

// lock locks the page with its own button.
func (e *browserEnv) lock(t *testing.T) {
	t.Helper()
	e.exec(t, `document.querySelector("[data-bp-lock-now]").click()`)
	e.waitJS(t, `!document.getElementById("bp-lock-overlay").hidden`, "lock screen")
}

// unlock enters the password in the lock screen.
func (e *browserEnv) unlock(t *testing.T) {
	t.Helper()
	e.exec(t, `(() => {
		const form = document.querySelector('#bp-lock-overlay form[data-lock-form="password"]');
		form.querySelector('input[name="credential"]').value = "browserpass123";
		form.requestSubmit();
	})()`)
	e.waitJS(t, `document.getElementById("bp-lock-overlay").hidden`, "unlocked in place")
}

// lockUnnoticed locks the session in the database only. The event stream goes on until its next check
// (25 seconds at most), so until then a page finds out when a request of its own is refused.
func (e *browserEnv) lockUnnoticed(t *testing.T) {
	t.Helper()
	if ok, err := e.st.LockSession(t.Context(), e.sessionToken(t)); err != nil || !ok {
		t.Fatalf("lock session: %v %v", ok, err)
	}
}

// endUnnoticed ends the session in the same way, as -reset-2fa or another device does.
func (e *browserEnv) endUnnoticed(t *testing.T) {
	t.Helper()
	if err := e.st.DeleteSession(t.Context(), e.sessionToken(t)); err != nil {
		t.Fatal(err)
	}
}

func (e *browserEnv) sessionToken(t *testing.T) string {
	t.Helper()
	res, err := chromedp.Call(e.ctx, network.GetCookies, network.GetCookiesParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range res.Cookies {
		if c.Name == sessionCookieName {
			return c.Value
		}
	}
	t.Fatal("no session cookie")
	return ""
}

// signIn signs in again on the sign-in page that is open. Other tabs that show it lead on by themselves
// then, and a page that is opened there at that moment fails to load. So pass them as others, once their
// sign-in page is ready, and signIn waits for them too.
func (e *browserEnv) signIn(t *testing.T, others ...*browserEnv) {
	t.Helper()
	e.exec(t, `(() => {
		const form = document.querySelector('form[action="/login"]');
		form.querySelector('input[name="username"]').value = "browseradmin";
		form.querySelector('input[name="password"]').value = "browserpass123";
		form.requestSubmit();
	})()`)
	const home = `location.pathname === "/" && document.documentElement.dataset.bpReady === "1"`
	e.waitJS(t, home, "signed in")
	for _, other := range others {
		other.waitJS(t, home, "other tab signed in as well")
	}
}

// newTab opens another tab of the same browser, so with the same session.
func (e *browserEnv) newTab(t *testing.T) *browserEnv {
	t.Helper()
	ctx, cancel := chromedp.NewContext(e.ctx)
	t.Cleanup(cancel)
	if err := chromedp.Do(ctx); err != nil { // the tab only lives as long as the context of its first call
		t.Fatalf("open a tab: %v", err)
	}
	return &browserEnv{ts: e.ts, st: e.st, dbPath: e.dbPath, ctx: ctx}
}

func TestBrowser(t *testing.T) {
	env := newBrowserEnv(t)
	ctx := context.Background()

	t.Run("setup", func(t *testing.T) {
		env.open(t, "/setup")
		env.exec(t, `(() => {
			const form = document.querySelector('form[action="/setup"]');
			form.querySelector('input[name="username"]').value = "browseradmin";
			form.querySelector('input[name="password"]').value = "browserpass123";
			form.querySelector('input[name="confirm_password"]').value = "browserpass123";
			form.requestSubmit();
		})()`)
		env.waitJS(t, `location.pathname === "/" && document.readyState === "complete"`, "redirect to the home page")
	})

	t.Run("live SSE morph keeps zoom, selection, inspector and DOM identity", func(t *testing.T) {
		env.open(t, "/racks/1")
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		env.exec(t, `(() => {
			window.__bp = { swaps: 0 };
			document.addEventListener("htmx:after:swap", (e) => {
				if (e.detail?.ctx?.target?.id === "rack-elevations-live") window.__bp.swaps++;
			});
			document.querySelector('[data-rack-zoom="1.15"]').click();
			window.__bp.stage = document.getElementById("rack-zoom-stage");
			window.__bp.port = document.querySelector('#rack-elevations-live button[data-port-id][id^="rk-front-port-"]');
			window.__bp.port.click();
		})()`)
		env.waitJS(t, `document.querySelector("#inspector-panel [data-inspected-port-id]")`, "port inspector loaded")
		env.exec(t, `(() => {
			window.__bp.insp = document.querySelector("#inspector-panel [data-inspected-port-id]");
			window.__bp.port.setAttribute("data-ui-probe", "kept");
			window.__bp.port.setAttribute("data-stale-marker", "dropped");
			window.__bp.cablesBefore = document.querySelectorAll("#rack-elevations-live .cable-path").length;
		})()`)

		env.broker.Publish("live", "")
		env.waitJS(t, `window.__bp.swaps >= 1`, "elevation morph after SSE live event")

		got := eval[struct {
			SameStage, SamePort, SameInspector, Selected, UIKept, StaleDropped bool
			Zoom                                                               string
			CablesBefore, CablesAfter                                          int
		}](t, env, `(() => {
			const stage = document.getElementById("rack-zoom-stage");
			const port = window.__bp.port;
			return {
				SameStage: window.__bp.stage === stage,
				SamePort: document.getElementById(port.id) === port,
				SameInspector: document.contains(window.__bp.insp),
				Selected: port.hasAttribute("data-ui-selected"),
				UIKept: port.getAttribute("data-ui-probe") === "kept",
				StaleDropped: !port.hasAttribute("data-stale-marker"),
				Zoom: getComputedStyle(stage).zoom,
				CablesBefore: window.__bp.cablesBefore,
				CablesAfter: document.querySelectorAll("#rack-elevations-live .cable-path").length,
			};
		})()`)
		if !got.SameStage || !got.SamePort || !got.SameInspector {
			t.Errorf("morph replaced nodes instead of patching them: %+v", got)
		}
		if !got.Selected || !got.UIKept {
			t.Errorf("client-only data-ui-* state lost across morph: %+v", got)
		}
		if !got.StaleDropped {
			t.Errorf("morph did not sync server attributes (stale attribute survived): %+v", got)
		}
		if got.Zoom != "1.15" {
			t.Errorf("zoom = %q after morph, want 1.15", got.Zoom)
		}
		if got.CablesBefore == 0 || got.CablesAfter != got.CablesBefore {
			t.Errorf("cable overlay not redrawn after morph: before=%d after=%d", got.CablesBefore, got.CablesAfter)
		}
	})

	t.Run("face switch morphs in place and keeps shared nodes", func(t *testing.T) {
		env.exec(t, `(() => {
			window.__bp.swaps = 0;
			document.querySelector('[data-face-switch="split"]').click();
		})()`)
		env.waitJS(t, `window.__bp.swaps >= 1 && document.querySelector('#rack-elevations-live [data-stage-face="split"]')`, "split view")
		got := eval[struct {
			Face           string
			SameStage      bool
			SameFrontPort  bool
			HasRearCanvas  bool
			URLHasSplit    bool
			ZoomAfterSplit string
		}](t, env, `(() => {
			const port = window.__bp.port;
			return {
				Face: document.getElementById("rack-studio").dataset.viewFace,
				SameStage: window.__bp.stage === document.getElementById("rack-zoom-stage"),
				SameFrontPort: document.getElementById(port.id) === port,
				HasRearCanvas: !!document.querySelector('[data-rack-canvas][data-face="rear"]'),
				URLHasSplit: location.search.includes("face=split"),
				ZoomAfterSplit: getComputedStyle(document.getElementById("rack-zoom-stage")).zoom,
			};
		})()`)
		if got.Face != "split" || !got.SameStage || !got.SameFrontPort || !got.HasRearCanvas || !got.URLHasSplit || got.ZoomAfterSplit != "1.15" {
			t.Errorf("split switch: %+v", got)
		}
		env.exec(t, `(() => { window.__bp.swaps = 0; document.querySelector('[data-face-switch="front"]').click(); })()`)
		env.waitJS(t, `window.__bp.swaps >= 1 && document.querySelector('#rack-elevations-live [data-stage-face="front"]') && !document.querySelector('[data-rack-canvas][data-face="rear"]')`, "front view")
	})

	t.Run("confirm modal cancel releases the request and OK issues it once", func(t *testing.T) {
		env.exec(t, `(() => {
			const poePort = [...document.querySelectorAll("#rack-elevations-live [data-port-id]")].find((el) => {
				try { return JSON.parse(el.dataset.portMeta || "{}").poe_active; } catch { return false; }
			});
			document.getElementById("inspector-panel").replaceChildren();
			window.__bp.poePortId = poePort.dataset.portId;
			poePort.click();
		})()`)
		env.waitJS(t, `document.querySelector('#inspector-panel [data-inspected-port-id="' + window.__bp.poePortId + '"]') && document.getElementById("inspector-panel").textContent.includes("Power cycle PoE port")`, "PoE port inspector")
		env.exec(t, `(() => {
			window.__bp.opens = 0;
			window.__bp.posts = 0;
			document.addEventListener("htmx:before:request", (ev) => {
				const ctx = ev.detail?.ctx;
				if (ctx?.request?.method === "POST" && ctx.sourceElement?.matches?.("form[hx-confirm]")) window.__bp.posts++;
			});
			const modal = document.getElementById("bp-confirm-modal");
			new MutationObserver(() => { if (!modal.hidden) window.__bp.opens++; })
				.observe(modal, { attributes: true, attributeFilter: ["hidden"] });
			window.__bp.cycleBtn = document.querySelector('#inspector-panel form[hx-confirm] button[type="submit"]');
			window.__bp.cycleBtn.click();
		})()`)
		env.waitJS(t, `!document.getElementById("bp-confirm-modal").hidden`, "confirm modal opened")
		focus := eval[string](t, env, `document.activeElement?.id || ""`)
		if focus != "bp-confirm-cancel-btn" {
			t.Errorf("confirm modal focus = %q, want the Cancel button", focus)
		}
		env.exec(t, `document.getElementById("bp-confirm-cancel-btn").click()`)
		env.waitJS(t, `document.getElementById("bp-confirm-modal").hidden`, "modal closed on cancel")
		if posts := eval[int](t, env, `window.__bp.posts`); posts != 0 {
			t.Errorf("cancel sent %d POSTs, want 0", posts)
		}

		// A dropped request must release the element's request queue so it can confirm again.
		env.exec(t, `window.__bp.cycleBtn.click()`)
		env.waitJS(t, `!document.getElementById("bp-confirm-modal").hidden`, "modal reopened after cancel")
		env.exec(t, `document.getElementById("bp-confirm-ok").click()`)
		env.waitJS(t, `document.getElementById("inspector-panel")?.textContent?.includes("Simulated PoE power cycle")`, "PoE cycle completed")
		opens := eval[int](t, env, `window.__bp.opens`)
		if opens != 2 {
			t.Errorf("confirm modal opened %d times, want 2 (once per click)", opens)
		}
		if posts := eval[int](t, env, `window.__bp.posts`); posts != 1 {
			t.Errorf("confirmed action sent %d POSTs, want exactly 1", posts)
		}
	})

	t.Run("locking drops a pending confirmation so the action can confirm again", func(t *testing.T) {
		env.exec(t, `(() => {
			document.getElementById("inspector-panel").replaceChildren();
			document.querySelector('#rack-elevations-live [data-port-id="' + window.__bp.poePortId + '"]').click();
		})()`)
		env.waitJS(t, `document.querySelector('#inspector-panel form[hx-confirm] button[type="submit"]')`, "PoE inspector reloaded")
		env.exec(t, `(() => {
			window.__bp.posts = 0;
			window.__bp.cycleBtn = document.querySelector('#inspector-panel form[hx-confirm] button[type="submit"]');
			window.__bp.cycleBtn.click();
		})()`)
		env.waitJS(t, `!document.getElementById("bp-confirm-modal").hidden`, "confirm modal opened")
		env.lock(t)
		env.waitJS(t, `document.getElementById("bp-confirm-modal").hidden`, "lock overlay replaced the modal")
		env.unlock(t)
		env.exec(t, `window.__bp.cycleBtn.click()`)
		env.waitJS(t, `!document.getElementById("bp-confirm-modal").hidden`, "modal reopened after lock and unlock")
		env.exec(t, `document.getElementById("bp-confirm-cancel-btn").click()`)
		env.waitJS(t, `document.getElementById("bp-confirm-modal").hidden`, "modal closed")
		if posts := eval[int](t, env, `window.__bp.posts`); posts != 0 {
			t.Errorf("lock/cancel sent %d POSTs, want 0", posts)
		}
		// Requests made while locked get 423 by design; anything else is a real problem.
		for _, p := range env.takeProblems() {
			if !strings.Contains(p, "status of 423 (Locked)") {
				t.Errorf("browser problem during lock: %s", p)
			}
		}
	})

	t.Run("patch cable preview survives a live refresh", func(t *testing.T) {
		env.exec(t, `(() => {
			document.querySelector("[data-toggle-patch-mode]").click();
			const port = document.querySelector('#rack-elevations-live button[data-port-id][data-port-side="front"]:not(.port-cabled)');
			port.click();
			const r = port.getBoundingClientRect();
			document.dispatchEvent(new MouseEvent("mousemove", { bubbles: true, clientX: r.left + 140, clientY: r.top + 90 }));
			window.__bp.swaps = 0;
		})()`)
		env.waitJS(t, `document.querySelector("[data-live-rubber-band]")`, "rubber band drawn")
		env.broker.Publish("live", "")
		env.waitJS(t, `window.__bp.swaps >= 1`, "elevation morph after SSE live event")
		if ok := eval[bool](t, env, `Boolean(document.querySelector("[data-live-rubber-band]")?.getAttribute("d"))`); !ok {
			t.Error("rubber band cable disappeared after a live refresh")
		}
		env.exec(t, `document.querySelector("[data-toggle-patch-mode]").click()`)
		env.waitJS(t, `!document.querySelector("[data-live-rubber-band]")`, "patch mode off")
	})

	t.Run("patch mode says why power doesn't go to Ethernet", func(t *testing.T) {
		before := eval[int](t, env, `document.querySelectorAll("#rack-elevations-live .cable-path").length`)
		env.exec(t, `(() => {
			window.__bp.free = (kind) => [...document.querySelectorAll('#rack-elevations-live button[data-port-id][data-port-side="front"]:not(.port-cabled)')]
				.find((b) => JSON.parse(b.dataset.portMeta).kind === kind);
			document.querySelector("[data-toggle-patch-mode]").click();
			window.__bp.free("POWER").click();
			window.__bp.free("RJ45").click();
		})()`)
		env.waitJS(t, `document.getElementById("bp-toast")?.textContent.includes("a power port only connects to another power port")`, "refusal shown")
		if after := eval[int](t, env, `document.querySelectorAll("#rack-elevations-live .cable-path").length`); after != before {
			t.Errorf("%d cables after a refused one, want %d", after, before)
		}
		env.exec(t, `document.querySelector("[data-toggle-patch-mode]").click()`)
		// The browser logs the refusal itself as a failed request.
		for _, p := range env.takeProblems() {
			if !strings.Contains(p, "status of 400 (Bad Request)") {
				t.Errorf("browser problem during patching: %s", p)
			}
		}
	})

	t.Run("patch mode takes a power cable between two outlets", func(t *testing.T) {
		env.exec(t, `(() => {
			document.querySelector("[data-toggle-patch-mode]").click();
			document.getElementById("patch-cable-type").value = "cat6";
			const from = window.__bp.free("POWER");
			from.click();
			from.closest("[data-device-id]").querySelectorAll("button[data-port-id]:not([data-ui-selected]):not(.port-cabled)")[0].click();
		})()`)
		env.waitJS(t, `document.getElementById("bp-toast")?.textContent.startsWith("Patched")`, "patched")
		env.exec(t, `document.querySelector("[data-toggle-patch-mode]").click()`)
		cables, err := env.st.ListRackCables(ctx, 1)
		if err != nil || len(cables) == 0 {
			t.Fatalf("list cables: %v", err)
		}
		last := cables[len(cables)-1]
		if last.CableType != "power" {
			t.Errorf("cable type = %q, want power", last.CableType)
		}
		if err := env.st.DeleteCableInRack(ctx, 1, last.ID); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("back navigation reloads the page and restores zoom", func(t *testing.T) {
		env.exec(t, `(() => {
			document.querySelector('[data-rack-zoom="1.15"]').click();
			window.__bp.beforeBack = true;
			document.querySelector('[data-face-switch="rear"]').click();
		})()`)
		env.waitJS(t, `location.search.includes("face=rear") && document.querySelector('#rack-elevations-live [data-stage-face="rear"]')`, "rear view pushed")
		env.run(t, chromedp.NavigateBack())
		env.waitJS(t, `!window.__bp && document.documentElement.dataset.bpReady === "1" && !location.search.includes("face=rear")`, "full reload on back")
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE reconnected after back")
		zoom := eval[string](t, env, `getComputedStyle(document.getElementById("rack-zoom-stage")).zoom`)
		if zoom != "1.15" {
			t.Errorf("zoom after back = %q, want 1.15", zoom)
		}
		env.exec(t, `document.querySelector('[data-rack-zoom="1"]')?.click()`)
	})

	t.Run("Ubiquiti faceplates have no clipped ports", func(t *testing.T) {
		res := eval[string](t, env, `(() => {
			const presets = { udm_pro: 11, usw_pro_max_24: 26, usw_aggregation: 8, usp_pdu_pro: 23 };
			for (const [preset, want] of Object.entries(presets)) {
				const unit = document.querySelector('[data-unifi-preset="' + preset + '"]');
				if (!unit) return "missing " + preset;
				const ur = unit.getBoundingClientRect();
				const ports = [...unit.querySelectorAll("[data-port-id]")];
				if (ports.length !== want) return preset + ": " + ports.length + " ports, want " + want;
				const clipped = ports.filter((p) => {
					const r = p.getBoundingClientRect();
					return r.right > ur.right + 1 || r.left < ur.left - 1 || r.bottom > ur.bottom + 1 || r.top < ur.top - 1;
				}).length;
				if (clipped) return preset + ": " + clipped + " clipped ports";
			}
			return "OK";
		})()`)
		if res != "OK" {
			t.Error(res)
		}
	})

	commit := strings.Repeat("2", 40) // the one the dialer's diff is about
	studio := env.addMachine(t, "studio", 3, `,"aur_outdated":[{"pkgbase":"demo-aur","names":["demo-aur"],"installed_version":"1.0-1","aur_version":"1.1-1","aur_commit":"`+commit+`","approved":false,"clean_bump":false,"clean_bump_reason":"adds a dependency"}]`)
	attic := env.addMachine(t, "attic", 0, "")
	const status = `document.querySelector('[data-machine="%s"] [data-machine-status]').textContent`
	const focusOn = `(() => { const el = document.querySelector(%q); el.focus(); return el === document.activeElement; })()`

	t.Run("a power supply moves to another source", func(t *testing.T) {
		env.open(t, "/racks/1")
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		const risks = `document.getElementById("rack-power-risks").textContent`
		env.waitJS(t, risks+`.includes("Both power supplies of pve-01 are on pdu-01")`, "warning about pve-01")

		// Someone pulls the plug on another screen.
		devs, err := env.st.ListRackDevices(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		ports, err := env.st.ListRackPorts(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		cables, err := env.st.ListRackCables(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		pve := devs[slices.IndexFunc(devs, func(d store.Device) bool { return d.Name == "pve-01" })]
		if err := env.st.DeleteCableInRack(ctx, 1, store.NewPowerMap(devs, ports, cables, store.RackLiveState{}).Supplies(pve.ID)[1].CableID); err != nil {
			t.Fatal(err)
		}
		env.broker.Publish("live", "rack:1")
		env.waitJS(t, risks+`.includes("PSU 2 of pve-01 isn't plugged in")`, "warning about the loose plug")

		env.exec(t, fmt.Sprintf(`document.querySelector('#rack-elevations-live [hx-get^="/racks/1/devices/%d/inspector"]').click()`, pve.ID))
		env.waitJS(t, `document.querySelector("#inspector-panel #plug-in-outlet")`, "the form to plug it in")
		env.exec(t, `(() => {
			const outlet = document.getElementById("plug-in-outlet");
			outlet.value = outlet.querySelector('optgroup[label="ups-01"] option').value;
			outlet.form.requestSubmit();
		})()`)
		env.waitJS(t, `document.getElementById("inspector-panel").textContent.includes("Fed by pdu-01 and ups-01")`, "two sources")
		env.exec(t, `document.querySelector('#inspector-panel [hx-get*="/overview/inspector"]').click()`)
		env.waitJS(t, `document.getElementById("rack-power-risks")?.textContent === ""`, "no warning left")

		// An open list of outlets asks the right question after a cable is gone.
		pdu := devs[slices.IndexFunc(devs, func(d store.Device) bool { return d.Name == "pdu-01" })]
		env.exec(t, fmt.Sprintf(`document.querySelector('#rack-elevations-live [hx-get^="/racks/1/devices/%d/inspector"]').click()`, pdu.ID))
		question := fmt.Sprintf(`document.querySelector('#inspector-panel form[hx-post="/actions/devices/%d/outlets/10/toggle"]').getAttribute("hx-confirm")`, pdu.ID)
		env.waitJS(t, `document.querySelector("#inspector-panel [data-inspector-panel=outlets]") && `+question+`.includes("nas-01 should keep running on PSU 2")`, "question about nas-01")
		nas := devs[slices.IndexFunc(devs, func(d store.Device) bool { return d.Name == "nas-01" })]
		if err := env.st.DeleteCableInRack(ctx, 1, store.NewPowerMap(devs, ports, cables, store.RackLiveState{}).Supplies(nas.ID)[1].CableID); err != nil {
			t.Fatal(err)
		}
		env.broker.Publish("live", "rack:1")
		env.waitJS(t, question+`.includes("nas-01 loses power")`, "question after the cable is gone")
	})

	t.Run("a rack can be saved as a picture", func(t *testing.T) {
		env.open(t, "/racks/1?face=split")
		env.exec(t, `document.querySelector('button[hx-get*="/settings/inspector"]').click()`)
		env.waitJS(t, `document.querySelector('#inspector-panel form[action$="/picture.svg"]')`, "the form for a picture")
		env.exec(t, `(() => {
			const form = document.querySelector('#inspector-panel form[action$="/picture.svg"]');
			const options = new URLSearchParams(new FormData(form)).toString();
			const img = new Image();
			img.onload = () => { window.__picture = options + " " + img.naturalWidth + "x" + img.naturalHeight; };
			img.onerror = () => { window.__picture = "no image"; };
			img.src = form.action + "?" + options;
		})()`)
		env.waitJS(t, `window.__picture`, "the picture")
		if got, want := eval[string](t, env, `window.__picture`), "face=split&cables=1 1480x1164"; got != want {
			t.Errorf("picture = %q, want %q", got, want)
		}

		// The PNG is drawn in the browser, so catch the file on its way to the download.
		env.exec(t, `(() => {
			const create = URL.createObjectURL, click = HTMLAnchorElement.prototype.click;
			let file;
			URL.createObjectURL = (blob) => create.call(URL, file = blob);
			HTMLAnchorElement.prototype.click = async function () {
				click.call(this);
				const bitmap = await createImageBitmap(file);
				const canvas = document.createElement("canvas");
				canvas.width = bitmap.width;
				canvas.height = bitmap.height;
				const ctx = canvas.getContext("2d");
				ctx.drawImage(bitmap, 0, 0);
				const pixels = new Uint32Array(ctx.getImageData(0, 0, bitmap.width, bitmap.height).data.buffer);
				window.__png = [this.download, file.type, bitmap.width + "x" + bitmap.height, new Set(pixels).size > 20 ? "drawn" : "empty"].join(" ");
			};
			const button = document.querySelector("#inspector-panel [data-picture-png]");
			button.focus();
			button.click();
		})()`)
		env.waitJS(t, `window.__png && !document.querySelector("#inspector-panel [data-picture-png]").disabled`, "the PNG")
		if got, want := eval[string](t, env, `window.__png`), "core-rack-01-split.png image/png 2960x2328 drawn"; got != want {
			t.Errorf("PNG = %q, want %q", got, want)
		}
		if !eval[bool](t, env, `document.activeElement?.matches("[data-picture-png]")`) {
			t.Error("the button lost the focus")
		}

		// A download looks like leaving the page to the browser, but the page stays and must stay live.
		env.exec(t, `(() => {
			window.__left = 0;
			window.__swaps = 0;
			window.addEventListener("beforeunload", () => window.__left++);
			document.addEventListener("htmx:after:swap", (e) => {
				if (e.detail?.ctx?.target?.id === "rack-elevations-live") window.__swaps++;
			});
			document.querySelector('#inspector-panel form[action$="/picture.svg"] button').click();
		})()`)
		env.waitJS(t, `window.__left > 0`, "the download")
		env.waitJS(t, `window.__swaps > 0`, "a refresh with the connection that is back")
		before := eval[int](t, env, `window.__swaps`)
		env.broker.Publish("live", "")
		env.waitJS(t, fmt.Sprintf(`window.__swaps > %d`, before), "a live refresh after the download")
	})

	t.Run("the network map lights up the way to the gateway and leads to the rack", func(t *testing.T) {
		// Without a window, a page only gets focus events when it's told that it has the focus.
		if _, err := chromedp.Call(env.ctx, emulation.SetFocusEmulationEnabled, emulation.SetFocusEmulationEnabledParams{Enabled: true}); err != nil {
			t.Fatal(err)
		}
		env.open(t, "/topology")
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		lit := `[...document.querySelectorAll(".topo-node[data-ui-lit] .unit-name")].map((n) => n.textContent.trim()).join()`
		env.exec(t, `(() => {
			window.__swaps = 0;
			document.addEventListener("htmx:after:swap", (e) => { if (e.detail?.ctx?.target?.id === "topology-live") window.__swaps++; });
			window.__node = [...document.querySelectorAll(".topo-node")].find((n) => n.textContent.includes("nas-01"));
			window.__node.focus();
		})()`)
		want := "gw-core-01,sw-agg-10g,nas-01"
		if got := eval[string](t, env, lit); got != want {
			t.Errorf("lit up %q, want %q", got, want)
		}
		env.broker.Publish("live", "")
		env.waitJS(t, `window.__swaps > 0`, "map refreshed")
		if got := eval[string](t, env, lit); got != want || !eval[bool](t, env, `document.activeElement === window.__node`) {
			t.Errorf("after a refresh %q is lit up, want %q with the focus still on it", got, want)
		}
		env.exec(t, `window.__node.blur()`)
		if eval[bool](t, env, `document.getElementById("topo").hasAttribute("data-ui-trace") || !!document.querySelector("[data-ui-lit]")`) {
			t.Error("the map stays lit up")
		}
		env.exec(t, `window.__node.click()`)
		env.waitJS(t, `location.pathname === "/racks/1" && document.querySelector("#inspector-panel")?.textContent.includes("nas-01")`, "the device is open in its rack")
		if problems := env.takeProblems(); len(problems) > 0 {
			t.Errorf("browser console/CSP problems:\n%s", strings.Join(problems, "\n"))
		}
	})

	t.Run("a refresh leaves what is open on the home page alone", func(t *testing.T) {
		env.open(t, "/")
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		if got := eval[string](t, env, `getComputedStyle(document.querySelector('[data-ask="aur"] summary .not-group-open\\:hidden')).display`); got != "none" {
			t.Errorf("a closed decision shows its Close button (display %s)", got)
		}
		env.exec(t, `document.querySelector('[data-ask="aur"] summary').click()`)
		env.waitJS(t, `document.querySelector('[data-ask="aur"]').textContent.includes("+pkgver=1.1")`, "diff in the decision")
		if !eval[bool](t, env, fmt.Sprintf(focusOn, `[data-machine="attic"] summary`)) {
			t.Fatal("a machine's line can't be focused")
		}
		env.run(t, chromedp.KeyEvent(kb.Enter))
		env.waitJS(t, `document.querySelector('[data-machine="attic"]').open`, "machine opened with the keyboard")
		env.exec(t, `(() => {
			window.__bp = { swaps: 0, aur: document.querySelector('[data-ask="aur"] details'), line: document.querySelector('[data-machine="attic"]') };
			window.__bp.line.setAttribute("data-stale-marker", "dropped");
			document.addEventListener("htmx:after:swap", (e) => { if (e.target?.id === "home-live") window.__bp.swaps++; });
		})()`)
		env.broker.Publish("fleet", "")
		env.waitJS(t, `window.__bp.swaps >= 1`, "home page refresh")
		got := eval[struct{ Same, Fresh, Open, Diff, Focus bool }](t, env, `({
			Same: document.querySelector('[data-machine="attic"]') === window.__bp.line && document.querySelector('[data-ask="aur"] details') === window.__bp.aur,
			Fresh: !window.__bp.line.hasAttribute("data-stale-marker"),
			Open: window.__bp.line.open && window.__bp.aur.open,
			Diff: window.__bp.aur.textContent.includes("+pkgver=1.1"),
			Focus: document.activeElement === window.__bp.line.querySelector("summary"),
		})`)
		if !got.Same || !got.Fresh || !got.Open || !got.Diff || !got.Focus {
			t.Errorf("home page refresh did not morph in place: %+v", got)
		}
		env.exec(t, `window.__bp.swaps = 0`)
		env.broker.Publish("live", "rack:1")
		env.waitJS(t, `window.__bp.swaps >= 1`, "refresh after a change in a rack")
	})

	t.Run("a change can be approved after reading it", func(t *testing.T) {
		env.exec(t, `[...document.querySelectorAll('[data-ask="aur"] form button')].find((b) => b.textContent.trim() === "Approve").click()`)
		env.waitJS(t, `!document.querySelector('[data-ask="aur"]')`, "decision gone")
		if eval[bool](t, env, `!document.getElementById("bp-confirm-modal").hidden`) {
			t.Error("approving asked for a confirmation")
		}
		env.dialer.mu.Lock()
		defer env.dialer.mu.Unlock()
		if cmd := env.dialer.lastApproveCmd; !strings.Contains(cmd, "demo-aur") || !strings.Contains(cmd, commit) {
			t.Errorf("approved with %q, want the package and commit of the diff", cmd)
		}
	})

	t.Run("one click updates a machine", func(t *testing.T) {
		env.waitJS(t, `!document.querySelector('[data-state="busy"]')`, "approval finished")
		env.exec(t, `document.querySelector('[data-update="studio"] button').click()`)
		env.waitJS(t, fmt.Sprintf(status, "studio")+` === "Updating: packages"`, "machine updating")
		if eval[bool](t, env, `!document.getElementById("bp-confirm-modal").hidden`) {
			t.Error("updating asked for a confirmation")
		}
		if got := eval[string](t, env, `document.getElementById("home-headline").textContent`); got != "Updating studio." {
			t.Errorf("headline during the update = %q", got)
		}
		env.dialer.finish <- struct{}{}
		env.waitJS(t, fmt.Sprintf(status, "studio")+`.startsWith("Updated today")`, "machine updated")
	})

	t.Run("the nightly switch works with the keyboard", func(t *testing.T) {
		for _, on := range []bool{true, false} {
			if !eval[bool](t, env, fmt.Sprintf(focusOn, `[data-machine="attic"] [role="switch"]`)) {
				t.Fatal("the switch can't be focused")
			}
			env.run(t, chromedp.KeyEvent(" "))
			env.waitJS(t, fmt.Sprintf(`document.querySelector('[data-machine="attic"] [role="switch"]').getAttribute("aria-checked") === "%t"`, on), fmt.Sprintf("switch shows %t", on))
			h, err := env.st.GetManagedHost(ctx, attic.ID)
			if err != nil || (h.AutoUpdateSince != nil) != on {
				t.Fatalf("saved %v (err %v), want nightly updates %t", h.AutoUpdateSince, err, on)
			}
			if !eval[bool](t, env, `document.activeElement?.getAttribute("role") === "switch"`) {
				t.Error("the switch lost the focus")
			}
		}
	})

	t.Run("the switch for restarts says what is missing on the machine", func(t *testing.T) {
		tend := func(more string) {
			t.Helper()
			h, err := env.st.GetManagedHost(ctx, attic.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := env.st.UpdateManagedHostTendSnapshot(ctx, h.ID, h.ConfigVersion, store.TendSnapshotUpdate{
				Version: "0.7.0", TendBin: fleet.TendBinaryPackage, OSBackend: "pacman", SudoProbed: true, SudoReady: true, RebootRequired: true,
				TendJSON: `{"schema_version":2,"tend_version":"0.7.0","features":{"packages":true` + more + `},"os_backend":"pacman","sudo_ready":true,"advisories":{"reboot_required":true}}`,
			}); err != nil {
				t.Fatal(err)
			}
			env.broker.Publish("fleet", "")
		}
		const text = `document.querySelector('[data-machine="attic"]').textContent`
		defer env.run(t, chromedp.ResetViewport())
		env.run(t, chromedp.EmulateViewport(390, 900))
		env.open(t, "/")
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		env.exec(t, `document.querySelector('[data-machine="attic"] summary').click()`)
		if got := eval[string](t, env, text); !strings.Contains(got, "Only for machines nobody sits at.") {
			t.Errorf("the switch that is off says: %s", got)
		}
		for _, on := range []bool{true, false} {
			if !eval[bool](t, env, fmt.Sprintf(focusOn, `[data-machine="attic"] [data-restart-switch]`)) {
				t.Fatal("the switch can't be focused")
			}
			env.run(t, chromedp.KeyEvent(" "))
			env.waitJS(t, fmt.Sprintf(`document.querySelector('[data-machine="attic"] [data-restart-switch]').getAttribute("aria-checked") === "%t"`, on), fmt.Sprintf("switch shows %t", on))
			if h, err := env.st.GetManagedHost(ctx, attic.ID); err != nil || h.AutoRestart != on {
				t.Fatalf("saved %v (err %v), want %t", h.AutoRestart, err, on)
			}
			if !eval[bool](t, env, `document.activeElement?.hasAttribute("data-restart-switch")`) {
				t.Error("the switch lost the focus")
			}
			if !on {
				break
			}
			tend("")
			env.waitJS(t, text+`.includes("attic itself doesn't allow it yet.")`, "what the machine lacks")
			if got := eval[int64](t, env, `document.documentElement.scrollWidth`); got > 390 {
				t.Errorf("the page is %d wide on a phone", got)
			}
			tend(`,"reboot":true`)
			env.waitJS(t, text+`.includes("Restarts tonight to finish an update")`, "a restart tonight")
			if got := eval[string](t, env, text); strings.Contains(got, "doesn't allow it") {
				t.Errorf("a machine that allows it: %s", got)
			}
		}

		// The note about the missing file leads to the form that writes it.
		if err := env.st.SetHostAutoRestart(ctx, attic.ID, true); err != nil {
			t.Fatal(err)
		}
		tend("")
		env.waitJS(t, `document.querySelector('[data-machine="attic"] a[href$="#connect"]')?.checkVisibility()`, "link to the form")
		env.exec(t, `document.querySelector('[data-machine="attic"] a[href$="#connect"]').click()`)
		env.waitJS(t, `location.hash === "#connect" && document.querySelector("#connect form.join")?.checkVisibility()`, "form to connect it again")
		if err := env.st.SetHostAutoRestart(ctx, attic.ID, false); err != nil {
			t.Fatal(err)
		}
		env.open(t, "/")
		env.exec(t, `document.querySelector('[data-machine="attic"] summary').click()`)
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
	})

	t.Run("a refresh leaves the open tab of a machine alone", func(t *testing.T) {
		env.open(t, fmt.Sprintf("/machines/%d", studio.ID))
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		env.exec(t, `(() => {
			document.querySelector('[data-fleet-tab="jobs"]').click();
			window.__bp = { swaps: 0, root: document.querySelector("[data-fleet-tabs-root]") };
			window.__bp.root.setAttribute("data-stale-marker", "dropped");
			document.addEventListener("htmx:after:swap", (e) => { if (e.target?.id === "fleet-host-inspector") window.__bp.swaps++; });
		})()`)
		env.broker.Publish("fleet", "")
		env.waitJS(t, `window.__bp.swaps >= 1`, "machine page refresh")
		got := eval[struct{ Same, Fresh, Tab bool }](t, env, `({
			Same: document.querySelector("[data-fleet-tabs-root]") === window.__bp.root,
			Fresh: !window.__bp.root.hasAttribute("data-stale-marker"),
			Tab: !document.querySelector('[data-fleet-panel="jobs"]').hidden && document.querySelector('[data-fleet-panel="overview"]').hidden,
		})`)
		if !got.Same || !got.Fresh || !got.Tab {
			t.Errorf("machine page refresh did not morph in place: %+v", got)
		}
	})

	t.Run("the page of a machine follows its virtual machine", func(t *testing.T) {
		demo, err := env.st.ListIntegrations(ctx)
		if err != nil || len(demo) != 1 {
			t.Fatalf("integrations %+v, %v", demo, err)
		}
		sync := func() {
			t.Helper()
			if err := env.ints.SyncOne(ctx, demo[0]); err != nil {
				t.Fatal(err)
			}
			env.broker.Publish("live", "")
		}
		const guest = `document.querySelector("[data-machine-guest]")?.textContent`
		env.open(t, fmt.Sprintf("/machines/%d?tab=settings", attic.ID))
		env.exec(t, `(() => {
			const runsOn = document.querySelector('select[name="runs_on"]');
			runsOn.value = [...runsOn.options].find((o) => o.textContent.startsWith("apps-01 (101)")).value;
			runsOn.form.requestSubmit();
		})()`)
		env.waitJS(t, `document.body.textContent.includes("Saved host attic")`, "settings saved")
		env.open(t, fmt.Sprintf("/machines/%d", attic.ID))
		if got := eval[string](t, env, guest); !strings.Contains(got, "Running on pve-01.") {
			t.Fatalf("virtual machine: %s", got)
		}
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		env.exec(t, `[...document.querySelectorAll("[data-machine-guest] button")].find((b) => b.textContent === "Stop").click()`)
		env.waitJS(t, `!document.getElementById("bp-confirm-modal").hidden`, "question before it stops")
		env.exec(t, `document.getElementById("bp-confirm-ok").click()`)
		env.waitJS(t, `document.getElementById("bp-toast")?.textContent.includes("gracefully shut down")`, "answer")
		sync()
		env.waitJS(t, guest+`.includes("Stopped on pve-01.")`, "stopped without a reload")

		// The settings are opened while new live data is on its way.
		env.exec(t, `document.addEventListener("htmx:config:request", () => {
			document.querySelector('[data-fleet-tab="settings"]').click();
			document.querySelector('input[name="notes"]').value = "half written";
			window.__bp = { asked: true };
		}, { once: true })`)
		sync()
		env.waitJS(t, `window.__bp?.asked`, "refresh")
		sync()
		time.Sleep(time.Second) // nothing may happen
		if got := eval[string](t, env, `document.querySelector('input[name="notes"]').value + document.querySelector("[data-fleet-stale-banner]").hidden`); got != "half writtentrue" {
			t.Errorf("settings being edited after new live data: %s", got)
		}
	})

	t.Run("a system with an update leads to its own page", func(t *testing.T) {
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); env.ints.Start(runCtx) }()
		defer func() { stop(); <-done }()
		env.open(t, "/")
		env.waitJS(t, `document.querySelector('[data-ask="system"]')?.textContent.includes("TrueNAS 25.10.9 is out for nas-01")`, "decision about the update")
		env.exec(t, `(() => { const a = document.querySelector('[data-ask="system"] a'); a.focus(); a.click(); })()`)
		opened := ""
		for deadline := time.Now().Add(10 * time.Second); opened == "" && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			targets, err := chromedp.Targets(env.ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, target := range targets {
				if strings.Contains(target.URL, "nas-01.example") {
					opened = target.URL
				}
			}
		}
		if opened != "https://nas-01.example/ui/system/update" {
			t.Errorf("the link opened %q", opened)
		}
		if got := eval[string](t, env, `location.pathname`); got != "/" {
			t.Errorf("the home page went to %s", got)
		}

		env.exec(t, `document.querySelector('[data-system="nas-01"] summary').click()`)
		env.exec(t, `(() => {
			const b = document.querySelector('[data-system="nas-01"] form button');
			new MutationObserver(() => { window.wasDisabled ||= b.disabled; }).observe(b, { attributes: true });
			b.click();
		})()`)
		env.waitJS(t, `document.getElementById("bp-toast")?.textContent.includes("nas-01: 25.10.7, 25.10.9 is out. Checked today at")`, "answer to the check")
		env.waitJS(t, `window.wasDisabled && !document.querySelector('[data-system="nas-01"] form button').disabled`, "button disabled during the check only")
		env.waitJS(t, `document.querySelector('[data-system="nas-01"]').open`, "line still open")
	})

	t.Run("the line that adds a machine can be copied and survives a refresh", func(t *testing.T) {
		for _, c := range []struct{ page, button, live string }{
			{"/", `#add-machine form button`, "home-live"},
			{fmt.Sprintf("/machines/%d?tab=settings", studio.ID), `form[action$="/join"] button`, "fleet-host-inspector"},
		} {
			env.open(t, c.page)
			env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
			env.exec(t, fmt.Sprintf(`(() => {
				window.__bp = { swaps: 0, copied: "" };
				document.addEventListener("htmx:after:swap", (e) => { if (e.target?.id === %q) window.__bp.swaps++; });
				Object.defineProperty(navigator, "clipboard", { value: { writeText: (text) => { window.__bp.copied = text; return Promise.resolve(); } } });
				document.querySelector("#add-machine summary")?.click();
				document.querySelector(%q).click();
			})()`, c.live, c.button))
			env.waitJS(t, `document.querySelector("[data-join-line]")?.offsetParent`, "the line on "+c.page)
			line := eval[string](t, env, `document.querySelector("[data-join-line]").textContent`)
			if want := "curl -fsS https://" + env.ts.Listener.Addr().String() + "/join | sudo sh -s -- https://" + env.ts.Listener.Addr().String() + " "; !strings.HasPrefix(line, want) || len(line) != len(want)+26 {
				t.Errorf("line on %s: %s", c.page, line)
			}
			env.exec(t, `[...document.querySelectorAll("[data-copy-text]")].find((b) => b.textContent === "Copy").click()`)
			if got := eval[string](t, env, `window.__bp.copied`); got != line {
				t.Errorf("copied %q", got)
			}
			env.waitJS(t, `[...document.querySelectorAll("body *")].some((el) => el.childElementCount === 0 && el.textContent === "Copied")`, "message about the copy")

			env.broker.Publish("fleet", "")
			if c.page != "/" { // open settings wait for a click
				env.waitJS(t, `!document.querySelector("[data-fleet-stale-banner]").hidden`, "offer to reload")
				env.exec(t, `document.querySelector("[data-fleet-reload-inspector]").click()`)
			}
			env.waitJS(t, `window.__bp.swaps >= 1`, "refresh of "+c.page)
			if got := eval[string](t, env, `document.querySelector("[data-join-line]")?.textContent || ""`); got != line {
				t.Errorf("a refresh of %s changed the line to %q", c.page, got)
			}
		}
	})

	t.Run("a tick sets up the nights with the same line", func(t *testing.T) {
		for _, width := range []int64{390, 1440} {
			env.run(t, chromedp.EmulateViewport(width, 900))
			for _, page := range []string{"/", fmt.Sprintf("/machines/%d?tab=settings", studio.ID)} {
				env.open(t, page)
				env.exec(t, `(() => {
					document.querySelector("#add-machine summary")?.click();
					window.__bp = { form: document.querySelector("form.join") };
					window.__bp.shown = () => window.__bp.form.reboot_file.checkVisibility();
				})()`)
				if eval[bool](t, env, `window.__bp.shown()`) {
					t.Errorf("%s at %d asks for the text without the tick", page, width)
				}
				env.exec(t, `window.__bp.form.nights.closest("label").click()`)
				if got := eval[string](t, env, `(() => {
					const file = window.__bp.form.reboot_file.getBoundingClientRect(), page = document.documentElement.scrollWidth;
					if (!window.__bp.shown() || file.height < 100 || file.width < 240) return "text field " + file.width + " x " + file.height;
					return page > innerWidth ? "page " + page + " wide" : "";
				})()`); got != "" {
					t.Errorf("%s at %d: %s", page, width, got)
				}

				// A text that can't work is refused, and stays for a correction.
				env.exec(t, `(() => {
					window.__bp.form.reboot_file.value = "[[busy]]\nname = \"backup\"\nrun = [\"false\"]";
					window.__bp.form.querySelector("button").click();
				})()`)
				env.waitJS(t, `document.getElementById("bp-toast")?.textContent.includes("needs the line enabled = true")`, "refusal of the text")
				env.exec(t, `(() => {
					window.__bp.form.reboot_file.value = "enabled = true\n" + window.__bp.form.reboot_file.value;
					window.__bp.form.querySelector("button").click();
				})()`)
				env.waitJS(t, `document.querySelector("[data-join-line]")?.checkVisibility()`, "the line on "+page)
				if !eval[bool](t, env, `document.body.textContent.includes("The command also writes that file")`) {
					t.Errorf("%s at %d doesn't say that the command writes a file", page, width)
				}
				if got := eval[int64](t, env, `document.documentElement.scrollWidth`); got > width {
					t.Errorf("%s with the line is %d wide in a window of %d", page, got, width)
				}
			}
		}
		env.run(t, chromedp.ResetViewport())
	})

	t.Run("the connect form asks only what the chosen kind needs", func(t *testing.T) {
		const snmp = "snmp_version snmp_auth_proto snmp_priv_proto snmp_priv_password"
		env.open(t, "/integrations")
		for kind, want := range map[string]string{
			"unifi":   "kind name base_url api_key local_username local_password",
			"proxmox": "kind name base_url username api_key",
			"snmp":    "kind name base_url username api_key " + snmp,
			"pihole":  "kind name base_url api_key",
			"demo":    "kind name",
		} {
			if got := eval[string](t, env, fmt.Sprintf(`(() => {
				const form = document.querySelector("form.connect");
				form.closest("details").open = true;
				form.elements.kind.value = %q;
				return [...form.elements].filter((e) => e.name && e.checkVisibility()).map((e) => e.name).join(" ");
			})()`, kind)); got != want {
				t.Errorf("%s asks for %q, want %q", kind, got, want)
			}
		}
	})

	t.Run("a connected Pi-hole says what contradicts the list of addresses", func(t *testing.T) {
		pihole := newPihole(t)
		env.open(t, "/integrations")
		env.exec(t, fmt.Sprintf(`(() => {
			const form = document.querySelector("form.connect");
			const fill = { kind: "pihole", name: "Pi-hole", base_url: %q, api_key: "PIHOLE_APP_PASSWORD" };
			for (const [name, value] of Object.entries(fill)) form.elements[name].value = value;
			form.requestSubmit();
		})()`, pihole.URL))
		env.waitJS(t, `document.body.innerText.includes("Connected, with 4 DNS records and 1 DHCP lease.")`, "the connected Pi-hole")
		env.open(t, "/ipam")
		if got := eval[string](t, env, `[...document.querySelectorAll("[data-note]")].map((n) => n.dataset.note).join(" ")`); got != "lease moved unlisted" {
			t.Errorf("notes about the addresses = %q", got)
		}
	})

	t.Run("an API token is shown once, can be copied and revoked", func(t *testing.T) {
		env.open(t, "/account")
		env.exec(t, `(() => {
			const form = document.querySelector('form[action="/account/tokens"]');
			form.closest("details").open = true;
			form.querySelector('[name="name"]').value = "status-page";
			form.querySelector('[name="credential"]').value = "browserpass123";
			form.requestSubmit();
		})()`)
		env.waitJS(t, `document.querySelector("[data-api-token]") && document.documentElement.dataset.bpReady === "1"`, "the new token")
		token := eval[string](t, env, `document.querySelector("[data-api-token]").textContent`)
		env.exec(t, `(() => {
			Object.defineProperty(navigator, "clipboard", { value: { writeText: (text) => { window.__copied = text; return Promise.resolve(); } } });
			document.querySelector("[data-copy-text]").click();
		})()`)
		if got := eval[string](t, env, `window.__copied`); got != token || !strings.HasPrefix(token, "bp_") {
			t.Errorf("copied %q, the page shows %q", got, token)
		}
		// The token works while Backplane is locked, so the lock screen has to keep it from others.
		env.lock(t)
		const reach = `(() => { const b = document.querySelector("[data-copy-text]"); b.focus(); return document.activeElement === b; })()`
		if eval[bool](t, env, reach) {
			t.Error("the keyboard reaches the token behind the lock screen")
		}
		env.unlock(t)
		if !eval[bool](t, env, reach) {
			t.Error("the page stays out of reach after the unlock")
		}

		env.open(t, "/account")
		if eval[bool](t, env, `document.documentElement.outerHTML.includes("bp_")`) {
			t.Error("the token is shown a second time")
		}
		env.exec(t, `document.querySelector('form[action="/account/tokens/revoke"] button').click()`)
		env.waitJS(t, `!document.getElementById("bp-confirm-modal").hidden`, "question before the token is revoked")
		env.exec(t, `document.getElementById("bp-confirm-ok").click()`)
		env.waitJS(t, `location.search.includes("ok=") && document.readyState === "complete" && !document.querySelector('form[action="/account/tokens/revoke"]')`, "token gone")
	})

	t.Run("pages load without console or CSP errors and fit the window", func(t *testing.T) {
		for _, p := range []string{"/racks", "/topology", "/racks/1?face=rear", "/racks/1?face=split", "/dashboards", "/dashboards/1", "/probes", "/ipam", "/clients", "/integrations", "/templates", "/backups", "/audit", "/account", "/settings", fmt.Sprintf("/machines/%d", studio.ID), "/"} {
			env.open(t, p)
			want, _, _ := strings.Cut(p, "?")
			if got := eval[string](t, env, `location.pathname`); got != want {
				t.Errorf("open %s landed on %s", p, got)
			}
			for _, width := range []int64{390, 1440} {
				env.run(t, chromedp.EmulateViewport(width, 900))
				if got := eval[int64](t, env, `document.documentElement.scrollWidth`); got > width {
					t.Errorf("%s is %d wide in a window of %d", p, got, width)
				}
			}
		}
		env.run(t, chromedp.EmulateViewport(390, 900))
		if got := eval[int64](t, env, `(() => {
			for (const name of document.querySelectorAll(".unit-name")) name.textContent = "a-device-with-a-name-that-takes-more-than-a-phone";
			return document.documentElement.scrollWidth;
		})()`); got > 390 {
			t.Errorf("a long name makes the home page %d wide on a phone", got)
		}
		env.run(t, chromedp.ResetViewport())
		if problems := env.takeProblems(); len(problems) > 0 {
			t.Errorf("browser console/CSP problems:\n%s", strings.Join(problems, "\n"))
		}
	})

	t.Run("a new incident shows up in the navigation without a reload", func(t *testing.T) {
		env.open(t, "/racks/1")
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		before := eval[string](t, env, `document.getElementById("bp-home-badge").textContent.trim()`)
		inc := store.Incident{Key: "test:badge", Severity: "critical", Source: "test", Title: "Broken"}
		if _, err := env.st.OpenIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		env.broker.Publish("alerts", inc.Key)
		env.waitJS(t, `document.getElementById("bp-home-badge").checkVisibility() && document.getElementById("bp-home-badge").textContent.includes("need you") && document.getElementById("bp-home-badge").textContent.trim() !== "`+before+`"`, "badge counts the incident")
		if _, err := env.st.ResolveIncident(ctx, inc.Key, "Fixed", ""); err != nil {
			t.Fatal(err)
		}
		env.broker.Publish("alerts", inc.Key)
		env.waitJS(t, `document.getElementById("bp-home-badge").textContent.trim() === "`+before+`"`, "badge drops the resolved incident")
	})

	t.Run("a late answer doesn't bring the lock screen back", func(t *testing.T) {
		const locked = `!document.getElementById("bp-lock-overlay").hidden`
		// open starts on a fresh page, with no refresh waiting that could open the lock screen itself.
		// refused counts the 423s the page is done with, answered the successful answers by path.
		open := func(t *testing.T) {
			t.Helper()
			env.openLive(t, "/racks/1")
			env.exec(t, `(() => {
				const bp = window.__bp = { refused: 0, answered: {}, skew: 0, offline: false };
				bp.port = document.querySelector('#rack-elevations-live button[data-port-id][id^="rk-front-port-"]');
				document.addEventListener("htmx:response:error", (e) => {
					if (e.detail.ctx.sourceElement === bp.port && e.detail.ctx.response.status === 423) bp.refused++;
				});
				const send = window.fetch;
				window.fetch = async (url, init) => {
					const path = new URL(url, location).pathname;
					if (bp.offline) throw new TypeError("offline");
					const res = await send(url, init);
					setTimeout(() => {
						if (res.ok) bp.answered[path] = (bp.answered[path] || 0) + 1;
						if (res.status === 423 && path === "/account/activity") bp.refused++;
					});
					return res;
				};
				const now = Date.now;
				Date.now = () => now() + bp.skew;
				// The activity ping needs a visible tab, and after the tests before this one it's in the background.
				Object.defineProperty(document, "hidden", { get: () => false });
			})()`)
		}
		// unlock also waits until the page has fetched what it missed.
		unlock := func(t *testing.T) {
			t.Helper()
			env.exec(t, `window.__bp.answered = {}`)
			env.unlock(t)
			env.waitJS(t, `window.__bp.answered["/racks/1/fragment"] && window.__bp.answered["/home/badge"]`, "page up to date after unlocking")
			env.exec(t, `window.__bp.answered = {}`)
		}
		open(t)
		portPath := eval[string](t, env, `new URL(window.__bp.port.getAttribute("hx-get"), location).pathname`)

		for _, tc := range []struct{ name, path, send string }{
			{"htmx request", portPath, `window.htmx.trigger(window.__bp.port, "click")`},
			{"activity ping", "/account/activity", `(() => {
				window.__bp.skew += 61000; // it is sent at most once a minute
				window.dispatchEvent(new PointerEvent("pointerdown"));
				document.dispatchEvent(new Event("visibilitychange"));
			})()`},
		} {
			// late sends a request to a locked session and locks the page before the answer arrives.
			late := func(t *testing.T) *heldAnswer {
				t.Helper()
				open(t)
				env.lockUnnoticed(t)
				h := env.hold(tc.path)
				env.exec(t, tc.send)
				h.decided(t, http.StatusLocked)
				env.lock(t)
				return h
			}
			arrive := func(t *testing.T, h *heldAnswer) {
				t.Helper()
				close(h.release)
				env.waitJS(t, `window.__bp.refused === 1`, "late answer")
			}
			t.Run(tc.name+" from before unlocking", func(t *testing.T) {
				h := late(t)
				unlock(t)
				arrive(t, h)
				env.waitJS(t, `window.__bp.answered["/home/badge"] || `+locked, "page asked again")
				if eval[bool](t, env, locked) {
					t.Error("the lock screen is back")
					env.unlock(t)
				}
			})
			t.Run(tc.name+" from before unlocking, session locked again", func(t *testing.T) {
				h := late(t)
				unlock(t)
				env.lockUnnoticed(t)
				arrive(t, h)
				env.waitJS(t, locked, "lock screen for a locked session")
				if !eval[bool](t, env, pageLive) {
					t.Error("only the end of the event stream opened the lock screen")
				}
				env.unlock(t)
			})
			t.Run(tc.name+" from before unlocking, server gone", func(t *testing.T) {
				h := late(t)
				unlock(t)
				env.exec(t, `window.__bp.offline = true`)
				arrive(t, h)
				env.waitJS(t, locked, "lock screen while nobody knows")
				env.exec(t, `window.__bp.offline = false`)
				env.unlock(t)
			})
			t.Run(tc.name+" from after unlocking", func(t *testing.T) {
				open(t)
				env.lock(t)
				unlock(t)
				env.lockUnnoticed(t)
				if eval[bool](t, env, locked) {
					t.Fatal("something else opened the lock screen")
				}
				env.exec(t, tc.send)
				env.waitJS(t, `window.__bp.refused === 1`, "refusal")
				env.waitJS(t, locked, "lock screen for a locked session")
				if !eval[bool](t, env, pageLive) {
					t.Error("only the end of the event stream opened the lock screen")
				}
				env.unlock(t)
			})
			t.Run(tc.name+" while entering the password", func(t *testing.T) {
				h := late(t)
				env.exec(t, `document.getElementById("lock-password").value = "browser"`)
				arrive(t, h)
				if got := eval[string](t, env, `document.getElementById("lock-password").value`); got != "browser" {
					t.Errorf("the password field holds %q, want what was typed", got)
				}
				env.unlock(t)
			})
		}
		for _, p := range env.takeProblems() {
			if !strings.Contains(p, "status of 423 (Locked)") {
				t.Errorf("browser problem: %s", p)
			}
		}
	})

	t.Run("a page notices that its session is locked", func(t *testing.T) {
		const locked = `!document.getElementById("bp-lock-overlay").hidden`
		// open also notes what the page sends, and when it asks whether the session is locked.
		open := func(t *testing.T, path string) {
			t.Helper()
			env.openLive(t, path)
			env.exec(t, `(() => {
				const bp = window.__bp = { asked: [], told: 0, sent: [] };
				// A page without an event stream also asks from time to time while it is visible.
				Object.defineProperty(document, "hidden", { configurable: true, get: () => true });
				const send = window.fetch;
				window.fetch = async (url, init) => {
					const path = new URL(url, location).pathname;
					bp.sent.push(path);
					if (path === "/home/badge") bp.asked.push(performance.now());
					const res = await send(url, init);
					if (path === "/home/badge") setTimeout(() => bp.told++);
					return res;
				};
			})()`)
		}

		other := env.newTab(t)
		plan, err := env.st.CreateRack(ctx, store.Rack{SiteID: 1, Name: "Plan", UHeight: 12, Mode: "blueprint"})
		if err != nil {
			t.Fatal(err)
		}
		planPath := fmt.Sprintf("/racks/%d", plan.ID) // has no event stream

		t.Run("in another tab", func(t *testing.T) {
			open(t, "/racks/1")
			other.openLive(t, "/racks/1")
			other.lock(t)
			env.waitJS(t, locked, "lock screen in the first tab")
			if got := eval[string](t, env, `document.querySelector("#bp-lock-overlay [data-lock-subtitle]").textContent`); got != "Locked" {
				t.Errorf("the lock screen says %q; nobody was idle", got)
			}
			other.unlock(t)
			env.waitJS(t, `!(`+locked+`) && `+pageLive, "first tab open again")

			// The tab that locked the session opens as well when it's unlocked elsewhere, also on the lock page.
			other.lock(t)
			env.waitJS(t, locked, "lock screen in the first tab")
			env.unlock(t)
			other.waitJS(t, `!(`+locked+`)`, "second tab open again")
			env.lock(t)
			other.waitJS(t, locked, "lock screen in the second tab")
			other.open(t, "/racks/1")
			if path := eval[string](t, other, `location.pathname`); path != "/lock" {
				t.Fatalf("a locked session opened %s", path)
			}
			other.unlockPage(t)
			env.waitJS(t, `!(`+locked+`) && `+pageLive, "first tab open again after the lock page")
			env.lock(t)
			other.waitJS(t, locked, "lock screen in the second tab")
			other.open(t, "/racks/1")
			env.unlock(t)
			other.waitJS(t, `location.pathname === "/racks/1"`, "page behind the lock page after unlocking in the first tab")
		})

		t.Run("on a page without an event stream", func(t *testing.T) {
			open(t, planPath)
			if eval[bool](t, env, `Boolean(document.querySelector("[data-sse-url]"))`) {
				t.Fatal("this page has an event stream")
			}
			other.openLive(t, "/racks/1")
			other.lock(t)
			env.waitJS(t, locked, "lock screen in the first tab")
			other.unlock(t)
			env.waitJS(t, `!(`+locked+`)`, "first tab open again")

			// Nobody tells about this lock.
			env.lockUnnoticed(t)
			env.exec(t, `(() => {
				Object.defineProperty(document, "hidden", { get: () => false });
				document.dispatchEvent(new Event("visibilitychange"));
			})()`)
			env.waitJS(t, locked, "lock screen when the tab is shown again")
			env.unlock(t)
			open(t, planPath)
			env.lockUnnoticed(t)
			env.exec(t, `window.dispatchEvent(new PageTransitionEvent("pageshow", { persisted: true }))`)
			env.waitJS(t, locked, "lock screen when the browser takes the page out of its cache")
			env.unlock(t)

			// The browser may take this page out of its cache.
			env.openLive(t, "/racks/1")
			env.lock(t)
			env.exec(t, `setTimeout(() => history.back())`)
			env.waitJS(t, `location.pathname === "/lock" || (location.pathname === "`+planPath+`" && `+locked+`)`, "lock screen after going back")
			env.openLive(t, planPath)
		})

		t.Run("when a PNG of a rack is refused", func(t *testing.T) {
			const png = `document.querySelector("#inspector-panel [data-picture-png]")`
			open(t, planPath)
			env.exec(t, `document.querySelector('button[hx-get*="/settings/inspector"]').click()`)
			env.waitJS(t, png, "the button for a PNG")
			env.lockUnnoticed(t)
			env.exec(t, png+`.click()`)
			env.waitJS(t, locked, "lock screen")
			env.waitJS(t, `!`+png+`.disabled`, "the end of the request")
			if got := eval[string](t, env, `document.getElementById("bp-toast")?.textContent ?? ""`); got != "" {
				t.Errorf("the page also says %q", got)
			}
			env.unlock(t)
		})

		t.Run("again before the answer to the last unlock", func(t *testing.T) {
			open(t, planPath)
			other.openLive(t, planPath)
			other.lock(t)
			env.waitJS(t, locked, "lock screen in the first tab")
			env.exec(t, `window.__bp.told = 0`)
			h := env.hold("/home/badge")
			other.unlock(t)
			h.decided(t, http.StatusOK)
			other.lock(t)
			env.waitJS(t, `window.__bp.told === 1`, "page asked again after the second lock")
			close(h.release)
			env.waitJS(t, `window.__bp.told === 2`, "late answer")
			if !eval[bool](t, env, locked) {
				t.Error("the page opened in a locked session")
			}
			env.unlock(t)
		})

		t.Run("not because of an answer from before the unlock", func(t *testing.T) {
			other.run(t, chromedp.Navigate("about:blank")) // only the first tab asks
			open(t, planPath)
			env.lock(t)
			h := env.hold("/home/badge")
			env.exec(t, `new BroadcastChannel("bp-session").postMessage("open")`)
			h.decided(t, http.StatusLocked)
			env.unlock(t)
			env.exec(t, `window.__bp.told = 0`)
			close(h.release)
			env.waitJS(t, `window.__bp.told === 2 || `+locked, "late answer, and page asked again")
			if eval[bool](t, env, locked) {
				t.Error("the lock screen is back")
			}
		})

		t.Run("not while another tab is in use", func(t *testing.T) {
			for _, e := range []*browserEnv{env, other} {
				e.openLive(t, "/racks/1")
				e.exec(t, `(() => {
					const now = Date.now;
					window.__at = (minutes) => {
						Date.now = () => now() + minutes * 60000;
						document.dispatchEvent(new Event("visibilitychange"));
					};
					Object.defineProperty(document, "hidden", { get: () => false });
				})()`)
			}
			env.exec(t, `(() => {
				window.__news = [];
				new BroadcastChannel("bp-session").onmessage = (e) => window.__news.push(e.data);
				window.__at(10);
			})()`)
			other.exec(t, `(() => {
				window.dispatchEvent(new PointerEvent("pointerdown"));
				window.__at(2);
			})()`)
			env.waitJS(t, `window.__news.includes("open")`, "news of the activity in the other tab")
			env.exec(t, `window.__at(20)`)
			if eval[bool](t, env, locked) {
				t.Error("locked 10 minutes after the last activity, want 15")
			}
			letIdle(t, env.dbPath, 20*time.Minute)
			env.exec(t, `window.__at(26)`)
			env.waitJS(t, locked, "lock screen after 15 minutes")
			env.unlock(t)
		})

		t.Run("when only the event stream ends", func(t *testing.T) {
			open(t, "/racks/1")
			env.lockUnnoticed(t)
			env.broker.Publish("session-revoked:1", "")
			env.waitJS(t, locked, "lock screen")
			env.unlock(t)
		})

		t.Run("not when the server is gone for a while", func(t *testing.T) {
			open(t, "/racks/1")
			env.setDown(true)
			defer env.setDown(false)
			env.ts.CloseClientConnections()
			env.waitJS(t, `window.__bp.asked.length >= 2`, "page asked with each new try")
			if gap := eval[float64](t, env, `Math.min(...window.__bp.asked.slice(1).map((at, i) => at - window.__bp.asked[i]))`); gap < 1000 {
				t.Errorf("asked again after %.0f ms", gap)
			}
			if eval[bool](t, env, locked) {
				t.Error("lock screen without an answer from the server")
			}
			env.setDown(false)
			env.waitJS(t, pageLive, "reconnected")
			if eval[bool](t, env, locked) {
				t.Error("lock screen after a restart")
			}
			if path := eval[string](t, env, `location.pathname`); path != "/racks/1" {
				t.Errorf("a restart led to %s", path)
			}
		})

		// drag drops one part of the rack on another.
		const drag = `const drag = (from, to) => {
			const dataTransfer = new DataTransfer();
			from.dispatchEvent(new DragEvent("dragstart", { bubbles: true, dataTransfer }));
			to.dispatchEvent(new DragEvent("drop", { bubbles: true, cancelable: true, dataTransfer }));
			from.dispatchEvent(new DragEvent("dragend", { bubbles: true, dataTransfer }));
		};
		const rack = document.getElementById("rack-elevations-live");
		const units = [...rack.querySelectorAll("[data-drag-device-id]")];
		const free = [...rack.querySelectorAll('[data-drop-u][data-drop-face="front"]')];`
		const patch = `document.querySelector("[data-toggle-patch-mode]").click();
		const ports = [...document.querySelectorAll('#rack-elevations-live button[data-port-id][data-port-side="front"]')]
			.filter((b) => JSON.parse(b.dataset.portMeta).kind === "RJ45");
		const free = ports.filter((b) => !b.classList.contains("port-cabled"));`
		networks, err := env.st.ListNetworks(ctx)
		if err != nil || len(networks) == 0 {
			t.Fatalf("list networks: %v", err)
		}
		for _, tc := range []struct{ name, page, js, path string }{
			{"placing a device", "/racks/1", drag + `drag(document.querySelector('[data-drag-template-id][data-u-height="1"]'), free[0]);`, "/devices/from-template"},
			{"moving a device", "/racks/1", drag + `drag(units.find((u) => u.dataset.uHeight === "1"), free[0]);`, "/move"},
			{"swapping devices", "/racks/1", drag + `drag(units[0], units.find((u) => u.dataset.dragDeviceId !== units[0].dataset.dragDeviceId));`, "/move"},
			{"adding a cable", "/racks/1", patch + `free[0].click(); free[1].click();`, "/cables"},
			{"moving a cable", "/racks/1", patch + `ports.find((b) => b.classList.contains("port-cabled")).click(); free[0].click();`, "/update"},
			{"the next free address", fmt.Sprintf("/ipam?network=%d", networks[0].ID), `document.querySelector("[data-next-free-ip]").click();`, "/next-ip"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				open(t, tc.page)
				env.lockUnnoticed(t)
				if eval[bool](t, env, locked) {
					t.Fatal("something else opened the lock screen")
				}
				env.exec(t, `(() => { `+tc.js+` })()`)
				env.waitJS(t, locked, "lock screen after "+tc.name)
				if sent := eval[[]string](t, env, `window.__bp.sent`); len(sent) != 2 || !strings.HasSuffix(sent[0], tc.path) || sent[1] != "/home/badge" {
					t.Errorf("the page sent %q, want %s and one question", sent, tc.path)
				}
				if msg := eval[string](t, env, `document.getElementById("bp-toast")?.textContent || ""`); msg != "" {
					t.Errorf("the page also says %q", msg)
				}
				env.unlock(t)
			})
		}

		t.Run("unlocking waits for the lock", func(t *testing.T) {
			open(t, "/racks/1")
			h := env.hold("/account/lock")
			env.lock(t)
			env.exec(t, `(() => {
				const form = document.querySelector('#bp-lock-overlay form[data-lock-form="password"]');
				for (const password of ["a typo", "browserpass123"]) {
					form.querySelector('input[name="credential"]').value = password;
					form.requestSubmit();
				}
			})()`)
			time.Sleep(300 * time.Millisecond)
			if sent := eval[[]string](t, env, `window.__bp.sent`); len(sent) != 1 {
				t.Errorf("sent %q before the server answered the lock", sent)
			}
			close(h.release)
			env.waitJS(t, `!(`+locked+`)`, "unlocked")
			if n := eval[int](t, env, `window.__bp.sent.filter((path) => path === "/account/unlock").length`); n != 1 {
				t.Errorf("sent %d passwords, want only the last", n)
			}
		})

		// idle has the page look at the clock 20 minutes later.
		const idle = `(() => {
			const now = Date.now;
			Date.now = () => now() + 20 * 60000;
			Object.defineProperty(document, "hidden", { configurable: true, get: () => false });
			document.dispatchEvent(new Event("visibilitychange"));
			Object.defineProperty(document, "hidden", { configurable: true, get: () => true });
		})()`
		const subtitle = `document.querySelector("#bp-lock-overlay [data-lock-subtitle]").textContent`
		// idleLocks counts the idle locks in the audit log.
		idleLocks := func(t *testing.T) int {
			t.Helper()
			entries, err := env.st.ListAudit(ctx, 1000)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, e := range entries {
				if e.Action == "lock_session" && e.Detail == "idle" {
					n++
				}
			}
			return n
		}
		setIdleLock := func(t *testing.T, minutes string) {
			t.Helper()
			other.openLive(t, "/account")
			other.exec(t, `(() => {
				const select = document.getElementById("idle-lock-select");
				select.value = "`+minutes+`";
				select.form.requestSubmit();
			})()`)
			other.waitJS(t, `location.search.startsWith("?ok=") && document.getElementById("idle-lock-select").value === "`+minutes+`" && `+pageLive, "idle lock changed")
		}
		for _, tc := range []struct {
			name   string
			notice func(t *testing.T)
		}{
			{"the page looks at the clock", func(t *testing.T) { env.exec(t, idle) }},
			{"the event stream ends", func(t *testing.T) { env.broker.Publish("session-revoked:1", "") }},
		} {
			t.Run("an idle session, "+tc.name, func(t *testing.T) {
				open(t, "/racks/1")
				other.openLive(t, "/racks/1")
				before := idleLocks(t)
				letIdle(t, env.dbPath, 20*time.Minute)
				tc.notice(t)
				env.waitJS(t, locked, "lock screen in the first tab")
				other.waitJS(t, locked, "lock screen in the second tab")
				says := eval[string](t, env, subtitle) + ", " + eval[string](t, other, subtitle)
				if !strings.Contains(says, "Locked after 15 minutes") {
					t.Errorf("the lock screens say %q", says)
				}
				time.Sleep(200 * time.Millisecond)
				if n := idleLocks(t) - before; n != 1 {
					t.Errorf("the audit log has the idle lock %d times, want 1", n)
				}
				env.unlock(t)
				other.waitJS(t, `!(`+locked+`)`, "second tab open again")
			})
		}

		t.Run("an answer that is older than an unlock elsewhere", func(t *testing.T) {
			open(t, "/racks/1")
			letIdle(t, env.dbPath, 20*time.Minute)
			h := env.hold("/home/badge")
			env.exec(t, idle)
			h.decided(t, http.StatusLocked)
			other.open(t, "/racks/1")
			other.unlockPage(t)
			env.exec(t, `window.__bp.told = 0`)
			close(h.release)
			env.waitJS(t, `window.__bp.told >= 2 || `+locked, "late answer, and page asked again")
			if eval[bool](t, env, locked) || eval[bool](t, other, locked) {
				t.Error("the session is locked again")
			}
		})

		t.Run("a refresh of the monitors doesn't count as activity", func(t *testing.T) {
			open(t, "/probes")
			letIdle(t, env.dbPath, 10*time.Minute)
			env.broker.Publish("alerts", "")
			env.waitJS(t, `window.__bp.sent.includes("/probes")`, "problems fetched again")
			env.waitJS(t, `window.__bp.told >= 1`, "count on the Home entry")
			sess, err := env.st.GetSession(ctx, env.sessionToken(t))
			if err != nil {
				t.Fatal(err)
			}
			if ago := time.Since(sess.LastActivityAt); ago < 9*time.Minute {
				t.Errorf("the last activity is %s ago, want 10 minutes", ago)
			}
		})

		t.Run("unlocked elsewhere before the lock is answered", func(t *testing.T) {
			open(t, "/racks/1")
			h := env.hold("/account/lock")
			env.lock(t)
			h.decided(t, http.StatusOK)
			other.open(t, "/racks/1")
			other.unlockPage(t)
			close(h.release)
			env.waitJS(t, `!(`+locked+`)`, "first tab open again")
		})

		t.Run("not after the idle lock is turned off", func(t *testing.T) {
			open(t, "/racks/1")
			setIdleLock(t, "0")
			before := idleLocks(t)
			letIdle(t, env.dbPath, 20*time.Minute)
			env.exec(t, idle)
			env.waitJS(t, `window.__bp.told === 1`, "page asked first")
			env.exec(t, idle) // the page knows by now, so it doesn't ask again
			other.open(t, "/racks/1")
			if path := eval[string](t, other, `location.pathname`); path != "/racks/1" || eval[bool](t, env, locked) || idleLocks(t) != before {
				t.Errorf("a tab from before the change locked the session; the other one shows %s", path)
			}
			if sent := eval[[]string](t, env, `window.__bp.sent`); len(sent) != 1 {
				t.Errorf("the page sent %q, want one question", sent)
			}
		})

		t.Run("after the idle lock is turned on", func(t *testing.T) {
			open(t, "/racks/1")
			if got := eval[string](t, env, `document.body.dataset.idleLockMins`); got != "0" {
				t.Fatalf("the idle lock is %q, want off", got)
			}
			setIdleLock(t, "15")
			env.exec(t, `window.dispatchEvent(new PointerEvent("pointerdown"))`)
			env.exec(t, idle)
			env.waitJS(t, `window.__bp.sent.includes("/account/activity")`, "page says that it is in use")
			letIdle(t, env.dbPath, 20*time.Minute)
			env.broker.Publish("session-revoked:1", "")
			env.waitJS(t, locked, "lock screen")
			if got := eval[string](t, env, subtitle); got != "Locked after 15 minutes" {
				t.Errorf("the lock screen says %q", got)
			}
			env.unlock(t)
		})

		t.Run("a lock that arrives after the question", func(t *testing.T) {
			open(t, planPath)
			other.run(t, chromedp.Navigate("about:blank"))
			lock := env.holdBack("/account/lock", true)
			env.lock(t)
			h := env.hold("/home/badge")
			env.exec(t, `new BroadcastChannel("bp-session").postMessage("open")`)
			h.decided(t, http.StatusOK)
			env.exec(t, `(() => {
				window.__news = [];
				new BroadcastChannel("bp-session").onmessage = (e) => window.__news.push(e.data);
			})()`)
			close(lock.release)
			env.waitJS(t, `window.__news.includes("locked")`, "answer to the lock")
			close(h.release)
			env.waitJS(t, `window.__bp.told === 2`, "late answer, and page asked again after the lock")
			if !eval[bool](t, env, locked) {
				t.Error("the page opened in a locked session")
			}
			env.unlock(t)
		})

		t.Run("an idle lock that arrives after an unlock elsewhere", func(t *testing.T) {
			open(t, "/racks/1")
			other.run(t, chromedp.Navigate("about:blank"))
			letIdle(t, env.dbPath, 20*time.Minute)
			lock := env.holdBack("/account/lock", true)
			env.exec(t, idle)
			env.waitJS(t, locked, "lock screen after 20 minutes")
			if _, err := env.st.UnlockSession(ctx, env.sessionToken(t), "password", "browserpass123"); err != nil {
				t.Fatal(err)
			}
			h := env.hold("/home/badge")
			env.exec(t, `window.__bp.told = 0`)
			env.exec(t, `(() => {
				window.__news = [];
				const news = new BroadcastChannel("bp-session");
				news.onmessage = (e) => window.__news.push(e.data);
				news.postMessage("open");
			})()`)
			h.decided(t, http.StatusOK)
			close(lock.release)
			env.waitJS(t, `window.__news.includes("locked")`, "answer to the lock")
			close(h.release)
			env.waitJS(t, `window.__bp.told === 2`, "late answer, and page asked again after the lock")
			if !eval[bool](t, env, locked) {
				t.Error("the page opened in a locked session")
			}
			env.unlock(t)
		})

		t.Run("an idle lock while the server is gone", func(t *testing.T) {
			other.openLive(t, "/racks/1")
			open(t, "/racks/1")
			env.setDown(true)
			env.exec(t, idle)
			env.waitJS(t, locked, "lock screen after 20 minutes")
			if got := eval[string](t, env, subtitle); got != "Locked after 15 minutes" {
				t.Errorf("the lock screen says %q", got)
			}
			env.setDown(false)
			other.openLive(t, "/racks/1") // the only news is that the session is open
			env.waitJS(t, `!(`+locked+`)`, "first tab open again")
		})

		t.Run("a lock that arrives after unlocking", func(t *testing.T) {
			open(t, planPath)
			h := env.holdBack("/account/lock", true)
			env.lock(t)
			// The server doesn't know of the lock yet, so another tab can't open this one.
			other.openLive(t, "/racks/1")
			env.waitJS(t, `window.__bp.told === 1`, "page asked because of the other tab")
			if !eval[bool](t, env, locked) {
				t.Error("the page opened without a password")
			}
			env.unlock(t) // doesn't wait for ever
			close(h.release)
			env.waitJS(t, locked, "lock screen for the late lock")
			env.unlock(t)
		})

		for _, p := range env.takeProblems() {
			if !strings.Contains(p, "status of 423 (Locked)") && !strings.Contains(p, "net::ERR_") {
				t.Errorf("browser problem: %s", p)
			}
		}
	})

	t.Run("a page notices that its session has ended", func(t *testing.T) {
		const signIn = `location.pathname === "/login" && document.documentElement.dataset.bpReady === "1"`
		const signOut = `document.querySelector('nav form[action="/logout"]').requestSubmit()`
		const newPassword = `(() => {
			const form = document.querySelector('form[action="/account/password"]');
			for (const input of form.querySelectorAll("input")) input.value = "browserpass123";
			form.requestSubmit();
		})()`
		other := env.newTab(t)
		plan, err := env.st.CreateRack(ctx, store.Rack{SiteID: 1, Name: "Next plan", UHeight: 12, Mode: "blueprint"})
		if err != nil {
			t.Fatal(err)
		}
		planPath := fmt.Sprintf("/racks/%d", plan.ID) // has no event stream

		for _, tc := range []struct{ name, path string }{{"a rack", "/racks/1"}, {"a page without an event stream", planPath}} {
			t.Run("signed out in another tab, "+tc.name, func(t *testing.T) {
				env.openLive(t, tc.path)
				env.exec(t, `Object.defineProperty(document, "hidden", { get: () => true })`) // no question without news
				other.openLive(t, "/account")
				other.exec(t, signOut)
				env.waitJS(t, signIn, "sign-in page")
				other.waitJS(t, signIn, "sign-in page in the other tab")
				env.signIn(t, other)
			})
		}
		t.Run("signed out in another tab, lock screen", func(t *testing.T) {
			env.openLive(t, "/racks/1")
			other.openLive(t, "/racks/1")
			other.lock(t)
			env.waitJS(t, `!document.getElementById("bp-lock-overlay").hidden`, "lock screen in the first tab")
			other.exec(t, `document.querySelector('#bp-lock-overlay form[action="/logout"]').requestSubmit()`)
			env.waitJS(t, signIn, "sign-in page")
			other.waitJS(t, signIn, "sign-in page in the other tab")
			env.signIn(t, other)
		})
		t.Run("signed out in another tab, lock page", func(t *testing.T) {
			other.openLive(t, "/racks/1")
			other.lock(t)
			env.waitJS(t, `!document.getElementById("bp-lock-overlay").hidden`, "lock screen in the first tab") // so the server knows
			env.open(t, "/racks/1")
			if path := eval[string](t, env, `location.pathname`); path != "/lock" {
				t.Fatalf("a locked session opened %s", path)
			}
			other.exec(t, `document.querySelector('#bp-lock-overlay form[action="/logout"]').requestSubmit()`)
			env.waitJS(t, signIn, "sign-in page")
			other.waitJS(t, signIn, "sign-in page in the other tab")
			env.signIn(t, other)
		})

		t.Run("signed out here, and back again", func(t *testing.T) {
			other.run(t, chromedp.Navigate("about:blank")) // from here on only one tab asks
			env.openLive(t, "/racks/1")
			env.exec(t, signOut)
			env.waitJS(t, signIn, "sign-in page")
			start := time.Now()
			env.exec(t, `setTimeout(() => history.back())`)
			env.waitJS(t, `!(`+signIn+`)`, "page from before")
			env.waitJS(t, signIn, "sign-in page again")
			if d := time.Since(start); d > 15*time.Second {
				t.Errorf("the page stayed for %s", d)
			}
			env.signIn(t)
		})

		t.Run("when only the event stream ends", func(t *testing.T) {
			env.openLive(t, "/racks/1")
			env.endUnnoticed(t)
			env.broker.Publish("session-revoked:1", "")
			env.waitJS(t, signIn, "sign-in page")
			env.signIn(t)
		})

		t.Run("without an event stream and without news", func(t *testing.T) {
			script, err := chromedp.Call(env.ctx, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{Source: `{
				Object.defineProperty(document, "hidden", { get: () => false });
				const every = window.setInterval;
				window.setInterval = (run, ms, ...args) => every(run, ms === 25000 ? 250 : ms, ...args);
			}`})
			if err != nil {
				t.Fatal(err)
			}
			env.openLive(t, planPath)
			if _, err := chromedp.Call(env.ctx, page.RemoveScriptToEvaluateOnNewDocument, page.RemoveScriptToEvaluateOnNewDocumentParams(script)); err != nil {
				t.Fatal(err)
			}
			env.endUnnoticed(t)
			env.waitJS(t, signIn, "sign-in page")
			env.signIn(t)
		})

		for _, tc := range []struct{ name, js string }{
			{"entering the password", `(() => {
				const form = document.querySelector('#bp-lock-overlay form[data-lock-form="password"]');
				form.querySelector('input[name="credential"]').value = "browserpass123";
				form.requestSubmit();
			})()`},
			{"locking", `document.querySelector("[data-bp-lock-now]").click()`},
			{"placing a device", `(() => {
				const rack = document.getElementById("rack-elevations-live");
				const dataTransfer = new DataTransfer();
				document.querySelector('[data-drag-template-id][data-u-height="1"]').dispatchEvent(new DragEvent("dragstart", { bubbles: true, dataTransfer }));
				rack.querySelector('[data-drop-u][data-drop-face="front"]').dispatchEvent(new DragEvent("drop", { bubbles: true, cancelable: true, dataTransfer }));
			})()`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env.openLive(t, "/racks/1")
				if tc.name == "entering the password" {
					env.lock(t)
				}
				env.endUnnoticed(t)
				h := env.hold("/home/badge")
				env.exec(t, tc.js)
				h.decided(t, http.StatusUnauthorized)
				if msg := eval[string](t, env, `[...document.querySelectorAll("#bp-toast, #bp-lock-overlay [data-lock-error]")].map((el) => el.textContent.trim()).join("")`); msg != "" {
					t.Errorf("the page says %q", msg)
				}
				close(h.release)
				env.waitJS(t, signIn, "sign-in page")
				env.signIn(t)
			})
		}

		t.Run("not when another tab changes the password", func(t *testing.T) {
			// The first answer still belongs to the old cookie. The page asks again once the new one is there.
			env.openLive(t, "/racks/1")
			env.exec(t, `(() => {
				const bp = window.__bp = { told: [], refused: 0 };
				document.addEventListener("htmx:response:error", () => setTimeout(() => bp.refused++));
				const newCookie = new Promise((done) => bp.newCookie = done);
				const send = window.fetch;
				window.fetch = async (url, init) => {
					const question = new URL(url, location).pathname === "/home/badge";
					if (question && bp.told.length) await newCookie;
					const res = await send(url, init);
					if (question) setTimeout(() => bp.told.push(res.status));
					return res;
				};
			})()`)
			other.openLive(t, "/account")
			h := env.hold("/account/password")
			other.exec(t, newPassword)
			h.decided(t, http.StatusSeeOther)
			env.waitJS(t, `window.__bp.told.length === 1`, "answer for the old cookie")
			env.exec(t, `window.htmx.trigger(document.querySelector('#rack-elevations-live button[data-port-id][id^="rk-front-port-"]'), "click")`)
			env.waitJS(t, `window.__bp.refused === 1`, "htmx request with the old cookie")
			close(h.release)
			other.waitJS(t, `location.search.startsWith("?ok=")`, "password changed")
			env.exec(t, `window.__bp.newCookie()`)
			env.waitJS(t, `window.__bp.told.length >= 2 && `+pageLive, "page live again")
			if told := eval[[]int](t, env, `window.__bp.told`); told[0] != http.StatusUnauthorized || told[1] != http.StatusOK {
				t.Errorf("the server answered %d, want 401 and then 200", told)
			}
		})

		t.Run("not while the next page is on its way", func(t *testing.T) {
			// The page closes its event stream when it leaves, and opens it again after a second.
			other.run(t, chromedp.Navigate("about:blank"))
			env.openLive(t, "/account")
			h := env.hold("/account/password")
			asked := env.hold("/home/badge")
			env.exec(t, newPassword)
			h.decided(t, http.StatusSeeOther)
			for range 2 {
				asked.decided(t, http.StatusUnauthorized)
				next := env.hold("/home/badge")
				close(asked.release)
				asked = next
			}
			asked.decided(t, http.StatusUnauthorized) // two answers were not enough to leave
			close(asked.release)
			close(h.release)
			env.waitJS(t, `location.pathname === "/account" && location.search.startsWith("?ok=")`, "answer to the form")
		})

		t.Run("on a server with new data", func(t *testing.T) {
			env.openLive(t, "/racks/1")
			st, err := store.Open(ctx, filepath.Join(t.TempDir(), "new.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			env.replace(New(config.Config{SessionTTL: time.Hour}, st, env.ints, nil, env.broker, slog.New(slog.DiscardHandler), "0.0.0-browser").Handler())
			defer env.replace(nil)
			env.ts.CloseClientConnections()
			env.waitJS(t, `location.pathname === "/setup" && document.documentElement.dataset.bpReady === "1"`, "setup page")
		})

		for _, p := range env.takeProblems() {
			if !strings.Contains(p, "status of 401 (Unauthorized)") && !strings.Contains(p, "status of 423 (Locked)") &&
				!strings.Contains(p, "net::ERR_") && !strings.Contains(p, "EventSource's response has a MIME type") {
				t.Errorf("browser problem: %s", p)
			}
		}
	})

	t.Run("2FA for machines asks for a code first", func(t *testing.T) {
		code := env.require2FA(t, "browserpass123")
		env.open(t, "/")
		env.exec(t, `document.querySelector("#add-machine form button").click()`)
		env.waitJS(t, `!document.getElementById("bp-confirm-modal").hidden`, "dialog before a line is made")
		env.exec(t, `document.getElementById("bp-confirm-cancel-btn").click()`)
		env.waitJS(t, `document.getElementById("bp-confirm-modal").hidden`, "dialog closed")
		if eval[bool](t, env, `Boolean(document.querySelector("[data-join-line]"))`) {
			t.Error("a line without a 2FA code")
		}
		click := `document.querySelector('[data-machine="attic"] [role="switch"]').click()`
		saved := func() bool {
			h, err := env.st.GetManagedHost(ctx, attic.ID)
			if err != nil {
				t.Fatal(err)
			}
			return h.AutoUpdateSince != nil
		}
		env.exec(t, click)
		env.waitJS(t, `!document.getElementById("bp-confirm-modal").hidden && document.activeElement?.id === "bp-confirm-totp-input"`, "dialog asking for a code")
		env.exec(t, `document.getElementById("bp-confirm-cancel-btn").click()`)
		env.waitJS(t, `document.getElementById("bp-confirm-modal").hidden`, "dialog closed")
		if saved() {
			t.Fatal("a cancelled dialog still turned nightly updates on")
		}
		env.exec(t, click)
		env.waitJS(t, `!document.getElementById("bp-confirm-modal").hidden`, "dialog again")
		env.run(t, chromedp.KeyEvent(code+kb.Enter))
		env.waitJS(t, `document.querySelector('[data-machine="attic"] [role="switch"]').getAttribute("aria-checked") === "true"`, "switch on after the code")
		// Turning it off takes away access, so it needs no code.
		env.exec(t, click)
		env.waitJS(t, `document.querySelector('[data-machine="attic"] [role="switch"]').getAttribute("aria-checked") === "false"`, "switch off without a code")
		if saved() {
			t.Error("nightly updates are still on")
		}
		// The buttons of a virtual machine follow the same switch.
		env.open(t, fmt.Sprintf("/machines/%d", attic.ID))
		env.exec(t, `document.querySelector("[data-machine-guest] button").click()`)
		env.waitJS(t, `!document.getElementById("bp-confirm-modal").hidden && document.activeElement?.id === "bp-confirm-totp-input"`, "dialog asking for a code before a virtual machine is turned on")
		env.exec(t, `document.getElementById("bp-confirm-cancel-btn").click()`)
		// So do those of an outlet and a switch, down to the one that otherwise takes a single click.
		devs, err := env.st.ListRackDevices(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		env.open(t, "/racks/1")
		for name, action := range map[string]string{"pdu-01": "outlets/10/power-cycle", "sw-core-24": "locate"} {
			dev := devs[slices.IndexFunc(devs, func(d store.Device) bool { return d.Name == name })]
			env.exec(t, fmt.Sprintf(`document.querySelector('#rack-elevations-live [hx-get^="/racks/1/devices/%d/inspector"]').click()`, dev.ID))
			button := fmt.Sprintf(`#inspector-panel form[hx-post="/actions/devices/%d/%s"] button`, dev.ID, action)
			env.waitJS(t, fmt.Sprintf("Boolean(document.querySelector(%q))", button), "buttons of "+name)
			env.exec(t, fmt.Sprintf("document.querySelector(%q).click()", button))
			env.waitJS(t, `!document.getElementById("bp-confirm-modal").hidden && document.activeElement?.id === "bp-confirm-totp-input"`, "dialog asking for a code before "+action)
			env.exec(t, `document.getElementById("bp-confirm-cancel-btn").click()`)
			env.waitJS(t, `document.getElementById("bp-confirm-modal").hidden`, "dialog closed")
		}
	})

	t.Run("refresh checks the machines without asking for a code", func(t *testing.T) {
		env.open(t, "/")
		env.exec(t, `(() => {
			window.__bp = { swaps: 0, button: document.querySelector(".refresh") };
			document.addEventListener("htmx:after:swap", (e) => { if (e.target?.id === "home-live") window.__bp.swaps++; });
			window.__bp.button.focus();
			window.__bp.button.click();
		})()`)
		env.waitJS(t, `window.__bp.swaps >= 1 && document.querySelector('.refresh[aria-busy="false"]')`, "page after the checks")
		if !eval[bool](t, env, `document.activeElement === window.__bp.button && document.getElementById("bp-confirm-modal").hidden`) {
			t.Error("the button lost the focus, or asked for something")
		}
		jobs, err := env.st.ListFleetJobs(ctx, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		checked := map[string]bool{}
		for _, j := range jobs {
			if j.Kind == "status" && j.Actor == "browseradmin" {
				checked[j.HostName] = true
			}
		}
		if !checked["studio"] || !checked["attic"] {
			t.Errorf("checked %v, want studio and attic", checked)
		}
	})

	t.Run("graceful shutdown with an open SSE stream", func(t *testing.T) {
		env.open(t, "/racks/1")
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		start := time.Now()
		env.broker.Close() // as main does: end SSE streams before Shutdown
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := env.ts.Config.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("shutdown: %v", err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("shutdown with open SSE took %s, want < 2s", d)
		}
	})
}
