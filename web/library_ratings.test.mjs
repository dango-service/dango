// Run with: node web/library_ratings.test.mjs
import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
const html = await readFile(new URL('./index.html', import.meta.url), 'utf8');
assert.match(html, /id="edit-lib-score"[^>]*min="0"[^>]*max="10"[^>]*step="0.1"/);
const submit = source.slice(source.indexOf('async function submitLibraryEdit()'), source.indexOf('async function deleteCurrentLibraryItem()'));
const open = source.slice(source.indexOf('function openLibraryEditModal('), source.indexOf('function closeLibraryEditModal('));
const t = (key, fallback, params = {}) => fallback.replace(/\{(\w+)\}/g, (match, name) => params[name] ?? match);
const statusOptions = new Set([...html.match(/<select id="edit-lib-status"[\s\S]*?<\/select>/)[0].matchAll(/value="([^"]+)"/g)].map(match => match[1]));
function statusSelect(value = '') {
	const repeatOption={dataset:{},textContent:''};
  const select = { selectedValue: '',
	querySelector:()=>repeatOption,
    get value() { return this.selectedValue; },
    set value(next) { this.selectedValue = statusOptions.has(next) ? next : ''; },
  };
  select.value = value;
  return select;
}

for (const fixture of [
  { previous: 7, input: '8.5', expected: { score: 8.5 } },
  { previous: 7, input: '', expected: { score: 0 } },
  { previous: undefined, input: '0', expected: { score: 0 } },
  { previous: undefined, input: '7', progress: 8, expected: { progress: 8, status: 'PAUSED', score: 7 } },
  { previous: 7, input: '7', expected: { progress: 6, status: 'PAUSED', score: 7 } },
  { previous: 7, input: '7', progress: 8, expected: { progress: 8, status: 'PAUSED' } },
  { previous: 7, input: '8', status: 'REPEATING', expected: { score: 8 } },
  { previous: 7, input: '7', status: 'REPEATING', progress: 8, expected: { progress: 8, status: 'REPEATING' } },
  { previous: 7, input: '10.1', invalid: true },
  { previous: 7, input: '7.55', invalid: true },
  { previous: 7, input: '-1', invalid: true },
  { previous: 7, input: 'invalid', invalid: true },
  { previous: 7, input: '7', disabledCorrection: true, expected: { progress: 6, status: 'PAUSED', score: 7 } },
]) {
  const requests = [];
  const toasts = [];
  const elements = {
    'edit-lib-progress': { value: String(fixture.progress ?? 6) },
    'edit-lib-status': statusSelect(fixture.status || 'PAUSED'),
    'edit-lib-score': { value: fixture.input },
  };
  const sandbox = vm.createContext({
    t,
    window: { currentEditingLibraryItem: { id: 'entry', progress: 6, status: fixture.status || 'PAUSED', score: fixture.previous } },
    document: { getElementById: id => elements[id] || null },
    fetch: async (url, options) => {
      requests.push({ url, body: JSON.parse(options.body) });
      return { ok: true, json: async () => fixture.disabledCorrection
        ? ({ changed: true, queued_trackers: [], correction_diagnostics: { myanimelist: 'sync_type_disabled' } })
        : ({ changed: true, queued_trackers: ['anilist'] }) };
    },
    showToast: (...args) => toasts.push(args),
    closeLibraryEditModal() {}, libraryPageCache: new Map(), loadLibraryData() {},
  });
  await vm.runInContext(submit + '\nsubmitLibraryEdit()', sandbox);
  if (fixture.invalid) {
    assert.equal(requests.length, 0);
    assert.equal(toasts[0][1], 'error');
  } else {
    assert.equal(requests.length, 1);
    assert.deepEqual(requests[0].body, fixture.expected);
    if (fixture.disabledCorrection) {
      assert.equal(toasts[0][1], 'warning');
      assert.match(toasts[0][0], /myanimelist/);
      assert.doesNotMatch(toasts[0][0], /no connected tracker ID/);
    }
  }
}

const elements = Object.fromEntries(['modal-library-edit', 'library-edit-modal-title', 'edit-lib-item-id', 'edit-lib-progress', 'edit-lib-status', 'edit-lib-score'].map(id => [id, { style: {}, value: '' }]));
elements['edit-lib-status'] = statusSelect();
const sandbox = vm.createContext({ t, window: {}, document: { getElementById: id => elements[id] } });
vm.runInContext(source.slice(source.indexOf('function isReadingEvent('),source.indexOf('function buildScrobbleDiffs(')),sandbox);
vm.runInContext(open + '\nopenLibraryEditModal({id:"rated", title:"Title", score:8.5, progress:6, status:"PAUSED"})', sandbox);
assert.equal(elements['edit-lib-score'].value, '8.5');
vm.runInContext('openLibraryEditModal({id:"unrated", title:"Other"})', sandbox);
assert.equal(elements['edit-lib-score'].value, '');
vm.runInContext('openLibraryEditModal({id:"rewatch", title:"Rewatch", status:"REPEATING",progress:1})', sandbox);
assert.equal(elements['edit-lib-status'].value, 'REPEATING', 'the shipped selector must preserve the active rewatch status');
vm.runInContext('openLibraryEditModal({id:"novel",title:"Novel",media_type:"novel",status:"REPEATING",progress:170})',sandbox);
assert.equal(elements['edit-lib-status'].querySelector().textContent,'Rereading','reading entries must offer Rereading');
vm.runInContext('openLibraryEditModal({id:"anime",title:"Anime",media_type:"anime"})',sandbox);
assert.equal(elements['edit-lib-status'].querySelector().textContent,'Rewatching','opening an anime after a book must restore its label');

const reading = source.slice(source.indexOf('function isReadingEvent('), source.indexOf('function buildScrobbleDiffs('));
const diffs = source.slice(source.indexOf('function buildScrobbleDiffs('), source.indexOf('function timelineOutcomeBucket('));
const diffSandbox = vm.createContext({ t, cachedEvents: [] });
vm.runInContext(reading + diffs, diffSandbox);
assert.equal(vm.runInContext('isReadingEvent({media_type:"rate_manga"})', diffSandbox), true);
assert.equal(JSON.stringify(vm.runInContext('buildScrobbleDiffs({media_type:"rate_anime",undo_before:{score:8,status:"PAUSED",progress:6},sync_after:{score:0,status:"PAUSED",progress:6}})', diffSandbox)), JSON.stringify([{ prop: 'rating', oldVal: '8/10', newVal: 'Not rated' }]));
console.log('Library ratings: edits, validation, modal reset and rating-only timeline passed');
