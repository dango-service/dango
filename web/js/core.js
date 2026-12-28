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

