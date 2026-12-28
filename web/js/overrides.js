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

