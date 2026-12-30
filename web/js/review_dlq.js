// 4. Review Queue
window.currentReviewFilter = "all";
window.updateReviewFilterCounts = function () {
  const matchesCount = Array.isArray(window.cachedReviewItems) ? window.cachedReviewItems.length : 0;
  const ratingsCount = Number(window.ratingConflictCount) || 0;
  const allCount = matchesCount + ratingsCount;
  const setText = (id, value) => {
    const el = document.getElementById(id);
    if (el) el.textContent = String(value);
  };
  setText("review-count-all", allCount);
  setText("review-count-matches", matchesCount);
  setText("review-count-ratings", ratingsCount);
  const badge = document.getElementById("sidebar-review-badge");
  if (badge) {
    if (allCount > 0) {
      badge.textContent = String(allCount);
      badge.style.display = "inline-block";
    } else {
      badge.style.display = "none";
    }
  }
  const mode = window.currentReviewFilter || "all";
  const ratingsPanel = document.getElementById("rating-conflict-panel");
  const matchesBody = document.getElementById("review-table-body");
  if (ratingsPanel) {
    ratingsPanel.hidden = mode === "matches" || (mode === "all" && ratingsCount === 0);
    if (mode === "ratings" && ratingsCount === 0) {
      const cols = window.currentUser?.role === "admin" ? 8 : 7;
      ratingsPanel.innerHTML = `<tr><td colspan="${cols}" style="text-align:center; color: var(--text-muted); padding: 2rem;">No pending rating choices.</td></tr>`;
    }
  }
  if (matchesBody) {
    const showMatches = mode === "matches" || (mode === "all" && (matchesCount > 0 || ratingsCount === 0));
    matchesBody.style.display = showMatches ? "" : "none";
  }
  const showingRatingsOnly = mode === "ratings" || (mode === "all" && ratingsCount > 0 && matchesCount === 0);
  const showingMixed = mode === "all" && ratingsCount > 0 && matchesCount > 0;
  const headers = showingRatingsOnly
    ? ["Title", "Tracker", "Current", "New Rating", "Preference"]
    : showingMixed
      ? ["Item", "Target", "Current / Source", "Target / Value", "Option"]
      : ["Source Series", "Candidate Match", "Source Range", "Target Range", "Target Season (optional)"];
  ["th-review-col2", "th-review-col3", "th-review-col4", "th-review-col5", "th-review-col6"].forEach((id, i) => setText(id, headers[i]));
  const btnApproveAll = document.getElementById("btn-approve-all-review");
  if (btnApproveAll && mode === "ratings") btnApproveAll.style.display = "none";
};
window.setReviewFilter = function (mode) {
  window.currentReviewFilter = ["all", "matches", "ratings"].includes(mode) ? mode : "all";
  document.querySelectorAll("[data-review-filter]").forEach(btn => {
    btn.classList.toggle("active", btn.dataset.reviewFilter === window.currentReviewFilter);
  });
  window.updateReviewFilterCounts();
};

async function loadReviewQueue() {
  if (typeof window.loadRatingConflictPanel === "function") window.loadRatingConflictPanel();
  try {
    const isAdmin = (window.currentUser?.role === "admin");
    const thUser = document.getElementById("th-review-user");

    if (thUser) thUser.style.display = isAdmin ? "" : "none";

    const res = await fetch("/api/v1/review");
    const items = await res.json();
    window.cachedReviewItems = items;
    if (typeof window.updateReviewFilterCounts === "function") window.updateReviewFilterCounts();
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

