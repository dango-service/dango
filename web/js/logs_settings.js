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
if (typeof window !== "undefined") window.toggleUserStatus = toggleUserStatus;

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
if (typeof window !== "undefined") window.deleteUserProfile = deleteUserProfile;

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

