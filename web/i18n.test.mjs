// Run with: node web/i18n.test.mjs
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';
import { checkTranslations, validateCatalogs } from './check_translations.mjs';

const script = await readFile(new URL('./i18n.js', import.meta.url), 'utf8');
const manifest = JSON.parse(await readFile(new URL('./locales/manifest.json', import.meta.url), 'utf8'));
const english = JSON.parse(await readFile(new URL('./locales/en.json', import.meta.url), 'utf8'));
const spanish = JSON.parse(await readFile(new URL('./locales/es.json', import.meta.url), 'utf8'));
const catalan = JSON.parse(await readFile(new URL('./locales/ca.json', import.meta.url), 'utf8'));
const checks = await checkTranslations();
assert.deepEqual(checks.errors, []);
assert.equal(checks.languages, 3);

function element(attributes = {}, textContent = '') {
  return { attributes: { ...attributes }, textContent, dataset: {},
    getAttribute(name) { return this.attributes[name] ?? null; },
    setAttribute(name, value) { this.attributes[name] = value; },
  };
}

function fixture({ extra = [], files = {}, stored = 'es', fetchHook } = {}) {
  const title = element({ 'data-i18n': 'nav_library' }, 'Media Library');
  const input = element({ 'data-i18n-placeholder': 'diff_unrated', 'placeholder': 'Not rated' });
  const icon = element({ 'data-i18n-title': 'timeline_undo_hint', 'data-i18n-aria-label': 'timeline_undo_action' });
  const selectors = [0, 1].map(() => ({ dataset: {}, children: [], events: {},
    replaceChildren(...children) { this.children = children; },
    addEventListener(name, callback) { this.events[name] = callback; },
    value: '',
  }));
  const all = [title, input, icon];
  const document = {
    currentScript: { src: 'http://dango.test/i18n.js' }, documentElement: { lang: 'en' },
    createElement: () => element(),
    querySelectorAll(selector) {
      if (selector === '[data-language-select]') return selectors;
      return all.filter(item => item.getAttribute(selector.slice(1, -1)) != null);
    },
  };
  const requests = [];
  const warnings = [];
  const storage = new Map([['dango_lang', stored]]);
  const catalogs = { 'manifest.json': [...manifest, ...extra], 'en.json': english, 'es.json': spanish, 'ca.json': catalan, ...files };
  const window = { document, localStorage: { getItem: key => storage.get(key), setItem: (key, value) => storage.set(key, value) },
    console: { warn: (...args) => warnings.push(args) },
    fetch: async url => {
      const name = new URL(url).pathname.split('/').pop();
      requests.push(name);
      if (fetchHook) await fetchHook(name);
      return { ok: Object.hasOwn(catalogs, name), json: async () => catalogs[name] };
    },
  };
  const sandbox = vm.createContext({ window, document, URL });
  vm.runInContext(script, sandbox);
  return { engine: window.DangoI18n, document, title, input, icon, selectors, requests, storage, warnings };
}

const spanishUI = fixture();
await spanishUI.engine.init();
assert.equal(spanishUI.document.documentElement.lang, 'es');
assert.equal(spanishUI.title.textContent, 'Biblioteca');
assert.equal(spanishUI.input.attributes.placeholder, 'Sin puntuación');
assert.equal(spanishUI.icon.attributes['aria-label'], 'Deshacer');
assert.deepEqual(spanishUI.requests, ['manifest.json', 'en.json', 'es.json']);
assert.deepEqual(spanishUI.selectors.map(item => item.value), ['es', 'es']);
assert.deepEqual(spanishUI.selectors[0].children.map(item => item.textContent), ['English', 'Español', 'Català']);
spanishUI.selectors[0].value = 'ca';
await spanishUI.selectors[0].events.change();
// The DOM handler starts the async switch; await the same cached request too.
await spanishUI.engine.setLanguage('ca');
assert.deepEqual(spanishUI.selectors.map(item => item.value), ['ca', 'ca']);
assert.equal(spanishUI.storage.get('dango_lang'), 'ca');
assert.equal(spanishUI.engine.t('timeline_undo_skipped', '', { count: 3 }), 'S’ometran 3 registres sense un estat anterior que es pugui restaurar.');
assert.equal(spanishUI.engine.t('missing_key', 'Fallback {value}', { value: '<img src=x>' }), 'Fallback <img src=x>');
assert.equal(spanishUI.engine.t('missing_key', 'Fallback {value}'), 'Fallback {value}');
assert.equal(spanishUI.engine.t('constructor', 'Safe fallback'), 'Safe fallback');

