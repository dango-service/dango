// dango Client Application Logic — Anime Sync Daemon
const DEFAULT_ANIME_MAPPINGS_URL = "https://github.com/anibridge/anibridge-mappings/releases/download/v3/mappings.min.json";
const LEGACY_ANIME_MAPPINGS_URL = "https://raw.githubusercontent.com/anibridge/anibridge-mappings/main/mappings.json";
const Icons = {
  silo: `<img src="/assets/silo-server.svg" class="silo-icon" width="16" height="16" alt="" aria-hidden="true">`,
  eye: `<svg viewBox="0 0 24 24" width="14" height="14" stroke="currentColor" stroke-width="2" fill="none"><use href="assets/icons.svg#icon-968348bb"></use></svg>`,
  trash: `<svg viewBox="0 0 24 24" width="14" height="14" stroke="currentColor" stroke-width="2" fill="none"><use href="assets/icons.svg#icon-38cfee60"></use></svg>`,
  check: `<svg viewBox="0 0 24 24" width="14" height="14" stroke="currentColor" stroke-width="2.5" fill="none"><use href="assets/icons.svg#icon-a1f4e8b7"></use></svg>`,
  cross: `<svg viewBox="0 0 24 24" width="14" height="14" stroke="currentColor" stroke-width="2.5" fill="none"><use href="assets/icons.svg#icon-bd01a635"></use></svg>`,
  refresh: `<svg viewBox="0 0 24 24" width="14" height="14" stroke="currentColor" stroke-width="2" fill="none"><use href="assets/icons.svg#icon-33acbf00"></use></svg>`,
  undo: `<svg viewBox="0 0 24 24" width="16" height="16" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" fill="none" aria-hidden="true" focusable="false"><use href="assets/icons.svg#icon-6e62ca36"></use></svg>`,
  clock: `<svg viewBox="0 0 24 24" width="14" height="14" stroke="currentColor" stroke-width="2" fill="none"><use href="assets/icons.svg#icon-f538468f"></use></svg>`,
  plex: `<svg viewBox="0 0 24 24" width="12" height="12" fill="#e5a00d" style="vertical-align: -1px; flex-shrink: 0;"><use href="assets/icons.svg#icon-5dc721f6"></use></svg>`,
  anilist: `<svg viewBox="0 0 24 24" width="13" height="13" fill="currentColor" style="vertical-align: -1px; flex-shrink: 0;"><use href="assets/icons.svg#icon-5fa9b1cd"></use></svg>`,
  mal: `<svg viewBox="0 0 1024 1024" width="13" height="13" style="vertical-align: -1px; flex-shrink: 0;"><use href="assets/icons.svg#icon-8402ddc9"></use></svg>`,
  simkl: `<svg viewBox="0 0 1536 1536" width="13" height="13" fill="currentColor" style="vertical-align: -1px; flex-shrink: 0;"><use href="assets/icons.svg#icon-a48aa0fb"></use></svg>`,
  trakt: `<svg viewBox="0 0 32 32" width="13" height="13" fill="currentColor" style="vertical-align: -1px; flex-shrink: 0;"><use href="assets/icons.svg#icon-c5140fb6"></use></svg>`
};

async function parseResponse(res) {
  const text = await res.text().catch(() => "");
  try {
    return JSON.parse(text);
  } catch {
    return { error: text || `HTTP ${res.status}` };
  }
}

function escapeHtml(str) {
  if (str === undefined || str === null) return "";
  return String(str)
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#039;");
}
const escapeHTML = escapeHtml;

function togglePasswordVisibility(inputId, iconId) {
  const input = document.getElementById(inputId);
  if (!input) return;
  const isPass = input.type === "password";
  input.type = isPass ? "text" : "password";
  if (iconId) {
    const icon = document.getElementById(iconId);
    if (icon) {
      if (isPass) {
        icon.innerHTML = `<use href="assets/icons.svg#icon-eye-off"></use>`;
      } else {
        icon.innerHTML = `<use href="assets/icons.svg#icon-eye"></use>`;
      }
    }
  }
}

if (typeof window !== "undefined") {
  window.escapeHtml = escapeHtml;
  window.escapeHTML = escapeHtml;
  window.togglePasswordVisibility = togglePasswordVisibility;
  window.toggleUserStatus = toggleUserStatus;
  window.deleteUserProfile = deleteUserProfile;
}

let currentOAuthStates = {
  anilist: "",
  mal: ""
};
let oauthPopupWindows = new Map();
let oauthRedirectURIs = new Map();

function getOAuthRedirectURI(tracker) {
  return new URL("/api/v1/integrations/oauth-callback", window.location.origin).href;
}

function canUseTraktOAuthRedirect(redirectURI) {
  try {
    const callback = new URL(redirectURI);
    const hostname = callback.hostname.toLowerCase();
    const isLoopback = hostname === "localhost" || hostname.endsWith(".localhost") || hostname === "[::1]" || /^127(?:\.\d{1,3}){3}$/.test(hostname);
    return callback.protocol === "https:" && !isLoopback;
  } catch {
    return false;
  }
}

function requireTraktHTTPSRedirect(redirectURI) {
  if (canUseTraktOAuthRedirect(redirectURI)) return true;
  showToast("Trakt PKCE requires an HTTPS callback on a non-localhost host. Open Dango through HTTPS and register the exact callback URI in your Trakt app.", "error");
  return false;
}

function rememberOAuthRedirect(state, redirectURI) {
  if (!state || !redirectURI) return;
  oauthRedirectURIs.set(state, redirectURI);
}

let cachedEvents = [];
let timelineNextOffset = 0;
let timelineHasMore = false;
let cachedLogs = [];
let cachedProviders = [];

function normalizeProviderId(id) {
  const raw = String(id || "").trim().toLowerCase();
  return raw === "myanimelist" ? "mal" : raw;
}

function getProviderDescriptor(id) {
  const key = String(id || "").trim().toLowerCase();
  if (!key || !Array.isArray(cachedProviders)) return null;
  return cachedProviders.find(p => {
    if (!p || !p.id) return false;
    const pid = String(p.id).toLowerCase();
    if (pid === key || (pid === "myanimelist" && key === "mal") || (pid === "mal" && key === "myanimelist")) {
      return true;
    }
    return Array.isArray(p.aliases) && p.aliases.some(a => String(a || "").toLowerCase() === key);
  }) || null;
}

function getProviderDisplayName(id) {
  const desc = getProviderDescriptor(id);
  if (desc && desc.display_name) return desc.display_name;
  const labels = {
    title: typeof t === "function" ? t("ov_title_match", "Title match") : "Title match",
    plex: "Plex", jellyfin: "Jellyfin", tvdb: "TVDB", tvdb_show: "TVDB", tmdb: "TMDB", tmdb_show: "TMDB",
    anilist: "AniList", mal: "MyAnimeList", myanimelist: "MyAnimeList", trakt: "Trakt", simkl: "Simkl"
  };
  const key = String(id || "").toLowerCase();
  return labels[key] || String(id || "Source");
}

function providerSupportsCapability(id, capKey) {
  const desc = getProviderDescriptor(id);
  return !!(desc && desc.capabilities && desc.capabilities[capKey]);
}

function getRegisteredProvidersByRole(role, fallbackList = []) {
  if (Array.isArray(cachedProviders) && cachedProviders.length > 0) {
    return cachedProviders.filter(p => p && p.role === role && p.available !== false);
  }
  return fallbackList;
}

function populateProviderSelectors() {
  if (typeof document === "undefined" || !Array.isArray(cachedProviders) || cachedProviders.length === 0) return;
  const trackers = cachedProviders.filter(p => p && p.role === "tracker" && p.available !== false);
  for (const selectId of ["overrides-tracker-filter", "ov-tgt-provider"]) {
    const sel = document.getElementById(selectId);
    if (!sel || !sel.options) continue;
    const existing = new Set(Array.from(sel.options).map(o => normalizeProviderId(o.value)));
    trackers.forEach(trk => {
      const optValue = trk.id === "myanimelist" ? "mal" : trk.id;
      if (!existing.has(normalizeProviderId(optValue))) {
        const opt = document.createElement("option");
        opt.value = optValue;
        opt.textContent = trk.display_name || trk.id;
        opt.dataset.discovered = "true";
        sel.appendChild(opt);
        existing.add(normalizeProviderId(optValue));
      }
    });
  }
}
let currentLogCategory = "ALL";
let currentLogModule = "ALL";
let logWrapEnabled = localStorage.getItem("dango_log_wrap") !== "false";
let groupTimelineMultiTrackers = localStorage.getItem("dango_group_timeline") !== "false";
const savedScope = localStorage.getItem("dango_admin_user_scope");
const isScopeExplicit = localStorage.getItem("dango_admin_user_scope_explicit") === "true";
// Admin activity views should open on the signed-in profile. Showing every
// user's events requires an explicit selection from the scope control.
window.adminSelectedUserScope = (isScopeExplicit && savedScope) ? savedScope : "me";
window.adminShowAllProfiles = (window.adminSelectedUserScope === "all");
let currentAllowedLibs = [];
let cachedPlexLibraries = [];
window.syncRoutingData = { libraries: [], routing: {} };
const MANGA_READING_ROUTING_KEY = "__manga_reading__";
// Base path helper for reverse-proxy subpath deployments (e.g. DANGO_BASE_PATH=/dango)
const DANGO_BASE_PATH = (() => {
  const meta = document.querySelector('meta[name="dango-base-path"]');
  const raw = meta ? (meta.getAttribute("content") || "").trim() : "";
  if (!raw || raw === "/") return "";
  return ("/" + raw.replace(/^\/+|\/+$/g, ""));
})();
function dangoApiURL(path) {
  if (!DANGO_BASE_PATH || typeof path !== "string" || !path.startsWith("/") || path.startsWith(DANGO_BASE_PATH + "/")) {
    return path;
  }
  return DANGO_BASE_PATH + path;
}
if (DANGO_BASE_PATH && typeof window.fetch === "function") {
  const nativeFetch = window.fetch.bind(window);
  window.fetch = (input, init) => {
    if (typeof input === "string" && input.startsWith("/api/")) {
      return nativeFetch(dangoApiURL(input), init);
    }
    return nativeFetch(input, init);
  };
}
if (DANGO_BASE_PATH && typeof window.EventSource === "function") {
  const NativeEventSource = window.EventSource;
  window.EventSource = function(url, cfg) {
    return new NativeEventSource(typeof url === "string" && url.startsWith("/api/") ? dangoApiURL(url) : url, cfg);
  };
  window.EventSource.CONNECTING = NativeEventSource.CONNECTING;
  window.EventSource.OPEN = NativeEventSource.OPEN;
  window.EventSource.CLOSED = NativeEventSource.CLOSED;
}

// ==========================================================================
// i18n Multi-Language System (English, Castellano, Català)
// ==========================================================================
let currentLang = localStorage.getItem("dango_lang") || "en";

function t(key, fallback = "", params = {}) {
  return window.DangoI18n ? window.DangoI18n.t(key, fallback, params) : (fallback || key).replace(/\{([A-Za-z][\w]*)\}/g,
    (placeholder, name) => Object.prototype.hasOwnProperty.call(params, name) ? String(params[name]) : placeholder);
}

function userPrefStorageKey(prefix, user) {
  if (!user) return "";
  const id = user.id || user.username;
  return id ? `${prefix}:${id}` : "";
}

function saveUserPreferences(payload) {
  if (!window.currentUser) return;
  fetch("/api/v1/user/preferences", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload)
  }).catch(() => {});
}

async function setLanguage(lang, notify = false, persist = notify) {
  try {
    currentLang = await window.DangoI18n.setLanguage(lang);
  } catch (error) {
    console.warn("Dango translations:", error);
    return;
  }
  const langKey = userPrefStorageKey("dango_lang", window.currentUser);
  if (langKey) {
    try { localStorage.setItem(langKey, currentLang); } catch (e) {}
  }
  if (persist && window.currentUser) {
    saveUserPreferences({ language: currentLang });
  }
  const activeLink = document.querySelector(".nav-link.active");
  const pageTitle = document.getElementById("page-current-title");
  const tab = activeLink?.getAttribute("data-tab");
  if (pageTitle && tab) pageTitle.textContent = t("nav_" + tab, pageTitle.textContent);
  const activeTheme = document.documentElement.getAttribute("data-theme") || "dango-sakura";
  document.querySelectorAll(".theme-card").forEach(card => {
    const button = card.querySelector(".btn-select-theme");
    if (button) button.textContent = card.getAttribute("data-theme-id") === activeTheme ? t("theme_active", "Active") : t("theme_activate", "Activate Theme");
  });
  if (typeof updateAdminScopeOptions === "function") updateAdminScopeOptions(window.cachedAdminUsers || []);
  if (notify) {
    showToast(t("lang_switched", "Language updated"), "info");
    // Refresh dynamic cards with translated labels, without rerunning scans.
    const library = document.getElementById("tab-library");
    const timeline = document.getElementById("tab-timeline");
    if (library && library.style.display !== "none" && typeof loadLibraryData === "function") {
      libraryLastQuery = "";
      libraryLastFingerprint = "";
      loadLibraryData();
    }
    if (timeline && timeline.style.display !== "none" && typeof loadTimeline === "function") loadTimeline(true);
    if (typeof renderSyncRoutingMatrix === "function") renderSyncRoutingMatrix();
    if (typeof renderMangaReadingRouting === "function") renderMangaReadingRouting();
  }
}

// ==========================================================================
// Dango Daikazoku Theme Engine (だんごテーマ)
// ==========================================================================
const THEMES_ORDER = [
  { id: "dango-sakura", name: "Sakura", icon: "", title: "Dango Sakura" },
  { id: "dango-dark", name: "Matcha", icon: "", title: "Dango Matcha Night" },
  { id: "dango-mitarashi", name: "Mitarashi", icon: "", title: "Dango Mitarashi" },
  { id: "dango-daikazoku", name: "Daikazoku", icon: "", title: "Dango Daikazoku" },
  { id: "default", name: "Slate", icon: "", title: "Midnight Slate" }
];

function initThemeAndBranding() {
  let savedTheme = document.documentElement.getAttribute("data-theme");
  if (!savedTheme) {
    try { savedTheme = localStorage.getItem("dango_theme"); } catch (e) {}
  }
  applyTheme(savedTheme, false, false);
  setLanguage(currentLang, false, false);
}

function applyTheme(themeId, notify = true, persist = true) {
  const knownTheme = THEMES_ORDER.some(theme => theme.id === themeId) || themeId === "dango-modern";
  if (!knownTheme) themeId = "dango-sakura";
  document.documentElement.setAttribute("data-theme", themeId);
  try { localStorage.setItem("dango_theme", themeId); } catch (e) {}
  const userKey = userPrefStorageKey("dango_theme", window.currentUser);
  if (userKey) {
    try { localStorage.setItem(userKey, themeId); } catch (e) {}
  }
  if (persist && window.currentUser) {
    saveUserPreferences({ theme: themeId });
  }

  // Update theme cards active state
  document.querySelectorAll(".theme-card").forEach(card => {
    const isTarget = card.getAttribute("data-theme-id") === themeId;
    card.classList.toggle("active", isTarget);
    const btn = card.querySelector(".btn-select-theme");
    if (btn) {
      btn.textContent = isTarget ? t("theme_active", "Active") : t("theme_activate", "Activate Theme");
    }
  });

  // Update quick switcher in topbar if present
  const meta = THEMES_ORDER.find(t => t.id === themeId) || { id: themeId, name: themeId, icon: "", title: themeId };
  const quickIcon = document.getElementById("quick-theme-icon");
  const quickName = document.getElementById("quick-theme-name");
  if (quickIcon) quickIcon.textContent = meta.icon;
  if (quickName) quickName.textContent = meta.name;

  if (notify) {
    showToast(`${t("theme_activated", "Theme activated: ")}${meta.title}`, "success");
  }
}

function cycleTheme() {
  const current = document.documentElement.getAttribute("data-theme") || "dango-sakura";
  let idx = THEMES_ORDER.findIndex(t => t.id === current);
  if (idx === -1) idx = 0;
  const nextIdx = (idx + 1) % THEMES_ORDER.length;
  applyTheme(THEMES_ORDER[nextIdx].id, true);
}

document.addEventListener("DOMContentLoaded", async () => {
  await checkAuthAndEnforceSecurity();
  try { await window.DangoI18n.init(currentLang); }
  catch (error) { console.warn("Dango translations:", error); }
  initThemeAndBranding();
  initNavigation();
  initPlexForm();
  applyLogWrapState();
  if (window.currentUser && !window.currentUser.must_change_password) {
    switchTab(window.location.hash.replace("#", "") || "library");
    void Promise.allSettled([loadDashboardData(), loadSettings()]);
  }
  if (window.currentUser) window.DangoBoot?.done('app');
  else window.DangoBoot?.fail();

  // Listen for OAuth completion messages from popup windows
  window.addEventListener("message", async event => {
    if (event.data && event.data.type === "oauth-callback") {
      const { code, state, error } = event.data;
      if (!state || event.origin !== window.location.origin) return;
      const stateEntry = Object.entries(currentOAuthStates).find(([, expectedState]) => expectedState && expectedState === state);
      const expectedPopup = oauthPopupWindows.get(state);
      if (!stateEntry || !expectedPopup || event.source !== expectedPopup) return;

      oauthPopupWindows.delete(state);
      for (const [key, expectedState] of Object.entries(currentOAuthStates)) {
        if (expectedState === state) delete currentOAuthStates[key];
      }

      if (error) {
        oauthRedirectURIs.delete(state);
        activeOAuthVerifiers.delete(state);
        showToast("OAuth authorization error: " + error, "error");
        return;
      }
      const rawTrackerKey = stateEntry[0];
      const tracker = rawTrackerKey.split(":", 1)[0];
      const profile = rawTrackerKey.includes(":") ? rawTrackerKey.substring(tracker.length + 1) : "";
      if (tracker && code) {
        await exchangeOAuthCode(tracker, code, state, profile);
      }
    } else if (event.data && event.data.type === "oauth-success") {
      const tracker = (event.data.tracker || "").toUpperCase();
      const user = event.data.username ? ` as @${event.data.username}` : "";
      showToast(`Connected to ${tracker}${user}!`, "success");
      loadSettings();
      loadDashboardData();
      loadPlexProfileConnections(true);
    } else if (event.data && event.data.type === "mal-auth") {
      showToast("Connected to MyAnimeList!", "success");
      loadSettings();
      loadDashboardData();
      loadPlexProfileConnections(true);
    }
  });

  // Refresh the topbar sync state while the application is visible.
  setInterval(() => {
    if (document.hidden || !window.currentUser || window.currentUser.must_change_password) return;
    loadDashboardData();
  }, 15000);

  document.addEventListener("visibilitychange", () => {
    if (!document.hidden && window.currentUser && !window.currentUser.must_change_password) {
      loadDashboardData();
      const timelinePane = document.getElementById("tab-timeline");
      if (timelinePane && timelinePane.style.display !== "none") {
        loadTimeline();
      }
    }
  });
});

let activeScanPollTimer = null;
function startActiveScanPolling(durationMs = 25000, intervalMs = 1500) {
  if (activeScanPollTimer) clearInterval(activeScanPollTimer);
  const endTime = Date.now() + durationMs;
  activeScanPollTimer = setInterval(async () => {
    if (Date.now() > endTime) {
      clearInterval(activeScanPollTimer);
      activeScanPollTimer = null;
      return;
    }
    await loadDashboardData();
    const timelinePane = document.getElementById("tab-timeline");
    if (timelinePane && timelinePane.style.display !== "none") {
      await loadTimeline();
    }
  }, intervalMs);
}

// Toast notification system
function showToast(message, type = "info") {
  const container = document.getElementById("toast-container") || createToastContainer();
  const toast = document.createElement("div");
  toast.className = `toast toast-${type}`;
  toast.textContent = message;
  container.appendChild(toast);

  setTimeout(() => {
    toast.style.opacity = "0";
    toast.style.transform = "translateX(30px)";
    toast.style.transition = "all 0.2s ease";
    setTimeout(() => toast.remove(), 200);
  }, 3500);
}

function createToastContainer() {
  const el = document.createElement("div");
  el.id = "toast-container";
  document.body.appendChild(el);
  return el;
}

// Custom Confirmation Modal (Never uses browser alert/confirm)
let confirmModalResolver = null;

function showConfirmModal({ title = "Confirm Action", message = "", confirmText = "Confirm", cancelText = "Cancel", isDanger = false, checkboxLabel = "" } = {}) {
  return new Promise((resolve) => {
    confirmModalResolver = resolve;
    const modal = document.getElementById("modal-confirm-dialog");
    const titleEl = document.getElementById("modal-confirm-title");
    const msgEl = document.getElementById("modal-confirm-message");
    const okBtn = document.getElementById("modal-confirm-btn-ok");
    const cancelBtn = document.getElementById("modal-confirm-btn-cancel");

    if (!modal) {
      resolve(true);
      return;
    }

    if (titleEl) titleEl.textContent = title;
    if (msgEl) msgEl.textContent = message;
    if (cancelBtn) cancelBtn.textContent = cancelText;
    const optionRow = document.getElementById('modal-confirm-option-row');
    const option = document.getElementById('modal-confirm-option');
    const optionLabel = document.getElementById('modal-confirm-option-label');
    if (optionRow) optionRow.style.display = checkboxLabel ? 'flex' : 'none';
    if (option) option.checked = false;
    if (optionLabel) optionLabel.textContent = checkboxLabel;


    if (okBtn) {
      okBtn.textContent = confirmText;
      okBtn.className = isDanger ? "btn btn-danger" : "btn btn-primary";
    }

    modal.style.display = "flex";
  });
}

function closeConfirmModal(result) {
  const modal = document.getElementById("modal-confirm-dialog");
  if (modal) modal.style.display = "none";
  if (confirmModalResolver) {
    const res = confirmModalResolver;
    confirmModalResolver = null;
    res(Boolean(result));
  }
}

// Navigation & Tab Switching
function initNavigation() {
  const links = document.querySelectorAll(".nav-link[data-tab]");
  links.forEach(link => {
    link.addEventListener("click", e => {
      e.preventDefault();
      const tab = link.getAttribute("data-tab");
      switchTab(tab);
    });
  });

  // Logout button
  const logoutBtn = document.getElementById("btn-logout");
  if (logoutBtn) {
    logoutBtn.addEventListener("click", async () => {
      try {
        await fetch("/api/v1/auth/logout", { method: "POST" });
      } catch (err) {
        console.error("Logout request error:", err);
      }
      localStorage.removeItem("dango_auth_token");
      window.location.replace("/login.html?logout=true");
    });
  }

  // Pause / Resume toggle
  const pauseBtn = document.getElementById("btn-toggle-pause");
  if (pauseBtn) {
    pauseBtn.addEventListener("click", async () => {
      const isPaused = pauseBtn.textContent.includes("Resume");
      const url = isPaused ? "/api/v1/sync/resume" : "/api/v1/sync/pause";
      try {
        const res = await fetch(url, { method: "POST" });
        const data = await parseResponse(res);
        if (!res.ok) throw new Error(data.error || "Could not update sync state");
        showToast(isPaused ? "Sync resumed." : "Sync paused.", "info");
        loadDashboardData();
      } catch (err) {
        showToast("Error: " + err.message, "error");
      }
    });
  }

  // Rebuild mappings button
  const rebuildBtn = document.getElementById("btn-trigger-rebuild");
  if (rebuildBtn) {
    rebuildBtn.addEventListener("click", async () => {
      const ok = await showConfirmModal({
        title: "Rebuild Community Mappings",
        message: "Trigger background community mapping database rebuild from upstream repository?",
        confirmText: "Rebuild Now"
      });
      if (!ok) return;
      try {
        const res = await fetch("/api/v1/mappings/rebuild", { method: "POST" });
        if (!res.ok) throw new Error(await res.text());
        showToast("Mapping rebuild started in background.", "info");
      } catch (err) {
        showToast("Failed to trigger rebuild: " + err.message, "error");
      }
    });
  }
}

const BREAKPOINTS = {
  intermediate: typeof window !== "undefined" && window.matchMedia ? window.matchMedia("(min-width: 768px)") : { matches: true, addEventListener() {} },
  desktop: typeof window !== "undefined" && window.matchMedia ? window.matchMedia("(min-width: 1024px)") : { matches: true, addEventListener() {} },
  wide: typeof window !== "undefined" && window.matchMedia ? window.matchMedia("(min-width: 1600px)") : { matches: false, addEventListener() {} }
};

if (typeof BREAKPOINTS.intermediate.addEventListener === "function") {
  BREAKPOINTS.intermediate.addEventListener("change", (e) => {
    if (e.matches) {
      closeMobileSidebar(false);
    }
  });
}

function toggleMobileSidebar() {
  if (document.body.classList.contains("sidebar-open")) {
    closeMobileSidebar(true);
  } else {
    openMobileSidebar();
  }
}

function openMobileSidebar() {
  const activeModal = document.querySelector(".modal-backdrop:not([hidden]):not([style*='display: none']), .modal.active, .modal-dialog.override-editor");
  if (activeModal && window.getComputedStyle && window.getComputedStyle(activeModal).display !== "none") return;
  document.body.classList.add("sidebar-open");
  const toggleBtn = document.getElementById("btn-sidebar-toggle");
  if (toggleBtn) {
    toggleBtn.setAttribute("aria-expanded", "true");
  }
  const sidebar = document.querySelector(".app-sidebar");
  if (sidebar) {
    sidebar.setAttribute("aria-hidden", "false");
    const firstInteractive = sidebar.querySelector(".nav-link.active, .nav-link, button");
    if (firstInteractive) firstInteractive.focus();
  }
}

function closeMobileSidebar(restoreFocus = true) {
  if (!document.body.classList.contains("sidebar-open")) return;
  document.body.classList.remove("sidebar-open");
  const toggleBtn = document.getElementById("btn-sidebar-toggle");
  if (toggleBtn) {
    toggleBtn.setAttribute("aria-expanded", "false");
    if (restoreFocus && window.getComputedStyle && window.getComputedStyle(toggleBtn).display !== "none") {
      toggleBtn.focus();
    }
  }
  const sidebar = document.querySelector(".app-sidebar");
  if (sidebar && BREAKPOINTS.intermediate && !BREAKPOINTS.intermediate.matches) {
    sidebar.setAttribute("aria-hidden", "true");
  }
}

function toggleTopbarOverflowMenu() {
  const menu = document.getElementById("topbar-overflow-menu");
  const btn = document.getElementById("btn-topbar-overflow");
  if (!menu || !btn) return;
  const isHidden = menu.hidden;
  if (isHidden) {
    menu.hidden = false;
    btn.setAttribute("aria-expanded", "true");
    const pauseBtn = document.getElementById("btn-toggle-pause");
    const overflowPauseLabel = document.getElementById("overflow-pause-label");
    if (pauseBtn && overflowPauseLabel) {
      overflowPauseLabel.textContent = pauseBtn.textContent;
    }
    const firstItem = menu.querySelector(".topbar-menu-item");
    if (firstItem) firstItem.focus();
  } else {
    closeTopbarOverflowMenu();
  }
}

function closeTopbarOverflowMenu() {
  const menu = document.getElementById("topbar-overflow-menu");
  const btn = document.getElementById("btn-topbar-overflow");
  if (!menu) return;
  menu.hidden = true;
  if (btn) {
    btn.setAttribute("aria-expanded", "false");
  }
}

function togglePauseFromOverflow() {
  const pauseBtn = document.getElementById("btn-toggle-pause");
  if (pauseBtn) {
    pauseBtn.click();
  }
}

if (typeof document !== "undefined") {
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      const activeModal = document.querySelector(".modal-backdrop:not([hidden]):not([style*='display: none']), .modal.active, .modal-dialog.override-editor");
      if (activeModal && window.getComputedStyle && window.getComputedStyle(activeModal).display !== "none") {
        return;
      }
      const menu = document.getElementById("topbar-overflow-menu");
      if (menu && !menu.hidden) {
        closeTopbarOverflowMenu();
        return;
      }
      if (document.body.classList.contains("sidebar-open")) {
        closeMobileSidebar(true);
      }
    }
  });

  document.addEventListener("click", (e) => {
    const menu = document.getElementById("topbar-overflow-menu");
    const btn = document.getElementById("btn-topbar-overflow");
    if (menu && !menu.hidden && !menu.contains(e.target) && btn && !btn.contains(e.target)) {
      closeTopbarOverflowMenu();
    }
  });
}

function switchTab(target) {
  if (/^settings\/ratings(?:\/|$)/.test(target)) target = "settings";
  const settingsRoute = /^settings\/([a-z-]+)(?:\/([a-z-]+))?$/.exec(target);
  if (settingsRoute && document.getElementById(`subtab-${settingsRoute[1]}`)) target = "settings";
  closeMobileSidebar();
  if (target === "payloads") {
    target = "timeline";
  }
  if (target === "dashboard" || (!document.getElementById(`tab-${target}`) && !["anime", "shows", "reading"].includes(target))) {
    target = "library";
  }
  if (target !== "logs" && typeof stopLogStream === "function") {
    stopLogStream();
  }
  const titles = {
    anime: "Anime Library",
    shows: "Series & Movies Library",
    reading: "Reading Library",
    library: "Media Library",
    timeline: "Sync Timeline",
    review: "Review Queue",
    dlq: "Dead-Letter (DLQ)",
    overrides: "Overrides",
    logs: "Logs",
    connections: "Connections",
    trackers: "Trackers",
    sync: "Sync Routing",
    profiles: "Profiles",
    settings: "Settings"
  };

  const titleEl = document.getElementById("page-current-title");
  if (titleEl && titles[target]) {
    titleEl.textContent = t("nav_" + target, titles[target]);
  }

  document.querySelectorAll(".nav-link").forEach(l => {
    const tab = l.getAttribute("data-tab");
    if (tab === target || (tab === "library" && (target === "anime" || target === "shows" || target === "reading"))) {
      l.classList.add("active");
    } else {
      l.classList.remove("active");
    }
  });

  document.querySelectorAll(".tab-pane").forEach(p => {
    const isLibraryTab = (target === "anime" || target === "shows" || target === "reading" || target === "library");
    if (isLibraryTab && p.id === "tab-library") {
      p.style.display = "block";
    } else {
      p.style.display = p.id === `tab-${target}` ? "block" : "none";
    }
  });

  const route = target === "settings" && settingsRoute ? settingsRoute[0] : target;
  window.location.hash = route;
  window.DangoMobile?.navigate(route);

  if (target === "anime" || target === "shows" || target === "reading" || target === "library") {
    const libType = (target === "shows" ? "show" : target === "library" ? "anime" : target);
    switchLibraryType(libType);
    return;
  }
  if (target === "timeline") loadTimeline();
  if (target === "review") loadReviewQueue();
  if (target === "dlq") loadDLQ();
  if (target === "overrides") loadOverrides();
  if (target === "logs") loadLogs();
  if (target === "connections") {
    loadSettings();
    switchConnTab("plex");
    if (typeof renderPlexLibraries === "function") renderPlexLibraries();
  }
  if (target === "trackers") {
    loadSettings();
    switchTrackerTab("anilist");
  }
  if (target === "sync") {
    loadSyncRouting();
  }
  if (target === "profiles") {
    loadAdminUsers();
  }
  if (target === "settings") {
    loadSettings();
    switchSettingsTab(settingsRoute ? settingsRoute[1] : "sync-rules");
  }
}

function switchConnTab(subtab) {
  if (subtab === "silo") loadSiloSettings();
  document.querySelectorAll(".conn-tab-btn").forEach(btn => {
    btn.classList.toggle("active", btn.getAttribute("data-conntab") === subtab);
  });
  document.querySelectorAll(".conn-subpane").forEach(pane => {
    pane.style.display = pane.id === `conn-subtab-${subtab}` ? "block" : "none";
  });
  if (subtab === "reading") {
    const endpoint = document.getElementById("reading-api-endpoint");
    if (endpoint) endpoint.value = getReadingAPIEndpoint();
  }
}

function getReadingAPIEndpoint() {
  return `${window.location.origin}/api/v1/scrobble`;
}

function copyReadingAPIEndpoint(btn) {
  const endpoint = document.getElementById("reading-api-endpoint");
  const value = getReadingAPIEndpoint();
  if (endpoint) endpoint.value = value;
  copyTextToClipboard(value, "Scrobble API URL copied", btn);
}

async function createReadingAPIToken() {
  const button = document.getElementById("btn-create-reading-api-token");
  const alertEl = document.getElementById("reading-api-token-alert");
  const banner = document.getElementById("reading-api-token-created");
  const tokenInput = document.getElementById("reading-api-token-value");
  const nameInput = document.getElementById("reading-api-token-name");
  if (alertEl) alertEl.style.display = "none";
  if (banner) banner.style.display = "none";
  if (button) button.disabled = true;

  try {
    const name = nameInput?.value.trim() || "Scrobble API integration";
    const response = await fetch("/api/v1/user/tokens", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name })
    });
    const data = await parseResponse(response);
    if (!response.ok) throw new Error(data.error || "Could not generate the API key");

    if (tokenInput) tokenInput.value = data.token;
    const endpoint = document.getElementById("reading-api-endpoint");
    if (endpoint) endpoint.value = getReadingAPIEndpoint();
    if (banner) banner.style.display = "block";
    if (nameInput) nameInput.value = "";
    showToast("Scrobble API key generated. Copy it now; it will not be shown again.", "success");
  } catch (error) {
    if (alertEl) {
      alertEl.textContent = error.message || "Could not generate the API key";
      alertEl.style.display = "block";
    } else {
      showToast(error.message || "Could not generate the API key", "error");
    }
  } finally {
    if (button) button.disabled = false;
  }
}

function copyReadingAPIKey(btn) {
  const input = document.getElementById("reading-api-token-value");
  if (input?.value) copyTextToClipboard(input.value, "Scrobble API key copied", btn);
}

let readingPinTimer = null;
let userPinTimer = null;

function formatPairingPin(pin) {
  const cleaned = String(pin || "").replace(/\D/g, "");
  if (cleaned.length === 6) return `${cleaned.slice(0, 3)} ${cleaned.slice(3)}`;
  return cleaned || "------";
}

function formatPinCountdown(remainingSeconds) {
  const secs = Math.max(0, Math.floor(remainingSeconds));
  if (secs <= 0) {
    return window.DangoI18n?.t("api_pin_expired", "Expired") || "Expired";
  }
  const mm = String(Math.floor(secs / 60)).padStart(2, "0");
  const ss = String(secs % 60).padStart(2, "0");
  const timeStr = `${mm}:${ss}`;
  return window.DangoI18n?.t("api_pin_expires_in", `Expires in ${timeStr}`, { time: timeStr }) || `Expires in ${timeStr}`;
}

function startPinCountdown(slot, expiryEl, expiresAtISO, fallbackSeconds) {
  const clearExisting = () => {
    if (slot === "reading" && readingPinTimer) {
      clearInterval(readingPinTimer);
      readingPinTimer = null;
    } else if (slot === "user" && userPinTimer) {
      clearInterval(userPinTimer);
      userPinTimer = null;
    }
  };
  clearExisting();
  if (!expiryEl) return;

  const parsedMs = expiresAtISO ? Date.parse(expiresAtISO) : NaN;
  const deadlineMs = Number.isFinite(parsedMs) ? parsedMs : Date.now() + (Number(fallbackSeconds) || 300) * 1000;

  const tick = () => {
    const remaining = Math.ceil((deadlineMs - Date.now()) / 1000);
    expiryEl.textContent = formatPinCountdown(remaining);
    if (remaining <= 0) clearExisting();
  };
  tick();
  const handle = setInterval(tick, 1000);
  if (slot === "reading") readingPinTimer = handle;
  else userPinTimer = handle;
}

async function createReadingAPIPin() {
  const button = document.getElementById("btn-create-reading-api-pin");
  const alertEl = document.getElementById("reading-api-token-alert");
  const banner = document.getElementById("reading-api-pin-created");
  const pinEl = document.getElementById("reading-api-pin-value");
  const expiryEl = document.getElementById("reading-api-pin-expiry");
  const nameInput = document.getElementById("reading-api-token-name");
  if (alertEl) alertEl.style.display = "none";
  if (banner) banner.style.display = "none";
  if (button) button.disabled = true;

  try {
    const name = nameInput?.value.trim() || "";
    const response = await fetch("/api/v1/user/tokens/pin", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name })
    });
    const data = await parseResponse(response);
    if (!response.ok) throw new Error(data.error || "Could not generate pairing PIN");

    if (pinEl) {
      pinEl.dataset.rawPin = data.pin || "";
      pinEl.textContent = formatPairingPin(data.pin);
    }
    if (banner) banner.style.display = "block";
    startPinCountdown("reading", expiryEl, data.expires_at, data.expires_in);
    showToast(window.DangoI18n?.t("api_pin_created_toast", "Pairing PIN generated (valid for 5 minutes)") || "Pairing PIN generated (valid for 5 minutes)", "success");
  } catch (error) {
    if (alertEl) {
      alertEl.textContent = error.message || "Could not generate pairing PIN";
      alertEl.style.display = "block";
    } else {
      showToast(error.message || "Could not generate pairing PIN", "error");
    }
  } finally {
    if (button) button.disabled = false;
  }
}

function copyReadingAPIPin(btn) {
  const pinEl = document.getElementById("reading-api-pin-value");
  const raw = pinEl?.dataset?.rawPin || "";
  if (raw) copyTextToClipboard(raw, window.DangoI18n?.t("api_pin_copied_toast", "Pairing PIN copied") || "Pairing PIN copied", btn);
}

function copyTextToClipboard(value, successMessage, btn) {
  return copyToClipboard(value, btn).then(
    (ok) => {
      if (ok && successMessage) showToast(successMessage, "info");
      return ok;
    },
    () => {
      showToast("Copy failed; select and copy the value manually.", "warning");
      return false;
    }
  );
}

function switchTrackerTab(subtab) {
  document.querySelectorAll(".tracker-tab-btn").forEach(btn => {
    btn.classList.toggle("active", btn.getAttribute("data-trackertab") === subtab);
  });
  document.querySelectorAll(".tracker-subpane").forEach(pane => {
    pane.style.display = pane.id === `tracker-subtab-${subtab}` ? "block" : "none";
  });
}

function switchSettingsTab(subtab) {
  if (subtab === "about") {
    loadDashboardData();
    checkForUpdates(false);
  }
  document.querySelectorAll(".settings-tab-btn").forEach(btn => {
    btn.classList.toggle("active", btn.getAttribute("data-subtab") === subtab);
  });
  document.querySelectorAll(".settings-subpane").forEach(pane => {
    pane.style.display = pane.id === `subtab-${subtab}` ? "block" : "none";
  });
  if (subtab === "sync-rules") {
    loadSyncRouting();
  }
  if (subtab === "system") {
    loadDatabaseBackups();
  }
}

// Format relative age (e.g. "2 hours ago", "1 day ago")
function formatAge(dateStr) {
  if (!dateStr) return "recently";
  const date = new Date(dateStr);
  const now = new Date();
  const diffSec = Math.floor((now - date) / 1000);

  if (diffSec < 5) return "just now";
  if (diffSec < 60) return `${diffSec}s ago`;
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return `${diffMin}m ago`;
  const diffHours = Math.floor(diffMin / 60);
  if (diffHours < 24) return diffHours === 1 ? "1 hour ago" : `${diffHours} hours ago`;
  const diffDays = Math.floor(diffHours / 24);
  return diffDays === 1 ? "1 day ago" : `${diffDays} days ago`;
}

// Application status and topbar state.
async function loadDashboardData() {
  try {
    const statusRes = await fetch("/api/v1/status");

    if (statusRes.status === 401) {
      window.location.href = "/login.html";
      return;
    }

    const data = await statusRes.json();

    if (data.version) {
      const label = data.version === "dev" ? "dev" : `v${String(data.version).replace(/^v/, "")}`;
      const sidebarVer = document.getElementById("sidebar-version");
      if (sidebarVer) sidebarVer.textContent = label;
      const aboutVer = document.getElementById("about-version-value");
      if (aboutVer) aboutVer.textContent = label;
    }

    if (data.plex_configured !== undefined) {
      window.isPlexConfigured = !!data.plex_configured;
      window.isJellyfinConfigured = !!data.jellyfin_configured;
      window.isSiloConfigured = !!data.silo_configured;
      if (typeof updatePlexDependentUI === "function") {
        updatePlexDependentUI(window.isPlexConfigured);
      }
    }

    if (data.current_user) {
      window.currentUser = data.current_user;
      const profileTag = document.getElementById("topbar-profile-tag");
      if (profileTag && data.current_user.username) {
        profileTag.textContent = `@${data.current_user.username}`;
      }
    }

    const format = new Intl.NumberFormat(document.documentElement.lang || "en", {maximumFractionDigits: 1});
    for (const [id, value, unit] of [
      ["about-resident-value", data.system_ram?.resident_mib, " MiB"],
      ["about-heap-value", data.system_ram?.alloc_mib, " MiB"],
      ["about-servers-value", data.profile_stats?.active_servers, ""],
      ["about-pending-value", data.profile_stats?.pending, ""],
      ["about-processing-value", data.profile_stats?.processing, ""]
    ]) {
      const field = document.getElementById(id);
      if (field) field.textContent = value == null ? "—" : format.format(Number(value)) + unit;
    }

    // Topbar & sidebar sync state
    const pauseBtn = document.getElementById("btn-toggle-pause");
    const topbarStatus = document.getElementById("topbar-sync-status");
    if (data.sync_paused) {
      pauseBtn.textContent = t("btn_resume", "Resume Sync");
      pauseBtn.setAttribute("data-i18n", "btn_resume");
      topbarStatus.textContent = t("status_paused", "Paused");
      topbarStatus.setAttribute("data-i18n", "status_paused");
      topbarStatus.parentElement.className = "status-pill";
      topbarStatus.parentElement.style.backgroundColor = "rgba(245, 158, 11, 0.15)";
      topbarStatus.parentElement.style.color = "#f59e0b";
    } else {
      pauseBtn.textContent = t("btn_pause", "Pause Sync");
      pauseBtn.setAttribute("data-i18n", "btn_pause");
      topbarStatus.textContent = t("status_live", "Live");
      topbarStatus.setAttribute("data-i18n", "status_live");
      topbarStatus.parentElement.className = "status-pill live";
      topbarStatus.parentElement.style.backgroundColor = "";
      topbarStatus.parentElement.style.color = "";
    }

  } catch (err) {
    console.error("Application status error:", err);
  }
}

// Helper to fetch latest outbox / webhook events
async function fetchLatestEvents(append = false) {
  try {
    let url = "/api/v1/events";
    let userParam = "";
    if (window.currentUser) {
      if (window.currentUser.role === "admin") {
        if (window.adminSelectedUserScope === "all" || window.adminShowAllProfiles === true) {
          userParam = "";
        } else if (window.adminSelectedUserScope && window.adminSelectedUserScope !== "me") {
          userParam = encodeURIComponent(window.adminSelectedUserScope);
        } else {
          userParam = encodeURIComponent(window.currentUser.username || "admin");
        }
      } else {
        userParam = encodeURIComponent(window.currentUser.username || "");
      }
    } else if (window.adminSelectedUserScope === "me") {
      userParam = "me";
    }
    const params = new URLSearchParams({ limit: "100", offset: String(append ? timelineNextOffset : 0) });
    if (userParam) params.set("user", decodeURIComponent(userParam));
    url += `?${params.toString()}`;
    const res = await fetch(url);
    if (res.ok) {
      const page = await res.json();
      if (append) {
        const seen = new Set(cachedEvents.map(event => event.id));
        cachedEvents.push(...page.filter(event => !seen.has(event.id)));
      } else {
        cachedEvents = page;
      }
      timelineNextOffset = Number(res.headers.get("X-Timeline-Next-Offset")) || 0;
      timelineHasMore = res.headers.get("X-Timeline-Has-More") === "true";
    }
  } catch (err) {
    console.error("Failed to fetch events:", err);
  }
}

// ==========================================================================
// 2. Timeline Payload Inspector & JSON Modal Controller
// ==========================================================================
let modalPayloadEvents = [];
let modalPayloadActiveIndex = 0;
let modalPayloadViewMode = "parsed"; // "parsed" or "raw"
let modalCodeWrapEnabled = true;

function toggleModalCodeWrap() {
  modalCodeWrapEnabled = !modalCodeWrapEnabled;
  const codeEl = document.getElementById("modal-payload-code");
  const label = document.getElementById("btn-wrap-label");
  if (codeEl) {
    codeEl.classList.toggle("no-wrap", !modalCodeWrapEnabled);
  }
  if (label) {
    label.textContent = modalCodeWrapEnabled ? "Unwrap" : "Wrap";
  }
}

async function inspectTimelinePayload(id) {
  const ids = String(id).split(",").map(s => s.trim()).filter(Boolean);
  if (ids.length === 0) return;

  // Find matching items in cachedEvents
  let events = (cachedEvents || []).filter(e => ids.includes(e.id));

  // If not found in cache or cache is empty, fetch the event directly from API
  if (events.length === 0) {
    try {
      const res = await fetch(`/api/v1/events/${ids[0]}`);
      if (res.ok) {
        const ev = await res.json();
        events = [ev];
      }
    } catch (e) {
      console.error("Failed to fetch event detail:", e);
    }
  }

  if (events.length === 0) {
    showToast("Event details not found in cache", "error");
    return;
  }

  modalPayloadEvents = events;
  modalPayloadActiveIndex = 0;
  modalPayloadViewMode = "parsed";
  modalCodeWrapEnabled = true;
  const codeEl = document.getElementById("modal-payload-code");
  if (codeEl) codeEl.classList.remove("no-wrap");
  const wrapLabel = document.getElementById("btn-wrap-label");
  if (wrapLabel) wrapLabel.textContent = "Unwrap";

  const modal = document.getElementById("modal-payload-viewer");
  if (!modal) return;
  modal.style.display = "flex";
  document.body.style.overflow = "hidden";

  renderModalPayloadContent();
}

function closePayloadModal() {
  const modal = document.getElementById("modal-payload-viewer");
  if (modal) modal.style.display = "none";
  document.body.style.overflow = "";
}

// Close on Escape key
window.addEventListener("keydown", (e) => {
  if (e.key === "Escape") {
    const modal = document.getElementById("modal-payload-viewer");
    if (modal && modal.style.display !== "none") {
      closePayloadModal();
    }
  }
});

function switchPayloadView(mode) {
  modalPayloadViewMode = mode;
  document.querySelectorAll(".code-tab-btn").forEach(btn => {
    btn.classList.toggle("active", btn.id === `tab-btn-${mode}`);
  });
  renderModalPayloadCode();
}

function selectModalTracker(index) {
  modalPayloadActiveIndex = index;
  renderModalPayloadContent();
}

function payloadSourceLabel(event) {
  const labels = {
    plex_webhook: "Plex", jellyfin_webhook: "Jellyfin", silo: "Silo",
    reading_api: "Reader API", scrobble_api: "Scrobble API", dango_library: "Dango Library",
    dango_watchlist: "Dango Watchlist", plex_watchlist: "Plex Watchlist",
    silo_watchlist: "Silo Watchlist", jellyfin_favorites: "Jellyfin Favorites",
  };
  if (labels[event.source_type]) return labels[event.source_type];
  if (event.source_type === "unknown") return t("payload_source_unknown", "Unknown source");
  if (event.server && event.server !== "Unknown") return event.server === "Reading Webhook" ? "Reader API" : event.server;
  if (isReadingEvent(event)) return "Reader API";
  return t("payload_source_unknown", "Unknown source");
}

function renderModalPayloadContent() {
  if (!modalPayloadEvents || modalPayloadEvents.length === 0) return;

  const isGrouped = modalPayloadEvents.length > 1;
  const currentEvent = modalPayloadActiveIndex === -1 ? modalPayloadEvents[0] : (modalPayloadEvents[modalPayloadActiveIndex] || modalPayloadEvents[0]);

  // Set Title & Subtitle
  const titleEl = document.getElementById("modal-payload-title");
  const subtitleEl = document.getElementById("modal-payload-subtitle");
  const seriesTitle = currentEvent.media_title || currentEvent.series_title || (currentEvent.series_guid && !currentEvent.series_guid.match(/^[0-9]+$/) ? currentEvent.series_guid : (isReadingEvent(currentEvent) ? "Reading Progress" : "Anime Scrobble"));
  const epText = `${isReadingEvent(currentEvent) ? "Chapter" : "Episode"} ${currentEvent.episode || 1}`;
  if (titleEl) titleEl.textContent = `${seriesTitle} — ${epText}`;
  if (subtitleEl) {
    const dateFormatted = currentEvent.created_at ? new Date(currentEvent.created_at).toLocaleString() : "Recently";
    const srcType = payloadSourceLabel(currentEvent);
    subtitleEl.textContent = `${srcType} • Dispatched at ${dateFormatted}`;
  }

  // Footer ID
  const footerId = document.getElementById("modal-payload-footer-id");
  if (footerId) {
    if (modalPayloadActiveIndex === -1) {
      footerId.textContent = `Consolidated Outbox IDs: ${modalPayloadEvents.map(e => e.id).join(", ")}`;
    } else {
      footerId.textContent = `Outbox ID: ${currentEvent.id || "N/A"}`;
    }
  }

  // Error Banner
  const errorBanner = document.getElementById("modal-payload-error");
  const errorMsg = document.getElementById("modal-payload-error-msg");
  const isCurrentFailure = event => ["dead", "failed"].includes(String(event?.status || "").toLowerCase());
  const activeHasError = (modalPayloadActiveIndex === -1)
    ? modalPayloadEvents.some(isCurrentFailure)
    : isCurrentFailure(currentEvent);

  if (activeHasError) {
    if (errorBanner) errorBanner.style.display = "flex";
    if (errorMsg) {
      if (modalPayloadActiveIndex === -1) {
        const errors = modalPayloadEvents.filter(isCurrentFailure).filter(e => e.last_error).map(e => `[${(e.tracker||'').toUpperCase()}]: ${e.last_error}`);
        errorMsg.textContent = errors.length > 0 ? errors.join(" | ") : "One or more tracker sync dispatches failed (status: dead).";
      } else {
        errorMsg.textContent = currentEvent.last_error || `Dispatch failed with status: ${currentEvent.status} after ${currentEvent.attempts || 0} attempts.`;
      }
    }
  } else {
    if (errorBanner) errorBanner.style.display = "none";
  }

  // Tracker Sub-Tabs (if multi-tracker group)
  const trackerTabs = document.getElementById("modal-payload-trackers");
  if (trackerTabs) {
    if (isGrouped) {
      trackerTabs.style.display = "flex";
      let tabsHtml = modalPayloadEvents.map((ev, idx) => {
        const trkName = (ev.tracker || "TRACKER").toUpperCase();
        const trkIcon = ev.tracker === "mal" ? Icons.mal : (ev.tracker === "anilist" ? Icons.anilist : "");
        const tid = ev.target_media_id || (ev.tracker === "anilist" ? ev.anilist_id : ev.mal_id) || "unmapped";
        const isAct = modalPayloadActiveIndex === idx ? "active" : "";
        const statIcon = ev.status === "completed" ? "[OK]" : (ev.status === "dead" ? "[X]" : "[-]");
        const epTag = ev.episode ? ` - ${isReadingEvent(ev) ? "Ch." : "E"}${ev.episode}` : "";
        const displayUser = ev.username || ev.user || ev.user_id;
        const userTag = (window.adminSelectedUserScope === "all" && displayUser && displayUser !== "admin") ? ` (@${escapeHtml(displayUser)})` : "";
        return `<button type="button" class="tracker-tab-pill ${isAct}" onclick="selectModalTracker(${idx})" style="display:inline-flex;align-items:center;gap:0.35rem;">${trkIcon} ${statIcon} ${trkName} (#${tid})${epTag}${userTag}</button>`;
      }).join("");

      // All tab
      const allAct = modalPayloadActiveIndex === -1 ? "active" : "";
      tabsHtml += `<button type="button" class="tracker-tab-pill ${allAct}" onclick="selectModalTracker(-1)">All Trackers (${modalPayloadEvents.length})</button>`;
      trackerTabs.innerHTML = tabsHtml;
    } else {
      trackerTabs.style.display = "none";
    }
  }

  // Metadata Grid
  const metaGrid = document.getElementById("modal-payload-meta");
  if (metaGrid) {
    const isCompleted = currentEvent.status === "completed";
    const isDead = currentEvent.status === "dead";
    const statusColor = isCompleted ? "var(--badge-green-text)" : (isDead ? "var(--badge-red-text)" : "var(--badge-amber-text)");
    const targetId = currentEvent.target_media_id || (currentEvent.tracker === "anilist" ? currentEvent.anilist_id : currentEvent.mal_id) || "unmapped";

    metaGrid.innerHTML = `
      <div class="modal-meta-card">
        <div class="modal-meta-label">Sync Status</div>
        <div class="modal-meta-value" style="color: ${statusColor};">${(currentEvent.status || "pending").toUpperCase()}</div>
      </div>
      <div class="modal-meta-card">
        <div class="modal-meta-label">Tracker</div>
        <div class="modal-meta-value">${modalPayloadActiveIndex === -1 ? "MULTI" : (currentEvent.tracker || "unknown").toUpperCase()}</div>
      </div>
      <div class="modal-meta-card">
        <div class="modal-meta-label">Target Media ID</div>
        <div class="modal-meta-value">${modalPayloadActiveIndex === -1 ? `${modalPayloadEvents.length} targets` : `#${targetId}`}</div>
      </div>
      <div class="modal-meta-card">
        <div class="modal-meta-label">Source Media ID</div>
        <div class="modal-meta-value">${currentEvent.source_media_id || "N/A"}</div>
      </div>
      <div class="modal-meta-card">
        <div class="modal-meta-label">Attempts</div>
        <div class="modal-meta-value">${currentEvent.attempts || 0} / ${currentEvent.max_attempts || 5}</div>
      </div>
      <div class="modal-meta-card">
        <div class="modal-meta-label">Progress Diff</div>
        <div class="modal-meta-value">${escapeHtml(currentEvent.progress_diff || (isReadingEvent(currentEvent) ? "Ch." : "E") + (currentEvent.episode || 1))}</div>
      </div>
    `;
  }

  // Render Code
  renderModalPayloadCode();
}

function renderModalPayloadCode() {
  const codeEl = document.getElementById("modal-payload-code");
  if (!codeEl) return;

  const currentEvent = modalPayloadActiveIndex === -1 ? modalPayloadEvents : (modalPayloadEvents[modalPayloadActiveIndex] || modalPayloadEvents[0]);

  if (modalPayloadViewMode === "raw") {
    // Historical payloads can be reconstructed summaries, not source requests.
    const singleEv = Array.isArray(currentEvent) ? currentEvent[0] : currentEvent;
    let payload = singleEv?.raw_payload;
    if (typeof payload === "string" && payload) {
      try { payload = JSON.parse(payload); } catch { /* Preserve non-JSON bodies. */ }
    }
    if (payload) {
      if (singleEv.payload_kind === "event_summary") {
        payload = {
          note: t("payload_summary_note", "Stored event summary. The original source request was not recorded."),
          event_summary: payload,
        };
      }
      codeEl.textContent = typeof payload === "string" ? payload : JSON.stringify(payload, null, 2);
    } else {
      codeEl.textContent = JSON.stringify({
        note: t("payload_missing_note", "The original source request was not recorded for this event."),
        event_outbox_summary: singleEv
      }, null, 2);
    }
  } else {
    // Show parsed outbox event JSON, expanding nested raw_payload if present for optimal readability
    const formatPayload = (ev) => {
      if (!ev) return ev;
      const copy = { ...ev };
      if (typeof copy.raw_payload === "string" && copy.raw_payload) {
        try {
          copy.raw_payload = JSON.parse(copy.raw_payload);
        } catch (e) {}
      }
      return copy;
    };

    if (Array.isArray(currentEvent)) {
      codeEl.textContent = JSON.stringify(currentEvent.map(formatPayload), null, 2);
    } else {
      codeEl.textContent = JSON.stringify(formatPayload(currentEvent), null, 2);
    }
  }
}

async function retryModalPayloadEvent() {
  const isRetryable = event => event?.id && !event.review_only && ["dead", "failed"].includes(String(event.status || "").toLowerCase());
  const currentEvent = modalPayloadActiveIndex === -1
    ? modalPayloadEvents.find(isRetryable)
    : modalPayloadEvents[modalPayloadActiveIndex];
  if (!isRetryable(currentEvent)) return;

  const btn = document.getElementById("modal-payload-retry-btn");
  if (btn) {
    btn.disabled = true;
    btn.innerHTML = `<span class="spinner" style="display:inline-block;width:12px;height:12px;border:2px solid currentColor;border-top-color:transparent;border-radius:50%;animation:spin 1s linear infinite;"></span> Retrying...`;
  }

  try {
    const res = await fetch(`/api/v1/events/${currentEvent.id}/retry`, { method: "POST" });
    if (!res.ok) throw new Error("Retry failed with status " + res.status);
    showToast("Event re-queued for sync retry", "success");
    await fetchLatestEvents();
    // Update local modal events
    const updated = cachedEvents.find(e => e.id === currentEvent.id);
    if (updated) {
      if (modalPayloadActiveIndex === -1) {
        modalPayloadEvents = cachedEvents.filter(e => modalPayloadEvents.some(m => m.id === e.id));
      } else {
        modalPayloadEvents[modalPayloadActiveIndex] = updated;
      }
    }
    renderModalPayloadContent();
    loadTimeline();
  } catch (err) {
    showToast("Error re-queueing event: " + err.message, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.innerHTML = `<svg viewBox="0 0 24 24" width="13" height="13" stroke="currentColor" stroke-width="2" fill="none" style="vertical-align: middle; margin-right: 4px;"><use href="assets/icons.svg#icon-33acbf00"></use></svg> Retry Sync`;
    }
  }
}

async function retryTimelineEvent(id) {
  const ids = String(id).split(",").map(s => s.trim()).filter(eventId => {
    const event = cachedEvents?.find(candidate => candidate.id === eventId);
    return event && !event.review_only && ["dead", "failed"].includes(String(event.status || "").toLowerCase());
  });
  if (ids.length === 0) {
    showToast("No failed tracker needs a retry", "info");
    return;
  }
  try {
    for (const singleId of ids) {
      const response = await fetch(`/api/v1/events/${singleId}/retry`, { method: "POST" });
      if (!response.ok) throw new Error(`Retry failed with status ${response.status}`);
    }
    showToast("Event(s) re-queued for sync retry", "success");
    await loadTimeline();
  } catch (err) {
    showToast("Error retrying sync: " + err.message, "error");
  }
}

function copyModalPayloadJSON(btn) {
  const codeEl = document.getElementById("modal-payload-code");
  if (!codeEl) return;
  const text = codeEl.textContent;
  copyToClipboard(text, btn).then(() => {
    showToast("JSON payload copied to clipboard", "success");
  }).catch(err => {
    console.error("copyModalPayloadJSON error:", err);
    showToast("Failed to copy JSON to clipboard", "error");
  });
}

// 3. Sync Timeline Tab
let currentTimelineFilter = "all";

function setTimelineFilter(filter, el) {
  currentTimelineFilter = filter;
  document.querySelectorAll(".outcome-card").forEach(p => {
    p.classList.remove("active");
    const badge = p.querySelector(".outcome-active-badge");
    if (badge) badge.remove();
  });

  let activeBtn = el;
  if (!activeBtn) {
    activeBtn = document.querySelector(`.outcome-card[data-filter="${filter}"]`);
  }
  if (activeBtn) {
    activeBtn.classList.add("active");
    if (!activeBtn.querySelector(".outcome-active-badge")) {
      const badge = document.createElement("div");
      badge.className = "outcome-active-badge";
      badge.innerHTML = `<svg viewBox="0 0 24 24" width="10" height="10" fill="none" stroke="currentColor" stroke-width="2.5"><use href="assets/icons.svg#icon-4d45643d"></use></svg><span>Active</span>`;
      activeBtn.appendChild(badge);
    }
  }

  const indicator = document.getElementById("filter-indicator-bar");
  const nameEl = document.getElementById("filter-active-name");
  if (filter === "all") {
    if (indicator) indicator.style.display = "none";
  } else {
    if (indicator) {
      indicator.style.display = "flex";
      if (nameEl) nameEl.textContent = filter.replace("_", " ").toUpperCase();
    }
  }

  loadTimeline();
}

function toggleCardDiff(id, btn) {
  const diffEl = document.getElementById(`diff-${id}`);
  if (!diffEl) return;
  const isHidden = diffEl.style.display === "none";
  diffEl.style.display = isHidden ? "block" : "none";
  if (btn) {
    btn.textContent = isHidden ? btn.dataset.hideText : btn.dataset.showText;
  }
}

function toggleTimelineGrouping(checked) {
  groupTimelineMultiTrackers = checked;
  localStorage.setItem("dango_group_timeline", checked ? "true" : "false");
  const chk = document.getElementById("chk-group-timeline");
  if (chk) chk.checked = checked;
  const ruleChk = document.getElementById("rule-group-timeline");
  if (ruleChk) ruleChk.checked = checked;
  loadTimeline(true);
}

function isReadingEvent(ev) {
  const mediaType = String(ev?.media_type || "").toLowerCase().replace(/^(plan|edit|rate)_/, "");
  return ["manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter"].includes(mediaType) || ev?.progress_chapter != null;
}

function buildScrobbleDiffs(ev, isDone = false) {
  if (String(ev?.media_type || "").startsWith("rate_")) {
    const rating = value => value == null ? t("diff_unknown", "unknown") : Number(value) === 0 ? t("diff_unrated", "Not rated") : `${value}/10`;
    return [{ prop: "rating", oldVal: rating((ev?.sync_before || ev?.undo_before)?.score), newVal: rating(ev?.sync_after?.score ?? (isDone ? ev?.score : null)) }];
  }
  if (String(ev?.media_type || "").startsWith("plan_")) return [{ prop: "status", oldVal: ev?.undo_before?.status || t("diff_not_on_list", "not on list"), newVal: t("status_planning", "planning") }];
  const seasonValue = ev?.season_number ?? ev?.season;
  const seasonNumber = seasonValue == null ? null : Number(seasonValue);
  const isSeasonal = ["show", "series", "edit_show"].includes(String(ev?.media_type || "").toLowerCase()) && Number.isInteger(seasonNumber) && seasonNumber >= 0;
  const progress = state => {
    if (isSeasonal && state?.progress_scope === "season") return state.progress;
    if (isSeasonal && Array.isArray(state?.episodes)) {
      return state.episodes.reduce((last, episode) => Number(episode.season) === seasonNumber && Number.isInteger(episode.number) ? Math.max(last, episode.number) : last, 0);
    }
    return state?.progress;
  };
  const previous = ev?.sync_before || ev?.undo_before;
  const after = ev?.sync_after;
  // A default snapshot saved after a failed verification is not an observed reset.
  if (!isDone && ["failed", "pending", "review", "superseded"].includes(timelineOutcomeBucket(ev)) && (!after || (after.exists !== true && after.watch_state_complete !== true))) {
    const oldProgress = progress(previous);
    return [{ prop: isReadingEvent(ev) ? "chapter" : "episode", oldVal: Number.isInteger(oldProgress) ? String(oldProgress) : t("diff_unknown", "unknown"), newVal: t("diff_unknown", "unknown") }];
  }
  if ((ev?.sync_before || ev?.undo_before) && ev?.sync_after) {
    const before = ev.sync_before || ev.undo_before;
    const labelStatus = value => {
      const normalized = String(value || "").toLowerCase();
      if (["current", "watching", "reading"].includes(normalized)) return isReadingEvent(ev) ? t("diff_reading", "Reading") : t("diff_watching", "Watching");
      if (normalized === "completed") return t("status_completed", "Completed");
      if (["paused", "hold", "on_hold"].includes(normalized)) return t("status_paused", "Paused");
      if (normalized === "dropped") return t("status_dropped", "Dropped");
      if (["planning", "plantowatch", "plan_to_watch", "plan_to_read"].includes(normalized)) return t("status_planning", "Planning");
      if (normalized === "repeating") return t("diff_repeating", "Repeating");
      return value;
    };
    const diffs = [];
    if (after.status && before.status !== after.status) {
      diffs.push({ prop: "status", oldVal: before.status ? labelStatus(before.status) : t("diff_not_on_list", "Not on list"), newVal: labelStatus(after.status) });
    }
    const beforeProgress = progress(before);
    const afterProgress = progress(after);
    if (Number.isInteger(beforeProgress) && Number.isInteger(afterProgress) && beforeProgress !== afterProgress) {
      diffs.push({ prop: isReadingEvent(ev) ? "chapter" : "episode", oldVal: String(beforeProgress), newVal: String(afterProgress) });
    }
    const beforeVolumes = before.volumes ?? (before.exists === true ? 0 : null);
    if (isReadingEvent(ev) && Number.isInteger(beforeVolumes) && Number.isInteger(after.volumes) && beforeVolumes !== after.volumes) {
      diffs.push({ prop: "volume", oldVal: String(beforeVolumes), newVal: String(after.volumes) });
    }
    for (const field of ["started_at", "finished_at"]) {
      const oldVal = before[field] || "null";
      const newVal = after[field] || "null";
      if (oldVal !== newVal) diffs.push({ prop: field, oldVal, newVal });
    }
    if ((before.repeats || 0) !== (after.repeats || 0)) {
      diffs.push({ prop: "repeats", oldVal: String(before.repeats || 0), newVal: String(after.repeats || 0) });
    }
    if (!!before.rewatching !== !!after.rewatching) {
      diffs.push({ prop: "rewatching", oldVal: String(!!before.rewatching), newVal: String(!!after.rewatching) });
    }
    if (after.score != null && !(before.exists === false && Number(after.score) === 0 && before.score == null) && before.score !== after.score) {
      diffs.push({ prop: "rating", oldVal: before.score == null ? t("diff_unknown", "unknown") : String(before.score), newVal: String(after.score) });
    }
    if (after.private != null && before.private !== after.private) {
      diffs.push({ prop: "private", oldVal: before.private == null ? t("diff_unknown", "unknown") : String(before.private), newVal: String(after.private) });
    }
    return diffs;
  }
  if (ev && ev.raw_payload) {
    try {
      const parsed = JSON.parse(ev.raw_payload);
      if (Array.isArray(parsed._sync_diff) && parsed._sync_diff.length > 0) {
        return parsed._sync_diff;
      }
    } catch (e) {}
  }

  if (ev && isReadingEvent(ev)) {
    const curCh = ev.progress_chapter != null ? ev.progress_chapter : (ev.episode || 1);
    const diffs = [
      { prop: "chapter", oldVal: Number.isInteger(ev.previous_progress) ? String(ev.previous_progress) : t("diff_unknown", "unknown"), newVal: String(curCh) }
    ];
    if (ev.progress_volume != null) {
      diffs.push({ prop: "volume", oldVal: "null", newVal: String(ev.progress_volume) });
    }
    return diffs;
  }

  const curEp = ev.episode || 1;
  let maxPriorEp = 0;
  let hasPriorEvent = false;

  if (Array.isArray(cachedEvents)) {
    for (const other of cachedEvents) {
      if (!other || other.id === ev.id) continue;
      const sameSeries = (ev.series_guid && other.series_guid && other.series_guid === ev.series_guid) ||
                         (ev.target_media_id && other.target_media_id && other.target_media_id === ev.target_media_id) ||
                         (ev.series_title && other.series_title && ev.series_title.toLowerCase() === other.series_title.toLowerCase());
      const sameUser = !ev.user_id || !other.user_id || ev.user_id === other.user_id;
      const sameSeason = !isSeasonal || Number(other.season_number ?? other.season) === seasonNumber;
      const sameTracker = !ev.tracker || !other.tracker || timelineTrackerKey(ev.tracker) === timelineTrackerKey(other.tracker);
      if (sameSeries && sameUser && sameSeason && sameTracker && typeof other.episode === "number" && other.episode < curEp) {
        hasPriorEvent = true;
        if (other.episode > maxPriorEp) {
          maxPriorEp = other.episode;
        }
      }
    }
  }

  const diffs = [];
  let prevEp = hasPriorEvent ? (maxPriorEp > 0 ? maxPriorEp : Math.max(0, curEp - 1)) : 0;

  diffs.push({ prop: "episode", oldVal: String(prevEp), newVal: String(curEp) });
  return diffs;
}

function timelineOutcomeBucket(ev) {
  const status = String(ev?.status || "").trim().toLowerCase();
  const outcome = String(ev?.outcome || "").trim().toLowerCase();
  const value = status || outcome;
  if (["completed", "synced"].includes(value) || outcome === "synced") return "synced";
  if (["dead", "failed", "review_rejected", "rejected"].includes(value) || ["failed", "rejected"].includes(outcome)) return "failed";
  if (["review", "needs_review", "pending_review", "not_found", "not found"].includes(value) || ["review", "not_found"].includes(outcome)) return "review";
  if (value === "superseded" || outcome === "superseded") return "superseded";
  if (value === "undone" || outcome === "undone") return "undone";
  if (value === "deleted" || outcome === "deleted") return "deleted";
  if (["simulated", "dry_run"].includes(value) || outcome === "simulated") return "simulated";
  // Queued and processing items are still in flight.
  return "pending";
}

function timelineOutcomeLabel(bucket) {
  if (bucket === "synced") return t("status_synced", "Synced");
  if (bucket === "failed") return t("status_failed", "Failed");
  if (bucket === "review") return t("outcome_review", "Needs Review");
  if (bucket === "deleted") return t("outcome_deleted", "Deleted");
  if (bucket === "undone") return t("outcome_undone", "Undone");
  if (bucket === "superseded") return t("timeline_superseded", "Superseded");
  if (bucket === "simulated") return t("timeline_simulated", "Simulated (no tracker write)");
  return t("outcome_pending", "In Flight");
}

function timelineSkipReason(event) {
  const remote = event.sync_after;
  if (isReadingEvent(event) && remote?.exists && Number(remote.progress) > Number(event.episode || 0)) {
    return t('timeline_reading_ahead', 'The tracker has chapter {chapter}; this event requested chapter {requested}. To start a new reading cycle, choose Rereading in Library → Edit.', {
      chapter: remote.progress, requested: event.episode
    });
  }
  return event.last_error || '';
}

function preferTimelineTrackerEvent(previous, candidate) {
  if (!previous) return candidate;
  const previousBucket = timelineOutcomeBucket(previous);
  const candidateBucket = timelineOutcomeBucket(candidate);
  if (previousBucket === "superseded" && candidateBucket !== "superseded") return candidate;
  if (candidateBucket === "superseded" && previousBucket !== "superseded") return previous;
  const previousTarget = previous.target_media_id || "unmapped";
  const candidateTarget = candidate.target_media_id || "unmapped";
  const equivalentTarget = previousTarget === candidateTarget || previousTarget === "unmapped" || candidateTarget === "unmapped";
  if (equivalentTarget && previousBucket === "synced" && candidateBucket !== "synced") return previous;
  if (equivalentTarget && candidateBucket === "synced" && previousBucket !== "synced") return candidate;
  const previousTime = Date.parse(previous.updated_at || previous.created_at || "") || 0;
  const candidateTime = Date.parse(candidate.updated_at || candidate.created_at || "") || 0;
  return candidateTime > previousTime ? candidate : previous;
}

function timelineTrackerKey(tracker) {
  const key = String(tracker || "tracker").toLowerCase();
  return key === "myanimelist" ? "mal" : key;
}

function getTrackerURL(tracker, targetId, isManga, title, mediaType) {
  mediaType = String(mediaType || "").replace(/^(rate|edit|plan)_/, "");
  const trk = (tracker || "").toLowerCase();
  let prefix = "";
  let rawId = targetId || "";
  if (rawId === "unmapped") rawId = "";
  if (rawId.includes(":")) {
    const parts = targetId.split(":");
    prefix = parts[0].toLowerCase();
    rawId = parts.slice(1).join(":");
  }

  if (trk === "trakt") {
    const kind = mediaType === "movie" ? "movies" : "shows";
    if (prefix === "trakt" && rawId && !isNaN(rawId)) return `https://trakt.tv/${kind}/${rawId}`;
    if (title) return `https://trakt.tv/search/${kind}?query=${encodeURIComponent(title)}`;
    return "https://trakt.tv";
  }
  if (trk === "simkl") {
    if (prefix === "simkl" && rawId && !isNaN(rawId)) {
      if (mediaType === "movie") return `https://simkl.com/movies/${rawId}`;
      if (mediaType === "anime") return `https://simkl.com/anime/${rawId}`;
      return `https://simkl.com/tv/${rawId}`;
    }
    if (title) return `https://simkl.com/search?q=${encodeURIComponent(title)}`;
    return `https://simkl.com/anime/${rawId}`;
  }
  if (trk === "anilist") {
    if (prefix === "anilist" || prefix === "") return `https://anilist.co/${isManga ? "manga" : "anime"}/${rawId}`;
    if (title) return `https://anilist.co/search/${isManga ? "manga" : "anime"}?search=${encodeURIComponent(title)}`;
    return `https://anilist.co/${isManga ? "manga" : "anime"}`;
  }
  if (trk === "mal" || trk === "myanimelist") {
    if (prefix === "mal" || prefix === "") return `https://myanimelist.net/${isManga ? "manga" : "anime"}/${rawId}`;
    if (title) return `https://myanimelist.net/anime.php?q=${encodeURIComponent(title)}`;
    return `https://myanimelist.net/${isManga ? "manga" : "anime"}`;
  }

  if (prefix === "tvdb") return `https://thetvdb.com/dereferrer/series/${rawId}`;
  if (prefix === "tmdb") return `https://www.themoviedb.org/tv/${rawId}`;
  if (prefix === "imdb") return `https://www.imdb.com/title/${rawId}`;
  const desc = typeof getProviderDescriptor === "function" ? getProviderDescriptor(trk) : null;
  if (desc && desc.website_url) return desc.website_url;
  return "";
}

async function loadTimeline(preserveLoaded = false) {
  if (!preserveLoaded) await fetchLatestEvents();
  const stream = document.getElementById("timeline-stream");
  if (!stream) return;

  const chk = document.getElementById("chk-group-timeline");
  if (chk) chk.checked = groupTimelineMultiTrackers;

  const items = [];

  // Populate from live database events
  if (cachedEvents && cachedEvents.length > 0) {
    if (groupTimelineMultiTrackers) {
      // Group by series + episode/chapter
      const groupedMap = new Map();
      cachedEvents.forEach((ev, idx) => {
        const isManga = isReadingEvent(ev);
        const seasonValue = ev.season_number ?? ev.season;
        const seasonNum = seasonValue == null || !Number.isFinite(Number(seasonValue)) ? 1 : Number(seasonValue);
        const displayTitle = ev.media_title || ev.series_title;
        const rawTitle = (displayTitle && displayTitle.trim() && displayTitle !== "Anime Episode")
          ? displayTitle.trim()
          : (ev.series_guid && !ev.series_guid.match(/^[0-9]+$/) ? ev.series_guid.trim() : "");
        const seriesId = rawTitle ? rawTitle.toLowerCase() : (ev.series_guid || ('series-' + (ev.id || idx)));
        const userScope = ev.username || ev.user || (ev.user_id && !ev.user_id.includes("-") ? ev.user_id : (window.currentUser?.username || "admin"));
        const ratingGroup = String(ev.media_type || "").startsWith("rate_") ? `_rating_${ev.rating_group || ev.id || idx}` : "";
        const isApiOcc = !isManga && String(ev.rating_group || "").startsWith("api-video-v1:occ:");
        const workKey = `${ev.user_id || userScope}_${ev.reading_work_key || seriesId}_${Number(ev.year || 0)}_${isManga && ev.media_type === 'novel' ? 'novel' : isManga ? 'manga' : 'anime'}_${isApiOcc ? '' : (ev.video_format || '')}_s${seasonNum}${ratingGroup}`;
        const eventProgress = ev.progress_chapter != null ? ev.progress_chapter : (ev.episode ?? 1);
        const outcomeBucket = timelineOutcomeBucket(ev);
        const requestId = String(ev.request_id || "").trim();
        let groupKey = requestId
          ? `req_${ev.user_id || userScope}_${requestId}_${outcomeBucket}`
          : `${workKey}_${eventProgress}_${outcomeBucket}`;
        if (!requestId && isApiOcc) {
          groupKey += `_occurrence_${ev.rating_group}`;
        }
        const eventMs = Date.parse(ev.created_at || "");
        if (!requestId && isManga && Number.isFinite(eventMs)) {
          const nearby = [...groupedMap.entries()].find(([, group]) => group.workKey === workKey &&
            group.eventProgress === eventProgress && group.outcomeBucket === outcomeBucket &&
            (!ev.reading_epoch || !group.readingEpoch || group.readingEpoch === ev.reading_epoch) &&
            eventMs >= group.firstEventMs - 10 * 60 * 1000 && eventMs <= group.lastEventMs + 10 * 60 * 1000);
          groupKey = nearby ? nearby[0] : `${workKey}_${eventProgress}_${outcomeBucket}_batch_${ev.id || idx}`;
        }

        const isDead = outcomeBucket === "failed";
        const isDone = outcomeBucket === "synced";
        const isReview = outcomeBucket === "review";
        const isSimulated = outcomeBucket === "simulated";
        const trackerName = (ev.tracker || "TRACKER").toUpperCase();
        const targetId = ev.target_media_id || "unmapped";
        const trackerUrl = getTrackerURL(ev.tracker, targetId, isManga, rawTitle, ev.tracker === "trakt" && ev.video_format === "movie" ? "movie" : ev.media_type);

        let posterUrl = "";
        const cleanTargetId = targetId.replace(/^[a-z]+:/i, "");
        if (ev.image_url && (/^https?:\/\//i.test(ev.image_url) || /^\/api\/v1\/poster\//i.test(ev.image_url))) {
          posterUrl = ev.image_url;
          if (posterUrl.includes("img.anili.st/media/")) {
            posterUrl = posterUrl.replace("https://img.anili.st/media/", "/api/v1/poster/anilist/");
          }
        }
        if (!isManga && !posterUrl && ev.tracker === "anilist" && targetId && targetId !== "unmapped" && !targetId.startsWith("tvdb:")) {
          posterUrl = `/api/v1/poster/anilist/${cleanTargetId}`;
        } else if (!isManga && !posterUrl && (ev.tracker === "mal" || ev.tracker === "myanimelist") && targetId && targetId !== "unmapped" && !targetId.startsWith("tvdb:")) {
          posterUrl = `/api/v1/poster/mal/${cleanTargetId}`;
        } else if (!isManga && !posterUrl && targetId && targetId.startsWith("tvdb:")) {
          posterUrl = `/api/v1/poster/tvdb/${cleanTargetId}${rawTitle ? `?title=${encodeURIComponent(rawTitle)}` : ""}`;
        } else if (!isManga && !posterUrl && rawTitle) {
          posterUrl = `/api/v1/poster/tvdb/0?title=${encodeURIComponent(rawTitle)}`;
        }
        const trackerObj = {
          tracker: ev.tracker || "tracker",
          trackerName: trackerName,
          trackerUrl: trackerUrl,
          targetId: targetId,
          status: ev.status
        };

        if (!groupedMap.has(groupKey)) {
          groupedMap.set(groupKey, {
            id: ev.id,
            workKey,
            eventProgress,
            outcomeBucket,
            readingEpoch: ev.reading_epoch || "",
            firstEventMs: eventMs,
            lastEventMs: eventMs,
            latestByTracker: new Map([[timelineTrackerKey(ev.tracker), ev]]),
            allIds: [ev.id],
            userId: userScope,
            isManga: isManga,
            mediaType: ev.media_type,
            videoFormat: ev.video_format,
            server: ev.server,
            chapter: ev.progress_chapter,
            volume: ev.progress_volume,
            title: rawTitle || (ev.target_media_id ? `${isManga ? 'Manga' : 'Anime'} (${ev.target_media_id})` : (isManga ? "Manga Chapter" : "Anime Episode")),
            image: ev.reading_work_key ? ev.image_url || "" : posterUrl || "",
            episode: ev.episode || 1,
            seasonNumber: seasonNum,
            trackers: [trackerObj],
            allCompleted: isDone,
            hasFailed: isDead,
            needsReview: isReview,
            hasSimulated: isSimulated,
            outcomeBuckets: new Set([outcomeBucket]),
            reviewOnly: !!ev.review_only,
            lastError: ev.last_error || "",
            retryCount: ev.retry_count || 0,
            maxRetries: ev.max_retries || 0,
            nextRetryAt: ev.next_retry_at || "",
            created_at: ev.created_at,
            diffs: buildScrobbleDiffs(ev, isDone)
          });
        } else {
          const g = groupedMap.get(groupKey);
          if (Number.isFinite(eventMs)) {
            g.firstEventMs = Math.min(g.firstEventMs, eventMs);
            g.lastEventMs = Math.max(g.lastEventMs, eventMs);
          }
          if (ev.id && !g.allIds.includes(ev.id)) {
            g.allIds.push(ev.id);
          }
          if (ev.tracker && !g.trackers.some(t => t.tracker === ev.tracker)) {
            g.trackers.push(trackerObj);
          }
          if (isManga) {
            const trackerKey = timelineTrackerKey(ev.tracker);
            const old = g.latestByTracker.get(trackerKey);
            if (!old || Number(ev.episode || 0) > Number(old.episode || 0) || (ev.episode === old.episode && Date.parse(ev.updated_at || ev.created_at) > Date.parse(old.updated_at || old.created_at))) g.latestByTracker.set(trackerKey, ev);
            if (Number(ev.episode || 0) > Number(g.episode || 0)) {
              g.episode = ev.episode;
              g.chapter = ev.progress_chapter;
              g.volume = ev.progress_volume;
            }
          } else {
            const trackerKey = timelineTrackerKey(ev.tracker);
            g.latestByTracker.set(trackerKey, preferTimelineTrackerEvent(g.latestByTracker.get(trackerKey), ev));
          }
          if (ev.reading_work_key) posterUrl = ev.image_url || "";
          if (posterUrl && (!g.image || ev.tracker === "anilist")) {
            g.image = posterUrl;
          }
          if (rawTitle && (!g.title || g.title === "Anime Episode" || g.title.startsWith("Anime (") || g.title.startsWith("Manga ("))) {
            g.title = rawTitle;
          }
          if (!isDone) g.allCompleted = false;
          if (isDead) g.hasFailed = true;
          if (isReview) g.needsReview = true;
          if (isSimulated) g.hasSimulated = true;
          if (ev.last_error) {
            g.lastError = ev.last_error;
            g.retryCount = ev.retry_count || 0;
            g.maxRetries = ev.max_retries || 0;
            g.nextRetryAt = ev.next_retry_at || "";
          }
          g.outcomeBuckets.add(outcomeBucket);
          if (!ev.review_only) g.reviewOnly = false;
        }
      });

      groupedMap.forEach((g) => {
        const latest = [...g.latestByTracker.entries()];
        g.allIds = latest.map(([, event]) => event.id).filter(Boolean);
        const allowPosterFallback = !g.isManga;
        const outcomes = latest.map(([, event]) => timelineOutcomeBucket(event));
        g.allCompleted = outcomes.length > 0 && outcomes.every(status => status === "synced");
        g.hasFailed = outcomes.includes("failed");
        g.canRetry = latest.some(([, event]) => ["dead", "failed"].includes(String(event.status || "").toLowerCase()));
        g.canUndo = latest.some(([, event]) => event.status === "completed" && event.can_undo);
        g.undoBlocked = !g.canUndo && latest.some(([, event]) => event.status === "completed" && event.undo_blocked);
        g.canResync = latest.length > 0 && latest.every(([, event]) => event.status === "undone" && !/^(edit|rate)_/.test(String(event.media_type || "")));
        g.needsReview = outcomes.includes("review");
        g.hasSimulated = outcomes.includes("simulated");
        g.outcomeBuckets = new Set(outcomes);
        g.reviewOnly = latest.every(([, event]) => !!event.review_only);
        const relevantError = latest.map(([, event]) => event).find(event =>
          ["failed", "review", "pending"].includes(timelineOutcomeBucket(event)) && event.last_error);
        g.lastError = relevantError?.last_error || "";
        g.retryCount = relevantError?.retry_count || 0;
        g.maxRetries = relevantError?.max_retries || 0;
        g.nextRetryAt = relevantError?.next_retry_at || "";
        g.trackers = latest.map(([tracker, event]) => ({
          tracker,
          trackerName: String(event.tracker || tracker).toUpperCase(),
          trackerUrl: getTrackerURL(tracker, event.target_media_id || "unmapped", g.isManga, g.title, tracker === "trakt" && event.video_format === "movie" ? "movie" : g.mediaType),
          targetId: event.target_media_id || "unmapped",
          status: event.status
        }));
        if (latest.length > 0) {
          const ordered = latest.map(([, event]) => event).sort((a, b) => {
            const statusChange = event => event?.sync_after?.status && event?.undo_before?.status !== event.sync_after.status;
            if (!!statusChange(a) !== !!statusChange(b)) return statusChange(a) ? -1 : 1;
            const priority = event => event.tracker === "anilist" ? 0 : (event.tracker === "myanimelist" || event.tracker === "mal" ? 1 : 2);
            return priority(a) - priority(b);
          });
          const merged = new Map();
          for (const event of ordered) {
            for (const row of buildScrobbleDiffs(event, timelineOutcomeBucket(event) === "synced")) {
              if (!merged.has(row.prop)) merged.set(row.prop, []);
              merged.get(row.prop).push({ ...row, tracker: String(event.tracker || "").toUpperCase() });
            }
          }
          const rows = [];
          for (const entries of merged.values()) {
            const groups = new Map();
            for (const entry of entries) {
              const key = JSON.stringify([entry.oldVal, entry.newVal]);
              if (!groups.has(key)) groups.set(key, []);
              groups.get(key).push(entry);
            }
            for (const group of groups.values()) {
              const { tracker, ...row } = group[0];
              if (latest.length > 1 && group.length !== latest.length) row.tracker = group.map(entry => entry.tracker).join(", ");
              rows.push(row);
            }
          }
          g.diffs = rows;
        }
        // Resolve best poster for the group: prioritize AniList if available
        const aniTracker = g.trackers.find(t => t.tracker === "anilist" && t.targetId && t.targetId !== "unmapped" && !t.targetId.startsWith("tvdb:"));
        if (allowPosterFallback && !g.image && aniTracker) {
          const cid = aniTracker.targetId.replace(/^[a-z]+:/i, "");
          g.image = `/api/v1/poster/anilist/${cid}`;
        } else if (allowPosterFallback && !g.image) {
          const malTracker = g.trackers.find(t => (t.tracker === "mal" || t.tracker === "myanimelist") && t.targetId && t.targetId !== "unmapped" && !t.targetId.startsWith("tvdb:"));
          if (malTracker) {
            const cid = malTracker.targetId.replace(/^[a-z]+:/i, "");
            g.image = `/api/v1/poster/mal/${cid}`;
          }
        }
        if (allowPosterFallback && !g.image) {
          const tvdbTracker = g.trackers.find(t => t.targetId && t.targetId.startsWith("tvdb:"));
          if (tvdbTracker) {
            const cid = tvdbTracker.targetId.replace("tvdb:", "");
            g.image = `/api/v1/poster/tvdb/${cid}${g.title ? `?title=${encodeURIComponent(g.title)}` : ""}`;
          }
        }
        if (allowPosterFallback && !g.image && g.title) {
          g.image = `/api/v1/poster/tvdb/0?title=${encodeURIComponent(g.title)}`;
        }

        const filterStatuses = g.allCompleted
          ? ["synced"]
          : Array.from(g.outcomeBuckets).filter(status => g.isManga || status !== "synced");
        const statusType = g.allCompleted ? "synced" : (g.hasFailed ? "failed" : (g.needsReview ? "review" : (g.outcomeBuckets.has("pending") ? "pending" : (g.outcomeBuckets.has("undone") ? "undone" : (g.outcomeBuckets.has("deleted") ? "deleted" : (g.hasSimulated ? "simulated" : "superseded"))))));
        let statusLabel = filterStatuses.length > 1
          ? filterStatuses.map(timelineOutcomeLabel).join(" · ")
          : timelineOutcomeLabel(statusType);
        if (!g.allCompleted && outcomes.includes("synced")) statusLabel = [...new Set(outcomes)].map(timelineOutcomeLabel).join(" · ");
        if (latest.length && latest.every(([, event]) => event.sync_result === "already_current")) statusLabel = t("timeline_already_current");
        if (statusType === "pending" && !outcomes.includes("synced")) {
          const waitingTrackers = latest.filter(([, event]) => timelineOutcomeBucket(event) === "pending")
            .map(([tracker]) => tracker.toUpperCase());
          if (waitingTrackers.length > 0) statusLabel = `In Flight: ${waitingTrackers.join(", ")}`;
        }
        
        const trackerBadgesHtml = g.trackers.map(t => {
          const trkKey = String(t.tracker || "").toLowerCase();
          let badgeClass = "badge-provider";
          let icon = `<span style="font-size: 0.7rem; opacity: 0.85;">◆</span>`;
          if (trkKey === "anilist") {
            badgeClass = "badge-anilist";
            icon = Icons.anilist;
          } else if (trkKey === "mal" || trkKey === "myanimelist") {
            badgeClass = "badge-mal";
            icon = Icons.mal;
          } else if (trkKey === "simkl") {
            badgeClass = "badge-simkl";
            icon = Icons.simkl || "";
          } else if (trkKey === "trakt") {
            badgeClass = "badge-trakt";
            icon = Icons.trakt || "";
          }
          const resolvedName = (typeof getProviderDescriptor === "function" && getProviderDescriptor(trkKey)?.display_name)
            ? getProviderDescriptor(trkKey).display_name.toUpperCase()
            : t.trackerName;
          if (!t.targetId || t.targetId === "unmapped" || t.targetId.endsWith(":unmapped") || !t.trackerUrl) {
            return `<span class="${badgeClass}" title="Catalog match pending">${icon} <span>${escapeHtml(resolvedName)}</span></span>`;
          }
          return `<a href="${escapeHtml(t.trackerUrl)}" target="_blank" rel="noopener noreferrer" class="${badgeClass}">${icon} <span>${escapeHtml(resolvedName)}</span> ↗</a>`;
        }).join(" ");

        const mappingBadgesHtml = g.trackers.filter(t => t.targetId && t.targetId !== "unmapped" && !t.targetId.endsWith(":unmapped")).map(t => {
          const displayTag = t.targetId.includes(":") ? t.targetId : `${t.tracker}:${t.targetId}`;
          const mappingURL = t.trackerUrl || getTrackerURL(t.tracker, t.targetId, g.isManga, g.title, g.mediaType);
          if (!mappingURL) {
            return `<span class="badge-mapping"># ${escapeHtml(displayTag)}</span>`;
          }
          return `<a class="badge-mapping" href="${escapeHtml(mappingURL)}" target="_blank" rel="noopener noreferrer" title="Open ${escapeHtml(displayTag)} in ${escapeHtml(t.tracker)}"># ${escapeHtml(displayTag)}</a>`;
        }).join(" ");

        const isManga = g.isManga;
        const formatLabel = g.mediaType?.startsWith("rate_") ? t("timeline_rating", "RATING") : g.mediaType?.startsWith("plan_") ? (isManga ? t("timeline_plan_read", "PLAN TO READ") : t("timeline_plan_watch", "PLAN TO WATCH")) : isManga
          ? t("timeline_chapter", "CHAPTER {number}", { number: g.chapter ?? g.episode }) + (g.volume ? ` (Vol. ${g.volume})` : "")
          : g.mediaType === "anime" && g.videoFormat === "movie" ? t("timeline_movie", "MOVIE") : t("timeline_episode", "EPISODE {number}", { number: ["show", "series", "edit_show"].includes(g.mediaType) ? `S${g.seasonNumber}E${g.episode}` : g.episode });
        let seasonLabel = "ANIME";
        if (isManga) seasonLabel = g.mediaType === "novel" ? t("media_type_novel", "Novel").toUpperCase() : "MANGA";
        else if (["show", "series", "rate_show"].includes(g.mediaType)) seasonLabel = t("timeline_series", "SERIES");
        else if (["movie", "rate_movie"].includes(g.mediaType)) seasonLabel = t("timeline_movie", "MOVIE");
        const stateLabel = g.allCompleted && latest.some(([, event]) => String(event.sync_after?.status).toUpperCase() === "COMPLETED") && !/^(rate|plan)_/.test(g.mediaType) ? t("status_completed", "Completed") : g.mediaType?.startsWith("rate_") && g.allCompleted ? t("timeline_rated", "RATED") : g.mediaType?.startsWith("plan_") && g.allCompleted ? t("timeline_planned", "PLANNED") : statusType === "deleted" ? t("outcome_deleted", "DELETED") : statusType === "undone" ? t("outcome_undone", "UNDONE") : statusType === "superseded" ? t("timeline_superseded", "SUPERSEDED") : g.hasSimulated && !g.hasFailed && !g.needsReview && !g.allCompleted
          ? t("timeline_dry_run", "DRY RUN")
          : (isManga ? (g.allCompleted ? t("timeline_read", "READ") : t("timeline_syncing", "SCROBBLING")) : (g.allCompleted ? t("timeline_watched", "WATCHED") : t("timeline_syncing", "SCROBBLING")));

        items.push({
          id: g.allIds.join(","),
          ids: g.allIds,
          userId: g.userId,
          title: g.title,
          image: g.image,
          status: statusType,
          canRetry: g.canRetry,
          canUndo: g.canUndo,
          undoBlocked: g.undoBlocked,
          canResync: g.canResync,
          filterStatuses,
          statusText: statusLabel,
          reviewOnly: g.reviewOnly,
          lastError: g.lastError,
          skippedNotes: latest
            .filter(([, event]) => timelineOutcomeBucket(event) === 'superseded' && event.last_error)
            .map(([tracker, event]) => ({ tracker, reason: timelineSkipReason(event) })),
          retryCount: g.retryCount,
          maxRetries: g.maxRetries,
          nextRetryAt: g.nextRetryAt,
          date: formatAge(g.created_at),
          season: seasonLabel,
          source: g.mediaType?.startsWith("rate_") ? (g.server || "Dango Library") : g.mediaType?.startsWith("plan_") ? (g.server || "Dango Watchlist") : g.mediaType?.startsWith("edit_") ? "Dango Library" : (isManga ? "Reader API" : (g.server || "Plex")),
          format: formatLabel,
          state: stateLabel,
          trackerBadgesHtml: trackerBadgesHtml,
          mappingBadgesHtml: mappingBadgesHtml,
          diffs: g.diffs
        });
      });
    } else {
      cachedEvents.forEach((ev, idx) => {
        const isManga = isReadingEvent(ev);
        const statusType = timelineOutcomeBucket(ev);
        const isDead = statusType === "failed";
        const isDone = statusType === "synced";
        const isReview = statusType === "review";
        const isSimulated = statusType === "simulated";
        const statusLabel = ev.sync_result === "already_current" ? t("timeline_already_current") : timelineOutcomeLabel(statusType);
        const trackerName = (ev.tracker || "TRACKER").toUpperCase();
        const targetId = ev.target_media_id || "unmapped";
        const trackerUrl = getTrackerURL(ev.tracker, targetId, isManga, ev.series_title, ev.tracker === "trakt" && ev.video_format === "movie" ? "movie" : ev.media_type);

        let posterUrl = "";
        const cleanTargetId = targetId.replace(/^[a-z]+:/i, "");
        if (ev.image_url && (/^https?:\/\//i.test(ev.image_url) || /^\/api\/v1\/poster\//i.test(ev.image_url))) {
          posterUrl = ev.image_url;
          if (posterUrl.includes("img.anili.st/media/")) {
            posterUrl = posterUrl.replace("https://img.anili.st/media/", "/api/v1/poster/anilist/");
          }
        }
        if (!isManga && !posterUrl && ev.tracker === "anilist" && targetId && targetId !== "unmapped" && !targetId.startsWith("tvdb:")) {
          posterUrl = `/api/v1/poster/anilist/${cleanTargetId}`;
        } else if (!isManga && !posterUrl && (ev.tracker === "mal" || ev.tracker === "myanimelist") && targetId && targetId !== "unmapped" && !targetId.startsWith("tvdb:")) {
          const relatedAni = cachedEvents.find(e => e.tracker === "anilist" && e.target_media_id && e.target_media_id !== "unmapped" && !e.target_media_id.startsWith("tvdb:") && (e.series_title === ev.series_title || (e.series_guid && e.series_guid === ev.series_guid)));
          if (relatedAni) {
            posterUrl = `/api/v1/poster/anilist/${relatedAni.target_media_id.replace(/^[a-z]+:/i, "")}`;
          } else {
            posterUrl = `/api/v1/poster/mal/${cleanTargetId}`;
          }
        } else if (!isManga && !posterUrl && targetId && targetId.startsWith("tvdb:")) {
          posterUrl = `/api/v1/poster/tvdb/${cleanTargetId}${ev.series_title ? `?title=${encodeURIComponent(ev.series_title)}` : ""}`;
        } else if (!isManga && !posterUrl && ev.series_title) {
          posterUrl = `/api/v1/poster/tvdb/0?title=${encodeURIComponent(ev.series_title)}`;
        }
        const trkKey = String(ev.tracker || "").toLowerCase();
        let badgeClass = "badge-provider";
        let icon = `<span style="font-size: 0.7rem; opacity: 0.85;">◆</span>`;
        if (trkKey === "anilist") {
          badgeClass = "badge-anilist";
          icon = Icons.anilist;
        } else if (trkKey === "mal" || trkKey === "myanimelist") {
          badgeClass = "badge-mal";
          icon = Icons.mal;
        } else if (trkKey === "simkl") {
          badgeClass = "badge-simkl";
          icon = Icons.simkl;
        } else if (trkKey === "trakt") {
          badgeClass = "badge-trakt";
          icon = Icons.trakt;
        }
        const resolvedTrackerName = (typeof getProviderDescriptor === "function" && getProviderDescriptor(trkKey)?.display_name)
          ? getProviderDescriptor(trkKey).display_name.toUpperCase()
          : trackerName;
        const hasTarget = targetId !== "unmapped" && !targetId.endsWith(":unmapped");
        const trackerBadgesHtml = (hasTarget && trackerUrl)
          ? `<a href="${escapeHtml(trackerUrl)}" target="_blank" rel="noopener noreferrer" class="${badgeClass}">${icon} <span>${escapeHtml(resolvedTrackerName)}</span> ↗</a>`
          : `<span class="${badgeClass}" title="Catalog match pending">${icon} <span>${escapeHtml(resolvedTrackerName)}</span></span>`;
        const mappingBadgesHtml = hasTarget
          ? (trackerUrl
            ? `<a class="badge-mapping" href="${escapeHtml(trackerUrl)}" target="_blank" rel="noopener noreferrer" title="Open ${escapeHtml(ev.tracker)} mapping"># ${escapeHtml(targetId)}</a>`
            : `<span class="badge-mapping"># ${escapeHtml(targetId)}</span>`)
          : "";

        const formatLabel = String(ev.media_type || "").startsWith("rate_") ? t("timeline_rating", "RATING") : String(ev.media_type || "").startsWith("plan_") ? (isManga ? t("timeline_plan_read", "PLAN TO READ") : t("timeline_plan_watch", "PLAN TO WATCH")) : isManga
          ? t("timeline_chapter", "CHAPTER {number}", { number: ev.progress_chapter ?? (ev.episode || 1) }) + (ev.progress_volume ? ` (Vol. ${ev.progress_volume})` : "")
          : ev.media_type === "anime" && ev.video_format === "movie" ? t("timeline_movie", "MOVIE") : t("timeline_episode", "EPISODE {number}", { number: ["show", "series", "edit_show"].includes(ev.media_type) ? `S${ev.season_number ?? ev.season ?? 1}E${ev.episode || 1}` : ev.episode || 1 });
        let seasonLabel = "ANIME";
        if (isManga) seasonLabel = ev.media_type === "novel" ? t("media_type_novel", "Novel").toUpperCase() : "MANGA";
        else if (["show", "series", "rate_show"].includes(ev.media_type)) seasonLabel = t("timeline_series", "SERIES");
        else if (["movie", "rate_movie"].includes(ev.media_type)) seasonLabel = t("timeline_movie", "MOVIE");
        const stateLabel = isDone && String(ev.sync_after?.status).toUpperCase() === "COMPLETED" && !/^(rate|plan)_/.test(String(ev.media_type || "")) ? t("status_completed", "Completed") : String(ev.media_type || "").startsWith("rate_") && isDone ? t("timeline_rated", "RATED") : String(ev.media_type || "").startsWith("plan_") && isDone ? t("timeline_planned", "PLANNED") : statusType === "deleted" ? t("outcome_deleted", "DELETED") : statusType === "undone" ? t("outcome_undone", "UNDONE") : statusType === "superseded" ? t("timeline_superseded", "SUPERSEDED") : isSimulated ? t("timeline_dry_run", "DRY RUN") : (isManga ? (isDone ? t("timeline_read", "READ") : t("timeline_syncing", "SCROBBLING")) : (isDone ? t("timeline_watched", "WATCHED") : t("timeline_syncing", "SCROBBLING")));

        items.push({
          id: ev.id || `live-${idx}`,
          ids: [ev.id || `live-${idx}`],
          userId: ev.username || ev.user || (ev.user_id === window.currentUser?.id ? window.currentUser.username : ev.user_id) || "admin",
          title: ev.media_title || ev.series_title || (ev.series_guid && !ev.series_guid.match(/^[0-9]+$/) ? ev.series_guid : (isManga ? "Manga Chapter" : "Anime Episode")),
          image: ev.reading_work_key ? ev.image_url || "" : posterUrl || "",
          status: statusType,
          canRetry: ["dead", "failed"].includes(String(ev.status || "").toLowerCase()),
          canUndo: ev.status === "completed" && !!ev.can_undo,
          undoBlocked: ev.status === "completed" && !ev.can_undo && !!ev.undo_blocked,
          canResync: ev.status === "undone" && !/^(edit|rate)_/.test(String(ev.media_type || "")),
          filterStatuses: [statusType],
          statusText: statusLabel,
          reviewOnly: !!ev.review_only,
          lastError: ev.last_error || "",
          skippedNotes: statusType === 'superseded' && ev.last_error
            ? [{ tracker: ev.tracker, reason: timelineSkipReason(ev) }] : [],
          retryCount: ev.retry_count || 0,
          maxRetries: ev.max_retries || 0,
          nextRetryAt: ev.next_retry_at || "",
          date: formatAge(ev.created_at),
          season: seasonLabel,
          source: String(ev.media_type || "").startsWith("rate_") ? (ev.server || "Dango Library") : String(ev.media_type || "").startsWith("plan_") ? (ev.server || "Dango Watchlist") : String(ev.media_type || "").startsWith("edit_") ? "Dango Library" : (isManga ? "Reader API" : (ev.server || "Plex")),
          format: formatLabel,
          state: stateLabel,
          trackerBadgesHtml: trackerBadgesHtml,
          mappingBadgesHtml: mappingBadgesHtml,
          diffs: buildScrobbleDiffs(ev, isDone)
        });
      });
    }
  }

  // Update counters
  let cntSynced = 0, cntFailed = 0, cntReview = 0, cntOthers = 0;
  items.forEach(it => {
    const statuses = it.filterStatuses || [it.status];
    if (statuses.includes("synced")) cntSynced++;
    if (statuses.includes("failed")) cntFailed++;
    if (statuses.includes("review")) cntReview++;
    if (statuses.some(status => !["synced", "failed", "review"].includes(status))) cntOthers++;
  });

  const allEl = document.getElementById("cnt-all");
  if (allEl) allEl.textContent = items.length;
  const syncedEl = document.getElementById("cnt-synced");
  if (syncedEl) syncedEl.textContent = cntSynced;
  const failedEl = document.getElementById("cnt-failed");
  if (failedEl) failedEl.textContent = cntFailed;
  const reviewEl = document.getElementById("cnt-review");
  if (reviewEl) reviewEl.textContent = cntReview;
  const othersEl = document.getElementById("cnt-others");
  if (othersEl) othersEl.textContent = cntOthers;

  const filtered = items.filter(it => {
    if (currentTimelineFilter === "all") return true;
    const statuses = it.filterStatuses || [it.status];
    return currentTimelineFilter === "others"
      ? statuses.some(status => !["synced", "failed", "review"].includes(status))
      : statuses.includes(currentTimelineFilter);
  });

  if (filtered.length === 0) {
    const olderButton = document.getElementById("timeline-load-older");
    if (olderButton) olderButton.style.display = timelineHasMore ? "inline-flex" : "none";
    const hasEvents = items.length > 0;
    stream.innerHTML = `
      <div style="text-align: center; padding: 4rem 1rem; background: var(--bg-surface); border: 1px dashed var(--border-default); border-radius: var(--radius-md); color: var(--text-secondary);">
        <div style="font-size: 1rem; font-weight: 600; color: #fff; margin-bottom: 0.35rem;">${hasEvents ? "No events match this filter" : "No timeline events recorded yet"}</div>
        <div style="font-size: 0.825rem; color: var(--text-muted);">${hasEvents ? "Choose another status or load older events." : "New synchronization and reading events will appear here."}</div>
      </div>
    `;
    return;
  }

  const fragment = document.createDocumentFragment();
  filtered.forEach(item => {
    const card = document.createElement("div");
    card.className = "timeline-card";

    const diffRows = item.diffs.map(d => `
      <div class="diff-row">
        <span class="diff-prop">${escapeHtml(t("diff_" + d.prop, d.prop))}${d.tracker ? ` (${escapeHtml(d.tracker)})` : ""}:</span>
        <span class="diff-old">${escapeHtml(d.oldVal)}</span>
        <span class="diff-arrow">→</span>
        <span class="diff-new">${escapeHtml(d.newVal)}</span>
      </div>
    `).join("");

    const posterThumb = item.image ? `
      <img src="${escapeHtml(item.image)}" style="width: 100%; height: 100%; object-fit: cover;" loading="lazy" onerror="this.style.display='none'; this.nextElementSibling.style.display='flex';">
      <div style="display: none; width: 100%; height: 100%; align-items: center; justify-content: center; opacity: 0.35;">
        <svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.5"><use href="assets/icons.svg#icon-f47e54d3"></use></svg>
      </div>
    ` : `
      <div style="width: 100%; height: 100%; display: flex; align-items: center; justify-content: center; opacity: 0.35;">
        <svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.5"><use href="assets/icons.svg#icon-f47e54d3"></use></svg>
      </div>
    `;

    let badgeUser = item.userId;
    if (!badgeUser || badgeUser === "admin") {
      badgeUser = window.currentUser?.username || "admin";
    }

    const retryNote = item.lastError && (item.status === "pending" || item.status === "failed")
      ? `<div class="timeline-retry-note">${item.status === "pending" ? `${escapeHtml(t("timeline_retry_note", "Attempt {attempt} of {max}", { attempt: Number(item.retryCount) + 1, max: item.maxRetries || "—" }))}${item.nextRetryAt ? ` · ${escapeHtml(t("timeline_scheduled", "Scheduled: {date}", { date: new Date(item.nextRetryAt).toLocaleString() }))}` : ""}. ` : ""}${escapeHtml(String(item.lastError).slice(0, 180))}</div>`
      : "";

    const skippedNotes = (item.skippedNotes || []).map(note =>
      `<div class="timeline-retry-note">${escapeHtml(String(note.tracker || '').toUpperCase())} · ${escapeHtml(t('timeline_not_applied', 'Not applied'))}: ${escapeHtml(note.reason)}</div>`
    ).join('');

    card.innerHTML = `
      <div class="timeline-card-accent ${item.status}"></div>
      <div class="timeline-card-main">
        <div style="width: 52px; height: 74px; border-radius: var(--radius-sm); background: #0f172a; border: 1px solid var(--border-default); display: flex; flex-direction: column; align-items: center; justify-content: center; flex-shrink: 0; text-align: center; overflow: hidden; position: relative;">
          ${posterThumb}
        </div>
        <div class="timeline-info">
          <div class="timeline-title-row">
            <span class="timeline-title">${escapeHtml(item.title)}</span>
            <span class="timeline-status-badge ${item.status}">
              ${item.status === 'synced' ? Icons.check : (item.status === 'failed' ? Icons.cross : Icons.clock)}
              ${item.statusText}
            </span>
          </div>
          <div class="timeline-badges-row">
            ${item.trackerBadgesHtml}
            <span class="${item.source === "Silo" ? "badge-silo" : "badge-plex"}">${item.source === "Plex" ? Icons.plex : item.source === "Silo" ? Icons.silo : ""} ${escapeHtml(item.source || "Plex")}</span>
            <span class="conn-user-pill" style="font-size: 0.7rem; padding: 0.15rem 0.45rem;">@${escapeHtml(badgeUser)}</span>
            ${item.mappingBadgesHtml}
            <span class="timeline-time">${item.date}</span>
          </div>
          <div class="timeline-tags-row">
            <span class="timeline-tag">${item.season}</span>
            <span class="timeline-tag">${item.format}</span>
            <span class="timeline-tag">${item.state}</span>
          </div>
          ${retryNote}${skippedNotes}
          <div class="timeline-toggle-group">
            <button type="button" class="btn-pill-toggle" data-hide-text="${escapeHtml(t("timeline_diff_hide", "Hide changes ({count})", { count: item.diffs.length }))}" data-show-text="${escapeHtml(t("timeline_diff_show", "Show changes ({count})", { count: item.diffs.length }))}" onclick="toggleCardDiff('${item.id}', this)">${escapeHtml(t("timeline_diff_hide", "Hide changes ({count})", { count: item.diffs.length }))}</button>
            <button type="button" class="btn-pill-toggle" title="${escapeHtml(t("timeline_payload_hint", "Inspect the event data and tracker results"))}" onclick="inspectTimelinePayload('${item.id}')">${escapeHtml(t("timeline_payload", "Details"))}</button>
          </div>
        </div>
        <div class="timeline-actions">
          ${item.canRetry ? `<button type="button" class="btn-icon-action" style="color: var(--accent-cyan); border-color: rgba(56, 189, 248, 0.35); padding: 0.35rem 0.5rem; display: inline-flex; align-items: center; justify-content: center;" title="${escapeHtml(t("timeline_retry", "Retry synchronization"))}" aria-label="${escapeHtml(t("timeline_retry", "Retry synchronization"))}" onclick="retryTimelineEvent('${item.id}')">${Icons.refresh}</button>` : ''}
          ${item.canUndo ? `<button type="button" class="btn-icon-action btn-undo" title="${escapeHtml(t("timeline_undo_hint", "Restore the saved previous tracker state"))}" aria-label="${escapeHtml(t("timeline_undo_action", "Undo"))}" onclick="undoTimelineEvent('${item.id}')">${Icons.undo}</button>` : (item.undoBlocked ? `<button type="button" class="btn-icon-action btn-undo is-blocked" disabled title="${escapeHtml(t("timeline_undo_blocked_hint", "Restoration blocked because an earlier synchronization for this title and tracker was restored"))}" aria-label="${escapeHtml(t("timeline_undo_blocked_action", "Undo blocked"))}">${Icons.undo}</button>` : '')}
          ${item.canResync ? `<button type="button" class="btn-pill-toggle" title="${escapeHtml(t("timeline_resync_hint", "Allow this event to synchronize again"))}" onclick="resyncTimelineEvent('${item.id}')">${escapeHtml(t("timeline_resync", "Synchronize again"))}</button>` : ''}
          ${item.reviewOnly || item.status === "deleted" || item.status === "undone" || item.status === "superseded" ? '' : `<button type="button" class="btn-delete-icon" title="${escapeHtml(t("timeline_archive_hint", "Archive this record without changing tracker progress"))}" aria-label="${escapeHtml(t("timeline_archive_hint", "Archive this record without changing tracker progress"))}" onclick="deleteTimelineEvent('${item.id}')">${Icons.trash}</button>`}
        </div>
      </div>
      <div id="diff-${item.id}" class="timeline-diff-viewer">
        <div class="diff-header">
          <span>${escapeHtml(t("timeline_diff_heading", "Changes before and after synchronization"))}</span>
          <label style="display: flex; align-items: center; gap: 0.35rem; cursor: pointer; text-transform: none; font-weight: normal; font-size: 0.72rem; color: #94a3b8;">
            <input type="checkbox" disabled>
            <span>${escapeHtml(t("timeline_unchanged", "Unchanged"))}</span>
          </label>
        </div>
        ${diffRows}
      </div>
    `;
    fragment.appendChild(card);
  });
  stream.replaceChildren(fragment);
  const olderButton = document.getElementById("timeline-load-older");
  if (olderButton) olderButton.style.display = timelineHasMore ? "inline-flex" : "none";
}

async function loadOlderTimeline() {
  if (!timelineHasMore) return;
  await fetchLatestEvents(true);
  await loadTimeline(true);
}

async function deleteTimelineEvent(id) {
  const ids = String(id).split(",").map(s => s.trim()).filter(eventId => eventId && !cachedEvents?.some(event => event.id === eventId && event.review_only));
  if (ids.length === 0) {
    showToast("Resolve this item in Candidate Review Queue", "info");
    return;
  }
  const ok = await showConfirmModal({
    title: "Archive Sync Record",
    message: ids.length > 1
      ? `Remove these ${ids.length} records from the active queue? They will remain under Deleted in Sync Timeline. Tracker progress will not change.`
      : `Remove this record from the active queue? It will remain under Deleted in Sync Timeline. Tracker progress will not change.`,
    confirmText: "Archive Record",
    cancelText: "Cancel",
    isDanger: true
  });
  if (!ok) return;
  try {
    for (const singleId of ids) {
      const res = await fetch(`/api/v1/events/${singleId}`, { method: "DELETE" });
      if (!res.ok) throw new Error((await res.json()).error || "Failed to archive record " + singleId);
      cachedEvents = cachedEvents.filter(e => e.id !== singleId);
    }
    showToast("Record moved to Deleted history; tracker progress unchanged", "success");
    loadTimeline();
  } catch (err) {
    showToast("Error deleting record: " + err.message, "error");
  }
}

async function undoTimelineEvent(id) {
  const requested = [...new Set(String(id).split(",").map(value => value.trim()).filter(Boolean))];
  const ids = requested.filter(eventId => cachedEvents.some(event => event.id === eventId && event.status === "completed" && event.can_undo));
  if (!ids.length) {
    showToast(t("timeline_undo_unavailable", "No saved previous state is available for these records."), "info");
    return;
  }
  const formatUndoState = (state) => {
    if (!state || !state.exists) return t("timeline_undo_state_absent", "Not in list");
    const parts = [];
    if (state.status) parts.push(state.status);
    parts.push(`${t("timeline_undo_progress_label", "Progress")}: ${state.progress ?? 0}`);
    if (state.volumes) parts.push(`${t("diff_volume", "volume")}: ${state.volumes}`);
    return parts.join(" · ");
  };
  const skipped = requested.length - ids.length;
  const message = ids.length === 1
    ? t("timeline_undo_confirm_one", "Restore this synchronization to its saved previous state? Newer changes can block restoration.")
    : t("timeline_undo_confirm_many", "Restore {count} synchronizations to their saved previous states? Newer changes can block restoration.", { count: ids.length });
  const ok = await showConfirmModal({
    title: t("timeline_undo_title", "Undo synchronization"),
    message: message + (skipped ? " " + (skipped === 1
      ? t("timeline_undo_skipped_one", "One record without a restorable saved state will be skipped.")
      : t("timeline_undo_skipped", "{count} records without a restorable saved state will be skipped.", { count: skipped })) : ""),
    confirmText: t("timeline_undo_action", "Undo"),
    cancelText: t("btn_cancel", "Cancel"),
    isDanger: true
  });
  if (!ok) return;
  const restored = [];
  const failures = [];
  try {
    for (const eventId of ids) {
      const label = cachedEvents.find(event => event.id === eventId)?.tracker || eventId;
      try {
        let response = await fetch(`/api/v1/events/${encodeURIComponent(eventId)}/undo`, { method: "POST" });
        let data = await parseResponse(response);
        if (response.status === 409 && data?.requires_confirmation && data?.confirmation) {
          const confirmManual = await showConfirmModal({
            title: t("timeline_undo_manual_title", "Confirm manual restoration ({tracker})", { tracker: label }),
            message: t(
              "timeline_undo_manual_message",
              "The tracker changed after this sync. Current progress: {current}. Restoring will return it to: {before}. Later timeline events for this title and tracker will stay visible, with their restore buttons locked.",
              { current: formatUndoState(data.current_state), before: formatUndoState(data.before_state) }
            ),
            confirmText: t("timeline_undo_manual_confirm", "Restore anyway"),
            cancelText: t("btn_cancel", "Cancel"),
            isDanger: true
          });
          if (!confirmManual) {
            failures.push(`${label}: ${t("timeline_undo_cancelled", "cancelled")}`);
            continue;
          }
          response = await fetch(`/api/v1/events/${encodeURIComponent(eventId)}/undo`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ confirmation: data.confirmation })
          });
          data = await parseResponse(response);
        }
        if (!response.ok) throw new Error(data.error || `HTTP ${response.status}`);
        restored.push(data.tracker || label);
      } catch (error) {
        failures.push(`${label}: ${error.message}`);
      }
    }
    if (failures.length) {
      showToast(restored.length
        ? t("timeline_restore_partial", "Restored: {trackers}. Could not restore: {details}", { trackers: restored.join(", "), details: failures.join("; ") })
        : t("timeline_restore_failed", "Could not restore: {details}", { details: failures.join("; ") }), "error");
    } else {
      showToast(t("timeline_restore_success", "Restored: {trackers}", { trackers: restored.join(", ") }), "success");
    }
  } finally {
    await fetchLatestEvents(true);
    await loadTimeline();
  }
}

async function resyncTimelineEvent(id) {
  const ids = String(id).split(",").map(value => value.trim()).filter(Boolean);
  const ok = await showConfirmModal({ title: "Sync Again", message: `Queue these ${ids.length} undone tracker changes again?`, confirmText: "Queue Sync", cancelText: "Cancel" });
  if (!ok) return;
  try {
    for (const eventId of ids) {
      const response = await fetch(`/api/v1/events/${encodeURIComponent(eventId)}/resync`, { method: "POST" });
      const data = await parseResponse(response);
      if (!response.ok) throw new Error(data.error || `Could not queue ${eventId}`);
    }
    showToast("Synchronization queued again", "success");
    await fetchLatestEvents(true);
    await loadTimeline();
  } catch (error) {
    showToast(error.message, "error");
  }
}

// 4. Review Queue
async function loadReviewQueue() {
  if (typeof window.loadRatingConflictPanel === "function") window.loadRatingConflictPanel();
  try {
    const isAdmin = (window.currentUser?.role === "admin");
    const thUser = document.getElementById("th-review-user");

    if (thUser) thUser.style.display = isAdmin ? "" : "none";

    const res = await fetch("/api/v1/review");
    const items = await res.json();
    window.cachedReviewItems = items;
    const tbody = document.getElementById("review-table-body");
    const badge = document.getElementById("sidebar-review-badge");
    const btnApproveAll = document.getElementById("btn-approve-all-review");
    if (!tbody) return;
    tbody.innerHTML = "";
    window.traktEpisodeSuggestionReviews = new Map();

    const translateText = (key, fallback = "", params = {}) => (typeof t === "function" ? t(key, fallback, params) : (fallback || key));

    const reviewScopeFor = item => {
      if (item.source_scope && typeof item.source_scope === "object") return item.source_scope;
      try { return JSON.parse(item.source_scope || "{}") || {}; } catch (_) { return {}; }
    };
    const isValidCandidateID = (provider, id) => {
      const trimmed = String(id || "").trim();
      if (!trimmed || trimmed === "0" || trimmed === "-1") return false;
      const p = String(provider || "").toLowerCase();
      if (["simkl", "mal", "myanimelist", "anilist"].includes(p)) {
        const n = Number(trimmed);
        return Number.isInteger(n) && n > 0;
      }
      return true;
    };
    const suggestionFor = item => {
      if (String(item.target_provider || "").toLowerCase() !== "trakt" || item.episode_suggestions_enabled !== true || !(item.candidate_target_id || item.target_id)) return null;
      const suggestion = reviewScopeFor(item).episode_suggestion;
      if (!suggestion || typeof suggestion !== "object") return null;
      const fields = ["source_season", "source_start", "source_end", "target_season", "target_start", "target_end"];
      if (!fields.every(field => Number.isInteger(suggestion[field]) && suggestion[field] >= (field.endsWith("season") ? 0 : 1))) return null;
      if (suggestion.source_end < suggestion.source_start || suggestion.target_end < suggestion.target_start || suggestion.source_end - suggestion.source_start !== suggestion.target_end - suggestion.target_start) return null;
      return suggestion;
    };

    const colCount = isAdmin ? 8 : 7;

    if (!items || items.length === 0) {
      tbody.innerHTML = `<tr><td colspan="${colCount}" style="text-align:center; color: var(--text-muted); padding: 2rem;">No pending candidates in Review Queue.</td></tr>`;
      if (badge) badge.style.display = "none";
      if (btnApproveAll) btnApproveAll.style.display = "none";
      return;
    }

    if (badge) {
      badge.textContent = items.length;
      badge.style.display = "inline-block";
    }
    const hasIncompleteMapping = items.some(it => !isValidCandidateID(it.target_provider, it.candidate_target_id || it.target_id) || !(it.proposed_target_range || it.target_range));
    if (btnApproveAll) {
      btnApproveAll.textContent = `Approve All Pending (${items.length})`;
      btnApproveAll.style.display = hasIncompleteMapping || items.some(suggestionFor) ? "none" : "inline-block";
    }

    // Helper to format ranges nicely
    const formatRange = (r) => {
      return `<code>${escapeHtml(r || "-")}</code>`;
    };

    // Related tracker candidates for the same source episode.
    const titleCounts = {};
    items.forEach(it => {
      if (suggestionFor(it)) return;
      const key = `${it.user_id}_${it.source_provider}_${it.source_id}_s${it.season}e${it.episode}`;
      titleCounts[key] = (titleCounts[key] || 0) + 1;
    });

    items.forEach(item => {
      const tr = document.createElement("tr");
      const hasSibling = titleCounts[`${item.user_id}_${item.source_provider}_${item.source_id}_s${item.season}e${item.episode}`] > 1;
      const rawCandidateID = item.candidate_target_id || item.target_id || "";
      const hasCandidateID = isValidCandidateID(item.target_provider, rawCandidateID);
      const displayCandidateID = hasCandidateID ? rawCandidateID : "";
      const reviewScope = reviewScopeFor(item);
      const identityMismatch = String(reviewScope.identity_mismatch || "");
      const unavailableSuppliedID = identityMismatch.includes("supplied AniList ID has no catalog entry") || identityMismatch.includes("AniList could not return the supplied ID");
      if (reviewScope.kind === 'watchlist_import') {
        tr.className = 'watchlist-review-row';
        tr.innerHTML = `<td class="review-col-user">${escapeHtml(item.username || '')}</td>
          <td class="review-col-source"><strong>${escapeHtml(item.series_title)}</strong><p>${escapeHtml(t('watchlist_review_title','Pending title import'))}</p></td>
          <td class="review-col-candidate"><p>${escapeHtml(reviewScope.reason || t('watchlist_review_help','Confirm the catalog identity before importing.'))}</p>
            <label class="review-cell-label">${escapeHtml(t('watchlist_review_identity','Catalog ID or Dango entry ID'))}<input type="text" class="form-control form-control-sm target-id-input" data-id="${escapeHtml(item.id)}" placeholder="mal:300 / tmdb:700 / Dango ID"></label></td>
          <td colspan="3">${escapeHtml(t('watchlist_review_effect','Import as pending. No episodes will be marked watched.'))}</td>
          <td class="review-col-status"><span class="badge-tag-scrobble">${escapeHtml(item.status)}</span></td>
          <td class="review-col-actions"><div class="review-actions-group"><button type="button" class="btn btn-sm btn-success btn-approve-review" data-id="${escapeHtml(item.id)}" disabled>${escapeHtml(t('watchlist_review_accept','Confirm identity'))}</button><button type="button" class="btn btn-sm btn-danger btn-reject-review" data-id="${escapeHtml(item.id)}">${escapeHtml(t('btn_reject','Reject'))}</button></div></td>`;
        tbody.appendChild(tr);return;
      }

      const suggestion = suggestionFor(item);
      const hasSourceCoordinates = item.season != null && Number.isInteger(Number(item.season)) && Number(item.season) >= 0 && Number.isInteger(Number(item.episode)) && Number(item.episode) > 0;
      const sourceSeasonMatches = reviewScope.source_season == null || reviewScope.source_season === Number(item.season);
      const canAnalyzeEpisodes = item.episode_suggestions_enabled === true && String(item.target_provider || "").toLowerCase() === "trakt" && hasCandidateID && ["anime", "show", "series"].includes(String(reviewScope.media_type || "").toLowerCase()) && hasSourceCoordinates && sourceSeasonMatches;
      const isReadingReview = ["manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter"].includes(String(reviewScope.media_type || "").toLowerCase());
      const sourcePosition = isReadingReview ? `Ch. ${item.episode}` : `S${String(item.season).padStart(2, "0")}E${item.episode}`;
      const matchDescription = unavailableSuppliedID ? translateText("review_supplied_id_unavailable", "AniList could not return the supplied ID for the connected account. Check the ID and account access.") : identityMismatch || (reviewScope.manual_episode_mapping
        ? (hasCandidateID ? translateText("review_candidate_found", "Catalog candidate found; episode mapping required") : (rawCandidateID === "0" || rawCandidateID === "-1" ? translateText("review_no_candidate_found", "No valid catalog candidate; enter tracker ID") : "Anime identity and episode mapping required"))
        : (isReadingReview && !hasCandidateID ? translateText("review_no_id_found", "No catalog ID found") : (rawCandidateID === "0" || rawCandidateID === "-1" ? translateText("review_no_candidate_found", "No valid catalog candidate; enter tracker ID") : `${Math.round((Number(item.confidence) || 0) * 100)}% title match`)));
      const siblingButton = !suggestion && hasSibling && hasCandidateID ? `
        <button class="btn btn-sm btn-outline-info btn-approve-siblings" data-id="${item.id}" title="Approve other catalog candidates for this source episode using their own IDs">Approve Related</button>
      ` : "";

      const userCol = isAdmin ? `
        <td class="review-col-user">
          <span style="display: inline-block; font-size: 0.75rem; font-weight: 600; padding: 0.2rem 0.5rem; background: var(--bg-hover); border: 1px solid var(--border-default); border-radius: 4px; color: var(--accent-cyan);">@${escapeHtml(item.username || item.user_id || "admin")}</span>
        </td>
      ` : "";

      if (suggestion) {
        const id = escapeHtml(item.id);
        const sourceServer = reviewScope.source_server || item.source_provider;
        const sourceProvider = (typeof getProviderDisplayName === "function" ? getProviderDisplayName(sourceServer) : null) || ({ plex: "Plex", jellyfin: "Jellyfin" })[String(sourceServer || "").toLowerCase()] || sourceServer;
        const position = (season, start, end) => `S${season}E${start}${end === start ? "" : `–${end}`}`;
        const sourcePosition = position(suggestion.source_season, suggestion.source_start, suggestion.source_end);
        const targetPosition = position(suggestion.target_season, suggestion.target_start, suggestion.target_end);
        const sourceRange = `${suggestion.source_start}${suggestion.source_end === suggestion.source_start ? "" : `-${suggestion.source_end}`}`;
        const targetRange = `${suggestion.target_start}${suggestion.target_end === suggestion.target_start ? "" : `-${suggestion.target_end}`}`;
        const allEvidence = Array.isArray(suggestion.evidence) ? suggestion.evidence.filter(match => match && typeof match === "object") : [];
        const renderEvidenceItem = match => {
          let reason = "";
          const matchedBy = String(match.matched_by || "").toLowerCase();
          if (matchedBy.includes("id")) {
            reason = translateText("review_suggestion_by_id", "matching episode ID");
          } else if (matchedBy.includes("date") || matchedBy === "air_date") {
            reason = translateText("review_suggestion_by_air_date", "matching air date");
          } else if (matchedBy === "inferred") {
            reason = translateText("review_suggestion_by_inferred", "inferred from sequence");
          } else {
            reason = translateText("review_suggestion_by_title", "matching episode title");
          }
          return `<li>${escapeHtml(translateText("review_suggestion_evidence", "E{source} “{sourceTitle}” → E{target} “{targetTitle}” · {reason}", { source: match.source_episode, sourceTitle: match.source_title || "", target: match.target_episode, targetTitle: match.target_title || "", reason }))}</li>`;
        };
        const initialEvidence = allEvidence.slice(0, 3);
        const extraEvidence = allEvidence.slice(3);
        const initialEvidenceRows = initialEvidence.map(renderEvidenceItem).join("");
        const extraEvidenceRows = extraEvidence.map(renderEvidenceItem).join("");
        const evidenceDetailsHtml = extraEvidence.length > 0 ? `
          <details class="episode-suggestion-evidence-details" style="margin: 0.25rem 0 0.5rem 0; font-size: 0.8rem;">
            <summary style="cursor: pointer; color: var(--accent-cyan);">${escapeHtml(translateText("review_suggestion_show_all_evidence", "Show all {total} evidence rows", { total: allEvidence.length }))}</summary>
            <ul style="margin: 0.35rem 0; padding-left: 1.25rem; font-size: 0.8rem;">${extraEvidenceRows}</ul>
          </details>
        ` : "";
        const reviewCount = Math.max(1, Number(item.suggestion_review_count) || 1);

        const isMerged = suggestion.mapping_kind === "merged_seasons" || (!suggestion.mapping_kind && suggestion.source_season > suggestion.target_season);
        const isReordered = suggestion.mapping_kind === "other_reordering" || (!isMerged && ((suggestion.source_season !== suggestion.target_season) || (suggestion.offset && suggestion.offset !== 0)));
        const offset = Number.isInteger(suggestion.offset) ? suggestion.offset : (suggestion.target_start - suggestion.source_start);
        const offsetSign = offset > 0 ? `+${offset}` : `${offset}`;

        let badgeHtml = "";
        if (isMerged) {
          badgeHtml = `<span class="badge-tag-tracker" style="background: rgba(34, 197, 94, 0.2); color: var(--accent-green, #22c55e); border: 1px solid var(--accent-green, #22c55e); font-weight: 700; margin-bottom: 0.35rem; display: inline-block;">${escapeHtml(translateText("review_suggestion_merged_badge", "Merged seasons on Trakt"))}</span>`;
        } else if (isReordered) {
          badgeHtml = `<span class="badge-tag-tracker" style="background: rgba(56, 189, 248, 0.2); color: var(--accent-cyan, #38bdf8); border: 1px solid var(--accent-cyan, #38bdf8); font-weight: 700; margin-bottom: 0.35rem; display: inline-block;">${escapeHtml(translateText("review_suggestion_reordered_badge", "Episode reordering on Trakt"))}</span>`;
        }

        let verificationBadgeHtml = "";
        if (suggestion.verification === "verified") {
          verificationBadgeHtml = `<span class="badge-tag-tracker" style="background: rgba(34, 197, 94, 0.15); color: var(--accent-green, #22c55e); border: 1px solid var(--accent-green, #22c55e); font-weight: 600; margin-left: 0.35rem; margin-bottom: 0.35rem; display: inline-block;">${escapeHtml(translateText("review_suggestion_verified", "Verified by ID"))}</span>`;
        } else if (suggestion.verification === "structural_hypothesis") {
          verificationBadgeHtml = `<span class="badge-tag-tracker" style="background: rgba(245, 158, 11, 0.15); color: #f59e0b; border: 1px solid #f59e0b; font-weight: 600; margin-left: 0.35rem; margin-bottom: 0.35rem; display: inline-block;">${escapeHtml(translateText("review_suggestion_hypothesis", "Structural hypothesis"))}</span>`;
        } else if (suggestion.verification === "partial") {
          verificationBadgeHtml = `<span class="badge-tag-tracker" style="background: rgba(234, 179, 8, 0.15); color: #eab308; border: 1px solid #eab308; font-weight: 600; margin-left: 0.35rem; margin-bottom: 0.35rem; display: inline-block;">${escapeHtml(translateText("review_suggestion_partial", "Partial verification"))}</span>`;
        } else if (suggestion.verification === "unavailable") {
          verificationBadgeHtml = `<span class="badge-tag-tracker" style="background: rgba(239, 68, 68, 0.15); color: #ef4444; border: 1px solid #ef4444; font-weight: 600; margin-left: 0.35rem; margin-bottom: 0.35rem; display: inline-block;">${escapeHtml(translateText("review_suggestion_unavailable_badge", "Unavailable"))}</span>`;
        }

        const ruleHtml = (isMerged || isReordered || offset !== 0) ? `<div class="episode-suggestion-rule" style="font-size: 0.85rem; font-weight: 600; color: #fff; margin: 0.2rem 0;">${escapeHtml(translateText("review_suggestion_rule_desc", "Rule: add {offset} to episode; use season {target_season} on Trakt.", { offset: offsetSign, target_season: suggestion.target_season }))}</div>` : "";

        const blockHtml = (isMerged || isReordered) ? `<div class="episode-suggestion-block" style="font-size: 0.8rem; color: var(--text-secondary); margin-bottom: 0.35rem;">${escapeHtml(translateText("review_suggestion_checked_block", "Checked block: {source} {sourcePos} → Trakt {targetPos}.", { source: sourceProvider, sourcePos: sourcePosition, targetPos: targetPosition }))}</div>` : "";

        const checks = Array.isArray(suggestion.checks) ? suggestion.checks : [];
        const checksHtml = checks.length > 0 ? `
          <ul class="episode-suggestion-checks" style="margin: 0.4rem 0; padding-left: 0; list-style: none;">
            ${checks.map(c => `
              <li style="font-size: 0.8rem; margin-bottom: 0.15rem; display: flex; align-items: baseline; gap: 0.35rem;">
                <span style="font-weight: bold; color: ${c.passed ? "var(--accent-green, #22c55e)" : "var(--accent-red, #ef4444)"};">${c.passed ? "✓" : "✗"}</span>
                <span style="color: var(--text-secondary);">${escapeHtml(c.message)}</span>
              </li>
            `).join("")}
          </ul>
        ` : "";

        const idMatches = Number.isInteger(suggestion.matched_by_id_count) ? suggestion.matched_by_id_count : allEvidence.filter(m => String(m.matched_by || "").toLowerCase().includes("id")).length;
        const titleMatches = Number.isInteger(suggestion.matched_by_title_count) ? suggestion.matched_by_title_count : allEvidence.filter(m => String(m.matched_by || "").toLowerCase().includes("title")).length;
        const airDateMatches = Number.isInteger(suggestion.matched_by_air_date_count) ? suggestion.matched_by_air_date_count : allEvidence.filter(m => String(m.matched_by || "").toLowerCase().includes("date")).length;
        const totalMatches = idMatches + titleMatches + airDateMatches;
        let evidenceCountText = "";
        if (totalMatches > 0) {
          if (idMatches > 0 && titleMatches > 0) {
            evidenceCountText = translateText("review_suggestion_matches_mixed", "{shown} of {total} matches ({idCount} by ID, {titleCount} by title)", { shown: initialEvidence.length, total: totalMatches, idCount: idMatches, titleCount: titleMatches });
          } else if (idMatches > 0) {
            evidenceCountText = translateText("review_suggestion_matches_by_id", "{shown} of {total} matches (all by ID)", { shown: initialEvidence.length, total: totalMatches, idCount: idMatches });
          } else if (titleMatches > 0) {
            evidenceCountText = translateText("review_suggestion_matches_by_title", "{shown} of {total} matches (by title only)", { shown: initialEvidence.length, total: totalMatches, titleCount: titleMatches });
          } else if (airDateMatches > 0) {
            evidenceCountText = translateText("review_suggestion_matches_by_air_date", "{shown} of {total} matches (by air date)", { shown: initialEvidence.length, total: totalMatches });
          }
        }
        const evidenceCountHtml = evidenceCountText ? `
          <div style="font-size: 0.75rem; color: var(--text-muted); margin-top: 0.25rem;">${escapeHtml(evidenceCountText)}</div>
        ` : "";

        tr.className = "trakt-episode-suggestion-row";
        tr.innerHTML = `
          ${userCol}
          <td>
            <div style="font-weight: 700; color: #fff;">${escapeHtml(item.series_title)}</div>
            <div style="font-size: 0.75rem; color: var(--text-secondary);">${escapeHtml(item.source_provider)}:${escapeHtml(item.source_id)}</div>
          </td>
          <td colspan="4">
            <div style="font-weight: 600; color: var(--accent-cyan);">${escapeHtml(item.candidate_title || item.series_title)}</div>
            <div>${badgeHtml}${verificationBadgeHtml}</div>
            ${ruleHtml}
            <div class="episode-suggestion-summary" style="margin: 0.4rem 0; font-weight: 600;">${escapeHtml(sourceProvider)} ${escapeHtml(sourcePosition)} → Trakt ${escapeHtml(targetPosition)}</div>
            ${blockHtml}
            <div style="font-size: 0.8rem; color: var(--text-secondary);">${escapeHtml(translateText("review_suggestion_help", "Dango compared episode titles and IDs. Review this correspondence before applying it to Trakt."))}</div>
            ${checksHtml}
            ${initialEvidenceRows ? `<ul style="margin: 0.5rem 0; padding-left: 1.25rem; font-size: 0.8rem;">${initialEvidenceRows}</ul>` : ""}
            ${evidenceDetailsHtml}
            ${evidenceCountHtml}
            ${reviewCount > 1 ? `<div style="font-size: 0.75rem; color: var(--text-muted);">${escapeHtml(translateText("review_suggestion_events", "Covers {count} pending events for this profile.", { count: reviewCount }))}</div>` : ""}
            <details class="episode-suggestion-editor" data-id="${id}" style="margin-top: 0.65rem;">
              <summary style="cursor: pointer;">${escapeHtml(translateText("btn_edit", "Edit"))}</summary>
              <div style="display: flex; flex-wrap: wrap; gap: 0.75rem; margin: 0.65rem 0;">
                <label>${escapeHtml(translateText("review_target_id", "Trakt ID"))}<input type="text" class="form-control form-control-sm target-id-input" value="${escapeHtml(item.candidate_target_id || item.target_id || "")}" data-id="${id}"></label>
                <label>${escapeHtml(translateText("review_source_range", "Source episodes"))}<input type="text" class="form-control form-control-sm source-range-input" value="${escapeHtml(sourceRange)}" data-id="${id}"></label>
                <label>${escapeHtml(translateText("review_target_range", "Trakt episodes"))}<input type="text" class="form-control form-control-sm target-range-input" value="${escapeHtml(targetRange)}" data-id="${id}"></label>
                <label>${escapeHtml(translateText("review_target_season", "Trakt season"))}<input type="number" min="0" class="form-control form-control-sm target-season-input" value="${suggestion.target_season}" data-id="${id}"></label>
              </div>
              <button class="btn btn-sm btn-success btn-approve-review" data-id="${id}">${escapeHtml(translateText("review_apply_edited_mapping", "Apply edited correspondence"))}</button>
            </details>
          </td>
          <td><span class="badge-tag-scrobble">${escapeHtml(item.status)}</span></td>
          <td><div style="display: flex; gap: 0.35rem; align-items: center; flex-wrap: wrap;">
            <button class="btn btn-sm btn-success btn-accept-episode-suggestion" data-id="${id}" ${suggestion.verification === "unavailable" ? "disabled title=\"" + escapeHtml(translateText("review_suggestion_unavailable", "Evidence unavailable")) + "\"" : ""}>${escapeHtml(translateText("review_accept_suggestion", "Accept correspondence"))}</button>
            <button class="btn btn-sm btn-danger btn-reject-review" data-id="${id}">${escapeHtml(translateText("review_reject", "Reject"))}</button>
          </div></td>`;
        window.traktEpisodeSuggestionReviews.set(String(item.id), { pending: false });
        tbody.appendChild(tr);
        return;
      }

      const targetProviderLabel = (typeof getProviderDisplayName === "function" ? getProviderDisplayName(item.target_provider) : "") || ({ mal: "MyAnimeList", myanimelist: "MyAnimeList", anilist: "AniList", trakt: "Trakt", simkl: "Simkl" })[String(item.target_provider || "").toLowerCase()] || String(item.target_provider || "Tracker").toUpperCase();
      const sourceRangeLabel = isReadingReview
        ? translateText("review_source_chapters", "Source chapters")
        : translateText("review_source_range", "Source episodes");
      const targetRangeLabel = isReadingReview
        ? translateText("review_target_chapters", "{tracker} chapters", { tracker: targetProviderLabel })
        : translateText("review_target_episodes", "{tracker} episodes", { tracker: targetProviderLabel });
      const targetSeasonLabel = translateText("review_target_season_tracker", "{tracker} season", { tracker: targetProviderLabel });

      tr.className = "review-candidate-row";
      tr.innerHTML = `
        ${userCol}
        <td class="review-col-source">
          <div style="font-weight: 700; color: #fff;">${escapeHtml(item.series_title)}</div>
          <div style="font-size: 0.75rem; color: var(--text-secondary);">${escapeHtml(item.source_provider)}:${escapeHtml(item.source_id)} ${escapeHtml(sourcePosition)}</div>
        </td>
        <td class="review-col-candidate">
          <div style="font-weight: 600; color: var(--accent-cyan);">${(() => { const lbl = unavailableSuppliedID ? translateText("review_supplied_id_unverified", "Supplied ID could not be verified") : hasCandidateID ? (item.candidate_title || item.series_title) : (item.candidate_title && rawCandidateID !== "0" && rawCandidateID !== "-1" ? `${item.candidate_title} (ID pendiente)` : translateText("review_no_candidate_found", "No valid catalog candidate; enter tracker ID")); const yr = item.candidate_year && hasCandidateID && !String(lbl).trim().endsWith(`(${item.candidate_year})`) ? ` (${item.candidate_year})` : ""; return `${escapeHtml(lbl)}${yr}`; })()}</div>
          <input type="text" class="form-control form-control-sm target-id-input" value="${escapeHtml(displayCandidateID)}" placeholder="${escapeHtml(targetProviderLabel)} ID" data-id="${item.id}" style="width: 150px;">
          ${item.target_provider === "trakt" && reviewScope.media_type === "anime" && !reviewScope.video_format && reviewScope.idempotency_key ? `<label class="review-cell-label">Video format<select class="form-control form-control-sm review-video-format" data-id="${escapeHtml(item.id)}"><option value="">Choose format</option><option value="movie">Movie</option><option value="series">Series</option></select></label>` : ""}
          ${canAnalyzeEpisodes ? `<button class="btn btn-sm btn-outline-info btn-suggest-episodes" data-id="${escapeHtml(item.id)}" style="margin-top: 0.35rem;">${escapeHtml(translateText("review_analyze_suggestion", "Analyze episode correspondence"))}</button>` : ""}
          ${(["mal", "myanimelist", "anilist"].includes(String(item.target_provider).toLowerCase()) || (typeof providerSupportsCapability === "function" && providerSupportsCapability(item.target_provider, "supports_metadata_lookup"))) && reviewScope.manual_episode_mapping ? `<button class="btn btn-sm btn-outline-info btn-check-episodes" data-id="${item.id}" style="margin-top: 0.35rem;">Check catalog episodes</button>` : ""}
          ${item.catalog_episodes !== undefined ? `<div style="font-size: 0.75rem; color: var(--text-secondary); margin-top: 0.25rem;">Catalog: ${item.catalog_episodes || "unknown"} episodes${item.catalog_status ? ` · ${escapeHtml(item.catalog_status)}` : ""}</div>` : ""}
          <div style="font-size: 0.75rem; color: var(--text-muted); margin-top: 0.35rem;"><span class="badge-tag-tracker">${escapeHtml(targetProviderLabel.toUpperCase())}</span>${hasCandidateID ? ` ID: ${escapeHtml(displayCandidateID)} · ` : " "}${escapeHtml(matchDescription)}</div>
        </td>
        <td class="review-col-source-range">
          <label class="review-cell-label"><span class="review-label-text">${escapeHtml(sourceRangeLabel)}</span><input type="text" class="form-control form-control-sm source-range-input" value="${escapeHtml(item.proposed_src_range || String(item.episode))}" data-id="${item.id}" style="width: 85px;"></label>
        </td>
        <td class="review-col-target-range">
          <label class="review-cell-label"><span class="review-label-text">${escapeHtml(targetRangeLabel)}</span><input type="text" class="form-control form-control-sm target-range-input" value="${escapeHtml(item.proposed_target_range || item.target_range || (isReadingReview ? "1-" : ""))}" placeholder="${isReadingReview ? "chapter range" : "episode, e.g. 6"}" data-id="${item.id}" style="width: 95px;"></label>
        </td>
        <td class="review-col-target-season${isReadingReview ? " review-col-hidden-reading" : ""}">
          <label class="review-cell-label"><span class="review-label-text">${escapeHtml(targetSeasonLabel)}</span>${isReadingReview ? "—" : `<input type="number" min="0" class="form-control form-control-sm target-season-input" value="${escapeHtml(reviewScope.target_season ?? "")}" placeholder="${escapeHtml(String(item.season))}" data-id="${item.id}" style="width: 75px;">`}</label>
        </td>
        <td class="review-col-status"><span class="badge-tag-scrobble">${escapeHtml(item.status)}</span></td>
        <td class="review-col-actions">
          <div class="review-actions-group" style="display: flex; gap: 0.35rem; align-items: center; flex-wrap: wrap;">
            <button class="btn btn-sm btn-success btn-approve-review" data-id="${item.id}" ${hasCandidateID ? "" : "disabled title=\"Enter a valid tracker ID\""}>Approve</button>
            ${siblingButton}
            <button class="btn btn-sm btn-danger btn-reject-review" data-id="${item.id}">Reject</button>
          </div>
        </td>
      `;
      tbody.appendChild(tr);
    });

    tbody.querySelectorAll(".btn-approve-review").forEach(btn => {
      btn.addEventListener("click", () => approveReview(btn.getAttribute("data-id"), false));
    });
    tbody.querySelectorAll(".review-video-format").forEach(select => {
      select.addEventListener("change", () => {
        if (select.value !== "movie") return;
        const row = select.closest("tr");
        const input = row.querySelector(".target-id-input");
        input.value = "";
        input.placeholder = "Confirmed Trakt movie ID";
        input.dispatchEvent(new Event("input"));
        input.focus();
      });
    });
    tbody.querySelectorAll(".target-id-input").forEach(inp => {
      inp.addEventListener("input", () => {
        const row = inp.closest("tr");
        const approveBtn = row?.querySelector(".btn-approve-review");
        const item = (window.cachedReviewItems || []).find(it => String(it.id) === inp.dataset.id);
        if (approveBtn && item) {
          const isValid = isValidCandidateID(item.target_provider, inp.value.trim());
          approveBtn.disabled = !isValid;
          if (!isValid) {
            approveBtn.title = "Enter a valid tracker ID";
          } else {
            approveBtn.removeAttribute("title");
          }
        }
      });
    });
    tbody.querySelectorAll(".review-media-type-input").forEach(select => {
      select.addEventListener("change", () => {
        select.closest("tr")?.querySelector(".target-id-input")?.dispatchEvent(new Event("input"));
      });
    });
    tbody.querySelectorAll(".btn-approve-siblings").forEach(btn => {
      btn.addEventListener("click", () => approveReview(btn.getAttribute("data-id"), true));
    });
    tbody.querySelectorAll(".btn-accept-episode-suggestion").forEach(btn => {
      btn.addEventListener("click", async () => {
        btn.disabled = true;
        try { await acceptEpisodeSuggestion(btn.getAttribute("data-id")); } finally { btn.disabled = false; }
      });
    });
    tbody.querySelectorAll(".episode-suggestion-editor").forEach(editor => {
      editor.addEventListener("toggle", () => {
        const acceptButton = editor.closest("tr").querySelector(".btn-accept-episode-suggestion");
        if (acceptButton) acceptButton.style.display = editor.open ? "none" : "";
      });
    });
    tbody.querySelectorAll(".btn-reject-review").forEach(btn => {
      btn.addEventListener("click", () => rejectReview(btn.getAttribute("data-id")));
    });
    tbody.querySelectorAll(".btn-suggest-episodes").forEach(btn => {
      btn.addEventListener("click", async () => {
        if (btn.disabled) return;
        btn.disabled = true;
        try {
          const response = await fetch(`/api/v1/review/${encodeURIComponent(btn.dataset.id)}/suggest-episodes`, {
            method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({})
          });
          const result = await response.json();
          if (!response.ok) throw new Error(result.error || t("review_suggestion_analysis_failed", "Could not analyze episode correspondence"));
          if (result.suggested) await loadReviewQueue();
          else showToast(t("review_suggestion_unavailable", "No unambiguous episode matches yet. Continue with manual review."), "info");
        } catch (error) {
          showToast(error.message, "error");
        } finally {
          btn.disabled = false;
        }
      });
    });
    tbody.querySelectorAll(".btn-check-episodes").forEach(btn => {
      btn.addEventListener("click", async () => {
        btn.disabled = true;
        try {
          const targetID = document.querySelector(`.target-id-input[data-id="${btn.dataset.id}"]`)?.value?.trim() || "";
          const res = await fetch(`/api/v1/review/${encodeURIComponent(btn.dataset.id)}/check-episodes`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ target_id: targetID }) });
          const data = await res.json();
          if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
          showToast(`${data.provider.toUpperCase()}: ${data.total_episodes || "unknown"} episodes (${data.release_status || "unknown status"}). ${data.retried ? "Episode queued automatically." : "Mapping still needs review."}`, data.retried ? "success" : "info");
          await loadReviewQueue();
          if (data.retried) loadTimeline();
        } catch (err) {
          showToast(`Catalog check failed: ${err.message}`, "error");
          btn.disabled = false;
        }
      });
    });
  } catch (err) {
    showToast("Error loading review queue: " + err, "error");
  }
}

async function acceptEpisodeSuggestion(id) {
  const review = window.traktEpisodeSuggestionReviews?.get(String(id));
  if (!review || review.pending) return;
  review.pending = true;
  try {
    const response = await fetch(`/api/v1/review/${encodeURIComponent(id)}/approve`, {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ accept_suggestion: true })
    });
    const result = await response.json();
    if (!response.ok) throw new Error(result.error || t("review_suggestion_failed", "Could not apply the episode correspondence"));
    window.traktEpisodeSuggestionReviews.delete(String(id));
    showToast(t("review_suggestion_accepted", "Episode correspondence accepted; synchronization resumed."), "success");
    await Promise.all([loadReviewQueue(), loadTimeline(), loadDashboardData()]);
  } catch (error) {
    showToast(error.message, "error");
  } finally {
    review.pending = false;
  }
}

async function approveReview(id, approveSiblings = false) {
  const isValidCandidateID = (provider, id) => {
    const trimmed = String(id || "").trim();
    if (!trimmed || trimmed === "0" || trimmed === "-1") return false;
    const p = String(provider || "").toLowerCase();
    if (["simkl", "mal", "myanimelist", "anilist"].includes(p)) {
      const n = Number(trimmed);
      return Number.isInteger(n) && n > 0;
    }
    return true;
  };
  const targetIdInput = document.querySelector(`.target-id-input[data-id="${id}"]`);
  const reviewItem = (window.cachedReviewItems || []).find(r => String(r.id) === String(id));
  const targetID = targetIdInput ? targetIdInput.value.trim() : (reviewItem?.candidate_target_id || reviewItem?.target_id || "");
  if (reviewItem && !isValidCandidateID(reviewItem.target_provider, targetID)) {
    showToast(`Enter a valid numeric ${reviewItem.target_provider.toUpperCase()} catalog ID before approving`, "error");
    return;
  }
  const sourceRangeInput = document.querySelector(`.source-range-input[data-id="${id}"]`);
  const input = document.querySelector(`.target-range-input[data-id="${id}"]`);
  const targetSeasonInput = document.querySelector(`.target-season-input[data-id="${id}"]`);
  const targetSeason = targetSeasonInput && targetSeasonInput.value.trim() !== "" ? Number(targetSeasonInput.value) : null;
  const videoFormatInput = document.querySelector(`.review-video-format[data-id="${id}"]`);
  if (videoFormatInput && !videoFormatInput.value) {
    showToast("Choose a video format before approving", "error");
    return;
  }

  try {
    const res = await fetch(`/api/v1/review/${id}/approve`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        target_id: targetIdInput ? targetIdInput.value.trim() : "",
        video_format: videoFormatInput?.value || undefined,
        source_range: sourceRangeInput ? sourceRangeInput.value.trim() : "",
        target_range: input ? input.value.trim() : "",
        target_season: targetSeason,
        approve_siblings: approveSiblings
      })
    });
    if (!res.ok) {
      const errData = await res.json().catch(() => null);
      throw new Error(errData?.error || "Approval failed");
    }
    const result = await res.json();
    const approved = Number(result.approved_count) || 1;
    let importReview = false;
    try { importReview = (typeof reviewItem?.source_scope === 'object' ? reviewItem.source_scope : JSON.parse(reviewItem?.source_scope || '{}')).kind === 'watchlist_import'; } catch {}
    if (importReview) showToast(t('watchlist_review_confirmed','Identity confirmed'),'success');
    else showToast(result.status === "partial"
      ? `${approved} review(s) approved; ${result.skipped_siblings || 0} need separate mapping. ${(result.errors || []).join("; ")}`
      : `${approved} review(s) approved; sync resumed.`, result.status === "partial" ? "info" : "success");
    await Promise.all([loadReviewQueue(), loadTimeline(), loadDashboardData()]);
  } catch (err) {
    showToast("Approval error: " + err.message, "error");
  }
}

async function approveAllReviews() {
  if (window.traktEpisodeSuggestionReviews?.size) return;
  const ok = await showConfirmModal({
    title: "Approve All Matches",
    message: "Approve all pending candidate matches in the Review Queue?",
    confirmText: "Approve All"
  });
  if (!ok) return;
  try {
    const res = await fetch("/api/v1/review/approve-all", {
      method: "POST",
      headers: { "Content-Type": "application/json" }
    });
    if (!res.ok) throw new Error("Approval failed");
    const data = await res.json();
    const failures = [...(data.errors || []), ...(data.requeue_errors || [])];
    if (data.status === "partial" || data.status === "error" || failures.length) {
      showToast(t("review_bulk_partial", "Some approvals or sync operations failed ({count} approved). Retry remains available.", { count: data.count || 0 }) + (failures.length ? ` ${failures.join("; ")}` : ""), "warning");
    } else {
      showToast(t("review_bulk_success", "Approved {count} candidate matches; resumed {resumed} sync operations.", { count: data.count || 0, resumed: data.resumed_count || 0 }), "success");
    }
    await Promise.all([loadReviewQueue(), loadTimeline(), loadDashboardData()]);
  } catch (err) {
    showToast("Approve all error: " + err.message, "error");
  }
}

async function rejectReview(id) {
  const item = (window.cachedReviewItems || []).find(review => String(review.id) === String(id));
  let scope = item?.source_scope;
  if (typeof scope === "string") {
    try { scope = JSON.parse(scope); } catch { scope = null; }
  }
  const reading = ["manga", "manhwa", "manhua", "novel", "oneshot", "reading", "chapter"].includes(scope?.media_type);
  const ok = await showConfirmModal({
    title: "Reject Candidate",
    message: reading ? t("review_dismiss_scope") : t("review_reject_confirm", "Reject this candidate match?"),
    confirmText: "Reject",
    isDanger: true
  });
  if (!ok) return;
  try {
    const res = await fetch(`/api/v1/review/${id}/reject`, { method: "POST" });
    if (!res.ok) throw new Error("Rejection failed");
    showToast("Candidate match rejected.", "info");
    await Promise.all([loadReviewQueue(), loadTimeline()]);
  } catch (err) {
    showToast("Rejection error: " + err.message, "error");
  }
}

// 5. DLQ
async function loadDLQ() {
  try {
    const res = await fetch("/api/v1/dlq");
    const items = await res.json();
    const tbody = document.getElementById("dlq-table-body");
    const badge = document.getElementById("sidebar-dlq-badge");
    tbody.innerHTML = "";

    if (!items || items.length === 0) {
      tbody.innerHTML = `<tr><td colspan="6" style="text-align:center; color: var(--text-muted); padding: 2rem;">Dead-Letter Queue is empty. No failed events.</td></tr>`;
      if (badge) badge.style.display = "none";
      return;
    }

    if (badge) {
      badge.textContent = items.length;
      badge.style.display = "inline-block";
    }

    items.forEach(item => {
      const tr = document.createElement("tr");
      tr.className = "dlq-card";
      tr.innerHTML = `
        <td data-label="Event ID" class="dlq-col-id">
          <div class="dlq-id-box">
            <code>${escapeHtml(item.id.slice(0, 8))}</code>
            <button type="button" class="btn btn-xs btn-ghost btn-copy-dlq" onclick="copyDLQId('${escapeHtml(item.id)}', this)" title="${escapeHtml(t('dlq_copy_id', 'Copy ID'))}" aria-label="Copy event ID">
              <svg viewBox="0 0 24 24" width="12" height="12" fill="none" stroke="currentColor" stroke-width="2"><use href="assets/icons.svg#icon-b6995a43"></use></svg>
            </button>
          </div>
        </td>
        <td data-label="Tracker" class="dlq-col-tracker"><strong class="badge-tag-tracker">${escapeHtml(item.tracker.toUpperCase())}</strong></td>
        <td data-label="Target Media" class="dlq-col-target"><code>${escapeHtml(item.target_media_id)}</code> (${isReadingEvent(item) ? "Ch." : "Ep."} ${escapeHtml(String(item.episode))})</td>
        <td data-label="Attempts" class="dlq-col-retries"><span class="badge-tag-ep" style="background:#3b1d1d; color:#f87171;">${escapeHtml(String(item.retry_count))} retries</span></td>
        <td data-label="Last Error" class="dlq-col-error"><div class="dlq-error-box">${escapeHtml(item.last_error || "Unknown")}</div></td>
        <td data-label="Actions" class="dlq-col-actions">
          <div class="dlq-actions-group">
            <button class="btn btn-sm btn-secondary" onclick="retryDLQ('${escapeHtml(item.id)}')">Retry</button>
            <button class="btn btn-sm btn-danger" onclick="deleteDLQ('${escapeHtml(item.id)}')">Dismiss</button>
          </div>
        </td>
      `;
      tbody.appendChild(tr);
    });
  } catch (err) {
    showToast("Error loading DLQ: " + err, "error");
  }
}

function copyDLQId(id, btn) {
  return copyToClipboard(id, btn).then(
    () => showToast(t("dlq_copied", "ID copied to clipboard"), "info"),
    () => showToast(id, "info")
  );
}

async function retryDLQ(id) {
  try {
    const res = await fetch(`/api/v1/dlq/${id}/retry`, { method: "POST" });
    if (!res.ok) throw new Error("Retry request failed");
    showToast("Event re-queued for dispatch.", "success");
    loadDLQ();
    loadDashboardData();
  } catch (err) {
    showToast("Retry failed: " + err.message, "error");
  }
}

async function retryAllDLQ() {
  const btn = document.getElementById("btn-dlq-retry-all");
  if (btn) btn.disabled = true;
  try {
    const res = await fetch("/api/v1/dlq/retry-all", { method: "POST" });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Retry all request failed");
    showToast(`Re-queued ${data.retried_count || 0} failed events for dispatch.`, "success");
    loadDLQ();
    loadDashboardData();
  } catch (err) {
    showToast("Retry all failed: " + err.message, "error");
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function dismissAllDLQ() {
  const confirmed = await showConfirmModal({
    title: t("dlq_dismiss_all", "Dismiss all"),
    message: t("dlq_dismiss_all_confirm", "Dismiss all failed events in your queue? They will remain in Activity as deleted."),
    confirmText: t("dlq_dismiss_all", "Dismiss all"),
    isDanger: true
  });
  if (!confirmed) return;
  const button = document.getElementById("btn-dlq-dismiss-all");
  if (button) button.disabled = true;
  try {
    const res = await fetch("/api/v1/dlq", { method: "DELETE" });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Dismiss all failed");
    showToast(t("dlq_dismissed_all", "Dismissed {count} events.", { count: data.dismissed_count || 0 }), "success");
    await Promise.all([loadDLQ(), loadDashboardData()]);
  } catch (err) {
    showToast(err.message, "error");
  } finally {
    if (button) button.disabled = false;
  }
}

async function deleteDLQ(id) {
  try {
    const res = await fetch(`/api/v1/dlq/${id}`, { method: "DELETE" });
    if (!res.ok) throw new Error("Delete request failed");
    showToast("Event dismissed.", "info");
    loadDLQ();
    loadDashboardData();
  } catch (err) {
    showToast("Delete failed: " + err.message, "error");
  }
}

// 6. Overrides
let cachedOverrides = [];
let overridesLoadSequence = 0;
let editingOverride = null;
let overrideSubmitting = false;
let overrideEditorFocus = null;
let overridePreviousOverflow = "";

function overrideText(key, values = {}) {
  return t(key).replace(/\{(\w+)\}/g, (match, name) => values[name] ?? match);
}

function overrideProviderLabel(provider) {
  if (typeof getProviderDescriptor === "function") {
    const desc = getProviderDescriptor(provider);
    if (desc && desc.display_name) return desc.display_name;
  }
  const labels = { title: t("ov_title_match"), plex: "Plex", jellyfin: "Jellyfin", tvdb: "TVDB", tvdb_show: "TVDB", tmdb: "TMDB", tmdb_show: "TMDB", anilist: "AniList", mal: "MyAnimeList", myanimelist: "MyAnimeList", trakt: "Trakt", simkl: "Simkl" };
  return labels[String(provider || "").toLowerCase()] || String(provider || "Source").toUpperCase();
}

function overrideScope(rule) {
  try {
    const scope = JSON.parse(rule?.source_scope || "{}");
    if (scope && typeof scope === "object" && !Array.isArray(scope)) return scope;
  } catch (_) { /* Older rules stored a season as s4. Keep it when editing. */ }
  const season = /^s(\d+)$/i.exec(rule?.source_scope || "");
  return season ? { source_season: Number(season[1]) } : {};
}

function overrideRange(start, end, display = false) {
  if (Number(end) === 2147483647) return `${start}${display ? "+" : "-"}`;
  return Number(start) === Number(end) ? String(start) : `${start}${display ? "–" : "-"}${end}`;
}

function overrideTitle(rule) {
  return rule.source_title || (rule.source_provider === "title" ? rule.source_id : t("ov_unknown_title"));
}

function overrideListMessage(title, description = "", retry = false) {
  const list = document.getElementById("overrides-list");
  if (!list) return;
  list.innerHTML = `<div class="override-empty" role="listitem"><span class="override-empty-icon" aria-hidden="true">↔</span><h2>${escapeHtml(title)}</h2>${description ? `<p>${escapeHtml(description)}</p>` : ""}${retry ? `<button type="button" class="btn btn-secondary" onclick="loadOverrides()">${escapeHtml(t("ov_retry"))}</button>` : ""}</div>`;
}

function groupOverrideRules(rules) {
  const groups = new Map();
  return rules.reduce((result, rule) => {
    if (overrideScope(rule).identity_only !== true) {
      result.push([rule]);
      return result;
    }
    const key = JSON.stringify([rule.user_id, rule.source_provider, rule.source_id, rule.source_scope, rule.target_provider, rule.target_id, rule.target_range]);
    if (!groups.has(key)) {
      const group = [];
      groups.set(key, group);
      result.push(group);
    }
    groups.get(key).push(rule);
    return result;
  }, []);
}

async function loadOverrides() {
  const list = document.getElementById("overrides-list");
  if (!list) return;
  const sequence = ++overridesLoadSequence;
  list.setAttribute("aria-busy", "true");
  if (!cachedOverrides.length) overrideListMessage(t("ov_loading"));
  try {
    const res = await fetch("/api/v1/overrides");
    const items = await parseResponse(res);
    if (!res.ok || !Array.isArray(items)) throw new Error(items.error || t("ov_load_error"));
    if (sequence !== overridesLoadSequence) return;
    cachedOverrides = items;
    renderOverrides();
  } catch (err) {
    if (sequence !== overridesLoadSequence) return;
    cachedOverrides = [];
    document.getElementById("overrides-count").textContent = "";
    overrideListMessage(t("ov_load_error"), err.message, true);
  } finally {
    if (sequence === overridesLoadSequence) list.setAttribute("aria-busy", "false");
  }
}

function renderOverrides() {
  const list = document.getElementById("overrides-list");
  if (!list) return;
  const query = (document.getElementById("overrides-search")?.value || "").trim().toLocaleLowerCase();
  const tracker = document.getElementById("overrides-tracker-filter")?.value || "";
  const normalizeProvider = value => value === "myanimelist" ? "mal" : value;
  const visible = cachedOverrides.filter(rule => {
    if (tracker && normalizeProvider(rule.target_provider) !== tracker) return false;
    return !query || [overrideTitle(rule), rule.source_provider, rule.source_id, overrideProviderLabel(rule.target_provider), rule.target_id].join(" ").toLocaleLowerCase().includes(query);
  });
  document.getElementById("overrides-count").textContent = overrideText("ov_count", { shown: visible.length, total: cachedOverrides.length });
  list.replaceChildren();
  if (!visible.length) {
    overrideListMessage(t(cachedOverrides.length ? "ov_no_results" : "ov_empty_title"), t(cachedOverrides.length ? "ov_no_results_description" : "ov_empty_description"));
    return;
  }
  groupOverrideRules(visible).forEach(group => {
    let container = list;
    if (group.length > 1) {
      const details = document.createElement("details");
      details.className = "override-group";
      const summary = document.createElement("summary");
      const rule = group[0];
      summary.textContent = `${overrideTitle(rule)} · ${overrideProviderLabel(rule.target_provider)} #${rule.target_id} · ${overrideText("ov_group_count", { count: group.length })}`;
      details.appendChild(summary);
      container = document.createElement("div");
      container.className = "override-group-items";
      details.appendChild(container);
      list.appendChild(details);
    }
    group.forEach(rule => {
    const scope = overrideScope(rule);
    const mediaType = String(scope.media_type || "").toLowerCase();
    const isReading = ["manga", "manhwa", "manhua", "novel", "reading", "chapter", "oneshot"].includes(mediaType);
    const identityOnly = scope.identity_only === true;
    const provider = rule.target_provider === "*" ? "*" : normalizeProvider(rule.target_provider);
    const isAllSkip = (rule.action === "skip") || (Array.isArray(rule.blocks) && rule.blocks.length > 0 && rule.blocks.every(b => b.action === "skip"));
    const title = overrideTitle(rule);
    const targetLabel = provider === "*" ? t("ov_all_trackers_label", "All trackers") : overrideProviderLabel(provider);
    const targetURL = (provider === "*" || !rule.target_id) ? "" : getTrackerURL(provider, `${provider}:${rule.target_id}`, isReading, title, mediaType);
    const sourceRange = overrideRange(rule.src_start, rule.src_end, true);
    const targetRange = String(rule.target_range || "1-").replace(/-$/, "+").replace(/-(?=\d)/g, "–");
    const tags = [];
    if (scope.source_season !== undefined && scope.source_season !== null) tags.push(overrideText("ov_season", { season: scope.source_season }));
    if (scope.target_season !== undefined && scope.target_season !== null && !identityOnly) tags.push(overrideText("ov_target_season_tag", { season: scope.target_season }));
    if (mediaType) tags.push(mediaType === "show" ? t("ov_show") : mediaType === "movie" ? t("ov_movie") : mediaType.charAt(0).toUpperCase() + mediaType.slice(1));

    const blocks = Array.isArray(rule.blocks) && rule.blocks.length ? rule.blocks : null;
    const blockChipsHtml = blocks ? `<div class="ov-blocks-badges">${blocks.map(blk => {
      const bAct = blk.action === "skip" ? "skip" : "map";
      const srcTxt = escapeHtml(blk.src_expr || "");
      if (bAct === "skip") {
        return `<span class="ov-block-chip is-skip">E${srcTxt} → Skip</span>`;
      }
      const tgtParts = [];
      if (blk.target_id && blk.target_id !== rule.target_id) tgtParts.push(`#${blk.target_id}`);
      if (blk.target_season !== undefined && blk.target_season !== null) tgtParts.push(`S${blk.target_season}`);
      tgtParts.push(`E${blk.target_expr || "1-"}`);
      return `<span class="ov-block-chip">E${srcTxt} → ${escapeHtml(tgtParts.join(" · "))}</span>`;
    }).join("")}</div>` : `<span class="override-range-label">${escapeHtml(t(isReading ? "ov_chapters" : "ov_episodes"))} <strong>${escapeHtml(sourceRange)}</strong>${identityOnly ? "" : ` <span aria-hidden="true">→</span> <strong>${escapeHtml(isAllSkip ? t("ov_skip_badge", "Ignored / Skip") : targetRange)}</strong>`}</span>`;

    const destinationHtml = targetURL
      ? `<a class="override-target-link" href="${escapeHtml(targetURL)}" target="_blank" rel="noopener noreferrer" aria-label="${escapeHtml(overrideText("ov_open_entry", { provider: targetLabel, id: rule.target_id }))}"><span class="override-tracker-mark" aria-hidden="true">${Icons[provider] || "↗"}</span><span>${escapeHtml(targetLabel)}</span><span class="override-reference-id">#${escapeHtml(rule.target_id)}</span><svg class="override-external-icon" aria-hidden="true" viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="1.6"><use href="assets/icons.svg#icon-410ed34c"></use></svg></a>`
      : `<span class="override-target-link"><span>${escapeHtml(targetLabel)}</span>${isAllSkip ? `<span class="override-reference-id">(${escapeHtml(t("ov_skip_badge", "Ignored / Skip"))})</span>` : ""}</span>`;

    const badgeClass = isAllSkip ? " is-skip" : (identityOnly ? " is-catalog" : "");
    const badgeText = isAllSkip ? t("ov_skip_badge", "Ignored / Skip") : (identityOnly ? t("ov_catalog") : t("ov_manual"));

    const card = document.createElement("article");
    card.className = "override-rule";
    card.setAttribute("role", "listitem");
    card.dataset.overrideId = rule.id;
    card.innerHTML = `
      <div class="override-work"><span class="override-work-icon" aria-hidden="true"><svg viewBox="0 0 24 24" width="21" height="21" fill="none" stroke="currentColor" stroke-width="1.5"><use href="assets/icons.svg#icon-97df3265"></use></svg></span><div class="override-work-copy"><h2>${escapeHtml(title)}</h2><div class="override-reference"><span>${escapeHtml(overrideProviderLabel(rule.source_provider))}</span><span class="override-reference-id">${escapeHtml(rule.source_provider === "title" ? rule.source_id : `#${rule.source_id}`)}</span></div></div></div>
      <span class="override-route-arrow" aria-hidden="true">→</span>
      <div class="override-destination"><span class="override-eyebrow">${escapeHtml(t("ov_destination"))}</span>${destinationHtml}</div>
      <div class="override-rule-actions"><button type="button" class="btn btn-sm btn-secondary override-edit"><svg aria-hidden="true" viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="1.7"><use href="assets/icons.svg#icon-02c08ae4"></use></svg><span>${escapeHtml(t("ov_edit"))}</span></button><button type="button" class="override-delete" aria-label="${escapeHtml(t("ov_delete") + ": " + title)}" title="${escapeHtml(t("ov_delete"))}">${Icons.trash}</button></div>
      <div class="override-rule-details"><span class="override-mode-badge${badgeClass}">${escapeHtml(badgeText)}</span>${blocks && blocks.length > 1 ? `<span class="override-scope-tag">${escapeHtml(overrideText("ov_blocks_count", { count: blocks.length }))}</span>` : ""}${blockChipsHtml}${tags.map(tag => `<span class="override-scope-tag">${escapeHtml(tag)}</span>`).join("")}</div>`;
    card.querySelector(".override-edit").addEventListener("click", () => openOverrideEditor(rule));
    card.querySelector(".override-delete").addEventListener("click", event => deleteOverride(rule, event.currentTarget));
    container.appendChild(card);
    });
  });
}

function overrideSetSelect(id, value) {
  const select = document.getElementById(id);
  select.querySelectorAll("option[data-legacy]").forEach(option => option.remove());
  if (value && !Array.from(select.options).some(option => option.value === value)) {
    const option = document.createElement("option");
    option.value = value;
    option.textContent = overrideProviderLabel(value);
    option.dataset.legacy = "true";
    select.appendChild(option);
  }
  select.value = value;
}

function renderOverrideBlocks(blocks) {
  const list = document.getElementById("ov-blocks-list");
  if (!list) return;
  list.replaceChildren();
  (blocks || []).forEach(blk => addOverrideBlockRow(blk));
  syncOverrideRangeInputsVisibility();
}

function addOverrideBlockRow(block = null) {
  const list = document.getElementById("ov-blocks-list");
  if (!list) return;
  const row = document.createElement("div");
  row.className = "ov-block-row";
  const act = (block?.action === "skip") ? "skip" : "map";
  row.innerHTML = `
    <input type="text" class="form-control ov-blk-src" placeholder="1-12 or 1,3,5" value="${escapeHtml(block?.src_expr || "")}">
    <select class="form-control ov-blk-action">
      <option value="map"${act === "map" ? " selected" : ""}>Map</option>
      <option value="skip"${act === "skip" ? " selected" : ""}>Skip</option>
    </select>
    <input type="text" class="form-control ov-blk-tgt" placeholder="1-12 or 1|5" value="${escapeHtml(block?.target_expr || "")}" ${act === "skip" ? "disabled" : ""}>
    <input type="text" class="form-control ov-blk-tgt-id" placeholder="Target ID (opt)" value="${escapeHtml(block?.target_id || "")}" ${act === "skip" ? "disabled" : ""}>
    <input type="number" min="0" class="form-control ov-blk-season" placeholder="Season" value="${block?.target_season !== undefined && block?.target_season !== null ? escapeHtml(String(block.target_season)) : ""}" ${act === "skip" ? "disabled" : ""}>
    <button type="button" class="override-delete ov-blk-remove" title="Remove block">×</button>
  `;
  const sel = row.querySelector(".ov-blk-action");
  sel.addEventListener("change", () => {
    const isSkip = sel.value === "skip";
    row.querySelectorAll(".ov-blk-tgt, .ov-blk-tgt-id, .ov-blk-season").forEach(el => { el.disabled = isSkip; });
  });
  row.querySelector(".ov-blk-remove").addEventListener("click", () => {
    row.remove();
    syncOverrideRangeInputsVisibility();
  });
  list.appendChild(row);
  syncOverrideRangeInputsVisibility();
}

function syncOverrideRangeInputsVisibility() {
  const hasBlocks = (document.getElementById("ov-blocks-list")?.children.length || 0) > 0;
  const action = document.getElementById("ov-action")?.value || "map";
  const simpleWrap = document.getElementById("ov-simple-ranges-wrap");
  if (simpleWrap) simpleWrap.hidden = hasBlocks;
  const tgtCol = document.getElementById("ov-tgt-range-col");
  if (tgtCol) tgtCol.hidden = action === "skip";
}

function updateOverrideMultiTrackers() {
  const action = document.getElementById("ov-action")?.value || "map";
  const isSkip = action === "skip";
  document.querySelectorAll("#ov-multi-trackers .ov-tracker-row").forEach(row => {
    const cb = row.querySelector("input[type='checkbox']");
    const idInput = row.querySelector(".ov-multi-id");
    if (!idInput) return;
    idInput.hidden = isSkip;
    idInput.disabled = isSkip || !cb?.checked;
  });
  const hint = document.getElementById("ov-skip-all-hint");
  if (hint) hint.hidden = !isSkip;
}

function collectOverrideBlocksFromDom() {
  const rows = Array.from(document.querySelectorAll("#ov-blocks-list .ov-block-row"));
  if (!rows.length) return [];
  return rows.map((row, idx) => {
    const src_expr = row.querySelector(".ov-blk-src").value.trim();
    const action = row.querySelector(".ov-blk-action").value;
    const target_expr = row.querySelector(".ov-blk-tgt").value.trim();
    const target_id = row.querySelector(".ov-blk-tgt-id").value.trim();
    const seasonRaw = row.querySelector(".ov-blk-season").value.trim();
    if (!src_expr) throw new Error(`Block ${idx + 1}: source range is required.`);
    const blk = { src_expr, action };
    if (action === "map") {
      blk.target_expr = target_expr || "1-";
      if (target_id) blk.target_id = target_id;
      if (seasonRaw !== "") {
        if (!/^\d+$/.test(seasonRaw)) throw new Error(t("ov_invalid_season"));
        blk.target_season = Number(seasonRaw);
      }
    }
    return blk;
  });
}

function openOverrideEditor(rule = null) {
  if (overrideSubmitting) return;
  const modal = document.getElementById("modal-add-override");
  overrideEditorFocus = document.activeElement;
  editingOverride = rule;
  document.getElementById("form-add-override").reset();
  document.getElementById("override-form-error").hidden = true;
  const scope = overrideScope(rule);
  const title = document.getElementById("override-editor-title");
  title.dataset.i18n = rule ? "ov_edit_title" : "ov_new_title";
  title.textContent = t(title.dataset.i18n);
  const save = document.getElementById("ov-save");
  save.dataset.i18n = rule ? "ov_save_changes" : "ov_save";
  save.textContent = t(save.dataset.i18n);
  const work = document.getElementById("ov-editing-work");
  work.textContent = rule ? overrideTitle(rule) : "";
  work.hidden = !rule;
  overrideSetSelect("ov-src-provider", rule?.source_provider || "tvdb");
  document.getElementById("ov-src-id").value = rule?.source_id || "";
  const action = rule?.action === "skip" ? "skip" : "map";
  document.getElementById("ov-action").value = action;
  document.getElementById("ov-single-target-wrap").hidden = !rule;
  document.getElementById("ov-multi-target-wrap").hidden = !!rule;

  if (rule) {
    overrideSetSelect("ov-tgt-provider", rule.target_provider === "myanimelist" ? "mal" : rule.target_provider || "anilist");
    document.getElementById("ov-tgt-id").value = rule.target_id || "";
  } else {
    document.querySelectorAll("#ov-multi-trackers input[type='checkbox']").forEach(cb => {
      cb.checked = cb.value === "anilist";
    });
    document.querySelectorAll("#ov-multi-trackers .ov-multi-id").forEach(inp => { inp.value = ""; });
  }

  document.getElementById("ov-src-range").value = rule ? overrideRange(rule.src_start, rule.src_end) : "1-";
  document.getElementById("ov-tgt-range").value = (rule?.target_range && rule.target_range !== "skip") ? rule.target_range : "1-";
  overrideSetSelect("ov-media-type", scope.media_type || "");
  document.getElementById("ov-source-season").value = scope.source_season ?? "";
  document.getElementById("ov-target-season").value = scope.target_season ?? "";

  const blocks = Array.isArray(rule?.blocks) && rule.blocks.length ? rule.blocks : [];
  renderOverrideBlocks(blocks);
  document.getElementById("ov-advanced-details").open = blocks.length > 0 || (scope.target_season !== undefined && scope.target_season !== null);

  updateOverrideEditorMode();
  overridePreviousOverflow = document.body.style.overflow;
  document.body.style.overflow = "hidden";
  modal.classList.add("open");
  document.getElementById(rule ? "ov-tgt-id" : "ov-src-id").focus();
}

function closeOverrideEditor() {
  if (overrideSubmitting) return;
  const modal = document.getElementById("modal-add-override");
  if (!modal?.classList.contains("open")) return;
  modal.classList.remove("open");
  document.body.style.overflow = overridePreviousOverflow;
  const editedId = editingOverride?.id;
  editingOverride = null;
  const matchingCard = Array.from(document.querySelectorAll(".override-rule")).find(card => card.dataset.overrideId === editedId);
  const focusTarget = overrideEditorFocus?.isConnected ? overrideEditorFocus : matchingCard?.querySelector(".override-edit");
  focusTarget?.focus();
}

function updateOverrideEditorMode() {
  const action = document.getElementById("ov-action")?.value || "map";
  const isSkip = action === "skip";
  const singleTgtWrap = document.getElementById("ov-single-tgt-id-wrap");
  if (singleTgtWrap) singleTgtWrap.hidden = isSkip;
  updateOverrideMultiTrackers();
  syncOverrideRangeInputsVisibility();
}

function parseOverrideRange(value) {
  const clean = value.trim();
  if (!clean || clean.includes("|")) return null;
  const segments = clean.split(",").map(s => s.trim()).filter(Boolean);
  if (!segments.length) return null;
  for (let i = 0; i < segments.length; i++) {
    const match = /^(\d+)(?:-(\d*))?$/.exec(segments[i]);
    if (!match) return null;
    const start = Number(match[1]);
    const end = match[2] === undefined ? start : match[2] === "" ? 2147483647 : Number(match[2]);
    if (!Number.isInteger(start) || !Number.isInteger(end) || start <= 0 || start > end || end > 2147483647) return null;
    if (end === 2147483647 && i !== segments.length - 1) return null;
  }
  return { valid: true };
}

function buildOverrideScope() {
  const original = overrideScope(editingOverride);
  const scope = { ...original };
  delete scope.identity_only;
  const mediaType = document.getElementById("ov-media-type").value;
  if (mediaType) scope.media_type = mediaType; else delete scope.media_type;
  for (const [key, id] of [["source_season", "ov-source-season"], ["target_season", "ov-target-season"]]) {
    const value = document.getElementById(id).value.trim();
    if (value === "") delete scope[key];
    else {
      if (!/^\d+$/.test(value) || Number(value) > 2147483647) throw new Error(t("ov_invalid_season"));
      scope[key] = Number(value);
    }
  }
  if (editingOverride && JSON.stringify(scope) === JSON.stringify(original)) return editingOverride.source_scope || "";
  return Object.keys(scope).length ? JSON.stringify(scope) : "";
}

async function deleteOverride(o, button) {
  const ok = await showConfirmModal({
    title: t("ov_delete_title"),
    message: overrideText("ov_delete_message", { title: overrideTitle(o) }),
    confirmText: t("ov_delete"),
    isDanger: true
  });
  if (!ok) return;
  if (button) button.disabled = true;
  try {
    const res = await fetch("/api/v1/overrides", {
      method: "DELETE",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ id: o.id })
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || t("ov_delete_error"));
    showToast(t("ov_deleted"), "info");
    await loadOverrides();
  } catch (err) {
    showToast(err.message || t("ov_delete_error"), "error");
  } finally {
    if (button) button.disabled = false;
  }
}

async function submitAddOverride(event) {
  if (event) event.preventDefault();
  if (overrideSubmitting) return;
  const formError = document.getElementById("override-form-error");
  formError.hidden = true;
  const save = document.getElementById("ov-save");
  try {
    const sourceID = document.getElementById("ov-src-id").value.trim();
    if (!sourceID) throw new Error(t("ov_required"));
    const action = document.getElementById("ov-action").value || "map";
    const blocks = collectOverrideBlocksFromDom();
    const payload = {
      source_provider: document.getElementById("ov-src-provider").value,
      source_id: sourceID,
      source_scope: buildOverrideScope(),
      action
    };
    if (blocks.length > 0) {
      payload.blocks = blocks;
    } else {
      const srcRange = document.getElementById("ov-src-range").value.trim();
      const targetRange = document.getElementById("ov-tgt-range").value.trim();
      if (!parseOverrideRange(srcRange)) throw new Error(t("ov_invalid_range"));
      payload.src_range = srcRange;
      if (action === "map") payload.target_range = targetRange || "1-";
    }

    if (editingOverride) {
      payload.id = editingOverride.id;
      payload.target_provider = document.getElementById("ov-tgt-provider").value;
      payload.target_id = document.getElementById("ov-tgt-id").value.trim();
      if (action === "map" && blocks.every(b => !b.target_id) && !payload.target_id) {
        throw new Error(t("ov_required"));
      }
    } else {
      const checked = Array.from(document.querySelectorAll("#ov-multi-trackers .ov-tracker-row"))
        .map(row => ({
          provider: row.querySelector("input[type='checkbox']").value,
          checked: row.querySelector("input[type='checkbox']").checked,
          id: row.querySelector(".ov-multi-id").value.trim()
        }))
        .filter(item => item.checked);

      if (action === "skip") {
        if (!checked.length) {
          payload.target_provider = "*";
        } else {
          payload.target_providers = checked.map(c => c.provider);
        }
      } else {
        if (!checked.length) throw new Error(t("ov_required"));
        const needDefaultID = !blocks.length || blocks.some(b => b.action !== "skip" && !b.target_id);
        if (needDefaultID && checked.some(c => !c.id)) {
          throw new Error(t("ov_required"));
        }
        payload.targets = checked.map(c => ({ target_provider: c.provider, target_id: c.id }));
      }
    }

    overrideSubmitting = true;
    save.disabled = true;
    document.getElementById("ov-cancel").disabled = true;
    save.textContent = t("ov_saving");
    const res = await fetch("/api/v1/overrides", {
      method: editingOverride ? "PUT" : "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || t("ov_save_error"));
    showToast(t(editingOverride ? "ov_updated" : "ov_created"), "success");
    await loadOverrides();
    overrideSubmitting = false;
    closeOverrideEditor();
  } catch (err) {
    formError.textContent = err.message || t("ov_save_error");
    formError.hidden = false;
  } finally {
    overrideSubmitting = false;
    save.disabled = false;
    document.getElementById("ov-cancel").disabled = false;
    save.textContent = t(editingOverride ? "ov_save_changes" : "ov_save");
  }
}

function openOverrideJsonModal() {
  const modal = document.getElementById("modal-overrides-json");
  if (!modal) return;
  document.getElementById("override-json-error").hidden = true;
  document.getElementById("ov-json-preview").hidden = true;
  modal.classList.add("open");
  document.getElementById("ov-json-textarea")?.focus();
}

function closeOverrideJsonModal() {
  document.getElementById("modal-overrides-json")?.classList.remove("open");
}

function loadOverrideJsonFile(event) {
  const file = event.target?.files?.[0];
  if (!file) return;
  const reader = new FileReader();
  reader.onload = () => {
    document.getElementById("ov-json-textarea").value = String(reader.result || "");
  };
  reader.readAsText(file);
}

async function exportOverridesToModal() {
  const errBox = document.getElementById("override-json-error");
  errBox.hidden = true;
  try {
    const res = await fetch("/api/v1/overrides/export");
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || t("ov_load_error"));
    const doc = data.anibridge && Object.keys(data.anibridge).length ? data.anibridge : { rules: data.rules || [] };
    document.getElementById("ov-json-textarea").value = JSON.stringify(doc, null, 2);
  } catch (err) {
    errBox.textContent = err.message || t("ov_load_error");
    errBox.hidden = false;
  }
}

async function downloadOverridesJson() {
  try {
    const res = await fetch("/api/v1/overrides/export");
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || t("ov_load_error"));
    const doc = data.anibridge && Object.keys(data.anibridge).length ? data.anibridge : { rules: data.rules || [] };
    const blob = new Blob([JSON.stringify(doc, null, 2)], { type: "application/json" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = "dango-overrides.json";
    a.click();
    URL.revokeObjectURL(url);
  } catch (err) {
    showToast(err.message || t("ov_load_error"), "error");
  }
}

async function submitOverrideJsonImport(preview) {
  const errBox = document.getElementById("override-json-error");
  const previewBox = document.getElementById("ov-json-preview");
  errBox.hidden = true;
  previewBox.hidden = true;
  const raw = document.getElementById("ov-json-textarea").value.trim();
  if (!raw) {
    errBox.textContent = "Paste JSON or load a file first.";
    errBox.hidden = false;
    return;
  }
  let parsed;
  try {
    parsed = JSON.parse(raw);
  } catch (e) {
    errBox.textContent = "Invalid JSON syntax: " + e.message;
    errBox.hidden = false;
    return;
  }
  try {
    const replace = !!document.getElementById("ov-json-replace")?.checked;
    const res = await fetch("/api/v1/overrides/import", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ data: parsed, preview, replace })
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || t("ov_save_error"));
    if (preview) {
      const lines = (data.rules || []).map(r => `• ${r.source_provider}:${r.source_id} → ${r.target_provider === "*" ? "ALL (skip)" : `${r.target_provider}:${r.target_id || "skip"}`} (${(r.blocks || []).length || 1} block(s))`);
      previewBox.innerHTML = `<strong>Valid: ${data.rule_count} rules, ${data.block_count} blocks</strong><br>${lines.map(escapeHtml).join("<br>")}`;
      previewBox.hidden = false;
      return;
    }
    showToast(data.message || t("ov_created"), "success");
    closeOverrideJsonModal();
    await loadOverrides();
  } catch (err) {
    errBox.textContent = err.message || t("ov_save_error");
    errBox.hidden = false;
  }
}

async function openOverrideCacheModal() {
  const modal = document.getElementById("modal-overrides-cache");
  const list = document.getElementById("ov-cache-list");
  if (!modal || !list) return;
  modal.classList.add("open");
  list.innerHTML = `<p style="color: var(--text-muted); font-size: 0.82rem;">${escapeHtml(t("ov_loading"))}</p>`;
  try {
    const res = await fetch("/api/v1/overrides/cache");
    const items = await parseResponse(res);
    if (!res.ok || !Array.isArray(items)) throw new Error(items?.error || t("ov_load_error"));
    if (!items.length) {
      list.innerHTML = `<p style="color: var(--text-muted); font-size: 0.82rem;">${escapeHtml(t("ov_cache_empty", "No automatic title matches cached yet."))}</p>`;
      return;
    }
    list.innerHTML = items.map(item => `
      <div class="ov-cache-row">
        <div>
          <div><strong>${escapeHtml(item.source_title || `${item.source_provider}:${item.source_id}`)}</strong> → <span class="ov-cache-meta">${escapeHtml(overrideProviderLabel(item.target_provider))} #${escapeHtml(item.target_id)}</span></div>
          <div class="ov-cache-meta">${escapeHtml(item.source_provider)}:${escapeHtml(item.source_id)} · S${item.source_season >= 0 ? item.source_season : "*"} · Ep ${escapeHtml(overrideRange(item.src_start, item.src_end, true))}${item.media_type ? ` · ${escapeHtml(item.media_type)}` : ""}</div>
        </div>
        <button type="button" class="override-delete" onclick="deleteOverrideCacheItem('${escapeHtml(item.id)}')" title="${escapeHtml(t("ov_delete"))}">${Icons.trash}</button>
      </div>
    `).join("");
  } catch (err) {
    list.innerHTML = `<p style="color: var(--badge-red-text); font-size: 0.82rem;">${escapeHtml(err.message)}</p>`;
  }
}

function closeOverrideCacheModal() {
  document.getElementById("modal-overrides-cache")?.classList.remove("open");
}

async function deleteOverrideCacheItem(id) {
  try {
    const res = await fetch("/api/v1/overrides/cache", {
      method: "DELETE",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ id })
    });
    if (!res.ok) throw new Error(t("ov_delete_error"));
    await openOverrideCacheModal();
  } catch (err) {
    showToast(err.message || t("ov_delete_error"), "error");
  }
}

async function clearOverrideCacheAll() {
  try {
    const res = await fetch("/api/v1/overrides/cache", {
      method: "DELETE",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ all: true })
    });
    if (!res.ok) throw new Error(t("ov_delete_error"));
    showToast(t("ov_cache_cleared", "Automatic match cache cleared."), "info");
    await openOverrideCacheModal();
  } catch (err) {
    showToast(err.message || t("ov_delete_error"), "error");
  }
}

window.addEventListener("keydown", event => {
  if (event.key === "Escape") {
    closeOverrideJsonModal();
    closeOverrideCacheModal();
  }
  const modal = document.getElementById("modal-add-override");
  if (!modal?.classList.contains("open")) return;
  if (event.key === "Escape") { event.preventDefault(); closeOverrideEditor(); }
  if (event.key !== "Tab") return;
  const focusable = Array.from(modal.querySelectorAll('button:not(:disabled), input:not(:disabled), select:not(:disabled), summary')).filter(element => element.getClientRects().length);
  const first = focusable[0];
  const last = focusable[focusable.length - 1];
  if (event.shiftKey && document.activeElement === first) { event.preventDefault(); last?.focus(); }
  else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first?.focus(); }
});

// 7. Logs (Categorized terminal style)
function setLogCategoryFilter(category, btn) {
  currentLogCategory = category;
  document.querySelectorAll(".log-filter-btn").forEach(b => {
    b.classList.toggle("active", b.getAttribute("data-level") === category);
  });
  renderFilteredLogs();
}

function setLogModuleFilter(module) {
  currentLogModule = (module || "ALL").toUpperCase();
  updateLogCategoryBadges();
  renderFilteredLogs();
}

function updateLogCategoryBadges() {
  const counts = {
    ALL: 0,
    SYNC: 0,
    INFO: 0,
    DEBUG: 0,
    WARN: 0,
    ERROR: 0
  };

  cachedLogs.forEach(l => {
    const lvl = (l.lvl || l.level || "INFO").toUpperCase();
    const mod = (l.module || l.component || "CORE").toUpperCase();
    if (lvl === "HTTP") return;
    if (currentLogModule !== "ALL" && mod !== currentLogModule) return;
    if (lvl !== "DEBUG") counts.ALL++;
    if (lvl === "SYNC" || lvl === "DRY-RUN") counts.SYNC++;
    else if (lvl === "INFO") counts.INFO++;
    else if (lvl === "DEBUG") counts.DEBUG++;
    else if (lvl === "WARN" || lvl === "WARNING") counts.WARN++;
    else if (lvl === "ERROR" || lvl === "FATAL") counts.ERROR++;
  });

  document.querySelectorAll(".log-filter-btn").forEach(btn => {
    const cat = btn.getAttribute("data-level");
    if (cat && counts[cat] !== undefined) {
      btn.textContent = `${cat} (${counts[cat]})`;
    }
  });
}

function toggleLogWrap() {
  logWrapEnabled = !logWrapEnabled;
  localStorage.setItem("dango_log_wrap", logWrapEnabled ? "true" : "false");
  applyLogWrapState();
}

function applyLogWrapState() {
  const viewer = document.getElementById("terminal-viewer");
  const btn = document.getElementById("btn-toggle-log-wrap");
  if (viewer) {
    viewer.classList.toggle("no-wrap", !logWrapEnabled);
  }
  if (btn) {
    btn.textContent = logWrapEnabled ? "Wrap: ON" : "Wrap: OFF";
    btn.title = logWrapEnabled ? "Click to disable line wrapping (horizontal scroll)" : "Click to enable line wrapping";
  }
}

function renderFilteredLogs() {
  const viewer = document.getElementById("terminal-viewer");
  if (!viewer) return;

  applyLogWrapState();

  const q = (document.getElementById("logs-search")?.value || "").toLowerCase().trim();

  const filtered = cachedLogs.filter(l => {
    const lvl = (l.lvl || l.level || "INFO").toUpperCase();
    const mod = (l.module || l.component || "CORE").toUpperCase();
    if (lvl === "HTTP" || (currentLogCategory === "ALL" && lvl === "DEBUG")) return false;
    if (currentLogCategory !== "ALL") {
      if (currentLogCategory === "SYNC" && lvl !== "SYNC" && lvl !== "DRY-RUN") return false;
      if (currentLogCategory === "INFO" && lvl !== "INFO") return false;
      if (currentLogCategory === "DEBUG" && lvl !== "DEBUG") return false;
      if (currentLogCategory === "WARN" && lvl !== "WARN" && lvl !== "WARNING") return false;
      if (currentLogCategory === "ERROR" && lvl !== "ERROR" && lvl !== "FATAL") return false;
    }
    if (currentLogModule !== "ALL" && mod !== currentLogModule) {
      return false;
    }
    const msg = l.msg || l.message || "";
    const time = l.time || l.timestamp || "";
    if (q) {
      const fullText = `${time} ${lvl} ${mod} ${msg}`.toLowerCase();
      if (!fullText.includes(q)) return false;
    }
    return true;
  });

  viewer.innerHTML = "";

  if (filtered.length === 0) {
    let emptyMsg = t("logs_empty_category", `No log entries captured for category [${currentLogCategory}]`, { category: currentLogCategory });
    if (currentLogModule !== "ALL") {
      emptyMsg += ` and module [${currentLogModule}]`;
    }
    if (currentLogCategory === "WARN") {
      emptyMsg = t("logs_empty_warn", "No warnings recorded in log buffer.");
    } else if (currentLogCategory === "ERROR") {
      emptyMsg = t("logs_empty_error", "No errors or fatal events recorded in buffer.");
    } else if (currentLogCategory === "DEBUG") {
      emptyMsg = t("logs_empty_debug", "No debug log entries in current buffer.");
    }
    if (q) {
      emptyMsg += ` matching "${escapeHtml(q)}"`;
    }
    viewer.innerHTML = `<div style="color: var(--text-muted); font-size: 0.85rem; padding: 2.5rem 1rem; text-align: center;">${emptyMsg}</div>`;
    return;
  }

  filtered.forEach(l => {
    const line = document.createElement("div");
    const lvl = (l.lvl || l.level || "INFO").toUpperCase();
    const mod = (l.module || l.component || "CORE").toUpperCase();
    const modClass = `log-mod-${mod.toLowerCase().replace(/[^a-z0-9_-]/g, "")}`;
    const isWarn = lvl === "WARN" || lvl === "WARNING";
    const isError = lvl === "ERROR" || lvl === "FATAL";

    line.className = "log-line" + (isError ? " log-line-error" : isWarn ? " log-line-warn" : "");

    // Clean any residual duplicate timestamp or level bracket
    let cleanMsg = (l.msg || l.message || "").trim();
    cleanMsg = cleanMsg.replace(/^\d{4}[/-]\d{2}[/-]\d{2}\s+\d{2}:\d{2}:\d{2}\s*/, "");
    cleanMsg = cleanMsg.replace(/^\[(INFO|SYNC|DEBUG|WARN|WARNING|ERROR|FATAL|DRY-RUN)\]\s*/i, "");
    cleanMsg = cleanMsg.replace(/^\[(POLL|SCAN|OUTBOX|AUTH|WEBHOOK|MAP|MAINT|CORE)\]\s*/i, "");

    const time = l.time || l.timestamp || "";
    const shortTime = time.match(/(?:^|[T ])(\d{2}:\d{2}:\d{2})(?:[.Z+ -]|$)/)?.[1] || time;
    line.innerHTML = `
      <span class="log-time" title="${escapeHtml(time)}">${escapeHtml(shortTime)}</span>
      <span class="log-module-badge ${modClass}">[${escapeHtml(mod)}]</span>
      <span class="log-msg">${escapeHtml(cleanMsg)}</span>
    `;
    viewer.appendChild(line);
  });

  viewer.scrollTop = viewer.scrollHeight;
}

let logStreamSource = null;

function startLogStream() {
  if (logStreamSource || typeof EventSource !== "function") return;
  if (window.currentUser && window.currentUser.role !== "admin") return;
  const source = new EventSource("/api/v1/logs/stream");
  source.addEventListener("log", (ev) => {
    try {
      const entry = JSON.parse(ev.data);
      if (!entry || typeof entry !== "object") return;
      cachedLogs.push(entry);
      if (cachedLogs.length > 2000) cachedLogs = cachedLogs.slice(-2000);
      if (typeof updateLogCategoryBadges === "function") updateLogCategoryBadges();
      if (typeof renderFilteredLogs === "function") renderFilteredLogs();
    } catch {}
  });
  source.onerror = () => {
    if (logStreamSource === source && source.readyState === EventSource.CLOSED) {
      logStreamSource = null;
    }
  };
  logStreamSource = source;
}

function stopLogStream() {
  if (logStreamSource) {
    try { logStreamSource.close(); } catch {}
    logStreamSource = null;
  }
}

async function loadLogs() {
  const viewer = document.getElementById("terminal-viewer");
  if (!viewer) return;

  try {
    const res = await fetch("/api/v1/logs");
    if (!res.ok) {
      stopLogStream();
      if (res.status === 403 || res.status === 401) {
        viewer.innerHTML = `<div style="color: var(--text-muted); font-size: 0.8rem; padding: 2.5rem 1rem; text-align: center;">Logs are restricted to admin users.</div>`;
        return;
      }
      return;
    }
    const logs = await parseResponse(res);
    cachedLogs = (logs && Array.isArray(logs)) ? logs : [];
    updateLogCategoryBadges();
    renderFilteredLogs();
    startLogStream();
  } catch (err) {
    console.error("loadLogs error:", err);
  }
}

function filterLogs() {
  renderFilteredLogs();
}

function refreshLogs() {
  const searchInput = document.getElementById("logs-search");
  if (searchInput) searchInput.value = "";
  const moduleSelect = document.getElementById("logs-module-filter");
  if (moduleSelect) moduleSelect.value = "ALL";
  currentLogModule = "ALL";
  loadLogs();
  showToast(t("logs_refreshed", "Logs refreshed"), "info");
}

// 8. Settings & Integrations
async function loadSettings() {
  try {
    const isAdmin = (window.currentUser?.role === "admin");
    const fetches = [
      fetch("/api/v1/integrations"),
      fetch("/api/v1/status"),
      fetch("/api/v1/providers")
    ];
    if (isAdmin) {
      fetches.push(fetch("/api/v1/config"));
    }
    const results = await Promise.all(fetches);
    const intRes = results[0];
    const statusRes = results[1];
    const provRes = results[2];
    const configRes = isAdmin ? results[3] : null;

    if (provRes && provRes.ok) {
      try {
        const pData = await provRes.json();
        cachedProviders = pData?.providers || [];
        if (typeof populateProviderSelectors === "function") {
          populateProviderSelectors();
        }
      } catch (e) {
        console.debug("parse providers error:", e);
      }
    }

    if (intRes.ok) {
      const data = await intRes.json();

      // Topbar Profile Tag: Display authenticated username
      const profileTag = document.getElementById("topbar-profile-tag");
      if (profileTag && data.current_user && data.current_user.username) {
        profileTag.textContent = `@${data.current_user.username}`;
      }

      // Webhook target URLs (only present once a Plex connection exists)
      let webhookURL = data.webhook_url || "";
      if (!webhookURL && data.plex && data.plex.webhook_url) {
        webhookURL = data.plex.webhook_url;
      }
      const ro = document.getElementById("plex-webhook-url-readonly");
      const rw = document.getElementById("plex-webhook-url");
      if (ro) ro.value = webhookURL;
      if (rw) rw.value = webhookURL;

      renderJellyfinConnection(data.jellyfin);

      // Plex
      const isConfigured = !!(data.plex && data.plex.configured);
      updatePlexDependentUI(isConfigured);

      // Member OAuth Mode
      window.profileOAuthMode = data.profile_oauth_mode || "shared";
      if (data.profile_oauth_mode) {
        const radShared = document.getElementById("oauth-mode-shared");
        const radIso = document.getElementById("oauth-mode-isolated");
        if (data.profile_oauth_mode === "isolated") {
          if (radIso) radIso.checked = true;
        } else {
          if (radShared) radShared.checked = true;
        }
      }

      if (data.plex) {
        window.plexConfigured = !!data.plex.configured;
        const tokenInput = document.getElementById("plex-token");
        if (tokenInput) {
          if (data.plex.token) {
            tokenInput.value = data.plex.token;
          }
          tokenInput.setAttribute("required", "required");
        }

        if (Array.isArray(data.plex.libraries) && data.plex.libraries.length > 0) {
          cachedPlexLibraries = data.plex.libraries;
        }
        const pUrl = document.getElementById("plex-url");
        if (pUrl) pUrl.value = data.plex.url || data.plex.server_url || "";
        const pUser = document.getElementById("plex-username");
        const localDangoUser = (data.current_user?.username || "").trim();
        window.dangoLocalUsername = localDangoUser;

        const rawPlexUsername = (data.plex.username || "").trim();
        const validPlexUsername = rawPlexUsername;

        if (pUser) pUser.value = validPlexUsername;
        const userSelect = document.getElementById("plex-user-select");
        if (userSelect) {
          if (validPlexUsername) {
            userSelect.disabled = false;
            userSelect.innerHTML = `<option value="${escapeHtml(validPlexUsername)}" selected>${escapeHtml(validPlexUsername)}</option>`;
          } else {
            userSelect.disabled = true;
            userSelect.innerHTML = `<option value="">-- Waiting for Plex authentication or click Fetch --</option>`;
          }
        }
        const allowedLibs = data.plex.allowed_libraries || [];
        const pLibs = document.getElementById("plex-libraries");
        if (pLibs) pLibs.value = allowedLibs.join(", ");

        const connView = document.getElementById("plex-view-connected");
        const setupView = document.getElementById("plex-view-setup");

        if (isConfigured) {
          if (connView) connView.style.display = "block";
          if (setupView) setupView.style.display = "none";

          const userPill = document.getElementById("plex-summary-user");
          if (userPill) userPill.textContent = validPlexUsername ? `@${validPlexUsername}` : "@plex";

          const urlSummary = document.getElementById("plex-summary-url");
          if (urlSummary) urlSummary.textContent = data.plex.url;

          currentAllowedLibs = allowedLibs;
          const libsSummary = document.getElementById("plex-summary-libs");
          if (libsSummary) {
            libsSummary.innerHTML = formatAllowedLibraryBadges(allowedLibs);
          }
        } else {
          if (connView) connView.style.display = "none";
          if (setupView) setupView.style.display = "block";
        }
        if (data.plex.configured || data.plex.token_configured) {
          fetchPlexServers(false);
          fetchPlexLibraries(false);
          fetchPlexUsers(false);
        }
      }

      // App Redirect URL for trackers
      ["anilist", "mal", "simkl", "trakt"].forEach(trk => {
        const redir = document.getElementById(`${trk}-redirect-url`);
        if (redir) redir.value = getOAuthRedirectURI(trk);
      });
      const traktRedirectHelp = document.getElementById("trakt-redirect-help");
      if (traktRedirectHelp && !canUseTraktOAuthRedirect(getOAuthRedirectURI("trakt"))) {
        traktRedirectHelp.textContent = "This Dango address uses HTTP or localhost. Trakt PKCE requires HTTPS on a non-localhost host; configure HTTPS, open Dango through that address, then register the exact callback URI above.";
        traktRedirectHelp.style.color = "var(--danger, #f7768e)";
      }

      // Trackers synchronization state
      const trackerList = [
        { key: "anilist", id: "anilist" },
        { key: "mal", id: "mal" },
        { key: "simkl", id: "simkl" },
        { key: "trakt", id: "trakt" }
      ];

      trackerList.forEach(trackerCfg => {
        const tData = data[trackerCfg.key] || data[trackerCfg.id];
        const cidEl = document.getElementById(`${trackerCfg.id}-client-id`);
        if (cidEl && tData && tData.client_id) cidEl.value = tData.client_id;
        const csecEl = document.getElementById(`${trackerCfg.id}-client-secret`);
        if (csecEl && tData && tData.client_secret) csecEl.value = tData.client_secret;

        const connView = document.getElementById(`${trackerCfg.id}-view-connected`);
        const setupView = document.getElementById(`${trackerCfg.id}-view-setup`);
        const userSummary = document.getElementById(`${trackerCfg.id}-summary-user`);
        const statusText = document.getElementById(`${trackerCfg.id}-status-text`);
        const statusIndicator = document.getElementById(`${trackerCfg.id}-status-indicator`);
        const setupTitle = document.getElementById(`${trackerCfg.id}-setup-title`);
        const setupStatus = document.getElementById(`${trackerCfg.id}-setup-status`);
        const reauthAlert = document.getElementById(`${trackerCfg.id}-reauth-alert`);
        const connectButton = document.getElementById(`btn-${trackerCfg.id}-connect`);
        const trackerDisplayName = trackerCfg.id === "simkl" ? "Simkl" : (trackerCfg.id === "trakt" ? "Trakt" : null);

        if (tData && tData.connected) {
          if (connView) connView.style.display = "block";
          if (setupView) setupView.style.display = "none";
          if (reauthAlert) {
            reauthAlert.style.display = "none";
            reauthAlert.textContent = "";
          }
          const trackerUsername = tData.username && tData.username !== "authenticated" ? tData.username : (window.currentUser?.username || "authenticated");
          if (userSummary) userSummary.textContent = `@${trackerUsername}`;
          if (setupTitle && trackerDisplayName) setupTitle.textContent = `Reconfigure ${trackerDisplayName} Account`;
          if (setupStatus && trackerDisplayName) {
            setupStatus.className = "badge-neutral";
            setupStatus.textContent = `Connected as @${trackerUsername}`;
          }
          if (connectButton && trackerDisplayName) connectButton.textContent = `Re-authorize with ${trackerDisplayName} ↗`;
          const syncReady = tData.sync_ready !== false;
          if (statusText) statusText.textContent = syncReady ? "Connected · sync ready" : "Connected · sync disabled (missing Client ID)";
          if (statusIndicator) {
            statusIndicator.classList.toggle("connected", syncReady);
            statusIndicator.classList.toggle("needs-client-id", !syncReady);
          }
        } else if (tData && tData.needs_reauth) {
          if (connView) connView.style.display = "none";
          if (setupView) setupView.style.display = "block";
          const expiredLabel = t("status_session_expired", "Session expired — reconnect");
          if (setupTitle && trackerDisplayName) setupTitle.textContent = `Reconnect ${trackerDisplayName} Account`;
          if (setupStatus) {
            setupStatus.className = "badge badge-danger";
            setupStatus.textContent = expiredLabel;
          }
          if (reauthAlert) {
            const detail = tData.last_error || tData.sync_warning || expiredLabel;
            reauthAlert.textContent = `${expiredLabel}: ${detail}`;
            reauthAlert.style.display = "block";
          }
          if (connectButton && trackerDisplayName) connectButton.textContent = `Reconnect with ${trackerDisplayName} ↗`;
          if (statusText) statusText.textContent = expiredLabel;
          if (statusIndicator) {
            statusIndicator.classList.remove("connected");
            statusIndicator.classList.add("needs-client-id");
          }
        } else {
          if (connView) connView.style.display = "none";
          if (setupView) setupView.style.display = "block";
          if (reauthAlert) {
            reauthAlert.style.display = "none";
            reauthAlert.textContent = "";
          }
          if (setupTitle && trackerDisplayName) setupTitle.textContent = `Connect ${trackerDisplayName} Account`;
          if (setupStatus && trackerDisplayName) {
            setupStatus.className = "badge-neutral";
            setupStatus.textContent = "Not Connected";
          }
          if (connectButton && trackerDisplayName) connectButton.textContent = `Connect with ${trackerDisplayName} ↗`;
          if (statusText) statusText.textContent = "Ready to Connect";
          if (statusIndicator) {
            statusIndicator.classList.remove("connected", "needs-client-id");
          }
        }
      });

      // Advanced Sync Rules & Settings
      if (data.sync) {
        const thresholdInput = document.getElementById("rule-scrobble-threshold");
        const thresholdVal = document.getElementById("rule-threshold-val");
        if (thresholdInput) {
          thresholdInput.value = data.sync.scrobble_threshold || 0.85;
          if (thresholdVal) thresholdVal.textContent = Math.round((data.sync.scrobble_threshold || 0.85) * 100) + "%";
        }

        const setChecked = (id, val) => {
          const el = document.getElementById(id);
          if (el) el.checked = !!val;
        };
        const setVal = (id, val) => {
          const el = document.getElementById(id);
          if (el) el.value = val !== undefined && val !== null ? val : "";
        };

        // 1. Field-Level Sync Rules
        setChecked("rule-sync-progress", data.sync.rule_progress !== false);
        setChecked("rule-sync-status", data.sync.rule_status !== false);
        setChecked("rule-watchlist-sync", data.sync.watchlist_sync === true);
        setChecked("rule-sync-ratings", data.sync.rule_user_rating !== false);
        setChecked("rule-rating-req-completed", data.sync.rule_rating_requires_completed !== false);
        setChecked("rule-sync-dates", data.sync.rule_started_at !== false && data.sync.rule_finished_at !== false);
        setChecked("rule-update-dates-rewatch", data.sync.rule_update_dates_on_rewatch === true);
        setChecked("rule-update-dates-reread", data.sync.rule_update_dates_on_reread === true);
        setChecked("rule-sync-repeats", data.sync.rule_repeats !== false);

        // 2. Automations & Scrobble Progress
        setChecked("rule-auto-complete", data.sync.auto_complete !== false);
        setChecked("rule-backfill-previous-episodes", !!data.sync.backfill_previous_episodes);
        setVal("rule-poster-cache-retention-days", data.sync.poster_cache_retention_days || 90);
        setChecked("rule-auto-rewatch", !!data.sync.auto_rewatch);
        setChecked("rule-auto-resume", data.sync.auto_resume_abandoned !== false);

        // 3. Triggers & Scanning
        const scanModes = data.sync.scan_modes || ["webhook"];
        setChecked("scan-mode-webhook", scanModes.includes("webhook"));
        setChecked("scan-mode-poll", scanModes.includes("poll"));
        setChecked("scan-mode-periodic", scanModes.includes("periodic"));
        setVal("scan-poll-interval", data.sync.poll_interval || 60);
        setVal("scan-periodic-interval", data.sync.scan_interval || 86400);

        // 4. Matching & Filters
        setVal("rule-search-threshold", data.sync.search_fallback_threshold !== undefined ? data.sync.search_fallback_threshold : 85);
        setChecked("rule-novel-catalog-lookup", data.sync.novel_catalog_lookup !== false);
        setChecked("rule-novel-skip-missing-review", data.sync.novel_skip_missing_review === true);
        setChecked("rule-private-adult-anime", data.sync.private_adult_anime === true);
        setChecked("rule-private-adult-reading", data.sync.private_adult_reading === true);
        setChecked("rule-trakt-episode-suggestions", data.sync.trakt_episode_suggestions === true);
        const configuredAnimeMappingsURL = String(data.sync.anime_mappings_url || "").trim();
        setVal("rule-anime-mappings-url", !configuredAnimeMappingsURL || configuredAnimeMappingsURL.toLowerCase() === LEGACY_ANIME_MAPPINGS_URL.toLowerCase() ? DEFAULT_ANIME_MAPPINGS_URL : configuredAnimeMappingsURL);
        setVal("rule-manga-mappings-url", data.sync.manga_mappings_url || data.sync.mappings_url || "https://github.com/dango-service/community-mapping/releases/latest/download/mapping.lean.json");
        setVal("rule-mappings-url", data.sync.manga_mappings_url || data.sync.mappings_url || "");
        setVal("rule-excluded-genres", (data.sync.excluded_genres || []).join(", "));
        setVal("rule-excluded-tags", (data.sync.excluded_tags || []).join(", "));
        setVal("rule-excluded-collections", (data.sync.excluded_collections || []).join(", "));

        // 5. System & Security
        setChecked("rule-dry-run", !!data.sync.dry_run);
        setChecked("rule-group-timeline", groupTimelineMultiTrackers);
        window.currentLogLevel = data.sync.log_level || "DEBUG";
        setVal("rule-completed-retention", data.sync.completed_retention || "720h");
        setVal("rule-dead-retention", data.sync.dead_retention || "720h");
        setVal("rule-backup-retention", data.sync.backup_retention_days ?? 30);
        setVal("rule-rebuild-schedule", data.sync.rebuild_schedule || "0 4 * * 0");
      }

      // Check current user role & enforce UI boundaries
      if (data.current_user) {
        window.currentUser = data.current_user;
        const profileTag = document.getElementById("topbar-profile-tag");
        if (profileTag) {
          profileTag.textContent = `@${data.current_user.username}`;
        }
        const secUser = document.getElementById("security-active-user");
        const secRole = document.getElementById("security-active-role");
        if (secUser) secUser.textContent = `@${data.current_user.username}`;
        if (secRole) {
          secRole.textContent = data.current_user.role.toUpperCase();
          secRole.className = data.current_user.role === "admin" ? "badge-tag-scrobble" : "badge-neutral";
        }
        applyRoleRestrictions(data.current_user.role);
        window.DangoMobile?.refresh();

        if (data.current_user.must_change_password) {
          const forceModal = document.getElementById("modal-force-change-password");
          if (forceModal) {
            forceModal.style.display = "flex";
            forceModal.classList.add("open");
          }
        }
      }
    }

    if (statusRes.ok) {
      await statusRes.json().catch(() => null);
    }
  } catch (err) {
    updatePlexDependentUI(false);
    showToast("Error loading settings: " + err.message, "error");
  }
}

function updateCurrentUserDisplay(user) {
  if (!user) return;
  const profileTag = document.getElementById("topbar-profile-tag");
  if (profileTag && user.username) {
    profileTag.textContent = `@${user.username}`;
  }
  const drawerName = document.getElementById("drawer-user-name");
  if (drawerName && user.username) {
    drawerName.textContent = `@${user.username}`;
  }
  const drawerRole = document.getElementById("drawer-user-role");
  if (drawerRole) {
    drawerRole.textContent = user.role === "admin" ? "Administrator" : "Member";
  }
}

function applyRoleRestrictions(role) {
  const isAdmin = (role === "admin");
  const simulation = document.getElementById("rule-dry-run");
  if (simulation) simulation.disabled = !isAdmin;
  if (window.currentUser) {
    updateCurrentUserDisplay(window.currentUser);
  }

  // Sidebar navigation restriction
  const navTimeline = document.getElementById("nav-item-timeline");
  const navReview = document.getElementById("nav-item-review");
  const navDLQ = document.getElementById("nav-item-dlq");
  const navOverrides = document.getElementById("nav-item-overrides");
  const navLogs = document.getElementById("nav-item-logs");

  if (navTimeline) navTimeline.style.display = "";
  if (navReview) navReview.style.display = ""; // Candidate Review Queue is available to all users (scoped to own items)
  if (navDLQ) navDLQ.style.display = "";
  if (navOverrides) navOverrides.style.display = "";
  if (navLogs) navLogs.style.display = isAdmin ? "" : "none";

  // Topbar actions
  const btnFullScan = document.getElementById("btn-full-scan");
  const btnReinit = document.getElementById("btn-reinit");
  const btnPollScan = document.getElementById("btn-poll-scan");
  if (btnFullScan) btnFullScan.style.display = "";
  if (btnReinit) btnReinit.style.display = isAdmin ? "" : "none";
  if (btnPollScan) btnPollScan.style.display = "";

  const adminOAuthCard = document.getElementById("admin-oauth-mode-card");
  if (adminOAuthCard) adminOAuthCard.style.display = isAdmin ? "" : "none";

  if (typeof updatePlexDependentUI === "function") {
    updatePlexDependentUI(window.isPlexConfigured);
  }

  // Profiles tab navigation restriction (Admin only)
  const navProfiles = document.getElementById("nav-item-profiles");
  if (navProfiles) navProfiles.style.display = isAdmin ? "" : "none";
  if (!isAdmin && window.location.hash === "#profiles") {
    switchTab("library");
  }

  // Settings subtab navigation restriction (Triggers and System retention are per-user; Profiles/Admin tools are admin-only)
  const btnTriggers = document.querySelector('button[data-subtab="triggers"]');
  if (btnTriggers) btnTriggers.style.display = "";

  // System & Security panels
  if (isAdmin) {
    loadAdminUsers();
  }

  // Developer API credentials & App Redirect URL restrictions (AniList & MAL)
  const aniDev = document.getElementById("anilist-dev-creds");
  const aniRedir = document.getElementById("anilist-redirect-group");
  const malDev = document.getElementById("mal-dev-creds");
  const malRedir = document.getElementById("mal-redirect-group");

  if (aniRedir) aniRedir.style.display = "";
  if (malRedir) malRedir.style.display = "";

  const showMALDev = isAdmin || window.profileOAuthMode === "isolated" || window.domainMismatch || window.hasCustomMAL;
  const showAniDev = isAdmin || window.profileOAuthMode === "isolated" || window.domainMismatch || window.hasCustomAni;
  if (malDev) malDev.style.display = showMALDev ? "grid" : "none";
  if (aniDev) aniDev.style.display = showAniDev ? "grid" : "none";
  updateSharedTrackerForms();

  // System & rules subtab buttons restrictions in Settings
  const btnSyncRules = document.querySelector('button[data-subtab="sync-rules"]');
  const btnMatching = document.querySelector('button[data-subtab="matching"]');
  const btnSystem = document.querySelector('button[data-subtab="system"]');
  if (btnSyncRules) btnSyncRules.style.display = "";
  if (btnMatching) btnMatching.style.display = "";
  if (btnSystem) btnSystem.style.display = "";

  const rebuildInput = document.getElementById("rule-rebuild-schedule");
  if (rebuildInput) rebuildInput.disabled = !isAdmin;

  // Profile selection belongs exclusively to Sync Timeline.
  const wrapper = document.getElementById("wrapper-admin-timeline-scope");
  if (wrapper) wrapper.style.display = isAdmin ? "inline-flex" : "none";
  const select = document.getElementById("select-admin-scope");
  if (select) select.value = window.adminSelectedUserScope || "all";
}

function updateAdminScopeOptions(users) {
  const sel = document.getElementById("select-admin-scope");
  if (!sel) return;
  const currentVal = window.adminSelectedUserScope || "me";
  const myUsername = (window.currentUser && window.currentUser.username) ? window.currentUser.username : "admin";
  let html = `
    <option value="all">${t("scope_all_profiles", "All Profiles")}</option>
    <option value="me">${t("scope_current", "Current")}</option>
  `;
  if (Array.isArray(users)) {
    users.forEach(u => {
      const uname = u.username || u.id;
      if (uname && uname.toLowerCase() !== myUsername.toLowerCase() && uname.toLowerCase() !== "admin") {
        html += `<option value="${escapeHtml(uname)}">@${escapeHtml(uname)}</option>`;
      }
    });
  }
  if (sel) {
    sel.innerHTML = html;
    sel.value = currentVal;
    if (sel.value !== currentVal && currentVal !== "all" && currentVal !== "me") {
      sel.value = "me";
      window.adminSelectedUserScope = "me";
      window.adminShowAllProfiles = false;
    }
  }
}

function changeAdminScope(val) {
  window.adminSelectedUserScope = val;
  window.adminShowAllProfiles = (val === "all");
  const selScope = document.getElementById("select-admin-scope");
  if (selScope && selScope.value !== val) selScope.value = val;
  try {
    localStorage.setItem("dango_admin_user_scope", val);
    localStorage.setItem("dango_admin_show_all", val === "all" ? "true" : "false");
    localStorage.setItem("dango_admin_user_scope_explicit", "true");
  } catch (e) {}

  const label = val === "me"
    ? t("scope_current", "Current")
    : (val === "all" ? t("scope_all_profiles", "All Profiles") : `@${val}`);
  showToast(`${t("scope_switched", "Activity view: ")}${label}`, "info");

  const timelinePane = document.getElementById("tab-timeline");
  if (timelinePane && timelinePane.style.display !== "none") {
    loadTimeline();
  }
}

async function loadPlexProfilesForPicker() {
  const picker = document.getElementById("plex-profile-picker");
  picker.replaceChildren();
  try {
    const response = await fetch("/api/v1/integrations/plex/users");
    if (!response.ok) throw new Error("Could not load Plex Home");
    const users = await response.json();
    for (const user of users.filter(user => user.managed && user.id)) {
      picker.add(new Option(user.title || user.username, String(user.id)));
    }
    if (!picker.options.length) picker.add(new Option(t("profile_no_managed","No managed Plex users available"), ""));
  } catch (error) { showToast(error.message, "error"); }
}

async function linkManagedPlex(event) {
  event.preventDefault();
  const button = event.submitter;
  button.disabled = true;
  try {
    const name = document.getElementById("edit-profile-original-id").value;
    const pin = document.getElementById("plex-home-pin");
    const res = await fetch("/api/v1/admin/users/" + encodeURIComponent(name) + "/plex-home", {
      method:"POST", headers:{"Content-Type":"application/json"},
      body:JSON.stringify({id:Number(document.getElementById("plex-profile-picker").value), pin:pin.value})
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error);
    pin.value = "";
    closeEditProfileModal();
    await loadAdminUsers();
    showToast(t("status_linked","Linked"),"success");
  } catch (error) {showToast(error.message,"error");}
  finally {button.disabled = false;}
}

async function createLocalProfile(event) {
  event.preventDefault();
  const form = event.currentTarget;
  const button = event.submitter;
  button.disabled = true;
  try {
    const username = document.getElementById("new-profile-name").value.trim();
    const res = await fetch("/api/v1/admin/users", {
      method: "POST", headers: {"Content-Type":"application/json"},
      body: JSON.stringify({username, role:"member"})
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to create profile");
    form.reset();
    showTemporaryPassword(username, data.temporary_password);
    await loadAdminUsers();
  } catch (error) {showToast(error.message,"error");}
  finally {button.disabled = false;}
}

async function loadAdminUsers() {
  const tbody = document.getElementById("users-table-body");
  if (!tbody) return;
  try {
    const res = await fetch("/api/v1/admin/users");
    if (!res.ok) return;
    const users = await res.json();
    window.cachedAdminUsers = Array.isArray(users) ? users : [];
    updateAdminScopeOptions(window.cachedAdminUsers);

    if (!Array.isArray(users) || users.length === 0) {
      tbody.innerHTML = `<tr><td colspan="6" style="text-align: center; color: var(--text-muted); padding: 1.5rem;">${t("no_profiles_found", "No profile accounts registered.")}</td></tr>`;
        return;
    }
    tbody.innerHTML = "";
    users.forEach(u => {
      const tr = document.createElement("tr");
      const isCurrent = (u.username === (window.currentUser?.username || "admin"));
      const isAdmin = (u.role === "admin");

      const editBtn = `<button class="btn btn-xs btn-slate" onclick="openEditProfileModal('${escapeHtml(u.username)}')" title="${t("btn_edit", "Edit Profile")}">${t("btn_edit", "Edit")}</button>`;

      let actionHtml = "";
      if (isCurrent || isAdmin) {
        actionHtml = `
          <div style="display: flex; gap: 0.4rem; justify-content: flex-end; align-items: center;">
            ${editBtn}
          </div>
        `;
      } else {
        actionHtml = `
          <div style="display: flex; gap: 0.4rem; justify-content: flex-end; align-items: center; flex-wrap: wrap;">
            ${editBtn}
            <button class="btn btn-xs btn-danger" onclick="deleteUserProfile('${escapeHtml(u.username)}')">Delete</button>
          </div>
        `;
      }

      const statusBadge = u.enabled
        ? `<span class="badge badge-success" style="font-size: 0.72rem; display: inline-flex; align-items: center; gap: 0.3rem;"><svg viewBox="0 0 24 24" width="10" height="10" stroke="currentColor" stroke-width="2.5" fill="none"><use href="assets/icons.svg#icon-a1f4e8b7"></use></svg> ${t("status_authorized", "Authorized")}</span>`
        : `<span class="badge badge-danger" style="font-size: 0.72rem; display: inline-flex; align-items: center; gap: 0.3rem;"><svg viewBox="0 0 24 24" width="10" height="10" stroke="currentColor" stroke-width="2.5" fill="none"><use href="assets/icons.svg#icon-bd01a635"></use></svg> ${t("status_denied", "Access Denied")}</span>`;

      const providerLabel = id => escapeHtml(typeof getProviderDisplayName === "function" ? getProviderDisplayName(id) : id);
      const sources = [...new Set(u.sources || [])].map(providerLabel).join(", ");
      const trackers = Object.entries(u.trackers || {}).filter(([,active]) => active).map(([id]) => providerLabel(id === "mal" ? "myanimelist" : id)).join(", ");
      tr.innerHTML = `
        <td class="profile-user-cell" style="font-weight: 600; color: #fff;">@${escapeHtml(u.username)}</td>
        <td class="profile-role-cell"><span class="${u.role === 'admin' ? 'badge-tag-scrobble' : 'badge-neutral'}">${escapeHtml(u.role.toUpperCase())}</span></td>
        <td class="profile-kv-cell" data-label="${escapeHtml(t("nav_connections","Connections"))}">${sources || "—"}</td>
        <td class="profile-status-cell">${statusBadge}</td>
        <td class="profile-kv-cell" data-label="${escapeHtml(t("nav_trackers","Trackers"))}">${trackers || "—"}</td>
        <td class="profile-actions-cell" style="text-align: right;">${actionHtml}</td>
      `;
      tbody.appendChild(tr);
    });
  } catch (err) {
    console.error("loadAdminUsers error:", err);
  }
}

async function toggleUserStatus(username, enable) {
  try {
    const res = await fetch(`/api/v1/admin/users/${encodeURIComponent(username)}/toggle-status`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ enabled: !!enable })
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to update access status");
    const prefix = enable
      ? t("access_granted_msg", "Access granted for @")
      : t("access_revoked_msg", "Access revoked for @");
    showToast(`${prefix}${username}`, "info");
    await loadAdminUsers();
  } catch (err) {
    showToast("Error updating access status: " + err.message, "error");
  }
}

async function resetUserProfilePassword(username) {
  const ok = await showConfirmModal({
    title: "Reset Password",
    message: `Reset @${username}'s password and revoke their sessions and API tokens? A one-time temporary password will be generated for them.`,
    confirmText: "Reset Password",
    isDanger: true
  });
  if (!ok) return;
  try {
    const res = await fetch(`/api/v1/admin/users/${username}/reset-password`, { method: "POST" });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to reset password");
    showTemporaryPassword(username, data.temporary_password);
    showToast(`Password for @${username} was reset. Share the temporary password securely.`, "success");
  } catch (err) {
    showToast("Password reset error: " + err.message, "error");
  }
}

function showTemporaryPassword(username, password) {
  const modal = document.getElementById("modal-temporary-password");
  const userEl = document.getElementById("temporary-password-user");
  const valueEl = document.getElementById("temporary-password-value");
  if (!modal || !valueEl || !password) {
    showToast("The account was created, but the temporary password could not be displayed. Reset it again from User Accounts.", "error");
    return;
  }
  if (userEl) userEl.textContent = `@${username}`;
  valueEl.value = password;
  modal.style.display = "flex";
  modal.classList.add("open");
  valueEl.focus();
  valueEl.select();
}

function copyTemporaryPassword(btn) {
  const valueEl = document.getElementById("temporary-password-value");
  if (!valueEl || !valueEl.value) return;
  copyTextToClipboard(valueEl.value, "Temporary password copied.", btn);
}

function closeTemporaryPasswordModal() {
  const modal = document.getElementById("modal-temporary-password");
  const valueEl = document.getElementById("temporary-password-value");
  if (valueEl) valueEl.value = "";
  if (modal) {
    modal.style.display = "none";
    modal.classList.remove("open");
  }
}

async function deleteUserProfile(username) {
  const ok = await showConfirmModal({
    title: "Delete Profile",
    message: `Delete @${username} and its Dango profile data? This cannot be undone.`,
    confirmText: "Delete Profile",
    isDanger: true
  });
  if (!ok) return;
  try {
    const res = await fetch(`/api/v1/admin/users/${encodeURIComponent(username)}`, { method: "DELETE" });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to delete user");
    showToast(`Profile @${username} deleted`, "info");
    loadAdminUsers();
  } catch (err) {
    showToast("Error deleting profile: " + err.message, "error");
  }
}

function openCurrentUserEditModal() {
  const u = window.currentUser ? window.currentUser.username : "admin";
  openEditProfileModal(u);
}

function openEditProfileModal(username) {
  const modal = document.getElementById("modal-edit-profile");
  if (!modal) return;
  document.getElementById("edit-profile-original-id").value = username;
  document.getElementById("edit-profile-username").value = username;
  const profile = window.cachedAdminUsers?.find(user => user.username === username) || window.currentUser;
  const managed = document.getElementById("managed-plex-link");
  managed.open = false;
  managed.hidden = window.currentUser?.role !== "admin" || !!profile?.has_plex_auth;
  document.getElementById("plex-home-pin").value = "";
  const alertEl = document.getElementById("edit-profile-alert");
  if (alertEl) alertEl.style.display = "none";

  const isSelf = window.currentUser && (!username || username === window.currentUser.username);
  const adminActions = document.getElementById("edit-profile-admin-actions");
  if (adminActions) {
    adminActions.hidden = isSelf || window.currentUser?.role !== "admin" || profile?.role === "admin";
    adminActions.style.display = adminActions.hidden ? "none" : "flex";
  }
  const accessButton = document.getElementById("edit-profile-access");
  if (accessButton) {
    accessButton.dataset.enabled = profile?.enabled ? "true" : "false";
    accessButton.textContent = profile?.enabled ? t("profile_disable_access", "Disable access") : t("btn_grant_access", "Grant Access");
  }
  const tokenSec = document.getElementById("user-api-tokens-section");
  const tokenBanner = document.getElementById("user-token-created-banner");
  const tokenAlert = document.getElementById("user-token-alert");
  if (tokenBanner) tokenBanner.style.display = "none";
  if (tokenAlert) tokenAlert.style.display = "none";
  const tokenInput = document.getElementById("user-token-name-input");
  if (tokenInput) tokenInput.value = "";

  if (tokenSec) {
    if (isSelf) {
      tokenSec.style.display = "block";
      loadUserAPITokens();
    } else {
      tokenSec.style.display = "none";
    }
  }

  modal.style.display = "flex";
}

async function toggleEditedProfileAccess() {
  const username = document.getElementById("edit-profile-original-id").value;
  const enabled = document.getElementById("edit-profile-access").dataset.enabled !== "true";
  await toggleUserStatus(username, enabled);
  closeEditProfileModal();
}

function closeEditProfileModal() {
  const modal = document.getElementById("modal-edit-profile");
  if (modal) modal.style.display = "none";
}

async function submitEditProfile(event) {
  if (event) event.preventDefault();
  const origId = document.getElementById("edit-profile-original-id").value;
  const newUsername = document.getElementById("edit-profile-username").value.trim();
  const alertEl = document.getElementById("edit-profile-alert");

  if (!newUsername) {
    if (alertEl) {
      alertEl.textContent = "Username cannot be empty";
      alertEl.style.display = "block";
    }
    return;
  }

  const endpoint = (window.currentUser?.role === "admin" && origId && origId !== window.currentUser.username)
    ? `/api/v1/admin/users/${encodeURIComponent(origId)}`
    : "/api/v1/user/profile";

  try {
    const res = await fetch(endpoint, {
      method: (endpoint.includes("/admin/users/") ? "PUT" : "POST"),
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ username: newUsername })
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to update profile");

    showToast("Profile updated successfully!", "success");
    closeEditProfileModal();

    if (window.currentUser && (origId === window.currentUser.username || !origId)) {
      window.currentUser.username = newUsername;
      const tag = document.getElementById("topbar-profile-tag");
      if (tag) tag.textContent = `@${newUsername}`;
    }

    loadDashboardData();
    loadAdminUsers();
  } catch (err) {
    if (alertEl) {
      alertEl.textContent = err.message;
      alertEl.style.display = "block";
    } else {
      showToast(err.message, "error");
    }
  }
}

async function loadUserAPITokens() {
  const listEl = document.getElementById("user-tokens-list");
  if (!listEl) return;
  try {
    const res = await fetch("/api/v1/user/tokens");
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to load tokens");

    const tokens = data.tokens || [];
    if (tokens.length === 0) {
      listEl.innerHTML = `
        <div style="font-size: 0.775rem; color: var(--text-muted); text-align: center; padding: 0.85rem; background: var(--bg-surface); border: 1px dashed var(--border-default); border-radius: var(--radius-sm);">
          No active API tokens. Generate one above to connect external manga reading apps.
        </div>
      `;
      return;
    }

    listEl.innerHTML = tokens.map(tok => {
      const lastUsed = tok.last_used_at ? new Date(tok.last_used_at).toLocaleDateString() : "Never used";
      return `
        <div style="display: flex; justify-content: space-between; align-items: center; padding: 0.5rem 0.65rem; background: var(--bg-surface); border: 1px solid var(--border-default); border-radius: var(--radius-sm); font-size: 0.775rem;">
          <div style="overflow: hidden; text-overflow: ellipsis; white-space: nowrap; margin-right: 0.5rem;">
            <div style="font-weight: 600; color: #fff;">${escapeHtml(tok.name || "Unnamed Token")}</div>
            <div style="font-size: 0.7rem; color: var(--text-muted); font-family: var(--font-mono);">Prefix: ${escapeHtml(tok.token_prefix)}... | Used: ${escapeHtml(lastUsed)}</div>
          </div>
          <button type="button" class="btn btn-xs btn-danger" onclick="revokeUserAPIToken('${escapeHtml(tok.token_hash)}')" title="Revoke Token" style="padding: 2px 7px; font-size: 0.7rem;">Revoke</button>
        </div>
      `;
    }).join("");
  } catch (err) {
    listEl.innerHTML = `<div style="font-size: 0.75rem; color: #f87171; padding: 0.5rem;">${escapeHtml(err.message)}</div>`;
  }
}

async function createUserAPIToken() {
  const input = document.getElementById("user-token-name-input");
  const alertEl = document.getElementById("user-token-alert");
  const banner = document.getElementById("user-token-created-banner");
  const newValInput = document.getElementById("user-token-new-val");
  const endpointUrlEl = document.getElementById("user-token-endpoint-url");
  if (alertEl) alertEl.style.display = "none";

  const name = (input ? input.value : "").trim();
  try {
    const res = await fetch("/api/v1/user/tokens", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name: name || "Default Token" })
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to create token");

    if (banner && newValInput) {
      newValInput.value = data.token;
      if (endpointUrlEl) {
        endpointUrlEl.textContent = window.location.origin + "/api/v1/scrobble";
      }
      banner.style.display = "block";
    }
    if (input) input.value = "";
    showToast("API token created successfully", "success");
    loadUserAPITokens();
  } catch (err) {
    if (alertEl) {
      alertEl.textContent = err.message;
      alertEl.style.display = "block";
    } else {
      showToast(err.message, "error");
    }
  }
}

function copyNewTokenValue(btn) {
  const input = document.getElementById("user-token-new-val");
  if (!input || !input.value) return;
  const targetBtn = btn || document.getElementById("btn-copy-new-token");
  copyToClipboard(input.value, targetBtn).then(
    () => showToast("Token copied to clipboard", "info"),
    () => {
      input.focus();
      input.select();
      showToast("Copy failed; select and copy the token manually.", "warning");
    }
  );
}

async function createUserAPIPin() {
  const button = document.getElementById("btn-create-user-pin");
  const input = document.getElementById("user-token-name-input");
  const alertEl = document.getElementById("user-token-alert");
  const banner = document.getElementById("user-token-pin-banner");
  const pinEl = document.getElementById("user-token-pin-val");
  const expiryEl = document.getElementById("user-token-pin-expiry");
  if (alertEl) alertEl.style.display = "none";
  if (banner) banner.style.display = "none";
  if (button) button.disabled = true;

  const name = (input ? input.value : "").trim();
  try {
    const res = await fetch("/api/v1/user/tokens/pin", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name })
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Could not generate pairing PIN");

    if (pinEl) {
      pinEl.dataset.rawPin = data.pin || "";
      pinEl.textContent = formatPairingPin(data.pin);
    }
    if (banner) banner.style.display = "block";
    startPinCountdown("user", expiryEl, data.expires_at, data.expires_in);
    showToast(window.DangoI18n?.t("api_pin_created_toast", "Pairing PIN generated (valid for 5 minutes)") || "Pairing PIN generated (valid for 5 minutes)", "success");
  } catch (err) {
    if (alertEl) {
      alertEl.textContent = err.message;
      alertEl.style.display = "block";
    } else {
      showToast(err.message, "error");
    }
  } finally {
    if (button) button.disabled = false;
  }
}

function copyUserPinValue(btn) {
  const pinEl = document.getElementById("user-token-pin-val");
  const raw = pinEl?.dataset?.rawPin || "";
  if (raw) copyTextToClipboard(raw, window.DangoI18n?.t("api_pin_copied_toast", "Pairing PIN copied") || "Pairing PIN copied", btn);
}

async function revokeUserAPIToken(tokenHash) {
  const confirmed = await showConfirmModal({
    title: "Revoke API Token",
    message: "Are you sure you want to revoke this API token? Any client or script using it will immediately lose access.",
    confirmText: "Revoke",
    isDanger: true
  });
  if (!confirmed) return;

  try {
    const res = await fetch(`/api/v1/user/tokens/${encodeURIComponent(tokenHash)}`, {
      method: "DELETE"
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to revoke token");

    showToast("API token revoked", "info");
    loadUserAPITokens();
  } catch (err) {
    showToast(err.message, "error");
  }
}


async function changeMyPassword() {
  const oldPass = (document.getElementById("user-curr-password")?.value || "").trim();
  const newPass = (document.getElementById("user-new-password")?.value || "").trim();

  if (!oldPass || !newPass) {
    showToast("Please enter both current and new password.", "error");
    return;
  }
  if (newPass.length < 8) {
    showToast("New password must be at least 8 characters.", "error");
    return;
  }

  try {
    const res = await fetch("/api/v1/user/password", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ old_password: oldPass, new_password: newPass })
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to update password");
    showToast("Your password was updated successfully!", "success");
    document.getElementById("user-curr-password").value = "";
    document.getElementById("user-new-password").value = "";
  } catch (err) {
    showToast("Password update failed: " + err.message, "error");
  }
}

async function saveSyncRules() {
  const getChecked = id => {
    const el = document.getElementById(id);
    return el ? el.checked : false;
  };
  const getVal = id => {
    const el = document.getElementById(id);
    return el ? el.value : "";
  };

  const threshold = parseFloat(getVal("rule-scrobble-threshold")) || 0.85;
  const genres = getVal("rule-excluded-genres")
    .split(",")
    .map(s => s.trim())
    .filter(s => s.length > 0);
  const tags = getVal("rule-excluded-tags")
    .split(",")
    .map(s => s.trim())
    .filter(s => s.length > 0);
  const collections = getVal("rule-excluded-collections")
    .split(",")
    .map(s => s.trim())
    .filter(s => s.length > 0);

  const scanModes = [];
  if (getChecked("scan-mode-webhook")) scanModes.push("webhook");
  if (getChecked("scan-mode-poll")) scanModes.push("poll");
  if (getChecked("scan-mode-periodic")) scanModes.push("periodic");

  const searchThresholdVal = parseInt(getVal("rule-search-threshold"));
  const searchThreshold = isNaN(searchThresholdVal) ? 85 : searchThresholdVal;

  const payload = {
    // 1. Fields
    rule_progress: getChecked("rule-sync-progress"),
    rule_status: getChecked("rule-sync-status"),
    watchlist_sync: getChecked("rule-watchlist-sync"),
    rule_user_rating: getChecked("rule-sync-ratings"),
    rule_rating_requires_completed: getChecked("rule-rating-req-completed"),
    rule_started_at: getChecked("rule-sync-dates"),
    rule_finished_at: getChecked("rule-sync-dates"),
    rule_update_dates_on_rewatch: getChecked("rule-update-dates-rewatch"),
    rule_update_dates_on_reread: getChecked("rule-update-dates-reread"),
    rule_repeats: getChecked("rule-sync-repeats"),

    // 2. Automations
    scrobble_threshold: threshold,
    auto_complete: getChecked("rule-auto-complete"),
    backfill_previous_episodes: getChecked("rule-backfill-previous-episodes"),
    poster_cache_retention_days: parseInt(getVal("rule-poster-cache-retention-days"), 10) || 90,
    auto_rewatch: getChecked("rule-auto-rewatch"),
    auto_resume_abandoned: getChecked("rule-auto-resume"),

    // 3. Triggers & Scanning
    scan_modes: scanModes,
    poll_interval: parseInt(getVal("scan-poll-interval")) || 60,
    scan_interval: parseInt(getVal("scan-periodic-interval")) || 86400,

    // 4. Matching & Filters
    search_fallback_threshold: searchThreshold,
    novel_catalog_lookup: getChecked("rule-novel-catalog-lookup"),
    novel_skip_missing_review: getChecked("rule-novel-skip-missing-review"),
    private_adult_anime: getChecked("rule-private-adult-anime"),
    private_adult_reading: getChecked("rule-private-adult-reading"),
    trakt_episode_suggestions: getChecked("rule-trakt-episode-suggestions"),
    anime_mappings_url: getVal("rule-anime-mappings-url").trim(),
    manga_mappings_url: getVal("rule-manga-mappings-url").trim(),
    mappings_url: getVal("rule-manga-mappings-url").trim(),
    excluded_genres: genres,
    excluded_tags: tags,
    excluded_collections: collections,

    // 5. System & Security
    dry_run: getChecked("rule-dry-run"),
    completed_retention: getVal("rule-completed-retention").trim() || "720h",
    dead_retention: getVal("rule-dead-retention").trim() || "720h",
    backup_retention_days: Number.isFinite(parseInt(getVal("rule-backup-retention"), 10)) ? parseInt(getVal("rule-backup-retention"), 10) : 30,
    rebuild_schedule: getVal("rule-rebuild-schedule").trim() || "0 4 * * 0"
  };

  if (window.currentUser && window.currentUser.role !== "admin") {
    for (const key of ["dry_run", "poster_cache_retention_days", "anime_mappings_url", "manga_mappings_url", "mappings_url", "completed_retention", "dead_retention", "backup_retention_days", "rebuild_schedule", "scan_modes", "poll_interval", "scan_interval"]) delete payload[key];
  }

  try {
    const res = await fetch("/api/v1/integrations/sync-options", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to save settings");

    const groupTimeline = getChecked("rule-group-timeline");
    groupTimelineMultiTrackers = groupTimeline;
    localStorage.setItem("dango_group_timeline", groupTimeline ? "true" : "false");
    const timelineChk = document.getElementById("chk-group-timeline");
    if (timelineChk) timelineChk.checked = groupTimeline;

    showToast(t("settings_saved", "Settings saved"), "success");
    loadSettings();
  } catch (err) {
    showToast(err.message, "error");
  }
}

async function loadSyncRouting(showNotice = false) {
  const container = document.getElementById("sync-routing-matrix");
  const refreshBtn = document.getElementById("btn-refresh-routing");
  const origHtml = refreshBtn ? refreshBtn.innerHTML : "";

  if (refreshBtn && showNotice) {
    refreshBtn.disabled = true;
    refreshBtn.innerHTML = `<span class="spinner-sm"></span> <span>Refreshing...</span>`;
  }

  try {
    const res = await fetch("/api/v1/sync/routing");
    if (!res.ok) {
      throw new Error(`Server returned ${res.status}`);
    }
    const data = await res.json();
    window.syncRoutingData = data || { libraries: [], routing: {} };
    if (!window.syncRoutingData.routing) {
      window.syncRoutingData.routing = {};
    }
    renderSyncRoutingMatrix();
    if (showNotice) {
      showToast("Library routing matrix refreshed successfully!", "success");
    }
  } catch (err) {
    console.error("Failed to load sync routing:", err);
    if (container && (!window.syncRoutingData || !window.syncRoutingData.libraries || window.syncRoutingData.libraries.length === 0)) {
      container.innerHTML = `<div class="sync-routing-empty">Unable to load libraries from media servers (${escapeHtml(err.message)}). Ensure Plex or Jellyfin is connected.</div>`;
    }
    if (showNotice) {
      showToast("Failed to refresh library routing: " + err.message, "error");
    }
  } finally {
    if (refreshBtn && showNotice) {
      refreshBtn.disabled = false;
      refreshBtn.innerHTML = origHtml;
    }
  }
}

function renderSyncRoutingMatrix() {
  const container = document.getElementById("sync-routing-matrix");
  if (!container) return;

  const data = window.syncRoutingData;
  const scopedLibraries = selectedRoutingLibraries(data);
  const hasApiSource = !!(data && (data.direct_video_trackers || Array.isArray(data.api_tokens)));
  renderWatchlistRouting();
  renderMangaReadingRouting();
  if (!data || ((!data.libraries || data.libraries.length === 0) && !hasApiSource)) {
    container.innerHTML = `
      <div class="sync-routing-empty">
        No media libraries detected yet. Connect Plex or Jellyfin in
        <a href="#connections" onclick="switchTab('connections')" style="color: var(--color-primary); text-decoration: underline;">Connections</a>
        to discover your libraries and configure routing rules.
      </div>
    `;
    return;
  }

  const connectedTrackers = Array.isArray(data.connected_trackers) ? data.connected_trackers : [];
  const hasConnectedTrackers = connectedTrackers.length > 0;

  const fallbackTrackers = [
    { id: "anilist", name: "AniList", media_types: ["anime", "manga", "novel"] },
    { id: "myanimelist", name: "MyAnimeList", media_types: ["anime", "manga", "novel"] },
    { id: "simkl", name: "Simkl", media_types: ["anime", "show", "movie"] },
    { id: "trakt", name: "Trakt", media_types: ["show", "movie", "anime"] }
  ];
  const discoveredTrackers = typeof getRegisteredProvidersByRole === "function"
    ? getRegisteredProvidersByRole("tracker", []).map(p => ({
        id: p.id,
        name: p.display_name || p.id,
        media_types: Array.isArray(p.capabilities?.media_types) ? p.capabilities.media_types : []
      }))
    : [];
  const allTrackers = discoveredTrackers.length > 0 ? [...discoveredTrackers] : [...fallbackTrackers];
  const trackerIds = new Set(allTrackers.map(tr => tr.id));
  const ensureTrackerEntry = rawId => {
    const id = String(rawId || "").trim().toLowerCase();
    if (!id || trackerIds.has(id)) return;
    trackerIds.add(id);
    allTrackers.push({
      id,
      name: typeof getProviderDisplayName === "function" ? getProviderDisplayName(id) : id,
      media_types: []
    });
  };
  connectedTrackers.forEach(ensureTrackerEntry);
  (Array.isArray(data.libraries) ? data.libraries : []).forEach(lib => {
    (lib.trackers || []).forEach(ensureTrackerEntry);
    const routed = data.routing && data.routing[lib.route_key || lib.name || lib.id];
    if (Array.isArray(routed)) routed.forEach(ensureTrackerEntry);
  });
  scopedLibraries.forEach(lib => {
    (lib.trackers || []).forEach(ensureTrackerEntry);
    const routed = data.routing && data.routing[lib.route_key || lib.name || lib.id];
    if (Array.isArray(routed)) routed.forEach(ensureTrackerEntry);
  });

  let html = "";

  if (!hasConnectedTrackers) {
    const trackerLabelList = allTrackers.map(tr => escapeHtml(tr.name)).join(", ");
    html += `
      <div class="sync-routing-notice-box" style="background: rgba(234, 179, 8, 0.08); border: 1px solid rgba(234, 179, 8, 0.25); border-radius: var(--radius-sm); padding: 0.75rem 1rem; margin-bottom: 1.25rem; font-size: 0.8125rem; color: var(--text-secondary); display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; flex-wrap: wrap;">
        <div>
          <strong style="color: #eab308;">No trackers connected:</strong> Connect ${trackerLabelList} in <a href="#connections" onclick="switchTab('connections');" style="color: var(--color-primary); text-decoration: underline;">Connections / Trackers</a> to route library and reading events.
        </div>
      </div>
    `;
  }

  function offersTracker(lib, tracker) {
    if (lib.server === "api") {
      const kind = lib.api_kind || (lib.route_key === MANGA_READING_ROUTING_KEY ? "reading" : (lib.route_key === "__api_anime__" ? "anime" : "video"));
      if (kind === "reading") {
        if (tracker.media_types?.length) {
          return tracker.media_types.includes("manga") || tracker.media_types.includes("novel");
        }
        return ["anilist", "myanimelist"].includes(tracker.id);
      }
      if (kind === "anime") {
        if (tracker.media_types?.length) return tracker.media_types.includes("anime");
        return ["anilist", "myanimelist", "simkl", "trakt"].includes(tracker.id);
      }
      if (tracker.media_types?.length) return tracker.media_types.includes("show") || tracker.media_types.includes("movie");
      return ["simkl", "trakt"].includes(tracker.id);
    }
    const active = data.routing?.[lib.route_key || lib.name || lib.id] || lib.trackers || [];
    if (connectedTrackers.includes(tracker.id) || active.includes(tracker.id) || !tracker.media_types?.length) return true;
    if (lib.is_anime) return tracker.media_types.includes("anime");
    if (/movie/i.test(lib.type)) return tracker.media_types.includes("movie");
    if (/show|series/i.test(lib.type)) return tracker.media_types.includes("show");
    return tracker.media_types.some(type => ["anime", "show", "movie"].includes(type));
  }
  const visibleTrackers = allTrackers.filter(tracker => scopedLibraries.some(lib => offersTracker(lib, tracker)));

  const selectedConn = window.syncRoutingSelection?.connection || "";
  if (selectedConn.startsWith("api:") && selectedConn !== "api:scrobble") {
    const tokenHash = selectedConn.slice(4);
    const scopes = apiTokenScopesFor(data, tokenHash);
    html += `
      <div class="api-scope-controls" data-token-hash="${escapeHtml(tokenHash)}">
        <div class="api-scope-toggles">
          <label class="api-scope-toggle">
            <input type="checkbox" ${scopes.video ? "checked" : ""} onchange="toggleApiTokenScope('${escapeHtml(tokenHash)}', 'video', this.checked, this)">
            <span>${escapeHtml(t("routing_api_scope_video", "Video (Anime / TV & Movies)"))}</span>
          </label>
          <label class="api-scope-toggle">
            <input type="checkbox" ${scopes.reading ? "checked" : ""} onchange="toggleApiTokenScope('${escapeHtml(tokenHash)}', 'reading', this.checked, this)">
            <span>${escapeHtml(t("routing_api_scope_reading", "Reading"))}</span>
          </label>
        </div>
        <div class="api-scope-help">${escapeHtml(t("routing_api_modes_help", "Choose which activity types this API key accepts. Dango automatically distinguishes anime, series/movies, and reading from IDs or payload fields."))}</div>
      </div>
    `;
  }

  if (!scopedLibraries.length) html += `<div class="sync-routing-empty">${escapeHtml(t("routing_empty_connection","No playback libraries are available for this connection."))}</div>`;
  scopedLibraries.forEach(lib => {
    const libName = lib.name || lib.id;
    const serverClass = (lib.server || "media").toLowerCase();
    const typeLabel = lib.type === "reading"
      ? t("library_reading", "Reading")
      : lib.type === "anime"
        ? "Anime"
        : (lib.type && /show|series/i.test(lib.type))
          ? "TV"
          : (lib.type && /movie/i.test(lib.type))
            ? t("routing_movies", "Movies")
            : (lib.type || t("routing_mixed", "Mixed"));
    const isAnime = !!lib.is_anime;

    const routeKey = lib.route_key || libName;
    const fallbackKey = lib.api_fallback_key || routeKey;
    const defaultActive = lib.server === "api"
      ? (lib.api_kind === "reading"
        ? (data.routing?.[fallbackKey] || ["anilist", "myanimelist"].filter(id => connectedTrackers.includes(id)))
        : (data.routing?.[fallbackKey] || data.direct_video_trackers?.[fallbackKey] || []))
      : (lib.trackers || []);
    const activeTrackers = (data.routing && data.routing[routeKey]) || defaultActive;
    const availableForRow = (lib.server === "api" && lib.api_kind !== "reading")
      ? (data.direct_video_trackers?.[fallbackKey] || [])
      : connectedTrackers;

    const offeredForRow = lib.server === "api"
      ? visibleTrackers.filter(tracker => offersTracker(lib, tracker))
      : visibleTrackers;
    const trackerPillsHtml = offeredForRow.map(tracker => {
      if (!offersTracker(lib, tracker)) return '<span class="routing-empty-slot" aria-hidden="true"></span>';
      return routingTrackerButton(tracker, availableForRow, activeTrackers);
    }).join("");

    const rowHtml = `
      <div class="sync-routing-row" data-lib="${escapeHtml(routeKey)}">
        <div class="sync-routing-lib-info">
          <span class="sync-routing-badge-server ${serverClass}">${lib.server === "silo" ? Icons.silo : ""}${escapeHtml(lib.server === "api" ? "API" : (lib.server || "media"))}</span>
          <span class="sync-routing-lib-name" title="${escapeHtml(libName)}">${escapeHtml(libName)}</span>
          <span class="sync-routing-badge-type ${isAnime ? 'anime' : ''}">${escapeHtml(typeLabel)}</span>
        </div>
        <div class="sync-routing-trackers" style="--routing-columns:${offeredForRow.length}">
          ${trackerPillsHtml}
        </div>
      </div>
    `;
    html += lib.server === "api" && lib.api_kind === "reading"
      ? `<div class="sync-routing-reading-group">${rowHtml}</div>`
      : rowHtml;
  });

  container.innerHTML = html;
}

function renderMangaReadingRouting() {
  const container = document.getElementById("sync-routing-reading");
  if (!container) return;
  const data = window.syncRoutingData || { routing: {}, connected_trackers: [] };
  const connected = Array.isArray(data.connected_trackers) ? data.connected_trackers : [];
  const video = document.getElementById("sync-routing-direct-video");
  if (video) {
    const rows = [["__api_anime__", "Anime"], ["__api_video__", t("profile_video","Series and movies")]];
    video.innerHTML = rows.map(([key, label]) => {
      const eligible = data.direct_video_trackers?.[key] || [];
      const active = data.routing?.[key] || eligible;
      const choices = typeof getRegisteredProvidersByRole === "function"
        ? getRegisteredProvidersByRole("tracker", []).filter(p => p.capabilities?.media_types?.some(type => key === "__api_anime__" ? type === "anime" : ["show","movie"].includes(type))).map(p => p.id) : [];
      const ids = [...new Set([...(choices.length ? choices : key === "__api_anime__" ? ["anilist","myanimelist","trakt","simkl"] : ["trakt","simkl"]), ...eligible])];
      return `<div class="sync-routing-row" data-lib="${key}">
        <div class="sync-routing-lib-info"><span class="sync-routing-lib-name">${escapeHtml(label)}</span></div>
        <div class="sync-routing-trackers" style="--routing-columns:${ids.length}">${ids.map(id => routingTrackerButton({id, name:getProviderDisplayName(id)},eligible,active)).join("")}</div></div>`;
    }).join("");
  }
  const fallbackReading = [
    { id: "anilist", name: "AniList" },
    { id: "myanimelist", name: "MyAnimeList" },
  ];
  const readingFromCatalog = typeof getRegisteredProvidersByRole === "function"
    ? getRegisteredProvidersByRole("tracker", [])
        .filter(p => Array.isArray(p.capabilities?.media_types) && (p.capabilities.media_types.includes("manga") || p.capabilities.media_types.includes("novel")))
        .map(p => ({ id: p.id, name: p.display_name || p.id }))
    : [];
  const trackers = readingFromCatalog.length > 0 ? readingFromCatalog : fallbackReading;
  const saved = data.routing?.[MANGA_READING_ROUTING_KEY];
  const active = Array.isArray(saved)
    ? saved
    : trackers.map(tr => tr.id).filter(name => connected.includes(name));

  container.innerHTML = `
    <div class="sync-routing-row" data-lib="${MANGA_READING_ROUTING_KEY}">
      <div class="sync-routing-lib-info">
        <span class="sync-routing-lib-name">${escapeHtml(t("library_reading", "Reading"))}</span>
      </div>
      <div class="sync-routing-trackers" style="--routing-columns:${trackers.length}">
        ${trackers.map(tracker => routingTrackerButton(tracker, connected, active)).join("")}
      </div>
    </div>
  `;
}

function routingTrackerButton(tracker, connected, active) {
  const available = connected.includes(tracker.id);
  const pressed = available && active.includes(tracker.id);
  const title = available
    ? t(pressed ? "routing_active" : "routing_inactive", pressed ? "{tracker}: active (click to disable)" : "{tracker}: disabled (click to enable)", {tracker: tracker.name})
    : t("routing_not_connected", "{tracker}: account not connected in Trackers", {tracker: tracker.name});
  const iconKey = tracker.id === "myanimelist" ? "mal" : tracker.id;
  const icon = Object.hasOwn(Icons, iconKey) ? Icons[iconKey] : escapeHtml(tracker.name.slice(0, 2).toUpperCase());
  return `<button type="button" class="tracker-pill-chip ${pressed ? "active" : ""} ${available ? "" : "disconnected"}"
    data-tracker="${escapeHtml(tracker.id)}" aria-label="${escapeHtml(tracker.name)}" aria-pressed="${pressed}"
    title="${escapeHtml(title)}" onclick="toggleRoutingTracker(this.closest('[data-lib]').dataset.lib, this.dataset.tracker)">
    <span class="routing-tracker-icon" aria-hidden="true">${icon}</span>
    <span class="routing-tracker-label">${escapeHtml(tracker.name)}</span>
  </button>`;
}

function routingConnectionKey(library) {
  return `${library.server || 'media'}:${library.connection_id || 'legacy'}`;
}
function apiTokenScopesFor(data, tokenHash) {
  const saved = data?.api_token_scopes?.[tokenHash];
  return {
    video: saved && typeof saved.video === "boolean" ? saved.video : true,
    reading: saved && typeof saved.reading === "boolean" ? saved.reading : true,
  };
}
function apiRoutingLibraries(data) {
  if (!data || (!data.direct_video_trackers && !Array.isArray(data.api_tokens))) return [];
  const readingKey = typeof MANGA_READING_ROUTING_KEY === "string" ? MANGA_READING_ROUTING_KEY : "__manga_reading__";
  const tokens = Array.isArray(data.api_tokens) ? data.api_tokens.filter(tok => tok && tok.token_hash) : [];
  const makeRows = (connectionId, label, tokenHash) => {
    const scopes = tokenHash ? apiTokenScopesFor(data, tokenHash) : { video: true, reading: true };
    const rows = [];
    if (scopes.video) {
      const animeKey = tokenHash ? `api:${tokenHash}:anime` : "__api_anime__";
      const videoKey = tokenHash ? `api:${tokenHash}:video` : "__api_video__";
      rows.push(
        { server: "api", connection_id: connectionId, connection_label: label, token_hash: tokenHash, api_kind: "anime", api_fallback_key: "__api_anime__", id: animeKey, route_key: animeKey, name: "Anime", type: "anime", is_anime: true },
        { server: "api", connection_id: connectionId, connection_label: label, token_hash: tokenHash, api_kind: "video", api_fallback_key: "__api_video__", id: videoKey, route_key: videoKey, name: t("profile_video", "Series and movies"), type: "show", is_anime: false },
      );
    }
    if (scopes.reading) {
      const readKey = tokenHash ? `api:${tokenHash}:reading` : readingKey;
      rows.push(
        { server: "api", connection_id: connectionId, connection_label: label, token_hash: tokenHash, api_kind: "reading", api_fallback_key: readingKey, id: readKey, route_key: readKey, name: t("library_reading", "Reading"), type: "reading", is_anime: false },
      );
    }
    return rows;
  };
  if (!tokens.length) return makeRows("scrobble", "API", "");
  return tokens.flatMap(tok => {
    const label = String(tok.name || tok.token_prefix || tok.token_hash.slice(0, 8)).trim();
    return makeRows(tok.token_hash, `API · ${label}`, tok.token_hash);
  });
}
function selectedRoutingLibraries(data) {
  const apiLibraries = apiRoutingLibraries(data);
  const libraries = [...(data?.libraries || []), ...apiLibraries];
  const connections = new Map();
  for (const library of (data?.libraries || [])) {
    const key = routingConnectionKey(library);
    if (!connections.has(key)) connections.set(key, library);
  }
  for (const connection of data?.connections || []) {
    connections.set(`${connection.server}:${connection.id}`, {server:connection.server,connection_id:connection.id,server_url:connection.server_url});
  }
  const tokens = Array.isArray(data?.api_tokens) ? data.api_tokens.filter(tok => tok && tok.token_hash) : [];
  for (const tok of tokens) {
    const label = String(tok.name || tok.token_prefix || tok.token_hash.slice(0, 8)).trim();
    const key = `api:${tok.token_hash}`;
    if (!connections.has(key)) connections.set(key, { server: "api", connection_id: tok.token_hash, connection_label: `API · ${label}` });
  }
  if (!tokens.length && data?.direct_video_trackers && !connections.has("api:scrobble")) {
    connections.set("api:scrobble", { server: "api", connection_id: "scrobble", connection_label: "API" });
  }
  const selection = window.syncRoutingSelection || (window.syncRoutingSelection = {});
  if (!connections.has(selection.connection)) selection.connection = connections.keys().next().value || '';
  const scoped = libraries.filter(lib => routingConnectionKey(lib) === selection.connection);
  const connectionSelect = document.getElementById('routing-connection-filter');
  if (connectionSelect) {
    connectionSelect.innerHTML = [...connections].map(([key, lib]) => {
      if (lib.connection_label) return `<option value="${escapeHtml(key)}">${escapeHtml(lib.connection_label)}</option>`;
      const name = { plex:'Plex', jellyfin:'Jellyfin', silo:'Silo', api:'API' }[lib.server] || lib.server || 'Media';
      return `<option value="${escapeHtml(key)}">${escapeHtml(name + (lib.server_url ? ' · ' + lib.server_url : ''))}</option>`;
    }).join('');
    connectionSelect.value = selection.connection;
    connectionSelect.disabled = !connections.size;
  }
  const directSection = document.getElementById('sync-routing-direct-video')?.closest?.('.sync-routing-section');
  if (directSection) directSection.hidden = Boolean(data && (data.direct_video_trackers || tokens.length));
  const preference = document.getElementById('routing-warn-overlap');
  if (preference) preference.checked = data?.warn_source_overlap !== false;
  return scoped;
}
function changeRoutingConnection(value) {
  window.syncRoutingSelection = { connection:value };
  renderSyncRoutingMatrix();
}

function currentWatchlistConnection() {
  return (window.syncRoutingData?.connections || []).find(c => `${c.server}:${c.id}` === window.syncRoutingSelection?.connection);
}
function watchlistPolicyValues(p) {
  return JSON.stringify([!!p.enabled, !!p.anime_only, [...(p.trackers || [])].sort()]);
}
function renderWatchlistRouting() {
  const panel = document.getElementById('routing-watchlist-panel');
  if (!panel) return;
  const connection = currentWatchlistConnection();
  panel.hidden = !connection?.watchlist_supported;
  if (panel.hidden) { panel.innerHTML = ''; return; }
  const saved = connection.watchlist || { enabled:false, anime_only:false, trackers:[], revision:0 };
  const drafts = window.watchlistRoutingDrafts || (window.watchlistRoutingDrafts = {});
  const draft = drafts[connection.id] || (drafts[connection.id] = {...saved, trackers:[...(saved.trackers || [])]});
  const dirty = watchlistPolicyValues(draft) !== watchlistPolicyValues(saved);
  const connected = window.syncRoutingData.connected_trackers || [];
  const supportedDestinations = window.syncRoutingData.watchlist_trackers || [];
  const destinations = [...new Set([...supportedDestinations, ...(saved.trackers || [])])];
  const run = connection.watchlist_status || {status:'never'};
  const result = run.result || {};
  const statusLabels = {
    never:t('watchlist_status_never','No imports yet'), completed:t('watchlist_status_completed','Import completed'),
    partial:t('watchlist_status_partial','More pages to import'), failed:t('watchlist_status_failed','Import needs attention')
  };
  const entries = (run.entries || []).filter(e => e.diagnostic || ['review','rejected','suppressed'].includes(e.decision));
  panel.innerHTML = `
    <h3>${escapeHtml(t('watchlist_connection_title','Watchlist of this connection'))}</h3>
    <p class="text-muted">${escapeHtml(t('watchlist_connection_help','Import pending titles using this connection’s saved profile. Watchlist routes are independent of playback libraries.'))}</p>
    <div class="watchlist-options">
      <label><input id="watchlist-import-enabled" type="checkbox" ${draft.enabled?'checked':''} onchange="setWatchlistDraft('enabled',this.checked)">${escapeHtml(t('watchlist_enable','Import to Dango'))}</label>
      <label><input type="checkbox" ${draft.anime_only?'checked':''} onchange="setWatchlistDraft('anime_only',this.checked)">${escapeHtml(t('watchlist_anime_only','Anime only'))}</label>
    </div>
    <p class="watchlist-help">${escapeHtml(t('watchlist_local_help','Without destinations, titles stay only in Dango. Existing progress, ratings and list states are preserved.'))}</p>
    <h4>${escapeHtml(t('watchlist_destinations','Optional watchlist destinations'))}</h4>
    <p class="watchlist-help">${escapeHtml(t('watchlist_destinations_help','Send pending titles to compatible trackers (AniList/MAL for anime; Trakt/Simkl for anime, series, and movies).'))}</p>
    <div class="sync-routing-trackers">${destinations.map(id => {
      const selected = draft.trackers.includes(id), available = connected.includes(id) && supportedDestinations.includes(id);
      const name = typeof getProviderDisplayName==='function' ? getProviderDisplayName(id) : id;
      return `<button type="button" class="tracker-pill-chip ${selected?'active':''} ${available?'':'disconnected'}" data-tracker="${escapeHtml(id)}" aria-pressed="${selected}" title="${escapeHtml(available ? t(selected?'routing_active':'routing_inactive',selected?'{tracker}: active (click to disable)':'{tracker}: disabled (click to enable)',{tracker:name}) : t('routing_not_connected','{tracker}: account not connected in Trackers',{tracker:name}))}" ${!available&&!selected?'disabled':''} onclick="toggleWatchlistDestination('${escapeHtml(id)}')"><span class="tracker-chip-indicator"></span>${escapeHtml(name)}</button>`;
    }).join('')}</div>
    <div class="watchlist-actions">
      <button type="button" class="btn btn-primary" ${dirty?'':'disabled'} onclick="saveWatchlistRouting(this)">${escapeHtml(t('watchlist_save','Save watchlist settings'))}</button>
      <button type="button" class="btn btn-secondary" ${!saved.enabled||dirty?'disabled':''} onclick="importConnectionWatchlist(this)">${escapeHtml(run.status==='partial'?t('watchlist_continue','Continue import'):t('watchlist_import_now','Import now'))}</button>
      ${dirty?`<span class="text-muted">${escapeHtml(t('watchlist_save_first','Save changes before importing.'))}</span>`:''}
    </div>
    <div class="watchlist-run-status" role="status">
      <strong>${escapeHtml(statusLabels[run.status] || statusLabels.never)}</strong>
      ${run.status!=='never'?`<p>${escapeHtml(t('watchlist_run_counts','{checked} checked · {created} added to Dango · {queued} queued · {reviews} reviews',{checked:Number(result.items_checked)||0,created:Number(result.local_created)||0,queued:Number(result.tasks_queued)||0,reviews:Number(result.reviews_created)||0}))}</p>`:''}
      ${run.error?`<details><summary>${escapeHtml(t('watchlist_last_error','Last import details'))}</summary><p>${escapeHtml(run.error)}</p></details>`:''}
      ${entries.length?`<details><summary>${escapeHtml(t('watchlist_entry_details','Recent entry details'))}</summary><ul>${entries.map(e=>`<li><strong>${escapeHtml(e.title)}</strong><span>${escapeHtml(e.diagnostic || e.decision)}</span>${e.decision==='review'?`<button type="button" class="btn btn-sm btn-secondary" onclick="switchTab('review')">${escapeHtml(t('watchlist_open_review','Open review queue'))}</button>`:''}</li>`).join('')}</ul></details>`:''}
    </div>`;
}
function setWatchlistDraft(field, value) {
  const connection = currentWatchlistConnection(); if (!connection) return;
  window.watchlistRoutingDrafts[connection.id][field] = value;
  renderWatchlistRouting();
}
function toggleWatchlistDestination(id) {
  const connection = currentWatchlistConnection(); if (!connection) return;
  const draft = window.watchlistRoutingDrafts[connection.id];
  draft.trackers = draft.trackers.includes(id) ? draft.trackers.filter(name=>name!==id) : [...draft.trackers,id];
  renderWatchlistRouting();
}
async function saveWatchlistRouting(button) {
  const connection=currentWatchlistConnection(); if(!connection)return;
  button.disabled=true;
  try {
    const response=await fetch('/api/v1/sync/routing',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({watchlist:window.watchlistRoutingDrafts[connection.id]})});
    const body=await response.json();if(!response.ok)throw new Error(body.error || `HTTP ${response.status}`);
    delete window.watchlistRoutingDrafts[connection.id];
    await loadSyncRouting();
    showToast(t('settings_saved','Settings saved'),'success');
  } catch(error) {showToast(error.message,'error');button.disabled=false;}
}
async function importConnectionWatchlist(button) {
  const connection=currentWatchlistConnection();if(!connection)return;
  button.disabled=true;
  try {
    const response=await fetch(`/api/v1/sync/watchlist?connection_id=${encodeURIComponent(connection.id)}`,{method:'POST'});
    const body=await response.json();if(!response.ok)throw new Error(body.error || `HTTP ${response.status}`);
    showToast(body.has_more?t('watchlist_status_partial','More pages to import'):t('watchlist_status_completed','Import completed'),'success');
    await loadSyncRouting();
  } catch(error) {showToast(error.message,'error');await loadSyncRouting();}
  finally {button.disabled=false;}
}

async function saveRoutingOverlapWarning(enabled, checkbox) {
  const data = window.syncRoutingData;
  if (!data) return;
  const previous = data.warn_source_overlap !== false;
  if (checkbox) checkbox.disabled = true;
  try {
    const response = await fetch('/api/v1/sync/routing', {method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({warn_source_overlap:enabled})});
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    data.warn_source_overlap = enabled;
  } catch (err) {
    if (checkbox) checkbox.checked = previous;
    showToast(err.message, 'error');
  } finally { if (checkbox) checkbox.disabled = false; }
}

function libraryRouteOverlaps(data, routeKey, tracker) {
  const libraries = data.libraries || [];
  if (routeKey === "__api_anime__" || routeKey === "__api_video__" || (routeKey.startsWith("api:") && (routeKey.endsWith(":anime") || routeKey.endsWith(":video")))) {
    const wantAnime = routeKey === "__api_anime__" || routeKey.endsWith(":anime");
    return libraries.filter(lib => {
      if (Boolean(lib.is_anime) !== wantAnime) return false;
      const routes = data.routing?.[lib.route_key || lib.name || lib.id] || lib.trackers || [];
      return routes.includes(tracker);
    }).map(lib => `${lib.server}: ${lib.name}`);
  }
  const own = libraries.find(lib => (lib.route_key || lib.name || lib.id) === routeKey);
  if (!own) return [];
  const overlaps = libraries.filter(lib => {
    if (lib === own || (lib.server === own.server && lib.connection_id === own.connection_id)) return false;
    if (Boolean(lib.is_anime) !== Boolean(own.is_anime)) return false;
    if (own.type && lib.type && own.type !== "mixed" && lib.type !== "mixed" && /movie/i.test(own.type) !== /movie/i.test(lib.type)) return false;
    const routes = data.routing?.[lib.route_key || lib.name || lib.id] || lib.trackers || [];
    return routes.includes(tracker);
  }).map(lib => `${lib.server}: ${lib.name}`);
  if (data && (data.direct_video_trackers || Array.isArray(data.api_tokens))) {
    const suffix = own.is_anime ? "anime" : "video";
    const apiKey = own.is_anime ? "__api_anime__" : "__api_video__";
    const tokens = Array.isArray(data.api_tokens) ? data.api_tokens.filter(tok => tok?.token_hash) : [];
    if (tokens.length) {
      for (const tok of tokens) {
        const scopes = data.api_token_scopes?.[tok.token_hash];
        if (scopes && scopes.video === false) continue;
        const tokenKey = `api:${tok.token_hash}:${suffix}`;
        const tokenRoutes = data.routing?.[tokenKey] || data.routing?.[apiKey] || data.direct_video_trackers?.[apiKey] || [];
        if (tokenRoutes.includes(tracker)) {
          overlaps.push(`API · ${tok.name || tok.token_prefix || tok.token_hash.slice(0, 8)}: ${own.is_anime ? "Anime" : t("profile_video", "Series and movies")}`);
        }
      }
    } else {
      const apiRoutes = data.routing?.[apiKey] || data.direct_video_trackers?.[apiKey] || [];
      if (apiRoutes.includes(tracker)) {
        overlaps.push(`api: ${own.is_anime ? "Anime" : t("profile_video", "Series and movies")}`);
      }
    }
  }
  return overlaps;
}

async function toggleRoutingTracker(libName, trackerId) {
  if (!window.syncRoutingData) {
    window.syncRoutingData = { libraries: [], routing: {}, connected_trackers: [] };
  }
  if (!window.syncRoutingData.routing) {
    window.syncRoutingData.routing = {};
  }

  const connectedTrackers = Array.isArray(window.syncRoutingData.connected_trackers)
    ? window.syncRoutingData.connected_trackers
    : [];

  const apiFallbackKey = (libName === "__api_anime__" || (libName.startsWith("api:") && libName.endsWith(":anime")))
    ? "__api_anime__"
    : (libName === "__api_video__" || (libName.startsWith("api:") && libName.endsWith(":video")))
      ? "__api_video__"
      : (libName === MANGA_READING_ROUTING_KEY || (libName.startsWith("api:") && libName.endsWith(":reading")))
        ? MANGA_READING_ROUTING_KEY
        : "";
  const isDirectVideo = apiFallbackKey === "__api_anime__" || apiFallbackKey === "__api_video__";

  if (!(isDirectVideo ? window.syncRoutingData.direct_video_trackers?.[apiFallbackKey] || [] : connectedTrackers).includes(trackerId)) {
    const displayName = typeof getProviderDisplayName === "function" ? getProviderDisplayName(trackerId) : trackerId;
    showToast(`${displayName} is not connected. Connect account in Trackers first to enable routing.`, "warning");
    return;
  }

  let current = window.syncRoutingData.routing[libName];
  if (!current) {
    if (isDirectVideo) {
      current = [...(window.syncRoutingData.routing?.[apiFallbackKey] || window.syncRoutingData.direct_video_trackers?.[apiFallbackKey] || [])];
    } else if (apiFallbackKey === MANGA_READING_ROUTING_KEY) {
      current = [...(window.syncRoutingData.routing?.[MANGA_READING_ROUTING_KEY] || ["anilist", "myanimelist"].filter(name => connectedTrackers.includes(name)))];
    } else {
      const lib = (window.syncRoutingData.libraries || []).find(l => (l.route_key || l.name || l.id) === libName);
      current = lib && lib.trackers ? [...lib.trackers] : [];
    }
  } else {
    current = [...current];
  }

  const previous = [...current];
  let rememberWarning = false;
  const idx = current.indexOf(trackerId);
  if (idx >= 0) {
    current.splice(idx, 1);
  } else {
    const overlaps = libraryRouteOverlaps(window.syncRoutingData, libName, trackerId);
    if (overlaps.length && window.syncRoutingData.warn_source_overlap !== false) {
      const confirmed = await showConfirmModal({
        title: t("library_overlap_title", "Possible duplicate source"),
        message: t("routing_overlap_message", "Another source already sends this tracker updates. Enable this library too?") + "\n\n" + overlaps.join("\n"),
        confirmText: t("library_overlap_confirm", "Enable anyway"),
        checkboxLabel: t("routing_dont_ask", "Don't ask again")
      });
      if (!confirmed) return;
      rememberWarning = !!document.getElementById('modal-confirm-option')?.checked;
    }
    current.push(trackerId);
  }

  window.syncRoutingData.routing[libName] = current;

  // Optimistically toggle active class on the clicked chip
  const selector = `.sync-routing-row[data-lib="${CSS.escape(libName)}"]`;
  const rows = typeof document.querySelectorAll === "function"
    ? [...document.querySelectorAll(selector)]
    : [document.querySelector(selector)].filter(Boolean);
  for (const row of rows) {
    const chip = row.querySelector(`.tracker-pill-chip[data-tracker="${trackerId}"]`);
    if (chip) {
      const isNowActive = current.includes(trackerId);
      chip.classList.toggle("active", isNowActive);
      chip.setAttribute("aria-pressed", String(isNowActive));
      chip.title = t(isNowActive ? "routing_active" : "routing_inactive", isNowActive ? "{tracker}: active (click to disable)" : "{tracker}: disabled (click to enable)", {tracker: chip.getAttribute("aria-label")});
    }
  }

  try {
    const res = await fetch("/api/v1/sync/routing", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ route_updates: { [libName]: current }, ...(rememberWarning ? {warn_source_overlap:false} : {}) })
    });
    if (!res.ok) {
      throw new Error(`Server returned ${res.status}`);
    }
    if (rememberWarning) {
      window.syncRoutingData.warn_source_overlap = false;
      const preference = document.getElementById('routing-warn-overlap');
      if (preference) preference.checked = false;
    }
  } catch (err) {
    window.syncRoutingData.routing[libName] = previous;
    renderSyncRoutingMatrix();
    console.error("Failed to save sync routing:", err);
    showToast("Failed to save routing change: " + err.message, "error");
  }
}

async function toggleApiTokenScope(tokenHash, scope, enabled, checkbox) {
  if (!tokenHash || (scope !== "video" && scope !== "reading")) return;
  const data = window.syncRoutingData || (window.syncRoutingData = {});
  const scopes = data.api_token_scopes || (data.api_token_scopes = {});
  const prev = { ...(scopes[tokenHash] || {}) };
  scopes[tokenHash] = { ...prev, [scope]: !!enabled };
  if (checkbox) checkbox.disabled = true;
  renderSyncRoutingMatrix();
  try {
    const res = await fetch("/api/v1/sync/routing", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ api_token_scopes: { [tokenHash]: { [scope]: !!enabled } } })
    });
    if (!res.ok) throw new Error(`Server returned ${res.status}`);
  } catch (err) {
    scopes[tokenHash] = prev;
    renderSyncRoutingMatrix();
    showToast("Failed to update API key scope: " + err.message, "error");
  } finally {
    if (checkbox) checkbox.disabled = false;
  }
}

function updateSharedTrackerForms() {
  const sharedMember = window.currentUser?.role !== "admin" && window.profileOAuthMode !== "isolated";
  for (const tracker of ["simkl", "trakt"]) {
    for (const suffix of ["developer-help", "dev-creds"]) {
      const element = document.getElementById(`${tracker}-${suffix}`);
      if (element) element.style.display = sharedMember ? "none" : "";
    }
    const help = document.getElementById(`${tracker}-shared-help`);
    if (help) help.style.display = sharedMember ? "block" : "none";
  }
}

async function saveProfileOAuthMode(mode) {
  try {
    const res = await fetch("/api/v1/integrations/sync-options", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ profile_oauth_mode: mode })
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to update member OAuth mode");
    window.profileOAuthMode = mode;
    updateSharedTrackerForms();
    showToast(mode === "isolated" ? "Member Mode: Custom Keys Required" : "Member Mode: Shared Server App (1-Click)", "success");
  } catch (err) {
    showToast(err.message, "error");
  }
}

async function triggerRebuildMappings(type = "manga") {
  const inputId = (type === "anime") ? "rule-anime-mappings-url" : "rule-manga-mappings-url";
  const defaultUrl = (type === "anime")
    ? DEFAULT_ANIME_MAPPINGS_URL
    : "https://github.com/dango-service/community-mapping/releases/latest/download/mapping.lean.json";
  const url = (document.getElementById(inputId)?.value || "").trim() || defaultUrl;

  try {
    const res = await fetch("/api/v1/mappings/rebuild", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ type, source_url: url })
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Failed to trigger mappings rebuild");
    showToast(data.message || `${type.toUpperCase()} mappings index download initiated in background`, "success");
    loadDashboardData();
  } catch (err) {
    showToast(err.message, "error");
  }
}

async function triggerReinitialize() {
  const btn = document.getElementById("btn-reinit");
  if (btn) btn.disabled = true;
  try {
    const res = await fetch("/api/v1/sync/reinitialize", { method: "POST" });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Reinitialization failed");
    showToast(data.message || "Caches reinitialized successfully", "success");
    refreshDashboardData();
  } catch (err) {
    showToast(err.message, "error");
  } finally {
    if (btn) btn.disabled = false;
  }
}

function updatePlexDependentUI(hasPlex) {
  window.isPlexConfigured = !!hasPlex;
  const hasMediaServer = !!hasPlex || !!window.isJellyfinConfigured || !!window.isSiloConfigured;
  const isAdmin = window.currentUser && window.currentUser.role === "admin";

  // Full scans use the authenticated profile's connections and routes.
  const fullScanButtons = document.querySelectorAll(".btn-fullscan, #btn-full-scan, #btn-subtab-full-scan");
  fullScanButtons.forEach(btn => {
    btn.style.display = "";
    btn.disabled = false;
    btn.style.opacity = "";
    btn.style.cursor = "";
    if (!hasMediaServer) {
      btn.setAttribute("title", "Media server connection required (configure in Connections)");
    } else {
      btn.removeAttribute("title");
    }
  });

  // 2. Poll Scan buttons: available to all users. The endpoint reports a
  // missing Plex connection/profile; don't silently disable the action here.
  const pollScanButtons = document.querySelectorAll(".btn-pollscan, #btn-poll-scan, #btn-subtab-poll-scan");
  pollScanButtons.forEach(btn => {
    btn.style.display = "";
    btn.disabled = false;
    if (!hasMediaServer) {
      btn.setAttribute("title", "Media server connection required");
      btn.style.opacity = "";
      btn.style.cursor = "";
    } else {
      btn.removeAttribute("title");
      btn.style.opacity = "";
      btn.style.cursor = "";
    }
  });

  // 2. Settings > Triggers warning banner
  const warningBanner = document.getElementById("triggers-plex-warning");
  if (warningBanner) {
    warningBanner.style.display = hasMediaServer ? "none" : "flex";
  }

  // 3. Scan modes controls in Settings > Triggers
  const triggerInputs = [
    document.getElementById("scan-mode-poll"),
    document.getElementById("scan-mode-periodic"),
    document.getElementById("scan-poll-interval"),
    document.getElementById("scan-periodic-interval")
  ];
  triggerInputs.forEach(input => {
    if (input) {
      input.disabled = !hasMediaServer;
      if (!hasMediaServer) {
        input.setAttribute("title", "Media server connection required");
      } else {
        input.removeAttribute("title");
      }
    }
  });


}

function scanActionToastMessage(data, isFullScan) {
  const format = (key, fallback, values = {}) => {
    let message = t(key, fallback);
    for (const [name, value] of Object.entries(values)) {
      message = message.replaceAll(`{${name}}`, String(value));
    }
    return message;
  };
  const tasks = Number(data.queued_tasks) || 0;
  const reviews = Number(data.reviews_created) || 0;

  if (data.status === "partial") {
    return format("scan_partial", "Scan finished with some items skipped. See Sync Logs for details.");
  }
  if (isFullScan) {
    return tasks > 0
      ? format("scan_full_done", "Library reconciliation complete; syncing {tasks} updates.", { tasks })
      : format("scan_full_unchanged", "Library is up to date; no new sync updates were needed.");
  }

  if (data.scan_mode === "recent_history" || data.status === "empty") {
    const episodes = Number(data.history_items) || 0;
    if (episodes === 0) {
      return format("scan_poll_none", "No recently completed episodes found.");
    }
    if (reviews > 0) {
      return format("scan_poll_review", "Found {episodes} recent episodes; {reviews} need review.", { episodes, reviews });
    }
    if (tasks > 0) {
      return format("scan_poll_queued", "Found {episodes} recent episodes; syncing {tasks} updates.", { episodes, tasks });
    }
    return format("scan_poll_unchanged", "Checked {episodes} recent episodes; nothing new needed syncing.", { episodes });
  }

  if (reviews > 0) {
    return format("scan_poll_active_review", "Checked current playback; {reviews} items need review.", { reviews });
  }
  return tasks > 0
    ? format("scan_poll_active", "Checked current playback; syncing {tasks} updates.", { tasks })
    : format("scan_poll_none", "No recently completed episodes found.");
}

async function runScanAction(kind) {
  const isFullScan = kind === "full";
  const key = isFullScan ? "full" : "poll";
  const selector = isFullScan
    ? ".btn-fullscan, #btn-full-scan, #btn-subtab-full-scan"
    : ".btn-pollscan, #btn-poll-scan, #btn-subtab-poll-scan";
  const endpoint = isFullScan ? "/api/v1/sync/full-scan" : "/api/v1/sync/poll-scan";
  const fallbackMessage = isFullScan ? "Full scan failed" : "Poll scan failed";
  const btns = Array.from(document.querySelectorAll(selector));
  if (!window.activeScanRequests) window.activeScanRequests = new Set();
  if (window.activeScanRequests.has(key)) return;

  window.activeScanRequests.add(key);
  btns.forEach(btn => {
    btn.disabled = true;
    btn.setAttribute("aria-busy", "true");
    const label = btn.querySelector("span");
    if (label) {
      btn.dataset.scanOriginalLabel = label.textContent;
      label.textContent = "Starting…";
    }
  });

  try {
    const configuredSources = [["plex",window.isPlexConfigured],["jellyfin",window.isJellyfinConfigured],["silo",window.isSiloConfigured]].filter(([,enabled]) => enabled).map(([name]) => name);
    const sources = configuredSources.length ? configuredSources : [""];
    const messages = [];
    const errors = [];
    for (const source of sources) {
      try {
        const url = source ? `${endpoint}?source=${source}` : endpoint;
        const res = await fetch(url, { method: "POST", headers: { "Accept": "application/json" } });
        const data = await parseResponse(res);
        if (!res.ok) throw new Error(data.message || data.error || fallbackMessage);
        console.info(`[${key}-scan] diagnostics`, data);
        messages.push(data.server === "jellyfin" ? data.message : scanActionToastMessage(data, isFullScan));
      } catch (err) {
        errors.push(`${source || "media server"}: ${err.message || fallbackMessage}`);
      }
    }
    if (messages.length) {
      showToast(messages.join("; "), "success");
      refreshDashboardData();
      startActiveScanPolling(isFullScan ? 30000 : 20000, 1500);
    }
    if (errors.length) throw new Error(errors.join("; "));
  } catch (err) {
    console.error(`[${key}-scan] request failed`, err);
    const message = err instanceof TypeError
      ? `Could not reach Dango while running ${isFullScan ? "full" : "poll"} scan: ${err.message}`
      : (err.message || fallbackMessage);
    showToast(message, "error");
  } finally {
    btns.forEach(btn => {
      btn.removeAttribute("aria-busy");
      const label = btn.querySelector("span");
      if (label && btn.dataset.scanOriginalLabel !== undefined) {
        label.textContent = btn.dataset.scanOriginalLabel;
        delete btn.dataset.scanOriginalLabel;
      }
    });
    window.activeScanRequests.delete(key);
    updatePlexDependentUI(window.isPlexConfigured);
  }
}

async function triggerFullScan() { return runScanAction("full"); }
async function triggerPollScan() { return runScanAction("poll"); }

async function triggerWatchlistSyncNow(button) {
  const statusEl = document.getElementById("watchlist-sync-result");
  const checkbox = document.getElementById("rule-watchlist-sync");
  if (button) button.disabled = true;
  if (statusEl) statusEl.textContent = t("watchlist_importing", "Importing...");
  try {
    if (checkbox && !checkbox.checked) {
      checkbox.checked = true;
    }
    const optRes = await fetch("/api/v1/integrations/sync-options", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ watchlist_sync: true })
    });
    if (!optRes.ok) {
      const optErr = await parseResponse(optRes);
      throw new Error(optErr.error || `HTTP ${optRes.status}`);
    }
    const res = await fetch("/api/v1/sync/watchlist", { method: "POST" });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    const summary = `${data.items_checked || 0} checked · ${data.local_created || 0} added · ${data.tasks_queued || 0} queued · ${data.reviews_created || 0} review`;
    if (statusEl) statusEl.textContent = summary;
    showToast(summary, "success");
    if (typeof loadSyncRouting === "function") loadSyncRouting();
    if (typeof loadLibraryData === "function") {
      libraryPageCache.clear();
      loadLibraryData();
    }
  } catch (err) {
    if (statusEl) statusEl.textContent = err.message;
    showToast(err.message, "error");
  } finally {
    if (button) button.disabled = false;
  }
}

async function refreshDashboardData() {
  const btn = document.getElementById("btn-refresh-all");
  const svg = btn ? btn.querySelector("svg") : null;
  if (svg) svg.style.animation = "spin 0.75s linear infinite";
  if (btn) btn.disabled = true;

  try {
    const activeTab = window.location.hash.replace("#", "") || "library";
    const refreshers = {
      library: () => { libraryPageCache.clear(); libraryLastQuery = ""; return loadLibraryData(); },
      anime: () => { libraryPageCache.clear(); libraryLastQuery = ""; return loadLibraryData(); },
      shows: () => { libraryPageCache.clear(); libraryLastQuery = ""; return loadLibraryData(); },
      reading: () => { libraryPageCache.clear(); libraryLastQuery = ""; return loadLibraryData(); },
      timeline: loadTimeline,
      review: loadReviewQueue,
      dlq: loadDLQ,
      overrides: loadOverrides,
      logs: loadLogs,
      connections: loadSettings,
      trackers: loadSettings,
      sync: loadSyncRouting,
      profiles: loadAdminUsers,
      settings: loadSettings
    };
    await Promise.all([loadDashboardData(), (refreshers[activeTab] || refreshers.library)()]);
    showToast("View refreshed", "success");
  } catch (err) {
    showToast("Refresh error: " + err.message, "error");
  } finally {
    if (svg) svg.style.animation = "";
    if (btn) btn.disabled = false;
  }
}

function copyToClipboard(text, btn) {
  if (!text) {
    showToast("Nothing to copy", "warning");
    return Promise.resolve(false);
  }

  const markBtnCopied = (b) => {
    if (!b) return;
    const origHtml = b.dataset.origHtml || b.innerHTML;
    b.dataset.origHtml = origHtml;
    b.textContent = "Copied!";
    b.classList.add("btn-success");
    setTimeout(() => {
      b.innerHTML = origHtml;
      b.classList.remove("btn-success");
    }, 2000);
  };

  const tryExecCommand = () => {
    let success = false;
    try {
      const textArea = document.createElement("textarea");
      textArea.value = text;
      textArea.setAttribute("readonly", "");
      textArea.style.position = "fixed";
      textArea.style.top = "0";
      textArea.style.left = "0";
      textArea.style.width = "2em";
      textArea.style.height = "2em";
      textArea.style.padding = "0";
      textArea.style.border = "none";
      textArea.style.outline = "none";
      textArea.style.boxShadow = "none";
      textArea.style.background = "transparent";
      textArea.style.opacity = "0.01";
      textArea.style.zIndex = "-1";
      const container = (btn && btn.closest(".modal, [role='dialog']")) || document.body;
      container.appendChild(textArea);
      textArea.focus();
      textArea.select();
      textArea.setSelectionRange(0, text.length);
      success = document.execCommand("copy");
      textArea.remove();
    } catch (e) {
      console.warn("execCommand fallback failed:", e);
      success = false;
    }
    return success;
  };

  if (navigator.clipboard && window.isSecureContext) {
    return navigator.clipboard.writeText(text)
      .then(() => {
        markBtnCopied(btn);
        return true;
      })
      .catch((err) => {
        console.warn("navigator.clipboard.writeText failed, using execCommand:", err);
        const ok = tryExecCommand();
        if (ok) {
          markBtnCopied(btn);
          return true;
        }
        throw new Error("Clipboard copy failed");
      });
  }

  const ok = tryExecCommand();
  if (ok) {
    markBtnCopied(btn);
    return Promise.resolve(true);
  }
  return Promise.reject(new Error("execCommand copy failed"));
}

function copyWebhookURL(btn) {
  const ro = document.getElementById("plex-webhook-url-readonly");
  const rw = document.getElementById("plex-webhook-url");
  const val = (ro && ro.value) ? ro.value : (rw ? rw.value : "");
  if (!val) {
    if (window.currentUser && window.currentUser.role !== "admin") {
      showToast("Plex Webhook URL is only accessible to administrator accounts.", "warning");
    } else {
      showToast("Connect and save Plex first to generate your webhook URL.", "warning");
    }
    return;
  }
  copyToClipboard(val, btn).then(() => {
    showToast("Plex Webhook URL copied to clipboard!", "success");
  }).catch(err => {
    console.error("copyWebhookURL error:", err);
    showToast("Failed to copy URL to clipboard", "error");
  });
}

function copyJellyfinWebhookURL(btn) {
  const input = document.getElementById("jellyfin-webhook-target");
  const val = input?.value || "";
  if (!val) { showToast("Connect Jellyfin first", "error"); return; }
  copyToClipboard(val, btn).then(() => {
    showToast("Jellyfin Webhook URL copied to clipboard!", "success");
  }).catch(err => {
    console.error("copyJellyfinWebhookURL error:", err);
    showToast("Failed to copy URL to clipboard", "error");
  });
}

async function saveJellyfinConnection(event) {
  event.preventDefault();
  const server_url = document.getElementById("jellyfin-url")?.value.trim();
  const api_key = document.getElementById("jellyfin-api-key")?.value.trim();
  const username = document.getElementById("jellyfin-username")?.value.trim();
  try {
    const res = await fetch("/api/v1/integrations/jellyfin/connect", {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ server_url, api_key, username })
    });
    if (!res.ok) throw new Error(await res.text());
    document.getElementById("jellyfin-api-key").value = "";
    showToast("Jellyfin connected", "success");
    await loadSettings();
    await loadSyncRouting();
  } catch (err) { showToast(`Jellyfin connection failed: ${err.message}`, "error"); }
}

async function disconnectJellyfin() {
  const ok = await showConfirmModal({ title: "Disconnect Jellyfin", message: "Remove this Jellyfin connection?", confirmText: "Disconnect", isDanger: true });
  if (!ok) return;
  try {
    const res = await fetch("/api/v1/integrations/jellyfin/disconnect", { method: "POST" });
    if (!res.ok) throw new Error(await res.text());
    for (const id of ["jellyfin-url", "jellyfin-api-key", "jellyfin-username", "jellyfin-webhook-target"]) {
      const input = document.getElementById(id); if (input) input.value = "";
    }
    showToast("Jellyfin disconnected", "success");
    await loadSettings();
    await loadSyncRouting();
  } catch (err) { showToast(`Jellyfin disconnect failed: ${err.message}`, "error"); }
}

async function exportConfigYAML() {
  try {
    const res = await fetch("/api/v1/config");
    if (!res.ok) {
      if (res.status === 403) {
        showToast("Configuration export requires administrator privileges.", "warning");
        return;
      }
      throw new Error(`HTTP ${res.status}`);
    }
    const yamlText = await res.text();
    const blob = new Blob([yamlText], { type: "text/yaml;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = "config.yaml";
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    URL.revokeObjectURL(url);
    showToast("config.yaml exported successfully!", "success");
  } catch (err) {
    console.error("exportConfigYAML error:", err);
    showToast("Failed to export config: " + err.message, "error");
  }
}

function showPlexSetup(show) {
  const connView = document.getElementById("plex-view-connected");
  const setupView = document.getElementById("plex-view-setup");
  const cancelBtn = document.getElementById("btn-cancel-plex-edit");

  if (show) {
    if (connView) connView.style.display = "none";
    if (setupView) setupView.style.display = "block";
    if (cancelBtn) cancelBtn.style.display = "inline-flex";
    if (cachedPlexLibraries && cachedPlexLibraries.length > 0) {
      renderPlexLibraries();
    loadSyncRouting();
    }
    fetchPlexServers(false);
    fetchPlexUsers(false);
    fetchPlexLibraries(false);
  } else {
    if (connView) connView.style.display = "block";
    if (setupView) setupView.style.display = "none";
    if (cancelBtn) cancelBtn.style.display = "none";
  }
}

function cancelPlexEdit() {
  showPlexSetup(false);
}

async function disconnectPlex() {
  const ok = await showConfirmModal({
    title: "Disconnect Plex",
    message: "Are you sure you want to disconnect Plex? Monitored libraries and server credentials will be removed.",
    confirmText: "Disconnect",
    isDanger: true
  });
  if (!ok) return;
  try {
    const res = await fetch("/api/v1/integrations/plex/disconnect", { method: "POST" });
    if (!res.ok) throw new Error(await res.text());

    // Clear caches and local storage
    cachedPlexLibraries = [];
    window.syncRoutingData = { libraries: [], routing: {} };
    window.plexConfigured = false;
    window.plexTokenConfigured = false;

    // Reset UI fields
    const pUrl = document.getElementById("plex-url");
    if (pUrl) pUrl.value = "";
    const pToken = document.getElementById("plex-token");
    if (pToken) pToken.value = "";
    const pUser = document.getElementById("plex-username");
    if (pUser) pUser.value = "";
    const pSelect = document.getElementById("plex-server-select");
    if (pSelect) pSelect.innerHTML = `<option value="custom">-- Custom / Manual URL (Enter below) --</option>`;
    const pUserSelect = document.getElementById("plex-user-select");
    if (pUserSelect) {
      pUserSelect.disabled = true;
      pUserSelect.innerHTML = `<option value="">-- Waiting for Plex authentication or click Fetch --</option>`;
    }
    const pSummaryUser = document.getElementById("plex-summary-user");
    if (pSummaryUser) pSummaryUser.textContent = "";
    const pSummaryUrl = document.getElementById("plex-summary-url");
    if (pSummaryUrl) pSummaryUrl.textContent = "";
    const pSummaryLibs = document.getElementById("plex-summary-libs");
    if (pSummaryLibs) pSummaryLibs.innerHTML = "";

    showPlexSetup(true);
    showToast("Plex disconnected successfully.", "info");
    loadSettings();
    loadDashboardData();
    loadSyncRouting();
  } catch (err) {
    showToast("Failed to disconnect Plex: " + err.message, "error");
  }
}

async function fetchPlexUsers(showToastNotice = false) {
  const url = (document.getElementById("plex-url")?.value || "").trim();
  const token = (document.getElementById("plex-token")?.value || "").trim();
  const select = document.getElementById("plex-user-select");
  if (!select) return;

  if (!token && !window.plexTokenConfigured) {
    select.disabled = true;
    select.innerHTML = `<option value="">-- Waiting for Plex authentication or click Fetch --</option>`;
    if (showToastNotice) showToast("Sign in with Plex or enter token first.", "error");
    return;
  }

  select.disabled = true;
  select.innerHTML = `<option value="">-- Discovering Plex profiles... --</option>`;

  try {
    const res = await fetch("/api/v1/integrations/plex/users", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ url, token })
    });
    const users = await parseResponse(res);
    if (!res.ok) throw new Error(users.error || `HTTP ${res.status}`);

    const localUser = (window.dangoLocalUsername || "").toLowerCase();
    const rawCurrentUser = (document.getElementById("plex-username")?.value || "").trim();
    const currentUser = (rawCurrentUser && rawCurrentUser.toLowerCase() !== localUser) ? rawCurrentUser : "";

    if (Array.isArray(users) && users.length > 0) {
      select.innerHTML = `<option value="">-- Choose Plex User / Profile --</option>`;
      users.forEach(u => {
        const opt = document.createElement("option");
        const val = u.username || u.title;
        opt.value = val;
        let label = val;
        if (u.is_owner) {
          label = `[Owner] @${u.username || u.title}`;
          if (u.title && u.title !== u.username) {
            label += ` (${u.title})`;
          }
        } else {
          label = u.title || u.username;
          if (u.username && u.username !== u.title) {
            label += ` (@${u.username})`;
          }
        }
        opt.textContent = label;
        if (currentUser && (currentUser.toLowerCase() === val.toLowerCase() || (u.username && currentUser.toLowerCase() === u.username.toLowerCase()))) {
          opt.selected = true;
        }
        select.appendChild(opt);
      });
      select.disabled = false;
      if (!select.value && users.length > 0) {
        const owner = users.find(u => u.is_owner) || users[0];
        select.value = owner.username || owner.title;
        onPlexUserSelected(select.value);
      } else if (select.value) {
        onPlexUserSelected(select.value);
      }
      if (showToastNotice) showToast(`Discovered ${users.length} Plex profiles!`, "success");
    } else {
      select.disabled = true;
      select.innerHTML = `<option value="">-- No Plex profiles detected (authenticate or click Fetch) --</option>`;
    }
  } catch (err) {
    select.disabled = true;
    select.innerHTML = `<option value="">-- Failed to discover profiles (${escapeHtml(err.message)}) --</option>`;
    if (showToastNotice) showToast("Failed to fetch Plex users: " + err.message, "error");
  }
}

function onPlexUserSelected(val) {
  const hidden = document.getElementById("plex-username");
  if (hidden) hidden.value = val;
  const userPill = document.getElementById("plex-summary-user");
  if (userPill && val) userPill.textContent = `@${val}`;
}

function showTrackerSetup(tracker, show) {
  const connView = document.getElementById(`${tracker}-view-connected`);
  const setupView = document.getElementById(`${tracker}-view-setup`);
  if (connView) connView.style.display = show ? "none" : "block";
  if (setupView) setupView.style.display = show ? "block" : "none";
}

function showAniListSetup(show) { showTrackerSetup("anilist", show); }
function showMALSetup(show) { showTrackerSetup("mal", show); }
function showSimklSetup(show) { showTrackerSetup("simkl", show); }
function showTraktSetup(show) { showTrackerSetup("trakt", show); }

function copyRedirectURL(tracker, btn) {
  const el = document.getElementById(`${tracker}-redirect-url`);
  const val = (el && el.value) ? el.value : getOAuthRedirectURI(tracker);
  copyToClipboard(val, btn).then(() => {
    showToast(`${tracker.toUpperCase()} App Redirect URL copied to clipboard!`, "success");
  }).catch(err => {
    console.error("copyRedirectURL error:", err);
    showToast("Failed to copy URL to clipboard", "error");
  });
}

function renderDiscoveredServers(servers) {
  const select = document.getElementById("plex-server-select");
  const urlInput = document.getElementById("plex-url");
  if (!select) return;

  const currentVal = (urlInput?.value || "").trim();
  select.innerHTML = "";

  const customOpt = document.createElement("option");
  customOpt.value = "custom";
  customOpt.textContent = "-- Custom / Manual URL (Enter below) --";
  select.appendChild(customOpt);

  let matched = false;
  servers.forEach(s => {
    const opt = document.createElement("option");
    opt.value = s.uri;
    const statusLabel = s.reachable ? " [ONLINE]" : " [OFFLINE]";
    let typeLabel = "Remote Direct";
    if (s.uri.includes("127.0.0.1") || s.uri.includes("localhost")) {
      typeLabel = "Localhost";
    } else if (s.local) {
      typeLabel = s.uri.includes("plex.direct") ? "LAN Secure" : "LAN IP";
    } else if (s.relay) {
      typeLabel = "Plex Relay";
    } else if (s.uri.includes("plex.direct")) {
      typeLabel = "Remote Secure";
    }
    opt.textContent = `${s.name} [${typeLabel}]${statusLabel} — ${s.uri}`;
    if (currentVal && (currentVal === s.uri || currentVal.replace("https://", "http://") === s.uri.replace("https://", "http://"))) {
      opt.selected = true;
      matched = true;
    }
    select.appendChild(opt);
  });

  if (!matched) {
    if (!currentVal && servers.length > 0) {
      const best = servers.find(s => s.reachable && s.local && !s.uri.includes("127.0.0.1")) ||
                   servers.find(s => s.reachable) ||
                   servers[0];
      if (best) {
        select.value = best.uri;
        if (urlInput) urlInput.value = best.uri;
      }
    } else {
      select.value = "custom";
    }
  }
}

async function fetchPlexServers(showNotice = false) {
  const token = (document.getElementById("plex-token")?.value || "").trim();
  const select = document.getElementById("plex-server-select");
  if (!select) return;

  if (!token && !window.plexTokenConfigured) {
    select.innerHTML = `<option value="custom">-- Custom / Manual URL (Enter below) --</option>`;
    if (showNotice) showToast("Sign in with Plex or enter your Plex API token first.", "error");
    return;
  }

  select.disabled = true;
  select.innerHTML = `<option value="custom">-- Discovering server connections... --</option>`;

  try {
    const res = await fetch("/api/v1/integrations/plex/servers", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ token })
    });
    const data = await parseResponse(res);
    select.disabled = false;

    let servers = [];
    if (Array.isArray(data)) {
      servers = data;
    } else if (data && Array.isArray(data.servers)) {
      servers = data.servers;
    }

    if (!res.ok || servers.length === 0) {
      select.innerHTML = `<option value="custom">-- Custom / Manual URL (No servers found on plex.tv) --</option>`;
      if (showNotice) showToast("No server connection URLs found for this Plex account.", "info");
      return;
    }

    renderDiscoveredServers(servers);
    if (showNotice) showToast(`Discovered ${servers.length} server connection options!`, "success");
  } catch (err) {
    select.disabled = false;
    select.innerHTML = `<option value="custom">-- Custom / Manual URL (Enter below) --</option>`;
    if (showNotice) showToast("Failed to fetch server connections: " + err.message, "error");
  }
}

async function savePlexSettings(silent = false) {
  const urlEl = document.getElementById("plex-url");
  const tokenEl = document.getElementById("plex-token");
  const userEl = document.getElementById("plex-username");
  const userSelect = document.getElementById("plex-user-select");
  const libEl = document.getElementById("plex-libraries");

  const urlVal = urlEl ? urlEl.value.trim() : "";
  const tokenVal = tokenEl ? tokenEl.value.trim() : "";
  if (!urlVal && !tokenVal && !window.plexTokenConfigured) return;

  // Prioritize userSelect (visible choice) over hidden input
  let selectedUser = (userSelect && userSelect.value) ? userSelect.value.trim() : (userEl ? userEl.value.trim() : "");
  if (userEl) userEl.value = selectedUser;

  const payload = {
    url: urlVal,
    token: tokenVal,
    username: selectedUser
  };
  const homeUserEl = document.getElementById("rule-home-user");
  if (homeUserEl) {
    payload.home_user = homeUserEl.value.trim();
  }
  if (libEl) {
    payload.allowed_libraries = libEl.value
      .split(",")
      .map(s => s.trim())
      .filter(s => s.length > 0);
  }

  const btn = document.getElementById("btn-save-plex");
  if (btn && !silent) {
    btn.disabled = true;
    btn.textContent = "Saving...";
  }

  try {
    const res = await fetch("/api/v1/integrations/plex", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Save failed");
    if (data.webhook_url) {
      const whEl = document.getElementById("plex-webhook-url");
      if (whEl) whEl.value = data.webhook_url;
      const whRo = document.getElementById("plex-webhook-url-readonly");
      if (whRo) whRo.value = data.webhook_url;
    }
    if (!silent) showToast("Plex settings saved successfully!", "success");
    loadSettings();
  } catch (err) {
    if (!silent) showToast("Failed to save Plex settings: " + err.message, "error");
  } finally {
    if (btn && !silent) {
      btn.disabled = false;
      btn.textContent = "Save Plex Settings";
    }
  }
}

function initPlexForm() {
  const form = document.getElementById("form-plex-settings");
  if (!form) return;

  form.addEventListener("submit", async e => {
    e.preventDefault();
    await savePlexSettings(false);
  });
}

let plexPollInterval = null;

function formatAllowedLibraryBadges(allowedLibs) {
  if (!allowedLibs || allowedLibs.length === 0) {
    return `<span style="color: var(--text-muted); font-size: 0.85rem;">All libraries monitored (No filter)</span>`;
  }
  return allowedLibs.map(l => {
    let displayName = l;
    if (cachedPlexLibraries && cachedPlexLibraries.length > 0) {
      const match = cachedPlexLibraries.find(c => String(c.id).trim() === String(l).trim() || String(c.title).toLowerCase().trim() === String(l).toLowerCase().trim());
      if (match && match.title) {
        displayName = match.title;
      }
    }
    return `<span class="conn-lib-badge">${escapeHtml(displayName)}</span>`;
  }).join(" ");
}

async function fetchPlexLibraries(showToastNotice = false) {
  const urlEl = document.getElementById("plex-url");
  const tokenEl = document.getElementById("plex-token");
  const url = urlEl ? urlEl.value.trim() : "";
  const token = tokenEl ? tokenEl.value.trim() : "";
  const btn = document.getElementById("btn-fetch-libs");

  if (!url && !window.plexConfigured && showToastNotice) {
    showToast("Please enter Plex URL first or sign in with Plex.", "error");
    return;
  }

  if (btn) {
    btn.disabled = true;
    btn.innerHTML = `<span class="spinner-sm"></span> <span>Fetching...</span>`;
  }

  try {
    const fetchOptions = (url || token) ? {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ url, token })
    } : { method: "GET" };
    const res = await fetch("/api/v1/integrations/plex/libraries", fetchOptions);

    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || `Server returned ${res.status}`);
    }

    const libs = Array.isArray(data) ? data : (Array.isArray(data.libraries) ? data.libraries : []);
    cachedPlexLibraries = libs;
    renderPlexLibraries();
    loadSyncRouting();
    if (showToastNotice) {
      showToast(`Discovered ${cachedPlexLibraries.length} library sections from Plex!`, "success");
    }
  } catch (err) {
    if (showToastNotice) {
      showToast("Failed to fetch Plex libraries: " + err.message, "error");
    }
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.innerHTML = `
        <svg viewBox="0 0 24 24" width="13" height="13" stroke="currentColor" stroke-width="2" fill="none"><use href="assets/icons.svg#icon-33acbf00"></use></svg>
        <span>Fetch Libraries</span>
      `;
    }
  }
}

function renderPlexLibraries() {
  const libsSummary = document.getElementById("plex-summary-libs");
  if (libsSummary && currentAllowedLibs && currentAllowedLibs.length > 0) {
    libsSummary.innerHTML = formatAllowedLibraryBadges(currentAllowedLibs);
  }

  const emptyEl = document.getElementById("plex-libraries-empty");
  const listEl = document.getElementById("plex-libraries-list");
  const hiddenInput = document.getElementById("plex-libraries");
  if (!listEl || !emptyEl || !hiddenInput) return;

  if (!cachedPlexLibraries || cachedPlexLibraries.length === 0) {
    emptyEl.style.display = "block";
    listEl.style.display = "none";
    listEl.innerHTML = "";
    return;
  }

  emptyEl.style.display = "none";
  listEl.style.display = "flex";
  listEl.style.flexDirection = "column";
  listEl.style.gap = "0.5rem";
  listEl.innerHTML = "";

  const selectedIDs = (hiddenInput.value || "")
    .split(",")
    .map(s => s.trim())
    .filter(s => s.length > 0);

  cachedPlexLibraries.forEach(lib => {
    const libId = String(lib.id || lib.key || "");
    const libTitle = lib.title || lib.name || "";
    if (lib.is_anime === undefined) {
      lib.is_anime = /anime/i.test(libTitle);
    }
    const isSelected = selectedIDs.includes(libId) || selectedIDs.includes(libTitle);
    const item = document.createElement("div");
    item.className = `plex-lib-item ${isSelected ? "selected" : ""}`;
    item.setAttribute("data-id", libId);

    const typeBadge = lib.type === "show" ? "TV" : (lib.type === "movie" ? "Movies" : lib.type);

    item.innerHTML = `
      <div class="plex-lib-left">
        <input type="checkbox" class="plex-lib-checkbox" ${isSelected ? "checked" : ""}>
        <div class="plex-lib-info">
          <span class="plex-lib-title">${escapeHtml(libTitle)}</span>
          <span class="plex-lib-type">${escapeHtml(typeBadge)}</span>
        </div>
      </div>
      <div class="plex-lib-actions">
        <button type="button" class="btn-lib-bool" title="Click to toggle Anime vs Non-Anime tracking mode">
          ${lib.is_anime ? '<span class="bool-pill anime"><span class="bool-dot"></span> Anime</span>' : '<span class="bool-pill non-anime"><span class="bool-dot"></span> TV</span>'}
        </button>
        <span class="plex-lib-status ${isSelected ? 'active' : 'inactive'}">${isSelected ? 'Syncing' : 'Ignored'}</span>
      </div>
    `;

    const checkbox = item.querySelector(".plex-lib-checkbox");
    const boolBtn = item.querySelector(".btn-lib-bool");
    const statusSpan = item.querySelector(".plex-lib-status");

    // Toggle Anime boolean classification
    boolBtn.addEventListener("click", (e) => {
      e.stopPropagation();
      lib.is_anime = !lib.is_anime;
      boolBtn.innerHTML = lib.is_anime 
        ? '<span class="bool-pill anime"><span class="bool-dot"></span> Anime</span>' 
        : '<span class="bool-pill non-anime"><span class="bool-dot"></span> TV</span>';
      showToast(`${lib.title} classified as ${lib.is_anime ? 'Anime (AniList, MAL, Simkl)' : 'TV Shows / Series (Trakt, Simkl)'}`, "info");
    });

    // Toggle library selection
    function toggleSelect(e) {
      if (e.target === boolBtn || boolBtn.contains(e.target)) return;
      if (e.target !== checkbox) {
        checkbox.checked = !checkbox.checked;
      }
      const checked = checkbox.checked;
      item.classList.toggle("selected", checked);
      statusSpan.className = `plex-lib-status ${checked ? 'active' : 'inactive'}`;
      statusSpan.textContent = checked ? 'Syncing' : 'Ignored';

      let current = (hiddenInput.value || "")
        .split(",")
        .map(s => s.trim())
        .filter(s => s.length > 0);

      current = current.filter(id => id !== libId && id !== libTitle);
      if (checked) {
        current.push(libId);
      }
      hiddenInput.value = current.join(", ");
    }

    item.addEventListener("click", toggleSelect);
    listEl.appendChild(item);
  });
}

let plexOAuthPopup = null;
let plexOAuthPopupMonitor = null;

function cancelPlexOAuth() {
  if (plexPollInterval) {
    clearInterval(plexPollInterval);
    plexPollInterval = null;
  }
  if (plexOAuthPopupMonitor) {
    clearInterval(plexOAuthPopupMonitor);
    plexOAuthPopupMonitor = null;
  }
  if (plexOAuthPopup && !plexOAuthPopup.closed) {
    try { plexOAuthPopup.close(); } catch (e) {}
  }
  plexOAuthPopup = null;
  const btn = document.getElementById("btn-plex-oauth");
  const cancelBtn = document.getElementById("btn-plex-oauth-cancel");
  if (btn) {
    btn.disabled = false;
    btn.innerHTML = `<svg width="18" height="18" viewBox="0 0 24 24" fill="currentColor"><use href="assets/icons.svg#icon-2e5ae149"></use></svg><span>Connect Plex</span>`;
  }
  if (cancelBtn) cancelBtn.style.display = "none";
}

async function startPlexOAuth() {
  const btn = document.getElementById("btn-plex-oauth");
  const cancelBtn = document.getElementById("btn-plex-oauth-cancel");
  if (!btn) return;
  const origHtml = btn.innerHTML;
  btn.disabled = true;
  btn.innerHTML = `<span class="spinner-sm"></span> <span>Waiting for Plex login...</span>`;
  if (cancelBtn) cancelBtn.style.display = "inline-flex";

  const width = 600, height = 700;
  const left = window.screenLeft + (window.outerWidth - width) / 2;
  const top = window.screenTop + (window.outerHeight - height) / 2;
  plexOAuthPopup = window.open("about:blank", "plex_auth", `width=${width},height=${height},left=${left},top=${top}`);

  if (plexOAuthPopupMonitor) clearInterval(plexOAuthPopupMonitor);
  plexOAuthPopupMonitor = setInterval(() => {
    if (plexOAuthPopup && plexOAuthPopup.closed) {
      cancelPlexOAuth();
      showToast("Plex sign-in window was closed.", "info");
    }
  }, 600);

  try {
    const res = await fetch("/api/v1/integrations/plex/pin", { method: "POST" });
    const data = await parseResponse(res);
    if (!res.ok) {
      cancelPlexOAuth();
      throw new Error(data.error || "Failed to initialize Plex PIN request");
    }

    const pinId = data.pin_id || data.id;
    if (!pinId) {
      cancelPlexOAuth();
      throw new Error("Invalid Plex PIN session received from server");
    }

    if (plexOAuthPopup && !plexOAuthPopup.closed) {
      plexOAuthPopup.location.href = data.auth_url;
    } else {
      showToast("Popup blocked by browser. Please allow popups or open link: " + data.auth_url, "warning");
    }

    if (plexPollInterval) clearInterval(plexPollInterval);

    let attempts = 0;
    plexPollInterval = setInterval(async () => {
      attempts++;
      if (attempts > 90) { // 3 minutes timeout
        cancelPlexOAuth();
        showToast("Plex authentication timed out. Please try again.", "error");
        return;
      }

      try {
        const checkRes = await fetch(`/api/v1/integrations/plex/pin/${pinId}`, { method: "POST" });
        if (!checkRes.ok) return;
        const checkData = await parseResponse(checkRes);

        if (checkData.status === "claimed" || checkData.claimed === true) {
          cancelPlexOAuth();

          // Fill credentials
          if (checkData.token) {
            const tokenInput = document.getElementById("plex-token");
            if (tokenInput) tokenInput.value = checkData.token;
          }
          if (checkData.username) {
            const userInput = document.getElementById("plex-username");
            if (userInput) userInput.value = checkData.username;
            const userPill = document.getElementById("plex-summary-user");
            if (userPill) userPill.textContent = `@${checkData.username}`;
          }

          // Populate servers dropdown
          if (checkData.servers && checkData.servers.length > 0) {
            renderDiscoveredServers(checkData.servers);
          } else {
            fetchPlexServers(false);
          }

          showToast(`Signed in to Plex account as @${checkData.username || "user"}!`, "success");

          // Discover accounts and libraries for setup
          fetchPlexUsers(false);
          fetchPlexLibraries(false);
        }
      } catch (pollErr) {
        console.error("Plex PIN poll check error:", pollErr);
      }
    }, 2000);

  } catch (err) {
    cancelPlexOAuth();
    showToast("Plex sign-in error: " + err.message, "error");
  }
}

function onPlexUrlInput() {
  const select = document.getElementById("plex-server-select");
  if (select) {
    select.value = "custom";
  }
}

function onPlexServerSelected(uri) {
  if (uri && uri !== "custom") {
    const urlInput = document.getElementById("plex-url");
    if (urlInput) {
      urlInput.value = uri;
    }
    fetchPlexLibraries(false);
  }
}

async function testPlexConnection() {
  const btn = document.getElementById("btn-test-plex") || document.getElementById("btn-test-plex-conn");
  const origText = btn ? btn.textContent : "Test Connection";
  if (btn) {
    btn.disabled = true;
    btn.textContent = "Testing...";
  }

  const payload = {
    url: document.getElementById("plex-url").value.trim(),
    token: document.getElementById("plex-token").value.trim()
  };

  try {
    const res = await fetch("/api/v1/integrations/plex/test", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    });
    const data = await parseResponse(res);
    if (data.url) {
      document.getElementById("plex-url").value = data.url;
    }
    showToast(data.message || "Plex Media Server reached successfully!", "success");
    fetchPlexLibraries(false);
  } catch (err) {
    showToast("Plex connection test failed: " + err.message, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.textContent = origText;
    }
  }
}

// Single-Click OAuth Flow for Trackers (AniList, MAL, Simkl, Trakt)
let activeOAuthTracker = null;
let activeOAuthVerifiers = new Map();
let activeOAuthCredentials = new Map();
async function startOAuthFlow(tracker) {
  activeOAuthTracker = tracker;
  const btn = document.getElementById(`btn-${tracker}-connect`);
  const origHtml = btn ? btn.innerHTML : "";
  const isAdmin = (window.currentUser?.role === "admin");
  const clientID = (document.getElementById(`${tracker}-client-id`)?.value || "").trim();
  const clientSecret = (document.getElementById(`${tracker}-client-secret`)?.value || "").trim();
  const redirectURI = getOAuthRedirectURI(tracker);

  if (tracker === "trakt" && !requireTraktHTTPSRedirect(redirectURI)) return;

  if (isAdmin && !clientID) {
    showToast(`Please enter your ${tracker.toUpperCase()} Client ID first.`, "error");
    return;
  }

  if (btn) {
    btn.disabled = true;
    btn.innerHTML = `<span class="spinner-sm"></span> <span>Opening authorization...</span>`;
  }

  try {
    const payload = { tracker, redirect_uri: redirectURI };
    if (clientID) {
      payload.client_id = clientID;
      if (clientSecret) payload.client_secret = clientSecret;
    }
    const res = await fetch("/api/v1/integrations/oauth-url", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to generate authorization URL");
    }

    currentOAuthStates[tracker] = data.state;
    rememberOAuthRedirect(data.state, redirectURI);
    if (data.code_verifier) {
      activeOAuthVerifiers.set(data.state, data.code_verifier);
    }

    // Open OAuth Popup window
    const width = 600, height = 720;
    const left = window.screenLeft + (window.outerWidth - width) / 2;
    const top = window.screenTop + (window.outerHeight - height) / 2;
    const popup = window.open(data.auth_url, `${tracker}_oauth`, `width=${width},height=${height},left=${left},top=${top},status=yes,scrollbars=yes`);
    if (popup) oauthPopupWindows.set(data.state, popup);

    showToast(`Authorize dango in the ${tracker.toUpperCase()} popup window.`, "info");
  } catch (err) {
    showToast(`OAuth initialization error: ${err.message}`, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.innerHTML = origHtml;
    }
  }
}

async function generateOAuthURL(tracker) {
  const clientID = (document.getElementById(`${tracker}-client-id`)?.value || "").trim();
  const clientSecret = (document.getElementById(`${tracker}-client-secret`)?.value || "").trim();
  const btn = document.getElementById(`btn-${tracker}-gen-url`);
  const link = document.getElementById(`link-${tracker}-auth`);
  const redirectURI = getOAuthRedirectURI(tracker);

  if (tracker === "trakt" && !requireTraktHTTPSRedirect(redirectURI)) return;

  if (btn) {
    btn.disabled = true;
    btn.textContent = "Generating...";
  }

  try {
    const res = await fetch("/api/v1/integrations/oauth-url", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ tracker, client_id: clientID, client_secret: clientSecret, redirect_uri: redirectURI })
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to generate authorization URL");
    }
    currentOAuthStates[tracker] = data.state;
    rememberOAuthRedirect(data.state, redirectURI);
    if (data.code_verifier) activeOAuthVerifiers.set(data.state, data.code_verifier);
    if (link) {
      link.href = data.auth_url;
      link.style.display = "inline-flex";
    }
    const popup = window.open(data.auth_url, "_blank");
    if (popup) oauthPopupWindows.set(data.state, popup);
    showToast("Auth link opened in new tab! Authorize and paste the code.", "info");
  } catch (err) {
    showToast(err.message, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.textContent = "Generate Authorization Link";
    }
  }
}

async function exchangeOAuthCode(tracker, codeOverride, stateOverride, profileOverride) {
  const codeInput = document.getElementById(`${tracker}-code-input`);
  const rawCode = (codeOverride || (codeInput ? codeInput.value : "")).trim();
  const state = stateOverride || currentOAuthStates[tracker];
  let profile = profileOverride || "";
  let clientID = (document.getElementById(`${tracker}-client-id`)?.value || "").trim();
  let clientSecret = (document.getElementById(`${tracker}-client-secret`)?.value || "").trim();
  const profileCredentials = activeOAuthCredentials.get(state);
  if (profile && cachedProfileConnections) {
    const prof = cachedProfileConnections.find(p => p.username === profile);
    if (prof && prof[tracker] && prof[tracker].client_id) {
      clientID = prof[tracker].client_id;
    }
  }
  if (profileCredentials) {
    clientID = profileCredentials.clientID;
    clientSecret = profileCredentials.clientSecret;
  }
  const redirectURI = oauthRedirectURIs.get(state) || getOAuthRedirectURI(tracker);
  const codeVerifier = activeOAuthVerifiers.get(state) || "";
  const btn = document.getElementById(`btn-${tracker}-exchange`);

  let code = rawCode;
  if (code.includes("code=")) {
    try {
      const u = new URL(code.startsWith("http") ? code : `http://localhost/${code}`);
      code = u.searchParams.get("code") || code;
    } catch (e) {}
  }

  if (!code) {
    showToast("Please paste the authorization code or redirected URL first.", "error");
    return;
  }

  if (btn) {
    btn.disabled = true;
    btn.textContent = "Connecting...";
  }

  try {
    const payload = {
      tracker,
      code,
      state,
      redirect_uri: redirectURI,
      code_verifier: codeVerifier
    };
    if (profile) payload.profile = profile;
    if (clientID) payload.client_id = clientID;
    if (clientSecret) payload.client_secret = clientSecret;
    const res = await fetch("/api/v1/integrations/oauth-exchange", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Exchange failed");
    }
    showToast(`Connected to ${tracker.toUpperCase()}${data.username ? ' as @' + data.username : ''}!`, "success");
    if (codeInput) codeInput.value = "";
    loadSettings();
    loadDashboardData();
    loadPlexProfileConnections(true);
  } catch (err) {
    showToast(err.message, "error");
  } finally {
    if (state) {
      oauthRedirectURIs.delete(state);
      activeOAuthVerifiers.delete(state);
      activeOAuthCredentials.delete(state);
    }
    if (btn) {
      btn.disabled = false;
      btn.textContent = "Exchange Code";
    }
  }
}

async function connectDirectToken(tracker) {
  const tokenInput = document.getElementById(`${tracker}-token`) || document.getElementById(`${tracker}-token-input`);
  const token = (tokenInput ? tokenInput.value : "").trim();
  const clientID = (document.getElementById(`${tracker}-client-id`)?.value || "").trim();
  const clientSecret = (document.getElementById(`${tracker}-client-secret`)?.value || "").trim();
  const btn = document.getElementById(`btn-${tracker}-token`);
  const origHtml = btn ? btn.innerHTML : "";

  if (!token) {
    showToast(`Please enter your ${tracker.toUpperCase()} access token.`, "error");
    return;
  }

  if (btn) {
    btn.disabled = true;
    btn.innerHTML = `<span class="spinner-sm"></span> <span>Connecting...</span>`;
  }

  try {
    const res = await fetch("/api/v1/integrations/oauth-direct-token", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ tracker, token, client_id: clientID, client_secret: clientSecret })
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Token connection failed");
    }
    showToast(`Connected to ${tracker.toUpperCase()}${data.username ? ' as @' + data.username : ''}!`, "success");
    if (tokenInput) tokenInput.value = "";
    loadSettings();
    loadDashboardData();
  } catch (err) {
    showToast(`${tracker.toUpperCase()} connection error: ${err.message}`, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.innerHTML = origHtml;
    }
  }
}

async function disconnectTracker(tracker) {
  const ok = await showConfirmModal({
    title: `Disconnect ${tracker.toUpperCase()}`,
    message: `Are you sure you want to disconnect ${tracker.toUpperCase()}?`,
    confirmText: "Disconnect",
    isDanger: true
  });
  if (!ok) return;
  try {
    await fetch("/api/v1/integrations/disconnect", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ tracker })
    });
    showToast(`Disconnected ${tracker.toUpperCase()}.`, "info");
    loadSettings();
    loadDashboardData();
  } catch (err) {
    showToast(err.message, "error");
  }
}

async function toggleDryRun(enabled) {
  try {
    const res = await fetch("/api/v1/sync/dry-run", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ enabled })
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Could not update dry-run mode");
    showToast(`Simulation (dry-run) ${enabled ? "enabled" : "disabled"}.`, "info");
  } catch (err) {
    loadSettings();
    showToast("Error updating dry-run: " + err.message, "error");
  }
}

// Security Check: fetch the current account and enforce temporary password changes.
async function checkAuthAndEnforceSecurity() {
  try {
    const res = await fetch("/api/v1/auth/me");
    if (res.status === 401 && window.location.protocol !== "file:") { window.location.href = "/login.html"; return; }
    if (res.ok) {
      const data = await res.json();
      if (data.current_user) {
        window.currentUser = data.current_user;
        let userTheme = data.theme || "";
        if (!userTheme) {
          const userKey = userPrefStorageKey("dango_theme", data.current_user);
          if (userKey) {
            try { userTheme = localStorage.getItem(userKey) || ""; } catch (e) {}
          }
        }
        applyTheme(userTheme || "dango-sakura", false, false);
        let userLang = data.language || "";
        if (!userLang) {
          const langKey = userPrefStorageKey("dango_lang", data.current_user);
          if (langKey) {
            try { userLang = localStorage.getItem(langKey) || ""; } catch (e) {}
          }
        }
        if (userLang && userLang !== currentLang) {
          setLanguage(userLang, false, false);
        } else if (!userLang && currentLang !== "en") {
          setLanguage("en", false, false);
        }
        applyRoleRestrictions(data.current_user.role);
        window.DangoMobile?.refresh();
        const profileTag = document.getElementById("topbar-profile-tag");
        if (profileTag && data.current_user.username) {
          profileTag.textContent = `@${data.current_user.username}`;
        }
        if (data.current_user.must_change_password) {
          const forceModal = document.getElementById("modal-force-change-password");
          if (forceModal) {
            forceModal.style.display = "flex";
            forceModal.classList.add("open");
          }
        }
      }
    }
  } catch (err) {
    console.error("Auth security check failed:", err);
  }
}

// Mandatory First Login Password Change Handler
async function submitForcePasswordChange(e) {
  if (e) e.preventDefault();
  const alertBox = document.getElementById("force-pwd-alert");
  const newPass = document.getElementById("force-new-pass").value;
  const confirmPass = document.getElementById("force-confirm-pass").value;
  const btn = document.getElementById("btn-force-pwd-submit");

  if (alertBox) alertBox.style.display = "none";

  if (!newPass || newPass.length < 8) {
    if (alertBox) {
      alertBox.textContent = "New password must be at least 8 characters long.";
      alertBox.style.display = "block";
    }
    return;
  }

  if (newPass !== confirmPass) {
    if (alertBox) {
      alertBox.textContent = "New password and confirmation do not match.";
      alertBox.style.display = "block";
    }
    return;
  }

  if (btn) {
    btn.disabled = true;
    btn.textContent = "Updating password...";
  }

  try {
    const res = await fetch("/api/v1/user/password", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        new_password: newPass
      })
    });

    const data = await parseResponse(res);
    if (!res.ok) {
      if (alertBox) {
        alertBox.textContent = data.error || "Failed to update password.";
        alertBox.style.display = "block";
      }
      return;
    }

    const modal = document.getElementById("modal-force-change-password");
    if (modal) {
      modal.style.display = "none";
      modal.classList.remove("open");
    }
    document.getElementById("force-new-pass").value = "";
    document.getElementById("force-confirm-pass").value = "";
    showToast("Password updated successfully.", "success");
    if (window.currentUser) {
      window.currentUser.must_change_password = false;
    }
    window.location.reload();
  } catch (err) {
    if (alertBox) {
      alertBox.textContent = "Error updating password: " + err.message;
      alertBox.style.display = "block";
    }
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.textContent = "Save Password & Continue";
    }
  }
}

// 12. Plex Profiles & Trackers Connection Management
let cachedProfileConnections = [];

async function loadPlexProfileConnections(forceRefresh = false) {
  const tbody = document.getElementById("profiles-conn-tbody");
  if (!tbody) return;

  if (forceRefresh || !cachedProfileConnections || cachedProfileConnections.length === 0) {
    tbody.innerHTML = `<tr><td colspan="6" style="text-align: center; color: var(--text-muted); padding: 2rem;">
      <span class="spinner-sm"></span> Loading profiles…
    </td></tr>`;
  }

  try {
    const res = await fetch("/api/v1/integrations/profiles");
    if (!res.ok) {
      throw new Error(`Failed to load profiles (${res.status})`);
    }
    const profiles = await res.json();
    cachedProfileConnections = profiles || [];

    if (!Array.isArray(profiles) || profiles.length === 0) {
      tbody.innerHTML = `<tr><td colspan="6" style="text-align: center; color: var(--text-muted); padding: 2rem;">
        No Dango profiles found.
      </td></tr>`;
      return;
    }

    const myUsername = (window.currentUser && window.currentUser.username) ? window.currentUser.username : "admin";
    tbody.innerHTML = profiles.map(p => {
      const isOwner = !!p.is_owner;
      const profileName = escapeHtml(p.username || "");
      const profileTitle = escapeHtml(p.title || p.username || "");
      const isMyOwnProfile = p.id === window.currentUser?.id;

      // Plex token link status
      let plexTokenCell = "";
      if (p.has_plex_auth) {
        plexTokenCell = `
          <span class="badge badge-success" style="display: inline-flex; align-items: center; gap: 0.35rem; font-size: 0.725rem;">
            <svg viewBox="0 0 24 24" width="10" height="10" stroke="currentColor" stroke-width="2.5" fill="none"><use href="assets/icons.svg#icon-a1f4e8b7"></use></svg>
            <span>Linked</span>
          </span>`;
      } else {
        plexTokenCell = `<span class="badge" style="background: rgba(255,255,255,0.06); font-size: 0.725rem; color: var(--text-muted);">Not Linked</span>`;
      }

      // AniList status
      let anilistCell = "";
      if (p.anilist && p.anilist.connected) {
        anilistCell = `
          <div style="display: flex; align-items: center; justify-content: space-between; gap: 0.5rem;">
            <span class="badge badge-success" style="display: inline-flex; align-items: center; gap: 0.35rem;">
              <svg viewBox="0 0 24 24" width="12" height="12" stroke="currentColor" stroke-width="2.5" fill="none"><use href="assets/icons.svg#icon-a1f4e8b7"></use></svg>
              <span>@${escapeHtml(p.anilist.username || "Connected")}</span>
            </span>
            ${isMyOwnProfile || window.currentUser?.role === "admin" ? `<button type="button" class="btn btn-outline-danger btn-xs" onclick="disconnectProfileTracker('${profileName}', 'anilist')" title="Disconnect AniList for this profile">Disconnect</button>` : ""}
          </div>`;
      } else if (isMyOwnProfile) {
        anilistCell = `
          <div style="display: flex; align-items: center; justify-content: space-between; gap: 0.5rem;">
            <span class="badge" style="background: rgba(255,255,255,0.06); color: var(--text-muted);">Not Connected</span>
            <button type="button" class="btn btn-primary btn-xs" data-profile="${profileName}" data-title="${profileTitle}" onclick="openProfileConnectModal(this.dataset.profile, this.dataset.title, 'anilist')">Connect</button>
          </div>`;
      } else {
        anilistCell = `<span class="badge" style="background: rgba(255,255,255,0.06); color: var(--text-muted); font-size: 0.75rem;">Not Connected</span>`;
      }

      // MAL status
      let malCell = "";
      if (p.mal && p.mal.connected) {
        malCell = `
          <div style="display: flex; align-items: center; justify-content: space-between; gap: 0.5rem;">
            <span class="badge" style="background: rgba(46, 81, 162, 0.25); color: #7aa2f7; border: 1px solid rgba(46, 81, 162, 0.45); display: inline-flex; align-items: center; gap: 0.35rem;">
              <svg viewBox="0 0 24 24" width="12" height="12" stroke="currentColor" stroke-width="2.5" fill="none"><use href="assets/icons.svg#icon-a1f4e8b7"></use></svg>
              <span>@${escapeHtml(p.mal.username || "Connected")}</span>
            </span>
            ${isMyOwnProfile || window.currentUser?.role === "admin" ? `<button type="button" class="btn btn-outline-danger btn-xs" onclick="disconnectProfileTracker('${profileName}', 'mal')" title="Disconnect MyAnimeList for this profile">Disconnect</button>` : ""}
          </div>`;
      } else if (isMyOwnProfile) {
        malCell = `
          <div style="display: flex; align-items: center; justify-content: space-between; gap: 0.5rem;">
            <span class="badge" style="background: rgba(255,255,255,0.06); color: var(--text-muted);">Not Connected</span>
            <button type="button" class="btn btn-primary btn-xs" data-profile="${profileName}" data-title="${profileTitle}" onclick="openProfileConnectModal(this.dataset.profile, this.dataset.title, 'mal')">Connect</button>
          </div>`;
      } else {
        malCell = `<span class="badge" style="background: rgba(255,255,255,0.06); color: var(--text-muted); font-size: 0.75rem;">Not Connected</span>`;
      }

      // Custom credentials info
      const hasCustomAni = !!(p.anilist && p.anilist.client_id);
      const hasCustomMAL = !!(p.mal && p.mal.client_id);
      let credsBadge = `<span style="font-size: 0.75rem; color: var(--text-muted);">Server Default</span>`;
      if (hasCustomAni || hasCustomMAL) {
        const customItems = [];
        if (hasCustomAni) customItems.push("AniList");
        if (hasCustomMAL) customItems.push("MAL");
        credsBadge = `<span class="badge" style="background: rgba(255, 170, 0, 0.15); color: #ffb86c; font-size: 0.7rem;">Custom (${customItems.join(", ")})</span>`;
      }

      return `
        <tr>
          <td>
            <div style="display: flex; flex-direction: column;">
              <span style="font-weight: 600; color: #fff; font-size: 0.9rem;">${profileTitle}</span>
              ${profileTitle !== profileName ? `<span style="font-size: 0.75rem; color: var(--text-muted); font-family: var(--font-mono);">@${profileName}</span>` : ""}
            </div>
          </td>
          <td>
            ${isOwner ? '<span class="badge badge-primary" style="font-size: 0.7rem;">Admin / Owner</span>' : '<span class="badge" style="background: rgba(255,255,255,0.06); font-size: 0.7rem; color: var(--text-secondary);">Managed Profile</span>'}
          </td>
          <td>${plexTokenCell}</td>
          <td style="min-width: 220px;">${anilistCell}</td>
          <td style="min-width: 220px;">${malCell}</td>
          <td style="text-align: right;">${credsBadge}</td>
        </tr>
      `;
    }).join("");
  } catch (err) {
    console.error("Error loading profile connections:", err);
    tbody.innerHTML = `<tr><td colspan="6" style="text-align: center; color: #f7768e; padding: 2rem;">
      Error loading profiles: ${escapeHtml(err.message)}
    </td></tr>`;
  }
}

async function startDirectProfileOAuth(profile, tracker) {
  if (window.profileOAuthMode === "isolated") {
    openProfileConnectModal(profile, profile, tracker);
    return;
  }
  try {
    showToast(`Opening ${tracker.toUpperCase()} authorization popup for @${profile}...`, "info");
    const redirectURI = getOAuthRedirectURI(tracker);
    if (tracker.toLowerCase() === "trakt" && !requireTraktHTTPSRedirect(redirectURI)) return;
    const res = await fetch("/api/v1/integrations/oauth-url", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ tracker: tracker.toLowerCase(), profile: profile, redirect_uri: redirectURI })
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to generate authorization URL");
    }

    currentOAuthStates[tracker + ":" + profile] = data.state;
    currentOAuthStates[tracker] = data.state;
    rememberOAuthRedirect(data.state, redirectURI);
    if (data.code_verifier) activeOAuthVerifiers.set(data.state, data.code_verifier);

    // Open popup
    const width = 600, height = 720;
    const left = window.screenLeft + (window.outerWidth - width) / 2;
    const top = window.screenTop + (window.outerHeight - height) / 2;
    const popup = window.open(data.auth_url, `${tracker}_oauth_${profile}`, `width=${width},height=${height},left=${left},top=${top},status=yes,scrollbars=yes`);
    if (popup) oauthPopupWindows.set(data.state, popup);
  } catch (err) {
    showToast(`OAuth error: ${err.message}`, "error");
  }
}

function openProfileConnectModal(profile, title, tracker) {
  const modal = document.getElementById("modal-profile-connect-tracker");
  if (!modal) return;

  const targetInput = document.getElementById("profile-connect-target");
  const trackerInput = document.getElementById("profile-connect-tracker");
  const modalTitle = document.getElementById("profile-connect-modal-title");
  const badge = document.getElementById("profile-connect-target-badge");
  const redirInput = document.getElementById("profile-connect-redirect-url");
  const cidInput = document.getElementById("profile-connect-client-id");
  const csecInput = document.getElementById("profile-connect-client-secret");
  const credsGroup = document.getElementById("profile-connect-creds-group");
  const redirGroup = document.getElementById("profile-connect-redirect-group");
  const tokenInput = document.getElementById("profile-connect-direct-token-input");

  if (targetInput) targetInput.value = profile;
  if (trackerInput) trackerInput.value = tracker;
  if (tokenInput) tokenInput.value = "";
  if (badge) badge.textContent = `${title || profile} (@${profile})`;
  if (modalTitle) modalTitle.textContent = `Connect ${tracker.toUpperCase()} for ${title || profile}`;

  if (credsGroup) credsGroup.style.display = (window.profileOAuthMode === "isolated") ? "block" : "none";
  if (redirGroup) redirGroup.style.display = (window.profileOAuthMode === "isolated") ? "block" : "none";

  const appRedirectURL = getOAuthRedirectURI(tracker);
  if (redirInput) redirInput.value = appRedirectURL;

  // Pre-fill existing custom credentials if known
  if (cidInput) cidInput.value = "";
  if (csecInput) csecInput.value = "";
  if (cachedProfileConnections) {
    const prof = cachedProfileConnections.find(p => p.username === profile);
    if (prof && prof[tracker] && prof[tracker].client_id) {
      if (cidInput) cidInput.value = prof[tracker].client_id;
    }
  }

  modal.style.display = "flex";
  modal.classList.add("open");
}

function closeProfileConnectModal() {
  const modal = document.getElementById("modal-profile-connect-tracker");
  if (modal) {
    modal.style.display = "none";
    modal.classList.remove("open");
  }
}

async function submitProfileDirectToken() {
  const targetInput = document.getElementById("profile-connect-target");
  const trackerInput = document.getElementById("profile-connect-tracker");
  const tokenInput = document.getElementById("profile-connect-direct-token-input");
  const btn = document.getElementById("btn-profile-direct-token-submit");
  const profile = (targetInput?.value || "").trim();
  const tracker = (trackerInput?.value || "").trim().toLowerCase();
  const token = (tokenInput?.value || "").trim();
  const clientID = (document.getElementById("profile-connect-client-id")?.value || "").trim();
  const clientSecret = (document.getElementById("profile-connect-client-secret")?.value || "").trim();

  if (!token) {
    showToast("Please enter your Personal Access Token first.", "warning");
    return;
  }

  const origHtml = btn ? btn.innerHTML : "";
  if (btn) {
    btn.disabled = true;
    btn.innerHTML = `<span class="spinner-sm"></span> <span>Saving token...</span>`;
  }

  try {
    const body = { tracker, token, client_id: clientID, client_secret: clientSecret };
    if (profile) body.profile = profile;
    const res = await fetch("/api/v1/integrations/oauth-direct-token", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body)
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to save personal token");
    }

    showToast(`Connected ${tracker.toUpperCase()}${data.username ? ` as @${data.username}` : ""}!`, "success");
    closeProfileConnectModal();
    loadPlexProfileConnections(true);
    loadSettings();
    loadDashboardData();
  } catch (err) {
    showToast("Error saving token: " + err.message, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.innerHTML = origHtml;
    }
  }
}

function copyProfileRedirectURL(btn) {
  const input = document.getElementById("profile-connect-redirect-url");
  if (!input || !input.value) return;
  copyToClipboard(input.value, btn).then(
    () => showToast("Callback URL copied to clipboard", "info"),
    () => showToast("Failed to copy URL. Please select and copy it manually.", "error")
  );
}

async function startProfileOAuthFlow() {
  const targetProfile = (document.getElementById("profile-connect-target")?.value || "").trim();
  const tracker = (document.getElementById("profile-connect-tracker")?.value || "").trim().toLowerCase();
  const clientID = (document.getElementById("profile-connect-client-id")?.value || "").trim();
  const clientSecret = (document.getElementById("profile-connect-client-secret")?.value || "").trim();
  const btn = document.getElementById("btn-profile-oauth-submit");

  if (!targetProfile || !tracker) {
    showToast("Missing target profile or tracker", "error");
    return;
  }

  const origHtml = btn ? btn.innerHTML : "";
  if (btn) {
    btn.disabled = true;
    btn.innerHTML = `<span class="spinner-sm"></span> <span>Opening authorization...</span>`;
  }

  try {
    const redirectURI = getOAuthRedirectURI(tracker);
    if (tracker.toLowerCase() === "trakt" && !requireTraktHTTPSRedirect(redirectURI)) return;
    const payload = {
      tracker: tracker,
      profile: targetProfile,
      redirect_uri: redirectURI
    };
    if (clientID) {
      payload.client_id = clientID;
      if (clientSecret) payload.client_secret = clientSecret;
    }

    const res = await fetch("/api/v1/integrations/oauth-url", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to generate authorization URL");
    }

    currentOAuthStates[tracker + ":" + targetProfile] = data.state;
    currentOAuthStates[tracker] = data.state;
    rememberOAuthRedirect(data.state, redirectURI);
    if (data.code_verifier) activeOAuthVerifiers.set(data.state, data.code_verifier);
    if (clientID) activeOAuthCredentials.set(data.state, { clientID, clientSecret });

    // Open popup
    const width = 600, height = 720;
    const left = window.screenLeft + (window.outerWidth - width) / 2;
    const top = window.screenTop + (window.outerHeight - height) / 2;
    const popup = window.open(data.auth_url, `${tracker}_oauth_${targetProfile}`, `width=${width},height=${height},left=${left},top=${top},status=yes,scrollbars=yes`);
    if (popup) oauthPopupWindows.set(data.state, popup);

    closeProfileConnectModal();
    showToast(`Authorize dango in the ${tracker.toUpperCase()} popup window for @${targetProfile}.`, "info");
  } catch (err) {
    showToast(`OAuth initialization error: ${err.message}`, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.innerHTML = origHtml;
    }
  }
}

async function disconnectProfileTracker(profile, tracker) {
  const ok = await showConfirmModal({
    title: `Disconnect ${tracker.toUpperCase()}`,
    message: `Are you sure you want to disconnect ${tracker.toUpperCase()} for profile @${profile}?`,
    confirmText: "Disconnect",
    isDanger: true
  });
  if (!ok) return;
  try {
    const res = await fetch("/api/v1/integrations/disconnect", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ tracker, profile })
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to disconnect");
    }
    showToast(`Disconnected ${tracker.toUpperCase()} for @${profile}.`, "info");
    loadPlexProfileConnections(true);
    loadSettings();
    loadDashboardData();
  } catch (err) {
    showToast("Error disconnecting tracker: " + err.message, "error");
  }
}

/* =========================================================================
   MEDIA LIBRARIES MODULE (ANIME / SHOWS / READING)
   ========================================================================= */

window.currentLibraryType = "anime";
window.currentLibraryStatus = "ALL";
window.currentLibrarySearch = "";
window.currentLibrarySort = "last_watched_desc";
window.currentLibraryPage = 1;
window.currentLibraryTotalPages = 1;
window.currentEditingLibraryItem = null;
let librarySearchDebounce = null;
let libraryLastQuery = "";
let libraryLastFingerprint = "";
let libraryRequestSerial = 0;
const libraryPageCache = new Map();

function switchLibraryType(type) {
  window.currentLibraryType = type;
  window.currentLibraryPage = 1;

  document.querySelectorAll(".lib-type-btn").forEach(btn => {
    if (btn.getAttribute("data-libtype") === type) {
      btn.classList.add("active");
    } else {
      btn.classList.remove("active");
    }
  });

  const titles = {
    anime: "Anime Library",
    show: "Series & Movies Library",
    reading: "Reading Library",
    all: "All Media Library"
  };
  const titleEl = document.getElementById("library-view-title");
  if (titleEl) {
    const key = Object.prototype.hasOwnProperty.call(titles, type) ? "library_title_" + type : "nav_library";
    titleEl.setAttribute("data-i18n", key);
    titleEl.textContent = t(key, titles[type] || "Media Library");
  }
  const repeatingBtn = document.getElementById("lib-status-repeating-btn");
  if (repeatingBtn) {
    const repKey = type === "reading" ? "status_rereading" : (type === "all" ? "diff_repeating" : "status_repeating");
    const repFallback = type === "reading" ? "Rereading" : (type === "all" ? "Repeating" : "Rewatching");
    repeatingBtn.setAttribute("data-i18n", repKey);
    repeatingBtn.textContent = t(repKey, repFallback);
  }

  document.querySelectorAll(".sidebar-nav .nav-link").forEach(l => {
    const tab = l.getAttribute("data-tab");
    if (tab === "library" || tab === "anime" || tab === "shows" || tab === "reading") {
      l.classList.add("active");
    }
  });

  loadLibraryData();
}

function setLibraryStatusFilter(status, btn) {
  window.currentLibraryStatus = status;
  window.currentLibraryPage = 1;

  document.querySelectorAll(".lib-status-btn").forEach(b => b.classList.remove("active"));
  if (btn) btn.classList.add("active");

  loadLibraryData();
}

function handleLibrarySearch(val) {
  window.currentLibrarySearch = (val || "").trim();
  window.currentLibraryPage = 1;

  if (librarySearchDebounce) clearTimeout(librarySearchDebounce);
  librarySearchDebounce = setTimeout(() => {
    loadLibraryData();
  }, 300);
}

function handleLibrarySort(val) {
  window.currentLibrarySort = val || "last_watched_desc";
  window.currentLibraryPage = 1;
  loadLibraryData();
}

function changeLibraryPage(delta) {
  const newPage = window.currentLibraryPage + delta;
  if (newPage >= 1 && newPage <= window.currentLibraryTotalPages) {
    window.currentLibraryPage = newPage;
    loadLibraryData();
  }
}

async function loadLibraryData() {
  const gridEl = document.getElementById("library-media-grid");
  const emptyEl = document.getElementById("library-empty-state");
  const pageIndicator = document.getElementById("library-page-indicator");
  const btnPrev = document.getElementById("btn-library-prev");
  const btnNext = document.getElementById("btn-library-next");

  if (!gridEl) return;

  try {
    const params = new URLSearchParams();
    if (window.currentLibraryType) params.set("type", window.currentLibraryType);
    if (window.currentLibraryStatus && window.currentLibraryStatus !== "ALL") params.set("status", window.currentLibraryStatus);
    if (window.currentLibrarySearch) params.set("q", window.currentLibrarySearch);
    if (window.currentLibrarySort) params.set("sort", window.currentLibrarySort);
    params.set("page", window.currentLibraryPage.toString());
    params.set("limit", "30");
    const query = params.toString();
    const cached = libraryPageCache.get(query);
    if (query === libraryLastQuery && cached && Date.now() - cached.fetchedAt < 60000) return;
    const serial = ++libraryRequestSerial;
    if (query !== libraryLastQuery && !cached) {
      gridEl.innerHTML = `<div style="grid-column: 1 / -1; text-align: center; padding: 2.5rem; color: var(--text-muted);">
        <div class="spinner" style="margin: 0 auto 0.75rem;"></div>
        <span>${escapeHtml(t("library_loading", "Loading media library..."))}</span>
      </div>`;
      if (emptyEl) emptyEl.style.display = "none";
    }

    let data;
    if (cached && Date.now() - cached.fetchedAt < 60000) {
      data = cached.data;
    } else {
      const res = await fetch("/api/v1/library?" + query);
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      data = await res.json();
      libraryPageCache.set(query, { data, fetchedAt: Date.now() });
    }
    if (serial !== libraryRequestSerial) return;
    const previousQuery = libraryLastQuery;
    libraryLastQuery = query;
    const items = data.items || [];
    const fingerprint = JSON.stringify(items);
    if (query === previousQuery && fingerprint === libraryLastFingerprint) return;
    libraryLastFingerprint = fingerprint;
    window.currentLibraryTotalPages = data.total_pages || 1;

    if (pageIndicator) pageIndicator.textContent = t("page_position", "Page {page} of {total}", { page: window.currentLibraryPage, total: window.currentLibraryTotalPages || 1 });
    if (btnPrev) btnPrev.disabled = (window.currentLibraryPage <= 1);
    if (btnNext) btnNext.disabled = (window.currentLibraryPage >= window.currentLibraryTotalPages);

    if (items.length === 0) {
      gridEl.innerHTML = "";
      if (emptyEl) emptyEl.style.display = "block";
      return;
    }

    if (emptyEl) emptyEl.style.display = "none";

    gridEl.innerHTML = items.map(item => {
      let posterSrc = "";
      if (isReadingEvent(item) && item.id) {
        posterSrc = `/api/v1/poster/media/${encodeURIComponent(item.id)}?v=reading-cover-v2`;
      } else if (item.poster_url && (item.poster_url.startsWith("http://") || item.poster_url.startsWith("https://") || item.poster_url.startsWith("/api/"))) {
        posterSrc = item.poster_url;
      } else if (item.anilist_id) {
        posterSrc = `/api/v1/poster/anilist/${item.anilist_id}`;

      } else if (item.mal_id) {
        posterSrc = `/api/v1/poster/mal/${item.mal_id}`;
      } else if (item.id) {
        posterSrc = `/api/v1/poster/media/${item.id}`;
      }

      const progress = item.progress || 0;
      const totalUnits = item.total_episodes || 0;
      let progressPercent = 0;
      if (totalUnits > 0) {
        progressPercent = Math.min(100, Math.round((progress / totalUnits) * 100));
      } else if (progress > 0) {
        progressPercent = 100;
      }

      const isReading = ["manga", "manhwa", "manhua", "novel", "oneshot"].includes(item.media_type);
      const unitLabel = isReading ? t("library_chapter_short", "Ch.") : t("library_episode_short", "Ep.");
      const progressText = totalUnits > 0 ? `${unitLabel} ${progress} / ${totalUnits}` : `${unitLabel} ${progress}`;

      const statusLower = (item.status || "current").toLowerCase();
      const isCaughtUp = totalUnits > 0 && progress >= totalUnits && statusLower === "current";
      const progressState = isCaughtUp ? t("library_caught_up", "Caught up") : `${progressPercent}%`;
      const statusBadgeClass = `badge-status-${statusLower}`;
      const statusBadgeLabel = statusLower === "repeating" && isReading
        ? t("status_rereading", "Rereading")
        : t("status_" + statusLower, item.status || "CURRENT");

      const yearText = item.year ? `(${item.year})` : "";
      const escapedTitle = escapeHtml(item.title || t("library_untitled", "Untitled"));
      const serializedItem = escapeHtml(JSON.stringify(item));

      return `
        <div class="media-card" onclick="openLibraryEditModal(${serializedItem})">
          <div class="media-card-poster">
            <span class="media-card-badge-top-left">${escapeHtml(item.library_category || item.media_type || "media")}</span>
            <span class="media-card-badge-top-right ${statusBadgeClass}">${escapeHtml(statusBadgeLabel)}</span>
            ${posterSrc ? `
              <img src="${escapeHtml(posterSrc)}" alt="${escapedTitle}" loading="lazy" onerror="this.onerror=null; this.style.display='none'; this.nextElementSibling.style.display='flex';">
              <div class="media-card-poster-placeholder" style="display: none;">
                <svg viewBox="0 0 24 24" width="36" height="36" stroke="currentColor" stroke-width="1.5" fill="none"><use href="assets/icons.svg#icon-6e671de7"></use></svg>
              </div>
            ` : `
              <div class="media-card-poster-placeholder">
                <svg viewBox="0 0 24 24" width="36" height="36" stroke="currentColor" stroke-width="1.5" fill="none"><use href="assets/icons.svg#icon-6e671de7"></use></svg>
              </div>
            `}
          </div>
          <div class="media-card-body">
            <div class="media-card-title" title="${escapedTitle}">${escapedTitle}</div>
            <div class="media-card-meta">
              <span>${yearText}</span>
              ${item.total_volumes ? `<span>Vol. ${item.total_volumes}</span>` : ""}
              ${Number.isFinite(item.score) && item.score > 0 ? `<span title="${escapeHtml(t("library_rating_hint", "Your rating"))}">★ ${item.score} / 10</span>` : ""}
            </div>
            <div class="media-progress-bar-track">
              <div class="media-progress-bar-fill" style="width: ${progressPercent}%;"></div>
            </div>
            <div class="media-progress-text">
              <span>${progressText}</span>
              <span title="${isCaughtUp ? escapeHtml(t("library_caught_up_hint", "All currently known episodes are watched; the series may still be airing.")) : ""}">${progressState}</span>
            </div>
          </div>
        </div>
      `;
    }).join("");

  } catch (err) {
    if (gridEl) {
      gridEl.innerHTML = `<div style="grid-column: 1 / -1; padding: 2rem; color: #f87171; text-align: center;">${escapeHtml(t("library_load_error", "Failed to load library: {error}", { error: err.message }))}</div>`;
    }
  }
}

function openLibraryEditModal(item) {
  if (!item) return;
  window.currentEditingLibraryItem = item;

  const modal = document.getElementById("modal-library-edit");
  const titleEl = document.getElementById("library-edit-modal-title");
  const idEl = document.getElementById("edit-lib-item-id");
  const progEl = document.getElementById("edit-lib-progress");
  const statusEl = document.getElementById("edit-lib-status");
  const scoreEl = document.getElementById("edit-lib-score");

  if (titleEl) titleEl.textContent = t("library_edit_named", "Edit: {title}", { title: item.title || t("library_media", "Media") });
  if (idEl) idEl.value = item.id || "";
  if (progEl) progEl.value = item.progress || 0;
  if (statusEl) statusEl.value = (item.status || "CURRENT").toUpperCase();
  if (statusEl) {
    const reading = isReadingEvent(item);
    const repeatOption = statusEl.querySelector('option[value="REPEATING"]');
    if (repeatOption) {
      repeatOption.dataset.i18n = reading ? 'status_rereading' : 'status_repeating';
      repeatOption.textContent = reading ? t('status_rereading', 'Rereading') : t('status_repeating', 'Rewatching');
    }
  }
  if (scoreEl) scoreEl.value = item.score > 0 ? String(item.score) : "";

  if (modal) modal.style.display = "flex";
  if (typeof window.prepareLibraryRatingScope === "function") window.prepareLibraryRatingScope(item);
}

function closeLibraryEditModal() {
  const modal = document.getElementById("modal-library-edit");
  if (modal) modal.style.display = "none";
  window.currentEditingLibraryItem = null;
}

async function submitLibraryEdit() {
  const item = window.currentEditingLibraryItem;
  if (!item || !item.id) return;

  const progEl = document.getElementById("edit-lib-progress");
  const statusEl = document.getElementById("edit-lib-status");
  const scoreEl = document.getElementById("edit-lib-score");

  const progress = parseInt(progEl.value, 10);
  const status = statusEl.value;
  const rawScore = scoreEl ? scoreEl.value.trim() : "";
  const score = rawScore === "" ? 0 : Number(rawScore);
  if (!Number.isFinite(score) || score < 0 || score > 10 || Math.abs(score * 10 - Math.round(score * 10)) > 1e-8) {
    showToast(t("library_score_invalid", "Enter a rating from 0 to 10 with at most one decimal place"), "error");
    return;
  }
  const scoreChanged = rawScore !== (item.score > 0 ? String(item.score) : "");
  const playbackChanged = progress !== (item.progress || 0) || status !== (item.status || "CURRENT").toUpperCase();
  const payload = {};
  // Saving an unchanged item can still reconcile an earlier missed update.
  // A rating-only edit must never submit a playback correction.
  if (!scoreChanged || playbackChanged) {
    payload.progress = progress;
    payload.status = status;
  }
  if (scoreChanged || !playbackChanged && item.score > 0) payload.score = score;

  try {
    const res = await fetch(`/api/v1/library/${encodeURIComponent(item.id)}`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    });
    if (!res.ok) {
      const errData = await res.json().catch(() => ({}));
      throw new Error(errData.error || `HTTP ${res.status}`);
    }
    const data = await res.json();
    const queued = data.queued_trackers || [];
    const disabledCorrections = Object.keys(data.correction_diagnostics || {});
    if (disabledCorrections.length) {
      showToast(t("library_correction_disabled", "Saved locally. Correction synchronization is disabled for {trackers}.", { trackers: disabledCorrections.join(", ") }), "warning");
    } else {
      showToast(queued.length ? t(data.changed ? "library_updated_sync" : "library_saved_sync", data.changed ? "Library updated; syncing {trackers}" : "Library saved; syncing {trackers}", { trackers: queued.join(", ") }) : !data.changed ? t("library_no_changes", "No changes to save") : t("library_updated_local", "Library updated locally; no connected tracker ID available"), "success");
    }
    closeLibraryEditModal();
    if (data.rating_conflicts?.length && typeof window.openRatingChoiceDialog === "function") window.openRatingChoiceDialog(data.rating_conflicts);
    libraryPageCache.clear();
    loadLibraryData();
  } catch (err) {
    showToast(t("library_update_error", "Could not update item: {error}", { error: err.message }), "error");
  }
}

async function deleteCurrentLibraryItem() {
  const item = window.currentEditingLibraryItem;
  if (!item || !item.id) return;

  const ok = await showConfirmModal({
    title: t("library_remove_title", "Remove from Library"),
    message: t("library_remove_confirm", "Remove “{title}” from your library? Tracking history will be preserved.", { title: item.title }),
    confirmText: t("library_remove_action", "Delete Item"),
    cancelText: t("btn_cancel", "Cancel"),
    isDanger: true
  });
  if (!ok) return;

  try {
    const res = await fetch(`/api/v1/library/${encodeURIComponent(item.id)}`, {
      method: "DELETE"
    });
    if (!res.ok) {
      throw new Error(`HTTP ${res.status}`);
    }
    showToast(t("library_removed", "Removed “{title}” from library", { title: item.title }), "info");
    closeLibraryEditModal();
    libraryPageCache.clear();
    loadLibraryData();
  } catch (err) {
    showToast(t("library_remove_error", "Could not delete item: {error}", { error: err.message }), "error");
  }
}

function renderSavedLibraryConnection(provider, data) {
  const connected = !!data.connected;
  window[provider + 'SavedConnection'] = connected ? { ...data } : null;
  window[provider === 'silo' ? 'isSiloConfigured' : 'isJellyfinConfigured'] = connected;
  const label = document.getElementById(provider + '-connection-label');
  if (label) {
    if (label.dataset) label.dataset.i18n = connected ? 'status_connected' : 'status_not_connected';
    label.textContent = t(connected ? 'status_connected' : 'status_not_connected', connected ? 'Connected' : 'Not connected');
  }
  document.getElementById(provider + '-connection-status')?.classList.toggle('connected', connected);
  const user = document.getElementById(provider + '-summary-user');
  const url = document.getElementById(provider + '-summary-url');
  if (user) user.textContent = connected ? '@' + data.profile_name : '';
  if (url) url.textContent = connected ? data.server_url : '';
  showSavedLibrarySetup(provider, !connected);
}
function showSavedLibrarySetup(provider, edit) {
  const saved = window[provider + 'SavedConnection'];
  const editing = !saved || edit;
  window[provider + 'ConnectionEditing'] = editing;
  const summary = document.getElementById(provider + '-view-connected');
  const form = document.getElementById('form-' + provider + '-settings');
  const cancel = document.getElementById('btn-cancel-' + provider + '-edit');
  if (summary) summary.style.display = saved && !editing ? 'block' : 'none';
  if (form) form.style.display = editing ? 'block' : 'none';
  if (cancel) cancel.style.display = saved && editing ? 'inline-flex' : 'none';
  const url = document.getElementById(provider + '-url');
  const key = document.getElementById(provider === 'silo' ? 'silo-key' : 'jellyfin-api-key');
  const profile = document.getElementById(provider === 'silo' ? 'silo-profile' : 'jellyfin-username');
  if (url) { url.value = saved?.server_url || ''; url.disabled = !editing; }
  if (key) { key.value = ''; key.required = !saved; key.disabled = !editing; }
  if (profile) {
    if (provider === 'silo') profile.innerHTML = saved ? `<option value="${escapeHtml(saved.profile_id)}">${escapeHtml(saved.profile_name)}</option>` : '<option value="">—</option>';
    else profile.value = saved?.profile_name || '';
    profile.disabled = !editing;
  }
  const status = document.getElementById(provider + '-status');
  if (status) status.textContent = '';
}
function showSiloSetup(edit) { showSavedLibrarySetup('silo', edit); }
function showJellyfinSetup(edit) { showSavedLibrarySetup('jellyfin', edit); }
function renderJellyfinConnection(data = {}) {
  renderSavedLibraryConnection('jellyfin', { ...data, profile_name: data.username || '' });
  const webhook = document.getElementById('jellyfin-webhook-target');
  if (webhook) webhook.value = data.connected ? (data.webhook_url || '') : '';
}
async function testSavedLibraryConnection(provider, button) {
  if (button) button.disabled = true;
  try {
    const response = await fetch(`/api/v1/integrations/${provider}/test`);
    const data = await parseResponse(response);
    if (!response.ok) throw new Error(data.error || `HTTP ${response.status}`);
    showToast(t('connection_test_ok', 'Connection verified'), 'success');
  } catch (err) { showToast(err.message, 'error'); }
  finally { if (button) button.disabled = false; }
}
function siloServerChanged() {
  if (!window.siloConnectionEditing) return;
  const profile = document.getElementById('silo-profile');
  profile.innerHTML = '<option value="">—</option>';
  const saved = window.siloSavedConnection;
  document.getElementById('silo-key').required = !saved || document.getElementById('silo-url').value.trim().replace(/\/$/, '') !== saved.server_url;
  document.getElementById('silo-status').textContent = t('connection_reload_profiles', 'Load profiles for this server, then save the connection.');
}
function siloProfileChanged() {
  document.getElementById('silo-status').textContent = t('connection_save_profile', 'Save the connection to confirm this profile.');
}

async function siloRequest(path, body) {
  const res = await fetch(`/api/v1/integrations/silo/${path}`, body === undefined ? {} : {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body)
  });
  const data = await parseResponse(res);
  if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
  return data;
}
function siloConnectionFields() {
  return { server_url: document.getElementById("silo-url").value.trim(), api_key: document.getElementById("silo-key").value.trim() };
}
async function loadSiloProfiles() {
  if (!window.siloConnectionEditing) return;
  try {
    const data = await siloRequest("connect", {...siloConnectionFields(), discover_only:true});
    const select = document.getElementById("silo-profile");
    select.innerHTML = '<option value="">—</option>' + (data.profiles || []).map(p => `<option value="${escapeHtml(p.id)}">${escapeHtml(p.name)}</option>`).join("");
    if (data.profiles?.length === 1) select.value = data.profiles[0].id;
    siloProfileChanged();
  } catch (err) { showToast(err.message, "error"); }
}
async function saveSiloConnection(event) {
  event.preventDefault();
  if (!window.siloConnectionEditing) return;
  const profile = document.getElementById("silo-profile").value;
  if (!profile) { showToast(t('connection_choose_profile', 'Choose a profile before saving.'), 'warning'); return; }
  const button = event.submitter;
  if (button) button.disabled = true;
  try {
    const data = await siloRequest("connect", { ...siloConnectionFields(), profile_id: profile });
    if (data.status !== 'connected') throw new Error(t('connection_choose_profile', 'Choose a profile before saving.'));
    document.getElementById("silo-key").value = "";
    await loadSiloSettings();
    await loadSyncRouting();
    showToast(t('connection_saved', 'Connection saved'), 'success');
  } catch (err) { showToast(err.message, "error"); }
  finally { if (button) button.disabled = false; }
}
async function loadSiloSettings() {
  const status = document.getElementById("silo-status");
  if (!status) return;
  try {
    const data = await siloRequest("status");
    renderSavedLibraryConnection('silo', data);
    updatePlexDependentUI(window.isPlexConfigured);
  } catch (err) { status.textContent = err.message; }
}
async function disconnectSilo() {
  if (!await showConfirmModal({title:t("silo_disconnect", "Disconnect Silo"), message:t("silo_disconnect_confirm", "Remove the Silo connection for your Dango user?"), confirmText:t("silo_disconnect", "Disconnect Silo"), isDanger:true})) return;
  try {
    await siloRequest("disconnect", {});
    await loadSiloSettings(); await loadSyncRouting();
  } catch (err) { showToast(err.message, "error"); }
}

// ==========================================================================
// Database Backups (SQLite WAL snapshots via VACUUM INTO)
// ==========================================================================
function formatBackupBytes(bytes) {
  if (!bytes || bytes < 1024) return `${bytes || 0} B`;
  const units = ["KB", "MB", "GB"];
  let value = bytes / 1024;
  let idx = 0;
  while (value >= 1024 && idx < units.length - 1) { value /= 1024; idx++; }
  return `${value.toFixed(1)} ${units[idx]}`;
}

async function loadDatabaseBackups() {
  const card = document.getElementById("system-backups-card");
  const tbody = document.getElementById("system-backups-tbody");
  if (!card || !tbody) return;
  if (window.currentUser && window.currentUser.role !== "admin") {
    card.style.display = "none";
    return;
  }
  card.style.display = "";
  try {
    const res = await fetch("/api/v1/system/backups");
    if (res.status === 403) { card.style.display = "none"; return; }
    if (!res.ok) throw new Error((await res.json().catch(() => ({}))).error || `HTTP ${res.status}`);
    const data = await res.json();
    const backups = Array.isArray(data.backups) ? data.backups : [];
    if (!backups.length) {
      tbody.innerHTML = `<tr><td colspan="5" style="padding: 1rem; color: var(--text-muted);">${escapeHtml(t("settings_backups_empty", "No backups created yet."))}</td></tr>`;
      return;
    }
    tbody.innerHTML = backups.map(b => {
      const count = Array.isArray(b.files) ? b.files.length : 1;
      const contentLabel = b.include_caches
        ? t("settings_backups_full", "Full ({count} DBs)", { count })
        : t("settings_backups_core", "Core (dango.db)");
      const created = b.created_at ? new Date(b.created_at).toLocaleString() : "—";
      const safeName = escapeHtml(b.name);
      const urlName = encodeURIComponent(b.name);
      return `
        <tr class="backup-row" style="border-top: 1px solid var(--border-subtle);">
          <td class="backup-col-archive" style="padding: 0.65rem 0.75rem; font-family: var(--font-mono); color: var(--text-main);">${safeName}</td>
          <td class="backup-col-meta" data-label="${escapeHtml(t("settings_backups_col_created", "Created"))}" style="padding: 0.65rem 0.75rem; color: var(--text-secondary);">${escapeHtml(created)}</td>
          <td class="backup-col-meta" data-label="${escapeHtml(t("settings_backups_col_content", "Content"))}" style="padding: 0.65rem 0.75rem; color: var(--text-secondary);">${escapeHtml(contentLabel)}</td>
          <td class="backup-col-meta" data-label="${escapeHtml(t("settings_backups_col_size", "Size"))}" style="padding: 0.65rem 0.75rem; font-family: var(--font-mono); color: var(--text-secondary);">${escapeHtml(formatBackupBytes(b.size_bytes))}</td>
          <td class="backup-col-actions" style="padding: 0.65rem 0.75rem; text-align: right; white-space: nowrap;">
            <div class="backup-actions-group">
              <a class="btn btn-sm btn-secondary" href="/api/v1/system/backups/${urlName}/download">${escapeHtml(t("settings_backups_download", "Download"))}</a>
              <button type="button" class="btn btn-sm btn-secondary" onclick="restoreDatabaseBackup('${safeName}')">${escapeHtml(t("settings_backups_restore", "Restore"))}</button>
              <button type="button" class="btn btn-sm btn-danger" onclick="deleteDatabaseBackup('${safeName}')">${escapeHtml(t("settings_backups_delete", "Delete"))}</button>
            </div>
          </td>
        </tr>`;
    }).join("");
  } catch (err) {
    tbody.innerHTML = `<tr><td colspan="5" style="padding: 1rem; color: var(--badge-red-text);">${escapeHtml(err.message)}</td></tr>`;
  }
}

async function createDatabaseBackup() {
  const btn = document.getElementById("btn-create-backup");
  const includeCaches = !!document.getElementById("backup-include-caches")?.checked;
  if (btn) btn.disabled = true;
  try {
    const res = await fetch("/api/v1/system/backups", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ include_caches: includeCaches })
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    showToast(`Backup created: ${data.backup?.name || ""}`, "success");
    await loadDatabaseBackups();
  } catch (err) {
    showToast(err.message, "error");
  } finally {
    if (btn) btn.disabled = false;
  }
}

async function restoreDatabaseBackup(name) {
  const ok = await showConfirmModal({
    title: "Restore database backup?",
    message: `Before replacing your databases with ${name}, Dango automatically creates a pre-restore safety backup.`,
    confirmText: "Restore",
    isDanger: true
  });
  if (!ok) return;
  try {
    const res = await fetch("/api/v1/system/backups/restore", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name })
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    showBackupRestartBanner(data.pre_restore_backup);
    showToast("Backup restored. Restart Dango to load the restored databases.", "success");
    await loadDatabaseBackups();
  } catch (err) {
    showToast(err.message, "error");
  }
}

async function uploadAndRestoreBackup(event) {
  const file = event?.target?.files?.[0];
  if (event?.target) event.target.value = "";
  if (!file) return;
  const ok = await showConfirmModal({
    title: "Upload and restore backup?",
    message: `Before replacing your databases with ${file.name}, Dango automatically creates a pre-restore safety backup.`,
    confirmText: "Restore",
    isDanger: true
  });
  if (!ok) return;
  try {
    const form = new FormData();
    form.append("file", file);
    const res = await fetch("/api/v1/system/backups/restore", { method: "POST", body: form });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    showBackupRestartBanner(data.pre_restore_backup);
    showToast("Backup restored. Restart Dango to load the restored databases.", "success");
    await loadDatabaseBackups();
  } catch (err) {
    showToast(err.message, "error");
  }
}

function showBackupRestartBanner(safetyBackupName) {
  const banner = document.getElementById("backup-restart-banner");
  if (!banner) return;
  banner.style.display = "block";
  banner.textContent = safetyBackupName
    ? `Backup restored. Automatic safety snapshot saved as ${safetyBackupName}. Restart Dango to load the restored databases.`
    : "Backup restored. Restart Dango to load the restored databases.";
}

async function deleteDatabaseBackup(name) {
  const ok = await showConfirmModal({
    title: "Delete backup?",
    message: `Permanently delete ${name}?`,
    confirmText: "Delete",
    isDanger: true
  });
  if (!ok) return;
  try {
    const res = await fetch(`/api/v1/system/backups/${encodeURIComponent(name)}`, { method: "DELETE" });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    await loadDatabaseBackups();
  } catch (err) {
    showToast(err.message, "error");
  }
}

async function checkForUpdates(force = false) {
  const statusEl = document.getElementById("about-update-status");
  const verEl = document.getElementById("about-version-value");
  const btn = document.getElementById("btn-check-updates");
  if (!statusEl) return;
  if (window.currentUser && window.currentUser.role !== "admin") return;
  if (btn) btn.disabled = true;
  if (force) statusEl.textContent = "Checking...";
  try {
    const res = await fetch(`/api/v1/system/update${force ? "?force=1" : ""}`);
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    const data = await res.json();
    if (verEl && data.current_version) verEl.textContent = `v${String(data.current_version).replace(/^v/, "")}`;
    if (data.error) {
      statusEl.textContent = data.error;
      statusEl.style.color = "var(--text-muted)";
    } else if (data.update_available && data.latest_version) {
      const safeVer = escapeHtml(data.latest_version);
      const safeUrl = data.release_url ? escapeHtml(data.release_url) : "";
      statusEl.style.color = "var(--badge-green-text)";
      statusEl.innerHTML = safeUrl
        ? `Update available: <a href="${safeUrl}" target="_blank" rel="noopener noreferrer" style="color: inherit; text-decoration: underline;">${safeVer}</a>`
        : `Update available: ${safeVer}`;
    } else {
      statusEl.style.color = "var(--text-secondary)";
      statusEl.textContent = "You are up to date.";
    }
  } catch (err) {
    statusEl.style.color = "var(--text-muted)";
    statusEl.textContent = "Could not check for updates.";
  } finally {
    if (btn) btn.disabled = false;
  }
}
