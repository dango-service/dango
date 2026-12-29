import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';
import vm from 'node:vm';

for (const surface of ['web']) {
  const source = await loadAppSource(surface);
  const html = await readFile(new URL(`../${surface}/index.html`, import.meta.url), 'utf8');
  assert.doesNotMatch(html, /routing-library-filter|changeRoutingLibrary/);
  const routing = source.slice(source.indexOf('function renderSyncRoutingMatrix('), source.indexOf('async function saveProfileOAuthMode('));
  const elements = Object.fromEntries(['sync-routing-matrix','routing-connection-filter','routing-warn-overlap','modal-confirm-option'].map(id => [id,{innerHTML:'',value:'',checked:false}]));
  const calls = [], prompts = [];
  let decision = false, success = true;
  const data = {connected_trackers:['trakt'], warn_source_overlap:true, libraries:[
    {server:'plex',connection_id:'a',server_url:'http://plex-a',id:'1',route_key:'pa',name:'Anime',type:'series',is_anime:true},
    {server:'plex',connection_id:'a',id:'2',route_key:'pa2',name:'Other',type:'series',is_anime:true},
    {server:'plex',connection_id:'b',server_url:'http://plex-b',id:'1',route_key:'pb',name:'Anime',type:'series',is_anime:true},
    {server:'silo',connection_id:'c',id:'1',route_key:'sc',name:'Anime',type:'series',is_anime:true},
  ],routing:{pa:['trakt'],pa2:[],pb:[],sc:[]}};
  const context = vm.createContext({
    window:{syncRoutingData:data},
    document:{getElementById:id=>elements[id] || null, querySelector:()=>null},
    CSS:{escape:v=>v}, Icons:{silo:'<img src="/assets/silo-server.svg" alt="">'},
    MANGA_READING_ROUTING_KEY:'__manga_reading__',
    escapeHtml:v=>String(v).replaceAll('&','&amp;').replaceAll('"','&quot;').replaceAll('<','&lt;'),
    getProviderDisplayName:id=>id,
    t:(_key,fallback)=>fallback, showToast(){}, console:{error(){}},
    fetch:async (_url,options)=>{calls.push(JSON.parse(options.body));return {ok:success,status:500};},
    showConfirmModal:async options=>{prompts.push(options);elements['modal-confirm-option'].checked=true;return decision;},
  });
  vm.runInContext(routing, context);
  context.renderSyncRoutingMatrix();
  assert.match(elements['sync-routing-matrix'].innerHTML,/data-lib="pa"/);
  assert.match(elements['sync-routing-matrix'].innerHTML,/data-lib="pa2"/);
  assert.doesNotMatch(elements['sync-routing-matrix'].innerHTML,/data-lib="pb"|data-lib="sc"|role="note"/);
  assert.equal((elements['sync-routing-matrix'].innerHTML.match(/class="sync-routing-row"/g)||[]).length,2);
  assert.match(elements['routing-connection-filter'].innerHTML,/http:\/\/plex-a/);
  assert.match(elements['routing-connection-filter'].innerHTML,/http:\/\/plex-b/);
  assert.doesNotMatch(elements['routing-connection-filter'].innerHTML,/>All/);
  context.changeRoutingConnection('silo:c');
  assert.match(elements['sync-routing-matrix'].innerHTML,/assets\/silo-server.svg/);
  assert.equal((elements['sync-routing-matrix'].innerHTML.match(/class="sync-routing-row"/g)||[]).length,1);
  await context.toggleRoutingTracker('sc','trakt');
  assert.equal(calls.length,0,'cancel must not save the checkbox preference');
  assert.equal(data.warn_source_overlap,true);
  decision=true;
  await context.toggleRoutingTracker('sc','trakt');
  assert.equal(prompts[1].checkboxLabel,"Don't ask again");
  assert.equal(calls[0].warn_source_overlap,false);
  assert.deepEqual(Object.keys(calls[0].route_updates),['sc'],'saving a route must leave other connections untouched');
  assert.equal(data.warn_source_overlap,false);
  await context.toggleRoutingTracker('sc','trakt');
  await context.toggleRoutingTracker('sc','trakt');
  assert.equal(prompts.length,2,'saved preference must suppress later confirmations');
  await context.saveRoutingOverlapWarning(true,elements['routing-warn-overlap']);
  assert.deepEqual(calls.at(-1),{warn_source_overlap:true},'reenabling warnings must not replace any routing map');
  data.routing.sc=[];
  success=false;
  await context.toggleRoutingTracker('sc','trakt');
  assert.equal(data.warn_source_overlap,true,'failed save must not remember suppression');
  assert.equal(data.routing.sc.length,0,'failed save must restore the selected route');

  const modalElements = Object.fromEntries(['modal-confirm-dialog','modal-confirm-title','modal-confirm-message','modal-confirm-btn-ok','modal-confirm-btn-cancel','modal-confirm-option-row','modal-confirm-option','modal-confirm-option-label'].map(id=>[id,{style:{},checked:false}]));
  const modalContext=vm.createContext({document:{getElementById:id=>modalElements[id]||null}});
  vm.runInContext(source.slice(source.indexOf('let confirmModalResolver ='),source.indexOf('function initNavigation(')),modalContext);
  const pending=modalContext.showConfirmModal({checkboxLabel:"Don't ask again"});
  assert.equal(modalElements['modal-confirm-option-row'].style.display,'flex');
  modalElements['modal-confirm-option'].checked=true;
  modalContext.closeConfirmModal(false);
  assert.equal(await pending,false);
  const unrelated=modalContext.showConfirmModal({title:'Unrelated confirmation'});
  assert.equal(modalElements['modal-confirm-option-row'].style.display,'none');
  assert.equal(modalElements['modal-confirm-option'].checked,false,'unrelated dialogs must not inherit the choice');
  modalContext.closeConfirmModal(true);
  assert.equal(await unrelated,true);

  const directSection = { hidden: false };
  const apiElements = Object.fromEntries(['sync-routing-matrix','routing-connection-filter','routing-warn-overlap','modal-confirm-option','sync-routing-reading'].map(id => [id,{innerHTML:'',value:'',checked:false}]));
  apiElements['sync-routing-direct-video'] = { innerHTML:'', closest: () => directSection };
  const apiCalls = [];
  const apiData = {
    connected_trackers:['anilist','trakt'],
    direct_video_trackers:{__api_anime__:['anilist','trakt'],__api_video__:['trakt']},
    api_tokens:[{name:'KOReader',token_prefix:'dango_tok_123',token_hash:'tok_koreader_hash'}],
    warn_source_overlap:true,
    libraries:[{server:'silo',connection_id:'c',id:'1',route_key:'sc',name:'Anime',type:'series',is_anime:true}],
    routing:{sc:['trakt'],__api_anime__:['trakt'],__api_video__:['trakt'],__manga_reading__:['anilist']},
  };
  const apiContext = vm.createContext({
    window:{syncRoutingData:apiData},
    document:{getElementById:id=>apiElements[id] || null, querySelector:()=>null},
    CSS:{escape:v=>v}, Icons:{silo:'<img src="/assets/silo-server.svg" alt="">'},
    MANGA_READING_ROUTING_KEY:'__manga_reading__',
    escapeHtml:v=>String(v).replaceAll('&','&amp;').replaceAll('"','&quot;').replaceAll('<','&lt;'),
    getProviderDisplayName:id=>id,
    t:(_key,fallback)=>fallback, showToast(){}, console:{error(){}},
    fetch:async (_url, options)=>{apiCalls.push(JSON.parse(options.body)); return {ok:true,status:200};},
    showConfirmModal:async ()=>true,
  });
  vm.runInContext(routing, apiContext);
  apiContext.renderSyncRoutingMatrix();
  assert.equal(directSection.hidden, true, 'duplicate Dango API section must stay hidden across connections');
  assert.match(apiElements['routing-connection-filter'].innerHTML,/value="api:tok_koreader_hash"/);
  assert.match(apiElements['routing-connection-filter'].innerHTML,/API · KOReader/);
  apiContext.changeRoutingConnection('api:tok_koreader_hash');
  assert.match(apiElements['sync-routing-matrix'].innerHTML,/class="api-scope-controls"/);
  assert.match(apiElements['sync-routing-matrix'].innerHTML,/data-lib="api:tok_koreader_hash:anime"/);
  assert.match(apiElements['sync-routing-matrix'].innerHTML,/data-lib="api:tok_koreader_hash:video"/);
  assert.match(apiElements['sync-routing-matrix'].innerHTML,/data-lib="api:tok_koreader_hash:reading"/);
  assert.doesNotMatch(apiElements['sync-routing-matrix'].innerHTML,/routing-empty-slot/);
  assert.deepEqual(Array.from(apiContext.libraryRouteOverlaps(apiData, 'api:tok_koreader_hash:anime', 'trakt')), ['silo: Anime']);
  assert.deepEqual(Array.from(apiContext.libraryRouteOverlaps(apiData, 'sc', 'trakt')), ['API · KOReader: Anime']);
  await apiContext.toggleApiTokenScope('tok_koreader_hash', 'reading', false, { disabled: false });
  assert.deepEqual(apiCalls.at(-1), { api_token_scopes: { tok_koreader_hash: { reading: false } } });
  assert.doesNotMatch(apiElements['sync-routing-matrix'].innerHTML,/data-lib="api:tok_koreader_hash:reading"/);
  assert.match(apiElements['routing-connection-filter'].innerHTML,/value="api:tok_koreader_hash"/);
}
console.log('Routing: connection filter displaying all its libraries, optional confirmations, failure rollback and modal reset passed');
