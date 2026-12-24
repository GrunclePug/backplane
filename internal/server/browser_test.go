//go:build browser

// Headless Chromium tests for the htmx 4 front end, run with `make test-browser`.
// They drive an in-process server (httptest + a temporary SQLite file) through
// chromedp in an isolated, display-less browser profile.

package server

import (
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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/log"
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
	broker *events.Broker
	dialer *browserDialer
	ints   *integrations.Manager

	ctx context.Context

	mu       sync.Mutex
	problems []string
	held     map[string]*heldAnswer // by path
}

// heldAnswer is an answer the server has decided on but not sent yet.
type heldAnswer struct {
	status  chan int
	release chan struct{}
}

// hold keeps back the next answer to a path until its release is closed, as a slow connection would.
func (e *browserEnv) hold(path string) *heldAnswer {
	h := &heldAnswer{status: make(chan int, 1), release: make(chan struct{})}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.held[path] = h
	return h
}

func (e *browserEnv) serveHeld(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		h := e.held[r.URL.Path]
		delete(e.held, r.URL.Path)
		e.mu.Unlock()
		if h == nil {
			next.ServeHTTP(w, r)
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

	env := &browserEnv{st: st, broker: broker, dialer: dialer, ints: intMgr, held: map[string]*heldAnswer{}}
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
			{"/", `#add-machine button`, "home-live"},
			{fmt.Sprintf("/machines/%d?tab=settings", studio.ID), `form[action$="/join"] button`, "fleet-host-inspector"},
		} {
			env.open(t, c.page)
			env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
			env.exec(t, fmt.Sprintf(`(() => {
				window.__bp = { swaps: 0, copied: "" };
				document.addEventListener("htmx:after:swap", (e) => { if (e.target?.id === %q) window.__bp.swaps++; });
				Object.defineProperty(navigator, "clipboard", { value: { writeText: (text) => { window.__bp.copied = text; return Promise.resolve(); } } });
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

	t.Run("the connect form asks only what the chosen kind needs", func(t *testing.T) {
		const snmp = "snmp_version snmp_auth_proto snmp_priv_proto snmp_priv_password"
		env.open(t, "/integrations")
		for kind, want := range map[string]string{
			"unifi":   "kind name base_url api_key local_username local_password",
			"proxmox": "kind name base_url username api_key",
			"snmp":    "kind name base_url username api_key " + snmp,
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

	t.Run("pages load without console or CSP errors and fit the window", func(t *testing.T) {
		for _, p := range []string{"/racks", "/racks/1?face=rear", "/racks/1?face=split", "/dashboards", "/dashboards/1", "/probes", "/ipam", "/clients", "/integrations", "/templates", "/backups", "/audit", "/account", "/settings", fmt.Sprintf("/machines/%d", studio.ID), "/"} {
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
			env.open(t, "/racks/1")
			env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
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
		lockElsewhere := func(t *testing.T) {
			t.Helper()
			env.exec(t, `fetch("/account/lock", { method: "POST", headers: { Accept: "application/json" } })`)
			env.waitJS(t, `window.__bp.answered["/account/lock"]`, "session locked in another tab")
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
				lockElsewhere(t)
				h := env.hold(tc.path)
				env.exec(t, tc.send)
				select {
				case code := <-h.status:
					if code != http.StatusLocked {
						t.Fatalf("a locked session answered %d", code)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("no request for %s", tc.path)
				}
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
				lockElsewhere(t)
				arrive(t, h)
				env.waitJS(t, locked, "lock screen for a locked session")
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
				lockElsewhere(t)
				if eval[bool](t, env, locked) {
					t.Fatal("something else opened the lock screen")
				}
				env.exec(t, tc.send)
				env.waitJS(t, `window.__bp.refused === 1`, "refusal")
				if !eval[bool](t, env, locked) {
					t.Fatal("no lock screen for a locked session")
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

	t.Run("2FA for machines asks for a code first", func(t *testing.T) {
		code := env.require2FA(t, "browserpass123")
		env.open(t, "/")
		env.exec(t, `document.querySelector("#add-machine button").click()`)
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
