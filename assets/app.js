(() => {
  "use strict";

  // --- Toast Notifications ---
  function showToast(msg, isError) {
    let box = document.getElementById("bp-toast");
    if (!box) {
      box = document.createElement("div");
      box.id = "bp-toast";
      document.body.appendChild(box);
    }
    box.textContent = msg;
    box.className = isError
      ? "fixed bottom-4 right-4 z-50 max-w-md rounded border border-bad/60 bg-[#241315] px-3.5 py-2 text-xs text-red-100 shadow-2xl font-mono"
      : "fixed bottom-4 right-4 z-50 max-w-md rounded border border-accent/50 bg-[#141c29] px-3.5 py-2 text-xs text-ink shadow-2xl font-mono";
    box.hidden = false;
    clearTimeout(box._timer);
    box._timer = setTimeout(() => {
      box.hidden = true;
    }, 3600);
  }

  // --- In-App Confirmation Modal (replaces browser window.confirm) ---
  let pendingConfirm = null;

  function openConfirmModal(message, onConfirm) {
    const modal = document.getElementById("bp-confirm-modal");
    const msgEl = document.getElementById("bp-confirm-message");
    const okBtn = document.getElementById("bp-confirm-ok");
    if (!modal || !msgEl || !okBtn) {
      if (window.confirm(message)) onConfirm();
      return;
    }
    pendingConfirm = onConfirm;
    msgEl.textContent = message;
    modal.hidden = false;
    okBtn.focus();
  }

  function closeConfirmModal() {
    const modal = document.getElementById("bp-confirm-modal");
    if (modal) modal.hidden = true;
    pendingConfirm = null;
  }

  document.addEventListener("click", (e) => {
    if (e.target.closest("[data-confirm-cancel]") || e.target.id === "bp-confirm-modal") {
      closeConfirmModal();
      return;
    }
    if (e.target.closest("#bp-confirm-ok")) {
      const fn = pendingConfirm;
      closeConfirmModal();
      if (fn) fn();
      return;
    }
  });

  document.addEventListener("submit", (e) => {
    const form = e.target.closest("form[data-confirm]");
    if (!form) return;
    if (form.dataset.confirmed === "1") {
      delete form.dataset.confirmed;
      return;
    }
    e.preventDefault();
    openConfirmModal(form.dataset.confirm, () => {
      form.dataset.confirmed = "1";
      form.requestSubmit();
    });
  });

  document.addEventListener("htmx:confirm", (e) => {
    const msg = e.detail?.elt?.dataset?.confirm;
    if (!msg) return;
    e.preventDefault();
    openConfirmModal(msg, () => {
      e.detail.issueRequest(true);
    });
  });

  // --- Copy to Clipboard ---
  document.addEventListener("click", (e) => {
    const btn = e.target.closest("[data-copy-text]");
    if (!btn) return;
    const raw = btn.dataset.copyText;
    const text = raw.startsWith("/") ? window.location.origin + raw : raw;
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(
        () => showToast("Copied link to clipboard", false),
        () => showToast("Copy failed", true)
      );
    } else {
      showToast(text, false);
    }
  });

  // --- Floating Live Port Hover Card ---
  let activeHoverPort = null;

  function showPortCard(portEl, evt) {
    const card = document.getElementById("bp-port-tooltip");
    if (!card || !portEl.dataset.portMeta) return;
    let info;
    try {
      info = JSON.parse(portEl.dataset.portMeta);
    } catch {
      return;
    }

    const stateColor = info.up
      ? info.speed >= 2500
        ? "text-fast"
        : info.speed >= 1000
          ? "text-good"
          : "text-warn"
      : "text-mute";

    const lines = [
      `<div class="flex items-center justify-between gap-4 border-b border-line pb-1.5 mb-1.5">
         <span class="font-medium text-ink">${escapeHTML(info.device)} · ${escapeHTML(info.port)}</span>
         <span class="font-mono text-[11px] ${stateColor}">${info.up ? `${info.speed} Mbps` : "Down"}</span>
       </div>`,
      `<div class="grid grid-cols-2 gap-x-4 gap-y-1 text-[11px] font-mono">
         <span class="text-mute">Connector</span><span class="text-right text-ink">${escapeHTML(info.kind || "RJ45")}</span>`,
    ];

    if (info.poe_w > 0) {
      lines.push(
        `<span class="text-mute">PoE draw</span><span class="text-right text-warn">${info.poe_w.toFixed(1)} W ${escapeHTML(info.poe_std || "")}</span>`
      );
    } else if (info.poe_enabled) {
      lines.push(`<span class="text-mute">PoE</span><span class="text-right text-mute">Ready</span>`);
    }

    if (info.rx || info.tx) {
      lines.push(
        `<span class="text-mute">Traffic</span><span class="text-right text-ink">${escapeHTML(info.rx)} / ${escapeHTML(info.tx)}</span>`
      );
    }
    lines.push(`</div>`);

    if (info.client) {
      lines.push(
        `<div class="mt-2 border-t border-line pt-1.5 text-[11px]">
           <div class="text-ink font-medium">${escapeHTML(info.client)}</div>
           <div class="font-mono text-mute">${escapeHTML(info.client_ip || "")}${info.client_mac ? "  " + escapeHTML(info.client_mac) : ""}</div>
         </div>`
      );
    }

    card.innerHTML = lines.join("");
    card.hidden = false;
    positionPortCard(card, evt);
  }

  function positionPortCard(card, evt) {
    const pad = 14;
    const vw = window.innerWidth;
    const vh = window.innerHeight;
    const rect = card.getBoundingClientRect();
    let x = evt.clientX + pad;
    let y = evt.clientY + pad;
    if (x + rect.width > vw - 12) x = evt.clientX - rect.width - pad;
    if (y + rect.height > vh - 12) y = evt.clientY - rect.height - pad;
    card.style.left = `${Math.max(8, x)}px`;
    card.style.top = `${Math.max(8, y)}px`;
  }

  function hidePortCard() {
    const card = document.getElementById("bp-port-tooltip");
    if (card) card.hidden = true;
    activeHoverPort = null;
  }

  function escapeHTML(str) {
    return String(str || "")
      .replaceAll("&", "&amp;")
      .replaceAll("<", "&lt;")
      .replaceAll(">", "&gt;")
      .replaceAll('"', "&quot;");
  }

  document.addEventListener("mouseover", (e) => {
    const portEl = e.target.closest("[data-port-meta]");
    if (portEl) {
      activeHoverPort = portEl;
      showPortCard(portEl, e);
      return;
    }
    const cableRow = e.target.closest("[data-highlight-cable]");
    if (cableRow) {
      document.querySelectorAll("[data-rack-canvas]").forEach((canvas) => {
        highlightCable(canvas, cableRow.dataset.highlightCable, true);
      });
    }
  });

  document.addEventListener("mousemove", (e) => {
    if (activeHoverPort) {
      const card = document.getElementById("bp-port-tooltip");
      if (card && !card.hidden) positionPortCard(card, e);
    }
    if (patchState.active && patchState.portAEl && patchState.canvas) {
      drawRubberBandCable(patchState.canvas, patchState.portAEl, e);
    }
  });

  document.addEventListener("mouseout", (e) => {
    if (e.target.closest("[data-port-meta]")) {
      hidePortCard();
    }
    const cableRow = e.target.closest("[data-highlight-cable]");
    if (cableRow) {
      document.querySelectorAll("[data-rack-canvas]").forEach((canvas) => {
        highlightCable(canvas, cableRow.dataset.highlightCable, false);
      });
    }
  });

  // --- SVG Patch Cable Renderer + Live Rubber-Band Patch Mode ---
  let cablesVisible = true;

  function drawRackCables(root) {
    const scope = root || document;
    const canvases = scope.querySelectorAll
      ? scope.querySelectorAll("[data-rack-canvas]")
      : [];

    canvases.forEach((canvas) => {
      const svg = canvas.querySelector("[data-cable-svg]");
      if (!svg) return;

      svg.style.display = cablesVisible ? "block" : "none";

      let cables = [];
      try {
        cables = JSON.parse(canvas.dataset.cables || "[]");
      } catch {
        return;
      }

      const sRect = svg.getBoundingClientRect();
      if (sRect.width === 0 || sRect.height === 0) return;

      svg.setAttribute("width", String(sRect.width));
      svg.setAttribute("height", String(sRect.height));
      svg.setAttribute("viewBox", `0 0 ${sRect.width} ${sRect.height}`);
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
        const x1 = rA.left - sRect.left + rA.width / 2;
        const y1 = rA.top - sRect.top + rA.height / 2;
        const x2 = rB.left - sRect.left + rB.width / 2;
        const y2 = rB.top - sRect.top + rB.height / 2;

        const dy = Math.abs(y2 - y1);
        const side = idx % 2 === 0 ? -1 : 1;
        const bow = Math.min(82, 18 + dy * 0.16 + (idx % 4) * 8);
        const cx1 = x1 + side * bow;
        const cy1 = y1 + (y2 - y1) * 0.28;
        const cx2 = x2 + side * bow;
        const cy2 = y2 - (y2 - y1) * 0.28;

        // Subtle dark casing behind each cable so crossings stay legible over aluminum & dark steel.
        const casing = document.createElementNS(ns, "path");
        casing.setAttribute("d", `M ${x1} ${y1} C ${cx1} ${cy1}, ${cx2} ${cy2}, ${x2} ${y2}`);
        casing.setAttribute("stroke", "rgba(7, 9, 12, 0.72)");
        casing.setAttribute("stroke-width", "4");
        casing.setAttribute("fill", "none");
        casing.setAttribute("stroke-linecap", "round");
        casing.setAttribute("pointer-events", "none");
        svg.appendChild(casing);

        const path = document.createElementNS(ns, "path");
        path.setAttribute("d", `M ${x1} ${y1} C ${cx1} ${cy1}, ${cx2} ${cy2}, ${x2} ${y2}`);
        path.setAttribute("stroke", c.color || "#2f7cf6");
        path.setAttribute("stroke-width", "2.1");
        path.setAttribute("opacity", "0.88");
        path.setAttribute("class", "cable-path");
        path.dataset.cableId = String(c.id);

        const title = document.createElementNS(ns, "title");
        title.textContent = `${c.label || c.cable_type}: ${c.device_a}:${c.port_a} — ${c.device_b}:${c.port_b}`;
        path.appendChild(title);

        path.addEventListener("mouseenter", () => highlightCable(canvas, String(c.id), true));
        path.addEventListener("mouseleave", () => highlightCable(canvas, String(c.id), false));
        svg.appendChild(path);

        // Endpoint plug caps
        for (const [cx, cy] of [[x1, y1], [x2, y2]]) {
          const dot = document.createElementNS(ns, "circle");
          dot.setAttribute("cx", String(cx));
          dot.setAttribute("cy", String(cy));
          dot.setAttribute("r", "2.6");
          dot.setAttribute("fill", c.color || "#2f7cf6");
          dot.setAttribute("stroke", "#0b0d10");
          dot.setAttribute("stroke-width", "1");
          dot.setAttribute("pointer-events", "none");
          svg.appendChild(dot);
        }

        elA.classList.add("port-cabled");
        elA.style.setProperty("--cable-color", c.color || "#2f7cf6");
        elB.classList.add("port-cabled");
        elB.style.setProperty("--cable-color", c.color || "#2f7cf6");
      });
    });
  }

  function drawRubberBandCable(canvas, portAEl, evt) {
    const svg = canvas.querySelector("[data-cable-svg]");
    if (!svg) return;
    svg.style.display = "block";
    const sRect = svg.getBoundingClientRect();
    const rA = portAEl.getBoundingClientRect();
    const x1 = rA.left - sRect.left + rA.width / 2;
    const y1 = rA.top - sRect.top + rA.height / 2;
    const x2 = evt.clientX - sRect.left;
    const y2 = evt.clientY - sRect.top;

    let livePath = svg.querySelector("[data-live-rubber-band]");
    if (!livePath) {
      livePath = document.createElementNS("http://www.w3.org/2000/svg", "path");
      livePath.dataset.liveRubberBand = "1";
      livePath.setAttribute("class", "cable-path-live");
      livePath.setAttribute("stroke-width", "2.6");
      svg.appendChild(livePath);
    }
    const color = document.getElementById("patch-cable-color")?.value || "#2f7cf6";
    const midY = (y1 + y2) / 2;
    livePath.setAttribute("stroke", color);
    livePath.setAttribute("d", `M ${x1} ${y1} C ${x1} ${midY}, ${x2} ${midY}, ${x2} ${y2}`);
  }

  function clearRubberBand() {
    document.querySelectorAll("[data-live-rubber-band]").forEach((el) => el.remove());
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

  const patchState = {
    active: false,
    portA: null,
    portAEl: null,
    portALabel: "",
    canvas: null,
  };

  function setPatchMode(on) {
    patchState.active = on;
    patchState.portA = null;
    patchState.portAEl = null;
    patchState.portALabel = "";
    patchState.canvas = null;
    clearRubberBand();
    document.querySelectorAll(".port-selected").forEach((el) => el.classList.remove("port-selected"));

    const btn = document.querySelector("[data-toggle-patch-mode]");
    if (btn) {
      btn.classList.toggle("bg-accent", on);
      btn.classList.toggle("text-white", on);
      btn.classList.toggle("border-accent", on);
    }
    const bar = document.getElementById("patch-toolbar");
    if (bar) bar.hidden = !on;
    const status = document.getElementById("patch-mode-status");
    if (status) {
      status.textContent = on ? "Select starting port" : "";
    }
  }

  function refreshRackElevations(rackId) {
    const el = document.getElementById("rack-elevations-live");
    if (el && window.htmx) {
      const url = el.getAttribute("hx-get") || `/racks/${rackId}/fragment`;
      window.htmx.ajax("GET", url, { target: "#rack-elevations-live", swap: "innerHTML" });
    } else {
      window.location.reload();
    }
  }

  // --- Selection, Patching, Cables, Zoom & Palette Filter Clicks ---
  document.addEventListener("click", (e) => {
    const toggleCablesBtn = e.target.closest("[data-toggle-cables]");
    if (toggleCablesBtn) {
      cablesVisible = !cablesVisible;
      toggleCablesBtn.classList.toggle("text-ink", cablesVisible);
      toggleCablesBtn.classList.toggle("text-mute", !cablesVisible);
      toggleCablesBtn.setAttribute("aria-pressed", String(cablesVisible));
      drawRackCables(document);
      return;
    }

    const togglePatchBtn = e.target.closest("[data-toggle-patch-mode]");
    if (togglePatchBtn) {
      setPatchMode(!patchState.active);
      return;
    }

    const cancelPatchBtn = e.target.closest("[data-cancel-patch]");
    if (cancelPatchBtn) {
      setPatchMode(false);
      return;
    }

    // Color swatch buttons in patch toolbar
    const colorSwatch = e.target.closest("[data-patch-color]");
    if (colorSwatch) {
      const hidden = document.getElementById("patch-cable-color");
      if (hidden) hidden.value = colorSwatch.dataset.patchColor;
      document.querySelectorAll("[data-patch-color]").forEach((s) => {
        s.classList.toggle("ring-2", s === colorSwatch);
        s.classList.toggle("ring-white", s === colorSwatch);
      });
      return;
    }

    // Zoom controls
    const zoomBtn = e.target.closest("[data-rack-zoom]");
    if (zoomBtn) {
      const scale = zoomBtn.dataset.rackZoom;
      applyZoom(scale);
      return;
    }

    // Palette category filters
    const filterBtn = e.target.closest("[data-palette-filter]");
    if (filterBtn) {
      const cat = filterBtn.dataset.paletteFilter;
      document.querySelectorAll("[data-palette-filter]").forEach((b) => {
        const active = b === filterBtn;
        b.classList.toggle("bg-raised", active);
        b.classList.toggle("text-ink", active);
        b.classList.toggle("text-mute", !active);
      });
      const container = document.getElementById("hardware-palette");
      if (container) {
        container.dataset.activeCategory = cat;
        filterHardwarePalette();
      }
      return;
    }

    // Port clicks (either Patch Mode or Inspector selection)
    const portBtn = e.target.closest("[data-port-id]");
    if (portBtn) {
      if (patchState.active) {
        e.preventDefault();
        e.stopPropagation();
        const pid = portBtn.dataset.portId;
        const label = portBtn.dataset.portLabel || `Port ${pid}`;
        const canvas = portBtn.closest("[data-rack-canvas]");
        const rackId = canvas?.dataset.rackId;
        if (!rackId) return;

        if (!patchState.portA) {
          patchState.portA = pid;
          patchState.portAEl = portBtn;
          patchState.portALabel = label;
          patchState.canvas = canvas;
          portBtn.classList.add("port-selected");
          const status = document.getElementById("patch-mode-status");
          if (status) status.textContent = `${label} selected — click destination port`;
          return;
        }
        if (patchState.portA === pid) {
          setPatchMode(true);
          return;
        }

        const color = document.getElementById("patch-cable-color")?.value || "#2f7cf6";
        const cableType = document.getElementById("patch-cable-type")?.value || "cat6";
        const body = new URLSearchParams({
          port_a_id: patchState.portA,
          port_b_id: pid,
          cable_type: cableType,
          color,
          label: `${patchState.portALabel} to ${label}`,
        });

        fetch(`/racks/${rackId}/cables`, {
          method: "POST",
          headers: { "Content-Type": "application/x-www-form-urlencoded" },
          body,
        })
          .then((res) => {
            if (!res.ok) throw new Error("Could not patch cable");
            showToast(`Patched ${patchState.portALabel} to ${label}`, false);
            setPatchMode(true);
            refreshRackElevations(rackId);
          })
          .catch((err) => showToast(err.message, true));
        return;
      }

      // Normal inspection click: mark selected port
      document.querySelectorAll(".port-selected, .device-selected").forEach((el) => {
        el.classList.remove("port-selected", "device-selected");
      });
      portBtn.classList.add("port-selected");
      return;
    }

    // Device click: highlight selected unit
    const devUnit = e.target.closest(".rack-device-unit");
    if (devUnit && !e.target.closest("[data-port-id]")) {
      document.querySelectorAll(".port-selected, .device-selected").forEach((el) => {
        el.classList.remove("port-selected", "device-selected");
      });
      devUnit.classList.add("device-selected");
    }
  });

  function applyZoom(scale) {
    const stage = document.getElementById("rack-zoom-stage");
    if (!stage) return;
    stage.style.zoom = scale;
    try {
      sessionStorage.setItem("bp_rack_zoom", scale);
    } catch {
      // ignore
    }
    document.querySelectorAll("[data-rack-zoom]").forEach((b) => {
      const active = b.dataset.rackZoom === scale;
      b.classList.toggle("bg-raised", active);
      b.classList.toggle("text-ink", active);
      b.classList.toggle("text-mute", !active);
    });
    requestAnimationFrame(() => drawRackCables(document));
  }

  // --- Hardware Palette Search + Category Filter ---
  function filterHardwarePalette() {
    const container = document.getElementById("hardware-palette");
    if (!container) return;
    const query = (document.getElementById("palette-search")?.value || "").trim().toLowerCase();
    const cat = container.dataset.activeCategory || "all";

    container.querySelectorAll("[data-palette-item]").forEach((item) => {
      const text = (item.dataset.searchText || "").toLowerCase();
      const group = item.dataset.catGroup || "other";
      const matchText = !query || text.includes(query);
      const matchCat = cat === "all" || group === cat;
      item.hidden = !(matchText && matchCat);
    });
  }

  document.addEventListener("input", (e) => {
    if (e.target.id === "palette-search") {
      filterHardwarePalette();
    }
  });

  // --- Multi-U Footprint Drag & Drop ---
  let dragPayload = null;

  function clearDropHighlights() {
    document.querySelectorAll(".drop-valid, .drop-invalid").forEach((el) => {
      el.classList.remove("drop-valid", "drop-invalid");
    });
  }

  function evaluateFootprint(canvas, startU, uHeight, excludeDeviceId) {
    const maxU = parseInt(canvas.dataset.uHeight || "42", 10);
    const topU = startU + uHeight - 1;
    let valid = startU >= 1 && topU <= maxU;

    const slots = [];
    for (let u = startU; u <= topU; u++) {
      const emptyEl = canvas.querySelector(`[data-drop-u="${u}"]`);
      if (emptyEl) {
        slots.push(emptyEl);
      } else {
        // Check if occupied by the same device being moved
        const occ = canvas.querySelector(`[data-drag-device-id="${excludeDeviceId}"]`);
        if (occ) {
          const dPos = parseInt(occ.dataset.uPosition || "0", 10);
          const dH = parseInt(occ.dataset.uHeight || "1", 10);
          if (u >= dPos && u < dPos + dH) {
            continue;
          }
        }
        valid = false;
      }
    }
    return { valid, slots };
  }

  document.addEventListener("dragstart", (e) => {
    const devEl = e.target.closest("[data-drag-device-id]");
    if (devEl) {
      dragPayload = {
        kind: "device",
        deviceId: devEl.dataset.dragDeviceId,
        uHeight: parseInt(devEl.dataset.uHeight || "1", 10),
        rackId: devEl.closest("[data-rack-canvas]")?.dataset.rackId,
      };
      e.dataTransfer.effectAllowed = "move";
      e.dataTransfer.setData("text/plain", `device:${dragPayload.deviceId}`);
      devEl.classList.add("opacity-45");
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
    document.querySelectorAll(".opacity-45").forEach((el) => el.classList.remove("opacity-45"));
    clearDropHighlights();
    dragPayload = null;
  });

  document.addEventListener("dragover", (e) => {
    const slot = e.target.closest("[data-drop-u]");
    if (!slot || !dragPayload) return;
    e.preventDefault();
    const canvas = slot.closest("[data-rack-canvas]");
    if (!canvas) return;

    const targetU = parseInt(slot.dataset.dropU, 10);
    const { valid, slots } = evaluateFootprint(canvas, targetU, dragPayload.uHeight, dragPayload.deviceId || "");

    clearDropHighlights();
    e.dataTransfer.dropEffect = valid ? (dragPayload.kind === "template" ? "copy" : "move") : "none";
    slots.forEach((s) => s.classList.add(valid ? "drop-valid" : "drop-invalid"));
  });

  document.addEventListener("drop", (e) => {
    const slot = e.target.closest("[data-drop-u]");
    if (!slot || !dragPayload) return;
    e.preventDefault();
    const canvas = slot.closest("[data-rack-canvas]");
    clearDropHighlights();
    if (!canvas) return;

    const targetU = parseInt(slot.dataset.dropU, 10);
    const face = slot.dataset.dropFace || "front";
    const rackId = canvas.dataset.rackId;
    if (!rackId || !targetU) return;

    const { valid } = evaluateFootprint(canvas, targetU, dragPayload.uHeight, dragPayload.deviceId || "");
    if (!valid) {
      showToast(`Does not fit at U${targetU} (needs ${dragPayload.uHeight}U clear)`, true);
      return;
    }

    if (dragPayload.kind === "device") {
      const body = new URLSearchParams({ u_position: String(targetU), face });
      fetch(`/racks/${rackId}/devices/${dragPayload.deviceId}/move`, {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body,
      })
        .then(async (res) => {
          if (!res.ok) throw new Error(await res.text());
          showToast(`Moved to U${targetU}`, false);
          refreshRackElevations(rackId);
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
          showToast(`Mounted ${dragPayload.model} at U${targetU}`, false);
          refreshRackElevations(rackId);
        })
        .catch((err) => showToast(err.message || "Could not mount device", true));
    }
  });

  // --- Dynamic Add-Widget Form Field Visibility ---
  function syncWidgetFormFields() {
    const sel = document.getElementById("widget-kind-select");
    if (!sel) return;
    const kind = sel.value;
    document.querySelectorAll("[data-widget-for]").forEach((el) => {
      const allowed = (el.dataset.widgetFor || "").split(",");
      el.hidden = !allowed.includes(kind);
    });
  }

  document.addEventListener("change", (e) => {
    if (e.target.id === "widget-kind-select") {
      syncWidgetFormFields();
    }
  });

  // --- Keyboard Shortcuts in Rack Studio ---
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      closeConfirmModal();
      if (patchState.active) setPatchMode(false);
      hidePortCard();
      return;
    }

    const tag = (e.target?.tagName || "").toLowerCase();
    if (tag === "input" || tag === "textarea" || tag === "select" || e.metaKey || e.ctrlKey || e.altKey) {
      return;
    }

    if (e.key === "/") {
      const search = document.getElementById("palette-search");
      if (search) {
        e.preventDefault();
        search.focus();
      }
      return;
    }

    const rackStudio = document.getElementById("rack-studio");
    if (!rackStudio) return;
    const rackId = rackStudio.dataset.rackId;
    if (!rackId) return;

    switch (e.key.toLowerCase()) {
      case "f":
        window.location.href = `/racks/${rackId}?face=front`;
        break;
      case "r":
        window.location.href = `/racks/${rackId}?face=rear`;
        break;
      case "s":
        window.location.href = `/racks/${rackId}?face=split`;
        break;
      case "c":
        document.querySelector("[data-toggle-cables]")?.click();
        break;
      case "p":
        setPatchMode(!patchState.active);
        break;
    }
  });

  // --- Live SSE Connection ---
  function connectSSE() {
    const sseEl = document.querySelector("[data-sse-url]");
    if (!sseEl) return;
    const url = sseEl.dataset.sseUrl;
    if (!url) return;

    let backoff = 1500;
    function open() {
      const es = new EventSource(url);
      const dot = document.getElementById("sse-status-dot");
      const label = document.getElementById("sse-status-label");

      es.addEventListener("open", () => {
        backoff = 1500;
        if (dot) {
          dot.classList.remove("bg-warn", "bg-bad");
          dot.classList.add("bg-good", "sse-live");
        }
        if (label) label.textContent = "Live";
      });

      const triggerRefresh = (topic) => {
        document.body.dispatchEvent(new CustomEvent("backplane:refresh", { detail: { topic } }));
      };

      es.addEventListener("live", () => triggerRefresh("live"));
      es.addEventListener("probes", () => triggerRefresh("probes"));

      es.addEventListener("error", () => {
        if (dot) {
          dot.classList.remove("bg-good", "sse-live");
          dot.classList.add("bg-warn");
        }
        if (label) label.textContent = "Reconnecting";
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
      el.textContent = new Date().toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
    };
    tick();
    setInterval(tick, 1000);
  }

  document.addEventListener("DOMContentLoaded", () => {
    try {
      const savedZoom = sessionStorage.getItem("bp_rack_zoom");
      if (savedZoom) applyZoom(savedZoom);
    } catch {
      // ignore
    }
    drawRackCables(document);
    syncWidgetFormFields();
    connectSSE();
    startClock();
  });

  document.addEventListener("htmx:afterSwap", () => {
    requestAnimationFrame(() => drawRackCables(document));
  });

  window.addEventListener("resize", () => {
    requestAnimationFrame(() => drawRackCables(document));
  });
})();
