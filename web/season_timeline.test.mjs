// Run with: node web/season_timeline.test.mjs
import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
new vm.Script(source);
const helpers = source.slice(source.indexOf('function isReadingEvent('), source.indexOf('function getTrackerURL('));
const timeline = source.slice(source.indexOf('async function loadTimeline('), source.indexOf('async function loadOlderTimeline('));
const catalogs = Object.fromEntries(await Promise.all(['en', 'es', 'ca'].map(async language => [language, JSON.parse(await readFile(new URL(`./locales/${language}.json`, import.meta.url), 'utf8'))])));
const translate = catalog => (key, fallback = '', params = {}) => (catalog[key] ?? fallback ?? key).replace(/\{(\w+)\}/g, (match, name) => params[name] ?? match);
const episodes = (season, total) => Array.from({ length: total }, (_, index) => ({ season, number: index + 1 }));
const prior = { exists: true, progress: 15, episodes: [...episodes(1, 12), ...episodes(2, 3)], watch_state_complete: true };
const failed = {
  id: 'simkl-s2e6', tracker: 'simkl', target_media_id: 'simkl:1732120', media_type: 'show',
  series_title: 'Gilly and Keeves', season: 2, episode: 6, status: 'dead', outcome: 'FAILED',
  username: 'viewer', created_at: '2026-11-20T11:35:31Z',
  last_error: 'Simkl did not apply exactly the requested episode changes',
  undo_before: prior, sync_after: { exists: false, progress: 0 },
};
const synced = {
  ...failed, id: 'trakt-s2e6', tracker: 'trakt', target_media_id: 'trakt:188054',
  status: 'completed', outcome: 'SYNCED', last_error: '',
  undo_before: { exists: true, progress: 4, episodes: episodes(2, 4), watch_state_complete: true },
  sync_after: { exists: true, progress: 6, episodes: episodes(2, 6), watch_state_complete: true },
};
const sandbox = vm.createContext({ t: translate(catalogs.en), cachedEvents: [] });
vm.runInContext(helpers, sandbox);
const changes = event => JSON.parse(JSON.stringify(sandbox.buildScrobbleDiffs(event, sandbox.timelineOutcomeBucket(event) === 'synced')));

const scopedBefore = { exists: true, progress_scope: 'season', progress_season: 2, progress: 3, series_watched_count: 15, episodes: episodes(2, 3) };
const scopedAfter = { exists: true, progress_scope: 'season', progress_season: 2, progress: 5, series_watched_count: 17, episodes: episodes(2, 5) };
assert.deepEqual(changes({ ...synced, episode: 5, undo_before: scopedBefore, sync_after: scopedAfter }),
[{ prop: 'episode', oldVal: '3', newVal: '5' }], 'API-scoped DTOs must show S2 progress without reinterpreting global counters');
assert.deepEqual(changes({ ...synced, season: 2, undo_before: { ...scopedBefore, progress_season: 1, progress: 12, episodes: episodes(1, 12) },
  sync_after: { ...scopedAfter, progress_season: 1, progress: 13, episodes: episodes(1, 13) } }),
[{ prop: 'episode', oldVal: '12', newVal: '13' }], 'the API native-season projection must survive source S2 mapped to destination S1E13');
assert.deepEqual(changes({ ...failed, undo_before: { ...scopedBefore, progress: null, episodes: null }, sync_after: undefined }),
[{ prop: 'episode', oldVal: catalogs.en.diff_unknown, newVal: catalogs.en.diff_unknown }], 'unknown scoped progress must never fall back to the series count');

