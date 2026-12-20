import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

for (const relative of ['./app.js']) {
  const source=fs.readFileSync(new URL(relative,import.meta.url),'utf8');
  new vm.Script(source);
  const functions=source.slice(source.indexOf('function routingConnectionKey('),source.indexOf('async function saveRoutingOverlapWarning('));
  const panel={hidden:true,innerHTML:''}, select={};
  const data={
    libraries:[{server:'plex',connection_id:'p',name:'Plex only'}],
    connections:[{id:'p',server:'plex',server_url:'http://plex',watchlist_supported:true,watchlist:{connection_id:'p',enabled:true,anime_only:true,trackers:['anilist'],revision:1,binding_id:'p'}},
      {id:'s',server:'silo',server_url:'http://silo',watchlist_supported:true,watchlist:{connection_id:'s',enabled:false,anime_only:false,trackers:[],revision:0,binding_id:'s'}}],
    connected_trackers:['anilist'],watchlist_trackers:['anilist','myanimelist','simkl']
  };
  const requests=[],toasts=[];
  const context=vm.createContext({
    window:{syncRoutingData:data,syncRoutingSelection:{connection:'silo:s'}},
    document:{getElementById:id=>id==='routing-watchlist-panel'?panel:id==='routing-connection-filter'?select:null},
    t:(key,fallback,params={})=>Object.entries(params).reduce((s,[name,value])=>s.replaceAll(`{${name}}`,String(value)),fallback),
    escapeHtml:value=>String(value??'').replaceAll('&','&amp;').replaceAll('<','&lt;').replaceAll('"','&quot;'),
    getProviderDisplayName:id=>id,showToast:(...args)=>toasts.push(args),
    renderSyncRoutingMatrix:()=>vm.runInContext('selectedRoutingLibraries(window.syncRoutingData);renderWatchlistRouting()',context),
    loadSyncRouting:async()=>vm.runInContext('renderWatchlistRouting()',context),
    fetch:async(url,options)=>{
      requests.push({url,options});
      if(url==='/api/v1/sync/routing'){
        const body=JSON.parse(options.body);assert.deepEqual(Object.keys(body),['watchlist']);
        const connection=data.connections.find(c=>c.id===body.watchlist.connection_id);
        connection.watchlist={...body.watchlist,revision:connection.watchlist.revision+1};
      }
      return {ok:true,json:async()=>({local_created:1,tasks_queued:0,has_more:false})};
    }
  });
  vm.runInContext(functions,context);
  assert.equal(vm.runInContext('selectedRoutingLibraries(window.syncRoutingData).length',context),0);
  vm.runInContext('renderWatchlistRouting()',context);
  assert.equal(panel.hidden,false,'watchlist must be available without playback libraries');
  assert.match(select.innerHTML,/silo:s/);
  assert.match(panel.innerHTML,/Import now/);
  vm.runInContext("setWatchlistDraft('enabled',true)",context);
  assert.match(panel.innerHTML,/Save changes before importing/);
  assert.match(panel.innerHTML,/disabled[^>]*onclick="importConnectionWatchlist/);
  const button={disabled:false};context.button=button;
  await vm.runInContext('saveWatchlistRouting(button)',context);
  assert.equal(data.connections[1].watchlist.enabled,true);
  assert.deepEqual(data.connections[1].watchlist.trackers,[],'enabling must not select destinations implicitly');
  await vm.runInContext('importConnectionWatchlist(button)',context);
  assert.equal(requests.at(-1).url,'/api/v1/sync/watchlist?connection_id=s');
  vm.runInContext("changeRoutingConnection('plex:p')",context);
  assert.equal(vm.runInContext('currentWatchlistConnection().id',context),'p');
  assert.equal(vm.runInContext('selectedRoutingLibraries(window.syncRoutingData)[0].name',context),'Plex only');
  assert.equal(vm.runInContext("window.watchlistRoutingDrafts.p.anime_only",context),true);
  assert.equal(toasts.some(([,kind])=>kind==='error'),false);
}

const source=fs.readFileSync(new URL('./app.js',import.meta.url),'utf8');
const start=source.indexOf("if (reviewScope.kind === 'watchlist_import')");
const branch=source.slice(start,source.indexOf('const suggestion = suggestionFor(item);',start));
const row={},scope=vm.createContext({
  reviewScope:{kind:'watchlist_import',reason:'<untrusted title>'},tr:row,
  item:{id:'review',username:'viewer',series_title:'Pending <title>',status:'pending'},
  tbody:{appendChild:()=>{}},t:(_,fallback)=>fallback,
  escapeHtml:value=>String(value??'').replaceAll('<','&lt;').replaceAll('>','&gt;')
});
vm.runInContext(`(function(){${branch}})()`,scope);
assert.match(row.innerHTML,/Catalog ID or Dango entry ID/);
assert.match(row.innerHTML,/Pending &lt;title&gt;/);
assert.doesNotMatch(row.innerHTML,/source-range-input|target-range-input|target-season-input|S00E0/);
console.log('Watchlist routing: explicit save, local-only, source isolation and planning review passed');
