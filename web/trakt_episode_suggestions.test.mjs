// Run with: node web/trakt_episode_suggestions.test.mjs
import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
new vm.Script(source);
const reviews = source.slice(source.indexOf('async function loadReviewQueue()'), source.indexOf('async function rejectReview('));
const loadSettings = source.slice(source.indexOf('async function loadSettings()'), source.indexOf('function applyRoleRestrictions('));
const saveSettings = source.slice(source.indexOf('async function saveSyncRules()'), source.indexOf('async function loadSyncRouting('));
const catalogs = Object.fromEntries(await Promise.all(['en', 'es', 'ca'].map(async language => [language, JSON.parse(await readFile(new URL(`./locales/${language}.json`, import.meta.url), 'utf8'))])));
const translate = catalog => (key, fallback = '', params = {}) => (catalog[key] ?? fallback ?? key).replace(/\{(\w+)\}/g, (match, name) => params[name] ?? match);
const escapeHtml = value => String(value ?? '').replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;').replaceAll('"', '&quot;').replaceAll("'", '&#039;');
const decode = value => String(value ?? '').replaceAll('&quot;', '"').replaceAll('&#039;', "'").replaceAll('&lt;', '<').replaceAll('&gt;', '>').replaceAll('&amp;', '&');

const suggestion = {
  source_season: 2, source_start: 1, source_end: 12,
  target_season: 1, target_start: 13, target_end: 24, matched_episodes: 12,
  evidence: [
    { source_episode: 1, target_episode: 13, source_title: 'The return', target_title: 'The Return', matched_by: 'title' },
    { source_episode: 2, target_episode: 14, source_title: 'The visit', target_title: 'The Visit', matched_by: 'tvdb_id' },
  ],
};
const proposal = {
  id: 'review-1', user_id: 'user-a', username: 'Alice', source_provider: 'tvdb', source_id: 'source-7',
  target_provider: 'trakt', candidate_target_id: '188054', candidate_title: 'Fixture series', series_title: 'Fixture series',
  season: 2, episode: 1, confidence: 1, status: 'pending', proposed_src_range: '1-12', proposed_target_range: '13-24',
  source_scope: JSON.stringify({ source_server: 'plex', target_season: 1, episode_suggestion: suggestion }),
  episode_suggestions_enabled: true, suggestion_review_count: 3,
};

