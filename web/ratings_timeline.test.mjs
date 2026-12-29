// Run with: node web/ratings_timeline.test.mjs
import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
const timeline = source.slice(source.indexOf('async function loadTimeline('), source.indexOf('async function loadOlderTimeline('));
for (const grouped of [true, false]) {
  const cards = [];
  const events = [
    ...['anilist', 'simkl'].map(tracker => ({ id: `rating-a-${tracker}`, tracker, media_type: 'rate_anime', rating_group: 'a', server: 'Dango Library' })),
    { id: 'rating-b', tracker: 'anilist', media_type: 'rate_anime', rating_group: 'b', server: 'Jellyfin' },
    { id: 'watch', tracker: 'anilist', media_type: 'anime' },
  ].map(ev => ({ ...ev, series_title: 'Same title', episode: 0, season: 1, status: 'completed', username: 'viewer', created_at: '2026-11-18T10:00:00Z' }));
  const sandbox = vm.createContext({
    document: {
      getElementById: id => id === 'timeline-stream' ? { replaceChildren: fragment => cards.push(...fragment.children) } : null,
      createElement: () => ({ innerHTML: '' }),
      createDocumentFragment: () => ({ children: [], appendChild(card) { this.children.push(card); } }),
    },
    window: { currentUser: { username: 'viewer' } }, groupTimelineMultiTrackers: grouped,
    cachedEvents: events, currentTimelineFilter: 'all', timelineHasMore: false,
    isReadingEvent: () => false, timelineOutcomeBucket: () => 'synced', timelineOutcomeLabel: () => 'Synced',
    timelineTrackerKey: tracker => tracker, preferTimelineTrackerEvent: (previous, ev) => ev,
    buildScrobbleDiffs: () => [], getTrackerURL: () => 'https://example.com',
    escapeHtml: value => String(value ?? ''), formatAge: () => 'now',
    t: (key, fallback, params = {}) => (fallback || key).replace(/\{(\w+)\}/g, (match, name) => params[name] ?? match),
    Icons: { anilist: '', simkl: '', check: '', clock: '', cross: '', trash: '' },
  });
  await vm.runInContext(timeline + '\nloadTimeline(true)', sandbox);
  assert.equal(cards.length, grouped ? 3 : 4, 'independent rating edits and playback must never merge');
  const rated = cards.filter(card => card.innerHTML.includes('RATING'));
  assert.equal(rated.length, grouped ? 2 : 3);
  for (const card of rated) {
    assert.ok(card.innerHTML.includes('RATED'));
    assert.ok(!card.innerHTML.includes('WATCHED'));
    assert.ok(card.innerHTML.includes('Dango Library') || card.innerHTML.includes('Jellyfin'));
  }
}
console.log('Rating timeline: grouping, source and state labels passed');
