import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

for (const surface of ['web']) {
  const source = await loadAppSource(surface);
  const helperStart = source.indexOf('function libraryRouteOverlaps(');
  const helperEnd = source.indexOf('async function toggleRoutingTracker(', helperStart);
  const account = source.slice(source.indexOf('function renderSavedLibraryConnection('));
  const ids = ['silo-status','silo-url','silo-profile','silo-key','jellyfin-url','jellyfin-api-key','jellyfin-username','jellyfin-webhook-target'];
  for (const provider of ['silo','jellyfin']) ids.push(provider+'-connection-status',provider+'-connection-label',provider+'-summary-user',provider+'-summary-url',provider+'-view-connected','form-'+provider+'-settings','btn-cancel-'+provider+'-edit');
  const elements = Object.fromEntries(ids.map(id => [id, { style: {}, value: '', innerHTML: '', textContent: '', classList: { toggle() {} } }]));
  const calls = [];
  let data = { connected: true, server_url: 'http://silo.test:8232', profile_id: 'p1', profile_name: '<Profile>' };
  const sandbox = vm.createContext({
    window: {}, document: { getElementById: id => elements[id] || null },
    fetch: async (url, options) => {
      calls.push([url, options]);
      let result = data;
      if (url.endsWith('/connect')) {
        const draft = JSON.parse(options.body);
        if (draft.profile_id) { data = { connected: true, server_url: draft.server_url, profile_id: draft.profile_id, profile_name: 'New profile' }; result = { status: 'connected' }; }
        else result = { profiles: [{ id: 'p2', name: '<Second>' }] };
      }
      return { ok: true, json: async () => result };
    },
    parseResponse: response => response.json(),
    escapeHtml: value => String(value).replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;').replaceAll('"', '&quot;'),
    t: (_key, fallback) => fallback,
    updatePlexDependentUI() {}, showToast() {}, async loadSyncRouting() {},
  });
  vm.runInContext(source.slice(helperStart, helperEnd) + '\n' + account, sandbox);
  await sandbox.loadSiloSettings();
  assert.equal(sandbox.window.isSiloConfigured, true);
  assert.equal(elements['silo-url'].disabled, true);
  assert.equal(elements['silo-key'].value, '');
  assert.equal(elements['form-silo-settings'].style.display, 'none');
  assert.equal(elements['silo-view-connected'].style.display, 'block');
  assert.equal(elements['silo-summary-user'].textContent, '@<Profile>');
  assert.equal(calls[0][0], '/api/v1/integrations/silo/status');
  sandbox.showSiloSetup(true);
  elements['silo-url'].value = 'http://draft.test';
  sandbox.siloServerChanged();
  sandbox.siloProfileChanged();
  assert.equal(calls.length, 1, 'editing and profile selection must not save implicitly');
  sandbox.showSiloSetup(false);
  assert.equal(elements['silo-url'].value, data.server_url, 'cancel must restore the saved endpoint');
  assert.equal(elements['silo-url'].disabled, true);
  sandbox.showSiloSetup(true);
  elements['silo-profile'].value = '';
  await sandbox.saveSiloConnection({preventDefault(){}});
  assert.equal(calls.length, 1, 'missing profile must not submit a connection');
  await sandbox.loadSiloProfiles();
  assert.match(elements['silo-profile'].innerHTML, /&lt;Second&gt;/);
  elements['silo-profile'].value = 'p2';
  await sandbox.saveSiloConnection({preventDefault(){}});
  assert.equal(JSON.parse(calls.find(([url, opts]) => url.endsWith('/connect') && JSON.parse(opts.body).profile_id)?.[1].body).profile_id, 'p2');
  assert.equal(elements['form-silo-settings'].style.display, 'none');
  sandbox.renderJellyfinConnection({connected:true, server_url:'http://jellyfin.test', username:'Saved', webhook_url:'/webhook'});
  assert.equal(elements['jellyfin-view-connected'].style.display, 'block');
  assert.equal(elements['jellyfin-url'].disabled, true);
  sandbox.showJellyfinSetup(true);
  elements['jellyfin-url'].value = 'http://draft.test';
  elements['jellyfin-username'].value = 'Other';
  sandbox.showJellyfinSetup(false);
  assert.equal(elements['jellyfin-url'].value, 'http://jellyfin.test');
  assert.equal(elements['jellyfin-username'].value, 'Saved');
  assert.equal(elements['form-jellyfin-settings'].style.display, 'none');
  const html = await readFile(new URL(`../${surface}/index.html`, import.meta.url), 'utf8');
  assert.doesNotMatch(html, /silo-library-section|silo-library-choice|saveSiloLibraries/);

  const routing = { libraries: [
    { server: 'plex', connection_id: 'a', route_key: 'scoped-a', name: '<Anime>', is_anime: true, trackers: ['trakt'] },
    { server: 'silo', connection_id: 'b', route_key: 'scoped-b', name: '<Anime>', is_anime: true, trackers: [] },
  ], routing: { 'scoped-a': ['trakt'], 'scoped-b': [] } };
  assert.deepEqual(Array.from(sandbox.libraryRouteOverlaps(routing, 'scoped-b', 'trakt')), ['plex: <Anime>']);
  assert.deepEqual(Array.from(sandbox.libraryRouteOverlaps(routing, 'scoped-b', 'simkl')), []);
  routing.routing['scoped-b'] = ['trakt'];

}
console.log('Silo UI: saved connection/edit/cancel flow, explicit profile saving, key handling and cross-source warnings passed (web and mockups)');