function fixture(items, catalog = catalogs.en, currentUser = { role: 'admin', id: 'admin' }) {
  const rows = [], requests = [], messages = [], refreshes = [];
  const state = { items: structuredClone(items), approve: async () => ({ status: 'approved', approved_count: 3 }) };
  function node() {
    let html = '';
    const element = {
      style: {}, value: '', className: '', controls: [], listeners: {}, dataset: {},
      addEventListener(name, callback) { this.listeners[name] = callback; },
      appendChild(row) { rows.push(row); },
      querySelectorAll(selector) { return this.controls.filter(control => control.className.split(/\s+/).includes(selector.slice(1))); },
      querySelector(selector) { return this.querySelectorAll(selector)[0] || null; },
      set innerHTML(value) {
        html = value;
        this.controls = [...value.matchAll(/<(input|button|details)\b([^>]*)>/g)].map(([, tag, attrs]) => {
          const attributes = Object.fromEntries([...attrs.matchAll(/([\w-]+)="([^"]*)"/g)].map(([, key, text]) => [key, decode(text)]));
          return { tag, attributes, style: {}, className: attributes.class || '', value: attributes.value || '', open: false,
            dataset: { id: attributes['data-id'] }, listeners: {}, getAttribute(name) { return attributes[name] ?? null; },
            addEventListener(name, callback) { this.listeners[name] = callback; }, closest() { return element; } };
        });
      },
      get innerHTML() { return html; },
    };
    return element;
  }
  const elements = new Map();
  const tbody = node();
  Object.defineProperty(tbody, 'innerHTML', { set(value) { rows.length = 0; }, get() { return rows.map(row => row.innerHTML).join(''); } });
  tbody.querySelectorAll = selector => rows.flatMap(row => row.querySelectorAll(selector));
  elements.set('review-table-body', tbody);
  const document = {
    createElement: node,
    getElementById(id) { if (!elements.has(id)) elements.set(id, node()); return elements.get(id); },
    querySelector(selector) {
      const match = /^\.([\w-]+)\[data-id="([^"]*)"\]$/.exec(selector);
      return match ? rows.flatMap(row => row.controls).find(control => control.className.split(/\s+/).includes(match[1]) && control.dataset.id === match[2]) : null;
    },
  };
  const window = { currentUser };
  const context = vm.createContext({ window, document, escapeHtml, t: translate(catalog),
    fetch: async (url, options = {}) => {
      requests.push({ url, ...options });
      if (options.method === 'POST') {
        const result = await state.approve(url, options);
        if (!result.error && url.endsWith('/approve')) state.items = state.items.filter(item => !url.includes(encodeURIComponent(item.id)));
        return { ok: !result.error, json: async () => result };
      }
      return { ok: true, json: async () => structuredClone(state.items) };
    },
    showToast: (message, kind) => messages.push({ message, kind }),
    loadTimeline: async () => refreshes.push('timeline'), loadDashboardData: async () => refreshes.push('dashboard'),
    showConfirmModal: async () => { throw new Error('Bulk approval must not be offered for suggested blocks'); },
  });
  vm.runInContext(reviews, context);
  return { rows, elements, state, window, context, requests, messages, refreshes,
    load: () => vm.runInContext('loadReviewQueue()', context),
    control: (className, id = 'review-1') => rows.flatMap(row => row.controls).find(control => control.className.split(/\s+/).includes(className) && control.dataset.id === id),
  };
}

for (const catalog of Object.values(catalogs)) {
  const ui = fixture([proposal], catalog);
  await ui.load();
  assert.equal(ui.rows.length, 1, 'the grouped backend suggestion renders as one review row');
  const html = ui.rows[0].innerHTML;
  assert.ok(html.includes('Plex S2E1–12 → Trakt S1E13–24'));
  assert.ok(html.includes('tvdb:source-7'), 'the catalog identifier stays distinct from the source media server');
  assert.ok(html.includes(catalog.review_accept_suggestion));
  assert.ok(html.includes(catalog.review_suggestion_by_id));
  assert.ok(html.includes(catalog.review_suggestion_by_title));
  assert.ok(html.includes('The return') && html.includes('The Visit'));
  assert.ok(html.includes('3'), 'the grouped pending event count is visible');
  assert.ok(!html.includes('btn-approve-siblings'));
  assert.equal(ui.elements.get('btn-approve-all-review').style.display, 'none');
  assert.equal(ui.control('target-id-input').value, '188054');
  assert.equal(ui.control('source-range-input').value, '1-12');
  assert.equal(ui.control('target-range-input').value, '13-24');
  assert.equal(ui.control('target-season-input').value, '1');
  assert.ok(html.includes('<details'), 'editing is collapsed until requested');
  assert.equal(ui.requests.filter(request => request.method === 'POST').length, 0, 'rendering a proposal must never write tracker state');
  await vm.runInContext('approveAllReviews()', ui.context);
  assert.equal(ui.requests.filter(request => request.method === 'POST').length, 0, 'bulk approval cannot bypass per-block acceptance');
  await ui.control('btn-accept-episode-suggestion').listeners.click();
  const posts = ui.requests.filter(request => request.method === 'POST');
  assert.equal(posts.length, 1);
  assert.equal(posts[0].url, '/api/v1/review/review-1/approve');
  assert.deepEqual(JSON.parse(posts[0].body), { accept_suggestion: true }, 'acceptance uses the saved suggestion rather than editable or fabricated coordinates');
  assert.equal(ui.messages.at(-1).message, catalog.review_suggestion_accepted);
  assert.deepEqual(ui.refreshes.sort(), ['dashboard', 'timeline']);
}

