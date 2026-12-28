import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');

const providerHelpers = source.slice(
  source.indexOf('function normalizeProviderId('),
  source.indexOf('let currentLogCategory ='),
);
const getTrackerUrlSrc = source.slice(
  source.indexOf('function getTrackerURL('),
  source.indexOf('async function loadTimeline('),
);
const routingSrc = source.slice(
  source.indexOf('function renderSyncRoutingMatrix('),
  source.indexOf('async function toggleRoutingTracker('),
);
const toggleRoutingSrc = source.slice(
  source.indexOf('async function toggleRoutingTracker('),
  source.indexOf('async function saveProfileOAuthMode('),
);
const icons = source.slice(
  source.indexOf('const Icons ='),
  source.indexOf('async function parseResponse('),
);
const timelineSrc = source.slice(
  source.indexOf('async function loadTimeline('),
  source.indexOf('async function loadOlderTimeline('),
);

function makeOption(value, text = '') {
  return { value, textContent: text, dataset: {} };
}

function makeSelect(initial = []) {
  return { options: initial.map(v => makeOption(v, v)), appendChild(opt) { this.options.push(opt); } };
}

const overridesFilter = makeSelect(['', 'anilist', 'mal']);
const ovTgtSelect = makeSelect(['anilist', 'mal', 'trakt', 'simkl']);
const routingMatrix = { innerHTML: '' };
const routingReading = { innerHTML: '' };
const cards = [];
const toasts = [];

const sandbox = vm.createContext({
  cachedProviders: [
    {
      id: 'anilist',
      role: 'tracker',
      display_name: 'AniList',
      website_url: 'https://anilist.co',
      available: true,
      capabilities: { media_types: ['anime', 'manga', 'novel'], supports_metadata_lookup: true },
    },
    {
      id: 'kitsu-ext',
      role: 'tracker',
      display_name: 'Kitsu Ext',
      website_url: 'https://kitsu.app',
      available: true,
      capabilities: { media_types: ['anime', 'manga'], supports_metadata_lookup: true },
    },
    {
      id: 'trakt',
      role: 'tracker',
      display_name: 'Trakt',
      website_url: 'https://trakt.tv',
      available: true,
      capabilities: { media_types: ['show', 'movie', 'anime'], supports_watchlist: false },
    },
    {
      id: 'jellyfin',
      role: 'library',
      display_name: 'Jellyfin',
      available: true,
      capabilities: { media_types: ['show', 'movie', 'anime'] },
    },
  ],
  MANGA_READING_ROUTING_KEY: '__manga_reading__',
  window: {
    currentUser: { username: 'alice' },
    syncRoutingData: {
      connected_trackers: ['anilist', 'kitsu-ext'],
      libraries: [
        { id: '1', name: 'Anime', server: 'jellyfin', type: 'anime', is_anime: true, trackers: ['kitsu-ext'] },
        { id: '2', name: 'TV Shows', server: 'plex', type: 'show', is_anime: false, trackers: ['trakt', 'legacy-suspended'] },
      ],
      routing: { Anime: ['kitsu-ext'], __manga_reading__: ['kitsu-ext'] },
    },
  },
  document: {
    createElement: tag => tag === 'option' ? makeOption('') : { innerHTML: '' },
    createDocumentFragment: () => ({ children: [], appendChild(c) { this.children.push(c); } }),
    getElementById: id => ({
      'overrides-tracker-filter': overridesFilter,
      'ov-tgt-provider': ovTgtSelect,
      'sync-routing-matrix': routingMatrix,
      'sync-routing-reading': routingReading,
      'timeline-stream': { replaceChildren: frag => cards.push(...frag.children) },
    })[id] || null,
  },
  groupTimelineMultiTrackers: false,
  cachedEvents: [
    {
      id: 'ev-custom',
      tracker: 'kitsu-ext',
      target_media_id: 'kitsu-ext:slug-99',
      series_title: 'Kitsu Series',
      media_type: 'anime',
      episode: 3,
      season: 1,
      status: 'completed',
      username: 'alice',
      created_at: '2026-11-24T20:00:00Z',
    },
    {
      id: 'ev-unknown-legacy',
      tracker: 'removed-provider',
      target_media_id: 'removed-provider:abc',
      series_title: 'Suspended Provider History',
      media_type: 'anime',
      episode: 1,
      season: 1,
      status: 'completed',
      username: 'alice',
      created_at: '2026-11-24T19:00:00Z',
    },
  ],
  currentTimelineFilter: 'all',
  timelineHasMore: false,
  isReadingEvent: () => false,
  timelineOutcomeBucket: () => 'synced',
  timelineOutcomeLabel: () => 'Synced',
  timelineTrackerKey: trk => trk,
  preferTimelineTrackerEvent: (a, b) => b,
  buildScrobbleDiffs: () => [],
  escapeHtml: v => String(v ?? '').replaceAll('"', '&quot;'),
  formatAge: () => 'now',
  showToast: (msg, type) => toasts.push({ msg, type }),
  t: (k, fallback, params) => {
    let out = fallback || k;
    if (params) for (const [pk, pv] of Object.entries(params)) out = out.replaceAll(`{${pk}}`, pv);
    return out;
  },
});

