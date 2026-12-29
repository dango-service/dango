// Run with: node web/review_queue.test.mjs
import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
new vm.Script(source); // Parse the complete application, not just the test fragment.
const queueFunction = source.slice(source.indexOf('async function loadReviewQueue()'), source.indexOf('async function approveReview('));

for (const fixture of [
  { scope: '{"manual_episode_mapping":true}', id: '900', range: '', text: 'Catalog candidate found; episode mapping required', bulk: 'none' },
  { scope: '{"manual_episode_mapping":true}', id: '', range: '', text: 'Anime identity and episode mapping required', bulk: 'none' },
  { scope: '{}', id: '900', range: '1-12', text: '100% title match', bulk: 'inline-block' },
  { scope: 'legacy plain scope', id: '900', range: '1-12', text: '100% title match', bulk: 'inline-block' },
  { scope: '{"media_type":"manga","identity_mismatch":"The supplied AniList ID has no catalog entry"}', id: '', range: '', text: 'AniList could not return the supplied ID for the connected account', bulk: 'none' },
]) {
  const rows = [];
  const elements = new Map();
  const node = () => ({ style: {}, innerHTML: '', value: '', appendChild: row => rows.push(row), querySelectorAll: () => [] });
  const document = { createElement: node, getElementById(id) { if (!elements.has(id)) elements.set(id, node()); return elements.get(id); } };
  const errors = [];
  const sandbox = vm.createContext({ document, window: { currentUser: { role: 'admin' } },
    fetch: async () => ({ json: async () => [{ id: 'fixture', user_id: 'fixture-user', series_title: 'Fixture anime', season: 2, episode: 6,
      source_provider: 'tvdb', source_id: '100', target_provider: 'simkl', source_scope: fixture.scope,
      candidate_target_id: fixture.id, candidate_title: 'Fixture sequel', confidence: 1, proposed_target_range: fixture.range, status: 'pending' }] }),
    escapeHtml: value => String(value ?? ''), showToast: message => errors.push(message),
  });
  await vm.runInContext(queueFunction + '\nloadReviewQueue()', sandbox);
  assert.deepEqual(errors, [], 'review rendering must not throw or reference missing functions');
  assert.equal(rows.length, 1);
  assert.ok(rows[0].innerHTML.includes(fixture.text), fixture.text);
  assert.ok(rows[0].innerHTML.includes('target-range-input'));
  assert.ok(rows[0].innerHTML.includes('btn-reject-review'));
  assert.equal(elements.get('btn-approve-all-review').style.display, fixture.bulk);
}
console.log('Review queue rendering: 5 cases passed');

const approveFunction = source.slice(source.indexOf('async function approveReview('), source.indexOf('async function approveAllReviews('));
for (const videoFormat of ['', 'movie']) {
  const requests = [], notices = [];
  const values = { 'target-id-input': '4321', 'review-video-format': videoFormat, 'source-range-input': '1', 'target-range-input': '1' };
  const sandbox = vm.createContext({
    window: { cachedReviewItems: [{ id: 'untyped', target_provider: 'trakt', source_scope: '{"media_type":"anime"}' }] },
    document: { querySelector(selector) {
      const key = Object.keys(values).find(key => selector.startsWith(`.${key}[`));
      return key ? { value: values[key] } : null;
    } },
    t: (key, fallback) => fallback, showToast: (message, severity) => notices.push({message, severity}),
    fetch: async (url, options) => { requests.push(JSON.parse(options.body)); return { ok: true, json: async () => ({status: 'ok', approved_count: 1}) }; },
    loadReviewQueue: async () => {}, loadTimeline: async () => {}, loadDashboardData: async () => {},
  });
  await vm.runInContext(approveFunction + '\napproveReview("untyped")', sandbox);
  if (!videoFormat) {
    assert.equal(requests.length, 0, 'missing format must not send an approval');
    assert.equal(notices[0].severity, 'error');
  } else {
    assert.equal(requests.length, 1);
    assert.equal(requests[0].video_format, 'movie', 'approval sends the explicit video format');
    assert.equal(requests[0].target_id, '4321');
    assert.equal(notices[0].severity, 'success');
  }
}
console.log('Video format approval: missing format blocked; explicit movie preserved');