for (const override of [
  { episode_suggestions_enabled: false }, { episode_suggestions_enabled: undefined },
  { target_provider: 'simkl' }, { candidate_target_id: '' },
  { source_scope: JSON.stringify({ episode_suggestion: { ...suggestion, target_end: 25 } }) },
]) {
  const ui = fixture([{ ...proposal, ...override }]);
  await ui.load();
  assert.ok(ui.control('btn-approve-review'), 'disabled, non-Trakt and malformed proposals retain normal manual review');
  assert.equal(ui.control('btn-accept-episode-suggestion'), undefined);
  await vm.runInContext('acceptEpisodeSuggestion("review-1")', ui.context);
  assert.equal(ui.requests.filter(request => request.method === 'POST').length, 0, 'unoffered suggestions cannot be accepted');
}

const edited = fixture([proposal]);
await edited.load();
const editor = edited.control('episode-suggestion-editor');
editor.open = true;
editor.listeners.toggle();
assert.equal(edited.control('btn-accept-episode-suggestion').style.display, 'none', 'the original suggestion button disappears while coordinates are edited');
edited.control('target-id-input').value = '777';
edited.control('source-range-input').value = '2-5';
edited.control('target-range-input').value = '14-17';
edited.control('target-season-input').value = '0';
await edited.control('btn-approve-review').listeners.click();
assert.deepEqual(JSON.parse(edited.requests.find(request => request.method === 'POST').body), {
  target_id: '777', source_range: '2-5', target_range: '14-17', target_season: 0, approve_siblings: false,
}, 'manual editing submits all entered coordinates and preserves season zero');

const pending = fixture([proposal]);
await pending.load();
let releaseApproval;
pending.state.approve = () => new Promise(resolve => { releaseApproval = resolve; });
const firstAcceptance = vm.runInContext('acceptEpisodeSuggestion("review-1")', pending.context);
await vm.runInContext('acceptEpisodeSuggestion("review-1")', pending.context);
assert.equal(pending.requests.filter(request => request.method === 'POST').length, 1, 'a repeated click must not submit the same pending approval twice');
releaseApproval({ approved_count: 3 });
await firstAcceptance;

const perUser = fixture([proposal, { ...proposal, id: 'review-2', user_id: 'user-b', username: 'Bob' },
  { ...proposal, id: 'simkl', target_provider: 'simkl' }]);
await perUser.load();
assert.equal(perUser.rows.length, 3, 'matching coordinates belonging to different users or trackers must remain distinct');
assert.ok(perUser.rows[0].innerHTML.includes('@Alice'));
assert.ok(perUser.rows[1].innerHTML.includes('@Bob'));
assert.ok(perUser.rows.every(row => !row.innerHTML.includes('btn-approve-siblings')), 'a Trakt proposal must not be included in another tracker’s related approvals');
const jellyfin = fixture([{ ...proposal, source_scope: JSON.stringify({ source_server: 'jellyfin', target_season: 1, episode_suggestion: suggestion }) }], catalogs.es, { role: 'member', id: 'user-a' });
await jellyfin.load();
assert.ok(jellyfin.rows[0].innerHTML.includes('Jellyfin S2E1–12 → Trakt S1E13–24'));
assert.equal(jellyfin.elements.has('review-user-filter-wrapper'), false, 'review queue must not create a user selector');

