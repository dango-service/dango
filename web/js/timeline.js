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

