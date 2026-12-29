import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import vm from 'node:vm';
import { APP_SOURCE_FILES } from './test_app_source.mjs';

test('split web scripts evaluate individually in browser load order without ReferenceError/TDZ', async () => {
  const el = () => ({
    style: {},
    dataset: {},
    classList: { add() {}, remove() {}, toggle() {}, contains: () => false },
    addEventListener() {},
    removeEventListener() {},
    querySelector: () => null,
    querySelectorAll: () => [],
    appendChild() {},
    replaceChildren() {},
    setAttribute() {},
    getAttribute: () => null,
    innerHTML: '',
    textContent: '',
    value: '',
    checked: false,
    options: [],
  });
  const storage = new Map();
  const sandbox = {
    console,
    window: null,
    document: {
      getElementById: () => el(),
      querySelector: () => null,
      querySelectorAll: () => [],
      createElement: () => el(),
      createDocumentFragment: () => ({ appendChild() {} }),
      documentElement: el(),
      body: el(),
      addEventListener() {},
      cookie: '',
      hidden: false,
    },
    addEventListener() {},
    removeEventListener() {},
    localStorage: {
      getItem: k => storage.get(k) ?? null,
      setItem: (k, v) => storage.set(k, String(v)),
      removeItem: k => storage.delete(k),
    },
    sessionStorage: { getItem: () => null, setItem() {}, removeItem() {} },
    navigator: { language: 'es-ES', clipboard: { writeText: async () => {} } },
    location: { origin: 'http://192.168.1.99:8787', pathname: '/', search: '', hash: '', href: 'http://192.168.1.99:8787/' },
    history: { replaceState() {}, pushState() {} },
    URL,
    URLSearchParams,
    fetch: async () => ({ ok: true, status: 200, json: async () => [], text: async () => '', headers: { get: () => null } }),
    setTimeout: () => 1,
    clearTimeout() {},
    setInterval: () => 1,
    clearInterval() {},
    requestAnimationFrame: () => 1,
    AbortController,
    EventSource: class { addEventListener() {} close() {} },
    CustomEvent: class {},
  };
  sandbox.window = sandbox;
  sandbox.globalThis = sandbox;
  const ctx = vm.createContext(sandbox);

  for (const file of APP_SOURCE_FILES) {
    const code = await readFile(new URL(`./${file}`, import.meta.url), 'utf8');
    vm.runInContext(code, ctx, { filename: file });
  }

  assert.equal(vm.runInContext('groupTimelineMultiTrackers', ctx), true);
  assert.equal(typeof sandbox.escapeHtml, 'function');
  assert.equal(typeof sandbox.toggleUserStatus, 'function');
  assert.equal(typeof sandbox.deleteUserProfile, 'function');
  assert.equal(sandbox.currentLibraryType, 'anime');
});
