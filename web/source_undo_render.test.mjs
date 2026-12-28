// Accept the real /api/v1/events payload from the Go source-to-worker E2E test.
import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const fromStdin = process.argv.includes('--stdin');
let payloads;
if (fromStdin) {
  let input = '';
  for await (const chunk of process.stdin) input += chunk;
  assert.ok(input.trim(), 'the source E2E must supply its HTTP events payload');
  payloads = [JSON.parse(input)];
} else {
  payloads = ['PLEX', 'JELLYFIN'].map(server => ['anilist', 'myanimelist', 'simkl', 'trakt'].map((tracker, index) => ({
    id: `${server}-${index}`, tracker, server, media_type: 'anime', series_title: 'Source Undo',
    episode: 6, season: 1, status: 'completed', can_undo: true, username: 'viewer',
    created_at: '2026-11-18T10:00:00Z',
  })));
}

const source = await loadAppSource('web');
const timeline = source.slice(source.indexOf('async function loadTimeline('), source.indexOf('async function loadOlderTimeline('));
const icons = source.slice(source.indexOf('const Icons ='), source.indexOf('async function parseResponse('));
for (const events of payloads) {
  assert.ok(Array.isArray(events) && events.length > 0, 'the source E2E payload must contain events');
  for (const grouped of [true, false]) {
    const cards = [];
    const sandbox = vm.createContext({
      document: {
        getElementById: id => id === 'timeline-stream' ? { replaceChildren: fragment => cards.push(...fragment.children) } : null,
        createElement: () => ({ innerHTML: '' }),
        createDocumentFragment: () => ({ children: [], appendChild(card) { this.children.push(card); } }),
      },
      window: { currentUser: { username: events[0].username } }, groupTimelineMultiTrackers: grouped,
      cachedEvents: events, currentTimelineFilter: 'all', timelineHasMore: false,
      isReadingEvent: () => false, timelineOutcomeBucket: event => event.status === 'completed' ? 'synced' : 'pending',
      timelineOutcomeLabel: () => 'Synced', timelineTrackerKey: tracker => tracker,
      preferTimelineTrackerEvent: (previous, event) => event, buildScrobbleDiffs: () => [],
      getTrackerURL: () => 'https://example.com', escapeHtml: value => String(value ?? '').replaceAll('"', '&quot;'),
      formatAge: () => 'now', t: (key, fallback) => fallback || key,
    });
    await vm.runInContext(icons + timeline + '\nloadTimeline(true)', sandbox);
    assert.equal(cards.length, grouped ? 1 : events.length);
    for (const card of cards) assert.match(card.innerHTML, /class="btn-icon-action btn-undo"/, 'normal Plex/Jellyfin updates must render Undo');
  }
}

if (!fromStdin) {
  // Slow input must still be parsed; it must never silently skip assertions.
  const result = await new Promise((resolve, reject) => {
    const child = spawn(process.execPath, [fileURLToPath(import.meta.url), '--stdin'], { stdio: ['pipe', 'ignore', 'ignore'] });
    child.on('error', reject);
    child.stdin.on('error', () => {});
    const timer = setTimeout(() => child.stdin.end('not-json'), 200);
    child.on('exit', code => { clearTimeout(timer); resolve(code); });
  });
  assert.notEqual(result, 0, 'delayed invalid stdin must fail the render test');
}
console.log('Source Undo: grouped and individual cards render the supplied events');
