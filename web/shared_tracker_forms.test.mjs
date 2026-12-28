import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
const fn = source.slice(source.indexOf('function updateSharedTrackerForms('), source.indexOf('async function saveProfileOAuthMode('));
const elements = new Map();
for (const tracker of ['simkl', 'trakt']) for (const suffix of ['developer-help', 'dev-creds', 'redirect-group', 'shared-help']) elements.set(`${tracker}-${suffix}`, {style:{}});
const context = vm.createContext({window:{currentUser:{role:'member'},profileOAuthMode:'shared'},document:{getElementById:id=>elements.get(id)}});
vm.runInContext(fn, context);
for (const [role, mode, shared] of [['member','shared',true],['member','isolated',false],['admin','shared',false]]) {
  context.window.currentUser.role = role; context.window.profileOAuthMode = mode; context.updateSharedTrackerForms();
  for (const tracker of ['simkl','trakt']) {
    assert.equal(elements.get(`${tracker}-dev-creds`).style.display, shared ? 'none' : '');
    assert.equal(elements.get(`${tracker}-shared-help`).style.display, shared ? 'block' : 'none');
    assert.notEqual(elements.get(`${tracker}-redirect-group`).style.display, 'none');
  }
}
console.log('Simkl and Trakt shared forms respect role and OAuth mode');
