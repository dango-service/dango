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

