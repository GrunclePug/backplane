#!/usr/bin/env node
// Zero-dependency headless Chromium CDP smoke test for backplane.
// Exercises setup, Rack Studio Patch Mode, single Confirm Modal, in-place SSE telemetry
// zoom/DOM preservation, IPAM Next Free IP, strict CSP (zero console/CSP errors), and
// fast SIGTERM shutdown with an active SSE stream.

import { spawn } from "node:child_process";
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";

function findChrome() {
  const candidates = [
    process.env.CHROME_BIN,
    "/usr/bin/chromium",
    "/usr/bin/chromium-browser",
    "/usr/bin/google-chrome",
    "/usr/bin/google-chrome-stable",
    "/opt/helium-browser-bin/chrome",
  ].filter(Boolean);
  for (const c of candidates) {
    if (fs.existsSync(c)) return c;
  }
  return null;
}

function getFreePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.listen(0, "127.0.0.1", () => {
      const { port } = srv.address();
      srv.close(() => resolve(port));
    });
    srv.on("error", reject);
  });
}

async function waitForHTTP(url, timeoutMs = 10000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const res = await fetch(url);
      if (res.ok) return res;
    } catch {
      // retry
    }
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error(`Timed out waiting for ${url}`);
}

class CDPClient {
  constructor(wsURL) {
    this.ws = new WebSocket(wsURL);
    this.nextId = 1;
    this.pending = new Map();
    this.listeners = new Map();
    this.ready = new Promise((resolve, reject) => {
      this.ws.addEventListener("open", resolve, { once: true });
      this.ws.addEventListener("error", reject, { once: true });
    });
    this.ws.addEventListener("message", (evt) => {
      const msg = JSON.parse(String(evt.data));
      if (msg.id && this.pending.has(msg.id)) {
        const { resolve, reject } = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.error) reject(new Error(msg.error.message || JSON.stringify(msg.error)));
        else resolve(msg.result);
      } else if (msg.method && this.listeners.has(msg.method)) {
        for (const fn of this.listeners.get(msg.method)) fn(msg.params);
      }
    });
  }

  on(method, fn) {
    if (!this.listeners.has(method)) this.listeners.set(method, []);
    this.listeners.get(method).push(fn);
  }

  once(method, fn) {
    const wrapper = (params) => {
      const list = this.listeners.get(method) || [];
      this.listeners.set(
        method,
        list.filter((f) => f !== wrapper)
      );
      fn(params);
    };
    this.on(method, wrapper);
  }

  send(method, params = {}) {
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }

  async eval(expression) {
    const res = await this.send("Runtime.evaluate", {
      expression,
      awaitPromise: true,
      returnByValue: true,
    });
    if (res.exceptionDetails) {
      throw new Error(res.exceptionDetails.exception?.description || res.exceptionDetails.text);
    }
    return res.result?.value;
  }

  close() {
    this.ws.close();
  }
}

function msgMethod(m) {
  return m;
}

async function waitForCondition(cdp, expr, desc, timeoutMs = 8000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const val = await cdp.eval(expr);
      if (val) return val;
    } catch {
      // page navigating; retry
    }
    await new Promise((r) => setTimeout(r, 120));
  }
  let href = "";
  try {
    href = await cdp.eval("location.href");
  } catch {
    // ignore
  }
  throw new Error(`Timed out waiting for: ${desc} (current href=${href})`);
}

