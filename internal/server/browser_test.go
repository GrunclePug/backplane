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

	"github.com/grunclepug/backplane/internal/config"
	"github.com/grunclepug/backplane/internal/events"
	"github.com/grunclepug/backplane/internal/fleet"
	"github.com/grunclepug/backplane/internal/integrations"
	"github.com/grunclepug/backplane/internal/monitor"
	"github.com/grunclepug/backplane/internal/store"
)

type browserEnv struct {
	ts     *httptest.Server
	st     *store.Store
	broker *events.Broker

	ctx context.Context

	mu       sync.Mutex
	problems []string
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
	coord := fleet.NewCoordinator(cfg, st, nil, broker, logger)
	t.Cleanup(coord.Shutdown)
	srv.SetFleet(coord)

	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.Config.ReadHeaderTimeout = 10 * time.Second
	ts.Start()
	t.Cleanup(ts.Close)

	// Isolated profile and environment: no display, session bus, or user config reaches the browser.
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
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
		chromedp.UserDataDir(filepath.Join(dir, "profile")),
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

	env := &browserEnv{ts: ts, st: st, broker: broker, ctx: bctx}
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
	deadline := time.Now().Add(10 * time.Second)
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
		env.waitJS(t, `location.pathname === "/racks" && document.readyState === "complete"`, "redirect to /racks")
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
		env.exec(t, `document.querySelector("[data-bp-lock-now]").click()`)
		env.waitJS(t, `!document.getElementById("bp-lock-overlay").hidden && document.getElementById("bp-confirm-modal").hidden`, "lock overlay replaced the modal")
		env.exec(t, `(() => {
			const form = document.querySelector('#bp-lock-overlay form[data-lock-form="password"]');
			form.querySelector('input[name="credential"]').value = "browserpass123";
			form.requestSubmit();
		})()`)
		env.waitJS(t, `document.getElementById("bp-lock-overlay").hidden`, "unlocked in place")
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

	t.Run("fleet SSE refresh morphs regions out of band", func(t *testing.T) {
		h, err := env.st.CreateManagedHost(ctx, store.ManagedHost{Name: "browser-host", Address: "192.0.2.10", SSHPort: 22, SSHUser: "tester", Enabled: true})
		if err != nil {
			t.Fatalf("create host: %v", err)
		}
		env.open(t, fmt.Sprintf("/fleet?host=%d&no_auto_refresh=1", h.ID))
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		env.exec(t, fmt.Sprintf(`(() => {
			window.__bp = { swaps: 0 };
			document.addEventListener("htmx:after:swap", (e) => { if (e.target?.id === "fleet-live") window.__bp.swaps++; });
			window.__bp.row = document.getElementById("fleet-host-row-%d");
			window.__bp.row.setAttribute("data-stale-marker", "dropped");
			window.__bp.inspRoot = document.querySelector("#fleet-host-inspector [data-fleet-tabs-root]");
		})()`, h.ID))
		env.broker.Publish("fleet", "")
		env.waitJS(t, `window.__bp.swaps >= 1`, "fleet live refresh")
		got := eval[struct{ SameRow, StaleDropped, SameInspector bool }](t, env, fmt.Sprintf(`({
			SameRow: document.getElementById("fleet-host-row-%d") === window.__bp.row,
			StaleDropped: !window.__bp.row.hasAttribute("data-stale-marker"),
			SameInspector: document.contains(window.__bp.inspRoot),
		})`, h.ID))
		if !got.SameRow || !got.StaleDropped || !got.SameInspector {
			t.Errorf("fleet live refresh did not morph in place: %+v", got)
		}
	})

	t.Run("pages load without console or CSP errors", func(t *testing.T) {
		for _, p := range []string{"/racks", "/racks/1?face=rear", "/racks/1?face=split", "/dashboards", "/dashboards/1", "/probes", "/ipam", "/clients", "/integrations", "/templates", "/backups", "/audit", "/account", "/fleet"} {
			env.open(t, p)
			want, _, _ := strings.Cut(p, "?")
			if got := eval[string](t, env, `location.pathname`); got != want {
				t.Errorf("open %s landed on %s", p, got)
			}
		}
		if problems := env.takeProblems(); len(problems) > 0 {
			t.Errorf("browser console/CSP problems:\n%s", strings.Join(problems, "\n"))
		}
	})

	t.Run("a new incident shows up in the navigation without a reload", func(t *testing.T) {
		env.open(t, "/racks/1")
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		before := eval[string](t, env, `document.getElementById("bp-alert-badge").textContent.trim()`)
		inc := store.Incident{Key: "test:badge", Severity: "critical", Source: "test", Title: "Broken"}
		if _, err := env.st.OpenIncident(ctx, inc); err != nil {
			t.Fatal(err)
		}
		env.broker.Publish("alerts", inc.Key)
		env.waitJS(t, `document.querySelector("#bp-alert-badge.bp-rail-badge")?.textContent.includes("open alerts") && document.getElementById("bp-alert-badge").textContent.trim() !== "`+before+`"`, "badge counts the incident")
		if _, err := env.st.ResolveIncident(ctx, inc.Key, "Fixed", ""); err != nil {
			t.Fatal(err)
		}
		env.broker.Publish("alerts", inc.Key)
		env.waitJS(t, `document.getElementById("bp-alert-badge").textContent.trim() === "`+before+`"`, "badge drops the resolved incident")
	})

	t.Run("graceful shutdown with an open SSE stream", func(t *testing.T) {
		env.open(t, "/racks/1")
		env.waitJS(t, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected")
		if env.broker.SubscriberCount() == 0 {
			t.Fatal("expected an open SSE subscriber")
		}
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
