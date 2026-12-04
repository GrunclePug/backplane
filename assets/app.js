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
  let pendingConfirmRequiresTOTP = false;
  let confirmRestoreFocus = null;
  let fleetRefreshDeferred = false;
  let fleetInspectorForceDeferred = false;
  let rackArcusRefreshDeferred = false;
  let rackArcusForceDeferred = false;

  function isConfirmModalOpen() {
    const modal = document.getElementById("bp-confirm-modal");
    return Boolean(modal && !modal.hidden);
  }

  function openConfirmModal(message, onConfirm, requireTOTP = false) {
    const modal = document.getElementById("bp-confirm-modal");
    const msgEl = document.getElementById("bp-confirm-message");
    const okBtn = document.getElementById("bp-confirm-ok");
    const totpWrap = document.getElementById("bp-confirm-totp-wrap");
    const totpInput = document.getElementById("bp-confirm-totp-input");
    if (!modal || !msgEl || !okBtn) {
      if (window.confirm(message)) onConfirm("");
      return;
    }
    confirmRestoreFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    pendingConfirm = onConfirm;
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

  function closeConfirmModal(cancelled = true) {
    const modal = document.getElementById("bp-confirm-modal");
    const wasOpen = modal && !modal.hidden;
    if (modal) modal.hidden = true;
    pendingConfirm = null;
    pendingConfirmRequiresTOTP = false;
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
      fleetInspectorForceDeferred = false;
      rackArcusRefreshDeferred = false;
      rackArcusForceDeferred = false;
      return;
    }
    if (fleetInspectorForceDeferred) {
      fleetInspectorForceDeferred = false;
      reloadFleetInspectorForce();
    }
    if (fleetRefreshDeferred && !fleetRefreshInFlight) {
      fleetRefreshDeferred = false;
      refreshFleetViews();
    }
    if (rackArcusRefreshDeferred || rackArcusForceDeferred) {
      const forceRack = rackArcusForceDeferred;
      rackArcusRefreshDeferred = false;
      rackArcusForceDeferred = false;
      refreshRackArcusInspector(forceRack);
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
      closeConfirmModal(true);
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
      closeConfirmModal(false);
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
    const aurApproveForm = e.target.closest("form[data-aur-approve-form]");
    if (aurApproveForm && !isHTMXForm(aurApproveForm)) {
      const expected = aurApproveForm.dataset.expectedPkgbase || "";
      const typed = aurApproveForm.querySelector('input[name="confirm_pkgbase"]')?.value?.trim() || "";
      if (expected && typed !== expected) {
        e.preventDefault();
        showToast(`Type "${expected}" exactly to confirm AUR approval.`, true);
        aurApproveForm.querySelector('input[name="confirm_pkgbase"]')?.focus();
        return;
      }
    }
    const batchForm = e.target.closest("form[data-fleet-batch-apply-form]");
    if (batchForm && !isHTMXForm(batchForm)) {
      if (batchForm.dataset.confirmed === "1") {
        delete batchForm.dataset.confirmed;
        return;
      }
      e.preventDefault();
      const checked = [...batchForm.querySelectorAll('input[name="preview_job_ids"]:checked')];
      if (checked.length === 0) {
        showToast("Select at least one reviewed preview to apply.", true);
        return;
      }
      const lines = checked.map((cb) => "• " + (cb.dataset.previewSummary || "#" + cb.value));
      const msg = `Apply ${checked.length} reviewed preview${checked.length === 1 ? "" : "s"} sequentially?\n\n${lines.join("\n")}`;
      const needTOTP = batchForm.dataset.confirmTotp === "true";
      openConfirmModal(
        msg,
        (totpCode) => {
          if (needTOTP && totpCode) setHiddenField(batchForm, "totp_code", totpCode);
          batchForm.dataset.confirmed = "1";
          batchForm.requestSubmit();
        },
        needTOTP
      );
      return;
    }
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

  document.addEventListener("htmx:confirm", (e) => {
    const msg = e.detail?.elt?.dataset?.confirm;
    if (!msg) return;
    e.preventDefault();
    openConfirmModal(msg, () => {
      e.detail.issueRequest(true);
    });
  });

  let lastPortClickTs = -1000;
  let lastChildClickTs = -1000;

  // Prevent parent device inspector HTMX requests when clicking a nested port, hosted child device, or while in Patch Mode.
  document.addEventListener("htmx:beforeRequest", (e) => {
    const elt = e.target;
    if (!elt || !elt.closest) return;
    if (
      patchState.active &&
      (elt.matches("[data-port-id]") || elt.classList.contains("rack-device-unit") || elt.matches("[data-child-device-id]"))
    ) {
      e.preventDefault();
      return;
    }
    const origTarget = e.detail?.triggeringEvent?.target || e.detail?.requestConfig?.triggeringEvent?.target;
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
          () => showToast("Copied link to clipboard", false),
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
          if (!res.ok) throw new Error(await res.text());
          return res.json();
        })
        .then((data) => {
          const input = document.getElementById("ipam-new-ip");
          if (input && data.ip) {
            input.value = data.ip;
            input.focus();
            showToast(`Next available IP: ${data.ip}`, false);
          }
        })
        .catch((err) => showToast(err.message || "No free IP found", true));
    }
  });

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
    let stateText = "Static";
    if (hasLive) {
      stateColor = info.admin_disabled
        ? "text-bad"
        : info.up
          ? speedColorClass(info.speed)
          : "text-mute";
      stateText = info.admin_disabled ? "Disabled" : info.up ? `${info.speed} Mbps` : "Down";
    } else if (info.rated_speed > 0) {
      stateColor = speedColorClass(info.rated_speed);
      stateText = formatSpeedMbps(info.rated_speed);
    }

    const lines = [
      `<div class="flex items-center justify-between gap-4 border-b border-line pb-1.5 mb-1.5">
         <span class="font-medium text-ink">${escapeHTML(info.device)} · ${escapeHTML(info.port)}</span>
         <span class="font-mono text-[11px] ${stateColor}">${stateText}</span>
       </div>`,
      `<div class="grid grid-cols-2 gap-x-4 gap-y-1 text-[11px] font-mono">
         <span class="text-mute">Connector</span><span class="text-right text-ink">${escapeHTML(info.kind || "RJ45")}</span>`,
    ];

    if (info.rated_speed > 0) {
      lines.push(
        `<span class="text-mute">Port speed</span><span class="text-right ${speedColorClass(info.rated_speed)}">${escapeHTML(formatSpeedMbps(info.rated_speed))}</span>`
      );
    }

    if (info.native_net || info.vlan) {
      const netLabel = info.native_net
        ? info.vlan
          ? `${info.native_net} (${info.vlan})`
          : info.native_net
        : `VLAN ${info.vlan}`;
      lines.push(`<span class="text-mute">Network</span><span class="text-right text-ink truncate">${escapeHTML(netLabel)}</span>`);
    }

    if (info.poe_active) {
      if (info.poe_w_known) {
        lines.push(
          `<span class="text-mute">PoE draw</span><span class="text-right text-warn">${Number(info.poe_w).toFixed(1)} W ${escapeHTML(info.poe_std || "")}</span>`
        );
      } else {
        lines.push(`<span class="text-mute">PoE</span><span class="text-right text-warn">Active (watts n/a)</span>`);
      }
    } else if (info.poe_enabled) {
      lines.push(`<span class="text-mute">PoE</span><span class="text-right text-mute">Ready</span>`);
    }

    if (info.sfp_present) {
      const opt = `${Number(info.sfp_rx_dbm || 0).toFixed(1)} / ${Number(info.sfp_tx_dbm || 0).toFixed(1)} dBm`;
      lines.push(`<span class="text-mute">SFP DOM</span><span class="text-right text-fast">${escapeHTML(opt)}</span>`);
      if (info.sfp_temp_c) {
        lines.push(`<span class="text-mute">SFP Temp</span><span class="text-right text-ink">${Number(info.sfp_temp_c).toFixed(1)}°C</span>`);
      }
    }

    if (info.lldp_neighbor) {
      lines.push(`<span class="text-mute">LLDP</span><span class="text-right text-accent truncate">${escapeHTML(info.lldp_neighbor)}</span>`);
    }

    if (info.rx || info.tx) {
      lines.push(
        `<span class="text-mute">Traffic</span><span class="text-right text-ink">${escapeHTML(info.rx)} / ${escapeHTML(info.tx)}</span>`
      );
    }
    lines.push(`</div>`);

    if (trace && Array.isArray(trace.branches) && trace.branches.length > 0) {
      const heading = trace.branches.length > 1 || trace.cables.length > 1 ? "Connections" : "Connection";
      const rows = [];
      for (const br of trace.branches) {
        br.hops.forEach((hop, idx) => {
          const sideLabel = hop.side === "rear" ? "REAR" : "FRONT";
          const sideBadgeCls =
            hop.side === "rear"
              ? "border-amber-400/40 bg-amber-400/10 text-amber-200"
              : "border-sky-400/35 bg-sky-400/10 text-sky-200";
          const dotColor = safeCableColor(hop.color);
          const typeText = formatCableType(hop.cableType);
          const prefix =
            idx === 0
              ? `<span class="rounded border px-1 py-px text-[9px] font-mono leading-none shrink-0 ${sideBadgeCls}">${sideLabel}</span>`
              : `<span class="text-mute font-mono text-[10px] pl-1 shrink-0">↳</span><span class="rounded border px-1 py-px text-[9px] font-mono leading-none shrink-0 ${sideBadgeCls}">${sideLabel}</span>`;
          rows.push(
            `<div class="flex items-center justify-between gap-2 text-[11px]">
               <div class="flex items-center gap-1.5 min-w-0">
                 ${prefix}
                 <span class="inline-block h-2 w-2 rounded-full shrink-0 border border-white/25" style="background:${dotColor}"></span>
                 <span class="text-ink truncate">${escapeHTML(hop.device)} · ${escapeHTML(hop.port)}</span>
               </div>
               <span class="font-mono text-[10px] text-mute shrink-0">${escapeHTML(typeText)}</span>
             </div>`
          );
        });
      }
      lines.push(
        `<div class="mt-2 border-t border-line pt-1.5 space-y-1">
           <div class="text-[10px] uppercase tracking-wider text-mute font-mono">${heading}</div>
           ${rows.join("")}
         </div>`
      );
    }

    if (Array.isArray(info.clients) && info.clients.length > 1) {
      const items = info.clients.slice(0, 4).map((c) => `<div class="truncate text-ink">${escapeHTML(c)}</div>`).join("");
      const extra = info.clients.length > 4 ? `<div class="text-mute">+${info.clients.length - 4} more</div>` : "";
      lines.push(
        `<div class="mt-2 border-t border-line pt-1.5 text-[11px] font-mono">
           <div class="font-sans text-mute mb-0.5">${info.clients.length} clients</div>${items}${extra}
         </div>`
      );
    } else if (info.client) {
      lines.push(
        `<div class="mt-2 border-t border-line pt-1.5 text-[11px]">
           <div class="text-ink font-medium">${escapeHTML(info.client)}</div>
           <div class="font-mono text-mute">${escapeHTML(info.client_ip || "")}${info.client_mac ? "  " + escapeHTML(info.client_mac) : ""}</div>
         </div>`
      );
    }

    return lines.join("");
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
    if (patchState.active && patchState.canvas) {
      if (patchState.movingCable && patchState.anchorEl) {
        drawRubberBandCable(patchState.canvas, patchState.anchorEl, e, patchState.movingCable.color);
      } else if (patchState.portAEl) {
        drawRubberBandCable(patchState.canvas, patchState.portAEl, e);
      }
    }
  });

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
    document.querySelectorAll(".port-selected, .device-selected").forEach((el) => {
      el.classList.remove("port-selected", "device-selected");
    });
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
    document.querySelectorAll(".device-trace-highlight").forEach((el) => {
      el.classList.remove("device-trace-highlight");
      el.style.removeProperty("--trace-color");
    });
    document.querySelectorAll(".port-trace-highlight").forEach((el) => {
      el.classList.remove("port-trace-highlight");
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
        dot.setAttribute("stroke", dark ? "#cbd5e1" : "#0b0d10");
        dot.setAttribute("stroke-width", "1.2");
      } else {
        dot.setAttribute("r", "4.2");
        dot.setAttribute("fill", "#0b0e14");
        dot.setAttribute("stroke", accent);
        dot.setAttribute("stroke-width", "2");
      }
      g.appendChild(dot);
    }

    const mx = Math.max(22, Math.min(localW - 22, 0.125 * pA.x + 0.375 * cx1 + 0.375 * cx2 + 0.125 * pB.x));
    const my = Math.max(10, Math.min(localH - 10, 0.125 * pA.y + 0.375 * cy1 + 0.375 * cy2 + 0.125 * pB.y));
    const faceLabel = (cable.port_a_side || "front") === "rear" && (cable.port_b_side || "front") === "rear"
      ? "REAR"
      : (cable.port_a_side || "front") === "front" && (cable.port_b_side || "front") === "front"
        ? "FRONT"
        : "PASS";

    const pill = document.createElementNS(ns, "rect");
    pill.setAttribute("x", String(mx - 19));
    pill.setAttribute("y", String(my - 7.5));
    pill.setAttribute("width", "38");
    pill.setAttribute("height", "15");
    pill.setAttribute("rx", "3");
    pill.setAttribute("fill", "#0b0e14");
    pill.setAttribute("stroke", accent);
    pill.setAttribute("stroke-width", "1.2");
    g.appendChild(pill);

    const lbl = document.createElementNS(ns, "text");
    lbl.setAttribute("x", String(mx));
    lbl.setAttribute("y", String(my));
    lbl.setAttribute("text-anchor", "middle");
    lbl.setAttribute("dominant-baseline", "central");
    lbl.setAttribute("fill", "#eef1f5");
    lbl.setAttribute("font-size", "8");
    lbl.setAttribute("font-weight", "600");
    lbl.setAttribute("font-family", "var(--font-mono)");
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
          devEl.classList.add("device-trace-highlight");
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
          pEl.classList.add("port-trace-highlight");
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
          dot.setAttribute("stroke", dark ? "#cbd5e1" : "#0b0d10");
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
          title.textContent = `${c.label || formatCableType(c.cable_type)}: ${c.device_a}:${c.port_a} — ${c.device_b}:${c.port_b} (click to edit or remove)`;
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
          pEl.classList.add("port-trace-highlight");
          pEl.style.setProperty("--trace-color", color);
        });
      });
      [cable.device_a_id, cable.device_b_id].forEach((devId) => {
        if (!devId) return;
        cv.querySelectorAll(`[data-device-id="${devId}"]`).forEach((devEl) => {
          devEl.classList.add("device-trace-highlight");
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
      el.classList.toggle("port-occupied-blocked", isBlocked);
      el.classList.toggle("port-grabbed", isGrabbedOrigin);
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
    document.querySelectorAll(".port-selected, .port-grabbed").forEach((el) => {
      el.classList.remove("port-selected", "port-grabbed");
    });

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
      status.textContent = on ? "Select a free port to patch, or click a cabled port to move its end" : "";
    }
    syncPatchPortStates();
  }

  function syncStudioFace(nextFace) {
    const studio = document.getElementById("rack-studio");
    const rackId = studio?.dataset.rackId;
    if (!studio || !rackId || !nextFace) return;
    studio.dataset.viewFace = nextFace;
    const elev = document.getElementById("rack-elevations-live");
    if (elev) elev.dataset.fragmentUrl = `/racks/${rackId}/fragment?face=${encodeURIComponent(nextFace)}`;
    document.querySelectorAll("[data-face-switch]").forEach((btn) => {
      const active = btn.dataset.faceSwitch === nextFace;
      btn.classList.toggle("bg-raised", active);
      btn.classList.toggle("text-ink", active);
      btn.classList.toggle("font-medium", active);
      btn.classList.toggle("shadow-xs", active);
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
      document.querySelectorAll(`[data-port-id="${pid}"]`).forEach((el) => el.classList.add("port-selected"));
      return;
    }
    const devRoot = insp.querySelector("[data-inspected-device-id]");
    if (devRoot) {
      const did = devRoot.dataset.inspectedDeviceId;
      document.querySelectorAll(`[data-device-id="${did}"], [data-child-device-id="${did}"]`).forEach((el) => {
        el.classList.add("device-selected");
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
      newAnchor.classList.add("port-selected");
    } else if (patchState.portA) {
      const sel = `[data-port-id="${patchState.portA}"][data-port-side="${patchState.portASide}"]`;
      const newPortA = document.querySelector(sel);
      if (!newPortA || newPortA.classList.contains("port-cabled")) {
        setPatchMode(true);
        return;
      }
      patchState.portAEl = newPortA;
      patchState.canvas = newPortA.closest("[data-rack-canvas]");
      newPortA.classList.add("port-selected");
    }
    syncPatchPortStates();
  }

  let pendingFaceXhr = null;
  let dirtyRefreshRackId = null;

  function refreshRackElevations(rackId) {
    if (pendingFaceXhr) {
      dirtyRefreshRackId = rackId;
      return;
    }
    const el = document.getElementById("rack-elevations-live");
    if (el && window.htmx) {
      const url = el.dataset.fragmentUrl || `/racks/${rackId}/fragment`;
      window.htmx.ajax("GET", url, { target: "#rack-elevations-live", swap: "innerHTML" });
    } else {
      window.location.reload();
    }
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
          document.querySelectorAll(".port-selected, .device-selected").forEach((el) => {
            el.classList.remove("port-selected", "device-selected");
          });
          childCard.classList.add("device-selected");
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
            if (anchorEl) anchorEl.classList.add("port-selected");
            if (status) {
              status.textContent = `Moving cable end from ${label} (anchored at ${existingOnPort.otherLabel}) — click a free port, or click ${label} to cancel`;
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
          portBtn.classList.add("port-selected");
          if (status) status.textContent = `${label} selected — click destination port`;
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
            showToast("Cannot connect a port to itself — click a different free port", true);
            return;
          }
          // Block plugging into any port side that already has a cable!
          if (existingOnPort) {
            showToast(`${label} already has a cable — click a free port`, true);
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
              if (!res.ok) throw new Error((await res.text()) || "Could not move cable end");
              showToast(`Moved cable end to ${label}`, false);
              const movedId = String(cable.id);
              setPatchMode(true);
              refreshRackElevations(rackId);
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
          showToast("Cannot connect a port to itself — click a different port", true);
          return;
        }
        // Block connecting a second cable onto an already-occupied port side!
        if (existingOnPort) {
          showToast(`${label} already has a cable — click a free port`, true);
          return;
        }

        const startLabel = patchState.portALabel;
        const color = document.getElementById("patch-cable-color")?.value || "#2f7cf6";
        const cableType = document.getElementById("patch-cable-type")?.value || "cat6";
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
            if (!res.ok) throw new Error((await res.text()) || "Could not patch cable");
            showToast(`Patched ${startLabel} to ${label}`, false);
            setPatchMode(true);
            refreshRackElevations(rackId);
          })
          .catch((err) => showToast(err.message, true));
        return;
      }

      // Normal inspection click: mark selected port and block bubbling device-level HTMX trigger.
      lastPortClickTs = performance.now();
      clearSelectedCable();
      document.querySelectorAll(".port-selected, .device-selected").forEach((el) => {
        el.classList.remove("port-selected", "device-selected");
      });
      portBtn.classList.add("port-selected");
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
      document.querySelectorAll(".port-selected, .device-selected").forEach((el) => {
        el.classList.remove("port-selected", "device-selected");
      });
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
    document.querySelectorAll(".drop-valid, .drop-invalid, .drop-swap").forEach((el) => {
      el.classList.remove("drop-valid", "drop-invalid", "drop-swap");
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
    if (!dragPayload) return;
    const hit = resolveDropTarget(e);
    if (!hit || !hit.canvas) return;
    e.preventDefault();

    clearDropHighlights();
    if (hit.kind === "swap" && hit.targetEl) {
      e.dataTransfer.dropEffect = "move";
      hit.targetEl.classList.add("drop-swap");
      return;
    }

    const { valid, slots } = evaluateFootprint(hit.canvas, hit.targetU, dragPayload.uHeight, dragPayload.deviceId || "");
    e.dataTransfer.dropEffect = valid ? (dragPayload.kind === "template" ? "copy" : "move") : "none";
    slots.forEach((s) => s.classList.add(valid ? "drop-valid" : "drop-invalid"));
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
          if (!res.ok) throw new Error(await res.text());
          showToast(`Swapped ${payload.deviceName} with ${hit.targetName}`, false);
          refreshRackElevations(rackId);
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
          if (!res.ok) throw new Error(await res.text());
          showToast(`Moved to U${targetU}`, false);
          refreshRackElevations(rackId);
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
          if (!res.ok) throw new Error(await res.text());
          showToast(`Mounted ${payload.model} at U${targetU}`, false);
          refreshRackElevations(rackId);
        })
        .catch((err) => showToast(err.message || "Could not mount device", true));
    }
  });

  // --- In-Place Live Rack Telemetry Patching (preserves zoom, drag, patch mode, tooltips) ---
  let telemetryPending = false;
  let telemetryQueued = false;
  const LED_CLASSES = ["port-up-10g", "port-up-25g", "port-up-1g", "port-up-fe"];

  function patchRackTelemetry() {
    const studio = document.getElementById("rack-studio");
    const url = studio?.dataset?.telemetryUrl;
    if (!url) return;
    if (telemetryPending) {
      telemetryQueued = true;
      return;
    }
    telemetryPending = true;
    telemetryQueued = false;

    fetch(url, { headers: { Accept: "application/json", "X-Backplane-Passive": "1" } })
      .then((res) => {
        if (res.status === 423 || res.headers.get("X-Backplane-Locked") === "true") {
          showLockOverlay("idle");
          return null;
        }
        return res.ok ? res.json() : null;
      })
      .then((data) => {
        if (!data) return;
        if (data.mode && studio.dataset.rackMode && data.mode !== studio.dataset.rackMode) {
          window.location.reload();
          return;
        }

        // 1. Update summary strip
        const poeEl = document.querySelector('[data-tele-summary="poe"]');
        if (poeEl) {
          poeEl.textContent = data.poe_w_known ? `${Number(data.live_poe_w).toFixed(1)} W` : "—";
          const poeWrap = poeEl.closest("[data-tele-poe-wrap]");
          if (poeWrap) poeWrap.hidden = !data.poe_w_known;
        }
        const liveEl = document.querySelector('[data-tele-summary="live"]');
        if (liveEl) {
          liveEl.textContent =
            data.warming_up && data.online_count === 0 && data.offline_count === 0
              ? "Syncing…"
              : `${data.online_count} online`;
        }
        const offEl = document.querySelector('[data-tele-summary="offline"]');
        if (offEl) {
          offEl.hidden = data.offline_count === 0;
          offEl.textContent = `${data.offline_count} offline`;
        }
        const staleEl = document.querySelector('[data-tele-summary="stale"]');
        if (staleEl) {
          staleEl.hidden = data.stale_count === 0;
          staleEl.textContent = `${data.stale_count} stale`;
        }

        // 2. Patch per-device status dots, LCM screens, CPU/RAM meters, and probe dots
        const ownTele = (unit, sel) => {
          const nodes = unit.querySelectorAll(sel);
          for (const el of nodes) {
            if (el.closest("[data-device-id]") === unit) return el;
          }
          return null;
        };
        if (data.devices) {
          Object.entries(data.devices).forEach(([devId, dt]) => {
            document.querySelectorAll(`[data-device-id="${devId}"]`).forEach((unit) => {
              const dot = ownTele(unit, "[data-tele-dot]");
              if (dot && dt.state) {
                dot.className =
                  dt.state === "online"
                    ? "h-2 w-2 rounded-full bg-good shadow-[0_0_6px_#22c55e] shrink-0"
                    : dt.state === "degraded" || dt.state === "adopting"
                      ? "h-2 w-2 rounded-full bg-warn shadow-[0_0_6px_#f59e0b] shrink-0"
                      : "h-2 w-2 rounded-full bg-bad shadow-[0_0_6px_#ef4444] shrink-0";
              }
              const lcm = ownTele(unit, "[data-tele-lcm]");
              if (lcm && dt.state) {
                if (dt.poe_w_known && dt.poe_total_w > 0) {
                  lcm.innerHTML = `<span class="text-amber-300 font-medium">${Math.round(dt.poe_total_w)}W</span>`;
                } else if (dt.state === "online") {
                  lcm.innerHTML = `<span class="h-1.5 w-1.5 rounded-full bg-accent"></span><span>UP</span>`;
                } else {
                  lcm.innerHTML = `<span class="text-faint">--</span>`;
                }
              }
              const cpuWrap = ownTele(unit, "[data-tele-cpu]");
              if (cpuWrap && typeof dt.cpu_pct === "number") {
                const pct = Math.max(0, Math.min(100, Math.round(dt.cpu_pct)));
                const val = cpuWrap.querySelector("[data-tele-val]");
                const bar = cpuWrap.querySelector("[data-tele-bar]");
                if (val) val.textContent = `${pct}%`;
                if (bar) bar.style.width = `${pct}%`;
              }
              const ramWrap = ownTele(unit, "[data-tele-ram]");
              if (ramWrap && typeof dt.mem_pct === "number") {
                const pct = Math.max(0, Math.min(100, Math.round(dt.mem_pct)));
                const val = ramWrap.querySelector("[data-tele-val]");
                const bar = ramWrap.querySelector("[data-tele-bar]");
                if (val) val.textContent = `${pct}%`;
                if (bar) bar.style.width = `${pct}%`;
              }
              const probeDot = ownTele(unit, "[data-tele-probe]");
              if (probeDot && dt.probe_status) {
                probeDot.className =
                  dt.probe_status === "up"
                    ? "h-2 w-2 rounded-full bg-good shadow-[0_0_6px_#22c55e] shrink-0"
                    : dt.probe_status === "degraded"
                      ? "h-2 w-2 rounded-full bg-warn shadow-[0_0_6px_#f59e0b] shrink-0"
                      : dt.probe_status === "down"
                        ? "h-2 w-2 rounded-full bg-bad shadow-[0_0_6px_#ef4444] shrink-0"
                        : "h-2 w-2 rounded-full bg-faint shrink-0";
              }
            });
          });
        }

        // 3. Patch per-port LEDs, PoE indicators, and hover tooltip metadata
        if (data.ports) {
          Object.entries(data.ports).forEach(([portId, pt]) => {
            document.querySelectorAll(`[data-port-id="${portId}"]`).forEach((btn) => {
              LED_CLASSES.forEach((cls) => btn.classList.remove(cls));
              if (pt.led_class) btn.classList.add(pt.led_class);
              const poeDot = btn.querySelector(".port-poe-dot");
              if (poeDot) poeDot.hidden = !pt.poe_active;
              if (pt.meta) {
                btn.dataset.portMeta = JSON.stringify(pt.meta);
                if (activeHoverPort === btn) {
                  showPortCard(btn, lastPointerEvt);
                }
              }
            });
          });
        }
      })
      .catch(() => {
        // Ignore transient poll errors; SSE reconnect handles recovery.
      })
      .finally(() => {
        telemetryPending = false;
        if (telemetryQueued) {
          telemetryQueued = false;
          patchRackTelemetry();
        }
      });
  }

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
      const openAddHost = document.querySelector("details[data-fleet-add-host][open]");
      if (openAddHost) openAddHost.removeAttribute("open");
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

  // --- Fleet (arcus) Sub-Tabs, Batch Actions & Non-Destructive Live Refresh ---
  let fleetJobPollTimer = null;
  let fleetRefreshInFlight = false;
  let fleetInspGen = 0;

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

  function syncFleetSelectedRow(hostId) {
    const page = document.getElementById("fleet-page");
    if (page && hostId) {
      page.dataset.selectedHostId = String(hostId);
    }
    document.querySelectorAll("#fleet-host-table-body tr[data-fleet-host-row]").forEach((row) => {
      row.classList.toggle("fleet-row-selected", String(row.dataset.fleetHostRow) === String(hostId));
    });
  }

  function syncFleetSelectionBar() {
    const page = document.getElementById("fleet-page");
    if (!page) return;
    const boxes = [...document.querySelectorAll('#fleet-host-table-body input[name="host_ids"]')];
    const checked = boxes.filter((cb) => cb.checked);
    const filterBar = page.querySelector("[data-fleet-filter-bar]");
    const selBar = page.querySelector("[data-fleet-selection-bar]");
    const countEl = page.querySelector("[data-fleet-selection-count]");
    const selAll = page.querySelector("[data-fleet-select-all]");
    if (filterBar && selBar) {
      const hasSel = checked.length > 0;
      filterBar.hidden = hasSel;
      selBar.hidden = !hasSel;
    }
    if (countEl) {
      countEl.textContent = `${checked.length} selected`;
    }
    if (selAll) {
      selAll.checked = boxes.length > 0 && checked.length === boxes.length;
      selAll.indeterminate = checked.length > 0 && checked.length < boxes.length;
    }
  }

  document.addEventListener("click", (e) => {
    const openAddHost = document.querySelector("details[data-fleet-add-host][open]");
    if (openAddHost && !openAddHost.contains(e.target)) {
      openAddHost.removeAttribute("open");
    }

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

    const rowLink = e.target.closest?.("[data-fleet-row-link]");
    if (rowLink) {
      const row = rowLink.closest("tr[data-fleet-host-row]");
      if (row?.dataset.fleetHostRow) {
        syncFleetSelectedRow(row.dataset.fleetHostRow);
      }
      return;
    }

    const hostRow = e.target.closest?.("tr[data-fleet-host-row]");
    if (hostRow && !e.target.closest?.("input, label, a, button, select, textarea")) {
      const link = hostRow.querySelector("[data-fleet-row-link]");
      if (link) {
        syncFleetSelectedRow(hostRow.dataset.fleetHostRow);
        link.click();
      }
      return;
    }

    const clearSelBtn = e.target.closest?.("[data-fleet-clear-selection]");
    if (clearSelBtn) {
      document.querySelectorAll('#fleet-host-table-body input[name="host_ids"]').forEach((cb) => {
        cb.checked = false;
      });
      syncFleetSelectionBar();
      return;
    }

    const reloadBtn = e.target.closest?.("[data-fleet-reload-inspector]");
    if (reloadBtn) {
      const rackWrap = reloadBtn.closest("#rack-arcus-inspector");
      if (rackWrap) {
        refreshRackArcusInspector(true);
      } else {
        reloadFleetInspectorForce();
      }
      return;
    }

    const refreshAllBtn = e.target.closest?.("[data-fleet-refresh-all]");
    if (refreshAllBtn) {
      const allIDs = [...document.querySelectorAll('#fleet-host-table-body input[name="host_ids"]')].map((cb) => cb.value);
      if (allIDs.length === 0) return;
      submitFleetBatch(refreshAllBtn.dataset.fleetRefreshAll, null, allIDs);
      return;
    }

    const batchBtn = e.target.closest?.("[data-fleet-batch-action]");
    if (batchBtn) {
      submitFleetBatch(batchBtn.dataset.fleetBatchAction, null);
      return;
    }

    const mergeBtn = e.target.closest?.("[data-fleet-batch-merge]");
    if (mergeBtn) {
      const checkedBoxes = [...document.querySelectorAll('#fleet-host-table-body input[name="host_ids"]:checked')];
      if (checkedBoxes.length === 0) {
        showToast("Select at least one host first", true);
        return;
      }
      const sha = document.getElementById("fleet-batch-pinned-sha")?.value?.trim() || "";
      if (!/^[0-9a-f]{40}$/.test(sha)) {
        showToast("Enter a valid 40-char lowercase hex commit SHA", true);
        return;
      }
      const names = checkedBoxes.map((cb) => cb.dataset.hostName || `#${cb.value}`);
      const ids = checkedBoxes.map((cb) => cb.value);
      const msg =
        `Fast-forward merge dot to ${sha.slice(0, 10)} and run arcus apply -n -json on ${names.length} host${names.length === 1 ? "" : "s"}?\n\n` +
        names.map((n) => "• " + n).join("\n") +
        "\n\nMerging dot updates live symlinked home dotfiles immediately.";
      const needTOTP = mergeBtn.dataset.confirmTotp === "true";
      openConfirmModal(
        msg,
        (totpCode) => {
          submitFleetBatch(mergeBtn.dataset.fleetBatchMerge, sha, ids, totpCode);
        },
        needTOTP
      );
    }
  });

  document.addEventListener("change", (e) => {
    const selAll = e.target.closest?.("[data-fleet-select-all]");
    if (selAll) {
      document.querySelectorAll('#fleet-host-table-body input[name="host_ids"]').forEach((cb) => {
        cb.checked = selAll.checked;
      });
      syncFleetSelectionBar();
      return;
    }
    if (e.target.matches?.('#fleet-host-table-body input[name="host_ids"]')) {
      syncFleetSelectionBar();
    }
  });

  function submitFleetBatch(actionURL, pinnedSHA, explicitIDs = null, totpCode = "") {
    const checked =
      explicitIDs ||
      [...document.querySelectorAll('#fleet-host-table-body input[name="host_ids"]:checked')].map((cb) => cb.value);
    if (checked.length === 0) {
      showToast("Select at least one host first", true);
      return;
    }
    const form = document.createElement("form");
    form.method = "POST";
    form.action = actionURL;
    const retInp = document.createElement("input");
    retInp.type = "hidden";
    retInp.name = "return_to";
    retInp.value = window.location.pathname + window.location.search;
    form.appendChild(retInp);
    if (totpCode) {
      const codeInp = document.createElement("input");
      codeInp.type = "hidden";
      codeInp.name = "totp_code";
      codeInp.value = totpCode;
      form.appendChild(codeInp);
    }
    checked.forEach((id) => {
      const inp = document.createElement("input");
      inp.type = "hidden";
      inp.name = "host_ids";
      inp.value = id;
      form.appendChild(inp);
    });
    if (pinnedSHA !== null) {
      if (!/^[0-9a-f]{40}$/.test(pinnedSHA)) {
        showToast("Enter a valid 40-char lowercase hex commit SHA", true);
        return;
      }
      const shaInp = document.createElement("input");
      shaInp.type = "hidden";
      shaInp.name = "pinned_sha";
      shaInp.value = pinnedSHA;
      form.appendChild(shaInp);
    }
    document.body.appendChild(form);
    form.submit();
  }

  function syncFleetJobPoller() {
    const activeBox = document.getElementById("fleet-active-jobs");
    const hasActive = activeBox?.dataset.hasActiveJobs === "true";
    if (hasActive && !fleetJobPollTimer) {
      fleetJobPollTimer = setInterval(() => {
        refreshFleetViews();
      }, 3000);
    } else if (!hasActive && fleetJobPollTimer) {
      clearInterval(fleetJobPollTimer);
      fleetJobPollTimer = null;
    }
  }

  function stopFleetJobPoller() {
    if (fleetJobPollTimer) {
      clearInterval(fleetJobPollTimer);
      fleetJobPollTimer = null;
    }
  }

  function isEditingContainer(el) {
    if (!el) return false;
    if (el.contains(document.activeElement) && ["INPUT", "TEXTAREA", "SELECT"].includes(document.activeElement?.tagName)) {
      return true;
    }
    return !!el.querySelector("details[open]");
  }

  async function refreshRackArcusInspector(force = false) {
    const rackArcus = document.getElementById("rack-arcus-inspector");
    const hostId = rackArcus?.dataset.arcusRackHostId;
    if (!rackArcus || !hostId) return;
    const panel = rackArcus.closest("#bp-dev-panel-arcus");
    if (panel && panel.hidden) return;
    // Never silently hot-swap an open reviewed preview/Apply form out from under the admin.
    if (!force && rackArcus.querySelector("[data-reviewed-preview-id]")) {
      const banner = rackArcus.querySelector("[data-fleet-stale-banner]");
      if (banner) banner.hidden = false;
      return;
    }
    if (isConfirmModalOpen()) {
      rackArcusRefreshDeferred = true;
      if (force) rackArcusForceDeferred = true;
      return;
    }
    if (!force && isEditingContainer(rackArcus)) return;
    const curTab = rackArcus.querySelector("[data-fleet-tabs-root]")?.dataset.activeTab || "overview";
    const gen = ++fleetInspGen;
    try {
      const res = await fetch(`/fleet/hosts/${encodeURIComponent(hostId)}/inspector?embed=rack&tab=${encodeURIComponent(curTab)}`, {
        headers: { "HX-Request": "true", "X-Backplane-Passive": "1" },
      });
      if (res.status === 423 || res.headers.get("X-Backplane-Locked") === "true") {
        showLockOverlay("idle");
        return;
      }
      if (!res.ok) return;
      const html = await res.text();
      const latestEl = document.getElementById("rack-arcus-inspector");
      if (!latestEl || gen !== fleetInspGen || latestEl.dataset.arcusRackHostId !== hostId) return;
      if (isConfirmModalOpen()) {
        rackArcusRefreshDeferred = true;
        if (force) rackArcusForceDeferred = true;
        return;
      }
      if (!force && (isEditingContainer(latestEl) || latestEl.querySelector("[data-reviewed-preview-id]"))) return;
      latestEl.innerHTML = html;
      if (window.htmx) window.htmx.process(latestEl);
    } catch {
      // Ignore transient refresh errors; next SSE tick will retry.
    }
  }

  async function reloadFleetInspectorForce() {
    const insp = document.getElementById("fleet-host-inspector");
    const root = insp?.querySelector("[data-fleet-tabs-root]");
    const hostId = root?.dataset.fleetInspectorHostId;
    if (!insp || !hostId) return;
    if (isConfirmModalOpen()) {
      fleetInspectorForceDeferred = true;
      return;
    }
    const curTab = root?.dataset.activeTab || "overview";
    const gen = ++fleetInspGen;
    try {
      const res = await fetch(`/fleet/hosts/${encodeURIComponent(hostId)}/inspector?tab=${encodeURIComponent(curTab)}`);
      if (!res.ok) return;
      const html = await res.text();
      const latestInsp = document.getElementById("fleet-host-inspector");
      const latestHost = latestInsp?.querySelector("[data-fleet-tabs-root]")?.dataset.fleetInspectorHostId;
      if (!latestInsp || gen !== fleetInspGen || latestHost !== hostId) return;
      if (isConfirmModalOpen()) {
        fleetInspectorForceDeferred = true;
        return;
      }
      latestInsp.innerHTML = html;
      if (window.htmx) window.htmx.process(latestInsp);
    } catch {
      // Ignore transient errors.
    }
  }

  async function refreshFleetViews() {
    const page = document.getElementById("fleet-page");
    if (!page || fleetRefreshInFlight) return;
    fleetRefreshInFlight = true;
    try {
      const qs = window.location.search || "";
      const passive = { headers: { "X-Backplane-Passive": "1" } };
      const [sumRes, jobsRes, tblRes, appRes, aurRes] = await Promise.all([
        fetch("/fleet/summary-fragment" + qs, passive),
        fetch("/fleet/jobs/active-fragment", passive),
        fetch("/fleet/table-fragment" + qs, passive),
        fetch("/fleet/approvals-fragment" + qs, passive),
        fetch("/fleet/aur-fragment" + qs, passive),
      ]);
      if ([sumRes, jobsRes, tblRes, appRes, aurRes].some((r) => r.status === 423 || r.headers.get("X-Backplane-Locked") === "true")) {
        showLockOverlay("idle");
        return;
      }
      if (sumRes.ok) {
        const html = await sumRes.text();
        const sumEl = document.getElementById("fleet-summary-strip");
        if (sumEl) sumEl.innerHTML = html;
      }
      if (jobsRes.ok) {
        const html = await jobsRes.text();
        if (isConfirmModalOpen()) {
          fleetRefreshDeferred = true;
        } else {
          const jobsEl = document.getElementById("fleet-active-jobs");
          if (jobsEl) {
            const count = parseInt(jobsRes.headers.get("X-Fleet-Active-Count") || "0", 10);
            jobsEl.dataset.hasActiveJobs = count > 0 ? "true" : "false";
            jobsEl.innerHTML = html;
            if (window.htmx) window.htmx.process(jobsEl);
          }
        }
      }
      if (tblRes.ok) {
        const html = await tblRes.text();
        const tbody = document.getElementById("fleet-host-table-body");
        if (tbody) {
          const checkedIDs = new Set([...tbody.querySelectorAll('input[name="host_ids"]:checked')].map((cb) => cb.value));
          tbody.innerHTML = html;
          tbody.querySelectorAll('input[name="host_ids"]').forEach((cb) => {
            if (checkedIDs.has(cb.value)) cb.checked = true;
          });
          syncFleetSelectionBar();
          if (window.htmx) window.htmx.process(tbody);
        }
      }
      if (appRes.ok) {
        const html = await appRes.text();
        if (isConfirmModalOpen()) {
          fleetRefreshDeferred = true;
        } else {
          const appEl = document.getElementById("fleet-batch-approvals");
          if (appEl) {
            const checkedPreviews = new Set([...appEl.querySelectorAll('input[name="preview_job_ids"]:checked')].map((cb) => cb.value));
            appEl.innerHTML = html;
            appEl.querySelectorAll('input[name="preview_job_ids"]').forEach((cb) => {
              if (checkedPreviews.has(cb.value)) cb.checked = true;
            });
            if (window.htmx) window.htmx.process(appEl);
          }
        }
      }
      if (aurRes.ok) {
        const html = await aurRes.text();
        const aurEl = document.getElementById("fleet-pending-aur");
        if (aurEl) {
          if (isConfirmModalOpen()) {
            fleetRefreshDeferred = true;
          } else if (!aurEl.querySelector("details[open]") && !isEditingContainer(aurEl)) {
            aurEl.innerHTML = html;
            if (window.htmx) window.htmx.process(aurEl);
          }
        }
      }
      const insp = document.getElementById("fleet-host-inspector");
      const root = insp?.querySelector("[data-fleet-tabs-root]");
      const hostId = root?.dataset.fleetInspectorHostId;
      const curTab = root?.dataset.activeTab || "overview";
      if (insp && hostId) {
        if (isConfirmModalOpen()) {
          fleetRefreshDeferred = true;
        } else if (insp.querySelector("[data-reviewed-preview-id]")) {
          // Never silently hot-swap an open reviewed preview / Apply form out from under the admin.
          const banner = insp.querySelector("[data-fleet-stale-banner]");
          if (banner) banner.hidden = false;
        } else if (curTab !== "settings" && !isEditingContainer(insp)) {
          const gen = ++fleetInspGen;
          const inspRes = await fetch(`/fleet/hosts/${encodeURIComponent(hostId)}/inspector?tab=${encodeURIComponent(curTab)}`);
          if (inspRes.ok) {
            const html = await inspRes.text();
            const latestInsp = document.getElementById("fleet-host-inspector");
            const latestRoot = latestInsp?.querySelector("[data-fleet-tabs-root]");
            if (isConfirmModalOpen()) {
              fleetRefreshDeferred = true;
            } else if (
              latestInsp &&
              gen === fleetInspGen &&
              latestRoot?.dataset.fleetInspectorHostId === hostId &&
              latestRoot?.dataset.activeTab === curTab &&
              !isEditingContainer(latestInsp) &&
              !latestInsp.querySelector("[data-reviewed-preview-id]")
            ) {
              latestInsp.innerHTML = html;
              if (window.htmx) window.htmx.process(latestInsp);
            }
          }
        }
      }
    } catch {
      // Ignore transient network errors.
    } finally {
      fleetRefreshInFlight = false;
      syncFleetJobPoller();
      if (fleetRefreshDeferred && !isConfirmModalOpen()) {
        fleetRefreshDeferred = false;
        refreshFleetViews();
      }
    }
  }

  // --- Auth Password Reveal, Segmented PIN Input & Server-Enforced Idle Lock ---
  let sseController = null;
  let idleLockTimer = null;
  let lastUserActivityAt = Date.now();
  let lastServerPingAt = Date.now();
  let hasUnreportedActivity = false;

  function isLockOverlayOpen() {
    const ov = document.getElementById("bp-lock-overlay");
    return Boolean(ov && !ov.hidden);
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

  function showLockOverlay(reason = "manual") {
    const ov = document.getElementById("bp-lock-overlay");
    if (!ov) return;
    const card = ov.querySelector("[data-lock-card]");
    const sub = card?.querySelector("[data-lock-subtitle]");
    const idleMins = parseInt(document.body?.dataset?.idleLockMins || "0", 10);
    if (sub) {
      sub.textContent = reason === "idle" && idleMins > 0 ? `Locked after ${idleMins}m idle` : "Locked";
    }
    setLockCardError(card, "");
    closeConfirmModal(false);
    hidePortCard();
    if (sseController) sseController.pause();
    stopFleetJobPoller();
    document.body.classList.add("bp-locked");
    ov.hidden = false;
    switchLockCardMethod(card, card?.dataset.lockDefaultMethod || "password");
  }

  function hideLockOverlay() {
    const ov = document.getElementById("bp-lock-overlay");
    if (!ov) return;
    const card = ov.querySelector("[data-lock-card]");
    setLockCardError(card, "");
    clearLockCardInputs(card);
    ov.hidden = true;
    document.body.classList.remove("bp-locked");
    lastUserActivityAt = Date.now();
    lastServerPingAt = Date.now();
    hasUnreportedActivity = false;
    if (sseController) sseController.resume();
    syncFleetJobPoller();
  }

  async function lockSessionNow(reason = "manual") {
    showLockOverlay(reason);
    try {
      await fetch("/account/lock", {
        method: "POST",
        headers: {
          Accept: "application/json",
          "Content-Type": "application/x-www-form-urlencoded",
        },
        body: new URLSearchParams({ reason }),
      });
    } catch {
      // Overlay stays locked even if network momentarily blips.
    }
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
      try {
        const res = await fetch("/account/unlock", {
          method: "POST",
          headers: {
            Accept: "application/json",
            "Content-Type": "application/x-www-form-urlencoded",
          },
          body,
        });
        const data = await res.json().catch(() => ({}));
        if (res.ok && data.unlocked) {
          hideLockOverlay();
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
        setLockCardError(card, "Network error — please try again.");
        shakeLockCard(card);
      }
    });

    // Focus standalone /lock page input immediately on load
    const standaloneCard = document.querySelector('[data-lock-card][data-lock-overlay="false"]');
    if (standaloneCard) {
      focusActiveLockInput(standaloneCard);
    }

    // Idle auto-lock tracker (active ONLY on authenticated AppShell pages, never on /d/<slug> kiosks)
    if (!document.body.hasAttribute("data-idle-lock-mins")) return;
    const idleMins = parseInt(document.body.dataset.idleLockMins || "0", 10);
    if (!idleMins || idleMins <= 0) return;

    const idleMs = idleMins * 60 * 1000;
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
      if (now - lastUserActivityAt >= idleMs) {
        lockSessionNow("idle");
        return;
      }
      if (hasUnreportedActivity && now - lastServerPingAt >= 60 * 1000) {
        hasUnreportedActivity = false;
        lastServerPingAt = now;
        fetch("/account/activity", { method: "POST" }).then((res) => {
          if (res.status === 423 || res.headers.get("X-Backplane-Locked") === "true") {
            showLockOverlay("idle");
          }
        }).catch(() => {});
      }
    };

    idleLockTimer = setInterval(checkIdle, 15000);
    document.addEventListener("visibilitychange", () => {
      if (!document.hidden) checkIdle();
    });
    window.addEventListener("beforeunload", () => {
      if (idleLockTimer) clearInterval(idleLockTimer);
    });
  }

  // --- Live SSE Connection + Kiosk Fallback Timer ---
  let fallbackTimer = null;

  function startFallbackPolling() {
    if (fallbackTimer) return;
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
    if (!sseEl) return;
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
      stopFleetJobPoller();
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
          if (document.getElementById("fleet-page")) {
            refreshFleetViews();
          } else if (document.getElementById("rack-studio")) {
            patchRackTelemetry();
            refreshRackArcusInspector();
          } else {
            document.body.dispatchEvent(new CustomEvent("backplane:refresh", { detail: { topic: "reconnect" } }));
          }
        }
        hasConnectedOnce = true;
      });

      const handleUpdate = (topic) => {
        if (isLockOverlayOpen()) return;
        if (topic === "fleet") {
          if (document.getElementById("rack-studio")) {
            refreshRackArcusInspector();
            return;
          }
          if (document.getElementById("fleet-page")) {
            refreshFleetViews();
            return;
          }
          return;
        }
        // In Rack Studio, patch telemetry in-place so zoom/drag/patch/tooltips stay untouched.
        if (document.getElementById("rack-studio")) {
          patchRackTelemetry();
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
    window.addEventListener("beforeunload", closeSSE);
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
    syncFleetJobPoller();
    syncFleetSelectionBar();
    initLockAndAuthControls();
    document.documentElement.dataset.bpReady = "1";

    // Auto-focus and inspect a port linked from /clients (?highlight_port=<id>).
    const studio = document.getElementById("rack-studio");
    const hlPort = studio?.dataset?.highlightPort;
    if (hlPort && hlPort !== "0") {
      const btn = document.querySelector(`[data-port-id="${hlPort}"]`);
      if (btn) {
        btn.scrollIntoView({ behavior: "smooth", block: "center" });
        btn.click();
      }
    }
  });

  // Refresh rack elevations in-place whenever an HTMX inspector mutation sets HX-Trigger: {"bpRackDirty":true}.
  document.body.addEventListener("bpRackDirty", () => {
    const rackId = document.getElementById("rack-studio")?.dataset.rackId;
    if (rackId) {
      refreshRackElevations(rackId);
    }
  });

  // Prevent out-of-order elevation refreshes from undoing a newer Front/Rear/Split face switch.
  let elevSwapGen = 0;

  document.addEventListener("htmx:beforeRequest", (e) => {
    const faceBtn = e.detail?.elt?.closest?.("[data-face-switch]");
    if (faceBtn?.dataset.faceSwitch && e.detail?.xhr) {
      pendingFaceXhr = e.detail.xhr;
    }
    const target = e.detail?.target;
    if (target && target.id === "rack-elevations-live" && e.detail?.xhr) {
      e.detail.xhr._bpElevGen = ++elevSwapGen;
    }
  });

  document.addEventListener("htmx:beforeSwap", (e) => {
    const target = e.detail?.target;
    if (target && target.id === "rack-elevations-live" && e.detail?.xhr?._bpElevGen) {
      if (e.detail.xhr._bpElevGen !== elevSwapGen) {
        e.detail.shouldSwap = false;
      }
    }
  });

  // Keep every Rack Studio HTMX request aligned with the current active face (single source of truth).
  document.addEventListener("htmx:configRequest", (e) => {
    const studio = document.getElementById("rack-studio");
    if (!studio) return;
    const elt = e.detail?.elt;
    if (!elt || !studio.contains(elt) || elt.closest?.("[data-face-switch]")) return;
    const curFace = studio.dataset.viewFace || "front";
    const params = e.detail.parameters;
    if (elt.matches?.("[data-palette-mount-form]")) {
      params.face = curFace === "rear" ? "rear" : "front";
      params.view_face = curFace;
    } else if (params && Object.prototype.hasOwnProperty.call(params, "view_face")) {
      params.view_face = curFace;
    }
    if (typeof e.detail.path === "string") {
      if (/\/racks\/\d+\/(mode|update)$/.test(e.detail.path) && params && Object.prototype.hasOwnProperty.call(params, "face")) {
        params.face = curFace;
      }
      if (/^\/actions\/devices\//.test(e.detail.path) && params) {
        params.view_face = curFace;
      }
      // Slot picker ?face= specifies the clicked rail (front/rear), not the studio view mode (split).
      const isSlotPicker = Boolean(elt.closest?.("[data-drop-face]")) || /\/racks\/\d+\/slot\/\d+/.test(e.detail.path);
      if (!isSlotPicker && /[?&]face=/.test(e.detail.path)) {
        e.detail.path = e.detail.path.replace(/([?&]face=)[^&]*/, `$1${encodeURIComponent(curFace)}`);
      }
    }
  });

  document.addEventListener("htmx:afterSwap", (e) => {
    if (activeHoverPort && !document.contains(activeHoverPort)) {
      hidePortCard();
    } else {
      clearTraceHighlights();
    }
    const target = e.detail?.target;
    if (target && target.id === "fleet-host-inspector") {
      const newHostId = target.querySelector("[data-fleet-tabs-root]")?.dataset.fleetInspectorHostId;
      if (newHostId) syncFleetSelectedRow(newHostId);
    }
    const touchedCanvas =
      !target ||
      target.id === "rack-elevations-live" ||
      (target.querySelector && Boolean(target.querySelector("[data-rack-canvas]")));
    if (touchedCanvas) {
      const stageFaceEl = document.querySelector("#rack-elevations-live [data-stage-face]");
      if (stageFaceEl?.dataset.stageFace) {
        syncStudioFace(stageFaceEl.dataset.stageFace);
      }
      restoreSavedZoom();
      drawRackCables(document);
      rebindPatchStateAfterSwap();
      restoreInspectedSelection();
      requestAnimationFrame(() => drawRackCables(document));
    }
  });

  document.addEventListener("htmx:afterRequest", (e) => {
    if (pendingFaceXhr && e.detail?.xhr === pendingFaceXhr) {
      pendingFaceXhr = null;
      const queuedRack = dirtyRefreshRackId;
      dirtyRefreshRackId = null;
      if (queuedRack) {
        refreshRackElevations(queuedRack);
      }
    }
  });

  document.addEventListener("htmx:responseError", (e) => {
    const xhr = e.detail?.xhr;
    if (xhr && (xhr.status === 423 || xhr.getResponseHeader?.("X-Backplane-Locked") === "true")) {
      showLockOverlay("idle");
      return;
    }
    const msg = (xhr?.responseText || "").trim();
    showToast(msg || "Request failed — please try again", true);
  });

  window.addEventListener("resize", () => {
    scheduleCableRedraw();
  });
})();