const attack = '<img src=x onerror="alert(1)">';
const escaped = fixture([{ ...proposal, series_title: attack, candidate_title: attack, source_provider: attack, source_id: attack, username: attack,
  candidate_target_id: `188054" onfocus="alert(1)`,
  source_scope: JSON.stringify({ episode_suggestion: { ...suggestion, evidence: [{ ...suggestion.evidence[0], source_title: attack, target_title: attack }] } }),
}]);
await escaped.load();
assert.ok(!escaped.rows[0].innerHTML.includes('<img'));
assert.ok(escaped.rows[0].innerHTML.includes('&lt;img'));
assert.equal(escaped.control('target-id-input').value, `188054" onfocus="alert(1)`, 'editable IDs are encoded into one value attribute');
assert.ok(!escaped.rows[0].innerHTML.includes(' onfocus="alert(1)"'));

const reorderedProposal = {
  ...proposal,
  id: 'review-reordered',
  source_scope: JSON.stringify({
    source_server: 'plex',
    episode_suggestion: {
      ...suggestion,
      mapping_kind: 'other_reordering',
      verification: 'structural_hypothesis',
      matched_by_id_count: 0,
      matched_by_title_count: 5,
      evidence: [
        { source_episode: 1, target_episode: 13, source_title: 'Ep 1', target_title: 'Ep 1', matched_by: 'title' },
        { source_episode: 2, target_episode: 14, source_title: 'Ep 2', target_title: 'Ep 2', matched_by: 'title' },
        { source_episode: 3, target_episode: 15, source_title: 'Ep 3', target_title: 'Ep 3', matched_by: 'title' },
        { source_episode: 4, target_episode: 16, source_title: 'Ep 4', target_title: 'Ep 4', matched_by: 'title' },
        { source_episode: 5, target_episode: 17, source_title: 'Ep 5', target_title: 'Ep 5', matched_by: 'title' },
      ],
    },
  }),
};
const reorderedUi = fixture([reorderedProposal], catalogs.es);
await reorderedUi.load();
const reorderedHtml = reorderedUi.rows[0].innerHTML;
assert.ok(reorderedHtml.includes('Reordenación de episodios en Trakt'), 'other_reordering must not be labeled merged seasons');
assert.ok(!reorderedHtml.includes('Temporadas unificadas en Trakt'));
assert.ok(reorderedHtml.includes('Hipótesis estructural'), 'confidence state is visible');
assert.ok(reorderedHtml.includes('Mostrar las 5 filas de evidencia'), 'evidence beyond 3 items can be expanded');
assert.ok(reorderedHtml.includes('solo por título'), 'match breakdown distinguishes title from ID matches');

const verifiedProposal = {
  ...proposal,
  id: 'review-verified',
  source_scope: JSON.stringify({
    source_server: 'plex',
    episode_suggestion: {
      ...suggestion,
      mapping_kind: 'merged_seasons',
      verification: 'verified',
      matched_by_id_count: 2,
      matched_by_title_count: 0,
    },
  }),
};
const verifiedUi = fixture([verifiedProposal], catalogs.es);
await verifiedUi.load();
const verifiedHtml = verifiedUi.rows[0].innerHTML;
assert.ok(verifiedHtml.includes('Temporadas unificadas en Trakt'));
assert.ok(verifiedHtml.includes('Verificado por ID'));
assert.ok(verifiedHtml.includes('todas por ID'));

