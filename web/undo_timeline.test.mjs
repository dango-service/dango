// Run with: node web/undo_timeline.test.mjs
import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
const undo = source.slice(source.indexOf('async function undoTimelineEvent('), source.indexOf('async function resyncTimelineEvent('));
const translate = (key, fallback, params = {}) => (fallback || key).replace(/\{(\w+)\}/g, (match, name) => params[name] ?? match);
for (const scenario of ['success', 'one tracker changed', 'no history', 'cancel']) {
  const requests = [], messages = [], confirmations = [];
  let refreshes = 0;
  const events = [
    { id: 'al', tracker: 'anilist', status: 'completed', can_undo: scenario !== 'no history' },
    { id: 'legacy', tracker: 'myanimelist', status: 'completed', can_undo: false },
    { id: 'simkl', tracker: 'simkl', status: 'completed', can_undo: scenario !== 'no history' },
  ];
  const sandbox = vm.createContext({
    cachedEvents: events, t: translate,
    showToast: (message, type) => messages.push({ message, type }),
    showConfirmModal: async options => { confirmations.push(options); return scenario !== 'cancel'; },
    fetch: async url => {
      requests.push(url);
      return url.includes('/al/') && scenario === 'one tracker changed'
        ? { ok: false, status: 409, error: 'Tracker changed after this sync' }
        : { ok: true, tracker: url.includes('/al/') ? 'anilist' : 'simkl' };
    },
    parseResponse: async response => response,
    fetchLatestEvents: async () => { refreshes++; },
    loadTimeline: async () => { refreshes++; },
  });
  await vm.runInContext(undo + '\nundoTimelineEvent("al,legacy,simkl,al")', sandbox);
  if (scenario === 'no history') {
    assert.equal(requests.length, 0);
    assert.equal(confirmations.length, 0);
    assert.equal(messages[0].type, 'info');
    continue;
  }
  assert.equal(confirmations.length, 1);
  assert.match(confirmations[0].message, /2 synchronizations/);
  assert.match(confirmations[0].message, /One record.*skipped/);
  if (scenario === 'cancel') {
    assert.equal(requests.length, 0);
    continue;
  }
  assert.equal(requests.length, 2, 'a conflict on one tracker must not hide the remaining independent Undo');
  assert.ok(!requests.some(url => url.includes('legacy')));
  assert.equal(refreshes, 2);
  assert.equal(messages[0].type, scenario === 'success' ? 'success' : 'error');
  assert.match(messages[0].message, /simkl/);
  if (scenario === 'one tracker changed') assert.match(messages[0].message, /anilist: Tracker changed/);
}

const timeline = source.slice(source.indexOf('async function loadTimeline('), source.indexOf('async function loadOlderTimeline('));
const icons = source.slice(source.indexOf('const Icons ='), source.indexOf('async function parseResponse('));
const cards = [];
const sandbox = vm.createContext({
  document: {
    getElementById: id => id === 'timeline-stream' ? { replaceChildren: fragment => cards.push(...fragment.children) } : null,
    createElement: () => ({ innerHTML: '' }),
    createDocumentFragment: () => ({ children: [], appendChild(card) { this.children.push(card); } }),
  },
  window: { currentUser: { username: 'viewer' } }, groupTimelineMultiTrackers: true,
  cachedEvents: ['anilist', 'simkl'].map((tracker, i) => ({ id: `event-${i}`, tracker, media_type: 'anime', series_title: 'Same title', episode: 6, season: 1, status: 'completed', can_undo: i === 0, username: 'viewer', created_at: '2026-11-18T10:00:00Z' })),
  currentTimelineFilter: 'all', timelineHasMore: false,
  isReadingEvent: () => false, timelineOutcomeBucket: () => 'synced', timelineOutcomeLabel: () => 'Synced',
  timelineTrackerKey: tracker => tracker, preferTimelineTrackerEvent: (previous, event) => event,
  buildScrobbleDiffs: () => [], getTrackerURL: () => 'https://example.com',
  escapeHtml: value => String(value ?? '').replaceAll('"', '&quot;'), formatAge: () => 'now', t: translate,
});
await vm.runInContext(icons + timeline + '\nloadTimeline(true)', sandbox);
assert.equal(cards.length, 1);
const button = cards[0].innerHTML.match(/<button[^>]*class="btn-icon-action btn-undo"[^>]*>[\s\S]*?<\/button>/)?.[0];
assert.ok(button, 'one old record without a snapshot must not hide another tracker’s Undo');
assert.match(button, /aria-label="Undo"/);
assert.match(button, /<svg[\s\S]*aria-hidden="true"/);
assert.doesNotMatch(button, />\s*Undo\s*</);

