// StealthScale Admin Console — Tailscale-inspired WebUI
"use strict";

const esc = (s) =>
  String(s ?? "").replace(
    /[&<>"']/g,
    (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c],
  );

const COPY_ICON =
  '<svg class="copy-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="9" y="9" width="13" height="13" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg>';

const MONITOR_ICON =
  '<svg class="icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="2" y="3" width="20" height="14" rx="2"/><path d="M8 21h8M12 17v4"/></svg>';

const DOTS_ICON =
  '<svg class="icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="1"/><circle cx="19" cy="12" r="1"/><circle cx="5" cy="12" r="1"/></svg>';

const VALID_TABS = new Set([
  "onboarding",
  "decoy",
  "nodes",
  "users",
  "keys",
  "apikeys",
  "policy",
  "derp",
  "vless",
  "auth",
  "election",
  "health",
]);

const state = {
  nodes: [],
  users: [],
  usersById: new Map(),
  keys: [],
  apiKeys: [],
  health: null,
  decoy: null,
  derpData: null,
  highlightedRegionId: null,
  activeTab: "nodes",
};

function apiBase() {
  const p = location.pathname;
  if (p.startsWith("/admin")) return "/admin/api";
  return "/web/api";
}

// ---------- Themes ----------
const THEMES = [
  { id: "obsidian", name: "Slate", desc: "Neutral graphite & cobalt", swatch: "linear-gradient(135deg,#0b0d10 0%,#0b0d10 52%,#3b82f6 52%,#3b82f6 100%)" },
  { id: "paper", name: "Studio", desc: "Warm stone & cobalt", swatch: "linear-gradient(135deg,#f6f6f4 0%,#f6f6f4 52%,#1d4ed8 52%,#1d4ed8 100%)" },
  { id: "aurora", name: "Midnight", desc: "Charcoal & muted indigo", swatch: "linear-gradient(135deg,#0e0f14 0%,#0e0f14 52%,#6366f1 52%,#6366f1 100%)" },
  { id: "emerald", name: "Forest", desc: "Dark pine & emerald", swatch: "linear-gradient(135deg,#0c100f 0%,#0c100f 52%,#10b981 52%,#10b981 100%)" },
  { id: "amber", name: "Espresso", desc: "Warm dark & amber", swatch: "linear-gradient(135deg,#11100e 0%,#11100e 52%,#d97706 52%,#d97706 100%)" },
  { id: "rose", name: "Plum", desc: "Deep neutral & rose", swatch: "linear-gradient(135deg,#120f13 0%,#120f13 52%,#e11d48 52%,#e11d48 100%)" },
];

const THEME_IDS = new Set(THEMES.map((t) => t.id));

function normalizeTheme(theme) {
  if (theme === "dark") return "obsidian";
  if (theme === "light") return "paper";
  return THEME_IDS.has(theme) ? theme : "obsidian";
}

function currentTheme() {
  return normalizeTheme(document.documentElement.getAttribute("data-theme"));
}

function updateThemeButton() {
  const cur = currentTheme();
  const info = THEMES.find((t) => t.id === cur) || THEMES[0];
  const label = document.getElementById("themeTriggerLabel");
  const swatch = document.getElementById("themeTriggerSwatch");
  if (label) label.textContent = info.name;
  if (swatch) swatch.style.background = info.swatch;
  document.querySelectorAll(".theme-option").forEach((el) => {
    const active = el.dataset.themeId === cur;
    el.classList.toggle("is-active", active);
    el.setAttribute("aria-checked", String(active));
  });
}

function renderThemeMenu() {
  const menu = document.getElementById("themeMenu");
  if (!menu) return;
  const cur = currentTheme();
  menu.innerHTML =
    '<div class="theme-menu-head">Appearance</div>' +
    THEMES.map(
      (t) => `<button type="button" class="dropdown-item theme-option${t.id === cur ? " is-active" : ""}" role="menuitemradio" aria-checked="${t.id === cur}" data-theme-id="${esc(t.id)}">
        <span class="theme-option-swatch" style="background:${t.swatch}" aria-hidden="true"></span>
        <span class="theme-option-meta">
          <span class="theme-option-name">${esc(t.name)}</span>
          <span class="theme-option-desc">${esc(t.desc)}</span>
        </span>
        <span class="theme-option-check" aria-hidden="true">✓</span>
      </button>`,
    ).join("");
  updateThemeButton();
}

function setTheme(theme, announce = false) {
  const next = normalizeTheme(theme);
  document.documentElement.setAttribute("data-theme", next);
  try {
    localStorage.setItem("stscale_theme", next);
  } catch (e) {}
  updateThemeButton();
  if (announce) {
    const info = THEMES.find((t) => t.id === next);
    if (info) toast(`Theme: ${info.name}`, "info");
  }
}

// ---------- Auth / Storage ----------
function getAPIKey() {
  try {
    return sessionStorage.getItem("stscale_apikey") || "";
  } catch (e) {
    return "";
  }
}

function setAPIKey(k) {
  try {
    if (k) sessionStorage.setItem("stscale_apikey", k);
    else sessionStorage.removeItem("stscale_apikey");
  } catch (e) {}
  updateKeyIndicator();
}

function updateKeyIndicator() {
  const dot = document.getElementById("keyIndicator");
  if (dot) dot.hidden = !getAPIKey();
}

function toLogin() {
  if (!location.pathname.endsWith("/auth.html")) {
    location.href = "auth.html";
  }
}

async function parseError(resp) {
  const text = (await resp.text()).trim();
  return text || `HTTP ${resp.status}`;
}

let authPromptPromise = null;

function promptForAPIKeyOnce(message) {
  if (!authPromptPromise) {
    authPromptPromise = openAPIKeyModal(message).finally(() => {
      authPromptPromise = null;
    });
  }
  return authPromptPromise;
}

async function fetchJSON(path) {
  const headers = {};
  const key = getAPIKey();
  if (key) headers["Authorization"] = "Bearer " + key;
  const r = await fetch(apiBase() + path, { headers });
  if (r.status === 401) {
    const saved = await promptForAPIKeyOnce("Authentication required. Provide an API key or sign in.");
    if (saved) {
      const k2 = getAPIKey();
      const r2 = await fetch(apiBase() + path, {
        headers: k2 ? { Authorization: "Bearer " + k2 } : {},
      });
      if (r2.status === 401) {
        toLogin();
        throw new Error("authentication required — redirecting to login");
      }
      if (!r2.ok) throw new Error(await parseError(r2));
      return r2.json();
    }
    toLogin();
    throw new Error("authentication required — redirecting to login");
  }
  if (!r.ok) throw new Error(await parseError(r));
  return r.json();
}

async function fetchJSONMethod(path, method, body) {
  const doFetch = (key) => {
    const headers = { "Content-Type": "application/json" };
    if (key) headers["Authorization"] = "Bearer " + key;
    const opts = { method, headers };
    if (body !== undefined) opts.body = JSON.stringify(body);
    return fetch(apiBase() + path, opts);
  };
  let r = await doFetch(getAPIKey());
  if (r.status === 401) {
    const saved = await promptForAPIKeyOnce("Authentication required to perform this action.");
    if (saved) r = await doFetch(getAPIKey());
  }
  if (r.status === 401) {
    toLogin();
    throw new Error("authentication required — redirecting to login");
  }
  if (!r.ok) throw new Error(await parseError(r));
  return r.json();
}

// ---------- Toasts ----------
function toast(message, type = "info") {
  const container = document.getElementById("toastContainer");
  if (!container) return;
  const el = document.createElement("div");
  el.className = `toast is-${type}`;
  el.textContent = message;
  container.appendChild(el);
  setTimeout(() => {
    el.style.opacity = "0";
    el.style.transform = "translateY(4px)";
    el.style.transition = "opacity 0.18s ease, transform 0.18s ease";
    setTimeout(() => el.remove(), 200);
  }, 3600);
}

// ---------- Clipboard ----------
async function copyText(text, btn) {
  if (!text) return;
  try {
    await navigator.clipboard.writeText(text);
  } catch (e) {
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    document.execCommand("copy");
    ta.remove();
  }
  if (btn) {
    btn.classList.add("is-copied");
    setTimeout(() => btn.classList.remove("is-copied"), 1100);
  }
  toast("Copied to clipboard", "ok");
}

// ---------- Formatting ----------
function formatDate(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString(undefined, {
    year: "numeric",
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

function isPast(iso) {
  if (!iso) return false;
  const d = new Date(iso);
  return !Number.isNaN(d.getTime()) && d.getTime() <= Date.now();
}

function userLabel(uid) {
  if (!uid && uid !== 0) return { name: "Tagged / unassigned", initials: "—", sub: "" };
  const key = String(uid);
  const u = state.usersById.get(key);
  if (!u) return { name: `User #${key}`, initials: key.slice(0, 2), sub: "" };
  const display = u.displayName || u.name || `User #${key}`;
  const initials = display
    .split(/[\s@._-]+/)
    .filter(Boolean)
    .slice(0, 2)
    .map((p) => p[0])
    .join("")
    .toUpperCase();
  return { name: display, initials: initials || "?", sub: u.email || `ID ${key}` };
}

function truncateMiddle(str, start = 8, end = 6) {
  const s = String(str || "");
  if (s.length <= start + end + 3) return s;
  return s.slice(0, start) + "…" + s.slice(-end);
}

function setBanner(id, message, type) {
  const el = document.getElementById(id);
  if (!el) return;
  if (!message) {
    el.hidden = true;
    el.textContent = "";
    el.className = "inline-banner";
    return;
  }
  el.hidden = false;
  el.textContent = message;
  el.className = `inline-banner is-${type}`;
}

function updateTabCount(name, count) {
  const el = document.getElementById(`tab-count-${name}`);
  if (el) el.textContent = typeof count === "number" ? String(count) : "";
}

function emptyRow(cols, title, desc) {
  return `<tr><td colspan="${cols}" class="empty-cell">
    <div class="empty-state">
      ${MONITOR_ICON}
      <div class="empty-title">${esc(title)}</div>
      ${desc ? `<div class="empty-desc">${esc(desc)}</div>` : ""}
    </div>
  </td></tr>`;
}

// ---------- Dropdown Menus ----------
function closeAllMenus() {
  document.querySelectorAll(".dropdown-menu").forEach((m) => (m.hidden = true));
  document.querySelectorAll("[aria-expanded='true']").forEach((b) => b.setAttribute("aria-expanded", "false"));
}

// ---------- Modal System ----------
let modalCleanup = null;

function openModal({ title, bodyHTML, submitLabel = "Save", submitClass = "btn-primary", cancelLabel = "Cancel", hideSubmit = false, onSubmit }) {
  return new Promise((resolve) => {
    const backdrop = document.getElementById("modalBackdrop");
    const titleEl = document.getElementById("modalTitle");
    const bodyEl = document.getElementById("modalBody");
    const footEl = document.getElementById("modalFoot");
    const errEl = document.getElementById("modalError");
    const form = document.getElementById("modalForm");
    const closeBtn = document.getElementById("modalCloseBtn");

    if (modalCleanup) modalCleanup(null);

    titleEl.textContent = title;
    bodyEl.innerHTML = bodyHTML;
    errEl.hidden = true;
    errEl.textContent = "";

    footEl.innerHTML = "";
    const cancelBtn = document.createElement("button");
    cancelBtn.type = "button";
    cancelBtn.className = "btn";
    cancelBtn.textContent = cancelLabel;
    footEl.appendChild(cancelBtn);

    let submitBtn = null;
    if (!hideSubmit) {
      submitBtn = document.createElement("button");
      submitBtn.type = "submit";
      submitBtn.className = `btn ${submitClass}`;
      submitBtn.textContent = submitLabel;
      footEl.appendChild(submitBtn);
    }

    const close = (value) => {
      backdrop.hidden = true;
      document.removeEventListener("keydown", onKey);
      form.removeEventListener("submit", onFormSubmit);
      cancelBtn.removeEventListener("click", onCancel);
      closeBtn.removeEventListener("click", onCancel);
      backdrop.removeEventListener("click", onBackdrop);
      modalCleanup = null;
      resolve(value);
    };

    const onCancel = () => close(null);
    const onBackdrop = (e) => {
      if (e.target === backdrop) close(null);
    };
    const onKey = (e) => {
      if (e.key === "Escape") close(null);
    };
    const onFormSubmit = async (e) => {
      e.preventDefault();
      if (!onSubmit) {
        close(true);
        return;
      }
      errEl.hidden = true;
      errEl.textContent = "";
      if (submitBtn) submitBtn.disabled = true;
      try {
        const result = await onSubmit(bodyEl, errEl);
        if (result !== false) {
          close(result === undefined ? true : result);
        }
      } catch (err) {
        errEl.textContent = err.message || String(err);
        errEl.hidden = false;
      } finally {
        if (submitBtn) submitBtn.disabled = false;
      }
    };

    modalCleanup = close;
    backdrop.hidden = false;
    document.addEventListener("keydown", onKey);
    form.addEventListener("submit", onFormSubmit);
    cancelBtn.addEventListener("click", onCancel);
    closeBtn.addEventListener("click", onCancel);
    backdrop.addEventListener("click", onBackdrop);

    const firstInput = bodyEl.querySelector("input, select, textarea");
    if (firstInput) setTimeout(() => firstInput.focus(), 20);
  });
}

function showSecretModal(title, description, secret) {
  return openModal({
    title,
    bodyHTML: `
      <p>${esc(description)}</p>
      <div class="secret-box">
        <code>${esc(secret)}</code>
        <button type="button" class="btn btn-sm" id="modalCopySecretBtn">Copy</button>
      </div>
    `,
    cancelLabel: "Done",
    hideSubmit: true,
  }).then(() => {});
}

// Attach modal secret copy via delegation
document.addEventListener("click", (e) => {
  const btn = e.target.closest("#modalCopySecretBtn");
  if (!btn) return;
  const code = btn.closest(".secret-box")?.querySelector("code");
  if (code) copyText(code.textContent, btn);
});

function confirmModal({ title, message, confirmLabel = "Confirm", danger = false }) {
  return openModal({
    title,
    bodyHTML: `<p>${esc(message)}</p>`,
    submitLabel: confirmLabel,
    submitClass: danger ? "btn-danger-solid" : "btn-primary",
    onSubmit: async () => true,
  });
}

function openAPIKeyModal(message) {
  const current = getAPIKey();
  return openModal({
    title: "API Key",
    bodyHTML: `
      <p>${esc(message || "Enter an API key to keep in this browser tab (sessionStorage). Leave empty to clear.")}</p>
      <label class="field">
        <span class="field-label">API key</span>
        <input id="modalApiKey" class="input mono" type="password" value="${esc(current)}" placeholder="hskey-api-..." autocomplete="off" />
        <span class="field-hint">Sent via <code>Authorization: Bearer &lt;key&gt;</code>.</span>
      </label>
    `,
    submitLabel: "Save key",
    onSubmit: async (bodyEl) => {
      const val = bodyEl.querySelector("#modalApiKey").value.trim();
      setAPIKey(val);
      toast(val ? "API key saved" : "API key cleared", "ok");
      return Boolean(val);
    },
  });
}

async function openChangePasswordModal() {
  await openModal({
    title: "Change password",
    bodyHTML: `
      <label class="field">
        <span class="field-label">Current password</span>
        <input id="modalCurPw" class="input" type="password" required autocomplete="current-password" />
      </label>
      <label class="field">
        <span class="field-label">New password</span>
        <input id="modalNewPw" class="input" type="password" required minlength="8" autocomplete="new-password" />
        <span class="field-hint">Minimum 8 characters. All active sessions will be signed out.</span>
      </label>
    `,
    submitLabel: "Update password",
    onSubmit: async (bodyEl) => {
      const cur = bodyEl.querySelector("#modalCurPw").value;
      const next = bodyEl.querySelector("#modalNewPw").value;
      await fetchJSONMethod("/account/password", "POST", { currentPassword: cur, newPassword: next });
      toast("Password changed — redirecting to sign in", "ok");
      setTimeout(() => {
        location.href = "auth.html";
      }, 600);
      return true;
    },
  });
}

async function logout() {
  try {
    await fetchJSONMethod("/logout", "POST");
  } catch (e) {
    // Proceed to login either way.
  }
  setAPIKey(null);
  location.href = "auth.html";
}

// ---------- Navigation ----------
function setTab(name, updateHash = true) {
  if (!VALID_TABS.has(name)) name = "nodes";
  state.activeTab = name;
  closeAllMenus();
  document.querySelectorAll(".tabs .tab").forEach((b) => b.classList.toggle("on", b.dataset.tab === name));
  document.querySelectorAll(".view").forEach((v) => v.classList.toggle("on", v.id === "tab-" + name));
  if (updateHash && location.hash !== "#" + name) {
    history.replaceState(null, "", "#" + name);
  }
  if (name === "onboarding") loadOnboarding();
  if (name === "decoy") loadDecoy();
  if (name === "nodes") loadNodes();
  if (name === "users") loadUsers();
  if (name === "keys") loadKeys();
  if (name === "apikeys") loadAPIKeys();
  if (name === "auth" && document.getElementById("authId").value.trim()) authStatus();
  if (name === "policy") loadPolicy();
  if (name === "derp") loadDERP();
  if (name === "vless") populateVlessSelect();
  if (name === "election") loadElection();
  if (name === "health") loadHealth();
}

// ---------- Nodes (Machines) ----------
function populateVlessSelect() {
  const sel = document.getElementById("vlessNodeSelect");
  if (sel) {
    const cur = document.getElementById("vlessId")?.value.trim() || sel.value;
    sel.innerHTML =
      '<option value="">Select a machine…</option>' +
      state.nodes
        .map(
          (n) =>
            `<option value="${esc(n.id)}"${String(n.id) === cur ? " selected" : ""}>${esc(n.hostname || n.givenName || "node-" + n.id)} (ID ${esc(n.id)})</option>`,
        )
        .join("");
  }
  const mSel = document.getElementById("magicNodeSelect");
  if (mSel) {
    const curM = mSel.value || (state.nodes[0] ? String(state.nodes[0].id) : "");
    mSel.innerHTML =
      '<option value="">Select a machine…</option>' +
      state.nodes
        .map(
          (n) =>
            `<option value="${esc(n.id)}"${String(n.id) === curM ? " selected" : ""}>${esc(n.hostname || n.givenName || "node-" + n.id)} (ID ${esc(n.id)})</option>`,
        )
        .join("");
  }
}

function renderNodes() {
  const q = (document.getElementById("nodesSearch")?.value || "").trim().toLowerCase();
  const list = state.nodes.filter((n) => {
    if (!q) return true;
    const owner = userLabel(n.userID).name.toLowerCase();
    const hay = [
      n.id,
      n.hostname,
      n.givenName,
      n.userID,
      owner,
      ...(n.ips || []),
      ...(n.tags || []),
      n.vless?.port,
      n.vless?.security,
      n.vless?.uuid,
    ]
      .join(" ")
      .toLowerCase();
    return hay.includes(q);
  });

  const count = document.getElementById("nodes-count");
  if (count) {
    count.textContent = q
      ? `${list.length} of ${state.nodes.length} machines`
      : `${state.nodes.length} ${state.nodes.length === 1 ? "machine" : "machines"}`;
  }

  // Update KPIs with smooth count-up micro-animation
  const tagged = state.nodes.filter((n) => (n.tags || []).length > 0).length;
  const withExpiry = state.nodes.filter((n) => Boolean(n.expiry)).length;
  const withOverride = state.nodes.filter((n) => Boolean(n.vless?.address || n.vless?.security)).length;
  const animateKPI = (id, target) => {
    const el = document.getElementById(id);
    if (!el) return;
    const to = Number(target) || 0;
    const from = parseInt(el.textContent, 10);
    if (Number.isNaN(from) || from === to || document.documentElement.classList.contains("is-golden") || window.matchMedia?.("(prefers-reduced-motion: reduce)").matches) {
      el.textContent = String(to);
      return;
    }
    const start = performance.now();
    const dur = 360;
    const step = (now) => {
      const p = Math.min(1, (now - start) / dur);
      const eased = 1 - Math.pow(1 - p, 3);
      el.textContent = String(Math.round(from + (to - from) * eased));
      if (p < 1) requestAnimationFrame(step);
    };
    requestAnimationFrame(step);
  };
  animateKPI("kpiTotalNodes", state.nodes.length);
  animateKPI("kpiTaggedNodes", tagged);
  animateKPI("kpiExpiringNodes", withExpiry);
  animateKPI("kpiOverrideNodes", withOverride);
  updateTabCount("nodes", state.nodes.length);

  const tbody = document.getElementById("nodesBody");
  if (!list.length) {
    tbody.innerHTML = emptyRow(
      7,
      state.nodes.length ? "No matching machines" : "No machines registered yet",
      state.nodes.length ? "Try clearing your search filter." : "Generate an auth key to register your first device.",
    );
    return;
  }

  tbody.innerHTML = list
    .map((n) => {
      const name = n.hostname || n.givenName || `node-${n.id}`;
      const owner = userLabel(n.userID);
      const ips = (n.ips || [])
        .map(
          (ip) =>
            `<button type="button" class="copy-btn" data-copy="${esc(ip)}" title="Copy IP">${esc(ip)}${COPY_ICON}</button>`,
        )
        .join("");
      const tags = (n.tags || []).length
        ? `<div class="tag-list">${(n.tags || []).map((t) => `<span class="pill pill-neutral mono">${esc(t)}</span>`).join("")}</div>`
        : '<span class="dim">—</span>';

      const expiryPill = !n.expiry
        ? '<span class="pill pill-neutral">Never</span>'
        : isPast(n.expiry)
          ? `<span class="pill pill-err" title="${esc(formatDate(n.expiry))}"><span class="pill-dot"></span>Expired</span>`
          : `<span class="pill pill-ok" title="${esc(formatDate(n.expiry))}">${esc(formatDate(n.expiry))}</span>`;

      const vlessPort = n.vless?.port ?? "—";
      const vlessSec = n.vless?.security || "";
      const vlessUuid = n.vless?.uuid || "";

      return `<tr>
        <td>
          <div class="machine-cell">
            <div class="machine-icon">${MONITOR_ICON}</div>
            <div>
              <div class="machine-name">${esc(name)}</div>
              <div class="machine-sub mono">ID ${esc(n.id)}${n.givenName && n.givenName !== name ? " · " + esc(n.givenName) : ""}</div>
            </div>
          </div>
        </td>
        <td>
          <div class="owner-cell">
            <span class="avatar">${esc(owner.initials)}</span>
            <div>
              <div class="owner-name">${esc(owner.name)}</div>
              ${owner.sub ? `<div class="owner-sub">${esc(owner.sub)}</div>` : ""}
            </div>
          </div>
        </td>
        <td><div class="ip-stack">${ips || '<span class="dim">—</span>'}</div></td>
        <td>${tags}</td>
        <td>
          <div class="vless-cell">
            <div class="vless-meta">
              <span class="pill pill-blue mono">:${esc(vlessPort)}</span>
              ${vlessSec ? `<span class="pill pill-ok mono">${esc(vlessSec)}</span>` : ""}
            </div>
            ${
              vlessUuid
                ? `<button type="button" class="copy-btn vless-uuid" data-copy="${esc(vlessUuid)}" title="Copy UUID: ${esc(vlessUuid)}">${esc(truncateMiddle(vlessUuid, 8, 6))}${COPY_ICON}</button>`
                : ""
            }
          </div>
        </td>
        <td>${expiryPill}</td>
        <td class="td-actions">
          <div class="row-actions">
            <button type="button" class="btn btn-xs btn-primary" data-action="node-magic" data-id="${esc(n.id)}" title="Create a one-paste Magic String invite">Invite</button>
            <button type="button" class="btn btn-xs" data-action="node-vless" data-id="${esc(n.id)}">VLESS</button>
            <div class="row-menu-wrap">
              <button type="button" class="btn btn-ghost btn-icon" data-action="toggle-row-menu" aria-label="More actions" aria-expanded="false">${DOTS_ICON}</button>
              <div class="dropdown-menu" hidden>
                <button type="button" class="dropdown-item" data-action="node-rename" data-id="${esc(n.id)}" data-name="${esc(name)}">Rename machine</button>
                <button type="button" class="dropdown-item" data-action="node-tags" data-id="${esc(n.id)}" data-tags="${esc((n.tags || []).join(","))}">Edit ACL tags</button>
                <button type="button" class="dropdown-item" data-action="node-routes" data-id="${esc(n.id)}">Approve routes</button>
                <button type="button" class="dropdown-item" data-action="node-expire" data-id="${esc(n.id)}" data-name="${esc(name)}" data-expiry="${esc(n.expiry || "")}">Set key expiry</button>
                <button type="button" class="dropdown-item" data-action="node-vless" data-id="${esc(n.id)}">Inspect VLESS URI</button>
                <div class="dropdown-divider"></div>
                <button type="button" class="dropdown-item dropdown-danger" data-action="node-delete" data-id="${esc(n.id)}" data-name="${esc(name)}">Remove machine</button>
              </div>
            </div>
          </div>
        </td>
      </tr>`;
    })
    .join("");
}

async function loadNodes() {
  try {
    const d = await fetchJSON("/nodes");
    state.nodes = d.nodes || [];
    renderNodes();
    populateVlessSelect();
  } catch (e) {
    document.getElementById("nodesBody").innerHTML = emptyRow(7, "Failed to load machines", e.message);
  }
}

async function openNodeExpireModal(id, hostname, currentExpiry) {
  await openModal({
    title: `Set expiry for ${hostname || id}`,
    bodyHTML: `
      <label class="field">
        <span class="field-label">Expiry timestamp (RFC3339 or <code>never</code>)</span>
        <input id="modalExpiry" class="input mono" value="${esc(currentExpiry || "never")}" placeholder="2030-01-01T00:00:00Z or never" />
        <span class="field-hint">Use <code>never</code> to disable key expiry for this machine.</span>
      </label>
    `,
    submitLabel: "Update expiry",
    onSubmit: async (bodyEl) => {
      const val = bodyEl.querySelector("#modalExpiry").value.trim();
      if (!val) throw new Error("Enter an RFC3339 timestamp or 'never'.");
      await fetchJSONMethod(`/nodes/${encodeURIComponent(id)}/expire`, "POST", { expiry: val });
      toast("Machine expiry updated", "ok");
      loadNodes();
      return true;
    },
  });
}

async function openNodeRenameModal(id, hostname) {
  await openModal({
    title: `Rename ${hostname || id}`,
    bodyHTML: `
      <label class="field">
        <span class="field-label">New hostname</span>
        <input id="modalName" class="input" value="${esc(hostname || "")}" required />
      </label>
    `,
    submitLabel: "Rename",
    onSubmit: async (bodyEl) => {
      const name = bodyEl.querySelector("#modalName").value.trim();
      if (!name) throw new Error("Hostname cannot be empty.");
      await fetchJSONMethod(`/nodes/${encodeURIComponent(id)}/rename`, "POST", { name });
      toast("Machine renamed", "ok");
      loadNodes();
      return true;
    },
  });
}

async function openNodeTagsModal(id, currentTagsStr) {
  await openModal({
    title: `Edit ACL tags (Node ${id})`,
    bodyHTML: `
      <label class="field">
        <span class="field-label">Tags (comma-separated)</span>
        <input id="modalTags" class="input mono" value="${esc(currentTagsStr || "")}" placeholder="tag:server, tag:db" required />
        <span class="field-hint">Must match tags permitted by your ACL policy <code>tagOwners</code>.</span>
      </label>
    `,
    submitLabel: "Save tags",
    onSubmit: async (bodyEl) => {
      const raw = bodyEl.querySelector("#modalTags").value;
      const tags = raw
        .split(",")
        .map((t) => t.trim())
        .filter(Boolean);
      if (tags.length === 0) throw new Error("Enter at least one tag.");
      await fetchJSONMethod(`/nodes/${encodeURIComponent(id)}/tags`, "POST", { tags });
      toast("Machine tags updated", "ok");
      loadNodes();
      return true;
    },
  });
}

async function openNodeRoutesModal(id) {
  await openModal({
    title: `Approve subnet routes (Node ${id})`,
    bodyHTML: `
      <label class="field">
        <span class="field-label">Approved CIDR routes (comma-separated)</span>
        <input id="modalRoutes" class="input mono" placeholder="10.0.0.0/24, 192.168.0.0/16" />
        <span class="field-hint">Leave empty to clear all approved routes on this machine.</span>
      </label>
    `,
    submitLabel: "Save routes",
    onSubmit: async (bodyEl) => {
      const raw = bodyEl.querySelector("#modalRoutes").value;
      const routes = raw
        .split(",")
        .map((t) => t.trim())
        .filter(Boolean);
      await fetchJSONMethod(`/nodes/${encodeURIComponent(id)}/routes`, "POST", { routes });
      toast(routes.length ? "Approved routes updated" : "Approved routes cleared", "ok");
      loadNodes();
      return true;
    },
  });
}

async function deleteNode(id, name) {
  const ok = await confirmModal({
    title: `Remove ${name || id}?`,
    message: `This deletes machine ID ${id} from the tailnet and disconnects its control-plane stream.`,
    confirmLabel: "Remove machine",
    danger: true,
  });
  if (!ok) return;
  try {
    await fetchJSONMethod(`/nodes/${encodeURIComponent(id)}`, "DELETE");
    toast(`Removed ${name || "node " + id}`, "ok");
    loadNodes();
  } catch (e) {
    toast(e.message, "err");
  }
}

// ---------- Users ----------
function renderUsers() {
  const q = (document.getElementById("usersSearch")?.value || "").trim().toLowerCase();
  const list = state.users.filter((u) => {
    if (!q) return true;
    return [u.id, u.name, u.displayName, u.email, u.provider].join(" ").toLowerCase().includes(q);
  });
  const count = document.getElementById("users-count");
  if (count) count.textContent = `${list.length} ${list.length === 1 ? "user" : "users"}`;
  updateTabCount("users", state.users.length);

  const tbody = document.getElementById("usersBody");
  if (!list.length) {
    tbody.innerHTML = emptyRow(4, "No users found", state.users.length ? "Try a different search." : "Click 'Add user' to create one.");
    return;
  }

  tbody.innerHTML = list
    .map((u) => {
      const info = userLabel(u.id);
      return `<tr>
        <td>
          <div class="owner-cell">
            <span class="avatar">${esc(info.initials)}</span>
            <div>
              <div class="owner-name">${esc(u.displayName || u.name || "—")}</div>
              ${u.name && u.displayName && u.displayName !== u.name ? `<div class="owner-sub mono">${esc(u.name)}</div>` : ""}
            </div>
          </div>
        </td>
        <td class="mono dim">${esc(u.id)}</td>
        <td>${u.email ? esc(u.email) : '<span class="dim">—</span>'}</td>
        <td>${u.provider ? `<span class="pill pill-neutral">${esc(u.provider)}</span>` : '<span class="pill pill-neutral">local</span>'}</td>
      </tr>`;
    })
    .join("");
}

async function loadUsers(silent = false) {
  try {
    const d = await fetchJSON("/users");
    state.users = d.users || [];
    state.usersById = new Map(state.users.map((u) => [String(u.id), u]));
    renderUsers();
    if (state.nodes.length) renderNodes();
  } catch (e) {
    if (!silent) {
      document.getElementById("usersBody").innerHTML = emptyRow(4, "Failed to load users", e.message);
    }
  }
}

async function openCreateUserModal() {
  await openModal({
    title: "Add user",
    bodyHTML: `
      <label class="field">
        <span class="field-label">Username</span>
        <input id="modalUserName" class="input" placeholder="e.g. alice" required />
      </label>
      <label class="field">
        <span class="field-label">Email (optional)</span>
        <input id="modalUserEmail" class="input" type="email" placeholder="alice@example.com" />
      </label>
    `,
    submitLabel: "Create user",
    onSubmit: async (bodyEl) => {
      const name = bodyEl.querySelector("#modalUserName").value.trim();
      const email = bodyEl.querySelector("#modalUserEmail").value.trim();
      if (!name) throw new Error("Username is required.");
      await fetchJSONMethod("/users", "POST", { name, email });
      toast(`User "${name}" created`, "ok");
      loadUsers();
      return true;
    },
  });
}

// ---------- PreAuth Keys ----------
function renderKeys() {
  const q = (document.getElementById("keysSearch")?.value || "").trim().toLowerCase();
  const list = state.keys.filter((k) => {
    if (!q) return true;
    return [k.id, k.key, k.prefix, k.userID, userLabel(k.userID).name].join(" ").toLowerCase().includes(q);
  });
  const count = document.getElementById("keys-count");
  if (count) count.textContent = `${list.length} ${list.length === 1 ? "key" : "keys"}`;
  updateTabCount("keys", state.keys.length);

  const tbody = document.getElementById("keysBody");
  if (!list.length) {
    tbody.innerHTML = emptyRow(6, "No auth keys found", state.keys.length ? "Try a different filter." : "Generate an auth key to onboard machines.");
    return;
  }

  tbody.innerHTML = list
    .map((k) => {
      const owner = userLabel(k.userID);
      const expired = isPast(k.expiry);
      const badges = [];
      if (expired) badges.push('<span class="pill pill-err"><span class="pill-dot"></span>Expired</span>');
      else if (k.used && !k.reusable) badges.push('<span class="pill pill-neutral">Used</span>');
      else badges.push('<span class="pill pill-ok"><span class="pill-dot"></span>Active</span>');
      if (k.reusable) badges.push('<span class="pill pill-blue">Reusable</span>');
      if (k.ephemeral) badges.push('<span class="pill pill-warn">Ephemeral</span>');

      const displayKey = k.key || k.prefix || "—";
      return `<tr>
        <td>
          <button type="button" class="copy-btn" data-copy="${esc(displayKey)}" title="Copy key">${esc(truncateMiddle(displayKey, 14, 6))}${COPY_ICON}</button>
        </td>
        <td class="mono dim">${esc(k.id)}</td>
        <td>${esc(owner.name)}</td>
        <td><div class="tag-list">${badges.join("")}</div></td>
        <td class="mono">${esc(k.expiry ? formatDate(k.expiry) : "Never")}</td>
        <td class="td-actions">
          <div class="row-actions">
            <button type="button" class="btn btn-xs" data-action="key-expire" data-id="${esc(k.id)}">Expire</button>
            <button type="button" class="btn btn-xs btn-danger" data-action="key-delete" data-id="${esc(k.id)}">Delete</button>
          </div>
        </td>
      </tr>`;
    })
    .join("");
}

async function loadKeys() {
  try {
    const d = await fetchJSON("/preauthkeys");
    state.keys = d.preAuthKeys || [];
    renderKeys();
  } catch (e) {
    document.getElementById("keysBody").innerHTML = emptyRow(6, "Failed to load auth keys", e.message);
  }
}

async function openCreateKeyModal() {
  const userOpts =
    '<option value="">Tagged only (no owner)</option>' +
    state.users.map((u) => `<option value="${esc(u.id)}">${esc(u.displayName || u.name)} (ID ${esc(u.id)})</option>`).join("");
  await openModal({
    title: "Generate auth key",
    bodyHTML: `
      <label class="field">
        <span class="field-label">Owner</span>
        <select id="modalKeyUser" class="input">${userOpts}</select>
      </label>
      <label class="field">
        <span class="field-label">ACL tags (optional, comma-separated)</span>
        <input id="modalKeyTags" class="input mono" placeholder="tag:server" />
      </label>
      <label class="field">
        <span class="field-label">Expiration (optional RFC3339)</span>
        <input id="modalKeyExpiry" class="input mono" placeholder="Leave empty for server default" />
      </label>
      <label class="checkbox-row"><input type="checkbox" id="modalKeyReusable" /> Reusable (can register multiple machines)</label>
      <label class="checkbox-row"><input type="checkbox" id="modalKeyEphemeral" /> Ephemeral (removed shortly after going offline)</label>
    `,
    submitLabel: "Generate key",
    onSubmit: async (bodyEl) => {
      const uidRaw = bodyEl.querySelector("#modalKeyUser").value;
      const tagsRaw = bodyEl.querySelector("#modalKeyTags").value;
      const expiry = bodyEl.querySelector("#modalKeyExpiry").value.trim();
      const body = {
        reusable: bodyEl.querySelector("#modalKeyReusable").checked,
        ephemeral: bodyEl.querySelector("#modalKeyEphemeral").checked,
      };
      if (uidRaw) body.userID = parseInt(uidRaw, 10);
      const tags = tagsRaw
        .split(",")
        .map((t) => t.trim())
        .filter(Boolean);
      if (tags.length) body.aclTags = tags;
      if (expiry) body.expiry = expiry;

      const d = await fetchJSONMethod("/preauthkeys", "POST", body);
      loadKeys();
      const keyVal = d.preAuthKey?.key || d.key || "";
      if (keyVal) {
        setTimeout(() => showSecretModal("Auth key generated", "Copy this pre-auth key now.", keyVal), 50);
      } else {
        toast("Auth key generated", "ok");
      }
      return true;
    },
  });
}

async function keyExpire(id) {
  const ok = await confirmModal({
    title: `Expire auth key ${id}?`,
    message: "This key will no longer be usable to register new machines.",
    confirmLabel: "Expire key",
  });
  if (!ok) return;
  try {
    await fetchJSONMethod(`/preauthkeys/${encodeURIComponent(id)}/expire`, "POST", {});
    toast(`Auth key ${id} expired`, "ok");
    loadKeys();
  } catch (e) {
    toast(e.message, "err");
  }
}

async function keyDelete(id) {
  const ok = await confirmModal({
    title: `Delete auth key ${id}?`,
    message: "This action cannot be undone.",
    confirmLabel: "Delete key",
    danger: true,
  });
  if (!ok) return;
  try {
    await fetchJSONMethod(`/preauthkeys/${encodeURIComponent(id)}`, "DELETE");
    toast(`Auth key ${id} deleted`, "ok");
    loadKeys();
  } catch (e) {
    toast(e.message, "err");
  }
}

// ---------- API Keys ----------
function renderAPIKeys() {
  updateTabCount("apikeys", state.apiKeys.length);
  const tbody = document.getElementById("apiKeysBody");
  if (!state.apiKeys.length) {
    tbody.innerHTML = emptyRow(7, "No API keys yet", "Generate an API key for CLI or programmatic control-plane access.");
    return;
  }
  tbody.innerHTML = state.apiKeys
    .map((k) => {
      const expired = isPast(k.expiration);
      const status = expired
        ? '<span class="pill pill-err"><span class="pill-dot"></span>Expired</span>'
        : '<span class="pill pill-ok"><span class="pill-dot"></span>Active</span>';
      return `<tr>
        <td>
          <button type="button" class="copy-btn" data-copy="${esc(k.prefix)}" title="Copy prefix">${esc(k.prefix)}${COPY_ICON}</button>
        </td>
        <td class="mono dim">${esc(k.id)}</td>
        <td class="mono">${k.userID != null ? esc(userLabel(k.userID).name) : '<span class="dim">—</span>'}</td>
        <td>${status}</td>
        <td class="mono">${esc(formatDate(k.createdAt))}</td>
        <td class="mono">${esc(k.expiration ? formatDate(k.expiration) : "Never")}</td>
        <td class="td-actions">
          <div class="row-actions">
            <button type="button" class="btn btn-xs" data-action="apikey-expire" data-id="${esc(k.id)}">Expire</button>
            <button type="button" class="btn btn-xs btn-danger" data-action="apikey-delete" data-id="${esc(k.id)}">Delete</button>
          </div>
        </td>
      </tr>`;
    })
    .join("");
}

async function loadAPIKeys() {
  try {
    const d = await fetchJSON("/apikeys");
    state.apiKeys = d.apiKeys || [];
    renderAPIKeys();
  } catch (e) {
    document.getElementById("apiKeysBody").innerHTML = emptyRow(7, "Failed to load API keys", e.message);
  }
}

async function openCreateAPIKeyModal() {
  await openModal({
    title: "Generate API key",
    bodyHTML: `
      <label class="field">
        <span class="field-label">Expiration (RFC3339 timestamp, optional)</span>
        <input id="modalApiExpiry" class="input mono" placeholder="Leave empty for never" />
        <span class="field-hint">The full key is shown exactly once upon creation.</span>
      </label>
    `,
    submitLabel: "Generate key",
    onSubmit: async (bodyEl) => {
      const expiry = bodyEl.querySelector("#modalApiExpiry").value.trim();
      const d = await fetchJSONMethod("/apikeys", "POST", expiry ? { expiry } : {});
      loadAPIKeys();
      if (d.key) {
        setTimeout(() => showSecretModal("API key created", "Copy this key now — it will not be shown again.", d.key), 50);
      } else {
        toast("API key created", "ok");
      }
      return true;
    },
  });
}

async function apiKeyExpire(id) {
  const ok = await confirmModal({
    title: `Expire API key ${id}?`,
    message: "Requests using this key will immediately be rejected.",
    confirmLabel: "Expire key",
  });
  if (!ok) return;
  try {
    await fetchJSONMethod(`/apikeys/${encodeURIComponent(id)}/expire`, "POST", {});
    toast(`API key ${id} expired`, "ok");
    loadAPIKeys();
  } catch (e) {
    toast(e.message, "err");
  }
}

async function apiKeyDelete(id) {
  const ok = await confirmModal({
    title: `Delete API key ${id}?`,
    message: "This action cannot be undone.",
    confirmLabel: "Delete key",
    danger: true,
  });
  if (!ok) return;
  try {
    await fetchJSONMethod(`/apikeys/${encodeURIComponent(id)}`, "DELETE");
    toast(`API key ${id} deleted`, "ok");
    loadAPIKeys();
  } catch (e) {
    toast(e.message, "err");
  }
}

// ---------- Policy (Access Controls) ----------
async function loadPolicy() {
  try {
    const d = await fetchJSON("/policy");
    document.getElementById("policyBody").textContent = d.policy || "(no policy configured)";
    const draft = document.getElementById("policyCheckInput");
    if (draft && !draft.value) draft.value = d.policy || "";
  } catch (e) {
    document.getElementById("policyBody").textContent = e.message;
  }
}

function formatTextareaJSON(id, bannerId) {
  const el = document.getElementById(id);
  if (!el) return;
  try {
    const parsed = JSON.parse(el.value);
    el.value = JSON.stringify(parsed, null, 2);
    setBanner(bannerId, "JSON formatted.", "ok");
  } catch (e) {
    setBanner(bannerId, `Cannot format as strict JSON (HuJSON comments/trailing commas may be present): ${e.message}`, "warn");
  }
}

async function checkPolicy() {
  const pol = document.getElementById("policyCheckInput").value;
  const result = document.getElementById("policyCheckResult");
  result.hidden = true;
  if (!pol.trim()) {
    setBanner("policyCheckBanner", "Enter a policy document to validate.", "warn");
    return;
  }
  try {
    await fetchJSONMethod("/policy/check", "POST", { policy: pol });
    setBanner("policyCheckBanner", "Valid — policy compiles cleanly against live users and machines.", "ok");
  } catch (e) {
    setBanner("policyCheckBanner", `Invalid policy: ${e.message}`, "err");
  }
}

async function savePolicy() {
  const pol = document.getElementById("policyCheckInput").value;
  if (!pol.trim()) {
    setBanner("policyCheckBanner", "Enter a policy document before saving.", "warn");
    return;
  }
  const ok = await confirmModal({
    title: "Save and apply access controls?",
    message: "The server validates the policy, persists it to the database, and reloads live ACL evaluation for all connected machines.",
    confirmLabel: "Save & apply",
  });
  if (!ok) return;
  try {
    await fetchJSONMethod("/policy", "PUT", { policy: pol });
    setBanner("policyCheckBanner", "Policy saved and applied to live control plane.", "ok");
    toast("Access controls updated", "ok");
    loadPolicy();
  } catch (e) {
    setBanner("policyCheckBanner", `Save failed: ${e.message}`, "err");
    toast(e.message, "err");
  }
}

// ---------- Onboarding (Magic String) ----------
function renderMagicCodeSplit(magic) {
  const s = String(magic || "");
  if (s.length <= 4) return `<span class="magic-tag">${esc(s)}</span>`;
  return `<span class="magic-body">${esc(s.slice(0, -4))}</span><span class="magic-tag" title="Last 4 characters encode and verify the main body">${esc(s.slice(-4))}</span>`;
}

async function loadOnboarding(preselectNodeID) {
  await Promise.allSettled([loadNodes(), loadDecoy(true)]);
  populateVlessSelect();
  if (preselectNodeID) {
    const sel = document.getElementById("magicNodeSelect");
    if (sel) sel.value = String(preselectNodeID);
  }
  const addrInp = document.getElementById("magicAddress");
  const wcNote = document.getElementById("onboardWildcardNote");
  if (state.decoy) {
    if (addrInp && !addrInp.value && state.decoy.publicAddress) {
      addrInp.value = state.decoy.publicAddress;
    }
    if (wcNote) {
      wcNote.hidden = !(state.decoy.listenIsWildcard && !state.decoy.publicAddress);
    }
  }
}

async function generateMagicString() {
  const nodeID = document.getElementById("magicNodeSelect")?.value || "";
  if (!nodeID) {
    toast("Pick a device slot first (or register a machine).", "info");
    return;
  }
  const address = (document.getElementById("magicAddress")?.value || "").trim();
  const label = (document.getElementById("magicLabel")?.value || "").trim();
  const createAuthKey = Boolean(document.getElementById("magicCreateAuthKey")?.checked);
  const reusable = Boolean(document.getElementById("magicReusable")?.checked);

  const btn = document.getElementById("generateMagicBtn");
  if (btn) btn.disabled = true;
  try {
    const d = await fetchJSONMethod("/magic", "POST", {
      nodeID,
      address,
      label,
      createAuthKey,
      reusable,
    });
    const out = document.getElementById("magicOutput");
    if (out) out.hidden = false;
    const codeEl = document.getElementById("magicCodeDisplay");
    if (codeEl) {
      codeEl.dataset.fullMagic = d.magic || "";
      codeEl.innerHTML = renderMagicCodeSplit(d.magic || "");
    }
    const tagPill = document.getElementById("magicTagPill");
    if (tagPill) tagPill.textContent = `Check tag: ${d.tag || "—"}`;
    const joinCmd = document.getElementById("magicJoinCmd");
    if (joinCmd) joinCmd.textContent = d.joinCommand || "stscale join";
    const rawURI = document.getElementById("magicRawURI");
    if (rawURI) rawURI.textContent = d.vlessURI || "";

    const p = d.preview || {};
    const grid = document.getElementById("magicPreviewGrid");
    if (grid) {
      grid.innerHTML = `
        <div class="kv-item"><span class="kv-label">Network</span><span class="kv-val">${esc(p.label || "(unnamed)")}</span></div>
        <div class="kv-item"><span class="kv-label">Disguise site</span><span class="kv-val">${esc(p.decoyName || "Default")}</span></div>
        <div class="kv-item"><span class="kv-label">Server (masked)</span><span class="kv-val mono">${esc(p.maskedAddress || "—")}:${esc(p.port ?? "—")}</span></div>
        <div class="kv-item"><span class="kv-label">Sign-in</span><span class="kv-val">${p.hasAuthKey ? '<span class="pill pill-ok">One-step key included</span>' : '<span class="pill pill-warn">Approval link</span>'}</span></div>
      `;
    }

    const warnBox = document.getElementById("magicWarnings");
    if (warnBox) {
      const ws = d.warnings || [];
      if (ws.length) {
        warnBox.hidden = false;
        warnBox.innerHTML = `<ul>${ws.map((w) => `<li>${esc(w)}</li>`).join("")}</ul>`;
      } else {
        warnBox.hidden = true;
        warnBox.innerHTML = "";
      }
    }
    toast("Magic String ready to copy!", "ok");
  } catch (e) {
    toast(e.message, "err");
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function decodeMagicString() {
  const input = (document.getElementById("magicDecodeInput")?.value || "").trim();
  const grid = document.getElementById("magicDecodeResult");
  if (!input) {
    setBanner("magicDecodeBanner", "Paste a Magic String to check it.", "warn");
    if (grid) grid.hidden = true;
    return;
  }
  try {
    const d = await fetchJSONMethod("/magic/decode", "POST", { magic: input });
    setBanner(
      "magicDecodeBanner",
      d.format === "magic"
        ? `Valid Magic String — last 4 characters (${d.tag}) match the main body.`
        : "Valid legacy vless:// link (consider sharing a disguised Magic String instead).",
      "ok",
    );
    if (grid) {
      grid.hidden = false;
      grid.innerHTML = `
        <div class="kv-item"><span class="kv-label">Network</span><span class="kv-val">${esc(d.label || "(unnamed)")}</span></div>
        <div class="kv-item"><span class="kv-label">Disguise site</span><span class="kv-val">${esc(d.decoyName || "Default")}</span></div>
        <div class="kv-item"><span class="kv-label">Server (masked)</span><span class="kv-val mono">${esc(d.maskedAddress || "—")}:${esc(d.port ?? "—")}</span></div>
        <div class="kv-item"><span class="kv-label">Sign-in key</span><span class="kv-val">${d.hasAuthKey ? "Included (one-step)" : "Not included (approval link)"}</span></div>
      `;
    }
  } catch (e) {
    setBanner("magicDecodeBanner", e.message, "err");
    if (grid) grid.hidden = true;
  }
}

// ---------- Decoy Strategy ----------
function renderDecoyDiagram(friendlyName, dest, stealthOk) {
  const wrap = document.getElementById("decoyDiagram");
  if (!wrap) return;
  const site = esc(friendlyName || "Cloudflare");
  const destLabel = esc(dest || "www.cloudflare.com:443");
  const gateColor = stealthOk ? "var(--ok)" : "var(--warn)";
  const gateFill = stealthOk ? "var(--ok-soft)" : "var(--warn-soft)";
  wrap.innerHTML = `
    <svg class="diagram-svg" viewBox="0 0 760 212" role="img" aria-label="How StealthScale decoy routing works">
      <defs>
        <marker id="arrMuted" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse">
          <path d="M0 1 L10 5 L0 9 z" fill="var(--text-muted)" />
        </marker>
        <marker id="arrAccent" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse">
          <path d="M0 1 L10 5 L0 9 z" fill="var(--accent)" />
        </marker>
        <marker id="arrOk" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse">
          <path d="M0 1 L10 5 L0 9 z" fill="var(--ok)" />
        </marker>
        <filter id="nodeGlow" x="-30%" y="-30%" width="160%" height="160%">
          <feGaussianBlur stdDeviation="5" result="blur" />
          <feMerge><feMergeNode in="blur" /><feMergeNode in="SourceGraphic" /></feMerge>
        </filter>
      </defs>

      <rect class="svg-card" x="14" y="24" width="178" height="66" rx="12" fill="var(--surface-subtle)" stroke="var(--border-strong)" />
      <text x="103" y="51" text-anchor="middle" fill="var(--text)" font-size="13" font-weight="650">Uninvited visitor</text>
      <text x="103" y="71" text-anchor="middle" fill="var(--text-muted)" font-size="11.5">Scanner / ISP / firewall</text>

      <rect class="svg-card" x="14" y="120" width="178" height="66" rx="12" fill="var(--accent-soft)" stroke="var(--accent-border)" />
      <text x="103" y="147" text-anchor="middle" fill="var(--accent)" font-size="13" font-weight="650">You / invited friend</text>
      <text x="103" y="167" text-anchor="middle" fill="var(--text-secondary)" font-size="11.5">Holds the Magic String</text>

      <rect class="svg-pulse-ring" x="278" y="48" width="199" height="114" rx="16" fill="none" stroke="${gateColor}" stroke-width="1.5" opacity="0.45" />
      <rect x="285" y="56" width="185" height="98" rx="13" fill="${gateFill}" stroke="${gateColor}" stroke-width="1.8" />
      <text x="377" y="92" text-anchor="middle" fill="${gateColor}" font-size="13.5" font-weight="700">Your Server (:443)</text>
      <text x="377" y="113" text-anchor="middle" fill="var(--text)" font-size="11.5">Real Reality handshake check</text>
      <text x="377" y="133" text-anchor="middle" fill="var(--text-muted)" font-size="11">${stealthOk ? "● Disguise ready" : "● Check pending (fail-closed)"}</text>

      <rect class="svg-card" x="560" y="24" width="186" height="66" rx="12" fill="var(--surface-subtle)" stroke="var(--border-strong)" />
      <text x="653" y="51" text-anchor="middle" fill="var(--text)" font-size="13" font-weight="650">Real ${site}</text>
      <text x="653" y="71" text-anchor="middle" fill="var(--text-muted)" font-size="11">${destLabel}</text>

      <rect class="svg-card" x="560" y="120" width="186" height="66" rx="12" fill="var(--ok-soft)" stroke="var(--ok-border)" />
      <text x="653" y="147" text-anchor="middle" fill="var(--ok)" font-size="13" font-weight="650">Private Tunnel</text>
      <text x="653" y="167" text-anchor="middle" fill="var(--text-secondary)" font-size="11.5">Encrypted network &amp; relays</text>

      <path id="decoyPathOut1" d="M192 57 C 238 57, 240 84, 282 84" stroke="var(--text-muted)" stroke-width="1.8" fill="none" stroke-dasharray="6 5" class="flow-dash-slow" marker-end="url(#arrMuted)" />
      <path id="decoyPathOut2" d="M470 84 C 512 84, 514 57, 557 57" stroke="var(--text-muted)" stroke-width="1.8" fill="none" stroke-dasharray="6 5" class="flow-dash-slow" marker-end="url(#arrMuted)" />

      <path id="decoyPathIn1" d="M192 153 C 238 153, 240 126, 282 126" stroke="var(--accent)" stroke-width="2.4" fill="none" marker-end="url(#arrAccent)" />
      <path id="decoyPathIn1Anim" d="M192 153 C 238 153, 240 126, 282 126" stroke="var(--accent-glow)" stroke-width="3" fill="none" stroke-dasharray="10 26" stroke-linecap="round" class="flow-dash-fast" opacity="0.85" />

      <path id="decoyPathIn2" d="M470 126 C 512 126, 514 153, 557 153" stroke="var(--ok)" stroke-width="2.4" fill="none" marker-end="url(#arrOk)" />
      <path id="decoyPathIn2Anim" d="M470 126 C 512 126, 514 153, 557 153" stroke="var(--ok-dot)" stroke-width="3" fill="none" stroke-dasharray="10 26" stroke-linecap="round" class="flow-dash-fast" opacity="0.9" />
    </svg>
  `;
}

function renderDecoyUI(d) {
  const row = document.getElementById("decoyStatusRow");
  if (row) {
    row.innerHTML = [
      `<span class="pill pill-blue">Active decoy: <strong>${esc(d.friendlyName || "Cloudflare")}</strong> (${esc(d.dest)})</span>`,
      `<span class="pill ${d.stealthSatisfied ? "pill-ok" : "pill-warn"}"><span class="pill-dot"></span>${d.stealthSatisfied ? "Stealth check passing" : "Stealth check pending / closed"}</span>`,
      `<span class="pill pill-neutral mono">SNI: ${esc((d.serverNames || []).join(", ") || "auto")}</span>`,
      d.canSwapLive ? '<span class="pill pill-ok">Live swap enabled (no restart)</span>' : "",
    ]
      .filter(Boolean)
      .join("");
  }
  renderDecoyDiagram(d.friendlyName, d.dest, d.stealthSatisfied);

  const grid = document.getElementById("decoyPresetGrid");
  if (!grid) return;
  const presets = d.presets || [];
  grid.innerHTML = presets
    .map((p) => {
      const isActive = p.id === d.activePreset;
      const badgeCls =
        p.risk === "recommended" ? "pill-ok" : p.risk === "caution" ? "pill-err" : "pill-warn";
      const warningsHTML = (p.warnings || []).length
        ? `<ul class="decoy-warnings">${p.warnings.map((w) => `<li>${esc(w)}</li>`).join("")}</ul>`
        : "";
      return `<div class="decoy-card${isActive ? " is-active" : ""}">
        <div class="decoy-card-head">
          <div class="decoy-name">${esc(p.name)}</div>
          <span class="pill ${badgeCls}">${esc(p.badge)}</span>
        </div>
        <div class="decoy-dest mono">${esc(p.dest)}</div>
        <div class="decoy-summary">${esc(p.summary)}</div>
        ${warningsHTML}
        <div class="decoy-card-foot">
          ${
            isActive
              ? '<span class="pill pill-blue">Currently active</span>'
              : `<button type="button" class="btn btn-sm" data-action="decoy-select" data-preset="${esc(p.id)}">Switch to ${esc(p.name)}</button>`
          }
        </div>
      </div>`;
    })
    .join("");
}

async function loadDecoy(silent = false) {
  try {
    const d = await fetchJSON("/decoy");
    state.decoy = d;
    renderDecoyUI(d);
  } catch (e) {
    if (!silent) {
      setBanner("decoyBanner", "Could not load decoy settings: " + e.message, "err");
    }
  }
}

async function openDecoyConfirmModal({ name, dest, serverNames, warnings }) {
  const warnItems = [
    "All existing Magic Strings and vless:// links will stop working immediately — you must send fresh invites to every device.",
    "If this website is blocked, slow, or unreachable from your server, StealthScale will fail closed and hide DERP relays until you switch back.",
    ...(warnings || []),
  ];
  await openModal({
    title: `Switch decoy to ${name || dest}?`,
    bodyHTML: `
      <p>Your server will pretend to be <strong>${esc(name || dest)}</strong> (<code>${esc(dest)}</code>).</p>
      <div class="warning-list" style="margin-top:0">
        <ul>${warnItems.map((w) => `<li>${esc(w)}</li>`).join("")}</ul>
      </div>
      <label class="checkbox-row">
        <input type="checkbox" id="modalDecoyAck" required />
        I understand these consequences and know I need to share fresh Magic Strings.
      </label>
    `,
    submitLabel: `Switch to ${name || "new decoy"}`,
    submitClass: dest.toLowerCase().includes("microsoft") ? "btn-danger-solid" : "btn-primary",
    onSubmit: async (bodyEl) => {
      if (!bodyEl.querySelector("#modalDecoyAck").checked) {
        throw new Error("Please tick the confirmation box first.");
      }
      const res = await fetchJSONMethod("/decoy", "POST", {
        dest,
        serverNames,
        acknowledgeWarnings: true,
      });
      toast(`Decoy switched to ${res.friendlyName || dest}`, "ok");
      setBanner(
        "decoyBanner",
        `Switched to ${res.friendlyName || dest} (${res.dest}). Remember to open "Get started" and share fresh Magic Strings with all devices.`,
        "warn",
      );
      await loadDecoy();
      return true;
    },
  });
}

async function probeCurrentDecoy() {
  const btn = document.getElementById("probeDecoyBtn");
  if (btn) btn.disabled = true;
  try {
    const d = await fetchJSONMethod("/decoy/probe", "POST", {});
    setBanner("decoyBanner", d.message, d.ok ? "ok" : "err");
    toast(d.ok ? "Decoy check passed!" : "Decoy check failed", d.ok ? "ok" : "err");
    loadDecoy(true);
  } catch (e) {
    setBanner("decoyBanner", e.message, "err");
  } finally {
    if (btn) btn.disabled = false;
  }
}

// ---------- DERP Relays ----------
function renderDERPExplainer(stealthOk, shouldInclude, regionCount) {
  const el = document.getElementById("derpExplainer");
  if (!el) return;
  if (stealthOk && shouldInclude) {
    el.className = "derp-explainer is-ok";
    el.innerHTML = `<div>
      <div class="derp-explainer-title">Stealth safety gate is OPEN — ${regionCount} relay ${regionCount === 1 ? "region" : "regions"} active</div>
      <div>Your decoy check passed, so devices can safely use encrypted backup relays when direct peer-to-peer connections aren't available.</div>
    </div>`;
  } else {
    el.className = "derp-explainer is-warn";
    el.innerHTML = `<div>
      <div class="derp-explainer-title">Stealth safety gate is CLOSED (fail-closed protection)</div>
      <div>Relays are hidden on purpose until your decoy check passes — preventing anyone from spotting StealthScale relays on your server. Check the <strong>Decoy strategy</strong> tab to test your disguise site.</div>
    </div>`;
  }
}

function renderDERPTopology(derpMap, stealthOk) {
  const wrap = document.getElementById("derpTopology");
  if (!wrap) return;
  const regionsObj = derpMap?.Regions || derpMap?.regions || {};
  const regions = Object.values(regionsObj);
  const gateColor = stealthOk ? "var(--ok)" : "var(--warn)";
  const gateFill = stealthOk ? "var(--ok-soft)" : "var(--warn-soft)";

  if (!regions.length) {
    wrap.innerHTML = `
      <svg class="diagram-svg" viewBox="0 0 760 150" role="img" aria-label="DERP relay topology (no active regions)">
        <rect x="24" y="42" width="180" height="64" rx="10" fill="var(--accent-soft)" stroke="var(--accent-border)" />
        <text x="114" y="70" text-anchor="middle" fill="var(--accent)" font-size="13.5" font-weight="650">Your Devices</text>
        <text x="114" y="90" text-anchor="middle" fill="var(--text-secondary)" font-size="11.5">Connected via Magic String</text>

        <rect x="288" y="34" width="190" height="80" rx="12" fill="${gateFill}" stroke="${gateColor}" stroke-width="1.5" />
        <text x="383" y="68" text-anchor="middle" fill="${gateColor}" font-size="13.5" font-weight="700">Stealth Gate</text>
        <text x="383" y="90" text-anchor="middle" fill="var(--text-secondary)" font-size="11.5">${stealthOk ? "Open — no regions configured" : "Locked — relays hidden"}</text>

        <rect x="556" y="42" width="180" height="64" rx="10" fill="var(--surface-muted)" stroke="var(--border-strong)" stroke-dasharray="5 4" />
        <text x="646" y="70" text-anchor="middle" fill="var(--text-muted)" font-size="13" font-weight="600">No Relays Shown</text>
        <text x="646" y="90" text-anchor="middle" fill="var(--text-muted)" font-size="11">Fail-closed or empty map</text>

        <line x1="204" y1="74" x2="288" y2="74" stroke="var(--accent)" stroke-width="2" />
        <line x1="478" y1="74" x2="556" y2="74" stroke="var(--text-muted)" stroke-width="1.8" stroke-dasharray="5 4" />
      </svg>`;
    return;
  }

  const rowH = 66;
  const height = Math.max(170, regions.length * rowH + 34);
  const midY = Math.round(height / 2);

  const linesAndNodes = regions
    .map((r, i) => {
      const rid = r.RegionID ?? r.regionID;
      const code = r.RegionCode || r.regionCode || "";
      const name = r.RegionName || r.regionName || `Region ${rid}`;
      const nodes = r.Nodes || r.nodes || [];
      const y = 22 + i * rowH;
      const cy = y + 26;
      const hi = String(state.highlightedRegionId) === String(rid);
      const stroke = hi ? "var(--accent)" : stealthOk ? "var(--ok-border)" : "var(--border-strong)";
      const fill = hi ? "var(--accent-soft)" : "var(--surface)";
      const lineStroke = hi ? "var(--accent)" : stealthOk ? "var(--ok-dot)" : "var(--text-muted)";
      const dash = stealthOk ? "" : ' stroke-dasharray="5 4"';
      return `
        <path d="M446 ${midY} C 495 ${midY}, 495 ${cy}, 538 ${cy}" stroke="${lineStroke}" stroke-width="${hi ? 2.6 : 1.8}" fill="none"${dash} opacity="${stealthOk ? 0.9 : 0.65}" />
        ${stealthOk ? `<path d="M446 ${midY} C 495 ${midY}, 495 ${cy}, 538 ${cy}" stroke="${hi ? "var(--accent-glow)" : "var(--ok-dot)"}" stroke-width="${hi ? 3.2 : 2.6}" fill="none" stroke-dasharray="8 26" stroke-linecap="round" class="flow-dash-fast" />` : ""}
        <g class="derp-svg-node" data-action="derp-highlight" data-region="${esc(rid)}" style="cursor:pointer">
          <rect class="svg-card" x="538" y="${y}" width="206" height="52" rx="11" fill="${fill}" stroke="${stroke}" stroke-width="${hi ? 2.2 : 1.3}" />
          <circle cx="556" cy="${cy}" r="5" fill="${stealthOk ? "var(--ok-dot)" : "var(--warn)"}" class="${stealthOk ? "svg-dot-pulse" : ""}" />
          <text x="570" y="${y + 22}" fill="var(--text)" font-size="13" font-weight="650">${esc(name)} (#${esc(rid)})</text>
          <text x="570" y="${y + 39}" fill="var(--text-muted)" font-size="11">${esc(code ? code.toUpperCase() + " · " : "")}${nodes.length} relay ${nodes.length === 1 ? "node" : "nodes"}</text>
        </g>`;
    })
    .join("");

  wrap.innerHTML = `
    <svg class="diagram-svg" viewBox="0 0 760 ${height}" role="img" aria-label="Interactive DERP relay topology map">
      <rect class="svg-card" x="18" y="${midY - 34}" width="166" height="68" rx="12" fill="var(--accent-soft)" stroke="var(--accent-border)" />
      <text x="101" y="${midY - 4}" text-anchor="middle" fill="var(--accent)" font-size="13.5" font-weight="650">Your Devices</text>
      <text x="101" y="${midY + 16}" text-anchor="middle" fill="var(--text-secondary)" font-size="11.5">Peer-to-peer mesh</text>

      <rect class="svg-pulse-ring" x="253" y="${midY - 49}" width="200" height="98" rx="16" fill="none" stroke="${gateColor}" stroke-width="1.4" opacity="0.4" />
      <rect x="260" y="${midY - 42}" width="186" height="84" rx="13" fill="${gateFill}" stroke="${gateColor}" stroke-width="1.8" />
      <text x="353" y="${midY - 6}" text-anchor="middle" fill="${gateColor}" font-size="13.5" font-weight="700">Stealth Gate</text>
      <text x="353" y="${midY + 14}" text-anchor="middle" fill="var(--text)" font-size="11.5">${stealthOk ? "● Open — relays visible" : "● Closed — fail-closed"}</text>

      <line x1="184" y1="${midY}" x2="260" y2="${midY}" stroke="var(--accent)" stroke-width="2.2" />
      <line x1="184" y1="${midY}" x2="260" y2="${midY}" stroke="var(--accent-glow)" stroke-width="3" stroke-dasharray="8 20" stroke-linecap="round" class="flow-dash-fast" />
      ${linesAndNodes}
    </svg>`;
}

function renderDERPRegions(derpMap, stealthOk) {
  const grid = document.getElementById("derpRegionsGrid");
  if (!grid) return;
  const regionsObj = derpMap?.Regions || derpMap?.regions || {};
  const regions = Object.values(regionsObj);
  if (!regions.length) {
    grid.innerHTML = "";
    return;
  }
  grid.innerHTML = regions
    .map((r) => {
      const rid = r.RegionID ?? r.regionID;
      const hi = String(state.highlightedRegionId) === String(rid);
      const nodes = (r.Nodes || r.nodes || [])
        .map(
          (n) => `<div class="region-node">
            <div class="region-node-name mono">${esc(n.Name || n.name || "node")}</div>
            <div class="region-node-host mono">${esc(n.HostName || n.hostName || n.IPv4 || n.IPv6 || "—")}${n.DERPPort ? `:${esc(n.DERPPort)}` : ""}</div>
            <div class="region-meta">
              <span class="pill ${stealthOk ? "pill-ok" : "pill-warn"}"><span class="pill-dot"></span>${stealthOk ? "Active" : "Gated"}</span>
              ${n.STUNPort ? `<span class="mono">STUN :${esc(n.STUNPort)}</span>` : ""}
              ${n.InsecureForTests ? '<span class="pill pill-err">Insecure</span>' : ""}
            </div>
          </div>`,
        )
        .join("");
      return `<div class="region-card${hi ? " is-highlighted" : ""}" data-action="derp-highlight" data-region="${esc(rid)}">
        <div class="region-head">
          <div class="region-title">${esc(r.RegionName || r.regionName || `Region ${rid}`)}</div>
          <span class="pill pill-neutral mono">#${esc(rid)} ${esc(r.RegionCode || r.regionCode || "")}</span>
        </div>
        ${nodes || '<div class="dim" style="font-size:12px">No relay nodes</div>'}
      </div>`;
    })
    .join("");
}

async function loadDERP() {
  try {
    const d = await fetchJSON("/derp");
    state.derpData = d;
    document.getElementById("derpBody").textContent = JSON.stringify(d, null, 2);
    const draft = document.getElementById("derpInput");
    if (draft && !draft.value && d.derpMap) draft.value = JSON.stringify(d.derpMap, null, 2);
    const ok = Boolean(d.stealth_satisfied);
    const shouldInclude = Boolean(d.shouldIncludeDERP);
    const regionCount = Object.keys(d.derpMap?.Regions || d.derpMap?.regions || {}).length;
    renderDERPExplainer(ok, shouldInclude, regionCount);
    renderDERPTopology(d.derpMap, ok);
    renderDERPRegions(d.derpMap, ok);
    const st = document.getElementById("derpStatus");
    st.innerHTML = [
      `<span class="pill ${ok ? "pill-ok" : "pill-err"}"><span class="pill-dot"></span>${ok ? "Stealth satisfied" : "Stealth NOT satisfied — DERP fail-closed"}</span>`,
      `<span class="pill ${shouldInclude ? "pill-ok" : "pill-warn"}">Visible to clients: ${shouldInclude ? "Yes" : "Hidden"}</span>`,
      `<span class="pill ${d.runtime ? "pill-blue" : "pill-neutral"}">${d.runtime ? "Source: Runtime override" : "Source: Config / file"}</span>`,
      d.xray?.security ? `<span class="pill pill-neutral mono">Transport: ${esc(d.xray.security)}</span>` : "",
    ]
      .filter(Boolean)
      .join("");
  } catch (e) {
    document.getElementById("derpBody").textContent = e.message;
  }
}

async function applyDERP() {
  const txt = document.getElementById("derpInput").value;
  const result = document.getElementById("derpResult");
  result.hidden = true;
  let parsed;
  try {
    parsed = JSON.parse(txt);
  } catch (e) {
    setBanner("derpBanner", `Invalid JSON: ${e.message}`, "err");
    return;
  }
  try {
    const d = await fetchJSONMethod("/derp", "POST", { derpMap: parsed });
    setBanner("derpBanner", "Runtime DERP map applied and broadcast to connected machines.", "ok");
    result.textContent = JSON.stringify(d, null, 2);
    result.hidden = false;
    toast("DERP map applied", "ok");
    loadDERP();
  } catch (e) {
    setBanner("derpBanner", `Apply failed: ${e.message}`, "err");
    toast(e.message, "err");
  }
}

// ---------- VLESS ----------
function renderVlessSummary(d) {
  const box = document.getElementById("vlessSummary");
  if (!box) return;
  const uri = d.uri || d.endpoint?.uri || "";
  const cfg = d.config || d.endpoint || {};
  box.hidden = false;
  box.innerHTML = `
    <div class="vless-kv-grid">
      <div class="kv-item"><span class="kv-label">Node ID</span><span class="kv-val mono">${esc(d.nodeID || "—")}</span></div>
      <div class="kv-item"><span class="kv-label">Address</span><span class="kv-val mono">${esc(d.address || cfg.address || cfg.Address || "—")}</span></div>
      <div class="kv-item"><span class="kv-label">Port</span><span class="kv-val mono">${esc(d.port ?? cfg.port ?? cfg.Port ?? "—")}</span></div>
      <div class="kv-item"><span class="kv-label">Security</span><span class="kv-val"><span class="pill pill-ok mono">${esc(cfg.security || cfg.Security || "reality_xtls")}</span></span></div>
      <div class="kv-item"><span class="kv-label">UUID</span><span class="kv-val mono">${esc(d.uuid || cfg.uuid || cfg.ID || "—")}</span></div>
      ${cfg.Dest || cfg.dest ? `<div class="kv-item"><span class="kv-label">Reality Dest</span><span class="kv-val mono">${esc(cfg.Dest || cfg.dest)}</span></div>` : ""}
    </div>
    ${
      uri
        ? `<div class="uri-box">
            <span class="uri-text" title="${esc(uri)}">${esc(uri)}</span>
            <button type="button" class="btn btn-sm" data-copy="${esc(uri)}">Copy URI</button>
          </div>`
        : ""
    }
  `;

  // Pre-fill override inputs cleanly for convenience
  const addrInput = document.getElementById("vlessAddress");
  const portInput = document.getElementById("vlessPort");
  const secSelect = document.getElementById("vlessSecurity");
  if (addrInput && (d.address || cfg.Address)) addrInput.value = d.address || cfg.Address;
  if (portInput && (d.port || cfg.Port)) portInput.value = String(d.port ?? cfg.Port);
  if (secSelect && (cfg.Security || cfg.security)) secSelect.value = cfg.Security || cfg.security;
}

async function loadVLESS() {
  const id = document.getElementById("vlessId").value.trim();
  if (!id) {
    toast("Select a machine or enter a node ID", "info");
    return;
  }
  const sel = document.getElementById("vlessNodeSelect");
  if (sel) sel.value = id;
  try {
    const d = await fetchJSON(`/vless/${encodeURIComponent(id)}`);
    renderVlessSummary(d);
    document.getElementById("vlessBody").textContent = JSON.stringify(d, null, 2);
  } catch (e) {
    document.getElementById("vlessSummary").hidden = true;
    document.getElementById("vlessBody").textContent = e.message;
  }
}

async function applyVLESS() {
  const id = document.getElementById("vlessId").value.trim();
  const result = document.getElementById("vlessResult");
  result.hidden = true;
  if (!id) {
    setBanner("vlessBanner", "Enter a node ID first.", "warn");
    return;
  }
  const port = parseInt(document.getElementById("vlessPort").value, 10);
  const body = {
    address: document.getElementById("vlessAddress").value.trim(),
    port: Number.isNaN(port) ? 0 : port,
    security: document.getElementById("vlessSecurity").value,
  };
  try {
    const d = await fetchJSONMethod(`/vless/${encodeURIComponent(id)}`, "POST", body);
    setBanner("vlessBanner", "VLESS endpoint override applied.", "ok");
    result.textContent = JSON.stringify(d, null, 2);
    result.hidden = false;
    toast("VLESS override applied", "ok");
    loadVLESS();
    loadNodes();
  } catch (e) {
    setBanner("vlessBanner", `Apply failed: ${e.message}`, "err");
    toast(e.message, "err");
  }
}

async function clearVLESS() {
  const id = document.getElementById("vlessId").value.trim();
  const result = document.getElementById("vlessResult");
  result.hidden = true;
  if (!id) {
    setBanner("vlessBanner", "Enter a node ID first.", "warn");
    return;
  }
  const ok = await confirmModal({
    title: `Clear VLESS override for node ${id}?`,
    message: "The node's listener will rebind back to the config-derived endpoint.",
    confirmLabel: "Clear override",
  });
  if (!ok) return;
  try {
    const d = await fetchJSONMethod(`/vless/${encodeURIComponent(id)}`, "POST", { clear: true });
    setBanner("vlessBanner", "Override cleared — reverted to config-derived endpoint.", "ok");
    result.textContent = JSON.stringify(d, null, 2);
    result.hidden = false;
    toast("VLESS override cleared", "ok");
    loadVLESS();
    loadNodes();
  } catch (e) {
    setBanner("vlessBanner", `Clear failed: ${e.message}`, "err");
    toast(e.message, "err");
  }
}

// ---------- Auth Sessions ----------
async function authStatus() {
  const id = document.getElementById("authId").value.trim();
  const summary = document.getElementById("authSummary");
  if (!id) {
    toast("Enter an auth ID (hskey-authreq-…)", "info");
    return;
  }
  try {
    const d = await fetchJSON(`/auth/${encodeURIComponent(id)}`);
    summary.hidden = false;
    summary.innerHTML = [
      `<span class="pill ${d.pending ? "pill-warn" : "pill-neutral"}">${d.pending ? "Pending" : "Completed"}</span>`,
      d.sshCheck ? '<span class="pill pill-blue">SSH-check session</span>' : "",
      d.registration ? '<span class="pill pill-warn">Registration session (use node auth URL)</span>' : "",
    ]
      .filter(Boolean)
      .join("");
    document.getElementById("authBody").textContent = JSON.stringify(d, null, 2);
  } catch (e) {
    summary.hidden = true;
    document.getElementById("authBody").textContent = e.message;
  }
}

async function authDecide(approve) {
  const id = document.getElementById("authId").value.trim();
  if (!id) {
    toast("Enter an auth ID first", "info");
    return;
  }
  const ok = await confirmModal({
    title: `${approve ? "Approve" : "Reject"} auth session?`,
    message: `Send an ${approve ? "accepting" : "rejecting"} verdict for ${id}.`,
    confirmLabel: approve ? "Approve" : "Reject",
    danger: !approve,
  });
  if (!ok) return;
  try {
    await fetchJSONMethod(`/auth/${encodeURIComponent(id)}${approve ? "/approve" : "/reject"}`, "POST", {});
    toast(`Auth request ${approve ? "approved" : "rejected"}`, "ok");
    authStatus();
  } catch (e) {
    toast(e.message, "err");
  }
}

// ---------- Election ----------
async function loadElection() {
  try {
    const d = await fetchJSON("/election");
    const manual = d.mode === "manual";
    const rows = [
      ["Mode", `<span class="pill ${manual ? "pill-blue" : "pill-ok"}">${esc(d.mode || "(none)")}</span>`],
      [
        "Primary node",
        d.has_primary ? `<span class="mono">Node #${esc(d.primary_node)}</span>` : '<span class="dim">(not elected)</span>',
      ],
      [
        "XRay enabled",
        d.xray_enabled ? '<span class="pill pill-ok">Enabled</span>' : '<span class="pill pill-neutral">Disabled</span>',
      ],
    ];
    document.getElementById("electionBody").innerHTML = rows
      .map((r) => `<tr><td class="mono" style="width:220px">${esc(r[0])}</td><td>${r[1]}</td></tr>`)
      .join("");

    const actions = document.getElementById("electionActions");
    actions.innerHTML = `
      <div style="display:flex;align-items:center;gap:12px;flex-wrap:wrap">
        <div class="segmented" role="group" aria-label="Election mode">
          <button type="button" data-action="election-mode" data-mode="auto" class="${!manual ? "is-active" : ""}"${!manual ? " disabled" : ""}>Auto</button>
          <button type="button" data-action="election-mode" data-mode="manual" class="${manual ? "is-active" : ""}"${manual ? " disabled" : ""}>Manual</button>
        </div>
        <span class="dim" style="font-size:13px">
          ${manual ? "Manual mode is active — coordinator stays pinned to the selected primary." : "Auto-election is active — any healthy node may become coordinator."}
        </span>
      </div>
      ${manual ? '<button type="button" class="btn btn-sm" data-action="election-primary">Change primary node</button>' : ""}
    `;
  } catch (e) {
    document.getElementById("electionBody").innerHTML = emptyRow(2, "Failed to load election state", e.message);
  }
}

async function openElectionPrimaryModal(switchToManual = false) {
  const nodeOpts = state.nodes
    .map((n) => `<option value="${esc(n.id)}">${esc(n.hostname || n.givenName || "node-" + n.id)} (ID ${esc(n.id)})</option>`)
    .join("");
  await openModal({
    title: switchToManual ? "Switch to manual coordinator" : "Set primary coordinator",
    bodyHTML: `
      <p>Choose the machine to pin as primary coordinator.</p>
      ${
        nodeOpts
          ? `<label class="field">
              <span class="field-label">Select machine</span>
              <select id="modalPrimarySelect" class="input">${nodeOpts}</select>
            </label>`
          : ""
      }
      <label class="field">
        <span class="field-label">Or enter Node ID</span>
        <input id="modalPrimaryId" class="input mono" type="number" min="1" value="${esc(state.nodes[0]?.id || "")}" placeholder="e.g. 1" required />
      </label>
    `,
    submitLabel: switchToManual ? "Set manual primary" : "Update primary",
    onSubmit: async (bodyEl) => {
      const id = parseInt(bodyEl.querySelector("#modalPrimaryId").value, 10);
      if (Number.isNaN(id) || id <= 0) throw new Error("Enter a valid positive node ID.");
      await fetchJSONMethod("/election", "POST", { mode: "manual", node_id: id });
      toast(`Coordinator pinned to node #${id}`, "ok");
      loadElection();
      return true;
    },
  });
}

// ---------- Health ----------
function updateHealthBadge(d, ok) {
  const pill = document.getElementById("healthPill");
  const label = document.getElementById("healthPillLabel");
  if (!pill || !label) return;
  pill.classList.remove("is-warn", "is-err");
  if (!ok) {
    pill.classList.add("is-err");
    label.textContent = "Degraded";
  } else if (d && d.stealth_satisfied === false) {
    pill.classList.add("is-warn");
    label.textContent = "Stealth check";
  } else {
    label.textContent = "Connected";
  }
}

async function loadHealth(silent = false) {
  try {
    const d = await fetchJSON("/health");
    state.health = d;
    const pass = d.status === "pass";
    updateHealthBadge(d, pass);

    const setKpi = (id, text, cls) => {
      const el = document.getElementById(id);
      if (!el) return;
      el.textContent = text;
      el.className = "kpi-value" + (cls ? ` ${cls}` : "");
    };
    setKpi("healthOverall", pass ? "Passing" : String(d.status || "Fail"), pass ? "is-ok" : "is-err");
    setKpi(
      "healthStealth",
      d.stealth_satisfied ? "Satisfied" : "Fail-closed",
      d.stealth_satisfied ? "is-ok" : "is-warn",
    );
    setKpi(
      "healthXray",
      d.xray?.enabled ? d.xray.security || "Enabled" : "Disabled",
      d.xray?.enabled ? "is-ok" : "",
    );
    const regions = Object.keys(d.derp?.Regions || d.derp?.regions || {}).length;
    setKpi("healthDerpCount", String(regions), "");

    document.getElementById("healthBody").textContent = JSON.stringify(d, null, 2);
  } catch (e) {
    updateHealthBadge(null, false);
    if (!silent) {
      document.getElementById("healthBody").textContent = e.message;
    }
  }
}

// ---------- Wire Events ----------
function wireEvents() {
  // Header controls
  document.getElementById("brandLink")?.addEventListener("click", (e) => {
    e.preventDefault();
    setTab("nodes");
  });
  document.getElementById("healthPill")?.addEventListener("click", () => setTab("health"));
  document.getElementById("apiKeyBtn")?.addEventListener("click", () => openAPIKeyModal());

  // Theme picker dropdown
  renderThemeMenu();
  const themeBtn = document.getElementById("themeMenuBtn");
  const themeMenu = document.getElementById("themeMenu");
  themeBtn?.addEventListener("click", (e) => {
    e.stopPropagation();
    const opening = themeMenu.hidden;
    closeAllMenus();
    themeMenu.hidden = !opening;
    themeBtn.setAttribute("aria-expanded", String(opening));
  });
  themeMenu?.addEventListener("click", (e) => {
    const opt = e.target.closest("[data-theme-id]");
    if (!opt) return;
    e.stopPropagation();
    setTheme(opt.dataset.themeId, true);
    closeAllMenus();
  });

  // Account dropdown
  const acctBtn = document.getElementById("accountMenuBtn");
  const acctMenu = document.getElementById("accountMenu");
  acctBtn?.addEventListener("click", (e) => {
    e.stopPropagation();
    const opening = acctMenu.hidden;
    closeAllMenus();
    acctMenu.hidden = !opening;
    acctBtn.setAttribute("aria-expanded", String(opening));
  });
  document.getElementById("menuPasswordBtn")?.addEventListener("click", () => {
    closeAllMenus();
    openChangePasswordModal();
  });
  document.getElementById("menuApiKeyBtn")?.addEventListener("click", () => {
    closeAllMenus();
    openAPIKeyModal();
  });
  document.getElementById("menuLogoutBtn")?.addEventListener("click", () => {
    closeAllMenus();
    logout();
  });

  // Tabs
  document.querySelectorAll(".tabs .tab").forEach((btn) => {
    btn.addEventListener("click", () => setTab(btn.dataset.tab));
  });

  // Toolbar / action buttons
  document.getElementById("onboardRefreshBtn")?.addEventListener("click", () => loadOnboarding());
  document.getElementById("generateMagicBtn")?.addEventListener("click", generateMagicString);
  document.getElementById("onboardToDecoyBtn")?.addEventListener("click", () => setTab("decoy"));
  document.getElementById("decodeMagicBtn")?.addEventListener("click", decodeMagicString);
  document.getElementById("copyMagicBtn")?.addEventListener("click", (e) => {
    const val = document.getElementById("magicCodeDisplay")?.dataset.fullMagic || "";
    copyText(val, e.currentTarget);
  });
  document.getElementById("copyJoinCmdBtn")?.addEventListener("click", (e) => {
    copyText(document.getElementById("magicJoinCmd")?.textContent || "stscale join", e.currentTarget);
  });
  document.getElementById("copyMagicURIBtn")?.addEventListener("click", (e) => {
    copyText(document.getElementById("magicRawURI")?.textContent || "", e.currentTarget);
  });
  document.getElementById("machinesInviteBtn")?.addEventListener("click", () => setTab("onboarding"));
  document.getElementById("refreshDecoyBtn")?.addEventListener("click", () => loadDecoy());
  document.getElementById("probeDecoyBtn")?.addEventListener("click", probeCurrentDecoy);
  document.getElementById("applyCustomDecoyBtn")?.addEventListener("click", () => {
    const dest = (document.getElementById("customDecoyDest")?.value || "").trim();
    if (!dest) {
      toast("Enter a custom decoy host:port first.", "info");
      return;
    }
    const rawNames = document.getElementById("customDecoySNIs")?.value || "";
    const serverNames = rawNames
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
    openDecoyConfirmModal({
      name: dest,
      dest,
      serverNames,
      warnings: [
        "Custom decoys are not pre-tested — make sure the site supports TLS 1.3 and has a certificate chain under 8192 bytes.",
        "Make sure the SNI names match the decoy domain to avoid active-probe mismatches.",
      ],
    });
  });

  document.getElementById("refreshNodesBtn")?.addEventListener("click", loadNodes);
  document.getElementById("nodesSearch")?.addEventListener("input", renderNodes);

  document.getElementById("refreshUsersBtn")?.addEventListener("click", () => loadUsers());
  document.getElementById("createUserBtn")?.addEventListener("click", openCreateUserModal);
  document.getElementById("usersSearch")?.addEventListener("input", renderUsers);

  document.getElementById("refreshKeysBtn")?.addEventListener("click", loadKeys);
  document.getElementById("createKeyBtn")?.addEventListener("click", openCreateKeyModal);
  document.getElementById("keysSearch")?.addEventListener("input", renderKeys);

  document.getElementById("refreshApiKeysBtn")?.addEventListener("click", loadAPIKeys);
  document.getElementById("createApiKeyBtn")?.addEventListener("click", openCreateAPIKeyModal);

  document.getElementById("refreshPolicyBtn")?.addEventListener("click", loadPolicy);
  document.getElementById("formatPolicyBtn")?.addEventListener("click", () =>
    formatTextareaJSON("policyCheckInput", "policyCheckBanner"),
  );
  document.getElementById("checkPolicyBtn")?.addEventListener("click", checkPolicy);
  document.getElementById("savePolicyBtn")?.addEventListener("click", savePolicy);

  document.getElementById("refreshDerpBtn")?.addEventListener("click", loadDERP);
  document.getElementById("formatDerpBtn")?.addEventListener("click", () =>
    formatTextareaJSON("derpInput", "derpBanner"),
  );
  document.getElementById("applyDerpBtn")?.addEventListener("click", applyDERP);

  document.getElementById("fetchVlessBtn")?.addEventListener("click", loadVLESS);
  document.getElementById("applyVlessBtn")?.addEventListener("click", applyVLESS);
  document.getElementById("clearVlessBtn")?.addEventListener("click", clearVLESS);
  document.getElementById("vlessNodeSelect")?.addEventListener("change", (e) => {
    if (e.target.value) {
      document.getElementById("vlessId").value = e.target.value;
      loadVLESS();
    }
  });

  document.getElementById("authStatusBtn")?.addEventListener("click", authStatus);
  document.getElementById("authApproveBtn")?.addEventListener("click", () => authDecide(true));
  document.getElementById("authRejectBtn")?.addEventListener("click", () => authDecide(false));

  document.getElementById("refreshElectionBtn")?.addEventListener("click", loadElection);

  document.getElementById("refreshHealthBtn")?.addEventListener("click", () => loadHealth());
  document.getElementById("copyHealthBtn")?.addEventListener("click", (e) => {
    copyText(document.getElementById("healthBody")?.textContent || "", e.currentTarget);
  });

  // Sync primary select -> input inside election modal
  document.addEventListener("change", (e) => {
    if (e.target.id === "modalPrimarySelect") {
      const inp = document.getElementById("modalPrimaryId");
      if (inp) inp.value = e.target.value;
    }
  });

  // Global click delegation for copy buttons & dynamic row actions
  document.addEventListener("click", (e) => {
    const copyEl = e.target.closest("[data-copy]");
    if (copyEl) {
      e.stopPropagation();
      copyText(copyEl.dataset.copy, copyEl);
      return;
    }

    const actEl = e.target.closest("[data-action]");
    if (!actEl) {
      closeAllMenus();
      return;
    }

    const action = actEl.dataset.action;
    if (action === "toggle-row-menu") {
      e.stopPropagation();
      const menu = actEl.nextElementSibling;
      const opening = menu.hidden;
      closeAllMenus();
      menu.hidden = !opening;
      actEl.setAttribute("aria-expanded", String(opening));
      return;
    }

    closeAllMenus();
    const id = actEl.dataset.id;
    const name = actEl.dataset.name;

    if (action === "node-magic") {
      setTab("onboarding");
      loadOnboarding(id);
    } else if (action === "decoy-select") {
      const preset = (state.decoy?.presets || []).find((p) => p.id === actEl.dataset.preset);
      if (preset) {
        openDecoyConfirmModal(preset);
      }
    } else if (action === "derp-highlight") {
      const rid = actEl.dataset.region;
      state.highlightedRegionId = String(state.highlightedRegionId) === String(rid) ? null : rid;
      if (state.derpData) {
        renderDERPTopology(state.derpData.derpMap, Boolean(state.derpData.stealth_satisfied));
        renderDERPRegions(state.derpData.derpMap, Boolean(state.derpData.stealth_satisfied));
      }
    } else if (action === "node-vless") {
      document.getElementById("vlessId").value = id;
      setTab("vless");
      loadVLESS();
    } else if (action === "node-expire") {
      openNodeExpireModal(id, name, actEl.dataset.expiry);
    } else if (action === "node-rename") {
      openNodeRenameModal(id, name);
    } else if (action === "node-tags") {
      openNodeTagsModal(id, actEl.dataset.tags);
    } else if (action === "node-routes") {
      openNodeRoutesModal(id);
    } else if (action === "node-delete") {
      deleteNode(id, name);
    } else if (action === "key-expire") {
      keyExpire(id);
    } else if (action === "key-delete") {
      keyDelete(id);
    } else if (action === "apikey-expire") {
      apiKeyExpire(id);
    } else if (action === "apikey-delete") {
      apiKeyDelete(id);
    } else if (action === "election-mode") {
      const mode = actEl.dataset.mode;
      if (mode === "manual") {
        openElectionPrimaryModal(true);
      } else {
        fetchJSONMethod("/election", "POST", { mode: "auto" })
          .then(() => {
            toast("Election mode set to auto", "ok");
            loadElection();
          })
          .catch((err) => toast(err.message, "err"));
      }
    } else if (action === "election-primary") {
      openElectionPrimaryModal(false);
    }
  });

  window.addEventListener("hashchange", () => {
    const hashTab = location.hash.replace("#", "");
    if (VALID_TABS.has(hashTab) && hashTab !== state.activeTab) {
      setTab(hashTab, false);
    }
  });
}

// ---------- Clock ----------
function startClock() {
  if (new URLSearchParams(location.search).get("golden") === "1") {
    const el = document.getElementById("clock");
    if (el) el.textContent = "12:00";
    document.documentElement.classList.add("is-golden");
    return;
  }
  const tick = () => {
    const el = document.getElementById("clock");
    if (el) el.textContent = new Date().toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  };
  tick();
  setInterval(tick, 15000);
}

// ---------- Boot ----------
(async function boot() {
  wireEvents();
  updateKeyIndicator();
  startClock();

  try {
    const r = await fetch(apiBase() + "/setup/status");
    if (r.ok) {
      const d = await r.json();
      if (d.setupRequired) {
        location.href = "auth.html";
        return;
      }
    }
  } catch (e) {
    // Status endpoint unreachable — proceed with normal boot.
  }

  const initialTab = location.hash.replace("#", "");
  await Promise.allSettled([loadUsers(true), loadHealth(true)]);
  setTab(VALID_TABS.has(initialTab) ? initialTab : "nodes", false);
})();