const manual = { ...proposal, suggestion_review_count: undefined,
  source_scope: JSON.stringify({ manual_episode_mapping: true, media_type: 'anime', source_season: 2 }),
  proposed_target_range: '', proposed_src_range: '',
};
for (const catalog of Object.values(catalogs)) {
  const analysis = fixture([manual], catalog);
  analysis.state.approve = async () => ({ suggested: false });
  await analysis.load();
  const button = analysis.control('btn-suggest-episodes');
  assert.ok(button, 'a pending manual Trakt mapping can be analyzed after the option is enabled');
  assert.ok(analysis.rows[0].innerHTML.includes(catalog.review_analyze_suggestion));
  assert.equal(analysis.requests.filter(request => request.method === 'POST').length, 0, 'loading pending reviews does not trigger metadata analysis');
  await button.listeners.click();
  const post = analysis.requests.find(request => request.method === 'POST');
  assert.equal(post.url, '/api/v1/review/review-1/suggest-episodes');
  assert.deepEqual(JSON.parse(post.body), {});
  assert.equal(button.disabled, false);
  assert.equal(analysis.requests.filter(request => !request.method).length, 1, 'no match retains the existing manual form');
  assert.ok(analysis.control('btn-approve-review'));
  assert.equal(analysis.control('btn-accept-episode-suggestion'), undefined);
  assert.deepEqual(analysis.refreshes, [], 'analysis never queues or updates playback');
  assert.deepEqual(analysis.messages.at(-1), { message: catalog.review_suggestion_unavailable, kind: 'info' });
}
const discovered = fixture([manual]);
discovered.state.approve = async () => { discovered.state.items = [proposal]; return { suggested: true }; };
await discovered.load();
await discovered.control('btn-suggest-episodes').listeners.click();
assert.ok(discovered.control('btn-accept-episode-suggestion'), 'a discovered correspondence is displayed for explicit acceptance');
assert.equal(discovered.control('btn-suggest-episodes'), undefined);
assert.ok(discovered.rows[0].innerHTML.includes('Plex S2E1–12 → Trakt S1E13–24'));
assert.equal(discovered.requests.filter(request => request.method === 'POST').length, 1);
assert.ok(discovered.requests.every(request => !request.url.endsWith('/approve')), 'finding a correspondence must never accept it automatically');
assert.deepEqual(discovered.refreshes, []);
const legacyManual = { ...manual, source_scope: JSON.stringify({ media_type: 'anime', source_media_item_id: 'tvdb:source-7', idempotency_key: 'legacy-event' }) };
for (const enabled of [true, false]) {
  const legacy = fixture([{ ...legacyManual, episode_suggestions_enabled: enabled }]);
  legacy.state.approve = async () => ({ suggested: false });
  await legacy.load();
  const button = legacy.control('btn-suggest-episodes');
  assert.equal(Boolean(button), enabled, 'verified legacy video reviews do not need the newer manual flag or source-season scope field');
  if (enabled) {
    await button.listeners.click();
    const post = legacy.requests.find(request => request.method === 'POST');
    assert.equal(post.url, '/api/v1/review/review-1/suggest-episodes');
    assert.deepEqual(JSON.parse(post.body), {});
  } else {
    assert.equal(legacy.requests.filter(request => request.method === 'POST').length, 0);
  }
}
for (const override of [
  { episode_suggestions_enabled: false }, { episode_suggestions_enabled: undefined },
  { target_provider: 'simkl' }, { candidate_target_id: '' },
  { source_scope: '{}' },
  { source_scope: JSON.stringify({ manual_episode_mapping: true, media_type: 'manga', source_season: 2 }) },
  { source_scope: JSON.stringify({ manual_episode_mapping: true, media_type: 'anime', source_season: 1 }) },
  { season: null }, { season: -1 }, { season: 1.5 }, { episode: 0 }, { episode: 1.5 },
]) {
  const unavailable = fixture([{ ...manual, ...override }]);
  await unavailable.load();
  assert.equal(unavailable.control('btn-suggest-episodes'), undefined, 'disabled options, other trackers, missing candidates and invalid source scopes cannot start analysis');
  assert.equal(unavailable.requests.filter(request => request.method === 'POST').length, 0);
}
const analysisError = fixture([manual], catalogs.es);
analysisError.state.approve = async () => ({ error: 'Metadata unavailable' });
await analysisError.load();
const errorButton = analysisError.control('btn-suggest-episodes');
await errorButton.listeners.click();
assert.equal(errorButton.disabled, false, 'a failed analysis can be retried');
assert.deepEqual(analysisError.messages.at(-1), { message: 'Metadata unavailable', kind: 'error' });
assert.ok(analysisError.control('btn-approve-review'));
const analysisPending = fixture([manual]);
await analysisPending.load();
let releaseAnalysis;
analysisPending.state.approve = () => new Promise(resolve => { releaseAnalysis = resolve; });
const pendingButton = analysisPending.control('btn-suggest-episodes');
const pendingClick = pendingButton.listeners.click();
assert.equal(pendingButton.disabled, true);
await pendingButton.listeners.click();
assert.equal(analysisPending.requests.filter(request => request.method === 'POST').length, 1);
releaseAnalysis({ suggested: false });
await pendingClick;
assert.equal(pendingButton.disabled, false);

