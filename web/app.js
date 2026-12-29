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
  if (window.libraryEditSubmitting) return;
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
  if (!scoreChanged || playbackChanged) {
    payload.progress = progress;
    payload.status = status;
  }
  if (scoreChanged) payload.score = score;

  window.libraryEditSubmitting = true;
  const submitBtn = typeof document.querySelector === "function" ? document.querySelector("#modal-library-edit button[type='submit'], #modal-library-edit .btn-primary") : null;
  if (submitBtn) submitBtn.disabled = true;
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
  } finally {
    window.libraryEditSubmitting = false;
    if (submitBtn) submitBtn.disabled = false;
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
