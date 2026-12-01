(() => {
  "use strict";

  // --- Cable Overlay Drawing ---
  function drawRackCables(root) {
    const scope = root || document;
    const canvases = scope.querySelectorAll
      ? scope.querySelectorAll("[data-rack-canvas]")
      : [];

    canvases.forEach((canvas) => {
      const svg = canvas.querySelector("[data-cable-svg]");
      const dataEl = canvas.querySelector("[data-cables-json]");
      if (!svg || !dataEl) return;

      const visible = canvas.dataset.cablesVisible !== "false";
      svg.style.display = visible ? "block" : "none";
      if (!visible) return;

      let cables = [];
      try {
        cables = JSON.parse(dataEl.textContent || "[]");
      } catch {
        return;
      }

      const cRect = canvas.getBoundingClientRect();
      if (cRect.width === 0 || cRect.height === 0) return;

      svg.setAttribute("width", String(cRect.width));
      svg.setAttribute("height", String(cRect.height));
      svg.setAttribute("viewBox", `0 0 ${cRect.width} ${cRect.height}`);
      svg.innerHTML = "";

      const portEls = new Map();
      canvas.querySelectorAll("[data-port-id]").forEach((el) => {
        portEls.set(el.dataset.portId, el);
      });

      const ns = "http://www.w3.org/2000/svg";
      cables.forEach((c, idx) => {
        const elA = portEls.get(String(c.port_a_id));
        const elB = portEls.get(String(c.port_b_id));
        if (!elA || !elB) return;

        const rA = elA.getBoundingClientRect();
        const rB = elB.getBoundingClientRect();
        const x1 = rA.left - cRect.left + rA.width / 2;
        const y1 = rA.top - cRect.top + rA.height / 2;
        const x2 = rB.left - cRect.left + rB.width / 2;
        const y2 = rB.top - cRect.top + rB.height / 2;

        // Route curve subtly outward to avoid hiding ports directly between A and B.
        const dy = Math.abs(y2 - y1);
        const side = idx % 2 === 0 ? -1 : 1;
        const bow = Math.min(95, 22 + dy * 0.22 + (idx % 5) * 9);
        const cx1 = x1 + side * bow;
        const cy1 = y1 + (y2 - y1) * 0.25;
        const cx2 = x2 + side * bow;
        const cy2 = y2 - (y2 - y1) * 0.25;

        const path = document.createElementNS(ns, "path");
        path.setAttribute("d", `M ${x1} ${y1} C ${cx1} ${cy1}, ${cx2} ${cy2}, ${x2} ${y2}`);
        path.setAttribute("stroke", c.color || "#3b82f6");
        path.setAttribute("stroke-width", "2.4");
        path.setAttribute("opacity", "0.82");
        path.setAttribute("class", "cable-path");
        path.dataset.cableId = String(c.id);

        const title = document.createElementNS(ns, "title");
        title.textContent = `${c.label || c.cable_type}: ${c.device_a}:${c.port_a} ↔ ${c.device_b}:${c.port_b}`;
        path.appendChild(title);

        path.addEventListener("mouseenter", () => highlightCable(canvas, String(c.id), true));
        path.addEventListener("mouseleave", () => highlightCable(canvas, String(c.id), false));

        svg.appendChild(path);

        // Mark port elements with subtle cable indicator bar.
        elA.classList.add("port-cabled");
        elA.style.setProperty("--cable-color", c.color || "#3b82f6");
        elB.classList.add("port-cabled");
        elB.style.setProperty("--cable-color", c.color || "#3b82f6");
      });
    });
  }

  function highlightCable(canvas, cableId, active) {
    const svg = canvas.querySelector("[data-cable-svg]");
    if (!svg) return;
    if (active) {
      svg.classList.add("dimmed");
      svg.querySelectorAll(".cable-path").forEach((p) => {
        p.classList.toggle("highlighted", p.dataset.cableId === cableId);
      });
    } else {
      svg.classList.remove("dimmed");
      svg.querySelectorAll(".cable-path").forEach((p) => p.classList.remove("highlighted"));
    }
  }

  // --- Patch Cable Interactive Mode ---
  const patchState = {
    active: false,
    portA: null,
    portALabel: "",
  };

  function resetPatchState() {
    patchState.portA = null;
    patchState.portALabel = "";
    document.querySelectorAll(".port-selected").forEach((el) => el.classList.remove("port-selected"));
    const banner = document.getElementById("patch-mode-status");
    if (banner) {
      banner.textContent = patchState.active
        ? "Patch mode: click Port A, then click Port B to connect a cable"
        : "";
      banner.hidden = !patchState.active;
    }
  }

  document.addEventListener("click", (e) => {
    const toggleCablesBtn = e.target.closest("[data-toggle-cables]");
    if (toggleCablesBtn) {
      const canvas = document.querySelector("[data-rack-canvas]");
      if (canvas) {
        const next = canvas.dataset.cablesVisible === "false" ? "true" : "false";
        canvas.dataset.cablesVisible = next;
        toggleCablesBtn.textContent = next === "true" ? "Hide Cables" : "Show Cables";
        drawRackCables(document);
      }
      return;
    }

    const togglePatchBtn = e.target.closest("[data-toggle-patch-mode]");
    if (togglePatchBtn) {
      patchState.active = !patchState.active;
      togglePatchBtn.classList.toggle("bg-accent", patchState.active);
      togglePatchBtn.classList.toggle("text-slate-950", patchState.active);
      resetPatchState();
      return;
    }

    const cableRow = e.target.closest("[data-highlight-cable]");
    if (cableRow) {
      const canvas = document.querySelector("[data-rack-canvas]");
      if (canvas) highlightCable(canvas, cableRow.dataset.highlightCable, true);
    }

    const portBtn = e.target.closest("[data-port-id]");
    if (portBtn && patchState.active) {
      e.preventDefault();
      e.stopPropagation();
      const pid = portBtn.dataset.portId;
      const label = portBtn.dataset.portLabel || `Port ${pid}`;

      if (!patchState.portA) {
        patchState.portA = pid;
        patchState.portALabel = label;
        portBtn.classList.add("port-selected");
        const banner = document.getElementById("patch-mode-status");
        if (banner) {
          banner.textContent = `Patch mode: selected ${label} — now click destination Port B`;
        }
        return;
      }

      if (patchState.portA === pid) {
        resetPatchState();
        return;
      }

      const rackId = portBtn.closest("[data-rack-id]")?.dataset.rackId;
      const color = document.getElementById("patch-cable-color")?.value || "#3b82f6";
      const cableType = document.getElementById("patch-cable-type")?.value || "cat6";
      if (!rackId) return;

      const body = new URLSearchParams({
        port_a_id: patchState.portA,
        port_b_id: pid,
        cable_type: cableType,
        color,
        label: `${patchState.portALabel} ↔ ${label}`,
      });

      fetch(`/racks/${rackId}/cables`, {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body,
      })
        .then((res) => {
          if (!res.ok) throw new Error("Failed to create cable");
          resetPatchState();
          refreshRackView(rackId);
        })
        .catch((err) => showToast(err.message, true));
    }
  });

  document.addEventListener("mouseover", (e) => {
    const row = e.target.closest("[data-highlight-cable]");
    if (row) {
      const canvas = document.querySelector("[data-rack-canvas]");
      if (canvas) highlightCable(canvas, row.dataset.highlightCable, true);
    }
  });

  document.addEventListener("mouseout", (e) => {
    const row = e.target.closest("[data-highlight-cable]");
    if (row) {
      const canvas = document.querySelector("[data-rack-canvas]");
      if (canvas) highlightCable(canvas, row.dataset.highlightCable, false);
    }
  });

  function refreshRackView(rackId) {
    const target = document.getElementById("rack-workspace");
    if (target && window.htmx) {
      window.htmx.ajax("GET", `/racks/${rackId}/fragment`, { target: "#rack-workspace", swap: "innerHTML" });
    } else {
      window.location.reload();
    }
  }

  // --- Drag & Drop U Placement (existing devices + template palette) ---
  let dragPayload = null;

  document.addEventListener("dragstart", (e) => {
    const devEl = e.target.closest("[data-drag-device-id]");
    if (devEl) {
      dragPayload = {
        kind: "device",
        deviceId: devEl.dataset.dragDeviceId,
        uHeight: parseInt(devEl.dataset.uHeight || "1", 10),
        rackId: devEl.closest("[data-rack-id]")?.dataset.rackId,
      };
      e.dataTransfer.effectAllowed = "move";
      e.dataTransfer.setData("text/plain", `device:${dragPayload.deviceId}`);
      devEl.classList.add("opacity-50");
      return;
    }

    const tmplEl = e.target.closest("[data-drag-template-id]");
    if (tmplEl) {
      dragPayload = {
        kind: "template",
        templateId: tmplEl.dataset.dragTemplateId,
        uHeight: parseInt(tmplEl.dataset.uHeight || "1", 10),
        model: tmplEl.dataset.templateModel || "Device",
      };
      e.dataTransfer.effectAllowed = "copy";
      e.dataTransfer.setData("text/plain", `template:${dragPayload.templateId}`);
    }
  });

  document.addEventListener("dragend", () => {
    document.querySelectorAll(".opacity-50").forEach((el) => el.classList.remove("opacity-50"));
    document.querySelectorAll(".drop-valid, .drop-invalid").forEach((el) => {
      el.classList.remove("drop-valid", "drop-invalid");
    });
    dragPayload = null;
  });

  document.addEventListener("dragover", (e) => {
    const slot = e.target.closest("[data-drop-u]");
    if (!slot || !dragPayload) return;
    e.preventDefault();
    e.dataTransfer.dropEffect = dragPayload.kind === "template" ? "copy" : "move";
    document.querySelectorAll(".drop-valid").forEach((el) => el.classList.remove("drop-valid"));
    slot.classList.add("drop-valid");
  });

  document.addEventListener("drop", (e) => {
    const slot = e.target.closest("[data-drop-u]");
    if (!slot || !dragPayload) return;
    e.preventDefault();
    slot.classList.remove("drop-valid");

    const targetU = parseInt(slot.dataset.dropU, 10);
    const face = slot.dataset.dropFace || "front";
    const rackId = slot.closest("[data-rack-id]")?.dataset.rackId;
    if (!rackId || !targetU) return;

    if (dragPayload.kind === "device") {
      const body = new URLSearchParams({ u_position: String(targetU), face });
      fetch(`/racks/${rackId}/devices/${dragPayload.deviceId}/move`, {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body,
      })
        .then(async (res) => {
          if (!res.ok) throw new Error(await res.text());
          refreshRackView(rackId);
        })
        .catch((err) => showToast(err.message || "Could not move device", true));
    } else if (dragPayload.kind === "template") {
      const body = new URLSearchParams({
        template_id: dragPayload.templateId,
        u_position: String(targetU),
        face,
      });
      fetch(`/racks/${rackId}/devices/from-template`, {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body,
      })
        .then(async (res) => {
          if (!res.ok) throw new Error(await res.text());
          refreshRackView(rackId);
        })
        .catch((err) => showToast(err.message || "Could not mount template", true));
    }
  });

  // --- Confirmation Dialog for Destructive / Control Actions ---
  document.addEventListener("submit", (e) => {
    const form = e.target.closest("form[data-confirm]");
    if (!form) return;
    if (!window.confirm(form.dataset.confirm)) {
      e.preventDefault();
    }
  });

  document.addEventListener("htmx:confirm", (e) => {
    const msg = e.detail?.elt?.dataset?.confirm;
    if (!msg) return;
    e.preventDefault();
    if (window.confirm(msg)) {
      e.detail.issueRequest(true);
    }
  });

  // --- Toast Helper ---
  function showToast(msg, isError) {
    let box = document.getElementById("bp-toast");
    if (!box) {
      box = document.createElement("div");
      box.id = "bp-toast";
      box.className = "fixed bottom-4 right-4 z-50 max-w-md rounded border px-4 py-2.5 text-sm shadow-xl font-mono";
      document.body.appendChild(box);
    }
    box.textContent = msg;
    box.className = isError
      ? "fixed bottom-4 right-4 z-50 max-w-md rounded border border-red-500/60 bg-red-950/95 px-4 py-2.5 text-sm text-red-100 shadow-xl font-mono"
      : "fixed bottom-4 right-4 z-50 max-w-md rounded border border-sky-500/50 bg-slate-900/95 px-4 py-2.5 text-sm text-sky-100 shadow-xl font-mono";
    box.hidden = false;
    clearTimeout(box._timer);
    box._timer = setTimeout(() => {
      box.hidden = true;
    }, 4000);
  }

  document.body.addEventListener("bp:toast", (e) => {
    if (e.detail && e.detail.message) {
      showToast(e.detail.message, Boolean(e.detail.error));
    }
  });

  // --- Live SSE Connection ---
  function connectSSE() {
    const sseEl = document.querySelector("[data-sse-url]");
    if (!sseEl) return;
    const url = sseEl.dataset.sseUrl;
    if (!url) return;

    let es = null;
    let backoff = 1500;

    function open() {
      es = new EventSource(url);
      const badge = document.getElementById("sse-status-dot");

      es.addEventListener("open", () => {
        backoff = 1500;
        if (badge) {
          badge.classList.remove("bg-amber-400", "bg-red-500");
          badge.classList.add("bg-emerald-400");
        }
      });

      const triggerRefresh = (topic) => {
        document.body.dispatchEvent(new CustomEvent("backplane:refresh", { detail: { topic } }));
      };

      es.addEventListener("live", () => triggerRefresh("live"));
      es.addEventListener("probes", () => triggerRefresh("probes"));

      es.addEventListener("error", () => {
        if (badge) {
          badge.classList.remove("bg-emerald-400");
          badge.classList.add("bg-amber-400");
        }
        es.close();
        setTimeout(open, backoff);
        backoff = Math.min(backoff * 1.6, 15000);
      });
    }

    open();
  }

  // --- Kiosk Live Clock ---
  function startClock() {
    const el = document.getElementById("kiosk-clock");
    if (!el) return;
    const tick = () => {
      const now = new Date();
      el.textContent = now.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
    };
    tick();
    setInterval(tick, 1000);
  }

  document.addEventListener("DOMContentLoaded", () => {
    drawRackCables(document);
    connectSSE();
    startClock();
  });

  document.body.addEventListener("htmx:afterSwap", () => {
    requestAnimationFrame(() => drawRackCables(document));
  });

  window.addEventListener("resize", () => {
    requestAnimationFrame(() => drawRackCables(document));
  });
})();
