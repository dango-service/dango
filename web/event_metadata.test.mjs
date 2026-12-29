import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
const inspector = source.slice(source.indexOf('function payloadSourceLabel('), source.indexOf('async function retryModalPayloadEvent('));
const elements = Object.fromEntries(['modal-payload-title', 'modal-payload-subtitle', 'modal-payload-code'].map(id => [id, { textContent: '' }]));
const event = { id: 'reading-event', media_type: 'novel', series_title: 'I', media_title: 'Complete novel title', episode: 1,
  source_type: 'reading_api', payload_kind: 'event_summary', raw_payload: { series_title: 'I', episode: 1 } };
const sandbox = vm.createContext({
  document: { getElementById: id => elements[id] || null },
  modalPayloadEvents: [event], modalPayloadActiveIndex: 0, modalPayloadViewMode: 'raw',
  t: (key, fallback) => fallback, isReadingEvent: e => e.media_type === 'novel',
});
vm.runInContext(inspector + '\nrenderModalPayloadContent()', sandbox);
assert.match(elements['modal-payload-title'].textContent, /^Complete novel title/);
assert.match(elements['modal-payload-subtitle'].textContent, /^Reader API/);
let body = JSON.parse(elements['modal-payload-code'].textContent);
assert.equal(body.event_summary.series_title, 'I');
assert.match(body.note, /original source request was not recorded/);

for (const [source_type, expected] of [['plex_webhook', 'Plex'], ['jellyfin_webhook', 'Jellyfin'], ['silo', 'Silo'], ['dango_library', 'Dango Library'], ['unknown', 'Unknown source']]) {
  sandbox.modalPayloadEvents = [{ ...event, source_type }];
  vm.runInContext('renderModalPayloadContent()', sandbox);
  assert.ok(elements['modal-payload-subtitle'].textContent.startsWith(expected));
}
for (const raw_payload of [{ title: 'Original request' }, JSON.stringify({ title: 'Original request' })]) {
  sandbox.modalPayloadEvents = [{ ...event, payload_kind: 'source_request', raw_payload }];
  vm.runInContext('renderModalPayloadCode()', sandbox);
  assert.deepEqual(JSON.parse(elements['modal-payload-code'].textContent), { title: 'Original request' });
}
sandbox.modalPayloadEvents = [{ ...event, source_type: undefined, server: undefined, media_type: 'show', raw_payload: undefined }];
vm.runInContext('renderModalPayloadContent()', sandbox);
assert.match(elements['modal-payload-subtitle'].textContent, /^Unknown source/);
body = JSON.parse(elements['modal-payload-code'].textContent);
assert.doesNotMatch(body.note, /Plex/);
assert.equal(body.hint, undefined);

const icons = source.slice(source.indexOf('const Icons ='), source.indexOf('async function parseResponse('));
const timeline = source.slice(source.indexOf('async function loadTimeline('), source.indexOf('async function loadOlderTimeline('));
for (const grouped of [true, false]) {
  const cards = [];
  const timelineContext = vm.createContext({
    document: {
      getElementById: id => id === 'timeline-stream' ? { replaceChildren: fragment => cards.push(...fragment.children) } : null,
      createElement: () => ({ innerHTML: '' }),
      createDocumentFragment: () => ({ children: [], appendChild(card) { this.children.push(card); } }),
    },
    window: { currentUser: { username: 'reader' } }, groupTimelineMultiTrackers: grouped,
    cachedEvents: ['myanimelist', 'anilist'].map((tracker, i) => ({ ...event, id: tracker, tracker, series_title: i ? 'Another client title' : 'I',
      server: 'Reading Webhook', username: 'reader', status: 'completed', created_at: '2026-11-29T23:32:46Z' })),
    currentTimelineFilter: 'all', timelineHasMore: false, isReadingEvent: () => true,
    timelineOutcomeBucket: () => 'synced', timelineOutcomeLabel: () => 'Synced', timelineTrackerKey: tracker => tracker,
    preferTimelineTrackerEvent: (previous, event) => event, buildScrobbleDiffs: () => [], getTrackerURL: () => '',
    escapeHtml: value => String(value ?? ''), formatAge: () => 'now', t: (key, fallback) => fallback || key,
  });
  await vm.runInContext(icons + timeline + '\nloadTimeline(true)', timelineContext);
  assert.equal(cards.length, grouped ? 1 : 2, 'catalog title must group the same identified work');
  for (const card of cards) assert.match(card.innerHTML, /Complete novel title/, 'both timeline views must show the recovered title');
}
console.log('Event metadata: catalog titles, source labels, summaries and object/string payloads verified');
