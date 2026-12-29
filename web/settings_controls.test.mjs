import { loadAppSourceSync } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

for (const folder of ['web']) {
  const source=loadAppSourceSync(folder);
  const html=fs.readFileSync(new URL(`../${folder}/index.html`,import.meta.url),'utf8');
  new vm.Script(source);
  for (const id of ['rule-allow-rollback','rule-mirror-series-in-anime','rule-strict-matching','routing-watchlist-panel','modal-import-config']) {
    assert.ok(!html.includes(`id="${id}"`),`${folder}: obsolete or misleading control ${id}`);
  }
  assert.ok(html.includes('id="rule-watchlist-sync"'));
  assert.ok(html.includes('id="rule-update-dates-rewatch"') && !html.includes('id="rule-update-dates-rewatch" checked'), `${folder}: rewatch date update must default unchecked`);
  assert.ok(html.includes('id="rule-update-dates-reread"') && !html.includes('id="rule-update-dates-reread" checked'), `${folder}: reread date update must default unchecked`);
  assert.doesNotMatch(source,/Configuration format verified|Configuration verified/);
  const save=source.slice(source.indexOf('async function saveSyncRules()'),source.indexOf('async function loadSyncRouting('));
  let payload,loaded=0;
  const context=vm.createContext({
    window:{currentUser:{role:'admin'}},
    document:{getElementById:id=>id==='rule-watchlist-sync'?{checked:true}:id.startsWith('rule-')||id.startsWith('scan-')?{checked:false,value:''}:null},
    fetch:async(url,options)=>{assert.equal(url,'/api/v1/integrations/sync-options');payload=JSON.parse(options.body);return {ok:true};},
    parseResponse:async()=>({}),localStorage:{setItem:()=>{}},showToast:()=>{},
    t:(_,fallback)=>fallback,loadSettings:()=>{loaded++;},groupTimelineMultiTrackers:false
  });
  vm.runInContext(save,context);
  await vm.runInContext('saveSyncRules()',context);
  assert.equal(loaded,1);
  assert.equal(payload.watchlist_sync,true);
  assert.equal(payload.rule_update_dates_on_rewatch,false);
  assert.equal(payload.rule_update_dates_on_reread,false);
  assert.equal(payload.rule_progress,false);
  assert.equal(payload.rule_status,false);
  assert.deepEqual(payload.scan_modes,[],'all disabled scan modes must stay disabled');
  for (const key of ['allow_rollback','mirror_series_in_anime','strict_matching','home_user','log_level']) assert.ok(!(key in payload));
  context.window.currentUser.role='member';
  await vm.runInContext('saveSyncRules()',context);
  assert.ok(!('dry_run' in payload),'members must not overwrite global simulation mode');
}
console.log('Settings: one inherited watchlist switch, real field controls, disabled scan modes and retired placeholders passed');
