import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const escapeHtml = value => String(value ?? '').replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;').replaceAll('"', '&quot;');
for (const folder of ['web']) {
  const source = await loadAppSource(folder);
  const html = await readFile(new URL(`../${folder}/index.html`, import.meta.url), 'utf8');
  new vm.Script(source);
  const timeline = html.slice(html.indexOf('id="tab-timeline"'), html.indexOf('id="tab-review"'));
  assert.ok(timeline.includes('id="select-admin-scope"'), `${folder}: selector belongs inside timeline`);
  for (const obsolete of ['topbar-scope-wrapper', 'drawer-admin-scope', 'review-user-filter', 'rule-admin-show-all']) {
    assert.ok(!html.includes(`id="${obsolete}"`), `${folder}: remove ${obsolete}`);
  }

  const rows = [];
  const viewer = { innerHTML: '', appendChild: row => rows.push(row), scrollHeight: 1 };
  const search = { value: '' };
  const context = vm.createContext({
    document: { getElementById: id => id === 'terminal-viewer' ? viewer : id === 'logs-search' ? search : null,
      createElement: () => ({ innerHTML: '', className: '' }) },
    cachedLogs: [
      { time: '2026-11-25 16:35:29', level: 'INFO', module: 'POLL', message: '[INFO] [POLL] scheduled poll' },
      { timestamp: '2026-11-25T16:36:30Z', level: 'ERROR', component: 'OUTBOX', message: 'title="<script>"' },
      { time: '2026-11-25 16:37:31', level: 'DEBUG', module: 'SCAN', message: 'diagnostics' },
    ], currentLogCategory: 'ALL', currentLogModule: 'ALL',
    applyLogWrapState() {}, escapeHtml, t: (key, fallback) => fallback,
  });
  const renderer = source.slice(source.indexOf('function renderFilteredLogs()'), source.indexOf('async function loadLogs()'));
  vm.runInContext(renderer + '\nrenderFilteredLogs()', context);
  assert.equal(rows.length, 2, 'ALL must keep DEBUG separate');
  assert.match(rows[0].innerHTML, /log-module-badge log-mod-poll">\[POLL\]/);
  assert.match(rows[0].innerHTML, /title="2026-11-25 16:35:29">16:35:29<\/span>/);
  assert.match(rows[1].innerHTML, />16:36:30<\/span>/);
  assert.match(rows[1].innerHTML, /\[OUTBOX\]/);
  assert.match(rows[1].innerHTML, /&lt;script&gt;/);
  assert.ok(rows[1].className.includes('log-line-error'), 'errors retain severity styling');
  assert.ok(!rows[0].innerHTML.includes('[INFO]'), 'severity is metadata, not a visible badge');
  rows.length = 0;
  vm.runInContext('currentLogCategory = "DEBUG"; renderFilteredLogs()', context);
  assert.equal(rows.length, 1);
  assert.match(rows[0].innerHTML, /\[SCAN\]/);

  const scopeSource = source.slice(source.indexOf('function changeAdminScope('), source.indexOf('async function loadPlexProfilesForPicker'));
  let timelineLoads = 0;
  const scopeContext = vm.createContext({ window: {}, localStorage: { setItem() {} },
    document: { getElementById: id => id === 'tab-timeline' ? { style: { display: '' } } : null },
    showToast() {}, t: (key, fallback) => fallback,
    loadTimeline() { timelineLoads++; },
    loadDashboardData() { assert.fail('timeline selection must not reload other profile data'); },
  });
  vm.runInContext(scopeSource + '\nchangeAdminScope("another-user")', scopeContext);
  assert.equal(timelineLoads, 1);
  assert.equal(scopeContext.window.adminSelectedUserScope, 'another-user');
}
console.log('Activity scope and component log rendering: PASS (web and mockups)');
