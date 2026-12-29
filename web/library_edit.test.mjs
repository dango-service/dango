// Run with: node web/library_edit.test.mjs
import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
const html = await readFile(new URL('./index.html', import.meta.url), 'utf8');
new vm.Script(source);
assert.doesNotMatch(html, /openWatchlistModal|closeWatchlistModal|submitWatchlistAdd|modal-watchlist-add|watchlist-add-form|Add to Watchlist/);
assert.doesNotMatch(source, /function (?:openWatchlistModal|closeWatchlistModal|parseWatchlistID|submitWatchlistAdd)\b|["']\/api\/v1\/watchlist["']/);
assert.match(html, /id="modal-library-edit"/);
assert.match(html, /onclick="submitLibraryEdit\(\)"/);
const submitFunction = source.slice(source.indexOf('async function submitLibraryEdit()'), source.indexOf('async function deleteCurrentLibraryItem()'));

for (const fixture of [
  { changed: false, queued: ['simkl'], toast: 'Library saved; syncing simkl' },
  { changed: true, queued: ['anilist', 'myanimelist', 'simkl'], toast: 'Library updated; syncing anilist, myanimelist, simkl' },
  { changed: false, queued: [], toast: 'No changes to save' },
]) {
  const toasts = [];
  const requests = [];
  const sandbox = vm.createContext({
    t: (key, fallback, params = {}) => fallback.replace(/\{(\w+)\}/g, (match, name) => params[name] ?? match),
    window: { currentEditingLibraryItem: { id: 'anime-entry', progress: 6 } },
    document: { getElementById: id => ({ value: id === 'edit-lib-progress' ? '6' : id === 'edit-lib-score' ? '' : 'CURRENT' }) },
    fetch: async (url, options) => {
      requests.push({ url, options });
      return { ok: true, json: async () => ({ changed: fixture.changed, queued_trackers: fixture.queued }) };
    },
    showToast: message => toasts.push(message),
    closeLibraryEditModal() {},
    libraryPageCache: new Map(),
    loadLibraryData() {},
  });
  await vm.runInContext(submitFunction + '\nsubmitLibraryEdit()', sandbox);
  assert.deepEqual(toasts, [fixture.toast]);
  assert.equal(requests.length, 1);
  assert.equal(requests[0].options.method, 'PUT');
  assert.deepEqual(JSON.parse(requests[0].options.body), { progress: 6, status: 'CURRENT' });
}
console.log('Library correction resubmit: 3 cases passed');