// A new, partial language appears in every selector by changing only the manifest
// and its JSON file. Untranslated keys retain the canonical English text.
const added = fixture({ extra: [{ code: 'fr', name: 'Français' }], files: { 'fr.json': { nav_library: 'Bibliothèque' } } });
await added.engine.init('fr-FR');
assert.equal(added.title.textContent, 'Bibliothèque');
assert.equal(added.engine.t('library_rating'), english.library_rating);
assert.equal(added.selectors[0].children.at(-1).textContent, 'Français');
await added.engine.setLanguage('unknown');
assert.equal(added.engine.language, 'en');

const unavailable = fixture({ extra: [{ code: 'fr', name: 'Français' }] });
await unavailable.engine.init('fr');
assert.equal(unavailable.engine.language, 'en');
assert.equal(unavailable.title.textContent, english.nav_library);
assert.equal(unavailable.warnings.length, 1);

let release;
const waiting = new Promise(resolve => { release = resolve; });
const racing = fixture({ extra: [{ code: 'fr', name: 'Français' }], files: { 'fr.json': { nav_library: 'Bibliothèque' } }, fetchHook: name => name === 'fr.json' ? waiting : undefined });
await racing.engine.init('en');
const slow = racing.engine.setLanguage('fr');
await racing.engine.setLanguage('es');
release();
await slow;
assert.equal(racing.engine.language, 'es', 'an earlier slow response must not overwrite the latest selection');
assert.equal(racing.title.textContent, 'Biblioteca');

const miniManifest = [{ code: 'en', name: 'English' }, { code: 'es', name: 'Español' }];
assert.equal(validateCatalogs(miniManifest, { en: { greeting: 'Hello {name}' }, es: { greeting: 'Hola {user}' } }).errors.length, 1);
assert.equal(validateCatalogs(miniManifest, { en: { greeting: 'Hello {name}' }, es: {} }, { allowMissing: true }).errors.length, 0);
assert.equal(validateCatalogs(miniManifest, { en: { greeting: 'Hello {name}' }, es: { other: 'Otra' } }).errors.length, 2);
const dashboard = await readFile(new URL('./index.html', import.meta.url), 'utf8');
assert.equal([...dashboard.matchAll(/\bdata-language-select\b/g)].length, 1, 'language selection belongs only in Settings');
const settings = dashboard.slice(dashboard.indexOf('id="tab-settings"'));
assert.match(settings, /id="subtab-theme"[\s\S]*?<select id="settings-language-select"[^>]*data-language-select/);
assert.match(dashboard, /<script src="i18n.js"><\/script>/);
for (const file of ['login.html', 'setup.html']) {
  const html = await readFile(new URL(file, import.meta.url), 'utf8');
  assert.match(html, /<script src="i18n.js"><\/script>/);
  assert.match(html, /DangoI18n.init\("en"\)/);
  assert.doesNotMatch(html, /data-language-select/, 'authentication pages retain the saved language without offering another selector');
  for (const inline of html.matchAll(/<script>([\s\S]*?)<\/script>/g)) new vm.Script(inline[1]);
}
console.log('Translations: catalogs, Settings-only selector, saved language, added language, fallbacks, interpolation and selection races passed');
