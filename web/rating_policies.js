/* Rating configuration is user-scoped. Playback never supplies an edit order. */
(() => {
  const messages = {
    title: 'Rating choices', local_part: 'Add a part without a catalog entry', local_help: 'Keep a separate local rating for content absent from a tracker. Link only the actual destinations in a grouping; no catalog ID is invented.', local_score: 'This part’s own rating (optional)', local_title: 'Part title', rule: 'Watching episodes and running scans never count as editing a rating. Only an explicit rating edit changes which part is the latest.',
    global: 'General preferences', tracker: 'Tracker exception', inherit: 'Inherit', save: 'Save preferences', saved: 'Preferences saved',
    value: 'Rating to send', overwrite: 'Replace an existing remote rating', import: 'Import a grouped rating', weights: 'Average calculation',
    ask: 'Ask when an entry contains several parts', latest: 'Latest explicitly edited part', joint: 'Separate rating for the whole group', selected: 'Selected part', average: 'Average of rated parts', none: 'Do not synchronize ratings',
    always: 'When the chosen rating changes', unrated: 'Only when the remote entry is unrated', confirm: 'Ask before replacing a different rating', preserve: 'Preserve the remote rating',
    group: 'Keep only as the group rating', all: 'Copy to all related parts', import_selected: 'Copy only to the selected part', import_none: 'Do not import', simple: 'Simple average', weighted: 'Use member weights',
    groups: 'Native tracker entries', show_single: 'Include entries with only one part', create: 'Create a grouping or tracker-specific rating', edit: 'Edit grouping',
    group_name: 'Group name', target: 'Native tracker ID', media: 'Media type', members: 'Related library entries and weights', manual: 'Group rating (0–10)', part: 'Selected source part',
    group_save: 'Save grouping', apply: 'Synchronize this group now', import_now: 'Import last observed rating', remote: 'Last observed remote rating', not_rated: 'Unrated',
    pending: 'Rating choices requiring confirmation', shared: 'These catalogs group the content differently. Choose the rating for each native entry.',
    requested: 'Rating to send', accept: 'Send this rating', reject: 'Keep remote rating', remember: 'Remember decision for this group', remember_hint: 'On Send: saves the entered rating for this group. On Keep: saves the remote rating and stops asking to overwrite it.',
    no_groups: 'No rating groups are known yet. You can create one by selecting the actual tracker entry and its library parts.', no_pending: 'No pending rating choices.',
    scope: 'General preferences → tracker exception → group exception. Group settings take precedence.',
    conditional: 'This part shares a tracker entry with other parts.', customize: 'Ratings by tracker',
    common: 'Use one value for all displayed destinations', send_all: 'Save and synchronize these tracker values',
    import_confirm: 'Apply the last observed remote rating using this group’s import preference?', import_done: 'Import preference applied',
    error: 'Could not update rating preferences: {error}', reason_shared_target: 'Several parts share this entry', reason_no_manual_order: 'No explicit edit establishes which part should win',
    reason_joint_score_missing: 'Choose a joint rating', reason_selected_part_missing: 'Choose the source part', reason_overwrite_confirmation: 'This would replace a different remote rating',
    loading: 'Loading rating preferences…', close: 'Close', selected_missing: 'No part selected', shared_count: '{count} related parts',
  };
  const label = (key, params = {}) => typeof t === 'function' ? t(`rp_${key}`, messages[key] || key, params) : (messages[key] || key);
  const esc = value => escapeHtml(String(value ?? ''));
  const state = { data: null, showSingle: false, loading: null, modalEntry: '', changed: false };
  window.ratingPolicyMessages = messages;

  async function request(url, body, method = 'POST') {
    const response = await fetch(url, body === undefined ? {} : { method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
    const result = await response.json();
    if (!response.ok) throw new Error(result.error || `HTTP ${response.status}`);
    return result;
  }
  function notify(error) { showToast(label('error', { error: error.message || error }), 'error'); }
  function option(value, text, selected) { return `<option value="${esc(value)}"${value === selected ? ' selected' : ''}>${esc(text)}</option>`; }
  function scoreText(value) { return value == null || value === 0 ? label('not_rated') : `${value}/10`; }
  function policyControls(policy = {}, inherit = true) {
    const select = (name, title, options) => `<label>${esc(label(title))}<select class="form-control" name="${name}">${inherit ? option('', label('inherit'), policy[name] || '') : ''}${options.map(([value, key]) => option(value, label(key), policy[name] || '')).join('')}</select></label>`;
    return `<div class="rp-grid">${select('value_source', 'value', [['ask', 'ask'], ['latest', 'latest'], ['joint', 'joint'], ['selected', 'selected'], ['average', 'average'], ['none', 'none']])}
      ${select('overwrite', 'overwrite', [['always', 'always'], ['unrated', 'unrated'], ['ask', 'confirm'], ['preserve', 'preserve']])}
      ${select('import', 'import', [['group', 'group'], ['all', 'all'], ['selected', 'import_selected'], ['none', 'import_none']])}
      <label>${esc(label('weights'))}<select class="form-control" name="weighted">${inherit ? option('', label('inherit'), policy.weighted == null ? '' : String(policy.weighted)) : ''}${option('false', label('simple'), policy.weighted == null && inherit ? '' : String(policy.weighted ?? false))}${option('true', label('weighted'), String(policy.weighted))}</select></label></div>`;
  }
  function readPolicy(form) {
    const value = name => form.elements.namedItem(name)?.value || '';
    return { value_source: value('value_source'), overwrite: value('overwrite'), import: value('import'), weighted: value('weighted') === '' ? null : value('weighted') === 'true' };
  }
  async function data(force = false) {
    if (!force && state.data) return state.data;
    if (state.loading) return state.loading;
    state.loading = request('/api/v1/rating-policies').then(result => { state.data = result; return result; }).finally(() => { state.loading = null; });
    return state.loading;
  }
  function bind(root) {
    if (!root || root.dataset.rpBound) return;
    root.dataset.rpBound = 'true';
    root.addEventListener('submit', async event => {
      const form = event.target.closest('form[data-rp-form]');
      if (!form) return;
      event.preventDefault(); event.stopPropagation();
      const submit = form.querySelector('button[type="submit"]'); if (submit) submit.disabled = true;
      try {
        if (form.dataset.rpForm === 'part') {
          const raw=form.elements.namedItem('score').value.trim();
          await request('/api/v1/rating-parts', { title: form.elements.namedItem('title').value, media_type: form.elements.namedItem('media_type').value, score: raw === '' ? null : Number(raw) });
          document.getElementById('modal-rating-choices')?.close();
        } else if (form.dataset.rpForm === 'group') {
          const members = [...form.querySelectorAll('input[name="member"]:checked')].map(input => ({ library_id: input.value, weight: Number(input.closest('.rp-member').querySelector('[name="weight"]').value) }));
          const manual = form.elements.namedItem('manual_score').value.trim();
          await request('/api/v1/rating-groups', { tracker: form.elements.namedItem('tracker').value, media_type: form.elements.namedItem('media_type').value,
            target_id: form.elements.namedItem('target_id').value.trim(), title: form.elements.namedItem('title').value.trim(),
            manual_score: manual === '' ? null : Number(manual), selected_library_id: form.elements.namedItem('selected_library_id').value,
            members, override: readPolicy(form) });
        } else {
          await request('/api/v1/rating-policies', { scope: form.dataset.rpForm, key: form.dataset.rpForm === 'tracker' ? form.elements.namedItem('tracker').value : '', policy: readPolicy(form) }, 'PUT');
        }
        state.changed = true;
        await window.loadRatingPolicies(true);
        showToast(label('saved'), 'success');
      } catch (error) { notify(error); } finally { if (submit) submit.disabled = false; }
    });
    root.addEventListener('change', event => {
      if (event.target.id === 'rp-show-single') { state.showSingle = event.target.checked; renderSettings(); }
      if (event.target.matches('[data-rp-tracker]')) {
        const selected = state.data.settings.find(setting => setting.scope === 'tracker' && setting.key === event.target.value)?.policy || {};
        event.target.closest('form').querySelector('[data-rp-controls]').innerHTML = policyControls(selected);
      }
    });
    root.addEventListener('click', async event => {
      const button = event.target.closest('[data-rp-action]'); if (!button) return;
      event.stopPropagation();
      const action = button.dataset.rpAction; button.disabled = true;
      try {
        if (action === 'edit') { renderGroupEditor(button.dataset.id); return; }
        if (action === 'create') { renderGroupEditor(''); return; }
        if (action === 'local-part') { openLocalPart(); return; }
        if (action === 'close') { document.getElementById('modal-rating-choices')?.close(); return; }
        if (action === 'import') {
          if (!(await showConfirmModal({ title: label('import_now'), message: label('import_confirm') }))) return;
          await request(`/api/v1/rating-groups/${encodeURIComponent(button.dataset.id)}/import`, {});
          showToast(label('import_done'), 'success');
        }
        if (action === 'sync') {
          const result = await request(`/api/v1/rating-groups/${encodeURIComponent(button.dataset.id)}/sync`, {});
          if (result.rating_conflicts?.length) await window.openRatingChoiceDialog(result.rating_conflicts);
        }
        if (action === 'accept' || action === 'reject') {
          const row = button.closest('[data-rating-event]');
          const score = Number(row.querySelector('[name="choice_score"]').value);
          if (!Number.isFinite(score) || score < 0 || score > 10) throw new Error(label('requested'));
          await request(`/api/v1/rating-conflicts/${encodeURIComponent(row.dataset.ratingEvent)}`, { score, accept: action === 'accept', remember: row.querySelector('[name="remember"]').checked });
          await window.loadRatingConflictPanel();
          const fresh = await request('/api/v1/rating-conflicts');
          renderChoiceModal(fresh.conflicts);
          if (!fresh.conflicts.length) document.getElementById('modal-rating-choices')?.close();
          if (typeof loadTimeline === 'function') loadTimeline();
        }
        if (action === 'send-values') await saveDestinationValues();
        state.data = null;
      } catch (error) { notify(error); } finally { button.disabled = false; }
    });
  }
  function renderSettings() {
    const root = document.getElementById('rating-policies-settings'); if (!root || !state.data) return;
    const value = state.data;
    const global = value.settings.find(setting => setting.scope === 'global')?.policy || value.defaults;
    const trackers = (value.trackers || []).filter(tracker => tracker.capabilities?.supports_ratings);
    root.innerHTML = `<p class="setting-desc">${esc(label('rule'))}</p><p class="setting-desc">${esc(label('scope'))}</p>
      <section class="settings-group-card" data-rp-section="global"><h3>${esc(label('global'))}</h3><form data-rp-form="global">${policyControls(global, false)}<button type="submit" class="btn btn-primary">${esc(label('save'))}</button></form></section>
      <section class="settings-group-card" data-rp-section="tracker"><h3>${esc(label('tracker'))}</h3><form data-rp-form="tracker"><label>${esc(label('tracker'))}<select class="form-control" name="tracker" data-rp-tracker>${trackers.map(tracker => option(tracker.id, tracker.display_name, trackers[0]?.id)).join('')}</select></label>
      <div data-rp-controls>${policyControls(value.settings.find(setting => setting.scope === 'tracker' && setting.key === trackers[0]?.id)?.policy || {})}</div><button type="submit" class="btn btn-primary">${esc(label('save'))}</button></form></section>
      <section class="settings-group-card" data-rp-section="groups"><h3>${esc(label('groups'))}</h3><label><input id="rp-show-single" type="checkbox"${state.showSingle ? ' checked' : ''}> ${esc(label('show_single'))}</label>
      <button type="button" class="btn btn-secondary" data-rp-action="create">${esc(label('create'))}</button><button type="button" class="btn btn-secondary" data-rp-action="local-part">${esc(label('local_part'))}</button>
      <div id="rp-groups">${value.groups.filter(group => state.showSingle || group.members.length > 1 || Object.values(group.override || {}).some(v => v != null && v !== '')).map(group => `<article class="rp-group"><h4>${esc(group.title || group.target_id)} <span class="badge">${esc(group.tracker)}</span></h4>
        <p><code>${esc(group.target_id)}</code> · ${esc(label('shared_count', { count: group.members.length }))} · ${esc(label('remote'))}: ${esc(scoreText(group.remote_score))}</p>
        <ul>${group.members.map(member => `<li>${esc(member.title)} · ${esc(scoreText(member.score))}</li>`).join('')}</ul>
        <p>${esc(label('value'))}: ${esc(label(group.policy.value_source))}</p>
        <button class="btn btn-secondary" type="button" data-rp-action="edit" data-id="${esc(group.id)}">${esc(label('edit'))}</button>
        <button class="btn btn-secondary" type="button" data-rp-action="sync" data-id="${esc(group.id)}">${esc(label('apply'))}</button>
        <button class="btn btn-secondary" type="button" data-rp-action="import" data-id="${esc(group.id)}"${group.remote_score == null ? ' disabled' : ''}>${esc(label('import_now'))}</button></article>`).join('') || `<p>${esc(label('no_groups'))}</p>`}</div></section><div id="rp-group-editor"></div>`;
    bind(root);
    window.DangoMobile?.settingsRendered();
  }
  function renderGroupEditor(id) {
    const root = document.getElementById('rp-group-editor'); if (!root || !state.data) return;
    const group = state.data.groups.find(item => item.id === id) || { members: [], override: {} };
    const trackers = state.data.trackers.filter(tracker => tracker.capabilities?.supports_ratings);
    root.innerHTML = `<section class="settings-group-card"><h3>${esc(label(id ? 'edit' : 'create'))}</h3><form data-rp-form="group">
      <div class="rp-grid"><label>${esc(label('group_name'))}<input class="form-control" name="title" value="${esc(group.title)}"></label>
      <label>${esc(label('tracker'))}<select class="form-control" name="tracker">${trackers.map(tracker => option(tracker.id, tracker.display_name, group.tracker)).join('')}</select></label>
      <label>${esc(label('target'))}<input class="form-control" name="target_id" required placeholder="simkl:12345" value="${esc(group.target_id)}"></label>
      <label>${esc(label('media'))}<select class="form-control" name="media_type">${['anime', 'show', 'movie', 'manga'].map(kind => option(kind, typeof t === 'function' ? t(`media_${kind}`, kind) : kind, group.media_type)).join('')}</select></label></div>
      <fieldset class="rp-members"><legend>${esc(label('members'))}</legend>${state.data.entries.map(entry => { const member = group.members.find(m => m.library_id === entry.id); return `<label class="rp-member"><input type="checkbox" name="member" value="${esc(entry.id)}"${member ? ' checked' : ''}><span>${esc(entry.title)} <small>${esc(entry.media_type)}${entry.mal_id ? ` · MAL ${esc(entry.mal_id)}` : ''}${entry.anilist_id ? ` · AniList ${esc(entry.anilist_id)}` : ''}</small></span><input class="form-control" type="number" name="weight" min="0.1" max="1000000" step="0.1" value="${esc(member?.weight || 1)}" aria-label="${esc(label('weights'))}"></label>`; }).join('')}</fieldset>
      <div class="rp-grid"><label>${esc(label('manual'))}<input class="form-control" type="number" name="manual_score" min="0" max="10" step="0.1" value="${esc(group.manual_score)}"></label>
      <label>${esc(label('part'))}<select class="form-control" name="selected_library_id">${option('', label('selected_missing'), group.selected_library_id)}${state.data.entries.map(entry => option(entry.id, entry.title, group.selected_library_id)).join('')}</select></label></div>
      ${policyControls(group.override)}<button class="btn btn-primary" type="submit">${esc(label('group_save'))}</button></form></section>`;
    root.scrollIntoView({ behavior: 'smooth', block: 'start' });
    window.DangoMobile?.settingsRendered();
  }
  function choiceRows(conflicts) {
    return conflicts.map(c => {
      const trackerKey = String(c.tracker || '').toLowerCase();
      const icon = typeof Icons === 'object' && Icons?.[trackerKey] ? Icons[trackerKey] : '';
      return `<article class="rp-group rp-choice-card" data-rating-event="${esc(c.event_id)}">
        <div class="rp-choice-header">
          <div class="rp-choice-title-wrap">
            <h4>${esc(c.title)}</h4>
            <span class="badge rp-tracker-badge rp-tracker-${esc(trackerKey)}">${icon}<span>${esc(String(c.tracker || '').toUpperCase())}</span></span>
            <code class="rp-target-pill">${esc(c.target_id)}</code>
          </div>
          <span class="rp-remote-pill">${esc(label('remote'))}: <strong>${esc(scoreText(c.remote))}</strong></span>
        </div>
        <p class="rp-choice-reason">${esc(label(`reason_${c.reason}`))}</p>
        <div class="rp-choice-controls">
          <label class="rp-score-field">
            <span>${esc(label('requested'))}</span>
            <input class="form-control rp-score-input" name="choice_score" type="number" min="0" max="10" step="0.1" value="${esc(c.requested)}">
          </label>
          <label class="rp-remember-field" title="${esc(label('remember_hint'))}">
            <input name="remember" type="checkbox">
            <span>${esc(label('remember'))}</span>
          </label>
          <div class="rp-actions rp-choice-actions">
            <button type="button" class="btn btn-primary" data-rp-action="accept">${esc(label('accept'))}</button>
            <button type="button" class="btn btn-secondary" data-rp-action="reject">${esc(label('reject'))}</button>
          </div>
        </div>
      </article>`;
    }).join('');
  }
  function choiceTableRows(conflicts) {
    const isAdmin = window.currentUser?.role === 'admin';
    const userLabel = window.currentUser?.username ? `@${window.currentUser.username}` : '';
    return conflicts.map(c => {
      const trackerKey = String(c.tracker || '').toLowerCase();
      const icon = typeof Icons === 'object' && Icons?.[trackerKey] ? Icons[trackerKey] : '';
      const userCell = isAdmin
        ? `<td><span class="badge-user-pill">${esc(userLabel || 'admin')}</span></td>`
        : '';
      return `<tr class="review-row review-rating-row" data-rating-event="${esc(c.event_id)}">
        ${userCell}
        <td>
          <div style="font-weight: 600; color: var(--text-primary);">${esc(c.title)}</div>
          <div style="font-size: 0.78rem; color: var(--text-muted); margin-top: 2px;">${esc(label(`reason_${c.reason}`))}</div>
        </td>
        <td>
          <div style="display:flex; flex-wrap:wrap; align-items:center; gap:0.4rem;">
            <span class="badge rp-tracker-badge rp-tracker-${esc(trackerKey)}">${icon}<span>${esc(String(c.tracker || '').toUpperCase())}</span></span>
            <code class="rp-target-pill">${esc(c.target_id)}</code>
          </div>
        </td>
        <td>
          <span class="rp-remote-pill"><strong>${esc(scoreText(c.remote))}</strong></span>
          <div style="font-size: 0.72rem; color: var(--text-muted); margin-top: 2px;">${esc(label('remote'))}</div>
        </td>
        <td>
          <input class="form-control rp-score-input" name="choice_score" type="number" min="0" max="10" step="0.1" value="${esc(c.requested)}" aria-label="${esc(label('requested'))}">
        </td>
        <td>
          <label class="rp-remember-field" title="${esc(label('remember_hint'))}">
            <input name="remember" type="checkbox">
            <span>${esc(label('remember'))}</span>
          </label>
        </td>
        <td>
          <span class="status-badge pending" style="font-size: 0.7rem; padding: 0.2rem 0.5rem;">PENDING</span>
        </td>
        <td>
          <div style="display:flex; align-items:center; gap:0.4rem; flex-wrap:nowrap;">
            <button type="button" class="btn btn-sm btn-success" data-rp-action="accept">${esc(label('accept'))}</button>
            <button type="button" class="btn btn-sm btn-danger" data-rp-action="reject">${esc(label('reject'))}</button>
          </div>
        </td>
      </tr>`;
    }).join('');
  }
  function snapshotRatingDrafts(root) {
    const drafts = new Map();
    root?.querySelectorAll?.('[data-rating-event]').forEach(row => {
      const id = row.dataset.ratingEvent;
      if (!id) return;
      drafts.set(id, {
        score: row.querySelector('[name="choice_score"]')?.value,
        remember: Boolean(row.querySelector('[name="remember"]')?.checked),
      });
    });
    return drafts;
  }
  function restoreRatingDrafts(root, drafts) {
    if (!drafts?.size) return;
    root?.querySelectorAll?.('[data-rating-event]').forEach(row => {
      const draft = drafts.get(row.dataset.ratingEvent);
      if (!draft) return;
      const scoreInput = row.querySelector('[name="choice_score"]');
      if (scoreInput && draft.score !== undefined) scoreInput.value = draft.score;
      const rememberInput = row.querySelector('[name="remember"]');
      if (rememberInput) rememberInput.checked = draft.remember;
    });
  }
  function renderChoiceModal(conflicts) {
    const root = document.getElementById('rating-choice-body'); if (!root) return;
    const drafts = snapshotRatingDrafts(root);
    root.innerHTML = `<p>${esc(label('shared'))}</p>${choiceRows(conflicts)}`;
    restoreRatingDrafts(root, drafts);
    bind(root);
  }
  window.openRatingChoiceDialog = async conflicts => {
    if (!conflicts?.length) return;
    renderChoiceModal(conflicts);
    const dialog = document.getElementById('modal-rating-choices'); if (dialog && !dialog.open) dialog.showModal();
  };
  window.loadRatingConflictPanel = async () => {
    const root = document.getElementById('rating-conflict-panel'); if (!root) return;
    const drafts = snapshotRatingDrafts(root);
    try {
      const value = await request('/api/v1/rating-conflicts');
      const count = Array.isArray(value.conflicts) ? value.conflicts.length : 0;
      window.ratingConflictCount = count;
      root.innerHTML = count ? choiceTableRows(value.conflicts) : '';
      restoreRatingDrafts(root, drafts);
      root.hidden = !count || window.currentReviewFilter === 'matches';
      bind(root);
      if (typeof window.updateReviewFilterCounts === 'function') window.updateReviewFilterCounts();
    } catch (error) {
      const cols = window.currentUser?.role === 'admin' ? 8 : 7;
      root.hidden = false;
      root.innerHTML = `<tr><td colspan="${cols}" style="color:var(--accent-red); padding:1rem;">${esc(label('error', { error: error.message }))}</td></tr>`;
    }
  };
  window.loadRatingPolicies = async (force = false) => {
    const root = document.getElementById('rating-policies-settings'); if (!root) return;
    try { root.textContent = label('loading'); await data(force); renderSettings(); }
    catch (error) { root.textContent = label('error', { error: error.message }); }
  };
  window.prepareLibraryRatingScope = async entry => {
    const root = document.getElementById('library-rating-scope'); if (!root) return;
    root.hidden = true;
    try {
      const value = await data(true);
      if (window.currentEditingLibraryItem?.id !== entry.id) return;
      const shared = value.groups.some(group => group.members.length > 1 && group.members.some(member => member.library_id === entry.id));
      root.hidden = !shared;
      root.innerHTML = shared ? `<p>${esc(label('conditional'))}</p><button class="btn btn-secondary" type="button" id="rp-open-destinations">${esc(label('customize'))}</button>` : '';
      document.getElementById('rp-open-destinations')?.addEventListener('click', () => openDestinationValues(entry));
    } catch (error) { root.hidden = false; root.textContent = label('error', { error: error.message }); }
  };
  function openLocalPart() {
    const root=document.getElementById('rating-choice-body');
    root.innerHTML=`<p>${esc(label('local_help'))}</p><form data-rp-form="part"><div class="rp-grid"><label>${esc(label('local_title'))}<input class="form-control" name="title" maxlength="300" required></label><label>${esc(label('media'))}<select class="form-control" name="media_type">${['anime','show','movie','manga'].map(kind=>option(kind,kind,'anime')).join('')}</select></label><label>${esc(label('local_score'))}<input class="form-control" name="score" type="number" min="0" max="10" step="0.1"></label></div><button type="submit" class="btn btn-primary">${esc(label('save'))}</button></form>`;
    bind(root);const dialog=document.getElementById('modal-rating-choices');if(!dialog.open)dialog.showModal();
  }
  function openDestinationValues(entry) {
    const groups = state.data.groups.filter(group => group.members.some(member => member.library_id === entry.id));
    if (!groups.some(group => group.members.length > 1)) return;
    state.modalEntry = entry.id;
    const root = document.getElementById('rating-choice-body');
    root.innerHTML = `<p>${esc(label('shared'))}</p><label><input id="rp-common-toggle" type="checkbox"> ${esc(label('common'))}</label><input class="form-control" id="rp-common-score" type="number" min="0" max="10" step="0.1" value="${esc(entry.score || 0)}" aria-label="${esc(label('requested'))}">
      ${groups.map(group => `<label class="rp-group rp-destination" data-group-id="${esc(group.id)}"><span>${esc(group.tracker)} · ${esc(group.title)} · ${esc(group.target_id)}</span><input class="form-control" name="destination_score" type="number" min="0" max="10" step="0.1" value="${esc(group.manual_score ?? entry.score ?? 0)}"></label>`).join('')}
      <button class="btn btn-primary" type="button" data-rp-action="send-values">${esc(label('send_all'))}</button>`;
    bind(root);
    const dialog = document.getElementById('modal-rating-choices'); if (!dialog.open) dialog.showModal();
  }
  async function saveDestinationValues() {
    const root = document.getElementById('rating-choice-body');
    const common = root.querySelector('#rp-common-toggle')?.checked;
    const pending = [];
    for (const row of root.querySelectorAll('[data-group-id]')) {
      const score = Number(root.querySelector(common ? '#rp-common-score' : `[data-group-id="${CSS.escape(row.dataset.groupId)}"] [name="destination_score"]`).value);
      if (!Number.isFinite(score) || score < 0 || score > 10) throw new Error(label('requested'));
      const group = state.data.groups.find(g => g.id === row.dataset.groupId);
      await request('/api/v1/rating-groups', { ...group, manual_score: score, override: { ...group.override, value_source: 'joint' } });
      const result = await request(`/api/v1/rating-groups/${encodeURIComponent(group.id)}/sync`, {});
      pending.push(...(result.rating_conflicts || []));
    }
    state.data = null;
    if (pending.length) await window.openRatingChoiceDialog([...new Map(pending.map(c => [c.event_id, c])).values()]);
    else document.getElementById('modal-rating-choices').close();
    showToast(label('saved'), 'success');
  }
  document.addEventListener('DOMContentLoaded', () => {
    const dialog = document.getElementById('modal-rating-choices'); bind(dialog);
  });
})();