// Manual restore confirmation flow: 409 requires_confirmation -> shows current & before progress -> re-POSTs confirmation.
for (const confirmManual of [true, false]) {
  const calls = [], modals = [], toasts = [];
  const manualSandbox = vm.createContext({
    cachedEvents: [{ id: 'ep1', tracker: 'anilist', status: 'completed', can_undo: true }],
    t: translate,
    showToast: (message, type) => toasts.push({ message, type }),
    showConfirmModal: async options => {
      modals.push(options);
      return modals.length === 1 ? true : confirmManual;
    },
    fetch: async (url, init) => {
      const body = init?.body ? JSON.parse(init.body) : null;
      calls.push({ url, body });
      if (!body) {
        return {
          ok: false,
          status: 409,
          requires_confirmation: true,
          confirmation: 'tok-abc',
          current_state: { exists: true, status: 'CURRENT', progress: 3 },
          before_state: { exists: true, status: 'CURRENT', progress: 0 },
          error: 'The tracker changed after this synchronization.'
        };
      }
      assert.equal(body.confirmation, 'tok-abc');
      return { ok: true, tracker: 'anilist' };
    },
    parseResponse: async response => response,
    fetchLatestEvents: async () => {},
    loadTimeline: async () => {},
  });
  await vm.runInContext(undo + '\nundoTimelineEvent("ep1")', manualSandbox);
  assert.equal(modals.length, 2, 'manual restore must open confirmation modal showing current vs before progress');
  assert.match(modals[1].message, /Progress: 3/);
  assert.match(modals[1].message, /Progress: 0/);
  if (confirmManual) {
    assert.equal(calls.length, 2);
    assert.equal(calls[1].body.confirmation, 'tok-abc');
    assert.equal(toasts[0].type, 'success');
  } else {
    assert.equal(calls.length, 1);
    assert.equal(toasts[0].type, 'error');
  }
}

// Blocked posterior card keeps visible in timeline with a disabled/locked restore button.
const blockedCards = [];
const blockedSandbox = vm.createContext({
  document: {
    getElementById: id => id === 'timeline-stream' ? { replaceChildren: fragment => blockedCards.push(...fragment.children) } : null,
    createElement: () => ({ innerHTML: '' }),
    createDocumentFragment: () => ({ children: [], appendChild(card) { this.children.push(card); } }),
  },
  window: { currentUser: { username: 'viewer' } }, groupTimelineMultiTrackers: true,
  cachedEvents: [
    { id: 'ev-ep2', tracker: 'anilist', media_type: 'anime', series_title: 'Test Show', episode: 2, season: 1, status: 'completed', can_undo: false, undo_blocked: true, username: 'viewer', created_at: '2026-11-18T10:05:00Z' },
  ],
  currentTimelineFilter: 'all', timelineHasMore: false,
  isReadingEvent: () => false, timelineOutcomeBucket: () => 'synced', timelineOutcomeLabel: () => 'Synced',
  timelineTrackerKey: tracker => tracker, preferTimelineTrackerEvent: (previous, event) => event,
  buildScrobbleDiffs: () => [], getTrackerURL: () => 'https://example.com',
  escapeHtml: value => String(value ?? '').replaceAll('"', '&quot;'), formatAge: () => 'now', t: translate,
});
await vm.runInContext(icons + timeline + '\nloadTimeline(true)', blockedSandbox);
assert.equal(blockedCards.length, 1);
const lockedBtn = blockedCards[0].innerHTML.match(/<button[^>]*class="btn-icon-action btn-undo is-blocked"[^>]*>[\s\S]*?<\/button>/)?.[0];
assert.ok(lockedBtn, 'posterior blocked event must keep card and render disabled undo button');
assert.match(lockedBtn, /\bdisabled\b/);
assert.doesNotMatch(lockedBtn, /onclick=/);
console.log('Timeline Undo: accessible icon, partial groups, manual confirmation, posterior blocking and unavailable history passed');
