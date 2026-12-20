import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';

const root=process.cwd();
const user={id:'preview-user',username:'demo',role:'admin',enabled:true};
const loginScript=fs.readFileSync(path.join(root,'web/login.js'),'utf8');
const hostScript=fs.readFileSync(path.join(root,'android/app/src/main/assets/host.js'),'utf8');
let posts=0, settingsRequests=0;
const server=http.createServer((request,response)=>{
  const url=new URL(request.url,'http://localhost');
  const json=(data,status=200)=>{response.writeHead(status,{'Content-Type':'application/json'});response.end(JSON.stringify(data));};
  if(url.pathname==='/api/v1/auth/login'){
    posts++;
    request.resume();
    setTimeout(()=>{response.setHeader('Set-Cookie','preview-session=active; HttpOnly; SameSite=Lax; Path=/');json({status:'ok',user});},300);
    return;
  }
  if(url.pathname==='/api/v1/auth/me')return json({current_user:user},request.headers.cookie?.includes('preview-session=active')?200:401);
  if(url.pathname==='/api/v1/integrations'){settingsRequests++;return;}
  if(url.pathname==='/api/v1/status')return json({current_user:user,plex_configured:false,jellyfin_configured:false,sync_paused:false});
  if(url.pathname==='/api/v1/config')return json({sync:{}});
  if(url.pathname==='/api/v1/library')return json({items:[{id:'preview-media',title:'Frieren: Beyond Journey’s End',media_type:'anime',status:'current',progress:12,total_episodes:28}],total_pages:1,total:1});
  if(url.pathname.startsWith('/api/v1/poster/')){response.setHeader('Content-Type','image/svg+xml');return response.end(fs.readFileSync(path.join(root,'web/dango.svg')));}
  if(url.pathname.startsWith('/api/'))return json([]);
  const filename=path.resolve(root,'web','.'+(url.pathname==='/'?'/index.html':url.pathname));
  if(!filename.startsWith(path.join(root,'web')+path.sep)||!fs.existsSync(filename)){response.writeHead(404);return response.end();}
  let contents=fs.readFileSync(filename);
  if(url.pathname==='/login.html')contents=Buffer.from(contents.toString().replace('<script src="login.js?v=1"></script>','<script>window.legacyLoginCalls=0;document.getElementById("form-login").addEventListener("submit",event=>{event.preventDefault();window.legacyLoginCalls++});</script>'));
  if(url.pathname==='/app.js')contents=Buffer.from(contents.toString().replace('void Promise.allSettled([loadDashboardData(), loadSettings()]);','await Promise.allSettled([loadDashboardData(), loadSettings()]);'));
  const mime={'.html':'text/html','.js':'application/javascript','.css':'text/css','.json':'application/json','.svg':'image/svg+xml'};
  response.setHeader('Content-Type',mime[path.extname(filename)]||'application/octet-stream');response.end(contents);
});
const delay=milliseconds=>new Promise(resolve=>setTimeout(resolve,milliseconds));
let chrome,ws;
try{
  await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));
  const origin=`http://127.0.0.1:${server.address().port}`;
  const profile=fs.mkdtempSync(path.join(os.tmpdir(),'dango-login-check-'));
  chrome=spawn(process.env.CHROME_PATH||'C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe',['--headless=new','--remote-debugging-port=0',`--user-data-dir=${profile}`,'--no-first-run','--disable-extensions','about:blank'],{stdio:'ignore',windowsHide:true});
  const portFile=path.join(profile,'DevToolsActivePort');
  for(let i=0;i<100&&!fs.existsSync(portFile);i++)await delay(50);
  assert.ok(fs.existsSync(portFile),'Chrome starts');
  const port=fs.readFileSync(portFile,'utf8').split('\n')[0];
  const tabs=await(await fetch(`http://127.0.0.1:${port}/json`)).json();
  ws=new WebSocket(tabs.find(tab=>tab.type==='page').webSocketDebuggerUrl);
  await new Promise((resolve,reject)=>{ws.onopen=resolve;ws.onerror=reject;});
  let sequence=0;
  const requests=new Map();
  ws.onmessage=event=>{const message=JSON.parse(event.data);const pending=requests.get(message.id);if(pending){requests.delete(message.id);message.error?pending.reject(Error(message.error.message)):pending.resolve(message.result);}};
  const cdp=(method,params={})=>new Promise((resolve,reject)=>{const id=++sequence;requests.set(id,{resolve,reject});ws.send(JSON.stringify({id,method,params}));});
  const evaluate=async expression=>{const result=await cdp('Runtime.evaluate',{expression,returnByValue:true,awaitPromise:true});if(result.exceptionDetails)throw Error(result.exceptionDetails.exception?.description||result.exceptionDetails.text);return result.result?.value;};
  const until=async expression=>{for(let i=0;i<100;i++){if(await evaluate(expression))return;await delay(50);}throw Error('Timed out: '+expression);};
  await cdp('Page.enable');await cdp('Runtime.enable');
  await cdp('Emulation.setDeviceMetricsOverride',{width:390,height:844,deviceScaleFactor:1,mobile:true});
  await cdp('Page.navigate',{url:origin+'/login.html'});
  await until('document.readyState==="complete" && !!document.getElementById("form-login")');
  await evaluate(loginScript+'\n'+hostScript);
  await evaluate('document.getElementById("username").value="demo";document.getElementById("password").value="preview-password";document.getElementById("form-login").requestSubmit();document.getElementById("form-login").requestSubmit();document.getElementById("form-login").requestSubmit();');
  assert.equal(await evaluate('document.getElementById("btn-submit").disabled'),true);
  assert.equal(await evaluate('document.querySelector("#btn-submit span").textContent'),'Signing in…');
  assert.equal(await evaluate('window.legacyLoginCalls'),0,'Host handler suppresses the older submit listener');
  await until('location.pathname==="/" && !!window.currentUser && !!document.querySelector(".media-card")');
  assert.equal(posts,1,'Repeated taps send only one POST');
  assert.ok(settingsRequests>0,'Legacy settings request is deliberately stalled');
  assert.equal(await evaluate('document.documentElement.classList.contains("dango-booting")'),true,'Legacy server keeps the splash while settings are stalled');
  await evaluate(loginScript+'\n'+hostScript);
  await until('!document.documentElement.classList.contains("dango-booting")');
  await evaluate('switchTab("settings")');
  await until('!!document.querySelector(".mobile-settings-home #dango-app-options")');
  assert.equal(await evaluate('document.getElementById("dango-app-options").getAttribute("href")'),'dango-app://options');
  assert.equal(await evaluate('document.documentElement.scrollWidth>innerWidth'),false);
  console.log('PASS: one login POST, immediate feedback, saved session cookie, legacy handler replacement, startup with stalled settings and app options inside Settings.');
}finally{ws?.close();chrome?.kill();server.closeAllConnections();server.close();}