for (const enabled of [undefined, false, true]) {
  const checkbox = { checked: true };
  const messages = [];
  const settingsContext = vm.createContext({
    window: { currentUser: { role: 'member' }, location: { origin: 'https://dango.test' } },
    document: { getElementById: id => id === 'rule-trakt-episode-suggestions' ? checkbox : null },
    fetch: async url => ({ ok: true, json: async () => url.endsWith('/integrations') ? { sync: { trakt_episode_suggestions: enabled } } : {} }),
    renderJellyfinConnection() {}, updatePlexDependentUI() {}, showToast: message => messages.push(message),
    groupTimelineMultiTrackers: false, DEFAULT_ANIME_MAPPINGS_URL: '', LEGACY_ANIME_MAPPINGS_URL: '',
  });
  await vm.runInContext(loadSettings + '\nloadSettings()', settingsContext);
  assert.deepEqual(messages, []);
  assert.equal(checkbox.checked, enabled === true, 'the opt-in switch must default off and reflect its saved boolean');
  const requests = [];
  const saveContext = vm.createContext({
    window: {}, document: { getElementById: id => id === 'rule-trakt-episode-suggestions' ? checkbox : null },
    fetch: async (url, options) => { requests.push({ url, ...options }); return { ok: true }; },
    parseResponse: async () => ({}), localStorage: { setItem() {} }, t: translate(catalogs.en), showToast() {}, loadSettings() {},
    groupTimelineMultiTrackers: false,
  });
  await vm.runInContext(saveSettings + '\nsaveSyncRules()', saveContext);
  assert.equal(JSON.parse(requests[0].body).trakt_episode_suggestions, enabled === true);
}
for (const [code, catalog] of Object.entries(catalogs)) {
  const airDateDates = {
    ...suggestion, source_end: 2, target_end: 14, matched_episodes: 2,
    verification: 'structural_hypothesis', mapping_kind: 'merged_seasons',
    matched_by_id_count: 0, matched_by_title_count: 0, matched_by_air_date_count: 2,
    evidence: [
      {source_episode:1,target_episode:13,source_title:'El regreso',target_title:'The Return',matched_by:'air_date'},
      {source_episode:2,target_episode:14,source_title:'La visita',target_title:'The Visit',matched_by:'air_date'}
    ]
  };
  const airDateUI = fixture([{...proposal,source_scope:JSON.stringify({source_server:'plex',episode_suggestion:airDateDates})}], catalog);
  await airDateUI.load();
  const airDateHtml = airDateUI.rows[0].innerHTML;
  assert.ok(airDateHtml.includes(catalog.review_suggestion_by_air_date), `${code}: must render matching air date evidence label`);
  assert.ok(!airDateHtml.includes(catalog.review_suggestion_by_title), `${code}: must not render title evidence label for air dates`);
}

const html = await readFile(new URL('./index.html', import.meta.url), 'utf8');
const toggle = html.match(/<input\b[^>]*id="rule-trakt-episode-suggestions"[^>]*>/)?.[0];
assert.ok(toggle && !toggle.includes('checked'), 'new installations must never enable episode suggestions by default');
assert.equal(catalogs.es.settings_trakt_episode_suggestions, 'Sugerir correspondencias de episodios en Trakt');
console.log('Trakt episode suggestions: opt-in settings, explicit metadata analysis, translated blocks, evidence, acceptance, editing, duplicate clicks, user scopes and escaped fields passed');
