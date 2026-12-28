import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
const scope = source.slice(source.indexOf('function overrideScope('), source.indexOf('function overrideRange('));
const grouping = source.slice(source.indexOf('function groupOverrideRules('), source.indexOf('async function loadOverrides('));
const context = vm.createContext({});
vm.runInContext(scope + grouping, context);
const base = { user_id: 'a', source_provider: 'tvdb', source_id: '123', source_scope: '{"identity_only":true,"source_season":1}', target_provider: 'trakt', target_id: '42', target_range: '1-' };
const result = context.groupOverrideRules([base, { ...base }, { ...base, target_id: '43' }, { ...base, user_id: 'b' }, { ...base, source_scope: '{}' }]);
assert.deepEqual(Array.from(result, group => group.length), [2, 1, 1, 1]);
console.log('Catalog grouping keeps different destinations, profiles and manual rules separate');
