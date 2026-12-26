// Compact presentation shares the existing forms, permissions and API handlers.
(() => {
  // The Android host already reserves system-bar and keyboard insets outside the WebView.
  document.documentElement.toggleAttribute('data-native-insets', /\bDangoApp\/\d+(?:\.\d+)+(?:\s|$)/.test(navigator.userAgent));
  if ('serviceWorker' in navigator && !document.documentElement.hasAttribute('data-native-insets')) {
    window.addEventListener('load', () => navigator.serviceWorker.register('sw.js').catch(() => {}), { once: true });
  }
  const compact = matchMedia('(max-width: 1100px)');
  const selected = new Set();
  let selecting = false, batchBusy = false, activeEditor = null, returnFocus = null, tokenAnchor = null, currentRoute = '';
  const words = {
    es: ['Biblioteca','Actividad','Revisar','Ajustes','Seleccionar','Cancelar','Coincidencias por revisar','Revisar coincidencia','Aprobar selección','Seleccionar todas','Conexiones','Servidores y trackers','Acceso API','Apps, TV y dispositivos externos','Destinos','Dónde se actualiza tu progreso','Reglas','Progreso y coincidencias','Perfiles y acceso','Gestionar cuentas','Apariencia e idioma','Diagnóstico','Errores, mapeos y registros','Cerrar','Guardar','Buscar y filtrar','Filtros','Servidor','Tracker','Lectura','TV y vídeo','En cola'],
    en: ['Library','Activity','Review','Settings','Select','Cancel','Matches to review','Review match','Approve selection','Select all','Connections','Servers and trackers','API access','Apps, TV and external devices','Destinations','Where your progress is updated','Rules','Progress and matching','Profiles and access','Manage accounts','Appearance and language','Diagnostics','Errors, mappings and logs','Close','Save','Search and filter','Filters','Server','Tracker','Reading','TV and video','Queued'],
    ca: ['Biblioteca','Activitat','Revisar','Configuració','Seleccionar','Cancel·lar','Coincidències per revisar','Revisar coincidència','Aprovar selecció','Seleccionar totes','Connexions','Servidors i trackers','Accés API','Apps, TV i dispositius externs','Destinacions','On s’actualitza el progrés','Regles','Progrés i coincidències','Perfils i accés','Gestionar comptes','Aparença i idioma','Diagnòstic','Errors, mapes i registres','Tancar','Desar','Cercar i filtrar','Filtres','Servidor','Tracker','Lectura','TV i vídeo','En cua']
  };
  const l = i => (words[window.DangoI18n?.language] || words.en)[i];
  const esc = value => String(value ?? '').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
  const byId = id => document.getElementById(id);
  const text = (key, fallback) => typeof t === 'function' ? t(key, fallback) : fallback;
  function button(label, fn, className = 'btn btn-secondary') {
    const b = document.createElement('button'); b.type = 'button'; b.className = className; b.textContent = label; b.addEventListener('click', fn); return b;
  }
  function route(target, subtab) {
    closeEditor(); switchTab(subtab ? `settings/${subtab}` : target);
    window.scrollTo(0,0);
  }
  function navigate(target) {
    if (!byId('mobile-nav')) return;
    closeEditor();
    currentRoute = target;
    document.body.classList.toggle('mobile-hub-mode', target === 'settings');
    document.body.classList.remove('mobile-provider-detail');
    if(compact.matches){const title=byId('tab-'+target.split('/')[0])?.querySelector('.page-title');if(title&&target==='review')title.textContent=l(2);if(title&&target==='timeline')title.textContent=l(1);}
    const group = ['library','anime','shows','reading'].includes(target) ? 'library' : ['timeline','review'].includes(target) ? target : 'settings';
    document.querySelectorAll('#mobile-nav button').forEach(b => {
      b.toggleAttribute('aria-current', b.dataset.route === group);
      if (b.dataset.route === group) b.setAttribute('aria-current','page');
    });
    settingsPage();
  }
  function directory(container, entries) {
    container.replaceChildren();
    for (const [label, description, action] of entries) {
      const b = button('', action, 'mobile-menu-row');
      const text = document.createElement('span');
      const title = document.createElement('strong'); title.textContent = label;
      const desc = document.createElement('small'); desc.textContent = description;
      text.append(title,desc); const arrow = document.createElement('span'); arrow.textContent='›'; arrow.setAttribute('aria-hidden','true'); b.append(text,arrow); container.append(b);
    }
  }
  function createHub() {
    const hub = document.createElement('section'); hub.className = 'mobile-settings-home mobile-only';
    const h = document.createElement('h1'); h.textContent = l(3); hub.append(h);
    const menu = document.createElement('div'); hub.append(menu);
    const admin = window.currentUser?.role === 'admin';
    const entries = [
      [l(10),l(11),()=>route('connections')],
      [l(12),l(13),openAPI],
      [l(14),l(15),()=>route('sync')],
      [text('mobile_settings_progress','Progress and status'),l(17),()=>route('settings','sync-rules')],
      [text('settings_subtab_matching','Series and anime matching'),'',()=>route('settings','matching')],
      [text('settings_subtab_reading_matching','Reading and comics'),'',()=>route('settings','reading-matching')],
      ...(admin ? [
        [text('settings_subtab_triggers','Scans and updates'),'',()=>route('settings','triggers')],
        [l(18),l(19),()=>route('profiles')],
        [text('settings_subtab_system','System and security'),'',()=>route('settings','system')]
      ] : []),
      [l(20),'',()=>route('settings','theme')],
      ...(admin ? [[l(21),l(22),()=>openDiagnostics()]] : []),
      [text('settings_subtab_about','About'),'',()=>route('settings','about')]
    ];
    directory(menu,entries); byId('tab-settings').prepend(hub);
  }
  function settingsPage() {
    const pane = byId('tab-settings'); if (!pane) return;
    let header = byId('mobile-settings-header');
    if (!header) { header = document.createElement('header'); header.id='mobile-settings-header'; header.className='mobile-only'; pane.prepend(header); }
    const [,subtab] = currentRoute.split('/');
    const isDetail = currentRoute.startsWith('settings/');
    header.hidden = !isDetail;
    if (isDetail) {
      const original = pane.querySelector(`.settings-tab-btn[data-subtab="${CSS.escape(subtab)}"]`);
      const title = subtab === 'about' ? text('about_title','About Dango') : subtab === 'diagnostics' ? l(21) : original?.textContent.trim();
      const back = button('← '+l(3),()=>route('settings'),'mobile-settings-back');
      const heading = document.createElement('h1'); heading.textContent=title || l(3);
      header.replaceChildren(back,heading);
    }
  }
  function openDiagnostics() {
    route('settings','diagnostics');
  }
  function createConnections() {
    const menu = document.createElement('div'); menu.className='mobile-connection-directory mobile-only';
    const entries=[];
    for (const b of document.querySelectorAll('.conn-tab-btn,.tracker-tab-btn')) {
      const source = b.dataset.conntab; const tracker = b.dataset.trackertab;
      if (source === 'reading') continue;
      entries.push([b.textContent.trim(),source ? l(27) : l(28),()=>{
        route(source ? 'connections':'trackers');
        if (source) switchConnTab(source); else switchTrackerTab(tracker);
        document.body.classList.add('mobile-provider-detail');
      }]);
    }
    directory(menu,entries); byId('tab-connections').append(menu);
  }
  function openAPI() {
    let panel=byId('tab-api');
    if(!panel){panel=document.createElement('section');panel.id='tab-api';panel.className='tab-pane';panel.hidden=false;panel.style.display='none';document.querySelector('.app-content').append(panel);}
    const tokens=byId('user-api-tokens-section');
    if(tokens){if(!tokenAnchor){tokenAnchor=document.createComment('profile API tokens');tokens.before(tokenAnchor);}panel.replaceChildren();const h=document.createElement('h1');h.textContent=l(12);panel.append(h);
      const field=document.createElement('label');field.className='mobile-api-endpoint';field.textContent='Endpoint';const input=document.createElement('input');input.className='form-control';input.readOnly=true;input.value=location.origin+'/api/v1/scrobble';input.addEventListener('focus',()=>input.select());field.append(input);panel.append(field,tokens);tokens.style.display='block';}
    route('api');byId('page-current-title').textContent=l(12);loadUserAPITokens();
  }
  function closeEditor() {
    if (!activeEditor) return;
    const {row,anchor,layer,overflow} = activeEditor;
    activeEditor=null;
    if (anchor?.isConnected) anchor.replaceWith(row);
    layer.remove(); document.body.style.overflow=overflow;
    if (returnFocus?.isConnected) returnFocus.focus({preventScroll:true});
  }
  function editReview(id) {
    const row = [...byId('review-table-body').children].find(r=>r.querySelector(`[data-id="${CSS.escape(String(id))}"]`));
    if (!row) return;
    closeEditor(); returnFocus=document.activeElement;
    const anchor=document.createComment('mobile review editor'); row.replaceWith(anchor);
    const layer=document.createElement('div'); layer.className='mobile-sheet-layer';
    const dialog=document.createElement('section');dialog.className='mobile-sheet';dialog.setAttribute('role','dialog');dialog.setAttribute('aria-modal','true');dialog.setAttribute('aria-label',l(7));
    const grab=document.createElement('div');grab.className='mobile-sheet-grab';grab.setAttribute('aria-hidden','true');
    const head=document.createElement('header');const title=document.createElement('h2');title.textContent=l(7);head.append(title,button('×',closeEditor,'mobile-sheet-close'));head.lastChild.setAttribute('aria-label',l(23));
    const table=document.createElement('table');table.className='review-table';const body=document.createElement('tbody');body.append(row);table.append(body);dialog.append(grab,head,table);layer.append(dialog);
    activeEditor={row,anchor,layer,overflow:document.body.style.overflow};document.body.style.overflow='hidden';document.body.append(layer);
    layer.addEventListener('click',e=>{if(e.target===layer)closeEditor();});
    head.lastChild.focus();
  }
  function chooseReview(items) {
    if(items.length===1){editReview(items[0].id);return;}
    closeEditor();returnFocus=document.activeElement;
    const layer=document.createElement('div');layer.className='mobile-sheet-layer';
    const dialog=document.createElement('section');dialog.className='mobile-sheet';dialog.setAttribute('role','dialog');dialog.setAttribute('aria-modal','true');dialog.setAttribute('aria-label',l(14));
    const head=document.createElement('header');const h=document.createElement('h2');h.textContent=`${items.length} · ${l(14)}`;head.append(h,button('×',closeEditor,'mobile-sheet-close'));head.lastChild.setAttribute('aria-label',l(23));dialog.append(head);
    directory(dialog.appendChild(document.createElement('div')),items.map(item=>[item.target_provider,item.candidate_title||item.series_title,()=>{closeEditor();editReview(item.id);} ]));
    layer.append(dialog);activeEditor={row:null,anchor:null,layer,overflow:document.body.style.overflow};document.body.style.overflow='hidden';document.body.append(layer);head.lastChild.focus();
    layer.addEventListener('click',e=>{if(e.target===layer)closeEditor();});
  }
  function renderReviews() {
    const box=byId('mobile-review-list'); if(!box)return;
    const items=window.cachedReviewItems || [];
    const ids=new Set(items.map(x=>String(x.id)));for(const id of selected)if(!ids.has(id))selected.delete(id);
    const fragment=document.createDocumentFragment();
    const tools=document.createElement('div');tools.className='mobile-review-tools';
    const summary=document.createElement('span');summary.textContent=`${items.length} · ${l(6)}`;
    tools.append(summary,button(selecting?l(5):l(4),()=>{selecting=!selecting;selected.clear();renderReviews();}));fragment.append(tools);
    const groups=new Map();for(const item of items){const key=JSON.stringify([item.user_id,item.source_provider,item.source_id,item.series_title,item.season,item.episode]);if(!groups.has(key))groups.set(key,[]);groups.get(key).push(item);}
    for(const group of groups.values()){
      const item=group[0];
      const card=document.createElement('article');card.className='mobile-review-card';
      const head=document.createElement('div');head.className='mobile-review-work';
      if(selecting){const check=document.createElement('input');check.type='checkbox';check.checked=selected.has(String(item.id));check.setAttribute('aria-label',`${l(4)} ${item.series_title}`);
        const row=[...byId('review-table-body').children].find(r=>r.querySelector(`[data-id="${CSS.escape(String(item.id))}"]`));
        check.disabled=group.some(entry=>{const r=[...byId('review-table-body').children].find(r=>r.querySelector(`[data-id="${CSS.escape(String(entry.id))}"]`));return !r?.querySelector('.btn-approve-review:not(:disabled)')||!!r?.querySelector('.btn-accept-episode-suggestion');});
        check.addEventListener('change',()=>{for(const entry of group){check.checked?selected.add(String(entry.id)):selected.delete(String(entry.id));}updateBatch();});head.append(check);}
      const copy=document.createElement('div');copy.innerHTML=`<h2>${esc(item.series_title)}</h2><p>${esc(item.season ? `T${item.season} · `:'')}${esc(item.episode ?? '')}</p>`;head.append(copy);card.append(head);
      const target=document.createElement('p');target.className='mobile-review-target';target.textContent=`${group.length} · ${l(14)}`;card.append(target,button(l(7),()=>chooseReview(group),'btn btn-secondary mobile-wide'));fragment.append(card);
    }
    box.replaceChildren(fragment);updateBatch();
    byId('mobile-review-count').textContent=items.length?String(items.length):'';
  }
  function updateBatch(){const bar=byId('mobile-review-batch');bar.hidden=!selecting;bar.replaceChildren(document.createTextNode(String(selected.size)),button(l(8),approveSelected,'btn btn-primary'));bar.lastChild.disabled=!selected.size||batchBusy;}
  function summarizeTimeline(){
    for(const card of document.querySelectorAll('#timeline-stream .timeline-card')){
      card.querySelector('.mobile-sync-summary')?.remove();
      const details=card.querySelector('[onclick*="inspectTimelinePayload"]');
      const idText=details?.getAttribute('onclick')?.match(/inspectTimelinePayload\('([^']+)'\)/)?.[1];
      const ids=new Set((idText||'').split(','));
      const events=typeof cachedEvents!=='undefined'?cachedEvents.filter(e=>ids.has(String(e.id))):[];
      const names=new Set(events.map(e=>e.tracker).filter(Boolean));if(!names.size)continue;
      const done=new Set(events.filter(e=>e.status==='completed').map(e=>e.tracker));
      const summary=document.createElement('p');summary.className='mobile-sync-summary mobile-only';
      summary.textContent=`${names.size} · ${l(14)}${done.size&&done.size<names.size?` · ${done.size}/${names.size}`:''}`;
      const time=card.querySelector('.timeline-time');if(time)summary.append(document.createTextNode(' · '+time.textContent));
      card.querySelector('.timeline-badges-row')?.before(summary);
    }
  }
  async function approveSelected(){
    if(batchBusy||!selected.size)return;
    if(!await showConfirmModal({title:l(8),message:`${l(8)} (${selected.size})`,confirmText:l(8)}))return;
    batchBusy=true;updateBatch();
    try {for(const id of [...selected]){await approveReview(id,false);if(!(window.cachedReviewItems||[]).some(x=>String(x.id)===id))selected.delete(id);}}
    finally{batchBusy=false;if(!selected.size)selecting=false;renderReviews();}
  }
  function refresh(){
    if(!byId('mobile-nav'))return;
    byId('mobile-nav').querySelectorAll('button > span').forEach((span,i)=>span.textContent=l(i));
    document.querySelector('.mobile-settings-home')?.remove();createHub();
    settingsPage();
    const summary=document.querySelector('.mobile-library-filters > summary');if(summary)summary.textContent=l(26);
    if(compact.matches){const reviewTitle=document.querySelector('#tab-review .page-title');if(reviewTitle)reviewTitle.textContent=l(2);}
    renderReviews();
  }
  window.DangoMobile={navigate,refresh,renderReviews,settingsRendered:settingsPage};
  document.addEventListener('DOMContentLoaded',()=>{
    const nav=document.createElement('nav');nav.id='mobile-nav';nav.className='mobile-only';nav.setAttribute('aria-label','Dango');
    ['library','timeline','review','settings'].forEach((target,i)=>{
      const original=document.querySelector(`.nav-link[data-tab="${target}"] svg`);
      const b=button('',()=>route(target));b.dataset.route=target;if(original)b.append(original.cloneNode(true));const label=document.createElement('span');label.textContent=l(i);b.append(label);
      if(target==='review'){const badge=document.createElement('small');badge.id='mobile-review-count';b.append(badge);}nav.append(b);
    });document.body.append(nav);
    const list=document.createElement('div');list.id='mobile-review-list';list.className='mobile-only';byId('tab-review').append(list);
    const batch=document.createElement('div');batch.id='mobile-review-batch';batch.hidden=true;batch.className='mobile-only';byId('tab-review').append(batch);
    new MutationObserver(()=>queueMicrotask(renderReviews)).observe(byId('review-table-body'),{childList:true});
    new MutationObserver(summarizeTimeline).observe(byId('timeline-stream'),{childList:true});
    const diagnostics=document.createElement('section');diagnostics.id='subtab-diagnostics';diagnostics.className='settings-subpane';diagnostics.style.display='none';
    directory(diagnostics,[['DLQ','',()=>route('dlq')],['Overrides','',()=>route('overrides')],[text('nav_logs','Logs'),'',()=>route('logs')]]);byId('tab-settings').append(diagnostics);
    createHub();createConnections();navigate(location.hash.slice(1)||'library');
    const api=document.createElement('section');api.id='tab-api';api.className='tab-pane';api.style.display='none';document.querySelector('.app-content').append(api);
    if(location.hash==='#api')openAPI();
    window.addEventListener('hashchange',()=>{
      const target=location.hash.slice(1)||'library';
      if (target !== currentRoute) switchTab(target);
    });
    const logo=document.querySelector('.sidebar-brand .dango-logo-svg').cloneNode(true);
    logo.classList.add('mobile-brand-logo','mobile-only');logo.setAttribute('width','32');logo.setAttribute('height','32');logo.setAttribute('role','img');logo.setAttribute('aria-label','Dango');document.querySelector('.topbar-left').append(logo);
    const payloadTabs={es:['Evento','Origen'],ca:['Esdeveniment','Origen'],en:['Event','Source']};
    const labelPayload=()=>{const labels=payloadTabs[window.DangoI18n?.language]||payloadTabs.en;byId('tab-btn-parsed').textContent=labels[0];byId('tab-btn-raw').textContent=labels[1];};
    if(compact.matches)labelPayload();
    const trackerTabs=byId('modal-payload-trackers');
    const trackerObserver=new MutationObserver(()=>{
      trackerObserver.disconnect();trackerTabs.querySelector('.mobile-payload-select')?.remove();
      const pills=[...trackerTabs.querySelectorAll('.tracker-tab-pill')];
      if(pills.length){const label=document.createElement('label');label.className='mobile-payload-select mobile-only';label.textContent=l(14);const select=document.createElement('select');select.className='form-control';pills.forEach((pill,i)=>{const option=document.createElement('option');option.value=String(i);option.textContent=pill.textContent.trim();option.selected=pill.classList.contains('active');select.append(option);});select.addEventListener('change',()=>pills[Number(select.value)]?.click());label.append(select);trackerTabs.append(label);}
      trackerObserver.observe(trackerTabs,{childList:true});
    });trackerObserver.observe(trackerTabs,{childList:true});
    const filters=document.querySelector('#tab-library .library-toolbar');if(filters){const wrap=document.createElement('details');wrap.open=!compact.matches;wrap.className='mobile-library-filters';const summary=document.createElement('summary');summary.textContent=l(25);filters.before(wrap);wrap.append(summary,filters);}
    const search=byId('library-search-input')?.parentElement, searchAnchor=document.createComment('library search');
    if(search){search.before(searchAnchor);search.classList.add('mobile-library-search');}
    const moveSearch=()=>{if(!search)return;if(compact.matches)document.querySelector('.mobile-library-filters')?.before(search);else if(searchAnchor.isConnected)searchAnchor.after(search);};moveSearch();
    const types=document.querySelector('#tab-library .lib-type-btn')?.closest('.pill-group'),typeAnchor=document.createComment('library media type');
    if(types)types.before(typeAnchor);
    const moveTypes=()=>{if(!types)return;const wrap=document.querySelector('.mobile-library-filters');if(compact.matches&&wrap)wrap.querySelector('summary').after(types);else if(typeAnchor.isConnected)typeAnchor.after(types);};moveTypes();
    const filterSummary=()=>{const summary=document.querySelector('.mobile-library-filters > summary');if(!summary)return;const type=document.querySelector('.lib-type-btn.active');const status=document.querySelector('.lib-status-btn.active');summary.textContent=[l(26),type?.textContent.trim(),status?.dataset.status!=='ALL'?status?.textContent.trim():''].filter(Boolean).join(' · ');};
    document.addEventListener('click',e=>{if(e.target.closest('.lib-type-btn,.lib-status-btn'))requestAnimationFrame(filterSummary);});
    new MutationObserver(filterSummary).observe(byId('library-view-title'),{childList:true});filterSummary();
    document.addEventListener('keydown',e=>{
      if(!activeEditor)return;
      if(e.key==='Escape'){e.preventDefault();closeEditor();return;}
      if(e.key==='Tab'){const controls=[...activeEditor.layer.querySelectorAll('button,input,select,textarea,a[href],summary')].filter(el=>!el.disabled&&el.getClientRects().length);const first=controls[0],last=controls.at(-1);if(e.shiftKey&&document.activeElement===first){e.preventDefault();last?.focus();}else if(!e.shiftKey&&document.activeElement===last){e.preventDefault();first?.focus();}}
    });
    compact.addEventListener('change',()=>{closeEditor();moveSearch();moveTypes();const f=document.querySelector('.mobile-library-filters');if(f)f.open=!compact.matches;if(!compact.matches&&tokenAnchor?.isConnected){tokenAnchor.after(byId('user-api-tokens-section'));if(location.hash==='#api')route('settings');}navigate(location.hash.slice(1)||'library');});
    new MutationObserver(refresh).observe(document.documentElement,{attributes:true,attributeFilter:['lang']});
    new MutationObserver(()=>{if(compact.matches)labelPayload();}).observe(document.documentElement,{attributes:true,attributeFilter:['lang']});
    window.DangoBoot?.done('mobile');
  });
})();
