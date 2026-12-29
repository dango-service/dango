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

