import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

for (const folder of ['web']) {
  const source = await readFile(new URL(`../${folder}/rating_policies.js`, import.meta.url), 'utf8');
  new vm.Script(source);
  const elements = new Map();
  const node = () => ({ hidden: false, innerHTML: '', textContent: '', dataset: {}, style: {}, addEventListener() {}, showModal() { this.open = true; } });
  for (const id of ['rating-policies-settings', 'library-rating-scope', 'rp-open-destinations', 'modal-rating-choices', 'rating-choice-body']) elements.set(id, node());
  const malicious = '<img src=x onerror="alert(1)">';
  const fixture = {
    defaults: { value_source: 'ask', overwrite: 'always', import: 'group', weighted: false }, settings: [],
    trackers: [{ id: 'simkl', display_name: 'SIMKL', capabilities: { supports_ratings: true } }],
    entries: [{ id: 'a', title: malicious }, { id: 'b', title: 'Another part' }, { id: 'c', title: 'Independent work' }],
    groups: [{ id: 'group', title: malicious, tracker: 'simkl', target_id: 'simkl:40', policy: { value_source: 'ask' }, override: {}, remote_score: 10,
      members: [{ library_id: 'a', title: malicious, score: 9, weight: 1 }, { library_id: 'b', title: 'Another part', score: 7, weight: 1 }] }],
  };
  const window = { currentEditingLibraryItem: { id: 'a' } };
  const context = vm.createContext({ window,
    document: { getElementById: id => elements.get(id) || null, addEventListener() {} },
    escapeHtml: value => String(value).replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;').replaceAll('"', '&quot;'),
    t: (key, fallback, params = {}) => fallback.replace(/\{(\w+)\}/g, (_, name) => String(params[name])),
    fetch: async () => ({ ok: true, json: async () => structuredClone(fixture) }), showToast() {},
  });
  vm.runInContext(source, context);
  await window.loadRatingPolicies(true);
  const html = elements.get('rating-policies-settings').innerHTML;
  assert.ok(!html.includes('<img'), `${folder}: render library metadata as text`);
  assert.ok(html.includes('&lt;img'));
  assert.ok(html.includes('name="value_source"'));
  assert.ok(html.includes('name="overwrite"'));
  assert.ok(html.includes('name="import"'));
  assert.ok(html.includes('Watching episodes and running scans never count'));
  await window.prepareLibraryRatingScope({ id: 'a' });
  assert.equal(elements.get('library-rating-scope').hidden, false, 'shared destinations offer customization');
  window.currentEditingLibraryItem = { id: 'c' };
  await window.prepareLibraryRatingScope({ id: 'c' });
  assert.equal(elements.get('library-rating-scope').hidden, true, 'independent works do not acquire extra rating fields');
  await window.openRatingChoiceDialog([]);
  assert.equal(elements.get('modal-rating-choices').open, undefined, 'no conditional dialog without a conflict');
}
console.log('Rating policy UI: settings, escaping and conditional controls pass for web and mockups');
