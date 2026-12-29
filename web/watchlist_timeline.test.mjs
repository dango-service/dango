// Run with: node web/watchlist_timeline.test.mjs
import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
new vm.Script(source);
const timelineFunction = source.slice(source.indexOf('async function loadTimeline('), source.indexOf('async function loadOlderTimeline('));

for (const grouped of [true, false]) {
  for (const server of ['Plex Watchlist', 'Jellyfin Favorites', undefined]) {
    const cards = [];
    const stream = { replaceChildren: fragment => cards.push(...fragment.children) };
    const events = ['anilist', 'simkl'].map((tracker, index) => ({
      id: `watchlist-${index}`, tracker, server, media_type: 'plan_anime', series_title: 'Plex anime fixture',
      episode: 0, season: 1, status: 'completed', username: 'viewer', created_at: '2026-11-17T10:00:00Z',
    }));
    const sandbox = vm.createContext({
      document: {
        getElementById: id => id === 'timeline-stream' ? stream : null,
        createElement: () => ({ innerHTML: '' }),
        createDocumentFragment: () => ({ children: [], appendChild(card) { this.children.push(card); } }),
      },
      window: { currentUser: { username: 'viewer' } },
      groupTimelineMultiTrackers: grouped,
      cachedEvents: events,
      currentTimelineFilter: 'all',
      timelineHasMore: false,
      isReadingEvent: () => false,
      timelineOutcomeBucket: () => 'synced',
      timelineOutcomeLabel: () => 'Synced',
      timelineTrackerKey: tracker => tracker,
      preferTimelineTrackerEvent: (previous, event) => event,
      buildScrobbleDiffs: () => [],
      getTrackerURL: () => 'https://example.com/anime',
      escapeHtml: value => String(value ?? ''),
      t: (key, fallback, params = {}) => (fallback || key).replace(/\{(\w+)\}/g, (match, name) => params[name] ?? match),
      formatAge: () => 'now',
      Icons: { anilist: '', simkl: '', check: '', clock: '', cross: '', trash: '' },
    });
    await vm.runInContext(timelineFunction + '\nloadTimeline(true)', sandbox);
    assert.equal(cards.length, grouped ? 1 : 2);
    const label = server || 'Dango Watchlist';
    for (const card of cards) {
      assert.ok(card.innerHTML.includes(` ${label}</span>`), `watchlist source must be ${label}`);
      assert.ok(card.innerHTML.includes('PLAN TO WATCH'));
      assert.ok(card.innerHTML.includes('PLANNED'));
    }
  }
}
console.log('Watchlist timeline source: 6 cases passed');
