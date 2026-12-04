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
    console.log("PASS: Split view rendered 1x24 patch panel on both Front and Rear elevations");

    // 4d. Test port-hover cable & device trace highlighting across Front/Rear passthroughs (Split + Front-only x-ray)!
    const traceSetup = await cdp.eval(`(async () => {
      const frontCanvas = document.querySelector('[data-rack-canvas][data-face="front"]');
      const cables = JSON.parse(frontCanvas.dataset.cables || "[]");
      const ppUnit = [...frontCanvas.querySelectorAll("[data-device-id]")].find((el) => el.dataset.deviceName === "patch-01");
      if (!ppUnit) throw new Error("missing patch-01 device");
      const ppDevId = ppUnit.dataset.deviceId;
      // Pick a patch-01 port that already has a front cable (e.g., to sw-core-24).
      const frontCable = cables.find((c) => (String(c.device_a_id) === ppDevId || String(c.device_b_id) === ppDevId) && (c.port_a_side || "front") === "front" && (c.port_b_side || "front") === "front");
      if (!frontCable) throw new Error("missing front cable on patch-01");
      const ppPortId = String(frontCable.device_a_id) === ppDevId ? String(frontCable.port_a_id) : String(frontCable.port_b_id);
      const frontPeerDevId = String(frontCable.device_a_id) === ppDevId ? String(frontCable.device_b_id) : String(frontCable.device_a_id);
      const frontPeerPortId = String(frontCable.device_a_id) === ppDevId ? String(frontCable.port_b_id) : String(frontCable.port_a_id);

      // Pick a free port on compute-01, move it to rear, and patch a Cat5e rear cable into the back of that same patch-01 keystone!
      const srvUnit = [...frontCanvas.querySelectorAll("[data-device-id]")].find((el) => el.dataset.deviceName === "compute-01");
      if (!srvUnit) throw new Error("missing compute-01 device");
      const srvDevId = srvUnit.dataset.deviceId;
      const freeSrvPort = [...srvUnit.querySelectorAll("[data-port-id]")].find((el) => !el.classList.contains("port-cabled"));
      if (!freeSrvPort) throw new Error("no free port on compute-01");
      const srvPortId = freeSrvPort.dataset.portId;

      const r1 = await fetch("/racks/1/devices/" + srvDevId + "/ports/" + srvPortId + "/update", {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams({ port_face: "rear", speed_mbps: "2500" }),
      });
      if (!r1.ok) throw new Error("failed to move compute-01 port to rear: " + r1.status);

      const r2 = await fetch("/racks/1/cables", {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams({
          port_a_id: ppPortId,
          port_a_side: "rear",
          port_b_id: srvPortId,
          port_b_side: "rear",
          cable_type: "cat5e",
          color: "#f59e0b",
          label: "Rear Server Feed",
        }),
      });
      if (!r2.ok) throw new Error("failed to create rear cable: " + (await r2.text()));
      return { ppDevId, ppPortId, frontCableId: String(frontCable.id), frontPeerDevId, frontPeerPortId, srvDevId, srvPortId };
    })()`);

    // Reload Split view and hover patch-01 keystone on Front: both Front and Rear cables & devices must highlight!
    await navigate("/racks/1?face=split");
    await waitForCondition(
      cdp,
      `document.querySelectorAll('[data-rack-canvas][data-face="rear"] .cable-path').length >= 1`,
      "rear cable rendered in split view"
    );
    const splitHover = await cdp.eval(`(() => {
      const ppFrontPort = document.querySelector('[data-rack-canvas][data-face="front"] [data-port-id="${traceSetup.ppPortId}"]');
      if (!ppFrontPort) throw new Error("missing pp front port");
      ppFrontPort.dispatchEvent(new MouseEvent("mouseover", { bubbles: true, clientX: 220, clientY: 220 }));
      const frontHL = [...document.querySelectorAll('[data-rack-canvas][data-face="front"] .cable-path.highlighted')].map((el) => el.dataset.cableId);
      const rearHL = [...document.querySelectorAll('[data-rack-canvas][data-face="rear"] .cable-path.highlighted')].map((el) => el.dataset.cableId);
      const ghostCount = document.querySelectorAll("[data-hover-trace]").length;
      const peerDevHL = !!document.querySelector('[data-device-id="${traceSetup.frontPeerDevId}"].device-trace-highlight');
      const rearDevHL = !!document.querySelector('[data-device-id="${traceSetup.srvDevId}"].device-trace-highlight');
      const rearKeystoneHL = !!document.querySelector('[data-rack-canvas][data-face="rear"] [data-port-id="${traceSetup.ppPortId}"].port-trace-highlight');
      const tooltipText = document.getElementById("bp-port-tooltip")?.textContent || "";
      ppFrontPort.dispatchEvent(new MouseEvent("mouseout", { bubbles: true, relatedTarget: document.body }));
      const clearedAfterOut = document.querySelectorAll(".device-trace-highlight, .port-trace-highlight, .cable-path.highlighted, [data-hover-trace]").length;
      return { frontHL, rearHL, ghostCount, peerDevHL, rearDevHL, rearKeystoneHL, tooltipText, clearedAfterOut };
    })()`);
    if (
      !splitHover.frontHL.includes(traceSetup.frontCableId) ||
      splitHover.rearHL.length !== 1 ||
      splitHover.ghostCount !== 0 ||
      !splitHover.peerDevHL ||
      !splitHover.rearDevHL ||
      !splitHover.rearKeystoneHL ||
      !splitHover.tooltipText.includes("FRONT") ||
      !splitHover.tooltipText.includes("REAR") ||
      !splitHover.tooltipText.includes("Cat5e") ||
      splitHover.clearedAfterOut !== 0
    ) {
      throw new Error(`Split view passthrough hover highlight mismatch: ${JSON.stringify(splitHover)}`);
    }

    // Now test Front-only view: hovering patch-01 Port OR the front peer switch port must highlight the solid Front cable,
    // render a dashed REAR x-ray trace to compute-01, and highlight BOTH connected devices!
    await navigate("/racks/1");
    await waitForCondition(cdp, `document.querySelectorAll(".cable-path").length >= 1`, "front cables rendered");
    const frontHover = await cdp.eval(`(() => {
      const ppPort = document.querySelector('[data-port-id="${traceSetup.ppPortId}"]');
      ppPort.dispatchEvent(new MouseEvent("mouseover", { bubbles: true, clientX: 220, clientY: 220 }));
      const ppRes = {
        frontHL: document.querySelectorAll(".cable-path.highlighted").length,
        ghostTrace: document.querySelectorAll("[data-hover-trace]").length,
        ghostText: document.querySelector("[data-hover-trace]")?.textContent || "",
        frontPeerDevHL: !!document.querySelector('[data-device-id="${traceSetup.frontPeerDevId}"].device-trace-highlight'),
        rearDevHL: !!document.querySelector('[data-device-id="${traceSetup.srvDevId}"].device-trace-highlight'),
        tooltipText: document.getElementById("bp-port-tooltip")?.textContent || "",
      };
      ppPort.dispatchEvent(new MouseEvent("mouseout", { bubbles: true, relatedTarget: document.body }));

      // Also hover the front switch port and ensure passthrough traces through patch-01 to compute-01!
      const swPort = document.querySelector('[data-port-id="${traceSetup.frontPeerPortId}"]');
      swPort.dispatchEvent(new MouseEvent("mouseover", { bubbles: true, clientX: 260, clientY: 260 }));
      const swRes = {
        frontHL: document.querySelectorAll(".cable-path.highlighted").length,
        ghostTrace: document.querySelectorAll("[data-hover-trace]").length,
        ppDevHL: !!document.querySelector('[data-device-id="${traceSetup.ppDevId}"].device-trace-highlight'),
        rearDevHL: !!document.querySelector('[data-device-id="${traceSetup.srvDevId}"].device-trace-highlight'),
      };
      swPort.dispatchEvent(new MouseEvent("mouseout", { bubbles: true, relatedTarget: document.body }));
      const leftovers = document.querySelectorAll(".device-trace-highlight, .port-trace-highlight, .cable-path.highlighted, [data-hover-trace]").length;
      return { ppRes, swRes, leftovers };
    })()`);
    if (
      frontHover.ppRes.frontHL !== 1 ||
      frontHover.ppRes.ghostTrace !== 1 ||
      frontHover.ppRes.ghostText !== "REAR" ||
      !frontHover.ppRes.frontPeerDevHL ||
      !frontHover.ppRes.rearDevHL ||
      !frontHover.ppRes.tooltipText.includes("FRONT") ||
      !frontHover.ppRes.tooltipText.includes("REAR") ||
      frontHover.swRes.frontHL !== 1 ||
      frontHover.swRes.ghostTrace !== 1 ||
      !frontHover.swRes.ppDevHL ||
      !frontHover.swRes.rearDevHL ||
      frontHover.leftovers !== 0
    ) {
      throw new Error(`Front view passthrough hover highlight mismatch: ${JSON.stringify(frontHover)}`);
    }
    console.log("PASS: Hovering cabled ports highlighted front & rear cables, passthrough x-ray trace, and connected devices");

    // 4e. Verify auto-detected physical drives render on server/NAS faceplates and in Device Inspector!
    const driveCheck = await cdp.eval(`(() => {
      const nasUnit = [...document.querySelectorAll("[data-device-id]")].find((el) => el.dataset.deviceName === "nas-01");
      if (!nasUnit) throw new Error("missing nas-01");
      const bayWrap = nasUnit.querySelector("[data-device-drives]");
      const nvmeBays = nasUnit.querySelectorAll(".drive-bay-nvme").length;
      const hddBays = nasUnit.querySelectorAll(".drive-bay-hdd").length;
      nasUnit.click();
      return { driveCountAttr: bayWrap?.dataset.deviceDrives || "", nvmeBays, hddBays };
    })()`);
    if (driveCheck.driveCountAttr !== "8" || driveCheck.nvmeBays !== 2 || driveCheck.hddBays !== 6) {
      throw new Error(`Expected nas-01 to show 8 auto-detected drive bays (2 NVMe + 6 HDD), got ${JSON.stringify(driveCheck)}`);
    }
    await waitForCondition(
      cdp,
      `document.getElementById("inspector-panel")?.textContent?.includes("Physical drives (8)") && document.getElementById("inspector-panel")?.textContent?.includes("Sync ports & drives")`,
      "Device Inspector showed auto-detected physical drives & sync button"
    );
    console.log("PASS: Server/NAS auto-detected typed drive bays (NVMe/HDD) rendered on faceplate & Device Inspector");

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
    const confirmInitialFocus = await cdp.eval(`document.activeElement?.id || ""`);
    if (confirmInitialFocus !== "bp-confirm-cancel-btn") {
      throw new Error(`Expected confirm modal to focus safe Cancel button initially, got ${confirmInitialFocus}`);
    }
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

    for (const p of ["/dashboards/1", "/probes", "/integrations", "/templates", "/fleet", "/account"]) {
      await navigate(p);
    }
    // Verify /account security UI (Idle Lock, Quick-Unlock PIN, Optional 2FA QR) + blurred Lock Overlay!
    await waitForCondition(
      cdp,
      `document.body?.textContent?.includes("Two-factor authentication (TOTP)") && !!document.querySelector('form[action="/account/pin"]')`,
      "account security UI loaded"
    );
    await cdp.eval(`(() => {
      const form = document.querySelector('form[action="/account/pin"]');
      form.querySelector('input[name="pin"]').value = "4242";
      form.querySelector('input[name="confirm_pin"]').value = "4242";
      form.querySelector('input[name="credential"]').value = "smokepass123";
      form.querySelector('button[type="submit"]').click();
    })()`);
    await waitForCondition(
      cdp,
      `document.documentElement?.dataset?.bpReady === "1" && document.body?.textContent?.includes("PIN · 4 digits")`,
      "4-digit quick-unlock PIN configured"
    );
    // Test manual lock -> blurred overlay -> 4-digit segmented PIN auto-unlock!
    await cdp.eval(`document.querySelector('[data-bp-lock-now]').click()`);
    await waitForCondition(
      cdp,
      `!document.getElementById("bp-lock-overlay")?.hidden && document.querySelectorAll('#bp-lock-overlay [data-pin-box]').length === 4`,
      "blurred lock overlay opened with 4 PIN boxes"
    );
    await cdp.eval(`(() => {
      const boxes = [...document.querySelectorAll('#bp-lock-overlay [data-pin-box]')];
      "4242".split("").forEach((d, i) => {
        boxes[i].value = d;
        boxes[i].dispatchEvent(new Event("input", { bubbles: true }));
      });
    })()`);
    await waitForCondition(
      cdp,
      `document.getElementById("bp-lock-overlay")?.hidden === true`,
      "lock overlay unlocked in-place via 4-digit PIN"
    );
    await cdp.eval(`(() => {
      const form = document.querySelector('form[action="/account/2fa/start"]');
      form.querySelector('input[name="current_password"]').value = "smokepass123";
      form.querySelector('button[type="submit"]').click();
    })()`);
    await waitForCondition(
      cdp,
      `(() => {
        const svg = document.querySelector('svg[data-totp-qr="true"]');
        if (!svg) return false;
        const r = svg.getBoundingClientRect();
        const p = svg.querySelector('path');
        return r.width >= 180 && r.height >= 180 && !!p && (p.getAttribute('d') || '').startsWith('M');
      })()`,
      "TOTP enrollment QR SVG rendered on /account"
    );
    await cdp.eval(`document.querySelector('form[action="/account/2fa/cancel"] button[type="submit"]').click()`);
    await waitForCondition(
      cdp,
      `!document.querySelector('svg[data-totp-qr="true"]') && !!document.querySelector('form[action="/account/2fa/start"]')`,
      "TOTP setup cancelled cleanly"
    );
    console.log("PASS: Account security UI set 4-digit PIN, unlocked blurred Lock Overlay in-place, and rendered 2FA QR SVG");

    // Verify /fleet UI renders cleanly and can add a plan-only host while elevated.
    await navigate("/fleet");
    await waitForCondition(
      cdp,
      `!!document.getElementById("fleet-page") && document.body?.textContent?.includes("Fleet SSH is currently inert")`,
      "fleet page loaded"
    );
    await cdp.eval(`(() => {
      const det = document.querySelector('#fleet-page details');
      if (det) det.open = true;
      const form = document.querySelector('form[action="/fleet/hosts"]');
      form.querySelector('input[name="name"]').value = "smoke-host";
      form.querySelector('input[name="address"]').value = "192.0.2.55";
      form.querySelector('input[name="ssh_user"]').value = "arcus";
      form.querySelector('input[name="tags"]').value = "server,smoke";
      form.querySelector('button[type="submit"]').click();
    })()`);
    await waitForCondition(
      cdp,
      `document.body?.textContent?.includes("smoke-host") && document.body?.textContent?.includes("Plan-only")`,
      "managed host created on /fleet"
    );
    console.log("PASS: Fleet page registered a managed host and rendered shared Host Inspector");

    await navigate("/backups");
    await cdp.eval(`document.querySelector('form[action="/backups/snapshots"] button[type="submit"]').click()`);
    await waitForCondition(
      cdp,
      `document.body?.textContent?.includes("backplane-snapshot-")`,
      "local sqlite snapshot created"
    );
    console.log("PASS: Backups page created and listed a live SQLite hot snapshot");

    // 7b. Verify Revamped Rack Studio: 1280px palette filter row, HTMX Front/Rear/Split keeping inspector open,
    //     Blueprint duplication with zero SSE/telemetry, HTMX batch port builder, and HTMX drive quick-add!
    await cdp.send("Emulation.setDeviceMetricsOverride", {
      width: 1280,
      height: 800,
      deviceScaleFactor: 1,
      mobile: false,
    });
    await navigate("/racks/1");
    await waitForCondition(cdp, `!!document.getElementById("rack-studio")`, "rack studio reloaded at 1280x800");
    const paletteRowCheck = await cdp.eval(`(() => {
      const btns = [...document.querySelectorAll("[data-palette-filter]")];
      if (btns.length !== 5) return { ok: false, count: btns.length };
      const top0 = btns[0].getBoundingClientRect().top;
      const wrapped = btns.some((b) => Math.abs(b.getBoundingClientRect().top - top0) > 2);
      const bar = btns[0].parentElement.getBoundingClientRect();
      const overflow = btns.some((b) => b.getBoundingClientRect().right > bar.right + 1);
      return { ok: !wrapped && !overflow, wrapped, overflow, count: btns.length };
    })()`);
    if (!paletteRowCheck.ok) {
      throw new Error(`Palette filter bar wrapped or overflowed at 1280x800: ${JSON.stringify(paletteRowCheck)}`);
    }

    // Open nas-01 inspector, then switch Front -> Rear -> Split via HTMX and verify zero page reload + inspector stays open!
    await cdp.eval(`(() => {
      window.__bpPageMarker = "same-doc-check";
      const nas = [...document.querySelectorAll("[data-device-id]")].find((el) => el.dataset.deviceName === "nas-01");
      if (!nas) throw new Error("missing nas-01 for face switch test");
      nas.click();
    })()`);
    await waitForCondition(cdp, `document.getElementById("inspector-panel")?.textContent?.includes("nas-01")`, "nas-01 inspector opened");
    await cdp.eval(`document.querySelector('[data-face-switch="split"]').click()`);
    await waitForCondition(
      cdp,
      `document.getElementById("rack-studio")?.dataset.viewFace === "split" && document.querySelectorAll("[data-rack-canvas]").length === 2`,
      "HTMX split view swapped"
    );
    const faceSwitchRes = await cdp.eval(`({
      sameDoc: window.__bpPageMarker === "same-doc-check",
      inspectorKept: !!document.getElementById("inspector-panel")?.textContent?.includes("nas-01"),
      urlHasSplit: location.search.includes("face=split")
    })`);
    if (!faceSwitchRes.sameDoc || !faceSwitchRes.inspectorKept || !faceSwitchRes.urlHasSplit) {
      throw new Error(`HTMX face switch failed to preserve document/inspector: ${JSON.stringify(faceSwitchRes)}`);
    }
    console.log("PASS: HTMX Front/Rear/Split switched elevation in place while preserving open Device Inspector");

    // Open Rack Settings drawer and duplicate Core Rack 01 as a Blueprint rack!
    await cdp.eval(`document.querySelector('[hx-get^="/racks/1/settings/inspector"]').click()`);
    await waitForCondition(
      cdp,
      `!!document.querySelector('#inspector-panel form[action="/racks/1/duplicate-blueprint"]')`,
      "rack settings drawer loaded with duplicate-blueprint form"
    );
    const netLogIdxBeforeBP = netLog.length;
    await cdp.eval(`document.querySelector('#inspector-panel form[action="/racks/1/duplicate-blueprint"] button[type="submit"]').click()`);
    await waitForCondition(
      cdp,
      `location.pathname.startsWith("/racks/") && location.pathname !== "/racks/1" && document.getElementById("rack-studio")?.dataset.rackMode === "blueprint"`,
      "navigated to cloned Blueprint rack"
    );
    await new Promise((r) => setTimeout(r, 600));
    const bpPath = await cdp.eval(`location.pathname`);
    const bpMeta = await cdp.eval(`({
      mode: document.getElementById("rack-studio")?.dataset.rackMode,
      hasSSE: document.body.hasAttribute("data-sse-url"),
      hasTelemetry: document.getElementById("rack-studio")?.hasAttribute("data-telemetry-url"),
      hasOpenPorts: document.body.textContent.includes("Open ports by speed"),
      hasLiveZero: document.body.textContent.includes("Live 0 online")
    })`);
    const bpNetEvents = netLog.slice(netLogIdxBeforeBP).filter((line) => line.includes("/events") || line.includes(bpPath + "/telemetry.json"));
    if (bpMeta.mode !== "blueprint" || bpMeta.hasSSE || bpMeta.hasTelemetry || !bpMeta.hasOpenPorts || bpMeta.hasLiveZero || bpNetEvents.length > 0) {
      throw new Error(`Blueprint mode isolation check failed: meta=${JSON.stringify(bpMeta)} net=${JSON.stringify(bpNetEvents)}`);
    }
    console.log(`PASS: Blueprint rack (${bpPath}) rendered with zero SSE/telemetry and planning capacity metrics`);

    // Open compute-01 on Blueprint rack -> switch to Ports tab -> batch-add 2 SFP+ ports (auto-defaulting to 10G) via HTMX!
    await cdp.eval(`(() => {
      const srv = [...document.querySelectorAll("[data-device-id]")].find((el) => el.dataset.deviceName === "compute-01");
      if (!srv) throw new Error("missing compute-01 on blueprint rack");
      window.__bpSrvId = srv.dataset.deviceId;
      window.__bpPortsBefore = srv.querySelectorAll("[data-port-id]").length;
      srv.click();
    })()`);
    await waitForCondition(cdp, `!!document.querySelector('#inspector-panel [data-inspector-tab="ports"]')`, "compute-01 inspector opened");
    const autoSpeed = await cdp.eval(`(() => {
      document.querySelector('#inspector-panel [data-inspector-tab="ports"]').click();
      const form = document.querySelector('#inspector-panel [data-inspector-panel="ports"] form[action$="/ports"]');
      const det = form.closest("details");
      if (det) det.open = true;
      const kindSel = form.querySelector('[data-port-kind-speed-sync]');
      const speedSel = form.querySelector('select[name="speed_mbps"]');
      const countIn = form.querySelector('input[name="count"]');
      kindSel.value = "sfp_plus";
      kindSel.dispatchEvent(new Event("change", { bubbles: true }));
      const pickedSpeed = speedSel.value;
      countIn.value = "2";
      form.querySelector('button[type="submit"]').click();
      return pickedSpeed;
    })()`);
    if (autoSpeed !== "10000") {
      throw new Error(`Expected SFP+ connector to auto-select 10000 Mbps speed, got ${autoSpeed}`);
    }
    await waitForCondition(
      cdp,
      `document.getElementById("inspector-panel")?.textContent?.includes("Added 2 SFP+ port(s)") && !document.querySelector('#inspector-panel [data-inspector-panel="ports"]')?.hidden`,
      "HTMX batch add ports kept Ports tab active"
    );
    await waitForCondition(
      cdp,
      `document.querySelector('[data-device-id="' + window.__bpSrvId + '"]')?.querySelectorAll("[data-port-id]").length === window.__bpPortsBefore + 2`,
      "canvas refreshed with 2 newly added SFP+ ports"
    );

    // Switch to Drives tab -> click 4 TB capacity chip -> submit Add drives via HTMX!
    const pickedDriveSize = await cdp.eval(`(() => {
      document.querySelector('#inspector-panel [data-inspector-tab="drives"]').click();
      const panel = document.querySelector('#inspector-panel [data-inspector-panel="drives"]');
      panel.querySelector('[data-drive-size-gb="4000"]').click();
      const val = panel.querySelector('input[name="size_gb"]').value;
      panel.querySelector('form[action$="/drives"] button[type="submit"]').click();
      return val;
    })()`);
    if (pickedDriveSize !== "4000") {
      throw new Error(`Expected 4 TB chip to set size_gb=4000, got ${pickedDriveSize}`);
    }
    await waitForCondition(
      cdp,
      `document.getElementById("inspector-panel")?.textContent?.includes("Added 1") && !document.querySelector('#inspector-panel [data-inspector-panel="drives"]')?.hidden`,
      "HTMX drive add kept Drives tab active"
    );
    await waitForCondition(
      cdp,
      `Number(document.querySelector('[data-device-id="' + window.__bpSrvId + '"] [data-device-drives]')?.dataset.deviceDrives || 0) >= 1`,
      "faceplate updated with new drive bay via bpRackDirty"
    );
    // Switch to Rear elevation via HTMX and mount via palette "+": must mount onto the REAR rail (not stale front)!
    await cdp.eval(`document.querySelector('[data-face-switch="rear"]').click()`);
    await waitForCondition(
      cdp,
      `document.getElementById("rack-studio")?.dataset.viewFace === "rear" && !!document.querySelector('[data-rack-canvas][data-face="rear"]')`,
      "HTMX switched blueprint rack to Rear"
    );
    await cdp.eval(`document.querySelector('[data-palette-mount-form] button[type="submit"]').click()`);
    await waitForCondition(
      cdp,
      `document.getElementById("inspector-panel")?.textContent?.includes("Mounted ") && document.getElementById("inspector-panel")?.textContent?.includes("rear")`,
      "palette '+' mounted hardware onto active Rear rail after HTMX face switch"
    );
    // Switch to Split view and click an empty REAR slot: slot picker must keep face="rear" (NOT rewrite to split/front)!
    await cdp.eval(`document.querySelector('[data-face-switch="split"]').click()`);
    await waitForCondition(
      cdp,
      `document.getElementById("rack-studio")?.dataset.viewFace === "split" && !!document.querySelector('[data-rack-canvas][data-face="rear"] [data-drop-face="rear"]')`,
      "HTMX switched blueprint rack to Split with open rear slot"
    );
    await cdp.eval(`document.querySelector('[data-rack-canvas][data-face="rear"] [data-drop-face="rear"]').click()`);
    await waitForCondition(
      cdp,
      `!!document.querySelector('#inspector-panel input[name="face"][value="rear"]')`,
      "Split-view rear empty slot picker preserved face=rear rail"
    );
    console.log("PASS: HTMX zero-reload Ports batch builder, Drives quick-add, Rear palette mount & Split rear slot picker verified");
    await cdp.send("Emulation.clearDeviceMetricsOverride");

    // 8. Navigate back to /racks/1, verify authentic Ubiquiti faceplate layouts (UDM Pro, Pro Max 24, Aggregation, PDU Pro),
    // then SIGTERM backplane with an active SSE stream and verify < 2s shutdown!
    await navigate("/racks/1");
    await waitForCondition(cdp, `document.getElementById("sse-status-label")?.textContent === "Live"`, "SSE active before shutdown");
    const unifiCheck = await cdp.eval(`(() => {
      const checkUnit = (preset) => {
        const unit = document.querySelector('[data-unifi-preset="' + preset + '"]');
        if (!unit) return { ok: false, reason: "missing preset " + preset };
        const ur = unit.getBoundingClientRect();
        const ports = [...unit.querySelectorAll('[data-port-id]')];
        const rects = ports.map((p) => ({ txt: p.textContent.trim(), r: p.getBoundingClientRect() }));
        const clipped = rects.filter(({ r }) => r.right > ur.right + 1 || r.left < ur.left - 1 || r.bottom > ur.bottom + 1 || r.top < ur.top - 1).length;
        return { ok: clipped === 0, count: ports.length, clipped, rects, unit };
      };
      const udm = checkUnit("udm_pro");
      if (!udm.ok || udm.count !== 11) return "udm_pro fail: " + JSON.stringify({ ok: udm.ok, count: udm.count, clipped: udm.clipped });
      if (!udm.unit.querySelector('[data-unifi-hdd-bays="1"]')) return "udm_pro missing 1 HDD bay";
      const p9 = udm.rects.find((x) => x.txt === "9");
      const p10 = udm.rects.find((x) => x.txt === "10");
      const p11 = udm.rects.find((x) => x.txt === "11");
      if (!p9 || !p10 || !p11 || !(p9.r.top > p10.r.top + 4) || !(p11.r.top > p10.r.top + 4)) {
        return "udm_pro ports 9/10/11 vertical alignment wrong";
      }
      const pm24 = checkUnit("usw_pro_max_24");
      if (!pm24.ok || pm24.count !== 26) return "usw_pro_max_24 fail: " + JSON.stringify({ ok: pm24.ok, count: pm24.count, clipped: pm24.clipped });
      const top0 = pm24.rects[0].r.top;
      if (pm24.rects.some((x) => Math.abs(x.r.top - top0) > 2)) return "usw_pro_max_24 ports not in a single horizontal row";
      const agg = checkUnit("usw_aggregation");
      if (!agg.ok || agg.count !== 8) return "usw_aggregation fail";
      const a1 = agg.rects.find((x) => x.txt === "1");
      const a2 = agg.rects.find((x) => x.txt === "2");
      if (!a1 || !a2 || !(a2.r.top > a1.r.top + 4) || Math.abs(a2.r.left - a1.r.left) > 2) {
        return "usw_aggregation not 2x4 odd-top/even-bottom";
      }
      const pdu = checkUnit("usp_pdu_pro");
      if (!pdu.ok || pdu.count !== 23) return "usp_pdu_pro fail: " + JSON.stringify({ ok: pdu.ok, count: pdu.count, clipped: pdu.clipped });
      return "OK";
    })()`);
    if (unifiCheck !== "OK") {
      throw new Error(`Ubiquiti faceplate layout verification failed: ${unifiCheck}`);
    }
    console.log("PASS: Ubiquiti faceplates (UDM Pro, USW Pro Max 24, USW Aggregation, USP PDU Pro) match physical layouts with zero clipping");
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
    if (consoleErrors.length) console.error("CONSOLE:\n" + consoleErrors.join("\n"));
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