await vm.runInContext(
  icons + '\n' + providerHelpers + '\n' + getTrackerUrlSrc + '\n' + routingSrc + '\n' + toggleRoutingSrc + '\n' + timelineSrc,
  sandbox,
);

// 1. Descriptor discovery populates selects dynamically
sandbox.populateProviderSelectors();
assert.ok(overridesFilter.options.some(o => o.value === 'kitsu-ext' && o.textContent === 'Kitsu Ext'));
assert.ok(ovTgtSelect.options.some(o => o.value === 'kitsu-ext' && o.textContent === 'Kitsu Ext'));

// 2. Dynamic sync & reading routing from cachedProviders capabilities + suspended retention
sandbox.renderSyncRoutingMatrix();
sandbox.renderMangaReadingRouting();
assert.match(routingMatrix.innerHTML, /data-tracker="kitsu-ext"/);
assert.doesNotMatch(routingMatrix.innerHTML, /data-lib="TV Shows"/);
sandbox.changeRoutingConnection('plex:legacy');
assert.match(routingMatrix.innerHTML, /data-tracker="legacy-suspended"/);
assert.doesNotMatch(routingMatrix.innerHTML, /data-lib="Anime"/);
assert.match(routingReading.innerHTML, /Kitsu Ext/);
assert.doesNotMatch(routingReading.innerHTML, /data-tracker="trakt"/);

// 3. Unknown/custom provider URL safety (never fakes MyAnimeList for unknown trackers)
assert.equal(sandbox.getTrackerURL('kitsu-ext', 'kitsu-ext:slug-99', false, 'Title', 'anime'), 'https://kitsu.app');
assert.equal(sandbox.getTrackerURL('simkl', 'simkl:53894', false, 'Fight Club', 'movie'), 'https://simkl.com/movies/53894');
assert.equal(sandbox.getTrackerURL('removed-provider', 'removed-provider:abc', false, 'Title', 'anime'), '');

// 4. Timeline preserves history for custom + removed/suspended providers with neutral badges
await sandbox.loadTimeline(true);
assert.equal(cards.length, 2);
assert.match(cards[0].innerHTML, /badge-provider/);
assert.match(cards[0].innerHTML, /KITSU EXT/);
assert.doesNotMatch(cards[0].innerHTML, /badge-anilist/);
assert.match(cards[1].innerHTML, /REMOVED-PROVIDER/);

// 5. Disconnected tracker toast uses descriptor display name
await sandbox.toggleRoutingTracker('Anime', 'trakt');
assert.ok(toasts.some(item => item.msg.includes('Trakt') && item.type === 'warning'));

console.log('Provider discovery & capability UI tests passed');