for (const sync_after of [{ exists: false, progress: 0 }, {}, undefined]) {
  assert.deepEqual(changes({ ...failed, sync_after }), [{ prop: 'episode', oldVal: '3', newVal: catalogs.en.diff_unknown }], 'failed or missing verification must not become an observed reset to zero');
}
assert.deepEqual(changes({ ...synced, tracker: 'simkl', undo_before: prior,
  sync_after: { exists: true, progress: 18, episodes: [...episodes(1, 12), ...episodes(2, 6)], watch_state_complete: true } }),
[{ prop: 'episode', oldVal: '3', newVal: '6' }], 'full-series SIMKL history and season-scoped Trakt history must use the same season for episode diffs');
assert.deepEqual(changes({ ...synced, undo_before: { ...prior, episodes: [...episodes(1, 12), { season: 2, number: 3 }] } }),
[{ prop: 'episode', oldVal: '3', newVal: '6' }], 'episode progress must retain episode coordinates when watched history has gaps');
assert.deepEqual(changes({ ...synced, season: 0, undo_before: prior,
  sync_after: { exists: true, progress: 16, episodes: [...prior.episodes, { season: 0, number: 1 }], watch_state_complete: true } }),
[{ prop: 'episode', oldVal: '0', newVal: '1' }], 'specials must not be counted as season one or season two');
assert.deepEqual(changes({ ...failed, sync_after: { exists: false, progress: 0, episodes: [], watch_state_complete: true } }),
[{ prop: 'episode', oldVal: '3', newVal: '0' }], 'a complete observed reset can still show zero even if the operation failed');
sandbox.cachedEvents = [{ ...synced, id: 'old-season', season: 1, episode: 5 }];
assert.deepEqual(changes({ ...synced, undo_before: undefined, sync_after: undefined }),
[{ prop: 'episode', oldVal: '0', newVal: '6' }], 'legacy fallback must not infer progress from an episode in another season');

async function render(events, grouped, catalog) {
  const cards = [];
  const context = vm.createContext({
    document: {
      getElementById: id => id === 'timeline-stream' ? { replaceChildren: fragment => cards.push(...fragment.children) } : null,
      createElement: () => ({ innerHTML: '' }),
      createDocumentFragment: () => ({ children: [], appendChild(card) { this.children.push(card); } }),
    },
    window: { currentUser: { username: 'viewer' } }, cachedEvents: events,
    groupTimelineMultiTrackers: grouped, currentTimelineFilter: 'all', timelineHasMore: false,
    getTrackerURL: () => 'https://example.com', escapeHtml: value => String(value ?? ''), formatAge: () => 'now', t: translate(catalog),
    Icons: { simkl: '', trakt: '', check: '', clock: '', cross: '', trash: '', plex: '', refresh: '' },
  });
  await vm.runInContext(helpers + timeline + '\nloadTimeline(true)', context);
  return cards;
}

function rows(card) {
  return [...card.innerHTML.matchAll(/<div class="diff-row">([\s\S]*?)<\/div>/g)].map(([, row]) => {
    const value = field => row.match(new RegExp(`<span class="diff-${field}">([\\s\\S]*?)<\\/span>`))?.[1];
    return { prop: value('prop')?.replace(/:$/, ''), oldVal: value('old'), newVal: value('new') };
  });
}

for (const catalog of Object.values(catalogs)) {
  for (const grouped of [true, false]) {
    for (const events of [[failed, synced], [synced, failed]]) {
      const cards = await render(events, grouped, catalog);
      assert.equal(cards.length, 2);
      for (const card of cards) assert.ok(card.innerHTML.includes('S2E6'), 'both grouped and individual cards must identify the season and episode');
      const actual = cards.flatMap(rows);
      assert.equal(actual.length, 2, 'one tracker failure must not hide another tracker’s confirmed change');
      const simkl = actual.find(row => row.newVal === catalog.diff_unknown);
      const trakt = actual.find(row => row.newVal === '6');
      assert.deepEqual(simkl, { prop: catalog.diff_episode, oldVal: '3', newVal: catalog.diff_unknown });
      assert.deepEqual(trakt, { prop: catalog.diff_episode, oldVal: '4', newVal: '6' });
    }
  }
}
const separateSeasons = await render([synced, { ...synced, id: 'season-one', season: 1 }], true, catalogs.en);
assert.equal(separateSeasons.length, 2, 'identical episode numbers from different seasons must remain separate cards');
assert.ok(separateSeasons.some(card => card.innerHTML.includes('S1E6')));
assert.ok(separateSeasons.some(card => card.innerHTML.includes('S2E6')));
console.log('Season timeline: season-scoped progress, unconfirmed results, mixed tracker outcomes, specials and three languages passed');
