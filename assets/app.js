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
      ? "fixed bottom-18 left-4 right-4 md:bottom-4 md:left-auto z-50 md:max-w-md rounded-lg bg-[#4a2130] px-4 py-3 text-sm text-ink shadow-2xl"
      : "fixed bottom-18 left-4 right-4 md:bottom-4 md:left-auto z-50 md:max-w-md rounded-lg bg-[#1d4a72] px-4 py-3 text-sm text-ink shadow-2xl";
    box.hidden = false;
    clearTimeout(box._timer);
    box._timer = setTimeout(() => {
      box.hidden = true;
    }, 3600);
  }

  // --- In-App Confirmation Modal (replaces browser window.confirm) ---
  let pendingConfirm = null;
  let pendingCancel = null;
  let pendingConfirmRequiresTOTP = false;
  let confirmRestoreFocus = null;
  let fleetRefreshDeferred = false;

  function isConfirmModalOpen() {
    const modal = document.getElementById("bp-confirm-modal");
    return Boolean(modal && !modal.hidden);
  }

  function openConfirmModal(message, onConfirm, requireTOTP = false, onCancel = null) {
    const modal = document.getElementById("bp-confirm-modal");
    const msgEl = document.getElementById("bp-confirm-message");
    const okBtn = document.getElementById("bp-confirm-ok");
    const totpWrap = document.getElementById("bp-confirm-totp-wrap");
    const totpInput = document.getElementById("bp-confirm-totp-input");
    if (!modal || !msgEl || !okBtn) {
      if (window.confirm(message)) onConfirm("");
      else if (onCancel) onCancel();
      return;
    }
    if (pendingCancel) {
      const prevCancel = pendingCancel;
      pendingCancel = null;
      prevCancel();
    }
    confirmRestoreFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    pendingConfirm = onConfirm;
    pendingCancel = onCancel;
    pendingConfirmRequiresTOTP = Boolean(requireTOTP && totpWrap && totpInput);
    msgEl.textContent = message;
    if (totpWrap && totpInput) {
      totpWrap.hidden = !pendingConfirmRequiresTOTP;
      totpInput.value = "";
    }
    modal.hidden = false;
    if (pendingConfirmRequiresTOTP && totpInput) {
      totpInput.focus();
    } else {
      const cancelBtn = document.getElementById("bp-confirm-cancel-btn") || modal.querySelector("[data-confirm-cancel]");
      (cancelBtn || okBtn).focus();
    }
  }

  // outcome is "cancel" (user dismissed), "confirm" (caller runs the confirm
  // callback itself), or "lock" (session locked: drop the pending request but
  // don't resume deferred Fleet refreshes until unlock).
  function closeConfirmModal(outcome = "cancel") {
    const cancelled = outcome === "cancel";
    const modal = document.getElementById("bp-confirm-modal");
    const wasOpen = modal && !modal.hidden;
    if (modal) modal.hidden = true;
    const cancelFn = pendingCancel;
    pendingConfirm = null;
    pendingCancel = null;
    pendingConfirmRequiresTOTP = false;
    if (outcome !== "confirm" && cancelFn) cancelFn();
    const totpWrap = document.getElementById("bp-confirm-totp-wrap");
    const totpInput = document.getElementById("bp-confirm-totp-input");
    if (totpWrap) totpWrap.hidden = true;
    if (totpInput) totpInput.value = "";
    if (wasOpen && confirmRestoreFocus && document.contains(confirmRestoreFocus)) {
      confirmRestoreFocus.focus();
    }
    confirmRestoreFocus = null;
    if (!wasOpen) return;
    if (!cancelled) {
      fleetRefreshDeferred = false;
      return;
    }
    if (fleetRefreshDeferred) {
      fleetRefreshDeferred = false;
      scheduleFleetLiveRefresh();
    }
  }

  function setHiddenField(form, name, value) {
    let inp = form.querySelector(`input[name="${name}"]`);
    if (!inp) {
      inp = document.createElement("input");
      inp.type = "hidden";
      inp.name = name;
      form.appendChild(inp);
    }
    inp.value = value;
  }

  function isHTMXForm(el) {
    return (
      el.hasAttribute("hx-post") ||
      el.hasAttribute("hx-put") ||
      el.hasAttribute("hx-patch") ||
      el.hasAttribute("hx-delete") ||
      el.hasAttribute("hx-get")
    );
  }

  document.addEventListener("click", (e) => {
    if (e.target.closest("[data-confirm-cancel]") || e.target.id === "bp-confirm-modal") {
      closeConfirmModal("cancel");
      return;
    }
    if (e.target.closest("#bp-confirm-ok")) {
      let totpVal = "";
      if (pendingConfirmRequiresTOTP) {
        const totpInput = document.getElementById("bp-confirm-totp-input");
        totpVal = totpInput?.value?.trim() || "";
        if (!totpVal) {
          showToast("Enter your 6-digit 2FA code to confirm", true);
          totpInput?.focus();
          return;
        }
      }
      const fn = pendingConfirm;
      closeConfirmModal("confirm");
      if (fn) fn(totpVal);
      return;
    }
  });

  document.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && e.target?.id === "bp-confirm-totp-input" && isConfirmModalOpen()) {
      e.preventDefault();
      document.getElementById("bp-confirm-ok")?.click();
    }
  });

  // Native non-HTMX form confirmation (skip HTMX forms so htmx:confirm handles them once).
  document.addEventListener("submit", (e) => {
    const form = e.target.closest("form[data-confirm]");
    if (!form || isHTMXForm(form)) return;
    if (form.dataset.confirmed === "1") {
      delete form.dataset.confirmed;
      return;
    }
    e.preventDefault();
    const needTOTP = form.dataset.confirmTotp === "true";
    openConfirmModal(
      form.dataset.confirm,
      (totpCode) => {
        if (needTOTP && totpCode) setHiddenField(form, "totp_code", totpCode);
        form.dataset.confirmed = "1";
        form.requestSubmit();
      },
      needTOTP
    );
  });

  // hx-confirm opens the in-app modal (optionally asking for a TOTP code) instead of window.confirm.
  // The request body is already serialized at this point, so the code goes straight into it.
  document.addEventListener("htmx:confirm", (e) => {
    const elt = e.target;
    const ctx = e.detail?.ctx;
    const msg = ctx?.confirm;
    if (!elt || !msg) return;
    e.preventDefault();
    const needTOTP = elt.dataset?.confirmTotp === "true";
    openConfirmModal(
      msg,
      (totpCode) => {
        if (needTOTP && totpCode && typeof ctx.request?.body?.set === "function") {
          ctx.request.body.set("totp_code", totpCode);
        }
        e.detail.issueRequest();
      },
      needTOTP,
      () => e.detail.dropRequest()
    );
  });

  let lastPortClickTs = -1000;
  let lastChildClickTs = -1000;

  // Prevent parent device inspector HTMX requests when clicking a nested port, hosted child device, or while in Patch Mode.
  document.addEventListener("htmx:before:request", (e) => {
    const elt = e.target;
    if (!elt || !elt.closest) return;
    if (
      patchState.active &&
      (elt.matches("[data-port-id]") || elt.classList.contains("rack-device-unit") || elt.matches("[data-child-device-id]"))
    ) {
      e.preventDefault();
      return;
    }
    const origTarget = e.detail?.ctx?.sourceEvent?.target;
    if (elt.matches("[data-child-device-id]")) {
      if (
        (origTarget && origTarget.closest && origTarget.closest("[data-port-id]")) ||
        performance.now() - lastPortClickTs < 250
      ) {
        e.preventDefault();
      }
      return;
    }
    if (elt.classList.contains("rack-device-unit")) {
      if (
        (origTarget && origTarget.closest && (origTarget.closest("[data-port-id]") || origTarget.closest("[data-child-device-id]"))) ||
        performance.now() - lastPortClickTs < 250 ||
        performance.now() - lastChildClickTs < 250
      ) {
        e.preventDefault();
      }
    }
  });

  // --- Delegated Auto-Submit, Connector-Aware Speed Sync, Copy & Next-Free-IP ---
  const PORT_KIND_DEFAULT_SPEED = {
    rj45: "1000",
    sfp: "1000",
    sfp_plus: "10000",
    sfp28: "25000",
    qsfp: "40000",
    keystone: "0",
    console: "0",
    power: "0",
  };

  document.addEventListener("change", (e) => {
    const auto = e.target.closest("[data-auto-submit]");
    if (auto && auto.form) {
      auto.form.requestSubmit();
      return;
    }
    const kindSync = e.target.closest("[data-port-kind-speed-sync]");
    if (kindSync && kindSync.form) {
      const speedSel = kindSync.form.querySelector("[data-port-speed-target]");
      const defSpeed = PORT_KIND_DEFAULT_SPEED[kindSync.value];
      if (speedSel && defSpeed !== undefined) {
        speedSel.value = defSpeed;
      }
      const sideSel = kindSync.form.querySelector('select[name="port_face"]');
      if (sideSel && kindSync.value === "keystone") {
        sideSel.value = "both";
      }
      return;
    }
    if (e.target.id === "widget-kind-select") {
      syncWidgetFormFields();
    }
  });

  document.addEventListener("click", (e) => {
    const copyBtn = e.target.closest("[data-copy-text]");
    if (copyBtn) {
      const raw = copyBtn.dataset.copyText;
      const text = raw.startsWith("/") ? window.location.origin + raw : raw;
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text).then(
          () => showToast("Copied", false),
          () => showToast("Copy failed", true)
        );
      } else {
        showToast(text, false);
      }
      return;
    }

    const nextIPBtn = e.target.closest("[data-next-free-ip]");
    if (nextIPBtn) {
      const url = nextIPBtn.dataset.nextFreeIp;
      fetch(url, { headers: { Accept: "application/json" } })
        .then(async (res) => {
          if (isTurnedAway(res)) return null;
          if (!res.ok) throw new Error(await res.text());
          return res.json();
        })
        .then((data) => {
          const input = document.getElementById("ipam-new-ip");
          if (input && data?.ip) {
            input.value = data.ip;
            input.focus();
            showToast(`Next available IP: ${data.ip}`, false);
          }
        })
        .catch((err) => showToast(err.message || "No free IP found", true));
      return;
    }

    const pngBtn = e.target.closest("[data-picture-png]");
    if (pngBtn) {
      const focused = document.activeElement === pngBtn;
      pngBtn.disabled = true; // which also takes the focus away
      downloadPNG(pngBtn.form)
        .catch(() => showToast("The PNG couldn't be made. Try again, or reload the page.", true))
        .finally(() => {
          pngBtn.disabled = false;
          if (focused && document.activeElement === document.body) pngBtn.focus();
        });
    }
  });

  // downloadPNG draws the SVG that a form asks for at twice its size and saves it as a PNG.
  async function downloadPNG(form) {
    const res = await fetch(`${form.action}?${new URLSearchParams(new FormData(form))}`, {
      headers: { "HX-Request": "true" }, // a refusal instead of the lock or sign-in page
    });
    if (isTurnedAway(res)) return;
    if (!res.ok) throw new Error(`status ${res.status}`);
    const name = /filename="(.+)\.svg"/.exec(res.headers.get("Content-Disposition"))[1];
    const img = new Image();
    img.src = "data:image/svg+xml," + encodeURIComponent(await res.text());
    await img.decode();
    const canvas = document.createElement("canvas");
    canvas.width = img.naturalWidth * 2;
    canvas.height = img.naturalHeight * 2;
    canvas.getContext("2d").drawImage(img, 0, 0, canvas.width, canvas.height);
    const png = await new Promise((resolve) => canvas.toBlob(resolve, "image/png"));
    const link = document.createElement("a");
    link.href = URL.createObjectURL(png);
    link.download = `${name}.png`;
    link.click();
    setTimeout(() => URL.revokeObjectURL(link.href), 60000);
  }

  // --- Floating Live Port Hover Card ---
  let activeHoverPort = null;
  let lastPointerEvt = null;

  function formatSpeedMbps(mbps) {
    if (!mbps || mbps <= 0) return "";
    if (mbps >= 1000 && mbps % 1000 === 0) return `${mbps / 1000}G`;
    if (mbps >= 1000) return `${(mbps / 1000).toFixed(1)}G`;
    return `${mbps}M`;
  }

  function speedColorClass(mbps) {
    if (mbps >= 10000) return "text-fast";
    if (mbps >= 2500) return "text-accent";
    if (mbps >= 1000) return "text-good";
    return "text-warn";
  }

  function formatCableType(ct) {
    switch (String(ct || "").trim().toLowerCase()) {
      case "cat5e":
        return "Cat5e";
      case "cat6":
        return "Cat6";
      case "cat6a":
        return "Cat6a";
      case "dac":
        return "10G DAC";
      case "fiber_om4":
        return "Fiber OM4";
      case "fiber_os2":
        return "Fiber OS2";
      case "coax":
        return "Coax";
      case "power":
        return "Power";
      case "console":
        return "Console";
      case "other":
        return "Other";
      default:
        return String(ct || "").replaceAll("_", " ").toUpperCase();
    }
  }

  function safeCableColor(col) {
    return /^#[0-9a-fA-F]{3,8}$/.test(String(col || "").trim()) ? String(col).trim() : "#2f7cf6";
  }

  function isDarkCableColor(col) {
    let hex = safeCableColor(col).slice(1);
    if (hex.length === 3 || hex.length === 4) {
      hex = hex[0] + hex[0] + hex[1] + hex[1] + hex[2] + hex[2];
    }
    if (hex.length < 6) return false;
    const r = parseInt(hex.slice(0, 2), 16);
    const g = parseInt(hex.slice(2, 4), 16);
    const b = parseInt(hex.slice(4, 6), 16);
    return 0.2126 * r + 0.7152 * g + 0.0722 * b < 46;
  }

  function cableAccentColor(col) {
    const c = safeCableColor(col);
    return isDarkCableColor(c) ? "#94a3b8" : c;
  }

  function renderPortCardHTML(info, trace) {
    const hasLive = Boolean(info.live || info.up || info.admin_disabled || info.speed > 0);
    let stateColor = "text-mute";
    let stateText = "";
    if (hasLive) {
      stateColor = info.admin_disabled
        ? "text-bad"
        : info.up
          ? speedColorClass(info.speed)
          : "text-mute";
      stateText = info.admin_disabled ? "Disabled" : info.up ? formatSpeedMbps(info.speed) : "Down";
    } else if (info.rated_speed > 0) {
      stateColor = speedColorClass(info.rated_speed);
      stateText = formatSpeedMbps(info.rated_speed);
    }

    const facts = [];
    const fact = (name, value, cls = "") => facts.push(`<dt>${name}</dt><dd class="${cls}">${escapeHTML(value)}</dd>`);

    fact("Connector", info.kind || "RJ45");
    if (info.rated_speed > 0) {
      fact("Port speed", formatSpeedMbps(info.rated_speed), speedColorClass(info.rated_speed));
    }
    if (info.native_net || info.vlan) {
      fact("Network", info.native_net ? (info.vlan ? `${info.native_net} (${info.vlan})` : info.native_net) : `VLAN ${info.vlan}`);
    }
    if (info.poe_active) {
      fact("PoE", info.poe_w_known ? `${Number(info.poe_w).toFixed(1)} W ${info.poe_std || ""}` : "Delivering", "text-warn");
    } else if (info.poe_enabled) {
      fact("PoE", "Ready");
    }
    if (info.sfp_present) {
      fact("Light", `${Number(info.sfp_rx_dbm || 0).toFixed(1)} dBm in, ${Number(info.sfp_tx_dbm || 0).toFixed(1)} dBm out`);
      if (info.sfp_temp_c) fact("Transceiver", `${Number(info.sfp_temp_c).toFixed(1)}°C`);
    }
    if (info.lldp_neighbor) fact("Neighbour", info.lldp_neighbor);
    if (info.rx || info.tx) fact("Traffic", `${info.rx} in, ${info.tx} out`);

    const parts = [
      `<header>
         <strong>${escapeHTML(info.device)} <span class="font-normal text-mute">${escapeHTML(info.port)}</span></strong>
         <span class="${stateColor}">${stateText}</span>
       </header>`,
      `<dl>${facts.join("")}</dl>`,
    ];

    if (trace && Array.isArray(trace.branches) && trace.branches.length > 0) {
      const hops = trace.branches.flatMap((br) => br.hops);
      const showSide = hops.some((hop) => hop.side === "rear");
      const rows = hops.map(
        (hop) =>
          `<li>
             <span class="cable-color" style="--cable-color:${safeCableColor(hop.color)}"></span>
             <span class="truncate">${escapeHTML(hop.device)} <span class="text-mute">${escapeHTML(hop.port)}${
               showSide ? (hop.side === "rear" ? ", rear" : ", front") : ""
             }</span></span>
             <span class="shrink-0">${escapeHTML(formatCableType(hop.cableType))}</span>
           </li>`
      );
      parts.push(`<ul>${rows.join("")}</ul>`);
    }

    if (Array.isArray(info.clients) && info.clients.length > 1) {
      const items = info.clients.slice(0, 4).map((c) => `<div class="truncate">${escapeHTML(c)}</div>`).join("");
      const extra = info.clients.length > 4 ? `<div class="text-mute">and ${info.clients.length - 4} more</div>` : "";
      parts.push(`<div><div class="text-mute">${info.clients.length} clients</div>${items}${extra}</div>`);
    } else if (info.client) {
      parts.push(
        `<div>
           <div>${escapeHTML(info.client)}</div>
           <div class="text-mute">${escapeHTML([info.client_ip, info.client_mac].filter(Boolean).join(" "))}</div>
         </div>`
      );
    }

    return `<div class="port-card">${parts.join("")}</div>`;
  }

  function showPortCard(portEl, evt, traceOverride) {
    const card = document.getElementById("bp-port-tooltip");
    if (!card || !portEl.dataset.portMeta) return;
    let info;
    try {
      info = JSON.parse(portEl.dataset.portMeta);
    } catch {
      return;
    }
    const trace = traceOverride !== undefined ? traceOverride : computePortTraceForEl(portEl);
    card.innerHTML = renderPortCardHTML(info, trace);
    card.hidden = false;
    if (evt) positionPortCard(card, evt);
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
    clearTraceHighlights();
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
      lastPointerEvt = e;
      if (portEl === activeHoverPort) return;
      activeHoverPort = portEl;
      const trace = computePortTraceForEl(portEl);
      showPortCard(portEl, e, trace);
      const draggingCable = Boolean(patchState.active && (patchState.portA || patchState.movingCable));
      if (!draggingCable) {
        applyPortTraceHighlight(portEl, trace);
      }
      return;
    }
    const cableRow = e.target.closest("[data-highlight-cable]");
    if (cableRow) {
      if (e.relatedTarget && cableRow.contains(e.relatedTarget)) return;
      const cid = cableRow.dataset.highlightCable;
      const firstCanvas = document.querySelector("[data-rack-canvas]");
      if (firstCanvas) highlightCable(firstCanvas, cid, true);
    }
  });

  document.addEventListener("mousemove", (e) => {
    lastPointerEvt = e;
    if (activeHoverPort) {
      const card = document.getElementById("bp-port-tooltip");
      if (card && !card.hidden) positionPortCard(card, e);
    }
    redrawRubberBand(e);
  });

  // Draw the in-progress patch cable from its anchor port to the pointer.
  function redrawRubberBand(evt) {
    if (!evt || !patchState.active || !patchState.canvas) return;
    if (patchState.movingCable && patchState.anchorEl) {
      drawRubberBandCable(patchState.canvas, patchState.anchorEl, evt, patchState.movingCable.color);
    } else if (patchState.portAEl) {
      drawRubberBandCable(patchState.canvas, patchState.portAEl, evt);
    }
  }

  document.addEventListener("mouseout", (e) => {
    const portEl = e.target.closest("[data-port-meta]");
    if (portEl) {
      if (e.relatedTarget && portEl.contains(e.relatedTarget)) return;
      if (activeHoverPort === portEl) {
        hidePortCard();
      }
      return;
    }
    const cableRow = e.target.closest("[data-highlight-cable]");
    if (cableRow) {
      if (e.relatedTarget && cableRow.contains(e.relatedTarget)) return;
      clearTraceHighlights();
    }
  });

  // --- SVG Patch Cable Renderer + Interactive Cable Editing + Live Rubber-Band Patch Mode ---
  let cablesVisible = true;
  let selectedCableId = null;

  function splitCubicBezier(p0, p1, p2, p3, t) {
    const lerp = (a, b) => [a[0] + (b[0] - a[0]) * t, a[1] + (b[1] - a[1]) * t];
    const m0 = lerp(p0, p1);
    const m1 = lerp(p1, p2);
    const m2 = lerp(p2, p3);
    const n0 = lerp(m0, m1);
    const n1 = lerp(m1, m2);
    const mid = lerp(n0, n1);
    return {
      left: [p0, m0, n0, mid],
      right: [mid, n1, m2, p3],
    };
  }

  function trimCubicBezier(p0, p1, p2, p3, tStart, tEnd) {
    const right = splitCubicBezier(p0, p1, p2, p3, tStart).right;
    const u = (tEnd - tStart) / (1 - tStart);
    return splitCubicBezier(right[0], right[1], right[2], right[3], u).left;
  }

  function getCanvasCables(canvas) {
    if (!canvas) return [];
    try {
      return JSON.parse(canvas.dataset.cables || "[]");
    } catch {
      return [];
    }
  }

  function findCableOnPort(canvas, portId, portSide) {
    const pid = String(portId);
    const side = portSide || canvas?.dataset.face || "front";
    const cables = getCanvasCables(canvas);
    for (const c of cables) {
      const sideA = c.port_a_side || "front";
      const sideB = c.port_b_side || "front";
      if (String(c.port_a_id) === pid && sideA === side) {
        return {
          cable: c,
          end: "a",
          otherPortId: String(c.port_b_id),
          otherSide: sideB,
          otherLabel: `${c.device_b}:${c.port_b}`,
        };
      }
      if (String(c.port_b_id) === pid && sideB === side) {
        return {
          cable: c,
          end: "b",
          otherPortId: String(c.port_a_id),
          otherSide: sideA,
          otherLabel: `${c.device_a}:${c.port_a}`,
        };
      }
    }
    return null;
  }

  // Client-only UI state lives in data-ui-* attributes: htmx morph swaps are
  // configured (morphIgnore) to leave them alone, so selection, trace, drag,
  // and patch markers survive live SSE refreshes of the rack elevation.
  function clearSelectionMarks() {
    document.querySelectorAll("[data-ui-selected]").forEach((el) => el.removeAttribute("data-ui-selected"));
  }

  function clearSelectedCable() {
    selectedCableId = null;
    document.querySelectorAll(".cable-path.cable-selected").forEach((el) => el.classList.remove("cable-selected"));
  }

  function applySelectedCableHighlight() {
    document.querySelectorAll(".cable-path").forEach((p) => {
      p.classList.toggle("cable-selected", Boolean(selectedCableId && p.dataset.cableId === String(selectedCableId)));
    });
  }

  function openCableInspector(rackId, cableId, face) {
    if (!rackId || !cableId) return;
    selectedCableId = String(cableId);
    clearSelectionMarks();
    applySelectedCableHighlight();
    const viewFace = face || document.getElementById("rack-studio")?.dataset.viewFace || "front";
    const url = `/racks/${rackId}/cables/${cableId}/inspector?face=${encodeURIComponent(viewFace)}`;
    if (window.htmx) {
      window.htmx.ajax("GET", url, { target: "#inspector-panel", swap: "innerHTML" });
    }
  }

  function oppositeSide(side) {
    return side === "rear" ? "front" : "rear";
  }

  function cableOtherEnd(c, portId, side) {
    const pid = String(portId);
    const s = side === "rear" ? "rear" : "front";
    const sideA = c.port_a_side || "front";
    const sideB = c.port_b_side || "front";
    if (String(c.port_a_id) === pid && sideA === s) {
      return {
        portId: String(c.port_b_id),
        side: sideB,
        deviceId: String(c.device_b_id || ""),
        device: c.device_b,
        port: c.port_b,
      };
    }
    if (String(c.port_b_id) === pid && sideB === s) {
      return {
        portId: String(c.port_a_id),
        side: sideA,
        deviceId: String(c.device_a_id || ""),
        device: c.device_a,
        port: c.port_a,
      };
    }
    return null;
  }

  // Traces all cables connected to a port (both front & rear sides for passthrough keystones,
  // and continuing across any downstream passthrough ports such as UDM -> Patch Panel -> Modem).
  function tracePortConnections(allCables, startPortId, startSide, originDeviceId) {
    const pid = String(startPortId || "");
    const originDev = String(originDeviceId || "");
    const hoveredSide = startSide === "rear" ? "rear" : "front";
    const visitedCables = new Set();
    const tracedCables = [];
    const connectedDevices = new Map();
    const portHighlights = [];
    const branches = [];

    if (!pid || !Array.isArray(allCables) || allCables.length === 0) {
      return { cableIds: visitedCables, cables: tracedCables, connectedDevices, portHighlights, branches };
    }

    for (const side of ["front", "rear"]) {
      const startCable = allCables.find((c) => !visitedCables.has(String(c.id)) && cableOtherEnd(c, pid, side));
      if (!startCable) continue;

      const branch = { localSide: side, hops: [] };
      if (side !== hoveredSide) {
        portHighlights.push({ portId: pid, side, color: safeCableColor(startCable.color) });
      }

      let curCable = startCable;
      let curFromPort = pid;
      let curFromSide = side;
      let guard = 0;
      while (curCable && guard < 16) {
        guard++;
        const cid = String(curCable.id);
        if (visitedCables.has(cid)) break;
        visitedCables.add(cid);

        const color = safeCableColor(curCable.color);
        const peer = cableOtherEnd(curCable, curFromPort, curFromSide);
        if (!peer) break;

        tracedCables.push(curCable);
        branch.hops.push({
          cable: curCable,
          side: curFromSide,
          peerSide: peer.side,
          device: peer.device,
          port: peer.port,
          color,
          cableType: curCable.cable_type,
        });
        portHighlights.push({ portId: peer.portId, side: peer.side, color });
        if (peer.deviceId && peer.deviceId !== originDev && !connectedDevices.has(peer.deviceId)) {
          connectedDevices.set(peer.deviceId, color);
        }

        const nextSide = oppositeSide(peer.side);
        const nextCable = allCables.find(
          (cand) => !visitedCables.has(String(cand.id)) && cableOtherEnd(cand, peer.portId, nextSide)
        );
        if (!nextCable) break;
        portHighlights.push({ portId: peer.portId, side: nextSide, color: safeCableColor(nextCable.color) });
        curCable = nextCable;
        curFromPort = peer.portId;
        curFromSide = nextSide;
      }

      if (branch.hops.length > 0) {
        branches.push(branch);
      }
    }

    return { cableIds: visitedCables, cables: tracedCables, connectedDevices, portHighlights, branches };
  }

  function computePortTraceForEl(portEl) {
    if (!portEl) return null;
    const canvas = portEl.closest("[data-rack-canvas]");
    if (!canvas) return null;
    const pid = portEl.dataset.portId;
    if (!pid) return null;
    const portSide = portEl.dataset.portSide || canvas.dataset.face || "front";
    const originDevId = portEl.closest("[data-device-id]")?.dataset.deviceId || "";
    return tracePortConnections(getCanvasCables(canvas), pid, portSide, originDevId);
  }

  function getRackCanvases(rackId, fallbackCanvas) {
    if (rackId) {
      const matched = [...document.querySelectorAll(`[data-rack-canvas][data-rack-id="${rackId}"]`)];
      if (matched.length > 0) return matched;
    }
    return fallbackCanvas ? [fallbackCanvas] : [];
  }

  function clearTraceHighlights() {
    document.querySelectorAll("[data-cable-svg]").forEach((svg) => {
      svg.classList.remove("dimmed");
      svg.querySelectorAll(".highlighted").forEach((el) => el.classList.remove("highlighted"));
      svg.querySelectorAll("[data-hover-trace]").forEach((el) => el.remove());
    });
    document.querySelectorAll("[data-ui-trace]").forEach((el) => {
      el.removeAttribute("data-ui-trace");
      el.style.removeProperty("--trace-color");
    });
  }

  function resolveTraceAnchor(canvas, sRect, scaleX, scaleY, portId, deviceId) {
    const portEl = portId ? canvas.querySelector(`[data-port-id="${portId}"]`) : null;
    if (portEl) {
      const r = portEl.getBoundingClientRect();
      if (r.width > 0 && r.height > 0) {
        return {
          x: (r.left - sRect.left + r.width / 2) / scaleX,
          y: (r.top - sRect.top + r.height / 2) / scaleY,
          isPort: true,
        };
      }
    }
    const devEl = deviceId ? canvas.querySelector(`[data-device-id="${deviceId}"]`) : null;
    if (devEl) {
      const r = devEl.getBoundingClientRect();
      if (r.width > 0 && r.height > 0) {
        const isChild = devEl.classList.contains("hosted-device-card");
        const rawX = isChild ? r.left + r.width / 2 : r.right - Math.min(28, r.width * 0.15);
        return {
          x: (rawX - sRect.left) / scaleX,
          y: (r.top - sRect.top + r.height / 2) / scaleY,
          isPort: false,
        };
      }
    }
    return null;
  }

  function drawGhostTraceCable(canvas, cable, ghostIdx) {
    const svg = canvas?.querySelector("[data-cable-svg]");
    if (!svg || !cable) return;
    const sRect = svg.getBoundingClientRect();
    if (sRect.width === 0 || sRect.height === 0) return;

    const localW = svg.clientWidth || sRect.width;
    const localH = svg.clientHeight || sRect.height;
    const scaleX = sRect.width / localW || 1;
    const scaleY = sRect.height / localH || 1;

    const pA = resolveTraceAnchor(canvas, sRect, scaleX, scaleY, cable.port_a_id, cable.device_a_id);
    const pB = resolveTraceAnchor(canvas, sRect, scaleX, scaleY, cable.port_b_id, cable.device_b_id);
    if (!pA || !pB) return;

    const ns = "http://www.w3.org/2000/svg";
    const color = safeCableColor(cable.color);
    const dark = isDarkCableColor(color);
    const accent = cableAccentColor(color);
    const dy = Math.abs(pB.y - pA.y);
    const midXRaw = (pA.x + pB.x) / 2;
    const side = midXRaw > localW * 0.55 ? -1 : 1;
    const bow = Math.min(92, 28 + dy * 0.18 + ghostIdx * 18);
    const cx1 = Math.max(16, Math.min(localW - 16, pA.x + side * bow));
    const cy1 = pA.y + (pB.y - pA.y) * 0.28;
    const cx2 = Math.max(16, Math.min(localW - 16, pB.x + side * bow));
    const cy2 = pB.y - (pB.y - pA.y) * 0.28;
    const d = `M ${pA.x} ${pA.y} C ${cx1} ${cy1}, ${cx2} ${cy2}, ${pB.x} ${pB.y}`;

    const g = document.createElementNS(ns, "g");
    g.dataset.hoverTrace = String(cable.id);
    g.setAttribute("pointer-events", "none");

    const casing = document.createElementNS(ns, "path");
    casing.setAttribute("d", d);
    casing.setAttribute("class", "cable-ghost-casing");
    if (dark) {
      casing.setAttribute("stroke", "rgba(203, 213, 225, 0.72)");
    }
    g.appendChild(casing);

    const path = document.createElementNS(ns, "path");
    path.setAttribute("d", d);
    path.setAttribute("stroke", color);
    path.setAttribute("class", "cable-ghost-path");
    g.appendChild(path);

    for (const pt of [pA, pB]) {
      const dot = document.createElementNS(ns, "circle");
      dot.setAttribute("cx", String(pt.x));
      dot.setAttribute("cy", String(pt.y));
      if (pt.isPort) {
        dot.setAttribute("r", "3.2");
        dot.setAttribute("fill", color);
        dot.setAttribute("stroke", dark ? "#9db8ce" : "#07111c");
        dot.setAttribute("stroke-width", "1.2");
      } else {
        dot.setAttribute("r", "4.2");
        dot.setAttribute("fill", "#07111c");
        dot.setAttribute("stroke", accent);
        dot.setAttribute("stroke-width", "2");
      }
      g.appendChild(dot);
    }

    const mx = Math.max(30, Math.min(localW - 30, 0.125 * pA.x + 0.375 * cx1 + 0.375 * cx2 + 0.125 * pB.x));
    const my = Math.max(10, Math.min(localH - 10, 0.125 * pA.y + 0.375 * cy1 + 0.375 * cy2 + 0.125 * pB.y));
    const faceLabel = (cable.port_a_side || "front") === "rear" && (cable.port_b_side || "front") === "rear"
      ? "Rear"
      : (cable.port_a_side || "front") === "front" && (cable.port_b_side || "front") === "front"
        ? "Front"
        : "Through";

    const pill = document.createElementNS(ns, "rect");
    pill.setAttribute("x", String(mx - 27));
    pill.setAttribute("y", String(my - 9));
    pill.setAttribute("width", "54");
    pill.setAttribute("height", "18");
    pill.setAttribute("rx", "3");
    pill.setAttribute("fill", "#07111c");
    pill.setAttribute("stroke", accent);
    pill.setAttribute("stroke-width", "1.2");
    g.appendChild(pill);

    const lbl = document.createElementNS(ns, "text");
    lbl.setAttribute("x", String(mx));
    lbl.setAttribute("y", String(my));
    lbl.setAttribute("text-anchor", "middle");
    lbl.setAttribute("dominant-baseline", "central");
    lbl.setAttribute("fill", "#e6f1fa");
    lbl.setAttribute("font-size", "12");
    lbl.setAttribute("font-weight", "600");
    lbl.setAttribute("font-family", "var(--font-sans)");
    lbl.textContent = faceLabel;
    g.appendChild(lbl);

    svg.appendChild(g);
  }

  function highlightSvgCables(svg, cableIds) {
    if (!svg) return new Set();
    svg.classList.add("dimmed");
    const matched = new Set();
    const linesGroup = svg.querySelector("[data-cable-lines]");
    const toRaise = [];

    svg.querySelectorAll(".cable-casing, .cable-path, .cable-dot").forEach((el) => {
      const cid = el.dataset.cableId;
      const hit = Boolean(cid && cableIds.has(cid));
      el.classList.toggle("highlighted", hit);
      if (hit) {
        matched.add(cid);
        if (linesGroup && el.parentNode === linesGroup) {
          toRaise.push(el);
        }
      }
    });
    toRaise.forEach((el) => linesGroup.appendChild(el));
    return matched;
  }

  function applyPortTraceHighlight(portEl, trace) {
    clearTraceHighlights();
    if (!portEl || !trace || trace.cables.length === 0) return;

    const hoveredCanvas = portEl.closest("[data-rack-canvas]");
    if (!hoveredCanvas) return;
    const rackId = hoveredCanvas.dataset.rackId;
    const canvases = getRackCanvases(rackId, hoveredCanvas);

    // 1. Highlight solid cables on every visible elevation canvas of this rack.
    const renderedSolid = new Set();
    canvases.forEach((canvas) => {
      const svg = canvas.querySelector("[data-cable-svg]");
      const matched = highlightSvgCables(svg, trace.cableIds);
      matched.forEach((cid) => renderedSolid.add(cid));
    });

    // 2. In single-face view (e.g. Front only), draw a dashed x-ray trace for any traced cable
    //    on the opposite face (e.g. Patch Panel Port 1 Rear -> Modem on shelf) so both connections show.
    let ghostIdx = 0;
    trace.cables.forEach((c) => {
      if (!renderedSolid.has(String(c.id))) {
        drawGhostTraceCable(hoveredCanvas, c, ghostIdx++);
      }
    });

    // 3. Highlight connected devices across the rack's visible canvas(es).
    trace.connectedDevices.forEach((color, devId) => {
      const accent = cableAccentColor(color);
      canvases.forEach((canvas) => {
        canvas.querySelectorAll(`[data-device-id="${devId}"]`).forEach((devEl) => {
          devEl.setAttribute("data-ui-trace", "");
          devEl.style.setProperty("--trace-color", accent);
        });
      });
    });

    // 4. Highlight remote (and opposite-face passthrough) ports across visible canvas(es).
    trace.portHighlights.forEach(({ portId, side, color }) => {
      const accent = cableAccentColor(color);
      canvases.forEach((canvas) => {
        canvas.querySelectorAll(`[data-port-id="${portId}"][data-port-side="${side}"]`).forEach((pEl) => {
          if (pEl === portEl) return;
          pEl.setAttribute("data-ui-trace", "");
          pEl.style.setProperty("--trace-color", accent);
        });
      });
    });
  }

  function drawRackCables(root) {
    const scope = root || document;
    const canvases = scope.querySelectorAll ? scope.querySelectorAll("[data-rack-canvas]") : [];

    canvases.forEach((canvas) => {
      const svg = canvas.querySelector("[data-cable-svg]");
      if (!svg) return;

      svg.classList.toggle("cables-hidden", !cablesVisible);

      const cables = getCanvasCables(canvas);
      const sRect = svg.getBoundingClientRect();
      if (sRect.width === 0 || sRect.height === 0) return;

      const localW = svg.clientWidth || sRect.width;
      const localH = svg.clientHeight || sRect.height;
      const scaleX = sRect.width / localW || 1;
      const scaleY = sRect.height / localH || 1;

      svg.setAttribute("viewBox", `0 0 ${localW} ${localH}`);
      svg.innerHTML = "";

      const portEls = new Map();
      canvas.querySelectorAll("[data-port-id]").forEach((el) => {
        el.classList.remove("port-cabled", "port-cabled-opposite");
        el.style.removeProperty("--cable-color");
        el.style.removeProperty("--cable-opposite-color");
        delete el.dataset.cabledBy;
        portEls.set(el.dataset.portId, el);
      });

      const rackId = canvas.dataset.rackId;
      const canvasFace = canvas.dataset.face || "front";
      const viewFace = document.getElementById("rack-studio")?.dataset.viewFace || canvasFace;
      const readOnly = !document.getElementById("rack-studio");

      // Mark port occupancy strictly for the matching elevation side (front vs rear),
      // so passthrough patch panel keystones stay independently cabled on front & back,
      // while also flagging opposite-side connections subtly via .port-cabled-opposite.
      cables.forEach((c) => {
        const sideA = c.port_a_side || "front";
        const sideB = c.port_b_side || "front";
        const color = cableAccentColor(c.color);
        const pElA = portEls.get(String(c.port_a_id));
        const pElB = portEls.get(String(c.port_b_id));
        if (pElA) {
          if (sideA === canvasFace) {
            pElA.classList.add("port-cabled");
            pElA.style.setProperty("--cable-color", color);
            pElA.dataset.cabledBy = String(c.id);
          } else {
            pElA.classList.add("port-cabled-opposite");
            pElA.style.setProperty("--cable-opposite-color", color);
          }
        }
        if (pElB) {
          if (sideB === canvasFace) {
            pElB.classList.add("port-cabled");
            pElB.style.setProperty("--cable-color", color);
            pElB.dataset.cabledBy = String(c.id);
          } else {
            pElB.classList.add("port-cabled-opposite");
            pElB.style.setProperty("--cable-opposite-color", color);
          }
        }
      });

      const ns = "http://www.w3.org/2000/svg";
      const linesGroup = document.createElementNS(ns, "g");
      linesGroup.dataset.cableLines = "1";
      const hitsGroup = document.createElementNS(ns, "g");
      hitsGroup.dataset.cableHits = "1";
      svg.appendChild(linesGroup);
      svg.appendChild(hitsGroup);

      cables.forEach((c, idx) => {
        const sideA = c.port_a_side || "front";
        const sideB = c.port_b_side || "front";
        if (sideA !== canvasFace || sideB !== canvasFace) return;
        const elA = portEls.get(String(c.port_a_id));
        const elB = portEls.get(String(c.port_b_id));
        if (!elA || !elB) return;

        const rA = elA.getBoundingClientRect();
        const rB = elB.getBoundingClientRect();
        const x1 = (rA.left - sRect.left + rA.width / 2) / scaleX;
        const y1 = (rA.top - sRect.top + rA.height / 2) / scaleY;
        const x2 = (rB.left - sRect.left + rB.width / 2) / scaleX;
        const y2 = (rB.top - sRect.top + rB.height / 2) / scaleY;

        const dx = Math.abs(x2 - x1);
        const dy = Math.abs(y2 - y1);
        const cid = Number(c.id) || idx;
        const side = cid % 2 === 0 ? -1 : 1;
        // Keep short nearly-vertical adjacent-1U runs (e.g. patch panel -> switch directly below)
        // tight and parallel instead of billowing into overlapping loops.
        let bow;
        if (dx < 28 && dy < 76) {
          bow = Math.min(7, 2 + (cid % 3) * 2);
        } else {
          bow = Math.min(72, 14 + dy * 0.14 + (cid % 4) * 7);
        }
        const cx1 = x1 + side * bow;
        const cy1 = y1 + (y2 - y1) * 0.28;
        const cx2 = x2 + side * bow;
        const cy2 = y2 - (y2 - y1) * 0.28;
        const fullD = `M ${x1} ${y1} C ${cx1} ${cy1}, ${cx2} ${cy2}, ${x2} ${y2}`;
        const color = safeCableColor(c.color);
        const dark = isDarkCableColor(color);

        const casing = document.createElementNS(ns, "path");
        casing.setAttribute("d", fullD);
        casing.setAttribute("stroke", dark ? "rgba(203, 213, 225, 0.58)" : "rgba(7, 9, 12, 0.72)");
        casing.setAttribute("stroke-width", "4");
        casing.setAttribute("class", "cable-casing");
        casing.dataset.cableId = String(c.id);
        casing.dataset.cableCasingId = String(c.id);
        linesGroup.appendChild(casing);

        const path = document.createElementNS(ns, "path");
        path.setAttribute("d", fullD);
        path.setAttribute("stroke", color);
        path.setAttribute("stroke-width", "2.1");
        path.setAttribute("opacity", dark ? "0.96" : "0.88");
        path.setAttribute("class", "cable-path");
        path.dataset.cableId = String(c.id);
        if (selectedCableId && String(c.id) === String(selectedCableId)) {
          path.classList.add("cable-selected");
        }
        linesGroup.appendChild(path);

        for (const [cx, cy] of [[x1, y1], [x2, y2]]) {
          const dot = document.createElementNS(ns, "circle");
          dot.setAttribute("cx", String(cx));
          dot.setAttribute("cy", String(cy));
          dot.setAttribute("r", "2.6");
          dot.setAttribute("fill", color);
          dot.setAttribute("stroke", dark ? "#9db8ce" : "#07111c");
          dot.setAttribute("stroke-width", "1");
          dot.setAttribute("class", "cable-dot");
          dot.dataset.cableId = String(c.id);
          linesGroup.appendChild(dot);
        }

        // Wide invisible hit-target trimmed cleanly away from both port jacks so clicking ports is never blocked
        // while clicking anywhere along the cable curve opens the Cable Inspector side menu.
        if (!readOnly) {
          const approxLen = Math.hypot(x2 - x1, y2 - y1) + bow * 1.4;
          const trimT = Math.min(0.28, Math.max(0.06, 11 / Math.max(28, approxLen)));
          const seg = trimCubicBezier([x1, y1], [cx1, cy1], [cx2, cy2], [x2, y2], trimT, 1 - trimT);
          const hitD = `M ${seg[0][0]} ${seg[0][1]} C ${seg[1][0]} ${seg[1][1]}, ${seg[2][0]} ${seg[2][1]}, ${seg[3][0]} ${seg[3][1]}`;
          const hit = document.createElementNS(ns, "path");
          hit.setAttribute("d", hitD);
          hit.setAttribute("class", "cable-hit");
          hit.dataset.cableHitId = String(c.id);

          const title = document.createElementNS(ns, "title");
          title.textContent = `${c.label || formatCableType(c.cable_type)}: ${c.device_a} ${c.port_a} to ${c.device_b} ${c.port_b}. Click to change it.`;
          hit.appendChild(title);

          hit.addEventListener("mouseenter", () => highlightCable(canvas, String(c.id), true));
          hit.addEventListener("mouseleave", () => highlightCable(canvas, String(c.id), false));
          hit.addEventListener("click", (ev) => {
            ev.preventDefault();
            ev.stopPropagation();
            if (patchState.active && (patchState.portA || patchState.movingCable)) return;
            openCableInspector(rackId, c.id, viewFace);
          });
          hitsGroup.appendChild(hit);
        }
      });
    });

    syncPatchPortStates();
    // Clearing the SVG above also removed any in-progress patch cable; draw it again.
    redrawRubberBand(lastPointerEvt);
  }

  function drawRubberBandCable(canvas, anchorEl, evt, overrideColor) {
    const svg = canvas.querySelector("[data-cable-svg]");
    if (!svg || !anchorEl) return;
    const sRect = svg.getBoundingClientRect();
    const localW = svg.clientWidth || sRect.width;
    const localH = svg.clientHeight || sRect.height;
    const scaleX = sRect.width / localW || 1;
    const scaleY = sRect.height / localH || 1;
    const rA = anchorEl.getBoundingClientRect();
    const x1 = (rA.left - sRect.left + rA.width / 2) / scaleX;
    const y1 = (rA.top - sRect.top + rA.height / 2) / scaleY;
    const x2 = (evt.clientX - sRect.left) / scaleX;
    const y2 = (evt.clientY - sRect.top) / scaleY;

    let livePath = svg.querySelector("[data-live-rubber-band]");
    if (!livePath) {
      livePath = document.createElementNS("http://www.w3.org/2000/svg", "path");
      livePath.dataset.liveRubberBand = "1";
      livePath.setAttribute("class", "cable-path-live");
      livePath.setAttribute("stroke-width", "2.6");
      svg.appendChild(livePath);
    }
    const color = overrideColor || document.getElementById("patch-cable-color")?.value || "#2f7cf6";
    const midY = (y1 + y2) / 2;
    livePath.setAttribute("stroke", cableAccentColor(color));
    livePath.setAttribute("d", `M ${x1} ${y1} C ${x1} ${midY}, ${x2} ${midY}, ${x2} ${y2}`);
  }

  function clearRubberBand() {
    document.querySelectorAll("[data-live-rubber-band]").forEach((el) => el.remove());
  }

  function highlightCable(canvas, cableId, active) {
    if (!active) {
      clearTraceHighlights();
      return;
    }
    clearTraceHighlights();
    if (!canvas || !cableId) return;
    const cid = String(cableId);
    const idSet = new Set([cid]);
    const rackId = canvas.dataset.rackId;
    const canvases = getRackCanvases(rackId, canvas);

    const renderedSolid = new Set();
    canvases.forEach((cv) => {
      const matched = highlightSvgCables(cv.querySelector("[data-cable-svg]"), idSet);
      matched.forEach((m) => renderedSolid.add(m));
    });

    const cable = getCanvasCables(canvas).find((c) => String(c.id) === cid);
    if (!cable) return;

    if (!renderedSolid.has(cid)) {
      drawGhostTraceCable(canvas, cable, 0);
    }

    const color = cableAccentColor(cable.color);
    const sideA = cable.port_a_side || "front";
    const sideB = cable.port_b_side || "front";
    canvases.forEach((cv) => {
      [
        [cable.port_a_id, sideA],
        [cable.port_b_id, sideB],
      ].forEach(([pid, side]) => {
        if (!pid) return;
        cv.querySelectorAll(`[data-port-id="${pid}"][data-port-side="${side}"]`).forEach((pEl) => {
          pEl.setAttribute("data-ui-trace", "");
          pEl.style.setProperty("--trace-color", color);
        });
      });
      [cable.device_a_id, cable.device_b_id].forEach((devId) => {
        if (!devId) return;
        cv.querySelectorAll(`[data-device-id="${devId}"]`).forEach((devEl) => {
          devEl.setAttribute("data-ui-trace", "");
          devEl.style.setProperty("--trace-color", color);
        });
      });
    });
  }

  const patchState = {
    active: false,
    portA: null,
    portASide: "front",
    portAEl: null,
    portALabel: "",
    movingCable: null,
    movingFromPortId: null,
    movingFromSide: "front",
    movingFromLabel: "",
    anchorPortId: null,
    anchorSide: "front",
    anchorEl: null,
    anchorLabel: "",
    canvas: null,
  };

  function syncPatchPortStates() {
    const studio = document.getElementById("rack-studio");
    const dragging = Boolean(patchState.active && (patchState.portA || patchState.movingCable));
    if (studio) {
      studio.classList.toggle("patch-mode-active", patchState.active);
      studio.classList.toggle("patch-mode-dragging", dragging);
    }
    document.querySelectorAll("[data-cable-svg]").forEach((svg) => {
      svg.classList.toggle("dragging-cable", dragging);
    });
    document.querySelectorAll("[data-port-id]").forEach((el) => {
      const pid = el.dataset.portId;
      const pSide = el.dataset.portSide || el.closest("[data-rack-canvas]")?.dataset.face || "front";
      const isOccupied = el.classList.contains("port-cabled");
      const isGrabbedOrigin = Boolean(
        patchState.movingCable && pid === patchState.movingFromPortId && pSide === patchState.movingFromSide
      );
      const isBlocked = dragging && isOccupied && !isGrabbedOrigin;
      el.toggleAttribute("data-ui-blocked", isBlocked);
      el.toggleAttribute("data-ui-grabbed", isGrabbedOrigin);
    });
    document.querySelectorAll(".cable-path").forEach((p) => {
      p.classList.toggle("cable-moving", Boolean(patchState.movingCable && p.dataset.cableId === String(patchState.movingCable.id)));
    });
  }

  function setPatchMode(on) {
    patchState.active = on;
    patchState.portA = null;
    patchState.portASide = "front";
    patchState.portAEl = null;
    patchState.portALabel = "";
    patchState.movingCable = null;
    patchState.movingFromPortId = null;
    patchState.movingFromSide = "front";
    patchState.movingFromLabel = "";
    patchState.anchorPortId = null;
    patchState.anchorSide = "front";
    patchState.anchorEl = null;
    patchState.anchorLabel = "";
    patchState.canvas = null;
    clearRubberBand();
    clearTraceHighlights();
    document.querySelectorAll("[data-ui-selected], [data-ui-grabbed]").forEach((el) => {
      el.removeAttribute("data-ui-selected");
      el.removeAttribute("data-ui-grabbed");
    });

    const btn = document.querySelector("[data-toggle-patch-mode]");
    if (btn) {
      btn.classList.toggle("bg-accent", on);
      btn.classList.toggle("text-on-accent", on);
    }
    const bar = document.getElementById("patch-toolbar");
    if (bar) bar.hidden = !on;
    const status = document.getElementById("patch-mode-status");
    if (status) {
      status.textContent = on ? "Select a free port to patch, or click a cabled port to move its end" : "";
    }
    syncPatchPortStates();
  }

  function syncStudioFace(nextFace) {
    const studio = document.getElementById("rack-studio");
    const rackId = studio?.dataset.rackId;
    if (!studio || !rackId || !nextFace) return;
    studio.dataset.viewFace = nextFace;
    document.querySelectorAll("[data-face-switch]").forEach((btn) => {
      const active = btn.dataset.faceSwitch === nextFace;
      btn.classList.toggle("bg-raised", active);
      btn.classList.toggle("text-ink", active);
      btn.classList.toggle("font-medium", active);
      btn.classList.toggle("text-mute", !active);
    });
    document.querySelectorAll('input[name="view_face"]').forEach((inp) => {
      inp.value = nextFace;
    });
    const mountFace = nextFace === "rear" ? "rear" : "front";
    document.querySelectorAll('[data-palette-mount-form] input[name="face"]').forEach((inp) => {
      inp.value = mountFace;
    });
  }

  function restoreInspectedSelection() {
    if (patchState.active) return;
    const insp = document.getElementById("inspector-panel");
    if (!insp) return;
    const portRoot = insp.querySelector("[data-inspected-port-id]");
    if (portRoot) {
      const pid = portRoot.dataset.inspectedPortId;
      document.querySelectorAll(`[data-port-id="${pid}"]`).forEach((el) => el.setAttribute("data-ui-selected", ""));
      return;
    }
    const devRoot = insp.querySelector("[data-inspected-device-id]");
    if (devRoot) {
      const did = devRoot.dataset.inspectedDeviceId;
      document.querySelectorAll(`[data-device-id="${did}"], [data-child-device-id="${did}"]`).forEach((el) => {
        el.setAttribute("data-ui-selected", "");
      });
    }
  }

  function rebindPatchStateAfterSwap() {
    if (!patchState.active) return;
    if (patchState.movingCable) {
      const sel = `[data-port-id="${patchState.anchorPortId}"][data-port-side="${patchState.anchorSide}"]`;
      const newAnchor = document.querySelector(sel);
      if (!newAnchor) {
        setPatchMode(true);
        return;
      }
      // Verify the grabbed cable still exists on this canvas and terminates at the anchor port+side.
      const canvas = newAnchor.closest("[data-rack-canvas]");
      let cableValid = false;
      try {
        const list = JSON.parse(canvas?.dataset.cables || "[]");
        const c = list.find((item) => String(item.id) === String(patchState.movingCable.id));
        if (c) {
          const aSide = c.port_a_side || "front";
          const bSide = c.port_b_side || "front";
          cableValid =
            (String(c.port_a_id) === String(patchState.anchorPortId) && aSide === patchState.anchorSide) ||
            (String(c.port_b_id) === String(patchState.anchorPortId) && bSide === patchState.anchorSide);
        }
      } catch {
        cableValid = false;
      }
      if (!cableValid) {
        setPatchMode(true);
        return;
      }
      patchState.anchorEl = newAnchor;
      patchState.canvas = canvas;
      newAnchor.setAttribute("data-ui-selected", "");
    } else if (patchState.portA) {
      const sel = `[data-port-id="${patchState.portA}"][data-port-side="${patchState.portASide}"]`;
      const newPortA = document.querySelector(sel);
      if (!newPortA || newPortA.classList.contains("port-cabled")) {
        setPatchMode(true);
        return;
      }
      patchState.portAEl = newPortA;
      patchState.canvas = newPortA.closest("[data-rack-canvas]");
      newPortA.setAttribute("data-ui-selected", "");
    }
    syncPatchPortStates();
  }

  // Re-GET the elevation fragment and morph it in place. #rack-elevations-live owns the request
  // (hx-trigger="bp:rack-refresh", hx-sync="this:replace"); face switches share its sync queue,
  // so the newest request always wins and stale responses are aborted instead of swapped.
  function refreshRackElevations() {
    const el = document.getElementById("rack-elevations-live");
    if (el && window.htmx) {
      window.htmx.trigger(el, "bp:rack-refresh");
    } else {
      window.location.reload();
    }
  }

  // Coalesce bursts of SSE topics (live, probes, alerts) into one fragment request.
  let rackRefreshDebounce = null;
  function scheduleRackRefresh() {
    if (rackRefreshDebounce) return;
    rackRefreshDebounce = setTimeout(() => {
      rackRefreshDebounce = null;
      refreshRackElevations();
    }, 150);
  }

  // --- Capture-phase Port & Hosted-Child Click Handler (works cleanly with HTMX & strict CSP) ---
  document.addEventListener(
    "click",
    (e) => {
      const portBtn = e.target.closest("[data-port-id]");
      if (!portBtn) {
        const childCard = e.target.closest("[data-child-device-id]");
        if (childCard && !patchState.active) {
          lastChildClickTs = performance.now();
          clearSelectedCable();
          clearSelectionMarks();
          childCard.setAttribute("data-ui-selected", "");
        }
        return;
      }

      if (patchState.active) {
        const openSwitcher = document.querySelector("details[data-rack-switcher][open]");
        if (openSwitcher) openSwitcher.removeAttribute("open");
        e.preventDefault();
        e.stopPropagation();
        const pid = portBtn.dataset.portId;
        const label = portBtn.dataset.portLabel || `Port ${pid}`;
        const canvas = portBtn.closest("[data-rack-canvas]");
        const pSide = portBtn.dataset.portSide || canvas?.dataset.face || "front";
        const rackId = canvas?.dataset.rackId;
        if (!rackId) return;

        const existingOnPort = findCableOnPort(canvas, pid, pSide);
        const status = document.getElementById("patch-mode-status");

        // --- Branch 1: Idle in Patch Mode (nothing grabbed yet) ---
        if (!patchState.portA && !patchState.movingCable) {
          // Clicking an already-cabled port side grabs that cable end so it can be moved to a free port!
          if (existingOnPort) {
            const c = existingOnPort.cable;
            const anchorSel = `[data-port-id="${existingOnPort.otherPortId}"][data-port-side="${existingOnPort.otherSide}"]`;
            const anchorEl =
              canvas.querySelector(anchorSel) ||
              document.querySelector(anchorSel) ||
              canvas.querySelector(`[data-port-id="${existingOnPort.otherPortId}"]`);
            patchState.movingCable = c;
            patchState.movingFromPortId = pid;
            patchState.movingFromSide = pSide;
            patchState.movingFromLabel = label;
            patchState.anchorPortId = existingOnPort.otherPortId;
            patchState.anchorSide = existingOnPort.otherSide;
            patchState.anchorEl = anchorEl || portBtn;
            patchState.anchorLabel = existingOnPort.otherLabel;
            patchState.canvas = anchorEl?.closest("[data-rack-canvas]") || canvas;
            if (anchorEl) anchorEl.setAttribute("data-ui-selected", "");
            if (status) {
              status.textContent = `Moving the end at ${label}. The other end stays at ${existingOnPort.otherLabel}. Click a free port, or ${label} again to cancel.`;
            }
            clearTraceHighlights();
            syncPatchPortStates();
            if (lastPointerEvt && patchState.anchorEl) {
              drawRubberBandCable(patchState.canvas, patchState.anchorEl, lastPointerEvt, c.color);
            }
            return;
          }

          // Clicking a free port starts patching a brand-new cable.
          patchState.portA = pid;
          patchState.portASide = pSide;
          patchState.portAEl = portBtn;
          patchState.portALabel = label;
          patchState.canvas = canvas;
          portBtn.setAttribute("data-ui-selected", "");
          if (status) status.textContent = `From ${label}. Now click the other port.`;
          clearTraceHighlights();
          syncPatchPortStates();
          return;
        }

        // --- Branch 2: Moving a grabbed cable end ---
        if (patchState.movingCable) {
          // Clicking the original socket drops the end back where it came from.
          if (pid === patchState.movingFromPortId && pSide === patchState.movingFromSide) {
            showToast(`Kept cable on ${label}`, false);
            setPatchMode(true);
            return;
          }
          // Cannot connect a cable to its own other end.
          if (pid === patchState.anchorPortId) {
            showToast("A cable needs two different ports. Click another one.", true);
            return;
          }
          // Block plugging into any port side that already has a cable!
          if (existingOnPort) {
            showToast(`${label} already has a cable. Click a free port.`, true);
            return;
          }

          const cable = patchState.movingCable;
          const fromPortId = patchState.movingFromPortId;
          const fromSide = patchState.movingFromSide;
          const isEndA = String(cable.port_a_id) === String(fromPortId) && (cable.port_a_side || "front") === fromSide;
          const newLabel = isEndA
            ? `${label} to ${patchState.anchorLabel}`
            : `${patchState.anchorLabel} to ${label}`;
          const body = new URLSearchParams({
            from_port_id: fromPortId,
            from_port_side: fromSide,
            to_port_id: pid,
            to_port_side: pSide,
            label: newLabel,
          });

          fetch(`/racks/${rackId}/cables/${cable.id}/update`, {
            method: "POST",
            headers: { "Content-Type": "application/x-www-form-urlencoded" },
            body,
          })
            .then(async (res) => {
              if (isTurnedAway(res)) return;
              if (!res.ok) throw new Error((await res.text()) || "Could not move cable end");
              showToast(`Moved cable end to ${label}`, false);
              const movedId = String(cable.id);
              setPatchMode(true);
              refreshRackElevations();
              if (document.querySelector(`[data-cable-inspector="${movedId}"]`)) {
                openCableInspector(rackId, movedId);
              }
            })
            .catch((err) => showToast(err.message, true));
          return;
        }

        // --- Branch 3: Completing a new cable from patchState.portA ---
        if (patchState.portA === pid && patchState.portASide === pSide) {
          setPatchMode(true);
          return;
        }
        if (patchState.portA === pid) {
          showToast("A cable needs two different ports. Click another one.", true);
          return;
        }
        // Block connecting a second cable onto an already-occupied port side!
        if (existingOnPort) {
          showToast(`${label} already has a cable. Click a free port.`, true);
          return;
        }

        const startLabel = patchState.portALabel;
        const color = document.getElementById("patch-cable-color")?.value || "#2f7cf6";
        // Only a power cable goes between two power ports, whatever the toolbar says.
        const isPower = (el) => JSON.parse(el?.dataset.portMeta || "{}").kind === "POWER";
        const cableType =
          isPower(patchState.portAEl) && isPower(portBtn)
            ? "power"
            : document.getElementById("patch-cable-type")?.value || "cat6";
        const body = new URLSearchParams({
          port_a_id: patchState.portA,
          port_a_side: patchState.portASide,
          port_b_id: pid,
          port_b_side: pSide,
          cable_type: cableType,
          color,
          label: `${startLabel} to ${label}`,
        });

        fetch(`/racks/${rackId}/cables`, {
          method: "POST",
          headers: { "Content-Type": "application/x-www-form-urlencoded" },
          body,
        })
          .then(async (res) => {
            if (isTurnedAway(res)) return;
            if (!res.ok) throw new Error((await res.text()) || "Could not patch cable");
            showToast(`Patched ${startLabel} to ${label}`, false);
            setPatchMode(true);
            refreshRackElevations();
          })
          .catch((err) => showToast(err.message, true));
        return;
      }

      // Normal inspection click: mark selected port and block bubbling device-level HTMX trigger.
      lastPortClickTs = performance.now();
      clearSelectedCable();
      clearSelectionMarks();
      portBtn.setAttribute("data-ui-selected", "");
    },
    true
  );

  // --- Selection, Cables, Zoom & Palette Filter Clicks ---
  document.addEventListener("click", (e) => {
    // Always close the rack switcher dropdown when clicking outside it.
    const openSwitcher = document.querySelector("details[data-rack-switcher][open]");
    if (openSwitcher && !openSwitcher.contains(e.target)) {
      openSwitcher.removeAttribute("open");
    }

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

    const editColorSwatch = e.target.closest("[data-cable-edit-color]");
    if (editColorSwatch) {
      const colInput = document.getElementById("cable-edit-color-input");
      if (colInput) colInput.value = editColorSwatch.dataset.cableEditColor;
      document.querySelectorAll("[data-cable-edit-color]").forEach((s) => {
        s.classList.toggle("ring-2", s === editColorSwatch);
        s.classList.toggle("ring-white", s === editColorSwatch);
      });
      return;
    }

    const openCableBtn = e.target.closest("[data-open-cable-id]");
    if (openCableBtn) {
      selectedCableId = openCableBtn.dataset.openCableId;
      clearSelectionMarks();
      applySelectedCableHighlight();
      return;
    }

    const zoomBtn = e.target.closest("[data-rack-zoom]");
    if (zoomBtn) {
      applyZoom(zoomBtn.dataset.rackZoom);
      return;
    }

    // Inspector client-side tab switching (works inside Device Inspector & Rack Overview)
    const tabBtn = e.target.closest("[data-inspector-tab]");
    if (tabBtn) {
      const root = tabBtn.closest("[data-inspector-tabs-root]");
      const targetTab = tabBtn.dataset.inspectorTab;
      if (root && targetTab) {
        root.dataset.activeTab = targetTab;
        root.querySelectorAll('[role="tab"][data-inspector-tab]').forEach((b) => {
          b.setAttribute("aria-selected", String(b.dataset.inspectorTab === targetTab));
        });
        root.querySelectorAll("[data-inspector-panel]").forEach((p) => {
          p.hidden = p.dataset.inspectorPanel !== targetTab;
        });
      }
      return;
    }

    // Visual Drive Quick-Add Builder: drive type & capacity preset chips
    const driveTypeBtn = e.target.closest("[data-drive-type-pick]");
    if (driveTypeBtn) {
      const form = driveTypeBtn.closest("[data-drive-builder]");
      const input = form?.querySelector("[data-drive-type-input]");
      if (input) input.value = driveTypeBtn.dataset.driveTypePick;
      form?.querySelectorAll("[data-drive-type-pick]").forEach((b) => {
        const active = b === driveTypeBtn;
        b.setAttribute("aria-pressed", String(active));
        b.classList.toggle("bg-raised", active);
        b.classList.toggle("text-ink", active);
        b.classList.toggle("text-mute", !active);
      });
      return;
    }

    const driveSizeChip = e.target.closest("[data-drive-size-gb]");
    if (driveSizeChip) {
      const form = driveSizeChip.closest("[data-drive-builder]");
      const input = form?.querySelector("[data-drive-size-input]");
      if (input) input.value = driveSizeChip.dataset.driveSizeGb;
      form?.querySelectorAll("[data-drive-size-gb]").forEach((c) => {
        c.classList.toggle("bp-chip-active", c === driveSizeChip);
      });
      return;
    }

    // Hardware Palette Collapse Toggle
    const paletteToggle = e.target.closest("[data-toggle-palette]");
    if (paletteToggle) {
      const studio = document.getElementById("rack-studio");
      if (studio) {
        const nextCollapsed = studio.dataset.paletteCollapsed !== "true";
        applyPaletteCollapsed(nextCollapsed);
      }
      return;
    }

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

    const devUnit = e.target.closest(".rack-device-unit");
    if (devUnit && !e.target.closest("[data-port-id]") && !e.target.closest("[data-child-device-id]") && !patchState.active) {
      clearSelectedCable();
      clearSelectionMarks();
      devUnit.setAttribute("data-ui-selected", "");
    }
  });

  function applyZoom(scale) {
    const studio = document.getElementById("rack-studio");
    if (!studio || !document.getElementById("rack-zoom-stage")) return;
    studio.style.setProperty("--bp-rack-zoom", scale);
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
    drawRackCables(document);
    requestAnimationFrame(() => drawRackCables(document));
  }

  function applyPaletteCollapsed(collapsed) {
    const studio = document.getElementById("rack-studio");
    if (!studio) return;
    studio.dataset.paletteCollapsed = collapsed ? "true" : "false";
    const btn = document.querySelector("[data-toggle-palette]");
    if (btn) {
      btn.setAttribute("aria-pressed", String(!collapsed));
      btn.classList.toggle("text-ink", !collapsed);
      btn.classList.toggle("text-mute", collapsed);
    }
    try {
      sessionStorage.setItem("bp_palette_collapsed", collapsed ? "1" : "0");
    } catch {
      // ignore
    }
    requestAnimationFrame(() => drawRackCables(document));
  }

  function restoreSavedPaletteState() {
    try {
      if (sessionStorage.getItem("bp_palette_collapsed") === "1") {
        applyPaletteCollapsed(true);
      }
    } catch {
      // ignore
    }
  }

  function restoreSavedZoom() {
    try {
      const savedZoom = sessionStorage.getItem("bp_rack_zoom");
      if (savedZoom) applyZoom(savedZoom);
    } catch {
      // ignore
    }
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
    } else if (e.target.id === "cable-edit-color-input") {
      const val = (e.target.value || "").toLowerCase();
      document.querySelectorAll("[data-cable-edit-color]").forEach((s) => {
        const match = (s.dataset.cableEditColor || "").toLowerCase() === val;
        s.classList.toggle("ring-2", match);
        s.classList.toggle("ring-white", match);
      });
    }
  });

  // --- Multi-U Footprint Drag & Drop (supports smart swap/reflow, self-slot 1U nudging, and full-depth preservation) ---
  let dragPayload = null;

  function clearDropHighlights() {
    document.querySelectorAll("[data-ui-drop]").forEach((el) => el.removeAttribute("data-ui-drop"));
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
        const occ = excludeDeviceId ? canvas.querySelector(`[data-drag-device-id="${excludeDeviceId}"]`) : null;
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

  function resolveDropTarget(e) {
    const emptySlot = e.target.closest("[data-drop-u]");
    if (emptySlot) {
      const canvas = emptySlot.closest("[data-rack-canvas]");
      let targetU = parseInt(emptySlot.dataset.dropU, 10);
      // For multi-U devices, snap top-aligned to hovered empty slot if bottom-aligned would collide above.
      if (canvas && dragPayload && dragPayload.uHeight > 1) {
        const bottomFit = evaluateFootprint(canvas, targetU, dragPayload.uHeight, dragPayload.deviceId || "");
        if (!bottomFit.valid) {
          const topAlignedU = targetU - dragPayload.uHeight + 1;
          if (topAlignedU >= 1 && evaluateFootprint(canvas, topAlignedU, dragPayload.uHeight, dragPayload.deviceId || "").valid) {
            targetU = topAlignedU;
          }
        }
      }
      return {
        kind: "slot",
        canvas,
        targetU,
        face: emptySlot.dataset.dropFace || canvas?.dataset.face || "front",
      };
    }

    if (dragPayload?.kind === "device") {
      const devEl = e.target.closest("[data-drag-device-id]");
      if (devEl) {
        const canvas = devEl.closest("[data-rack-canvas]");
        const hoveredDevId = devEl.dataset.dragDeviceId;
        if (hoveredDevId === dragPayload.deviceId) {
          // Dropping a multi-U device onto one of its own occupied U rows nudges by 1U.
          const rect = devEl.getBoundingClientRect();
          const uPos = parseInt(devEl.dataset.uPosition || "1", 10);
          const uHeight = parseInt(devEl.dataset.uHeight || "1", 10);
          const relY = Math.max(0, Math.min(rect.height - 1, e.clientY - rect.top));
          const offsetFromTop = Math.floor((relY / rect.height) * uHeight);
          const hoveredU = uPos + uHeight - 1 - offsetFromTop;
          return {
            kind: "slot",
            canvas,
            targetU: hoveredU,
            face: canvas?.dataset.face || "front",
          };
        }
        // Dropping onto another mounted unit performs a smart swap + snug reflow.
        return {
          kind: "swap",
          canvas,
          targetDeviceId: hoveredDevId,
          targetName: devEl.dataset.deviceName || "device",
          targetEl: devEl,
          targetU: parseInt(devEl.dataset.uPosition || "1", 10),
          face: canvas?.dataset.face || "front",
        };
      }
    }
    return null;
  }

  document.addEventListener("dragstart", (e) => {
    hidePortCard();
    const devEl = e.target.closest("[data-drag-device-id]");
    if (devEl) {
      dragPayload = {
        kind: "device",
        deviceId: devEl.dataset.dragDeviceId,
        deviceName: devEl.dataset.deviceName || "Device",
        deviceFace: devEl.dataset.deviceFace || "front",
        rearMirror: devEl.dataset.rearMirror === "true",
        uHeight: parseInt(devEl.dataset.uHeight || "1", 10),
        rackId: devEl.closest("[data-rack-canvas]")?.dataset.rackId,
      };
      e.dataTransfer.effectAllowed = "move";
      e.dataTransfer.setData("text/plain", `device:${dragPayload.deviceId}`);
      devEl.setAttribute("data-ui-dragging", "");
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
    document.querySelectorAll("[data-ui-dragging]").forEach((el) => el.removeAttribute("data-ui-dragging"));
    clearDropHighlights();
    dragPayload = null;
  });

  document.addEventListener("dragover", (e) => {
    if (!dragPayload) return;
    const hit = resolveDropTarget(e);
    if (!hit || !hit.canvas) return;
    e.preventDefault();

    clearDropHighlights();
    if (hit.kind === "swap" && hit.targetEl) {
      e.dataTransfer.dropEffect = "move";
      hit.targetEl.setAttribute("data-ui-drop", "swap");
      return;
    }

    const { valid, slots } = evaluateFootprint(hit.canvas, hit.targetU, dragPayload.uHeight, dragPayload.deviceId || "");
    e.dataTransfer.dropEffect = valid ? (dragPayload.kind === "template" ? "copy" : "move") : "none";
    slots.forEach((s) => s.setAttribute("data-ui-drop", valid ? "valid" : "invalid"));
  });

  document.addEventListener("drop", (e) => {
    if (!dragPayload) return;
    const hit = resolveDropTarget(e);
    if (!hit || !hit.canvas) return;
    e.preventDefault();
    clearDropHighlights();

    // Copy dragPayload into local const BEFORE async fetch (dragend clears dragPayload immediately).
    const payload = { ...dragPayload };
    const targetU = hit.targetU;
    const rackId = hit.canvas.dataset.rackId;
    const face =
      payload.kind === "device" && (payload.deviceFace === "full" || payload.rearMirror)
        ? payload.deviceFace
        : hit.face;
    if (!rackId || (!targetU && hit.kind !== "swap")) return;

    if (payload.kind === "device" && hit.kind === "swap") {
      const body = new URLSearchParams({
        u_position: String(targetU),
        swap_with: String(hit.targetDeviceId),
        face,
      });
      fetch(`/racks/${rackId}/devices/${payload.deviceId}/move`, {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body,
      })
        .then(async (res) => {
          if (isTurnedAway(res)) return;
          if (!res.ok) throw new Error(await res.text());
          showToast(`Swapped ${payload.deviceName} with ${hit.targetName}`, false);
          refreshRackElevations();
        })
        .catch((err) => showToast(err.message || "Could not swap devices", true));
      return;
    }

    const { valid } = evaluateFootprint(hit.canvas, targetU, payload.uHeight, payload.deviceId || "");
    if (!valid) {
      showToast(`Does not fit at U${targetU} (needs ${payload.uHeight}U clear)`, true);
      return;
    }

    if (payload.kind === "device") {
      const body = new URLSearchParams({ u_position: String(targetU), face });
      fetch(`/racks/${rackId}/devices/${payload.deviceId}/move`, {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body,
      })
        .then(async (res) => {
          if (isTurnedAway(res)) return;
          if (!res.ok) throw new Error(await res.text());
          showToast(`Moved to U${targetU}`, false);
          refreshRackElevations();
        })
        .catch((err) => showToast(err.message || "Could not move device", true));
    } else if (payload.kind === "template") {
      const body = new URLSearchParams({
        template_id: payload.templateId,
        u_position: String(targetU),
        face,
      });
      fetch(`/racks/${rackId}/devices/from-template`, {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body,
      })
        .then(async (res) => {
          if (isTurnedAway(res)) return;
          if (!res.ok) throw new Error(await res.text());
          showToast(`Mounted ${payload.model} at U${targetU}`, false);
          refreshRackElevations();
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

  // --- Keyboard Shortcuts, Modal Focus Trap & Tab Arrow Navigation ---
  document.addEventListener("keydown", (e) => {
    const confirmModal = document.getElementById("bp-confirm-modal");
    if (confirmModal && !confirmModal.hidden) {
      if (e.key === "Escape") {
        e.preventDefault();
        closeConfirmModal();
        return;
      }
      if (e.key === "Tab") {
        const focusables = [...confirmModal.querySelectorAll('button:not([disabled]), [href], input:not([disabled]), [tabindex]:not([tabindex="-1"])')];
        if (focusables.length > 0) {
          const first = focusables[0];
          const last = focusables[focusables.length - 1];
          if (e.shiftKey && (document.activeElement === first || !confirmModal.contains(document.activeElement))) {
            e.preventDefault();
            last.focus();
          } else if (!e.shiftKey && (document.activeElement === last || !confirmModal.contains(document.activeElement))) {
            e.preventDefault();
            first.focus();
          }
        }
        return;
      }
      return;
    }

    // Arrow-key navigation between inspector tabs per WAI-ARIA tablist pattern.
    const focusedTab = e.target?.closest?.('[role="tab"][data-inspector-tab]');
    if (focusedTab && (e.key === "ArrowLeft" || e.key === "ArrowRight" || e.key === "Home" || e.key === "End")) {
      const tablist = focusedTab.closest('[role="tablist"]');
      const tabs = tablist ? [...tablist.querySelectorAll('[role="tab"][data-inspector-tab]')] : [];
      const idx = tabs.indexOf(focusedTab);
      if (idx >= 0 && tabs.length > 1) {
        e.preventDefault();
        let nextIdx = idx;
        if (e.key === "ArrowRight") nextIdx = (idx + 1) % tabs.length;
        else if (e.key === "ArrowLeft") nextIdx = (idx - 1 + tabs.length) % tabs.length;
        else if (e.key === "Home") nextIdx = 0;
        else if (e.key === "End") nextIdx = tabs.length - 1;
        tabs[nextIdx].focus();
        tabs[nextIdx].click();
      }
      return;
    }

    if (e.key === "Escape") {
      closeConfirmModal();
      const openSwitcher = document.querySelector("details[data-rack-switcher][open]");
      if (openSwitcher) openSwitcher.removeAttribute("open");
      if (patchState.active && (patchState.portA || patchState.movingCable)) {
        setPatchMode(true);
      } else if (patchState.active) {
        setPatchMode(false);
      } else {
        clearSelectedCable();
      }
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
        document.querySelector('[data-face-switch="front"]')?.click();
        break;
      case "r":
        document.querySelector('[data-face-switch="rear"]')?.click();
        break;
      case "s":
        document.querySelector('[data-face-switch="split"]')?.click();
        break;
      case "c":
        document.querySelector("[data-toggle-cables]")?.click();
        break;
      case "p":
        setPatchMode(!patchState.active);
        break;
    }
  });

  // --- Home & Machine Pages: Tabs and Live Refresh ---
  let fleetRefreshDebounce = null;
  let fleetReloadForced = false;

  // The part of the home page or a machine's page that fetches itself again on a "fleet" signal.
  function fleetLive() {
    return document.querySelector("[data-fleet-live]");
  }

  function activeFleetTab() {
    return document.querySelector("[data-fleet-tabs-root]")?.dataset.activeTab || "";
  }

  function activateFleetTab(root, targetTab) {
    if (!root || !targetTab) return;
    root.dataset.activeTab = targetTab;
    root.querySelectorAll("[data-fleet-tab]").forEach((btn) => {
      btn.setAttribute("aria-selected", btn.dataset.fleetTab === targetTab ? "true" : "false");
    });
    root.querySelectorAll("[data-fleet-panel]").forEach((panel) => {
      panel.hidden = panel.dataset.fleetPanel !== targetTab;
    });
  }

  document.addEventListener("click", (e) => {
    const tabBtn = e.target.closest?.("[data-fleet-tab]");
    if (tabBtn) {
      activateFleetTab(tabBtn.closest("[data-fleet-tabs-root]"), tabBtn.dataset.fleetTab);
      return;
    }
    const jumpBtn = e.target.closest?.("[data-fleet-jump-tab]");
    if (jumpBtn) {
      activateFleetTab(jumpBtn.closest("[data-fleet-tabs-root]"), jumpBtn.dataset.fleetJumpTab);
      return;
    }
    if (e.target.closest?.("[data-fleet-reload-inspector]")) {
      fleetReloadForced = true;
      refreshFleetLive();
    }
  });

  // With quiet set to true, only the live data of a virtual machine changed. That is no reason to
  // say that settings being edited are out of date.
  let fleetRefreshQuiet = true;
  function scheduleFleetLiveRefresh(quiet) {
    if (!fleetLive()) return;
    if (quiet !== true) fleetRefreshQuiet = false;
    if (fleetRefreshDebounce) return;
    fleetRefreshDebounce = setTimeout(() => {
      fleetRefreshDebounce = null;
      refreshFleetLive(fleetRefreshQuiet);
      fleetRefreshQuiet = true;
    }, 150);
  }

  // A preview being read and settings being edited stay as they are until the user asks.
  function heldFleetView(live) {
    return Boolean(live.querySelector("[data-reviewed-preview-id]")) || activeFleetTab() === "settings";
  }

  // Whether the open tab shows the virtual machine of a machine, which changes with the live data.
  function showsGuest() {
    return activeFleetTab() === "overview" && Boolean(fleetLive()?.querySelector("[data-machine-guest]"));
  }

  let fleetRequestQuiet = false;
  function refreshFleetLive(quiet = false) {
    const live = fleetLive();
    if (!live || !window.htmx) return;
    if (isConfirmModalOpen()) {
      fleetRefreshDeferred = true;
      return;
    }
    if (!fleetReloadForced && heldFleetView(live)) {
      if (quiet) return;
      const banner = live.querySelector("[data-fleet-stale-banner]");
      if (banner) banner.hidden = false;
      return;
    }
    fleetRequestQuiet = quiet;
    window.htmx.trigger(live, "bp:fleet-refresh");
  }

  // Ask for the tab that is open (a listener rather than eval'd hx-vals, so strict CSP holds).
  document.addEventListener("htmx:config:request", (e) => {
    if (!e.target?.matches?.("[data-fleet-live]")) return;
    const tab = activeFleetTab();
    if (tab) e.detail.ctx.request.body.set("tab", tab);
    e.detail.ctx.bpFleet = { tab, forced: fleetReloadForced, quiet: fleetRequestQuiet };
    fleetReloadForced = false;
  });

  // Don't morph under a dialog, or into a tab or preview that was opened in the meantime.
  document.addEventListener("htmx:before:swap", (e) => {
    const asked = e.detail?.ctx?.bpFleet;
    if (!asked) return;
    if (isConfirmModalOpen()) {
      e.preventDefault();
      fleetRefreshDeferred = true;
      return;
    }
    const live = fleetLive();
    if (asked.tab !== activeFleetTab() || (!asked.forced && live && heldFleetView(live))) {
      e.preventDefault();
      scheduleFleetLiveRefresh(asked.quiet);
    }
  });

  // --- Auth Password Reveal, Segmented PIN Input & Server-Enforced Idle Lock ---
  let sseController = null;
  let lastUserActivityAt = Date.now();
  let lastServerPingAt = Date.now();
  let hasUnreportedActivity = false;
  let unlocks = 0; // goes up with each unlock here and each "open" from another tab, so older answers can be told apart
  let lockKnown = false; // the server knows of the lock on the lock screen, so once it says "open", that has ended
  let lockAnswered = null; // settles with the answer to the last request to lock, or after 5 seconds
  let unlockTries = 0;
  let sessionChecks = 0;
  let askTimer = null;
  let leftAt = -Infinity; // when the page last made way for another one, or for a download
  let sessionNews = null; // tells the other tabs "locked", "open" or "ended", see initLockAndAuthControls

  function isLockOverlayOpen() {
    const ov = document.getElementById("bp-lock-overlay");
    return Boolean(ov && !ov.hidden);
  }

  // What an answer of the server says about the session: "open", "locked", "idle" if nobody has locked it but its time
  // has run out, "ended", or "" for an error. Without a session the server leads to the sign-in page, or to the setup
  // if it has no data: htmx by a header, others by a redirect.
  function sessionSays(res) {
    const { pathname } = new URL(res.headers.get("HX-Redirect") || res.url, location.href);
    if (pathname === "/login" || pathname === "/setup") return "ended";
    if (res.status === 423) return res.headers.get("X-Backplane-Locked") === "idle" ? "idle" : "locked";
    return res.ok ? "open" : "";
  }

  // Asks the server about the session, and shows the page, the lock screen or the sign-in page as it says. Without
  // an answer the page stays as it is, because that is a restart or a lost connection. Only if the server has just
  // refused something because of the lock, or the page has been idle for too long (heard), the page locks.
  function checkSession(heard = "") {
    if (!document.getElementById("bp-lock-overlay")) return; // a kiosk has no session
    const sentAt = unlocks;
    const wasKnown = lockKnown;
    const check = ++sessionChecks;
    // Something small that doesn't count as activity.
    fetch("/home/badge", {
      headers: { "HX-Request": "true" },
      cache: "no-store", // with the browser's cache, it would wait for an earlier question that is still open
      signal: AbortSignal.timeout(10000),
    })
      .then((res) => {
        const mins = res.headers.get("X-Backplane-Idle-Lock");
        if (mins) document.body.dataset.idleLockMins = mins; // it may have changed since the page was loaded
        return sessionSays(res);
      })
      .catch(() => "")
      .then((says) => {
        const state = says || heard;
        if (says === "ended") {
          // A page that is on its way isn't cut off: it can hold recovery codes, which are shown only once.
          if (heard === "ended" && performance.now() - leftAt > 30000) window.location.replace("/login");
          else askAgain(says);
        } else if (state === "locked" || state === "idle") {
          if (sentAt !== unlocks) {
            askAgain(state); // this may be older than the unlock
            return;
          }
          if (!isLockOverlayOpen()) {
            if (says === "idle") lockSessionNow("idle"); // puts it in the audit log
            else showLockOverlay(state);
          }
          lockKnown = true;
        } else if (says === "open" && wasKnown && sentAt === unlocks && check === sessionChecks) {
          // Only the newest answer can end a lock, and only one that the server knew about when it was asked.
          hideLockOverlay();
        }
      });
  }

  // Asks again after a refusal. A new password gives all tabs a new cookie, and "ended" may still be about the old
  // one, so that waits a second.
  function askAgain(heard) {
    if (askTimer && heard === "ended") return; // more refusals don't put it off
    clearTimeout(askTimer);
    askTimer = setTimeout(() => {
      askTimer = null;
      checkSession(heard);
    }, heard === "ended" ? 1000 : 0);
  }

  // True if the server refused a request because the session is locked or has ended. The answer may be older than
  // the last unlock or sign-in, so it is only a reason to ask.
  function isTurnedAway(res) {
    const says = sessionSays(res);
    if (!says || says === "open") return false;
    askAgain(says);
    return true;
  }

  function setLockCardError(card, msg) {
    if (!card) return;
    const errEl = card.querySelector("[data-lock-error]");
    if (!errEl) return;
    errEl.textContent = msg || "";
    errEl.hidden = !msg;
  }

  function shakeLockCard(card) {
    if (!card) return;
    card.classList.remove("bp-shake");
    void card.offsetWidth;
    card.classList.add("bp-shake");
  }

  function clearLockCardInputs(card) {
    if (!card) return;
    card.querySelectorAll("[data-pin-box]").forEach((inp) => {
      inp.value = "";
      inp.classList.remove("bp-pin-filled");
    });
    const combined = card.querySelector("[data-pin-combined]");
    if (combined) combined.value = "";
    card.querySelectorAll("[data-lock-input]").forEach((inp) => {
      inp.value = "";
    });
  }

  function focusActiveLockInput(card) {
    if (!card) return;
    const method = card.dataset.lockActiveMethod || card.dataset.lockDefaultMethod || "password";
    if (method === "pin") {
      const firstBox = card.querySelector('[data-pin-box="0"]');
      if (firstBox) firstBox.focus();
      return;
    }
    const inp = card.querySelector(`[data-lock-input="${method}"]`);
    if (inp) inp.focus();
  }

  function switchLockCardMethod(card, method) {
    if (!card) return;
    if (card.dataset.lockRequireTotp === "true" && method !== "totp") {
      method = "totp";
    }
    if (method === "pin" && (card.dataset.lockHasPin !== "true" || card.dataset.lockPinLocked === "true")) {
      method = "password";
    }
    card.dataset.lockActiveMethod = method;
    card.querySelectorAll("[data-lock-panel]").forEach((panel) => {
      panel.hidden = panel.dataset.lockPanel !== method;
    });
    card.querySelectorAll("[data-lock-switch]").forEach((btn) => {
      const m = btn.dataset.lockSwitch;
      const unavailable =
        (m === "pin" && (card.dataset.lockHasPin !== "true" || card.dataset.lockPinLocked === "true")) ||
        (m === "totp" && card.dataset.lockHasTotp !== "true");
      btn.hidden = m === method || unavailable;
    });
    clearLockCardInputs(card);
    focusActiveLockInput(card);
  }

  // Behind the lock screen, nothing is within reach of the keyboard either.
  function setBehindLock(ov, behind) {
    for (const el of document.body.children) {
      if (el !== ov) el.inert = behind;
    }
  }

  function showLockOverlay(reason = "manual") {
    const ov = document.getElementById("bp-lock-overlay");
    if (!ov) return;
    const card = ov.querySelector("[data-lock-card]");
    const sub = card?.querySelector("[data-lock-subtitle]");
    const idleMins = parseInt(document.body?.dataset?.idleLockMins || "0", 10);
    if (sub) {
      sub.textContent = reason === "idle" && idleMins > 0 ? `Locked after ${idleMins} minutes` : "Locked";
    }
    setLockCardError(card, "");
    closeConfirmModal("lock");
    if (fleetRefreshDebounce) {
      clearTimeout(fleetRefreshDebounce);
      fleetRefreshDebounce = null;
    }
    hidePortCard();
    if (sseController) sseController.pause();
    lockKnown = false;
    document.body.classList.add("bp-locked");
    setBehindLock(ov, true);
    ov.hidden = false;
    switchLockCardMethod(card, card?.dataset.lockDefaultMethod || "password");
  }

  function hideLockOverlay() {
    const ov = document.getElementById("bp-lock-overlay");
    if (!ov) return;
    unlocks++;
    lockKnown = false;
    const card = ov.querySelector("[data-lock-card]");
    setLockCardError(card, "");
    clearLockCardInputs(card);
    ov.hidden = true;
    setBehindLock(ov, false);
    document.body.classList.remove("bp-locked");
    lastUserActivityAt = Date.now();
    lastServerPingAt = Date.now();
    hasUnreportedActivity = false;
    if (sseController) sseController.resume();
    scheduleFleetLiveRefresh();
  }

  function lockSessionNow(reason = "manual") {
    showLockOverlay(reason);
    const sentAt = unlocks;
    const answer = fetch("/account/lock", {
      method: "POST",
      headers: {
        Accept: "application/json",
        "Content-Type": "application/x-www-form-urlencoded",
      },
      body: new URLSearchParams({ reason }),
    })
      .then((res) => {
        if (isTurnedAway(res) || !res.ok) return;
        sessionNews.postMessage("locked");
        lockKnown = true;
        if (sentAt !== unlocks) checkSession(); // it may have locked the session again after the unlock
      })
      .catch(() => {}); // Overlay stays locked even if network momentarily blips.
    lockAnswered = Promise.race([answer, new Promise((done) => setTimeout(done, 5000))]);
  }

  function syncPINGroup(form) {
    const boxes = [...form.querySelectorAll("[data-pin-box]")];
    const combined = form.querySelector("[data-pin-combined]");
    const val = boxes.map((b) => b.value).join("");
    if (combined) combined.value = val;
    boxes.forEach((b) => b.classList.toggle("bp-pin-filled", b.value.length > 0));
    return { val, complete: boxes.length > 0 && val.length === boxes.length };
  }

  function initLockAndAuthControls() {
    // Password reveal toggles on Sign-in / Setup pages
    document.addEventListener("click", (e) => {
      const toggleBtn = e.target.closest?.("[data-toggle-password]");
      if (toggleBtn) {
        const target = document.getElementById(toggleBtn.dataset.togglePassword);
        if (target) {
          target.type = target.type === "password" ? "text" : "password";
          target.focus();
        }
        return;
      }

      const lockBtn = e.target.closest?.("[data-bp-lock-now]");
      if (lockBtn) {
        e.preventDefault();
        lockSessionNow("manual");
        return;
      }

      const switchBtn = e.target.closest?.("[data-lock-switch]");
      if (switchBtn) {
        const card = switchBtn.closest("[data-lock-card]");
        setLockCardError(card, "");
        switchLockCardMethod(card, switchBtn.dataset.lockSwitch);
      }
    });

    // Segmented PIN digit box input, backspace, and paste
    document.addEventListener("input", (e) => {
      const box = e.target.closest?.("[data-pin-box]");
      if (!box) return;
      const form = box.closest('form[data-lock-form="pin"]');
      if (!form) return;
      const digits = (box.value || "").replace(/\D+/g, "");
      const boxes = [...form.querySelectorAll("[data-pin-box]")];
      const idx = boxes.indexOf(box);
      if (digits.length > 1) {
        for (let i = 0; i < digits.length && idx + i < boxes.length; i++) {
          boxes[idx + i].value = digits[i];
        }
        const nextIdx = Math.min(idx + digits.length, boxes.length - 1);
        boxes[nextIdx].focus();
      } else {
        box.value = digits.slice(0, 1);
        if (box.value && idx < boxes.length - 1) {
          boxes[idx + 1].focus();
        }
      }
      const { complete } = syncPINGroup(form);
      if (complete) {
        form.requestSubmit();
      }
    });

    document.addEventListener("keydown", (e) => {
      const box = e.target.closest?.("[data-pin-box]");
      if (!box) return;
      const form = box.closest('form[data-lock-form="pin"]');
      if (!form) return;
      const boxes = [...form.querySelectorAll("[data-pin-box]")];
      const idx = boxes.indexOf(box);
      if (e.key === "Backspace" && !box.value && idx > 0) {
        e.preventDefault();
        boxes[idx - 1].value = "";
        boxes[idx - 1].focus();
        syncPINGroup(form);
      } else if (e.key === "ArrowLeft" && idx > 0) {
        e.preventDefault();
        boxes[idx - 1].focus();
      } else if (e.key === "ArrowRight" && idx < boxes.length - 1) {
        e.preventDefault();
        boxes[idx + 1].focus();
      }
    });

    document.addEventListener("paste", (e) => {
      const box = e.target.closest?.("[data-pin-box]");
      if (!box) return;
      const form = box.closest('form[data-lock-form="pin"]');
      if (!form) return;
      const text = (e.clipboardData?.getData("text") || "").replace(/\D+/g, "");
      if (!text) return;
      e.preventDefault();
      const boxes = [...form.querySelectorAll("[data-pin-box]")];
      for (let i = 0; i < boxes.length; i++) {
        boxes[i].value = text[i] || "";
      }
      const { complete } = syncPINGroup(form);
      if (complete) {
        form.requestSubmit();
      } else {
        const nextEmpty = boxes.find((b) => !b.value) || boxes[boxes.length - 1];
        nextEmpty.focus();
      }
    });

    // Unlock form submission (AJAX in-place for overlay; normal POST redirect for standalone /lock page)
    document.addEventListener("submit", async (e) => {
      const form = e.target.closest?.("form[data-lock-form]");
      if (!form) return;
      const card = form.closest("[data-lock-card]");
      if (form.dataset.lockForm === "pin") {
        const { val, complete } = syncPINGroup(form);
        if (!complete || val.length < 4) {
          e.preventDefault();
          setLockCardError(card, "Enter your full PIN.");
          shakeLockCard(card);
          return;
        }
      }
      if (!card || card.dataset.lockOverlay !== "true") {
        return; // Standalone /lock page submits natively and redirects back to nextURL.
      }
      e.preventDefault();
      setLockCardError(card, "");
      const body = new URLSearchParams(new FormData(form));
      // A request to lock that is still on its way must not arrive after this one, so wait for its answer.
      // Of what is entered in the meantime, only the last counts.
      const attempt = ++unlockTries;
      await lockAnswered;
      if (attempt !== unlockTries) return;
      try {
        const res = await fetch("/account/unlock", {
          method: "POST",
          headers: {
            Accept: "application/json",
            "Content-Type": "application/x-www-form-urlencoded",
          },
          body,
        });
        if (isTurnedAway(res)) return;
        const data = await res.json().catch(() => ({}));
        if (res.ok && data.unlocked) {
          hideLockOverlay();
          sessionNews.postMessage("open");
          return;
        }
        setLockCardError(card, data.error || "Unlock failed.");
        shakeLockCard(card);
        if (data.pin_locked) {
          card.dataset.lockPinLocked = "true";
          switchLockCardMethod(card, "password");
        } else {
          clearLockCardInputs(card);
          focusActiveLockInput(card);
        }
      } catch {
        setLockCardError(card, "Backplane doesn't answer. Try again.");
        shakeLockCard(card);
      }
    });

    // Focus standalone /lock page input immediately on load
    const standaloneCard = document.querySelector('[data-lock-card][data-lock-overlay="false"]');
    if (standaloneCard) {
      focusActiveLockInput(standaloneCard);
    }

    // The tabs of a browser share the session, so they tell each other when it's locked, unlocked, in use or gone.
    sessionNews = new BroadcastChannel("bp-session");
    const path = window.location.pathname;
    if (path === "/login") sessionNews.postMessage("ended");
    if (path === "/login" || path === "/lock") {
      // The server leads on from here once the session is open, and from the lock page also when it has ended.
      sessionNews.onmessage = (e) => {
        if (e.data === "open" || (e.data === "ended" && path === "/lock")) window.location.replace(window.location.href);
      };
    }
    // Idle auto-lock tracker (active ONLY on authenticated AppShell pages, never on /d/<slug> kiosks)
    if (!document.body.hasAttribute("data-idle-lock-mins")) return;
    sessionNews.onmessage = (e) => {
      if (e.data === "open") {
        lastUserActivityAt = Date.now(); // the server counts all tabs together as well
        unlocks++;
      }
      if (e.data !== "open" || isLockOverlayOpen()) checkSession();
    };
    sessionNews.postMessage("open");

    const markActivity = () => {
      if (isLockOverlayOpen()) return;
      lastUserActivityAt = Date.now();
      hasUnreportedActivity = true;
    };
    ["pointerdown", "keydown", "wheel", "touchstart"].forEach((evt) => {
      window.addEventListener(evt, markActivity, { passive: true });
    });

    const checkIdle = () => {
      if (isLockOverlayOpen()) return;
      const now = Date.now();
      const idleMins = parseInt(document.body.dataset.idleLockMins, 10);
      if (idleMins > 0 && now - lastUserActivityAt >= idleMins * 60 * 1000) {
        checkSession("idle"); // the server counts all tabs together, and with the time that is set now
        return;
      }
      if (hasUnreportedActivity && now - lastServerPingAt >= 60 * 1000) {
        hasUnreportedActivity = false;
        lastServerPingAt = now;
        fetch("/account/activity", { method: "POST" })
          .then((res) => {
            if (!isTurnedAway(res) && res.ok) sessionNews.postMessage("open");
          })
          .catch(() => {});
      }
    };

    setInterval(checkIdle, 15000);
    document.addEventListener("visibilitychange", () => {
      if (!document.hidden) checkIdle();
    });
  }

  // --- Live SSE Connection + Kiosk Fallback Timer ---
  let fallbackTimer = null;

  function startFallbackPolling() {
    if (fallbackTimer) return;
    if (fleetLive()) {
      fallbackTimer = setInterval(() => {
        scheduleFleetLiveRefresh();
      }, 10000);
      return;
    }
    const rawSec = parseInt(document.body?.dataset?.refreshSec || "0", 10);
    if (!rawSec || rawSec < 2) return;
    fallbackTimer = setInterval(() => {
      document.body.dispatchEvent(new CustomEvent("backplane:refresh", { detail: { topic: "fallback" } }));
    }, rawSec * 1000);
  }

  function stopFallbackPolling() {
    if (!fallbackTimer) return;
    clearInterval(fallbackTimer);
    fallbackTimer = null;
  }

  function connectSSE() {
    const sseEl = document.querySelector("[data-sse-url]");
    if (!sseEl) {
      // Without a stream that ends with the session, ask whenever the page comes into view, also out of a cache,
      // and as often as the server checks the streams.
      const checkIfVisible = () => {
        if (!document.hidden) checkSession();
      };
      window.addEventListener("pageshow", () => checkSession());
      document.addEventListener("visibilitychange", checkIfVisible);
      setInterval(checkIfVisible, 25000);
      return;
    }
    const url = sseEl.dataset.sseUrl;
    if (!url) return;

    let backoff = 1500;
    let activeES = null;
    let reconnectTimer = null;
    let closedForNav = false;
    let hasConnectedOnce = false;

    function closeSSE() {
      closedForNav = true;
      if (reconnectTimer) {
        clearTimeout(reconnectTimer);
        reconnectTimer = null;
      }
      if (activeES) {
        activeES.close();
        activeES = null;
      }
      stopFallbackPolling();
    }

    function open() {
      if (closedForNav || isLockOverlayOpen()) return;
      if (activeES) {
        activeES.close();
        activeES = null;
      }
      const es = new EventSource(url);
      activeES = es;
      const dot = document.getElementById("sse-status-dot");
      const label = document.getElementById("sse-status-label");

      es.addEventListener("open", () => {
        backoff = 1500;
        stopFallbackPolling();
        if (dot) {
          dot.classList.remove("bg-warn", "bg-bad");
          dot.classList.add("bg-good", "sse-live");
        }
        if (label) label.textContent = "Live";
        // Refresh from SQLite only on actual SSE reconnects, never on initial page open.
        if (hasConnectedOnce) {
          document.body.dispatchEvent(new CustomEvent("backplane:home"));
          if (fleetLive()) {
            scheduleFleetLiveRefresh();
          } else if (document.getElementById("rack-studio")) {
            scheduleRackRefresh();
          } else {
            document.body.dispatchEvent(new CustomEvent("backplane:refresh", { detail: { topic: "reconnect" } }));
          }
        }
        hasConnectedOnce = true;
      });

      const handleUpdate = (topic) => {
        if (isLockOverlayOpen()) return;
        if (topic === "alerts" || topic === "fleet") document.body.dispatchEvent(new CustomEvent("backplane:home"));
        if (topic === "fleet" || ((topic === "alerts" || topic === "live") && document.getElementById("home-live"))) {
          scheduleFleetLiveRefresh();
          return;
        }
        if (topic === "live" && showsGuest()) {
          scheduleFleetLiveRefresh(true);
          return;
        }
        // In Rack Studio, re-GET the elevation fragment and morph it so zoom/drag/patch/tooltips stay untouched.
        const studio = document.getElementById("rack-studio");
        if (studio) {
          if (studio.dataset.rackMode !== "blueprint") scheduleRackRefresh();
          return;
        }
        document.body.dispatchEvent(new CustomEvent("backplane:refresh", { detail: { topic } }));
      };

      es.addEventListener("live", () => handleUpdate("live"));
      es.addEventListener("probes", () => handleUpdate("probes"));
      es.addEventListener("alerts", () => handleUpdate("alerts"));
      es.addEventListener("fleet", () => handleUpdate("fleet"));

      es.addEventListener("error", () => {
        if (closedForNav || isLockOverlayOpen() || activeES !== es) return;
        if (dot) {
          dot.classList.remove("bg-good", "sse-live");
          dot.classList.add("bg-warn");
        }
        if (label) label.textContent = "Reconnecting";
        startFallbackPolling();
        es.close();
        activeES = null;
        reconnectTimer = setTimeout(open, backoff);
        backoff = Math.min(backoff * 1.6, 15000);
        checkSession(); // the server also ends the stream when the session is locked or gone
      });
    }

    sseController = {
      pause: closeSSE,
      resume: () => {
        closedForNav = false;
        open();
      },
    };

    // Release the HTTP/1.1 SSE socket immediately on navigation so rapid multi-page browsing
    // never exhausts the browser's 6-connection-per-origin limit.
    window.addEventListener("beforeunload", () => {
      leftAt = performance.now();
      closeSSE();
      // A download gets here too, and then the page stays.
      setTimeout(() => {
        if (!activeES) sseController.resume();
      }, 1000);
    });
    window.addEventListener("pagehide", closeSSE);
    window.addEventListener("pageshow", (e) => {
      if (e.persisted && closedForNav && !isLockOverlayOpen()) {
        closedForNav = false;
        open();
      }
    });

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

  let cableResizeRaf = 0;

  function scheduleCableRedraw() {
    if (cableResizeRaf) return;
    cableResizeRaf = requestAnimationFrame(() => {
      cableResizeRaf = 0;
      drawRackCables(document);
    });
  }

  function observeStageResize() {
    if (typeof ResizeObserver === "undefined") return;
    const stage = document.querySelector(".studio-stage");
    if (!stage || stage._bpObserved) return;
    stage._bpObserved = true;
    const ro = new ResizeObserver(() => scheduleCableRedraw());
    ro.observe(stage);
  }

  document.addEventListener("DOMContentLoaded", () => {
    restoreSavedPaletteState();
    restoreSavedZoom();
    drawRackCables(document);
    observeStageResize();
    syncWidgetFormFields();
    connectSSE();
    startClock();
    initLockAndAuthControls();
    document.documentElement.dataset.bpReady = "1";

    // Show and inspect what a link leads to (?highlight_port=<id> or ?highlight_device=<id>).
    const { highlightPort, highlightDevice } = document.getElementById("rack-studio")?.dataset || {};
    const linked =
      (Number(highlightPort) && document.querySelector(`[data-port-id="${highlightPort}"]`)) ||
      (Number(highlightDevice) && document.querySelector(`:is(.rack-device-unit, [data-child-device-id])[data-device-id="${highlightDevice}"]`));
    if (linked) {
      linked.scrollIntoView({ behavior: "smooth", block: "center" });
      linked.click();
    }
  });

  // Network map: what the pointer or the keyboard is on lights up with its links and its way to the gateway.
  function traceTopology(el) {
    const map = document.getElementById("topo");
    if (!map) return;
    const lit = new Set((el?.dataset.topo || "").split(" "));
    map.toggleAttribute("data-ui-trace", !!el);
    map.querySelectorAll("[data-topo]").forEach((part) => part.toggleAttribute("data-ui-lit", lit.has(part.id)));
  }
  for (const [on, off] of [["pointerover", "pointerout"], ["focusin", "focusout"]]) {
    document.addEventListener(on, (e) => {
      const el = e.target.closest?.("#topo [data-topo]");
      if (el) traceTopology(el);
    });
    document.addEventListener(off, (e) => {
      if (e.target.closest?.("#topo [data-topo]")) traceTopology(null);
    });
  }

  // HX-Trigger events fire on the request's source element, or on document when the swap removed it,
  // so listen on document. bpRackDirty: an inspector mutation changed the rack; morph the elevation.
  document.addEventListener("bpRackDirty", () => {
    if (document.getElementById("rack-studio")) {
      refreshRackElevations();
    }
  });

  document.addEventListener("bpToast", (e) => {
    const detail = e.detail || {};
    if (detail.message) {
      showToast(String(detail.message), Boolean(detail.isError));
    }
  });

  document.addEventListener("bpFleetDirty", scheduleFleetLiveRefresh);

  // Keep every Rack Studio HTMX request aligned with the current active face (single source of truth).
  document.addEventListener("htmx:config:request", (e) => {
    const studio = document.getElementById("rack-studio");
    const elt = e.target;
    if (!studio || !elt?.closest || !studio.contains(elt)) return;
    const faceBtn = elt.closest("[data-face-switch]");
    if (faceBtn) {
      // Adopt the new face now, so a live refresh that replaces this request loads the same face.
      syncStudioFace(faceBtn.dataset.faceSwitch);
      return;
    }
    const ctx = e.detail.ctx;
    const body = ctx.request.body;
    const action = ctx.request.action || "";
    const curFace = studio.dataset.viewFace || "front";
    if (elt.matches("[data-palette-mount-form]")) {
      body.set("face", curFace === "rear" ? "rear" : "front");
      body.set("view_face", curFace);
    } else if (body.has("view_face")) {
      body.set("view_face", curFace);
    }
    if (/\/racks\/\d+\/(mode|update)$/.test(action) && body.has("face")) {
      body.set("face", curFace);
    }
    if (/^\/actions\/devices\//.test(action)) {
      body.set("view_face", curFace);
    }
    // Slot picker ?face= specifies the clicked rail (front/rear), not the studio view mode (split).
    const isSlotPicker = Boolean(elt.closest("[data-drop-face]")) || /\/racks\/\d+\/slot\/\d+/.test(action);
    if (!isSlotPicker && /[?&]face=/.test(action)) {
      ctx.request.action = action.replace(/([?&]face=)[^&]*/, `$1${encodeURIComponent(curFace)}`);
    }
  });

  // After the elevation is swapped or morphed: re-render client-drawn cables and hover traces,
  // and re-check patch mode against the new cable list. Selection, drag, and patch markers live
  // in data-ui-* attributes that morph leaves alone; zoom lives on #rack-studio outside the swap.
  function afterElevationSwap() {
    const studio = document.getElementById("rack-studio");
    const stage = document.querySelector("#rack-elevations-live [data-stage-face]");
    if (studio && stage?.dataset.stageMode && studio.dataset.rackMode && stage.dataset.stageMode !== studio.dataset.rackMode) {
      // The rack switched Live/Blueprint elsewhere; the studio shell differs, so reload it.
      window.location.reload();
      return;
    }
    if (stage?.dataset.stageFace) {
      syncStudioFace(stage.dataset.stageFace);
    }
    drawRackCables(document);
    rebindPatchStateAfterSwap();
    redrawRubberBand(lastPointerEvt);
    restoreInspectedSelection();
    if (activeHoverPort) {
      if (!activeHoverPort.isConnected) {
        hidePortCard();
      } else {
        const trace = computePortTraceForEl(activeHoverPort);
        showPortCard(activeHoverPort, lastPointerEvt, trace);
        if (!(patchState.active && (patchState.portA || patchState.movingCable))) {
          applyPortTraceHighlight(activeHoverPort, trace);
        }
      }
    }
    requestAnimationFrame(() => drawRackCables(document));
  }

  document.addEventListener("htmx:after:swap", (e) => {
    const target = e.detail?.ctx?.target;
    if (target && (target.id === "rack-elevations-live" || target.querySelector?.("[data-rack-canvas]"))) {
      afterElevationSwap();
    }
    if (target?.id === "topology-live") traceTopology(document.querySelector("#topo [data-topo]:is(:hover, :focus)"));
  });

  // htmx 4 swaps 4xx/5xx by default; the htmx-config meta tag restores no-swap for them, and this
  // handler surfaces the server's error text instead. Background refreshes stay quiet.
  document.addEventListener("htmx:response:error", (e) => {
    const ctx = e.detail.ctx;
    if (isTurnedAway(ctx.response.raw)) {
      delete ctx.hx.redirect; // htmx would leave the page without asking again
      return;
    }
    if (e.target?.matches?.("[data-fleet-live], #rack-elevations-live")) return;
    const msg = (ctx.text || "").trim();
    showToast(msg || "That didn't work. Try again.", true);
  });

  window.addEventListener("resize", () => {
    scheduleCableRedraw();
  });
})();
