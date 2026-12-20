// Run with: node web/theme_alignment.test.mjs
// Optional visual/layout check: node web/theme_alignment.test.mjs --browser
import assert from 'node:assert/strict';
import { readFile, mkdtemp, writeFile } from 'node:fs/promises';
import { existsSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { spawnSync } from 'node:child_process';
import vm from 'node:vm';

const source = await readFile(new URL('./app.js', import.meta.url), 'utf8');
const css = await readFile(new URL('./style.css', import.meta.url), 'utf8');
const themeCode = source.slice(source.indexOf('const THEMES_ORDER = ['), source.indexOf('document.addEventListener("DOMContentLoaded"'));
assert.ok(themeCode.includes('function applyTheme('));
const themeIDs = ['dango-sakura', 'dango-dark', 'dango-mitarashi', 'dango-daikazoku', 'default'];
const attributes = new Map();
const stored = new Map();
const cards = themeIDs.map(id => ({
  getAttribute: () => id,
  classList: { toggle: (name, enabled) => { cards.find(card => card.getAttribute() === id).active = enabled; } },
  querySelector: () => ({ textContent: '' }),
}));
let storageDenied = false;
const sandbox = vm.createContext({
  document: {
    documentElement: { getAttribute: key => attributes.get(key), setAttribute: (key, value) => attributes.set(key, value) },
    querySelectorAll: () => cards, getElementById: () => null,
  },
  localStorage: {
    getItem: key => { if (storageDenied) throw new Error('storage denied'); return stored.get(key); },
    setItem: (key, value) => { if (storageDenied) throw new Error('storage denied'); stored.set(key, value); },
  },
  t: (key, fallback) => fallback, showToast() {}, setLanguage() {}, currentLang: 'en',
  window: {}, userPrefStorageKey: () => '', saveUserPreferences() {},
});
vm.runInContext(themeCode, sandbox);
for (const id of themeIDs) {
  vm.runInContext(`applyTheme(${JSON.stringify(id)}, false)`, sandbox);
  assert.equal(attributes.get('data-theme'), id);
  assert.equal(stored.get('dango_theme'), id);
  assert.deepEqual(cards.filter(card => card.active).map(card => card.getAttribute()), [id]);
}
vm.runInContext('cycleTheme()', sandbox);
assert.equal(attributes.get('data-theme'), 'dango-sakura', 'Slate must cycle back to Sakura');
vm.runInContext('applyTheme("unknown", false)', sandbox);
assert.equal(attributes.get('data-theme'), 'dango-sakura');
vm.runInContext('applyTheme("dango-modern", false)', sandbox);
assert.equal(attributes.get('data-theme'), 'dango-modern', 'legacy saved theme remains usable');
attributes.set('data-theme', 'default');
stored.set('dango_theme', 'dango-sakura');
vm.runInContext('initThemeAndBranding()', sandbox);
assert.equal(attributes.get('data-theme'), 'default', 'bootstrap choice must survive app initialization');
storageDenied = true;
assert.doesNotThrow(() => vm.runInContext('applyTheme("default", false); initThemeAndBranding()', sandbox));
assert.equal(attributes.get('data-theme'), 'default');

function declarations(selector) {
  const start = css.indexOf(selector);
  assert.notEqual(start, -1, `${selector} must have its own styles`);
  const body = css.slice(css.indexOf('{', start) + 1, css.indexOf('}', start));
  return Object.fromEntries([...body.matchAll(/(--[\w-]+)\s*:\s*([^;]+);/g)].map(match => [match[1], match[2].split('/*')[0].trim()]));
}
const sakura = declarations(':root, [data-theme="dango-sakura"]');
const slate = declarations('[data-theme="default"]');
for (const key of Object.keys(sakura).filter(key => !key.startsWith('--font-') && !key.startsWith('--radius-') && key !== '--transition-fast')) {
  assert.ok(Object.hasOwn(slate, key), `Slate must override ${key} instead of inheriting Sakura`);
}
assert.equal(slate['--bg-app'], '#080d1a');
assert.equal(slate['--btn-primary-bg'], '#38bdf8');
assert.notEqual(slate['--bg-card'], sakura['--bg-card']);
const badgeCSS = css.slice(css.indexOf('.sync-routing-badge-server {'), css.indexOf('}', css.indexOf('.sync-routing-badge-server {')));
assert.match(badgeCSS, /flex:\s*0 0 5\.25rem/);
assert.match(badgeCSS, /width:\s*5\.25rem/);
assert.match(badgeCSS, /justify-content:\s*center/);

for (const filename of ['index.html', 'login.html', 'setup.html']) {
  const html = await readFile(new URL(`./${filename}`, import.meta.url), 'utf8');
  const boot = html.match(/<script>([\s\S]*?)<\/script>/)?.[1];
  assert.ok(boot, `${filename} must bootstrap the saved theme before rendering`);
  const seen = new Map();
  vm.runInNewContext(boot, {
    URLSearchParams, window: { location: { search: '' } },
    localStorage: { getItem: () => 'default' },
    document: { querySelector: () => ({ getAttribute: () => 'dango-sakura' }), documentElement: { setAttribute: (key, value) => seen.set(key, value) } },
  });
  assert.equal(seen.get('data-theme'), 'default', `${filename} must honor Slate`);
}
console.log('Themes: Slate palette, saved preferences, fallback and equal source badge sizing passed');

if (process.argv.includes('--browser')) {
  const chrome = [process.env.DANGO_TEST_CHROME, 'C:/Program Files/Google/Chrome/Application/chrome.exe', 'C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe'].find(candidate => candidate && existsSync(candidate));
  assert.ok(chrome, 'Set DANGO_TEST_CHROME to a Chromium executable');
  const directory = await mkdtemp(join(tmpdir(), 'dango-theme-layout-'));
  const filename = join(directory, 'theme-layout.html');
  const screenshot = join(directory, 'theme-layout.png');
  await writeFile(filename, `<!doctype html><html data-theme="default"><head><meta charset="UTF-8"><link rel="stylesheet" href="${new URL('./style.css', import.meta.url).href}"></head><body style="padding:32px"><h1>Midnight Slate</h1><main style="max-width:900px;margin-top:24px"><div class="sync-routing-matrix"><div class="sync-routing-row"><div class="sync-routing-lib-info"><span id="jellyfin" class="sync-routing-badge-server jellyfin">Jellyfin</span><span id="jf-name" class="sync-routing-lib-name">Anime Jellyfin</span></div></div><div class="sync-routing-row"><div class="sync-routing-lib-info"><span id="plex" class="sync-routing-badge-server plex">Plex</span><span id="plex-name" class="sync-routing-lib-name">Anime Plex</span></div></div></div><p style="margin:24px 0">Library names align across both media servers.</p><button class="btn btn-primary">Midnight Slate accent</button></main><output id="result"></output><script>const r=id=>document.getElementById(id).getBoundingClientRect();document.getElementById('result').textContent=JSON.stringify({plex:r('plex').width,jellyfin:r('jellyfin').width,plexName:r('plex-name').left,jellyfinName:r('jf-name').left,background:getComputedStyle(document.body).backgroundColor,accent:getComputedStyle(document.documentElement).getPropertyValue('--btn-primary-bg').trim()});</script></body></html>`);
  const common = ['--headless=new', '--disable-gpu', '--no-first-run', '--no-default-browser-check', '--disable-extensions', `--user-data-dir=${join(directory, 'profile')}`, '--allow-file-access-from-files', '--window-size=1100,600'];
  const rendered = spawnSync(chrome, [...common, '--dump-dom', pathToFileURL(filename).href], { encoding: 'utf8', timeout: 30000, windowsHide: true });
  assert.equal(rendered.status, 0, rendered.stderr || rendered.error?.message);
  const resultText = rendered.stdout.match(/<output id="result">([^<]+)<\/output>/)?.[1];
  assert.ok(resultText, rendered.stdout);
  const result = JSON.parse(resultText);
  assert.equal(result.plex, result.jellyfin);
  assert.equal(result.plexName, result.jellyfinName);
  assert.equal(result.background, 'rgb(8, 13, 26)');
  assert.equal(result.accent, '#38bdf8');
  const captured = spawnSync(chrome, [...common, `--screenshot=${screenshot}`, pathToFileURL(filename).href], { encoding: 'utf8', timeout: 30000, windowsHide: true });
  assert.equal(captured.status, 0, captured.stderr || captured.error?.message);
  console.log(`Chromium layout passed: ${JSON.stringify(result)}; screenshot: ${screenshot}`);
}