async function main() {
  const chromeBin = findChrome();
  if (!chromeBin) {
    console.error("No Chromium binary found. Set CHROME_BIN=/path/to/chromium to run browser smoke tests.");
    process.exit(1);
  }
  const binPath = path.resolve("bin/backplane");
  if (!fs.existsSync(binPath)) {
    console.error(`Missing ${binPath}. Run 'make build' first.`);
    process.exit(1);
  }

  const shortBase = os.tmpdir().length > 40 && fs.existsSync("/tmp") ? "/tmp" : os.tmpdir();
  const tmpDir = fs.mkdtempSync(path.join(shortBase, "bp-s-"));
  const dbPath = path.join(tmpDir, "smoke.db");
  const profileDir = path.join(tmpDir, "cp");
  const appPort = await getFreePort();
  const cdpPort = await getFreePort();
  const baseURL = `http://127.0.0.1:${appPort}`;

  const appProc = spawn(
    binPath,
    ["-env", path.join(tmpDir, "none.env"), "-demo", "-addr", `127.0.0.1:${appPort}`, "-db", dbPath],
    {
      env: { ...process.env, BACKPLANE_POLL_INTERVAL: "3s" },
      stdio: ["ignore", "pipe", "pipe"],
    }
  );
  let appLog = "";
  appProc.stderr.on("data", (d) => { appLog += d.toString(); });
  appProc.stdout.on("data", (d) => { appLog += d.toString(); });

  // Launch headless Chromium completely isolated from any desktop session.
  const cleanEnv = { ...process.env, TMPDIR: shortBase };
  delete cleanEnv.WAYLAND_DISPLAY;
  delete cleanEnv.DISPLAY;
  delete cleanEnv.DBUS_SESSION_BUS_ADDRESS;
  const chromeProc = spawn(
    chromeBin,
    [
      "--headless=new",
      "--no-sandbox",
      "--disable-gpu",
      "--disable-dev-shm-usage",
      "--disable-extensions",
      "--disable-component-extensions-with-background-pages",
      "--disable-background-networking",
      "--disable-sync",
      "--no-default-browser-check",
      "--no-first-run",
      `--user-data-dir=${profileDir}`,
      `--remote-debugging-port=${cdpPort}`,
      "about:blank",
    ],
    { env: cleanEnv, detached: true, stdio: ["ignore", "pipe", "pipe"] }
  );

  const consoleErrors = [];
  const netLog = [];
  let cdp = null;

  try {
    await waitForHTTP(`${baseURL}/healthz`);
    const listRes = await waitForHTTP(`http://127.0.0.1:${cdpPort}/json/list`);
    const pages = await listRes.json();
    const pageTarget = pages.find((p) => p.type === "page") || pages[0];
    if (!pageTarget?.webSocketDebuggerUrl) {
      throw new Error("Could not find CDP page target");
    }

    cdp = new CDPClient(pageTarget.webSocketDebuggerUrl);
    await cdp.ready;
    await cdp.send("Page.enable");
    await cdp.send("Runtime.enable");
    await cdp.send("Log.enable");
    await cdp.send("Network.enable");

    cdp.on("Network.requestWillBeSent", (p) => {
      if (!p.request.url.includes("/assets/")) {
        netLog.push(`REQ ${p.request.method} ${p.request.url}`);
      }
    });
    cdp.on("Network.responseReceived", (p) => {
      if (!p.response.url.includes("/assets/")) {
        netLog.push(`RES ${p.response.status} ${p.response.url}`);
      }
    });
    cdp.on("Network.loadingFailed", (p) => {
      netLog.push(`ERR ${p.errorText} ${p.blockedReason || ""}`);
    });

    cdp.on("Runtime.exceptionThrown", (p) => {
      consoleErrors.push(`JS exception: ${p.exceptionDetails?.text || ""} ${p.exceptionDetails?.exception?.description || ""}`);
    });
    cdp.on("Log.entryAdded", (p) => {
      if (p.entry?.level === "error") {
        consoleErrors.push(`Console error (${p.entry.source}): ${p.entry.text}`);
      }
    });

    const navigate = async (rel) => {
      const targetPath = new URL(baseURL + rel).pathname;
      await cdp.send("Page.navigate", { url: baseURL + rel });
      await waitForCondition(
        cdp,
        `document.readyState === "complete" && (location.pathname === ${JSON.stringify(targetPath)} || location.pathname === "/setup")`,
        `navigation to ${rel}`
      );
    };

    // 1. Complete /setup flow (retry once if a browser fresh-profile init reloads the initial tab)
    await navigate("/racks");
    for (let attempt = 0; attempt < 2; attempt++) {
      await waitForCondition(
        cdp,
        `location.pathname === "/setup" && !!document.querySelector('input[name="confirm_password"]')`,
        "redirect to /setup"
      );
      await cdp.eval(`(() => {
        document.querySelector('input[name="username"]').value = "smokeadmin";
        document.querySelector('input[name="password"]').value = "smokepass123";
        document.querySelector('input[name="confirm_password"]').value = "smokepass123";
        document.querySelector('button[type="submit"]').click();
      })()`);
      try {
        await waitForCondition(
          cdp,
          `location.pathname === "/racks" && document.readyState === "complete"`,
          "post-setup redirect to /racks",
          4500
        );
        break;
      } catch (err) {
        if (attempt === 1) throw err;
      }
    }

    // 2. Open Core Rack 01 studio
    await navigate("/racks/1");
    await waitForCondition(cdp, `!!document.getElementById("rack-studio")`, "rack studio loaded");
    await waitForCondition(cdp, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE connected");

    // 3. Test Zoom persistence & DOM identity preservation across an in-place SSE live tick!
    await cdp.eval(`(() => {
      window.__rackStageRef = document.getElementById("rack-zoom-stage");
      document.querySelector('[data-rack-zoom="1.15"]').click();
    })()`);
    await new Promise((r) => setTimeout(r, 3600)); // allow at least one 3s demo poll SSE event
    const zoomCheck = await cdp.eval(`({
      sameNode: window.__rackStageRef === document.getElementById("rack-zoom-stage"),
      zoom: document.getElementById("rack-zoom-stage")?.style.zoom
    })`);
    if (!zoomCheck.sameNode || zoomCheck.zoom !== "1.15") {
      throw new Error(`Expected in-place telemetry to preserve DOM & zoom 1.15, got ${JSON.stringify(zoomCheck)}`);
    }
    console.log("PASS: In-place SSE telemetry preserved DOM node identity & 115% zoom");

    // 4. Test Patch Mode port selection & cable creation (verifying P01 onclick fix!)
    const cablesBefore = await cdp.eval(`document.querySelectorAll(".cable-path").length`);
    await cdp.eval(`(() => {
      document.querySelector("[data-toggle-patch-mode]").click();
      const freePorts = [...document.querySelectorAll("[data-port-id]:not(.port-cabled)")];
      if (freePorts.length < 2) throw new Error("not enough free ports");
      freePorts[0].click();
      window.__selectedAfterFirst = freePorts[0].classList.contains("port-selected");
      window.__statusAfterFirst = document.getElementById("patch-mode-status")?.textContent || "";
      freePorts[1].click();
    })()`);
    const patchCheck = await cdp.eval(`({ selected: window.__selectedAfterFirst, status: window.__statusAfterFirst })`);
    if (!patchCheck.selected || !patchCheck.status.includes("click destination port")) {
      throw new Error(`Patch Mode failed on first port click: ${JSON.stringify(patchCheck)}`);
    }
    await waitForCondition(
      cdp,
      `document.querySelectorAll(".cable-path").length > ${cablesBefore}`,
      "new patched SVG cable rendered",
      8000
    ).catch(async (err) => {
      const diag = await cdp.eval(`({
        toast: document.getElementById("bp-toast")?.textContent,
        cablesNow: document.querySelectorAll(".cable-path").length,
        dataCablesLen: JSON.parse(document.querySelector("[data-rack-canvas]")?.dataset.cables || "[]").length,
        status: document.getElementById("patch-mode-status")?.textContent,
        consoleErrors: ${JSON.stringify(consoleErrors)}
      })`);
      throw new Error(`${err.message} | diag=${JSON.stringify(diag)}`);
    });
    await cdp.eval(`document.querySelector("[data-cancel-patch]")?.click()`);
    console.log(`PASS: Patch Mode created cable (${cablesBefore} -> ${cablesBefore + 1} SVG paths)`);

    // 4b. Test occupied-port blocking, grabbing & moving a cable end in Patch Mode, and clicking a cable to edit/remove it!
    await waitForCondition(cdp, `!document.querySelector(".htmx-settling")`, "HTMX swap settled after patch");
    const blockCheck = await cdp.eval(`(() => {
      document.querySelector("[data-toggle-patch-mode]").click();
      const freePort = document.querySelector("[data-port-id]:not(.port-cabled)");
      const cabledPort = document.querySelector("[data-port-id].port-cabled");
      if (!freePort || !cabledPort) throw new Error("missing free or cabled port");
      freePort.click();
      const blockedClass = cabledPort.classList.contains("port-occupied-blocked");
      cabledPort.click();
      const toast = document.getElementById("bp-toast")?.textContent || "";
      const stillSelected = freePort.classList.contains("port-selected");
      freePort.click(); // cancel free-port grab
      return { blockedClass, toast, stillSelected };
    })()`);
    if (!blockCheck.blockedClass || !blockCheck.toast.includes("already has a cable") || !blockCheck.stillSelected) {
      throw new Error(`Expected occupied port blocked client-side, got ${JSON.stringify(blockCheck)}`);
    }

    // Grab an occupied port's cable end and move it to a free port!
    const moveSetup = await cdp.eval(`(() => {
      const cabledPort = document.querySelector("[data-port-id].port-cabled");
      const freePort = document.querySelector("[data-port-id]:not(.port-cabled)");
      const fromId = cabledPort.dataset.portId;
      const toId = freePort.dataset.portId;
      const cableId = cabledPort.dataset.cabledBy;
      cabledPort.click();
      const grabbed = cabledPort.classList.contains("port-grabbed");
      const movingStatus = document.getElementById("patch-mode-status")?.textContent || "";
      freePort.click();
      return { fromId, toId, cableId, grabbed, movingStatus };
    })()`);
    if (!moveSetup.grabbed || !moveSetup.movingStatus.includes("Moving cable end")) {
      throw new Error(`Expected clicking cabled port in Patch Mode to grab end, got ${JSON.stringify(moveSetup)}`);
    }
    await waitForCondition(
      cdp,
      `document.querySelector('[data-port-id="${moveSetup.toId}"]')?.classList.contains("port-cabled") && !document.querySelector('[data-port-id="${moveSetup.fromId}"]')?.classList.contains("port-cabled")`,
      "moved cable end reflected on destination port"
    );
    await cdp.eval(`document.querySelector("[data-cancel-patch]")?.click()`);
    console.log("PASS: Patch Mode blocked duplicate port connection and moved grabbed cable end to free port");

    // Click the moved cable's SVG hit target to open the Cable Inspector side menu!
    await cdp.eval(`(() => {
      const hit = document.querySelector('.cable-hit[data-cable-hit-id="${moveSetup.cableId}"]') || document.querySelector(".cable-hit");
      if (!hit) throw new Error("missing SVG cable hit target");
      hit.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true }));
    })()`);
    await waitForCondition(
      cdp,
      `document.getElementById("inspector-panel")?.textContent?.includes("Save cable") && document.getElementById("inspector-panel")?.textContent?.includes("Remove patch cable")`,
      "cable inspector side menu opened on cable click"
    );
    console.log("PASS: Clicking SVG cable opened Cable Inspector side menu (edit & remove)");

    // 4c. Verify Split view renders 1x24 patch panel on BOTH Front & Rear elevations!
    await navigate("/racks/1?face=split");
    await waitForCondition(
      cdp,
      `document.querySelectorAll('[data-rack-canvas][data-face="front"] .patch-panel-row').length === 1 && document.querySelectorAll('[data-rack-canvas][data-face="rear"] .patch-panel-row').length === 1`,
      "1x24 patch panel rendered on both front and rear canvases in split view"
    );
    await navigate("/racks/1");
    console.log("PASS: Split view rendered 1x24 patch panel on both Front and Rear elevations");

    // 5. Test single Confirm Modal on HTMX PoE power-cycle form (verifying P01 double-modal fix!)
    await waitForCondition(cdp, `!document.querySelector(".htmx-settling")`, "HTMX swap settled");
    await cdp.eval(`(() => {
      const poePort = [...document.querySelectorAll('[data-port-id]')].find((el) => {
        try { return JSON.parse(el.dataset.portMeta || "{}").poe_active; } catch { return false; }
      });
      if (!poePort) throw new Error("no active PoE port found");
      poePort.click();
    })()`);
    await waitForCondition(
      cdp,
      `document.getElementById("inspector-panel")?.textContent?.includes("Power cycle PoE port")`,
      "port inspector loaded"
    );
    await cdp.eval(`(() => {
      window.__confirmOpenCount = 0;
      const modal = document.getElementById("bp-confirm-modal");
      const obs = new MutationObserver(() => {
        if (!modal.hidden) window.__confirmOpenCount++;
      });
      obs.observe(modal, { attributes: true, attributeFilter: ["hidden"] });
      document.querySelector('#inspector-panel form[data-confirm] button[type="submit"]').click();
    })()`);
    await waitForCondition(cdp, `!document.getElementById("bp-confirm-modal").hidden`, "confirm modal opened");
    await cdp.eval(`document.getElementById("bp-confirm-ok").click()`);
    await waitForCondition(
      cdp,
      `document.getElementById("inspector-panel")?.textContent?.includes("Simulated PoE power cycle")`,
      "PoE cycle completed"
    );
    await new Promise((r) => setTimeout(r, 250));
    const confirmCount = await cdp.eval(`({ count: window.__confirmOpenCount, hidden: document.getElementById("bp-confirm-modal").hidden })`);
    if (confirmCount.count !== 1 || !confirmCount.hidden) {
      throw new Error(`Expected confirm modal to open exactly once, got ${JSON.stringify(confirmCount)}`);
    }
    console.log("PASS: HTMX data-confirm modal opened exactly once and executed PoE cycle");

    // 6. Test IPAM Next Free IP button
    await navigate("/ipam");
    await cdp.eval(`document.querySelector("[data-next-free-ip]").click()`);
    const nextIP = await waitForCondition(
      cdp,
      `document.getElementById("ipam-new-ip")?.value || ""`,
      "next free IP populated"
    );
    if (!nextIP.startsWith("192.0.2.")) {
      throw new Error(`Unexpected next free IP: ${nextIP}`);
    }
    console.log(`PASS: IPAM Next Free IP populated ${nextIP}`);

    // 7. Spot-check Clients (with jump-to-port link), Dashboards, Probes, Integrations, Templates, Account, and Backups
    await navigate("/clients");
    await waitForCondition(
      cdp,
      `document.body?.textContent?.includes("thinkpad-work") && !!document.querySelector('a[href*="highlight_port="]')`,
      "clients explorer loaded with wired port link"
    );
    console.log("PASS: Clients explorer rendered wired port links and wireless clients");

    for (const p of ["/dashboards/1", "/probes", "/integrations", "/templates", "/account"]) {
      await navigate(p);
    }
    await navigate("/backups");
    await cdp.eval(`document.querySelector('form[action="/backups/snapshots"] button[type="submit"]').click()`);
    await waitForCondition(
      cdp,
      `document.body?.textContent?.includes("backplane-snapshot-")`,
      "local sqlite snapshot created"
    );
    console.log("PASS: Backups page created and listed a live SQLite hot snapshot");

    // 8. Navigate back to /racks/1 so an SSE stream is actively open, then SIGTERM backplane and verify < 2s shutdown!
    await navigate("/racks/1");
    await waitForCondition(cdp, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE active before shutdown");
    const t0 = Date.now();
    const exitPromise = new Promise((resolve) => appProc.once("exit", (code) => resolve({ code, ms: Date.now() - t0 })));
    appProc.kill("SIGTERM");
    const shutdownRes = await exitPromise;
    if (shutdownRes.ms > 2000) {
      throw new Error(`Graceful shutdown with open SSE took ${shutdownRes.ms}ms (expected < 2000ms)`);
    }
    console.log(`PASS: Graceful SIGTERM shutdown with open SSE completed in ${shutdownRes.ms}ms`);

    if (consoleErrors.length > 0) {
      throw new Error(`Browser console/CSP errors encountered:\n${consoleErrors.join("\n")}`);
    }
    console.log("PASS: Zero browser console or CSP violations across all pages");
  } catch (err) {
    let bodySnippet = "";
    try {
      bodySnippet = await cdp.eval(`(document.body?.innerText || "").slice(0, 300)`);
    } catch {
      // ignore
    }
    if (bodySnippet) console.error("PAGE:", JSON.stringify(bodySnippet));
    if (netLog.length) console.error("NET:\n" + netLog.slice(-15).join("\n"));
    if (appLog.trim()) console.error("SERVER:\n" + appLog.trim().slice(-600));
    throw err;
  } finally {
    if (cdp) {
      try {
        cdp.close();
      } catch {
        // ignore
      }
    }
    const stopProc = (p, group) =>
      new Promise((resolve) => {
        if (!p || p.exitCode !== null || p.signalCode !== null) return resolve();
        p.once("exit", resolve);
        try {
          if (group && p.pid) process.kill(-p.pid, "SIGKILL");
          else p.kill("SIGKILL");
        } catch {
          resolve();
        }
        setTimeout(resolve, 1000);
      });
    await Promise.all([stopProc(appProc, false), stopProc(chromeProc, true)]);
    try {
      fs.rmSync(tmpDir, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
    } catch {
      // ignore cleanup race
    }
  }
}

main().catch((err) => {
  console.error("FAIL:", err.message || err);
  process.exit(1);
});
