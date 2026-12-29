import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import vm from 'node:vm';

const source = await readFile(new URL('./login.js', import.meta.url), 'utf8');
function fixture(fetch, timers = {}, mount = true) {
  let submit;
  const label = { textContent: 'Sign In to Dango', removeAttribute() {} };
  const button = { disabled: false, attributes: {}, querySelector: () => label, setAttribute(key, value) { this.attributes[key] = value; } };
  const form = { dataset: {}, attributes: {}, setAttribute(key, value) { this.attributes[key] = value; }, addEventListener(type, handler, capture) { assert.equal(capture, true); submit = handler; } };
  const elements = { 'form-login': form, 'btn-submit': button, username: { value: ' demo ' }, password: { value: 'sample-password' }, 'login-alert': { style: {} }, 'login-alert-text': { textContent: '' } };
  const navigations = [];
  const context = vm.createContext({ document: { getElementById: id => elements[id] }, window: { location: { href: 'https://dango.example/login.html', replace: url => navigations.push(url) } }, fetch, URL, AbortController, setTimeout: timers.setTimeout || setTimeout, clearTimeout: timers.clearTimeout || clearTimeout });
  if (mount) vm.runInContext(source, context);
  return { elements, button, label, navigations, submit: () => submit({ preventDefault() {}, stopImmediatePropagation() {} }), reinstall: () => vm.runInContext(source, context) };
}
const response = (ok = true, status = 200, body = {}) => ({ ok, status, json: async () => body });

test('an early native injection waits for the complete form before marking it ready', async () => {
  const page = fixture(async () => response(), {}, false);
  const button = page.elements['btn-submit'];
  delete page.elements['btn-submit'];
  page.reinstall();
  assert.equal(page.elements['form-login'].dataset.dangoLogin, undefined);
  page.elements['btn-submit'] = button;
  page.reinstall();
  assert.equal(page.elements['form-login'].dataset.dangoLogin, 'ready');
  await page.submit();
  assert.deepEqual(page.navigations, ['https://dango.example/']);
});

test('one tap provides feedback and repeated submissions send only one login request', async () => {
  let finish;
  const login = new Promise(resolve => { finish = resolve; });
  const requests = [];
  const page = fixture((url, options) => { requests.push({ url: String(url), options }); return requests.length === 1 ? login : Promise.resolve(response()); });
  page.reinstall();
  const first = page.submit();
  assert.equal(page.label.textContent, 'Signing in…');
  assert.equal(page.button.disabled, true);
  await Promise.all([page.submit(), page.submit()]);
  assert.equal(requests.length, 1);
  finish(response());
  await first;
  assert.equal(requests.filter(request => request.options.method === 'POST').length, 1);
  assert.deepEqual(JSON.parse(requests[0].options.body), { username: 'demo', password: 'sample-password' });
  assert.equal(requests[1].url, 'https://dango.example/api/v1/auth/me');
  assert.deepEqual(page.navigations, ['https://dango.example/']);
});

test('failed credentials display the server error and allow another attempt', async () => {
  const page = fixture(async () => response(false, 401, { error: 'Invalid username or password' }));
  await page.submit();
  assert.equal(page.elements['login-alert-text'].textContent, 'Invalid username or password');
  assert.equal(page.button.disabled, false);
  assert.equal(page.label.textContent, 'Sign In to Dango');
  assert.equal(page.elements.password.value, 'sample-password');
});

test('a session failure stays on login instead of redirecting in a loop', async () => {
  let count = 0;
  const page = fixture(async () => ++count === 1 ? response() : response(false, 401));
  await page.submit();
  assert.deepEqual(page.navigations, []);
  assert.match(page.elements['login-alert-text'].textContent, /confirm your session/);
  assert.equal(page.button.disabled, false);
});

test('a stalled request times out with a visible message and unlocks the button', async () => {
  let expire;
  const page = fixture((_url, options) => new Promise((_resolve, reject) => {
    options.signal.addEventListener('abort', () => reject(Object.assign(new Error(), { name: 'AbortError' })));
  }), { setTimeout(callback, timeout) { assert.equal(timeout, 12000); expire = callback; return 1; }, clearTimeout() {} });
  const pending = page.submit();
  expire();
  await pending;
  assert.match(page.elements['login-alert-text'].textContent, /too long to respond/);
  assert.equal(page.button.disabled, false);
});

test('startup waits for authentication but not background settings and status requests', async () => {
  const app = await loadAppSource('web');
  const start = app.indexOf('document.addEventListener("DOMContentLoaded", async () => {');
  const end = app.indexOf('// Listen for OAuth completion', start);
  let startup, releaseAuth;
  const auth = new Promise(resolve => { releaseAuth = resolve; });
  const calls = [];
  const window = { location: { hash: '' }, DangoI18n: { init: async () => calls.push('translations') }, DangoMobile: { refresh() {} }, DangoBoot: { done: () => calls.push('ready'), fail: () => calls.push('failed') } };
  const context = vm.createContext({ window, document: { addEventListener: (_event, handler) => { startup = handler; } }, console, currentLang: 'en', checkAuthAndEnforceSecurity: async () => { await auth; window.currentUser = { id: 'demo' }; }, initThemeAndBranding() {}, initNavigation() {}, initPlexForm() {}, applyLogWrapState() {}, switchTab: () => calls.push('view'), loadDashboardData: () => new Promise(() => {}), loadSettings: () => new Promise(() => {}) });
  vm.runInContext(app.slice(start, end) + '});', context);
  const boot = startup();
  assert.deepEqual(calls, []);
  releaseAuth();
  const completed = await Promise.race([boot.then(() => true), new Promise(resolve => setTimeout(() => resolve(false), 100))]);
  assert.equal(completed, true, 'slow background endpoints must not hold the loading screen');
  assert.deepEqual(calls, ['translations', 'view', 'ready']);
});
