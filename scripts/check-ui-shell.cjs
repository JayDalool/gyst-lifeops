// No dependencies or build step. Run: node scripts/check-ui-shell.cjs
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const worker = fs.readFileSync('web/static/service-worker.js', 'utf8');
async function workerChecks() {
  const handlers = {}, cached = new Map(), removed = [];
  const fetchArgs = [];
  let online = true, networkResponse = () => new Response('network', {headers: {'Content-Type':'text/css','Cache-Control':'private, max-age=31536000, immutable'}});
  const installed = [];
  const context = {
    URL, Response, Promise,
    self: {location:{origin:'https://gyst.test'}, addEventListener:(type,fn)=>handlers[type]=fn, skipWaiting:async()=>{}, clients:{claim:async()=>{}}},
    caches: {
      keys:async()=>['lifeops-shell-v29-ui-0','unrelated-cache'],
      delete:async key=>removed.push(key),
      open:async()=>({addAll:async paths=>{for (const path of paths) {assert(path.startsWith('/static/'));assert(!path.includes('three.'));assert(!path.includes('galaxy.js'));}},put:async(req,res)=>{if(typeof req==='string')installed.push(req);else cached.set(req.url,await res.text());}}),
      match:async req=>cached.has(req.url)?new Response(cached.get(req.url)):undefined
    },
    fetch:async(...args)=>{fetchArgs.push(args);if (!online) throw Error('offline');const r=networkResponse();Object.defineProperty(r,'type',{value:'basic'});return r;}
  };
  vm.runInNewContext(worker, context);
  await new Promise((resolve,reject)=>handlers.install({waitUntil:p=>p.then(resolve,reject)}));
  await new Promise((resolve,reject)=>handlers.activate({waitUntil:p=>p.then(resolve,reject)}));
  assert.deepEqual(removed,['lifeops-shell-v29-ui-0']);
  async function request(path,{mode='navigate',method='GET',authorization=false}={}) {
    let response;
    handlers.fetch({request:{url:'https://gyst.test'+path,mode,method,headers:new Headers(authorization?{Authorization:'Bearer test-fixture'}:{})},respondWith:p=>response=p});
    return response;
  }
  for (const path of ['/today','/health','/health/plan','/more','/settings','/login','/logout']) {
    fetchArgs.length=0;await request(path);assert.equal(cached.size,0,'private navigation cached');
    // GYST-188: navigations are network-only, separate from CacheStorage: the fetch bypasses the browser's HTTP cache (a 308 or plain 404 with no Cache-Control would otherwise be answered from disk).
    assert.equal(fetchArgs.length,1);assert.equal(fetchArgs[0][0].mode,'navigate');assert.equal(fetchArgs[0][1]&&fetchArgs[0][1].cache,'no-store','navigation fetch must bypass the HTTP cache');
    online=false;const response=await request(path);assert.equal(response.status,503);
    assert.equal(response.headers.get('Content-Type'),'text/html; charset=utf-8');assert.equal(response.headers.get('Cache-Control'),'no-store');
    offlinePage(await response.text());online=true;
  }
  assert.equal(await request('/api/health/sync',{mode:'cors'}),undefined);
  assert.equal(await request('/api/health/sync',{mode:'cors',method:'POST',authorization:true}),undefined);
  assert.equal(await request('/static/js/app.js',{mode:'cors',authorization:true}),undefined);
  // GYST-171: install stores only immutable answers, and the unversioned favicon is not in SHELL.
  assert.ok(installed.length>0&&installed.every(u=>u.includes('?v=')),'install stored only versioned files');
  await request('/static/css/ui-shell.css',{mode:'cors'});assert.equal(cached.size,1);
  online=false;assert.equal(await (await request('/static/css/ui-shell.css',{mode:'cors'})).text(),'network');online=true;
  networkResponse=()=>new Response('private',{headers:{'Content-Type':'text/html'}});
  await request('/static/not-an-asset',{mode:'cors'});assert.equal(cached.size,1,'HTML response cached');
  networkResponse=()=>{const r=new Response('redirected');Object.defineProperty(r,'redirected',{value:true});return r;};
  await request('/static/redirect',{mode:'cors'});assert.equal(cached.size,1,'redirect cached');
  networkResponse=()=>new Response('old',{headers:{'Content-Type':'text/css'}});
  await request('/static/css/ui-shell.css?v=old-1',{mode:'cors'});assert.equal(cached.size,1,'an answer without immutable was cached');
  networkResponse=()=>new Response('private',{headers:{'Cache-Control':'no-store'}});
  await request('/static/no-store',{mode:'cors'});assert.equal(cached.size,1,'no-store response cached');
}
// Appearance (#42, DD-1): stored system/light/dark, missing or unreadable → system, System follows the OS live.
function themeChecks() {
  const code=fs.readFileSync('web/static/js/theme.js','utf8');
  // GYST-178: a layout page names its two browser bar colours in the meta's data-light/data-dark; Galaxy names none and keeps the literals.
  let named=false;
  function run(initial,denied,osDark,legacyMedia) {
    const state={stored:initial,events:{},changes:0,mediaChange:null};
    const choices=['system','light','dark'].map(value=>({dataset:{themeChoice:value},attrs:{},listeners:{},setAttribute(k,v){this.attrs[k]=v;},addEventListener(n,fn){this.listeners[n]=fn;}}));
    const media={matches:osDark};
    if(legacyMedia)media.addListener=fn=>state.mediaChange=fn;else media.addEventListener=(name,fn)=>{assert.equal(name,'change');state.mediaChange=fn;};
    state.root={dataset:{}};state.named=named;state.meta={content:'',getAttribute:k=>named?({'data-light':'#F1EFF9','data-dark':'#09080F'})[k]:null};state.choices=choices;state.media=media;
    vm.runInNewContext(code,{
      document:{documentElement:state.root,querySelector:()=>state.meta,querySelectorAll:sel=>sel==='[data-theme-choice]'?choices:[],dispatchEvent:event=>{assert.equal(event.type,'gyst:themechange');state.changes++;},addEventListener:(name,fn)=>state.events[name]=fn},
      localStorage:{getItem:key=>{if(denied)throw Error('denied');return key==='lifeops-theme'?state.stored:null;},setItem:(key,value)=>{if(denied)throw Error('denied');state.stored=value;}},
      window:{addEventListener:(name,fn)=>state.events[name]=fn,matchMedia:query=>{assert.equal(query,'(prefers-color-scheme: dark)');return media;}},Event:class{constructor(type){this.type=type;}}
    });
    return state;
  }
  function expectTheme(state,theme,mode) {
    assert.equal(state.root.dataset.gystTheme,theme);
    assert.equal(state.root.dataset.theme,theme==='light'?'light':undefined,'legacy dark relies on absent data-theme');
    assert.equal(state.meta.content,state.named?(theme==='dark'?'#09080F':'#F1EFF9'):(theme==='dark'?'#0f172a':'#f8fafc'));
    if(mode)for(const c of state.choices)assert.equal(c.attrs['aria-pressed'],String(c.dataset.themeChoice===mode));
  }
  const choice=(state,value)=>state.choices.find(c=>c.dataset.themeChoice===value).listeners.click();
  const flipOS=state=>{state.media.matches=!state.media.matches;state.mediaChange();};
  for(const namedColours of [false,true]) {
  named=namedColours;
  for(const initial of [null,'light','dark','system','invalid']) {
    for(const denied of [false,true]) {
      for(const osDark of [false,true]) {
        for(const legacyMedia of [false,true]) {
          const s=run(initial,denied,osDark,legacyMedia);
          const mode=!denied && (initial==='light'||initial==='dark')?initial:'system';
          const resolved=m=>m==='system'?(s.media.matches?'dark':'light'):m;
          expectTheme(s,resolved(mode));
          assert.ok(s.changes>=1,'gyst:themechange fired on load');
          s.events.DOMContentLoaded();expectTheme(s,resolved(mode),mode);
          // A live OS change moves System only; a manual choice ignores it.
          flipOS(s);expectTheme(s,resolved(mode),mode);
          choice(s,'dark');expectTheme(s,'dark','dark');if(!denied)assert.equal(s.stored,'dark');
          flipOS(s);expectTheme(s,'dark','dark');
          choice(s,'light');expectTheme(s,'light','light');if(!denied)assert.equal(s.stored,'light');
          flipOS(s);expectTheme(s,'light','light');
          choice(s,'system');expectTheme(s,resolved('system'),'system');if(!denied)assert.equal(s.stored,'system');
          flipOS(s);expectTheme(s,resolved('system'),'system');
          // Cross-tab sync for every value, a cleared key and localStorage.clear().
          for(const [key,value,next] of [['lifeops-theme','light','light'],['lifeops-theme','dark','dark'],['lifeops-theme','system','system'],['lifeops-theme','dark','dark'],['lifeops-theme',null,'system'],['lifeops-theme','dark','dark'],[null,null,'system']]) {
            s.events.storage({key,newValue:value});expectTheme(s,resolved(next),next);
          }
          const before=s.root.dataset.gystTheme;s.events.storage({key:'lifeops-motion',newValue:'light'});assert.equal(s.root.dataset.gystTheme,before);
        }
      }
    }
  }
  }
}
// GYST-187 (Issue #274): the All pages filter in nav.js must give the same pages as the Go filter for every case in the
// checked-in table, which a Go test proves is today's output (TestLauncherFilterFixtureIsCurrent). The page has no inline
// script or handler attribute (CSP script-src self), and the filter makes no request.
function allPagesChecks() {
  const ctx = {}; ctx.globalThis = ctx;
  const src = fs.readFileSync('web/static/js/nav.js', 'utf8');
  vm.runInNewContext(src, ctx);
  const {filterPages, norm, liveText} = ctx.GYSTNav;
  const table = JSON.parse(fs.readFileSync('scripts/fixtures/launch-search.json', 'utf8'));
  const hay = table.Pages.map(p => p.Haystack);
  for (const c of table.Cases) {
    const got = Array.from(filterPages(c.Query, hay)).map(i => table.Pages[i].URL);
    assert.deepEqual(got, Array.from(c.Expect), 'nav.js and the server filter disagree for ' + JSON.stringify(c.Query));
  }
  assert.equal(norm('  Month  '), 'month'); assert.equal(norm(null), ''); assert.equal(norm('a'.repeat(150)).length, 100);
  assert.equal(filterPages('', hay).length, 0, 'a blank query shows the groups, not results');
  assert.equal(liveText(0), 'No page matches'); assert.equal(liveText(1), '1 page'); assert.equal(liveText(5), '5 pages');
  assert(!/\b(fetch|XMLHttpRequest|sendBeacon|history\.(push|replace)State)\b/.test(src), 'the filter must not make a request or change the address');
  const page = fs.readFileSync('web/templates/more.html', 'utf8');
  assert(!/<script|\son[a-z]+\s*=|javascript:/i.test(page), 'more.html must hold no inline script or handler attribute');
}
// GYST-178 (Codex P2 on PR 270): the phone tab bar hides only while the on-screen keyboard is up. The decision is one
// pure function in nav.js: layout height, visual viewport height and the focused control's kind in, open/closed out.
function keyboardChecks() {
  const ctx = {}; ctx.globalThis = ctx;
  vm.runInNewContext(fs.readFileSync('web/static/js/nav.js', 'utf8'), ctx);
  const {kbState, focusKind, refocusPlus} = ctx.GYSTNav;
  assert.equal(kbState(844, 844, 1, 'text'), 'closed', 'no height change');
  assert.equal(kbState(844, 508, 1, 'text'), 'open', 'keyboard up, text field focused');
  assert.equal(kbState(844, 844 - 120, 1, 'text'), 'closed', '120 px is not more than 120');
  assert.equal(kbState(844, 844 - 121, 1, 'text'), 'open');
  assert.equal(kbState(844, 422, 2, 'text'), 'closed', 'pinch zoom 2x, no keyboard: the visual height halves');
  assert.equal(kbState(844, 254, 2, 'text'), 'open', 'zoom 2x with the keyboard up');
  assert.equal(kbState(844, 500, undefined, 'text'), 'open', 'missing scale counts as 1');
  assert.equal(kbState(844, 500, NaN, 'text'), 'open', 'non-finite scale counts as 1');
  assert.equal(kbState(844, 422, Infinity, 'text'), 'open', 'non-finite scale counts as 1');
  assert.equal(kbState(844, 800, 1, 'text'), 'closed', 'an address bar change is small');
  assert.equal(kbState(844, 508, 1, 'other'), 'closed', 'a non-text focus never hides the bar');
  assert.equal(kbState(844, 844, 1, 'text'), 'closed', 'hardware keyboard: focus but no height change');
  assert.equal(kbState(844, undefined, 1, 'text'), 'closed', 'no visualViewport');
  assert.equal(kbState(844, 0, 1, 'text'), 'closed');
  for (const type of ['text', 'search', 'email', 'url', 'tel', 'password', 'number', '']) assert.equal(focusKind({tagName: 'INPUT', type}), 'text', type);
  for (const type of ['checkbox', 'radio', 'range', 'file', 'color', 'button', 'submit', 'date']) assert.equal(focusKind({tagName: 'INPUT', type}), 'other', type);
  assert.equal(focusKind({tagName: 'TEXTAREA'}), 'text'); assert.equal(focusKind({tagName: 'SELECT'}), 'other');
  assert.equal(focusKind({tagName: 'DIV', isContentEditable: true}), 'text'); assert.equal(focusKind({tagName: 'DIV'}), 'other'); assert.equal(focusKind(null), 'other');
  // Safety net: only open -> closed, with focus on the document, and only when quick add was opened from the +.
  assert.equal(refocusPlus('open', 'closed', true, true), true);
  assert.equal(refocusPlus('open', 'closed', false, true), false, 'a control has focus: never move it');
  assert.equal(refocusPlus('open', 'closed', true, false), false, 'quick add was not opened from the +');
  assert.equal(refocusPlus('closed', 'closed', true, true), false); assert.equal(refocusPlus('closed', 'open', true, true), false); assert.equal(refocusPlus('open', 'open', true, true), false);
  // Wiring: without visualViewport the state is never set; with it, resize and focus drive the attribute.
  const make = vv => {
    const attrs = {}, docL = {}, vvL = {}, timers = [];
    const doc = {activeElement: null, body: {}, documentElement: {setAttribute: (k, v) => attrs[k] = v, removeAttribute: k => delete attrs[k]}, addEventListener: (n, f) => docL[n] = f, querySelector: () => null};
    const win = {document: doc, innerHeight: 844, setTimeout: f => timers.push(f), visualViewport: vv && {height: vv.height, addEventListener: (n, f) => vvL[n] = f}};
    win.globalThis = win; vm.runInNewContext(fs.readFileSync('web/static/js/nav.js', 'utf8'), win);
    return {attrs, doc, win, docL, vvL, timers};
  };
  const none = make(null); none.doc.activeElement = {tagName: 'INPUT', type: 'text'}; assert.equal(none.attrs['data-gyst-kb'], undefined, 'no visualViewport: never hide');
  const k = make({height: 844}); assert.equal(k.attrs['data-gyst-kb'], undefined);
  k.doc.activeElement = {tagName: 'INPUT', type: 'text'}; k.win.visualViewport.height = 500; k.vvL.resize(); assert.equal(k.attrs['data-gyst-kb'], 'open');
  k.win.visualViewport.height = 844; k.vvL.resize(); assert.equal(k.attrs['data-gyst-kb'], undefined, 'keyboard closed with the field still focused: the bar returns');
  // Quick add closes while the keyboard is up: the capture-phase close hook clears the state before the launcher restores focus.
  k.win.visualViewport.height = 500; k.doc.activeElement = {tagName: 'INPUT', type: 'text'}; k.vvL.resize(); assert.equal(k.attrs['data-gyst-kb'], 'open');
  k.docL.close(); assert.equal(k.attrs['data-gyst-kb'], undefined, 'close clears the state at once');
  // Safety net wiring: opened from the +, keyboard state open, focus falls to the document, then the keyboard closes.
  const plusEl = {tagName: 'BUTTON', isConnected: true, parentNode: null, focused: 0, focus() { this.focused++; k.doc.activeElement = this; }};
  k.doc.activeElement = {tagName: 'INPUT', type: 'text'}; k.win.visualViewport.height = 500; k.vvL.resize(); assert.equal(k.attrs['data-gyst-kb'], 'open');
  k.docL.click({target: {closest: () => plusEl}}); k.doc.activeElement = k.doc.body; k.win.visualViewport.height = 844; k.vvL.resize();
  assert.equal(plusEl.focused, 1, 'open to closed with focus on the document: the + takes focus');
  k.win.visualViewport.height = 500; k.doc.activeElement = {tagName: 'INPUT', type: 'text'}; k.vvL.resize(); k.win.visualViewport.height = 844; k.vvL.resize();
  assert.equal(plusEl.focused, 1, 'a field still has focus: nothing moves');
  k.win.visualViewport.height = 500; k.doc.activeElement = {tagName: 'INPUT', type: 'checkbox'}; k.docL.focusin({target: k.doc.activeElement}); assert.equal(k.attrs['data-gyst-kb'], undefined, 'focus moved to a checkbox');
}
function motionChecks() {
  const code=fs.readFileSync('web/static/js/theme.js','utf8');
  for(const [value,denied,expected] of [['reduced',false,'reduced'],['',false,undefined],[null,false,undefined],['reduced',true,undefined]]) {
    const root={dataset:{}};
    vm.runInNewContext(code,{
      document:{documentElement:root,querySelector:()=>({getAttribute:()=>null}),querySelectorAll:()=>[],dispatchEvent:()=>{},addEventListener:()=>{}},
      localStorage:{getItem:key=>{if(denied)throw Error('denied');return key==='lifeops-motion'?value:null;},setItem:()=>{}},
      window:{addEventListener:()=>{}},Event:class{}
    });
    assert.equal(root.dataset.motion,expected);
  }
}
// GYST-172: the save-failure message is its own live element, so it never reuses (and wipes) the tick-off toast's Undo.
// charts.js runs in a fake DOM; synthetic task and tracker only.
function failureToastChecks() {
  const completion=fs.readFileSync('web/static/js/completion-toast.js','utf8');
  const charts=fs.readFileSync('web/static/js/charts.js','utf8');
  function makeEnv() {
    class Node {
      constructor(tag){this.tag=tag;this.children=[];this.attrs={};this.parentNode=null;this.className='';this._text='';this.dataset={};this.listeners={};
        const self=this;this.classList={add:c=>{const s=new Set(self.className.split(/\s+/).filter(Boolean));s.add(c);self.className=[...s].join(' ');},remove:c=>{self.className=self.className.split(/\s+/).filter(x=>x&&x!==c).join(' ');},contains:c=>self.className.split(/\s+/).includes(c)};}
      set textContent(v){this._text=String(v);this.children.forEach(c=>{c.parentNode=null;});this.children=[];}
      get textContent(){return this._text+this.children.map(c=>c.textContent).join('');}
      setAttribute(k,v){this.attrs[k]=v;} getAttribute(k){return this.attrs[k];}
      appendChild(c){c.parentNode=this;this.children.push(c);return c;}
      removeChild(c){this.children=this.children.filter(x=>x!==c);c.parentNode=null;return c;}
      addEventListener(n,f){this.listeners[n]=f;}
      focus(){env.doc.activeElement=this;}
      querySelector(){return null;}
      find(pred,out=[]){if(pred(this))out.push(this);this.children.forEach(c=>c.find(pred,out));return out;}
    }
    const env={Node,rafs:[],timers:[],docListeners:{},winListeners:{}};
    const body=new Node('body');
    env.doc={readyState:'complete',documentElement:{style:{setProperty(){}}},body,activeElement:body,createElement:t=>new Node(t),
      addEventListener:(n,f)=>{env.docListeners[n]=f;},querySelectorAll:()=>[],
      querySelector:sel=>{const want=sel.split('.').filter(Boolean);return body.find(n=>n!==body&&want.every(c=>n.classList.contains(c)))[0]||null;}};
    const sb={document:env.doc,location:{search:'',pathname:'/today',hash:''},history:{replaceState(){}},getComputedStyle:()=>({getPropertyValue:()=>'240ms'}),
      requestAnimationFrame:f=>{env.rafs.push(f);return env.rafs.length;},setTimeout:(f,ms)=>{env.timers.push({f,ms,live:true});return env.timers.length;},clearTimeout:id=>{if(env.timers[id-1])env.timers[id-1].live=false;},
      fetch:()=>Promise.reject(new Error('offline')),URLSearchParams,Array,parseInt,parseFloat,isNaN,Math};
    sb.window=sb;sb.addEventListener=(n,f)=>{env.winListeners[n]=f;};
    env.sb=sb;
    return env;
  }
  async function tap(env){
    const form=new env.Node('form');form.attrs.action='/trackers/1/toggle';
    const dot=new env.Node('button');dot.className='tracker-dot';dot.offsetWidth=0;
    dot.closest=sel=>sel.includes('/toggle')?form:dot;
    env.docListeners.click({target:{closest:()=>dot},preventDefault(){},stopPropagation(){}});
    await new Promise(r=>setImmediate(r));
  }
  const flushRaf=env=>{const q=env.rafs.splice(0);q.forEach(f=>f());};
  const failures=env=>env.doc.body.find(n=>n.classList.contains('failure-toast'));

  // c3, c5: tick-off toast visible with Undo focused, then a tracker save fails.
  const env=makeEnv();
  vm.runInNewContext(completion,env.sb);
  const T=env.sb.GystCompletionToast;
  const tick=T.build(env.doc,T.parse('?celebrate=task&celebrate_title=Write%20report&celebrate_xp=20&celebrate_undo=%2Ftasks%2F7%2Fundo&celebrate_date=2026-06-24'),'/today');
  env.doc.body.appendChild(tick);tick.classList.add('is-visible');
  const undoForm=tick.find(n=>n.tag==='form')[0],undoBtn=undoForm.find(n=>n.tag==='button')[0];
  undoBtn.focus();
  const before=tick.children.slice(),beforeText=tick.textContent;
  vm.runInNewContext(charts,env.sb);
  env.winListeners.load();
  return (async()=>{
    await tap(env);
    assert.equal(tick.children.length,before.length,'failure message removed children of the tick-off toast');
    before.forEach((c,i)=>assert.equal(tick.children[i],c));
    assert.equal(tick.textContent,beforeText,'tick-off toast text changed');
    assert.equal(undoForm.attrs.action,'/tasks/7/undo');assert.equal(undoForm.attrs.method,'post');
    assert(tick.classList.contains('is-visible'),'tick-off toast lost is-visible');
    assert.equal(env.doc.activeElement,undoBtn,'focus left Undo');
    const f=failures(env);
    assert.equal(f.length,1,'one failure element');
    const el=f[0];
    assert.notEqual(el,tick);
    assert.equal(el.attrs.role,'alert');assert.equal(el.attrs['aria-atomic'],'true');
    assert.equal(el.textContent,'','empty when appended so a screen reader hears the later text');
    flushRaf(env);
    assert.equal(el.textContent,'Could not save. Reverted.');assert(el.classList.contains('is-visible'));
    assert.equal(env.doc.activeElement,undoBtn,'failure message took focus');
    // A repeat failure re-sets the text in the same element.
    await tap(env);
    assert.equal(failures(env).length,1,'repeat failure creates no second element');
    assert.equal(failures(env)[0],el);
    assert.equal(el.textContent,'','repeat failure clears the text before re-setting it');
    flushRaf(env);
    assert.equal(el.textContent,'Could not save. Reverted.');
    // The 2600 ms timer hides only the failure element.
    const live=env.timers.filter(t=>t.live&&t.ms===2600);
    assert.equal(live.length,1,'one live hide timer');
    live[0].f();
    assert(!el.classList.contains('is-visible'));
    assert(tick.classList.contains('is-visible'),'hide timer touched the tick-off toast');
    assert.equal(tick.children.length,before.length);
    // c4: without a tracker failure nothing is added to the body.
    const quiet=makeEnv();vm.runInNewContext(charts,quiet.sb);quiet.winListeners.load();
    assert.equal(quiet.doc.body.children.length,0,'charts.js adds no element before a failure');

    // GYST-248 c28: a 409 (stale day) rolls back, clears busy, and offers a persistent Refresh that
    // reloads the page and never posts again. Any other failure keeps the generic toast.
    async function tapWith(reply,dayGuard){
      const e=makeEnv();const posts=[];let reloads=0;
      e.sb.fetch=(url,init)=>{posts.push([url,init.body]);return reply();};
      e.sb.location.reload=()=>{reloads++;};
      if(dayGuard)e.sb.GystDay=dayGuard;
      vm.runInNewContext(charts,e.sb);e.winListeners.load();
      const form=new e.Node('form');form.attrs.action='/trackers/gym/toggle';
      const hidden={log_date:'2026-11-03',render_day:'2026-11-01'};
      form.querySelector=sel=>{const m=/name="(\w+)"/.exec(sel);return m&&hidden[m[1]]?{value:hidden[m[1]]}:null;};
      const dot=new e.Node('button');dot.className='gym-day status-not_done';dot.offsetWidth=0;
      dot.closest=sel=>sel.includes('/toggle')?form:dot;
      e.docListeners.click({target:{closest:()=>dot},preventDefault(){},stopPropagation(){}});
      await new Promise(r=>setImmediate(r));await new Promise(r=>setImmediate(r));
      return {e,dot,posts,reloads:()=>reloads};
    }
    const stale=await tapWith(()=>Promise.resolve({ok:false,status:409,json:async()=>({})}));
    assert.equal(stale.posts.length,1);
    assert(/render_day=2026-11-01/.test(stale.posts[0][1]),'the rendered day is posted with the gym day');
    assert(stale.dot.classList.contains('status-not_done'),'409 must roll the tap back');
    assert.equal(stale.dot.dataset.busy,'','409 must clear busy');
    const notice=stale.e.doc.body.find(n=>n.classList.contains('day-notice'));
    assert.equal(notice.length,1,'one persistent refresh notice');
    assert.equal(failures(stale.e).length,0,'the generic failure toast is not used for a stale day');
    const refresh=notice[0].find(n=>n.tag==='button')[0];
    assert.equal(refresh.textContent,'Refresh');
    refresh.listeners.click();
    assert.equal(stale.reloads(),1,'Refresh reloads the current page');
    assert.equal(stale.posts.length,1,'Refresh does not replay the POST');
    const other=await tapWith(()=>Promise.resolve({ok:false,status:500,json:async()=>({})}));
    assert.equal(other.e.doc.body.find(n=>n.classList.contains('day-notice')).length,0,'a 500 is not a stale day');
    assert.equal(failures(other.e).length,1,'a 500 keeps the generic toast');
    const net=await tapWith(()=>Promise.reject(new Error('offline')));
    assert.equal(failures(net.e).length,1,'a network failure keeps the generic toast');
    // The day guard in app.js stops a tap on a page that already rolled over, before any request.
    const guarded=await tapWith(()=>Promise.resolve({ok:true,status:200,json:async()=>({status:'done'})}),{stale:()=>true});
    assert.equal(guarded.posts.length,0,'a rolled-over page posts nothing');
  })();
}
// Completion toast (#25): parse and build run in a fake DOM that records any innerHTML write.
function toastChecks() {
  const code=fs.readFileSync('web/static/js/completion-toast.js','utf8');
  const innerHTMLWrites=[];
  class Node {
    constructor(tag){this.tag=tag;this.children=[];this.attrs={};this.listeners={};this.className='';this._text='';this.classList={add:()=>{},remove:()=>{}};}
    set innerHTML(v){innerHTMLWrites.push(v);}
    set textContent(v){this._text=String(v);}
    get textContent(){return this._text+this.children.map(c=>c.textContent).join('');}
    setAttribute(k,v){this.attrs[k]=v;}
    getAttribute(k){return this.attrs[k];}
    appendChild(c){this.children.push(c);return c;}
    addEventListener(n,f){this.listeners[n]=f;}
    find(pred,out=[]){if(pred(this))out.push(this);this.children.forEach(c=>c.find(pred,out));return out;}
  }
  const doc={readyState:'complete',documentElement:{},body:new Node('body'),createElement:t=>new Node(t),addEventListener:()=>{}};
  const sandbox={document:doc,location:{search:'',pathname:'/today',hash:''},history:{replaceState:()=>{}},getComputedStyle:()=>({getPropertyValue:()=>'240ms'}),requestAnimationFrame:()=>{},setTimeout:()=>0,clearTimeout:()=>{},URLSearchParams,Array,parseInt,parseFloat,isNaN};
  sandbox.window=sandbox;
  vm.runInNewContext(code,sandbox);
  const T=sandbox.GystCompletionToast;
  assert(T,'GystCompletionToast exposed');
  assert.equal(innerHTMLWrites.length,0);

  // Parse and build from redirect params.
  const q='?celebrate=task&celebrate_title=Write%20report&celebrate_xp=20&celebrate_undo=%2Ftasks%2F7%2Fundo&celebrate_date=2026-06-24&keep=1';
  const data=T.parse(q);
  assert.equal(data.kind,'task');assert.equal(data.xp,20);assert.equal(data.undo,'/tasks/7/undo');assert.equal(data.date,'2026-06-24');
  const returnTo=T.cleanUrl({pathname:'/today',search:q,hash:'#task-7'});
  assert.equal(returnTo,'/today?keep=1#task-7');
  const toast=T.build(doc,data,returnTo);
  assert.equal(toast.attrs.role,'status');assert.equal(toast.attrs['aria-live'],'polite');
  assert(toast.className.includes('completion-toast'));
  assert(toast.textContent.includes('Done · Write report'));
  assert(toast.textContent.includes('+20 XP'));
  const [form]=toast.find(n=>n.tag==='form');
  assert.equal(form.attrs.action,'/tasks/7/undo');assert.equal(form.attrs.method,'post');
  const inputs=form.find(n=>n.tag==='input');
  assert.equal(inputs.find(i=>i.name==='occurrence_date').value,'2026-06-24');
  assert.equal(inputs.find(i=>i.name==='return_to').value,'/today?keep=1#task-7');
  assert(!inputs.find(i=>i.name==='return_to').value.includes('celebrate'));
  assert.equal(form.find(n=>n.tag==='button')[0].type,'submit');

  // XSS: the title is literal text, never markup.
  const evil='<img src=x onerror=alert(1)>';
  const xss=T.build(doc,T.parse('?celebrate=task&celebrate_title='+encodeURIComponent(evil)+'&celebrate_xp=5'),'/today');
  assert(xss.textContent.includes(evil));
  assert(!xss.find(n=>n.tag==='img').length);
  assert.equal(innerHTMLWrites.length,0);

  // Undo allowlist.
  for (const bad of ['/projects/1/items/2/delete','//evil.example/tasks/1/undo','javascript:alert(1)','/tasks/1/undo?x','https://evil.example/tasks/1/undo']) {
    const d=T.parse('?celebrate=task&celebrate_title=x&celebrate_undo='+encodeURIComponent(bad));
    assert.equal(d.undo,'');
    assert.equal(T.build(doc,d,'/today').find(n=>n.tag==='form').length,0,'no form for '+bad);
  }
  for (const good of ['/projects/1/items/2/undo','/courses/3/blocks/4/undo']) assert.equal(T.parse('?celebrate=task&celebrate_undo='+encodeURIComponent(good)).undo,good);

  // XP and title handling.
  for (const v of ['0','-5','abc']) {
    assert(!T.build(doc,T.parse('?celebrate=task&celebrate_title=x&celebrate_xp='+v),'/').textContent.includes('XP'),'xp '+v);
  }
  assert.equal(T.parse('?celebrate=other'),null);
  assert.equal(T.parse(''),null);
  assert(Array.from(T.parse('?celebrate=task&celebrate_title='+'a'.repeat(100)).title).length<=61);

  // Level-up card.
  const lu=T.buildLevelUp(doc,T.parse('?celebrate=task&celebrate_title=x&celebrate_xp=100&celebrate_level=3'));
  assert(lu.className.includes('levelup-event'));assert.equal(lu.attrs.role,'status');
  assert(lu.textContent.includes('Level 3'));
  assert.equal(T.parse('?celebrate=task&celebrate_level=1').level,0);
  assert.equal(innerHTMLWrites.length,0);
}
// Tap targets (GYST-072): static CSS check, no browser. Real rendered sizes are measured in each UI PR.
const CSS_DIR = 'web/static/css/';
function parseCSS(text, media = null, out = []) {
  text = text.replace(/\/\*[\s\S]*?\*\//g, '');
  let depth = 0, start = 0, prelude = '';
  for (let i = 0; i < text.length; i++) {
    if (text[i] === '{') { if (depth++ === 0) { prelude = text.slice(start, i).trim(); start = i + 1; } }
    else if (text[i] === '}' && --depth === 0) {
      const body = text.slice(start, i); start = i + 1;
      if (/^@(media|supports|layer|container)\b/.test(prelude)) {
        const at = prelude.replace(/^@media\s*/, '').replace(/\s*:\s*/g, ': ').replace(/\s+/g, ' ').trim();
        parseCSS(body, media === null ? at : media + ' | ' + at, out);
      }
      else if (!prelude.startsWith('@')) {
        const decls = {};
        for (const d of body.split(';')) { const k = d.indexOf(':'); if (k > 0) decls[d.slice(0, k).trim().toLowerCase()] = d.slice(k + 1).replace(/!important/i, '').trim(); }
        let paren = 0, from = 0; const sels = [];
        for (let j = 0; j <= prelude.length; j++) {
          if (prelude[j] === '(') paren++; else if (prelude[j] === ')') paren--;
          else if (j === prelude.length || (prelude[j] === ',' && paren === 0)) { sels.push(prelude.slice(from, j).replace(/\s+/g, ' ').trim()); from = j + 1; }
        }
        out.push({selectors: sels, decls, media});
      }
    }
  }
  return out;
}
// [selector, media|null, checks height, checks width]
const TARGETS = [
  ['.gyst-primary > a', null, true, false], ['.gyst-primary > a', '(max-width: 1023px)', true, false],
  // GYST-174: the Health-only tab bar is gone; the section switcher's tabs (ui-nav.css) are checked instead.
  ['.gyst-health-sub > a', '(min-width: 1024px)', true, false], ['nav.gyst-switcher > a', null, true, false],
  // GYST-174: Training's two views are filter pills under the switcher (ui-health-v3.css), 44 px each way.
  ['.hv3 .hv3-pills > a', null, true, true],
  ['.gyst-projects-sub > a', '(min-width: 1024px)', true, false],
  // GYST-178: the phone tab bar's tabs and the + (ui-nav.css), 44 px or more each way.
  ['nav.gyst-tabbar > a', 'not all and (min-width: 1024px)', true, true], ['.gyst-plus', 'not all and (min-width: 1024px)', true, true],
  ['.gyst-brand', null, true, false], ['.gyst-skip', null, true, false],
  ['.gyst-button', null, true, false], ['.gyst-button--icon', null, false, true],
  ['.gyst-row', null, true, false], ['.gyst-segment', null, true, false], ['.gyst-input', null, true, false], ['.gyst-choice', null, true, false],
  [':root .gyst-command .command-results a', null, true, false], [':root .gyst-command input', null, true, false],
  [':root .gyst-command .btn', null, true, true],
  // Galaxy DOM controls, read-only.
  [':root body.galaxy-page .galaxy-stage :is(button,.btn)', null, true, true],
  [':root body.galaxy-page .galaxy-context .galaxy-close', null, true, true],
  [':root body.galaxy-page .galaxy-category-filter select', null, true, false],
  [':root body.galaxy-page .galaxy-list button', null, true, false],
  [':root body.galaxy-page .galaxy-actions a', null, true, false],
];
function checkTargets(files, targets = TARGETS) {
  const rules = files.flatMap(text => parseCSS(text));
  // Every definition of every custom property, in any selector, theme or at-rule.
  const defs = {};
  for (const r of rules) for (const [k, v] of Object.entries(r.decls)) if (k.startsWith('--')) (defs[k] ??= []).push(v);
  const resolveAll = (v, depth = 0) => {
    const m = /var\(\s*(--[\w-]+)\s*(?:,[^)]*)?\)/.exec(v);
    if (!m || depth > 6 || !defs[m[1]]) return [v];
    return defs[m[1]].flatMap(d => resolveAll(v.replace(m[0], d), depth + 1));
  };
  const errors = [];
  for (const [sel, media, needH, needW] of targets) {
    const mine = rules.filter(r => r.selectors.includes(sel));
    for (const [need, props] of [[needH, ['min-height', 'height']], [needW, ['min-width', 'width', 'inline-size']]]) {
      if (!need) continue;
      const label = `${sel}${media ? ' @media ' + media : ''}`;
      const verify = (value, prop, where) => {
        for (const v of resolveAll(value)) {
          const m = /^(\d+(?:\.\d+)?)px$/.exec(v);
          if (!m) errors.push(`${where}: ${prop} ${value} does not resolve to a plain px value`);
          else if (parseFloat(m[1]) < 44) errors.push(`${where}: ${prop} ${value}${v === value ? '' : ' (' + v + ')'} is below 44px`);
        }
      };
      let value = null, prop = null;
      for (const r of mine) if (r.media === media) for (const p of props) if (p in r.decls) { value = r.decls[p]; prop = p; }
      if (value === null) errors.push(`${label}: no ${props[0]} set`); else verify(value, prop, label);
      // Overrides under any other media or at-rule must not shrink the target either.
      for (const r of mine) if (r.media !== media && r.media !== null) for (const p of props) if (p in r.decls) verify(r.decls[p], p, `${sel} @media ${r.media}`);
    }
  }
  if (errors.length) throw new Error('Tap target check failed:\n  ' + [...new Set(errors)].join('\n  '));
}
// Which checked selector covers a control? Returns null when none does.
function controlSelector(c) {
  const has = cls => c.classes.includes(cls), within = (tag, cls) => c.stack.some(a => a.tag === tag && a.classes.includes(cls));
  const parent = c.stack[c.stack.length - 1] || {tag: '', classes: []};
  if (c.tag === 'input' && c.type === 'hidden') return 'hidden';
  if (c.tag === 'a' && has('gyst-skip')) return '.gyst-skip';
  if (c.tag === 'a' && has('gyst-row')) return '.gyst-row';
  if (c.tag === 'a' && has('gyst-button')) return '.gyst-button';
  if (c.tag === 'a' && has('gyst-brand')) return '.gyst-brand';
  if (c.tag === 'button' && has('gyst-button--icon')) return '.gyst-button--icon';
  if (c.tag === 'button' && has('gyst-button')) return '.gyst-button';
  if (c.tag === 'a' && parent.tag === 'nav' && parent.classes.includes('gyst-primary')) return '.gyst-primary > a';
  if (c.tag === 'a' && parent.classes.includes('gyst-health-sub')) return '.gyst-health-sub > a';
  if (c.tag === 'a' && parent.classes.includes('gyst-projects-sub')) return '.gyst-projects-sub > a';
  if (c.tag === 'a' && parent.tag === 'nav' && parent.classes.includes('gyst-tabbar')) return 'nav.gyst-tabbar > a';
  if (c.tag === 'button' && has('gyst-plus')) return '.gyst-plus';
  if (c.tag === 'a' && parent.tag === 'nav' && parent.classes.includes('gyst-switcher')) return 'nav.gyst-switcher > a';
  if (within('dialog', 'gyst-command')) {
    if (c.tag === 'a' && within('div', 'command-results')) return ':root .gyst-command .command-results a';
    if (c.tag === 'button' && has('btn')) return ':root .gyst-command .btn';
    if (c.tag === 'button' && has('gyst-segment')) return '.gyst-segment';
    if (c.tag === 'input' || c.tag === 'select') return ':root .gyst-command input';
  }
  return null;
}
function templateControls(html) {
  html = html.replace(/\{\{[\s\S]*?\}\}/g, '').replace(/<!--[\s\S]*?-->/g, '');
  const body = html.indexOf('<body'); if (body >= 0) html = html.slice(body);
  const VOID = new Set(['input', 'meta', 'link', 'br', 'img', 'hr', 'source']), CONTROLS = new Set(['a', 'button', 'input', 'select', 'textarea']);
  const stack = [], found = [];
  for (const m of html.matchAll(/<(\/?)([a-zA-Z][\w-]*)([^>]*)>/g)) {
    const close = m[1], name = m[2].toLowerCase(), attrs = m[3];
    if (close) { const i = stack.map(s => s.tag).lastIndexOf(name); if (i >= 0) stack.length = i; continue; }
    const classes = ((/class="([^"]*)"/.exec(attrs) || [])[1] || '').split(/\s+/).filter(Boolean);
    if (CONTROLS.has(name)) found.push({tag: name, classes, type: (/type="([^"]*)"/.exec(attrs) || [])[1] || '', stack: stack.slice()});
    if (!VOID.has(name)) stack.push({tag: name, classes});
  }
  return found;
}
function coverageCheck(templates, targets = TARGETS) {
  const known = new Set(targets.map(t => t[0]));
  for (const [file, html] of Object.entries(templates)) for (const c of templateControls(html)) {
    const sel = controlSelector(c);
    assert(sel, `${file}: <${c.tag}${c.classes.length ? ' class="' + c.classes.join(' ') + '"' : ''}> has no checked tap-target selector; add one to TARGETS in scripts/check-ui-shell.cjs`);
    assert(sel === 'hidden' || known.has(sel), `${file}: <${c.tag}> maps to ${sel}, which is not in TARGETS`);
  }
}
function tapTargetChecks() {
  const files = ['ui-tokens.css', 'ui-components.css', 'ui-shell.css', 'ui-nav.css', 'ui-health-v3.css', 'ui-galaxy.css'].map(f => fs.readFileSync(CSS_DIR + f, 'utf8'));
  checkTargets(files);
  // The check must reject undersized and unresolvable targets.
  const one = (css, sel, h = true, w = false) => () => checkTargets([css], [[sel, null, h, w]]);
  assert.throws(one('.gyst-button{min-height:32px}', '.gyst-button'), /\.gyst-button.*32px/);
  assert.throws(one('.gyst-button{min-height:calc(40px + 2px)}', '.gyst-button'), /\.gyst-button.*calc/);
  assert.throws(one('.gyst-button--icon{width:40px}', '.gyst-button--icon', false, true), /\.gyst-button--icon.*40px/);
  assert.throws(one('.x{min-height:44px}', '.gyst-button'), /no min-height/);
  checkTargets([':root{--gyst-tab-height:56px}@media (max-width:1023px){.t > a{min-height:var(--gyst-tab-height)}}'], [['.t > a', '(max-width: 1023px)', true, false]]);
  assert.throws(one('.gyst-button{min-height:44px}@media (max-width:767px){.gyst-button{min-height:32px}}', '.gyst-button'), /\.gyst-button.*32px/);
  assert.throws(one('.gyst-button{min-height:44px}@supports (display:grid){.gyst-button{min-height:32px}}', '.gyst-button'), /\.gyst-button.*32px/);
  const tok = extra => () => checkTargets([':root{--tab:56px}.t{min-height:var(--tab)}' + extra], [['.t', null, true, false]]);
  tok('')();
  assert.throws(tok('[data-gyst-theme="dark"]{--tab:30px}'), /\.t.*30px/);
  assert.throws(tok('@media (max-width:600px){:root{--tab:30px}}'), /\.t.*30px/);
  assert.throws(tok(':root{--tab:30px}'), /\.t.*30px/);
  const templates = {'ui_shell.html': fs.readFileSync('web/templates/ui_shell.html', 'utf8'), 'layout.html': fs.readFileSync('web/templates/layout.html', 'utf8'), 'archive.html': fs.readFileSync('web/templates/archive.html', 'utf8'), 'monthly.html': fs.readFileSync('web/templates/monthly.html', 'utf8'), 'reminders.html': fs.readFileSync('web/templates/reminders.html', 'utf8'), 'analytics.html': fs.readFileSync('web/templates/analytics.html', 'utf8')};
  coverageCheck(templates);
  assert.throws(() => coverageCheck({'ui_shell.html': templates['ui_shell.html'] + '<body><button type="button">Oops</button>'}), /<button> has no checked tap-target selector/);
  healthNavChecks();
}
// GYST-174 (13B DD-22): Health keeps the main tab bar and has one section switcher.
function healthNavChecks() {
  const read = f => fs.readFileSync(f, 'utf8');
  // The switcher's four links are covered by the tap-target check above.
  const sw = /\{\{define "health\.switcher"\}\}([\s\S]*?<\/nav>)\{\{end\}\}/.exec(read('web/templates/health_components.html'));
  assert(sw, 'health_components.html must define "health.switcher"');
  const links = templateControls(sw[1]);
  assert.equal(links.length, 4, 'the Health switcher has four links');
  for (const c of links) assert.equal(controlSelector(c), 'nav.gyst-switcher > a');
  assert.throws(() => checkTargets(['nav.gyst-switcher > a{min-height:44px}@media (min-width:700px){nav.gyst-switcher > a{min-height:40px}}'], [['nav.gyst-switcher > a', null, true, false]]), /gyst-switcher.*40px/);
  // The Health stylesheet no longer hides the main tab bar or draws its own. It still hides the
  // sidebar group below 1024 px: that group sits inside the phone tab bar's five-column grid and
  // would wrap the bar as a sixth item (technical review, condition a).
  const rules = parseCSS(read(CSS_DIR + 'ui-health-v3.css'));
  for (const r of rules) for (const sel of r.selectors) assert(!/\.hv3-tabbar|\.is-health \.gyst-primary/.test(sel), 'ui-health-v3.css still has a Health-only tab bar rule: ' + sel);
  const hides = css => parseCSS(css).some(r => r.media === null && r.selectors.includes('.gyst-health-sub') && r.decls.display === 'none');
  assert(hides(read(CSS_DIR + 'ui-health-v3.css')), 'ui-health-v3.css must keep .gyst-health-sub { display: none } outside any media query');
  assert(!hides('@media (max-width: 1023px) { .gyst-health-sub { display: none; } }') && !hides('.gyst-health-sub { display: grid; }'), 'the sidebar-group check must be able to fail');
  assert(!read('web/templates/ui_shell.html').includes('hv3-tabbar'), 'ui_shell.html still renders the Health-only tab bar');
  // ui-nav.css is never sent for Galaxy, and has one version.
  const layout = read('web/templates/layout.html');
  assert(layout.includes('{{if ne .Page "galaxy"}}<link rel="stylesheet" href="/static/css/ui-nav.css?v=nav-8">{{end}}'), 'layout.html must link ui-nav.css only off Galaxy');
  assert.equal(layout.split('ui-nav.css').length - 1, 1, 'layout.html names ui-nav.css once');
  assert(worker.includes('"/static/css/ui-nav.css?v=nav-8"'), 'the service worker list lacks ui-nav.css');
}
function overlayChecks() {
  const src = fs.readFileSync('web/static/js/ui-overlay.js', 'utf8');
  assert(!/\bconfirm\s*\(/.test(src), 'overlay module must not call window.confirm');
  const ctx = {}; ctx.globalThis = ctx; vm.runInNewContext(src, ctx);
  const O = ctx.GYSTOverlay;
  vm.runInNewContext(src, ctx); assert.equal(ctx.GYSTOverlay, O, 'second load must keep the first instance');
  assert(/if \(root\.GYSTOverlay\) return;/.test(src), 'double-load guard');
  assert.equal(O.mode(390), 'sheet'); assert.equal(O.mode(1023), 'sheet'); assert.equal(O.mode(1024), 'popover'); assert.equal(O.mode(1600), 'popover');
  const vp = {width: 1280, height: 800}, size = {width: 220, height: 240};
  for (const [l, t] of [[0, 0], [1200, 0], [0, 740], [1200, 740], [640, 400], [1280, 800]]) {
    const trig = {left: l, top: t, right: Math.min(l + 80, 1280), bottom: Math.min(t + 44, 800), width: 80, height: 44};
    const at = O.place(trig, size, vp);
    assert(at.left >= 0 && at.top >= 0 && at.left + size.width <= vp.width && at.top + size.height <= vp.height, 'popover outside viewport for trigger ' + l + ',' + t + ': ' + JSON.stringify(at));
  }
  assert.equal(O.step(2, 1, 3), 0); assert.equal(O.step(0, -1, 3), 2); assert.equal(O.step(1, 1, 3), 2);
  assert.equal(O.step(-1, 1, 3), 0); assert.equal(O.step(-1, -1, 3), 2); assert.equal(O.step(0, 1, 0), -1);
}
// Launcher v2 (GYST-102): pure helpers run in a vm with no DOM; the source is scanned for unsafe writes.
function launcherChecks() {
  const src = fs.readFileSync('web/static/js/launcher.js', 'utf8');
  assert(!/innerHTML|outerHTML|insertAdjacentHTML|document\.write/.test(src), 'launcher must not write HTML strings');
  assert(!/location\s*(\.href)?\s*=[^=]/.test(src) && !/location\.(assign|replace)\(/.test(src), 'launcher must not navigate through location');
  // Only the Cmd/Ctrl-K opener may listen on document; every other key handler is on the dialog or input.
  assert.equal((src.match(/document\.addEventListener\("keydown"/g) || []).length, 1, 'one document keydown (the opener)');
  // Do mode never writes with fetch: the only fetch is the GET search, and nothing sets a method.
  assert.equal((src.match(/fetch\(/g) || []).length, 1, 'one fetch (the search)');
  assert(!/method\s*:\s*["']/i.test(src) && !/XMLHttpRequest|sendBeacon/.test(src), 'no fetch-based writes');
  assert(!/\.submit\(\)/.test(src), 'a form is never submitted by script');
  assert.equal((src.match(/requestSubmit/g) || []).length, 1, 'only the Capture form uses requestSubmit');
  assert(!/palette\.showModal\(\)/.test(src.replace(/function open[\s\S]*?function close/, '')), 'only open() shows the dialog');
  const sandbox = {Array, JSON, String, Math}; sandbox.window = sandbox; sandbox.globalThis = sandbox;
  vm.runInNewContext(src, sandbox);
  const L = sandbox.GystLauncher;
  const same = (a, b) => assert.equal(JSON.stringify(a), JSON.stringify(b));
  assert(L, 'GystLauncher exposed without a DOM');
  assert.equal(L.safeHref('/projects/3', false), '/projects/3');
  for (const bad of ['//evil.example', '//evil.example/x', 'javascript:alert(1)', 'data:text/html,hi', 'http://', 'http:///x', 'https://', '/\\evil.example', 'projects', '', null, undefined, 5, '/a b', '/x\ny', 'https://u:p@evil.example/', 'ftp://example.com/']) {
    assert.equal(L.safeHref(bad, false), '', 'internal rejects ' + String(bad));
    assert.equal(L.safeHref(bad, true), '', 'external rejects ' + String(bad));
  }
  assert.equal(L.safeHref('https://example.com/a?b=1#c', true), 'https://example.com/a?b=1#c');
  assert.equal(L.safeHref('http://box.ts.net:9443/dash', true), 'http://box.ts.net:9443/dash');
  assert.equal(L.safeHref('https://example.com/', false), '', 'an absolute URL is not an internal path');
  assert.equal(L.safeHref('/x', true), '', 'external needs http(s)');
  // Recents: at most 5, newest first, no duplicates, invalid entries dropped.
  let list = [];
  for (let i = 0; i < 8; i++) list = L.addRecent(list, {label: 'Item ' + i, href: '/p/' + i});
  assert.equal(list.length, 5); assert.equal(list[0].href, '/p/7'); assert.equal(list[4].href, '/p/3');
  list = L.addRecent(list, {label: 'Again', href: '/p/5'});
  same(list.map(e => e.href), ['/p/5', '/p/7', '/p/6', '/p/4', '/p/3']);
  const dirty = L.cleanRecents([{label: 'ok', href: '/ok'}, {label: 'x', href: '//evil.example'}, {label: 'js', href: 'javascript:1'}, {label: '', href: '/e'}, {href: '/n'}, null, 'str', {label: 'dup', href: '/ok'}, {label: 'ext', href: 'https://example.com/'}]);
  same(dirty.map(e => e.href), ['/ok']);
  same(L.cleanRecents('nope'), []); same(L.cleanRecents(null), []);
  assert.equal(L.cleanRecents(Array.from({length: 20}, (_, i) => ({label: 'L' + i, href: '/' + i}))).length, 5);
  // '+' as the first character switches Go to Capture and is stripped; never the other way, never mid-text.
  same({...L.parseInput('+call sam', 'go')}, {mode: 'capture', text: 'call sam'});
  same({...L.parseInput('+ call sam', 'go')}, {mode: 'capture', text: 'call sam'});
  same({...L.parseInput('a+b', 'go')}, {mode: 'go', text: 'a+b'});
  same({...L.parseInput('+x', 'capture')}, {mode: 'capture', text: '+x'});
  // '>' as the first character switches Go to Do and is stripped; Tab cycles Go, Do, Capture.
  same({...L.parseInput('>water', 'go')}, {mode: 'do', text: 'water'});
  same({...L.parseInput('> water', 'go')}, {mode: 'do', text: 'water'});
  same({...L.parseInput('a>b', 'go')}, {mode: 'go', text: 'a>b'});
  same({...L.parseInput('>x', 'capture')}, {mode: 'capture', text: '>x'});
  assert.equal(L.nextMode('go'), 'do'); assert.equal(L.nextMode('do'), 'capture'); assert.equal(L.nextMode('capture'), 'go');
  // Do mode: a POST action is accepted only from the allowlist; nothing else can be aimed at a form.
  for (const ok of ['/tasks/7/complete', '/tasks/123/complete', '/health/water', '/health/training/sync']) assert.equal(L.safePostAction(ok), ok, ok);
  for (const bad of ['//evil.example', '//evil.example/health/water', '/tasks/1/delete', '/tasks/1/archive', '/tasks/x/complete', '/tasks//complete', '/tasks/1/complete/', '/tasks/1/complete?x=1', '/tasks/1/complete#x', '/health/water/undo', '/health/water\n', '/Health/water', 'javascript:alert(1)', 'https://evil.example/health/water', '/backup', '/admin/restart', '', null, undefined, 5, {}]) {
    assert.equal(L.safePostAction(bad), '', 'rejects ' + String(bad));
  }
  same(L.cleanFields({occurrence_date: '2026-10-12'}), {occurrence_date: '2026-10-12'});
  same(L.cleanFields({occurrence_date: '2026-10-12', return_to: '//evil.example', status: 'completed', action: '/x'}), {occurrence_date: '2026-10-12'});
  same(L.cleanFields({occurrence_date: 'tomorrow'}), {}); same(L.cleanFields({occurrence_date: '2026-10-12x'}), {}); same(L.cleanFields({return_to: '/x'}), {});
  same(L.cleanFields(null), {}); same(L.cleanFields('x'), {}); same(L.cleanFields([]), {});
  const cc = L.cleanCommands({commands: [
    {label: 'New task', meta: 'Open', kind: 'link', href: '/tasks/new'},
    {label: 'Evil link', kind: 'link', href: '//evil.example'},
    {label: 'JS link', kind: 'link', href: 'javascript:alert(1)'},
    {label: 'Add a bottle of water', kind: 'post', action: '/health/water', confirm: 'Log one bottle?'},
    {label: 'Complete: x', kind: 'post', action: '/tasks/4/complete', fields: {occurrence_date: '2026-10-12', return_to: '//evil.example'}, confirm: 'Done?'},
    {label: 'Delete everything', kind: 'post', action: '/tasks/4/delete'},
    {label: 'Backup now', kind: 'post', action: '/admin/backup'},
    {label: 'Unknown kind', kind: 'script', action: '/health/water'},
    {label: 'Sync Hevy now', kind: 'post', disabledReason: 'Hevy not connected', action: '/evil'},
    {kind: 'link', href: '/x'}, null, 'str']});
  same(cc.map(c => c.label), ['New task', 'Add a bottle of water', 'Complete: x', 'Sync Hevy now']);
  same(cc[2].fields, {occurrence_date: '2026-10-12'});
  assert.equal(cc[3].kind, 'disabled'); assert.equal(cc[3].action, '', 'a disabled command carries no action');
  same(L.cleanCommands(null), []); same(L.cleanCommands({commands: 'x'}), []);
  assert.equal(L.cleanCommands({commands: Array.from({length: 50}, () => ({label: 'a', kind: 'link', href: '/a'}))}).length, 20);
  // The confirm step is a real <form method=post> for allowlisted actions only, with Confirm and Cancel.
  const mk = t => ({tag: t, attrs: {}, children: [], dataset: {}, className: '', textContent: '', setAttribute(k, v) { this.attrs[k] = String(v); }, appendChild(c) { this.children.push(c); return c; }});
  const fdoc = {createElement: mk};
  assert.equal(L.buildConfirmForm(fdoc, {kind: 'post', action: '//evil.example'}), null);
  assert.equal(L.buildConfirmForm(fdoc, {kind: 'post', action: '/tasks/1/delete'}), null);
  assert.equal(L.buildConfirmForm(fdoc, {kind: 'link', action: '/health/water'}), null);
  assert.equal(L.buildConfirmForm(fdoc, {kind: 'disabled', action: '/health/water'}), null);
  assert.equal(L.buildConfirmForm(fdoc, null), null);
  const f = L.buildConfirmForm(fdoc, {kind: 'post', action: '/tasks/4/complete', fields: {occurrence_date: '2026-10-12', return_to: '//evil.example', evil: 'x'}, confirm: 'Mark it done?', label: 'Complete: x'});
  assert.equal(f.tag, 'form'); assert.equal(f.attrs.method, 'post'); assert.equal(f.attrs.action, '/tasks/4/complete');
  const hidden = f.children.filter(c => c.tag === 'input');
  same(hidden.map(h => [h.attrs.type, h.attrs.name, h.attrs.value]), [['hidden', 'occurrence_date', '2026-10-12'], ['hidden', 'from_launcher', '1']]);
  const btns = f.children.find(c => c.tag === 'div').children;
  same(btns.map(b => [b.attrs.type, b.textContent]), [['submit', 'Confirm'], ['button', 'Cancel']]);
  assert.equal(f.children.find(c => c.tag === 'p').textContent, 'Mark it done?');
  // Enter never creates in Go, with or without results; Capture submits only with a title.
  assert.equal(L.enterAction('go', false, 'buy milk'), 'none');
  assert.equal(L.enterAction('go', false, ''), 'none');
  assert.equal(L.enterAction('go', true, 'buy milk'), 'open');
  assert.equal(L.enterAction('go', true, 'garden', true), 'defer', 'stale results never open');
  assert.equal(L.enterAction('go', false, 'garden', true), 'defer');
  assert.equal(L.enterAction('do', true, ''), 'open'); assert.equal(L.enterAction('do', false, ''), 'none'); assert.equal(L.enterAction('do', true, '', true), 'defer');
  assert.equal(L.enterAction('capture', true, 'x', true), 'submit');
  assert.equal(L.enterAction('capture', false, 'buy milk'), 'submit');
  assert.equal(L.enterAction('capture', true, '  '), 'none');
  // Arrow keys wrap and an empty list has no selection.
  assert.equal(L.step(-1, 1, 3), 0); assert.equal(L.step(2, 1, 3), 0); assert.equal(L.step(0, -1, 3), 2); assert.equal(L.step(-1, -1, 3), 2); assert.equal(L.step(0, 1, 0), -1);
  // Capture chips.
  same({...L.parseCapture('Call Sam tomorrow !high', '2026-10-12', '2026-10-13')}, {title: 'Call Sam', due: '2026-10-13', priority: 'high'});
  same({...L.parseCapture('Pay rent today !low', '2026-10-12', '2026-10-13')}, {title: 'Pay rent', due: '2026-10-12', priority: 'low'});
  same({...L.parseCapture('Plain', 'a', 'b')}, {title: 'Plain', due: '', priority: ''});
  // The shell no longer carries the old palette, and the new script ships with the page and the worker.
  assert(!/initCommandPalette/.test(fs.readFileSync('web/static/js/app.js', 'utf8')), 'old palette removed from app.js');
  assert(/launcher\.js\?v=/.test(fs.readFileSync('web/static/service-worker.js', 'utf8')), 'launcher.js is precached');
  // GYST-168: the origin sends no-store and the worker never runtime-caches such a response, so the font is
  // available offline only if install precaches it, under the exact URL the @font-face asks for.
  const fontUrl = /url\("([^"]+\.woff2[^"]*)"\)/.exec(fs.readFileSync('web/static/css/ui-tokens.css', 'utf8'))[1];
  const shell = JSON.parse(/const SHELL = (\[.*?\]);/s.exec(fs.readFileSync('web/static/service-worker.js', 'utf8'))[1]);
  assert(shell.includes(fontUrl), 'the font URL in @font-face is in the service worker SHELL: ' + fontUrl);
}
// Launcher v2 race checks: drives the real launcher.js in a fake DOM with fake timers and a fetch the test answers by hand.
async function launcherRaceChecks() {
  const src = fs.readFileSync('web/static/js/launcher.js', 'utf8');
  const strip = s => s.slice(1, -1);
  let clicked = [], submitted = 0;
  function el(tag) {
    const e = {tag, attrs: {}, children: [], listeners: {}, dataset: {}, hidden: false, value: '', className: '', id: '', textContent: '', href: '', target: '',
      classList: {set: new Set(), add(c) { this.set.add(c); }, remove(c) { this.set.delete(c); }},
      setAttribute(k, v) { this.attrs[k] = String(v); },
      getAttribute(k) { return k === 'href' ? this.href : this.attrs[k]; },
      removeAttribute(k) { delete this.attrs[k]; },
      addEventListener(t, f) { (this.listeners[t] ||= []).push(f); },
      dispatch(t, ev) { ev = Object.assign({type: t, preventDefault() {}, target: this, currentTarget: this}, ev); (this.listeners[t] || []).forEach(f => f(ev)); return ev; },
      appendChild(c) { c.parent = this; this.children.push(c); return c; },
      removeChild(c) { this.children.splice(this.children.indexOf(c), 1); },
      get firstChild() { return this.children[0] || null; },
      focus() {}, querySelector() { return null; }, isConnected: true, scrollIntoView() {}, requestSubmit() { submitted++; },
      closest() { let n = this; while (n) { if (n.className === 'launcher-item') return n; n = n.parent; } return null; },
      click() { clicked.push(this.href); let n = this; while (n) { (n.listeners.click || []).forEach(f => f({target: this, preventDefault() {}})); n = n.parent; } }};
    return e;
  }
  const confirmBox = el('div'), input = el('input'), results = el('div'), form = el('form'), title = el('input'), date = el('input'), relative = el('input'), priority = el('select'), ret = el('input'), status = el('p'), closeBtn = el('button');
  const goBtn = el('button'), doBtn = el('button'), capBtn = el('button'); goBtn.dataset.launcherMode = 'go'; doBtn.dataset.launcherMode = 'do'; capBtn.dataset.launcherMode = 'capture';
  const goPanel = el('div'), capPanel = el('div'); goPanel.dataset.launcherPanel = 'go'; capPanel.dataset.launcherPanel = 'capture';
  const palette = el('dialog'); palette.open = false; palette.dataset.today = '2026-10-12'; palette.dataset.tomorrow = '2026-10-13';
  palette.showModal = function () { this.open = true; };
  palette.close = function () { this.open = false; this.dispatch('close'); };
  const byName = {'data-command-search': input, 'data-command-results': results, 'data-quick-task': form, 'data-quick-title': title, 'data-quick-date': date, 'data-quick-relative': relative, 'data-quick-priority': priority, 'data-command-return': ret, 'data-launcher-status': status, 'data-command-close': closeBtn, 'data-do-confirm': confirmBox};
  palette.querySelector = s => byName[strip(s)] || null;
  palette.querySelectorAll = s => strip(s) === 'data-launcher-mode' ? [goBtn, doBtn, capBtn] : strip(s) === 'data-launcher-panel' ? [goPanel, capPanel] : [];
  const opener = el('button');
  const fakeDoc = {readyState: 'complete', activeElement: opener, querySelector: s => strip(s) === 'data-command-palette' ? palette : null, querySelectorAll: s => strip(s) === 'data-command-open' ? [opener] : [], createElement: t => el(t), addEventListener() {}};
  let now = 0, timers = [], tid = 0;
  const fakeSetTimeout = (f, ms) => { tid++; timers.push({id: tid, at: now + ms, f}); return tid; };
  const fakeClearTimeout = id => { timers = timers.filter(t => t.id !== id); };
  const inflight = [];
  const fakeFetch = (url, init) => new Promise((res, rej) => {
    urls.push([url, init]); inflight.push({q: decodeURIComponent(url.split('q=')[1]), res});
    if (init.signal) init.signal.addEventListener('abort', () => { const e = new Error('aborted'); e.name = 'AbortError'; rej(e); });
  });
  const urls = []; const same = (a, b) => assert.equal(JSON.stringify(a), JSON.stringify(b));
  const reply = (q, groups) => { const i = inflight.findIndex(r => r.q === q); if (i < 0) return false; inflight.splice(i, 1)[0].res({status: 200, ok: true, json: () => ({groups})}); return true; };
  const answer = (q, external) => reply(q, q ? [{label: 'Top hit', items: [{label: 'Hit for ' + q, href: external ? 'https://example.com/' + q : '/hit/' + q, external: !!external}]}] : []);
  const flush = () => new Promise(r => setImmediate(r));
  async function advance(ms) { const end = now + ms; for (;;) { timers.sort((a, b) => a.at - b.at); const t = timers[0]; if (!t || t.at > end) break; timers.shift(); now = t.at; t.f(); await flush(); } now = end; await flush(); }
  const sandbox = {document: fakeDoc, fetch: fakeFetch, setTimeout: fakeSetTimeout, clearTimeout: fakeClearTimeout, AbortController, localStorage: {getItem() { return null; }, setItem() {}}, location: {pathname: '/today', search: '', hash: ''}, Array, JSON, String, Math, Date, Error};
  sandbox.window = sandbox; sandbox.globalThis = sandbox;
  vm.runInNewContext(src, sandbox);
  const type = v => { input.value = v; input.dispatch('input'); };
  const key = k => input.dispatch('keydown', {key: k});
  const got = () => clicked.join(',') || '(nothing)';
  async function reopen() { if (palette.open) palette.close(); inflight.length = 0; timers = []; clicked = []; submitted = 0; opener.dispatch('click'); await flush(); answer(''); await flush(); }
  const is = (label, want) => assert.equal(got(), want, label + ': opened ' + got());

  await reopen();
  type('gar'); key('Enter'); await flush(); answer('gar'); await flush();
  is('Enter inside the debounce with nothing in flight opens the current top hit', '/hit/gar');
  // The reviewer's race: "g" in flight, user types "ga", the "g" answer lands, Enter.
  await reopen();
  type('g'); await advance(130); type('ga'); await advance(20);
  answer('g'); await flush(); key('Enter'); await flush();
  is('an older answer must not open', '(nothing)');
  await advance(200); answer('ga'); await flush();
  is('the current query hit opens once it renders', '/hit/ga');
  await reopen();
  type('g'); await advance(130); type('ga'); await advance(20);
  key('Enter'); answer('g'); await flush();
  is('Enter before the older answer', '(nothing)');
  await advance(200); answer('ga'); await flush();
  is('then only the current hit', '/hit/ga');
  await reopen();
  type('ab'); key('Enter'); type('abc'); answer('ab'); await flush();
  is('Enter then more typing opens nothing', '(nothing)');
  await advance(200); answer('abc'); await flush();
  is('and no second Enter means still nothing', '(nothing)');
  await reopen();
  type('xy'); key('Enter'); palette.dispatch('keydown', {key: 'Escape'}); answer('xy'); await flush();
  is('Escape while deferred', '(nothing)'); assert.equal(palette.open, false);
  await reopen();
  type('zz'); key('Enter'); key('Tab'); key('Tab'); answer('zz'); await flush();
  is('Tab to Capture while deferred', '(nothing)'); assert.equal(submitted, 0);
  await reopen();
  type('qq'); key('Enter'); type('+qq'); answer('qq'); await flush();
  is('plus to Capture while deferred', '(nothing)'); assert.equal(submitted, 0);
  // GYST-248 c22: Today and Tomorrow travel as a relative intent the server resolves at save time;
  // picking a date by hand clears it so the chosen date is saved as typed.
  await reopen();
  assert.equal(relative.value, 'today', 'a fresh launcher saves Today as a relative choice');
  type('+Call Sam tomorrow'); await flush();
  assert.equal(date.value, '2026-10-13'); assert.equal(relative.value, 'tomorrow');
  type('Call Sam today'); assert.equal(relative.value, 'today');
  date.value = '2026-10-20'; date.dispatch('change');
  assert.equal(relative.value, '', 'an explicit date ends the relative intent');
  type('Call Sam'); assert.equal(relative.value, '', 'typing without a chip does not bring it back');
  await reopen();
  assert.equal(relative.value, 'today', 'reopening resets it');
  await reopen();
  type('nomatch'); key('Enter'); reply('nomatch', []); await flush();
  is('empty answer', '(nothing)'); assert.equal(submitted, 0);
  await reopen();
  type('app'); key('Enter'); answer('app', true); await flush();
  is('a deferred Enter never opens an external new-tab link', '(nothing)');
  // Do mode: '>' asks the server for the fixed commands (GET only); a POST command opens the confirm step and posts nothing.
  await reopen();
  urls.length = 0;
  type('>'); await flush();
  assert(urls.some(([u]) => u.startsWith('/api/search?mode=do&q=')), 'Do mode asks for mode=do');
  assert.equal(input.attrs['aria-label'], 'Filter commands'); assert.equal(input.value, '', '> is not part of the filter');
  const doReply = cmds => { const i = inflight.findIndex(r => r.q === ''); inflight.splice(i, 1)[0].res({status: 200, ok: true, json: () => ({commands: cmds})}); };
  doReply([
    {id: 'new-task', label: 'New task', meta: 'Open', kind: 'link', href: '/tasks/new'},
    {id: 'water', label: 'Add a bottle of water', meta: 'Health', kind: 'post', action: '/health/water', confirm: 'Log one bottle of water for today?'},
    {id: 'bad', label: 'Delete all', meta: '', kind: 'post', action: '/tasks/1/delete', confirm: 'x'},
    {id: 'sync', label: 'Sync Hevy now', meta: 'Training', kind: 'post', disabledReason: 'Hevy not connected'}]);
  await flush();
  const rows = results.children[0].children.slice(1);
  same(rows.map(r => r.children[0].textContent), ['New task', 'Add a bottle of water', 'Sync Hevy now']);
  assert.equal(rows[0].tag, 'a'); assert.equal(rows[0].href, '/tasks/new');
  assert.equal(rows[1].tag, 'div'); assert.equal(rows[1].dataset.doPost, '1');
  assert.equal(rows[2].attrs['aria-disabled'], 'true'); assert.equal(rows[2].children[1].textContent, 'Hevy not connected');
  const before = urls.length;
  key('ArrowDown'); key('Enter'); await flush();
  assert.equal(confirmBox.hidden, false, 'Enter on a POST command opens the confirm step');
  const cf = confirmBox.children[0];
  assert.equal(cf.attrs.action, '/health/water'); assert.equal(cf.attrs.method, 'post');
  assert.equal(urls.length, before, 'opening the confirm step sends nothing');
  assert(urls.every(([, i]) => !i.method && !i.body), 'no fetch carries a write');
  palette.dispatch('keydown', {key: 'Escape'});
  assert.equal(confirmBox.hidden, true, 'Escape cancels the confirm step'); assert.equal(palette.open, true, 'and keeps the launcher open');
  assert.equal(confirmBox.children.length, 0);
  palette.dispatch('keydown', {key: 'Escape'});
  assert.equal(palette.open, false, 'a second Escape closes the launcher');
  // Typing while the confirm step shows ends it; the list is visible again and Enter/arrows never act on hidden options.
  await reopen();
  type('>'); await flush();
  doReply([{id: 'new-task', label: 'New task', meta: 'Open', kind: 'link', href: '/tasks/new'}, {id: 'water', label: 'Add a bottle of water', meta: 'Health', kind: 'post', action: '/health/water', confirm: 'Log one bottle of water for today?'}]);
  await flush();
  key('ArrowDown'); key('Enter'); await flush();
  assert.equal(confirmBox.hidden, false); assert.equal(results.hidden, true);
  clicked = [];
  key('Enter'); key('ArrowUp'); key('Enter');
  assert.equal(clicked.length, 0, 'Enter never acts on hidden options while confirming');
  assert.equal(confirmBox.hidden, false, 'Enter does not re-open or alter the confirm step');
  type('x'); await flush();
  assert.equal(confirmBox.hidden, true, 'typing closes the confirm step'); assert.equal(confirmBox.children.length, 0);
  assert.equal(results.hidden, false, 'the list is visible again');
  type(''); await flush(); doReply([{id: 'new-task', label: 'New task', meta: 'Open', kind: 'link', href: '/tasks/new'}]);
  await flush();
  assert.equal(results.hidden, false);
  clicked = []; key('Enter'); await flush();
  assert(clicked.length <= 1 && clicked.every(h => h === '/tasks/new' || h === ''), 'Enter acts only on a visible, current option');
  // Appearance buttons never reuse the Go result id prefix.
  const src2 = fs.readFileSync('web/static/js/launcher.js', 'utf8');
  assert(!/b\.id = "launcher-option-"/.test(src2), 'appearance ids have their own prefix');
}
// Day reload (#78, #193): Health Today reloads once the server's day has
// ended (data-day-ends). The device's zone rules are simulated as stale:
// Winnipeg still UTC-06 after 2026-11-01, as before tzdb 2026e. With
// data-day-ends they must not matter; without it the browser fallback runs.
function dayReloadChecks() {
  const code = fs.readFileSync('web/static/js/app.js', 'utf8');
  const RealDate = Date;
  function run(attrs, now) {
    const clock = {now: RealDate.parse(now)}, docEvents = {}, winEvents = {};
    let reloads = 0;
    class FakeDate extends RealDate {
      constructor(...args) { if (args.length) super(...args); else super(clock.now); }
      static now() { return clock.now; }
    }
    const staleIntl = {DateTimeFormat: function () {
      return {formatToParts: d => {
        const s = new RealDate(d.getTime() - 6 * 3600e3).toISOString();
        return [{type: 'month', value: s.slice(5, 7)}, {type: 'day', value: s.slice(8, 10)}, {type: 'year', value: s.slice(0, 4)}];
      }};
    }};
    const page = {getAttribute: k => (k in attrs ? attrs[k] : null)};
    const sandbox = {
      document: {readyState: 'complete', visibilityState: 'visible', querySelector: sel => (sel === '[data-day-page]' ? page : null), querySelectorAll: () => [], addEventListener: (n, f) => { docEvents[n] = f; }},
      Date: FakeDate, Intl: staleIntl, URL, location: {href: 'https://gyst.test/health', reload: () => { reloads++; }},
      history: {state: null, replaceState() {}}, navigator: {onLine: true}, setTimeout: () => 0, clearTimeout() {}, // the deadline timer is covered in dayRolloverChecks; a real one would outlive this run
      addEventListener: (n, f) => { winEvents[n] = f; },
    };
    sandbox.window = sandbox;
    vm.runInNewContext(code, sandbox);
    return {
      resume(at) { if (at) clock.now = RealDate.parse(at); docEvents.visibilitychange(); return reloads; },
      pageshow() { winEvents.pageshow({persisted: true}); return reloads; },
    };
  }
  const tz = 'America/Winnipeg';
  // A Nov 1 page left open past midnight (00:30 Nov 2, UTC-05): stale rules
  // still say Nov 1, but the day has ended, so it reloads.
  let p = run({'data-day-page': '2026-11-01', 'data-day-tz': tz, 'data-day-ends': '2026-11-02T05:00:00Z'}, '2026-11-02T04:59:59Z');
  assert.equal(p.resume(), 0, 'reloaded before the day ended');
  assert.equal(p.resume('2026-11-02T05:30:00Z'), 1, 'yesterday stayed on screen after the day ended');
  // The fresh Nov 2 page at 00:30: stale rules say Nov 1, but no reload.
  p = run({'data-day-page': '2026-11-02', 'data-day-tz': tz, 'data-day-ends': '2026-11-03T05:00:00Z'}, '2026-11-02T05:30:00Z');
  assert.equal(p.resume(), 0, 'stale device rules forced a reload');
  assert.equal(p.pageshow(), 0, 'stale device rules forced a reload on pageshow');
  assert.equal(p.resume('2026-11-03T05:00:00Z'), 1, 'no reload at the end of the day');
  // Without data-day-ends (no server day, render tests) the browser's own
  // reading of the app timezone still drives the reload.
  for (const ends of [undefined, '']) {
    const attrs = {'data-day-page': '2026-11-01', 'data-day-tz': tz};
    if (ends !== undefined) attrs['data-day-ends'] = ends;
    p = run(attrs, '2026-11-02T05:30:00Z');
    assert.equal(p.resume(), 0, 'fallback reloaded while the browser still reads Nov 1');
    assert.equal(p.resume('2026-11-02T07:00:00Z'), 1, 'fallback did not reload on the browser\'s next day');
  }
}

// GYST-248 c21, c23 to c25, c28: rollover of the current-day views. app.js runs in a fake DOM with a
// manual clock and manual timers; dates are synthetic.
function dayRolloverChecks() {
  const code = fs.readFileSync('web/static/js/app.js', 'utf8');
  const RealDate = Date;
  function make(attrs, now, opts = {}) {
    const clock = {now: RealDate.parse(now)}, docEvents = {}, winEvents = {}, timers = [], body = {children: [], appendChild(c) { this.children.push(c); return c; }};
    let reloads = 0, visible = true, dialogOpen = !!opts.dialogOpen, fields = opts.fields || [], replaced = null;
    class FakeDate extends RealDate {
      constructor(...a) { if (a.length) super(...a); else super(clock.now); }
      static now() { return clock.now; }
    }
    const el = tag => ({tag, children: [], attrs: {}, listeners: {}, className: '', textContent: '', setAttribute(k, v) { this.attrs[k] = v; },
      appendChild(c) { this.children.push(c); return c; }, addEventListener(n, f) { this.listeners[n] = f; }});
    const page = attrs ? {getAttribute: k => (k in attrs ? attrs[k] : null)} : null;
    const sandbox = {
      document: {readyState: 'complete', get visibilityState() { return visible ? 'visible' : 'hidden'; }, body, createElement: el,
        querySelector: sel => (sel === '[data-day-page]' ? page : sel === 'dialog[open]' ? (dialogOpen ? {} : null) : null),
        querySelectorAll: sel => (sel === 'input, textarea' ? fields : []), addEventListener: (n, f) => { (docEvents[n] ||= []).push(f); }},
      Date: FakeDate, Intl, URL,
      location: {href: opts.href || 'https://gyst.test/today', reload: () => { reloads++; }},
      history: {state: null, replaceState(a, b, u) { replaced = u; }}, navigator: {onLine: true},
      setTimeout: (f, ms) => { timers.push({f, ms, live: true}); return timers.length; }, clearTimeout: id => { if (timers[id - 1]) timers[id - 1].live = false; },
      addEventListener: (n, f) => { winEvents[n] = f; },
    };
    sandbox.window = sandbox;
    vm.runInNewContext(code, sandbox);
    const form = (inputs, inMain = true) => ({dataset: {}, querySelector: () => inputs, closest: () => (inMain ? {} : null)});
    return {
      docEvents, winEvents, timers, body, sandbox,
      reloads: () => reloads, replaced: () => replaced, live: () => timers.filter(t => t.live),
      at(t) { clock.now = RealDate.parse(t); },
      show(v) { visible = v; (docEvents.visibilitychange || []).forEach(f => f()); },
      dialog(v) { dialogOpen = v; }, type(v) { fields = v; },
      submit(inputs, inMain) { let prevented = false, stopped = false; for (const f of docEvents.submit || []) { if (stopped) break; f({target: form(inputs, inMain), preventDefault() { prevented = true; }, stopImmediatePropagation() { stopped = true; }}); } return prevented; },
    };
  }
  const tz = 'America/Winnipeg';
  const attrs = {'data-day-page': '2026-11-02', 'data-day-tz': tz, 'data-day-ends': '2026-11-03T06:00:00Z'};

  // c21: left in the foreground, the page rolls over at the server's instant (here a 25-hour day
  // after a fall-back), not one hour earlier by the device's own rules (c23).
  let p = make(attrs, '2026-11-03T04:00:00Z');
  assert.equal(p.reloads(), 0);
  const armed = p.live();
  assert.equal(armed.length, 1, 'one deadline timer while visible');
  assert.equal(armed[0].ms, RealDate.parse('2026-11-03T06:00:00Z') - RealDate.parse('2026-11-03T04:00:00Z') + 250);
  p.at('2026-11-03T05:59:59Z'); p.show(true);
  assert.equal(p.reloads(), 0, 'no rollover before the server instant, whatever the device zone says');
  p.at('2026-11-03T06:00:00Z'); armed[0].f();
  assert.equal(p.reloads(), 1, 'the deadline timer reloads at the server instant');
  // Hidden pages hold no timer; showing re-checks.
  p = make(attrs, '2026-11-03T04:00:00Z'); p.show(false);
  assert.equal(p.live().length, 0, 'a hidden page holds no timer');
  p.at('2026-11-03T07:00:00Z'); p.show(true);
  assert.equal(p.reloads(), 1, 'showing a page after the deadline reloads');
  // Shown (restored) after the day has already ended: it reloads at initialization.
  p = make(attrs, '2026-11-03T06:30:00Z');
  assert.equal(p.reloads(), 1, 'a page that is already stale reloads when it initializes');
  // Fallback without data-day-ends never reloads at initialization (no reload loop on stale zone rules).
  p = make({'data-day-page': '2026-11-01', 'data-day-tz': tz}, '2026-11-03T06:30:00Z');
  assert.equal(p.reloads(), 0);

  // c21: a covered submit after the deadline is stopped before it saves; fresh and uncovered ones pass.
  p = make(attrs, '2026-11-03T05:59:00Z');
  assert.equal(p.submit({name: 'occurrence_date'}), false, 'a fresh covered submit goes through');
  p.at('2026-11-03T06:00:01Z');
  assert.equal(p.submit(null), false, 'a form with no day field is not a current-day action');
  assert.equal(p.reloads(), 0);
  assert.equal(p.submit({name: 'occurrence_date'}, false), false, 'a form outside the page is left alone');
  assert.equal(p.submit({name: 'occurrence_date'}), true, 'a stale covered submit is stopped');
  assert.equal(p.reloads(), 1, 'and the page reloads to the new day');

  // c24: a page with no opt-in marker (an explicitly dated view) has no timers, listeners or reloads.
  p = make(null, '2026-11-03T06:30:00Z');
  assert.equal(p.reloads(), 0); assert.equal(p.timers.length, 0);
  p.show(true); p.at('2026-11-04T06:30:00Z'); p.show(true);
  assert.equal(p.submit({name: 'occurrence_date'}), false); assert.equal(p.reloads(), 0, 'an unmarked view is never reloaded or gated');

  // c25: an open sheet keeps the page; the notice offers Refresh; the stale submit is refused.
  p = make(attrs, '2026-11-03T05:59:00Z', {dialogOpen: true});
  p.at('2026-11-03T06:01:00Z'); p.show(true);
  assert.equal(p.reloads(), 0, 'an open sheet blocks the reload');
  assert.equal(p.body.children.length, 1, 'one notice');
  p.show(true);
  assert.equal(p.body.children.length, 1, 'the notice is not duplicated');
  assert.equal(p.submit({name: 'occurrence_date'}), true, 'a stale current-day submit is refused with a sheet open');
  assert.equal(p.reloads(), 0);
  const refresh = p.body.children[0].children.find(c => c.tag === 'button');
  assert.equal(refresh.textContent, 'Refresh');
  p.dialog(false); p.show(true);
  assert.equal(p.reloads(), 1, 'once the sheet is closed the page refreshes normally');
  // Typed text in a field is a draft too; a field left as rendered is not.
  p = make(attrs, '2026-11-03T05:59:00Z', {fields: [{type: 'text', value: 'Call Sam', defaultValue: ''}]});
  p.at('2026-11-03T06:01:00Z'); p.show(true);
  assert.equal(p.reloads(), 0, 'typed text blocks the reload'); assert.equal(p.body.children.length, 1);
  p.type([{type: 'text', value: 'Pay rent', defaultValue: 'Pay rent'}, {type: 'hidden', value: 'x', defaultValue: ''}]); p.show(true);
  assert.equal(p.reloads(), 1, 'unchanged and hidden fields are not drafts');
  p.sandbox.window.GystDay && assert.equal(typeof p.sandbox.window.GystDay.stale, 'function');

  // c28: the form-post refusal comes back as ?stale=day; the page says so once and drops the marker.
  p = make(null, '2026-11-03T05:59:00Z', {href: 'https://gyst.test/health/training?stale=day'});
  assert.equal(p.body.children.length, 1, 'the stale-day notice shows on the destination');
  assert(/nothing was saved/.test(p.body.children[0].textContent));
  assert.equal(p.replaced(), '/health/training', 'the marker leaves the address');
  p = make(null, '2026-11-03T05:59:00Z', {href: 'https://gyst.test/health/training'});
  assert.equal(p.body.children.length, 0, 'no notice without the marker');
}

// GYST-185: Off / On for every GYST alert on this device. Tabs are separate contexts that share one
// localStorage and one pushManager, like two tabs of a browser. Endpoints are fictional (push.example).
async function deviceAlertChecks() {
  const code = fs.readFileSync('web/static/js/app.js', 'utf8');
  const flush = async () => { for (let i = 0; i < 12; i++) await new Promise(r => setImmediate(r)); };
  function el() {
    return {hidden: false, disabled: false, textContent: '', dataset: {}, listeners: {}, children: {},
      addEventListener(t, f) { (this.listeners[t] ||= []).push(f); }, fire(t, ev) { (this.listeners[t] || []).forEach(f => f(ev || {})); },
      querySelector(sel) { return this.children[sel] || null; }};
  }
  function row() {
    const r = el();
    r.children['[data-device-alerts-status]'] = el(); r.children['[data-device-alerts-note]'] = el();
    r.children['[data-device-alerts-off]'] = el(); r.children['[data-device-alerts-on]'] = el();
    return r;
  }
  const status = r => r.children['[data-device-alerts-status]'].textContent;
  const note = r => r.children['[data-device-alerts-note]'].textContent;
  const offBtn = r => r.children['[data-device-alerts-off]'];
  const onBtn = r => r.children['[data-device-alerts-on]'];
  function world(opts = {}) {
    const w = {sub: null, calls: [], marker: undefined, permission: opts.permission || 'granted', unsubscribeResult: true, unsubscribeCount: 0,
      deleteReply: () => ({ok: true, status: 204}), postReply: () => ({ok: true, status: 201}), vapidOk: true, requestCount: 0, holdPost: null, storageThrows: !!opts.storageThrows, tabs: []};
    w.items = {}; w.hooks = [];
    Object.defineProperty(w, 'marker', {get: () => w.items['gyst-push-device'], set: v => { if (v === undefined) delete w.items['gyst-push-device']; else w.items['gyst-push-device'] = String(v); }});
    w.store = {
      getItem(k) { if (w.storageThrows) throw new Error('storage unavailable'); const v = w.items[k] === undefined ? null : w.items[k]; if (k === 'gyst-push-device' && v === 'off' && w.hooks.length) w.hooks.shift()(); return v; },
      setItem(k, v) { if (w.storageThrows) throw new Error('storage unavailable'); w.items[k] = String(v); },
      removeItem(k) { if (w.storageThrows) throw new Error('storage unavailable'); delete w.items[k]; },
    };
    w.rows = new Set(); w.held = new Set(); w.webLocks = !!opts.webLocks; w.clockNow = undefined; // the server's push_subscriptions, by endpoint
    w.mkSub = endpoint => ({endpoint, toJSON() { return {endpoint, keys: {p256dh: 'k', auth: 'a'}}; },
      unsubscribe: async () => { w.unsubscribeCount++; if (w.unsubscribeResult === 'throw') throw new Error('x'); if (w.unsubscribeResult) w.sub = null; return w.unsubscribeResult; }});
    w.pushManager = {getSubscription: async () => w.sub, subscribe: async () => { if (w.holdSubscribe) { await w.holdSubscribe; if (w.subscribeFails) throw new Error('subscribe failed'); } w.sub = w.mkSub('https://push.example/device-a'); return w.sub; }};
    w.fetch = async (url, init = {}) => {
      const method = init.method || 'GET'; w.calls.push([method, url, init.body]);
      if (url === '/api/push/vapid-key') return w.vapidOk ? {ok: true, status: 200, json: async () => ({publicKey: 'AAAA'})} : {ok: false, status: 404};
      if (method === 'DELETE') { const r = w.deleteReply(); if (r === 'commitThrow') { w.rows.delete(JSON.parse(init.body).endpoint); throw new Error('response lost'); } if (r === 'throw') throw new Error('network'); if (r.ok) w.rows.delete(JSON.parse(init.body).endpoint); return r; }
      if (method === 'POST') { if (w.holdPost) await w.holdPost; const r = w.postReply(); if (r === 'commitThrow') { w.rows.add(JSON.parse(init.body).endpoint); throw new Error('response lost'); } if (r === 'throw') throw new Error('network'); if (r.ok) w.rows.add(JSON.parse(init.body).endpoint); return r; }
      throw new Error('unexpected ' + method + ' ' + url);
    };
    w.tab = (rowCount = 1, today = null) => {
      const rows = Array.from({length: rowCount}, row), winEvents = {};
      class ClockDate extends Date { constructor(...a) { if (a.length) super(...a); else super(w.clockNow ?? Date.now()); } static now() { return w.clockNow ?? Date.now(); } }
      const locks = w.webLocks ? {request: async (name, opts, cb) => { if (w.held.has(name)) return cb(null); w.held.add(name); try { return await cb({name}); } finally { w.held.delete(name); } }} : undefined;
      const notifications = [];
      function Notification() { notifications.push([...arguments]); }
      Object.defineProperty(Notification, 'permission', {get: () => w.permission});
      Notification.requestPermission = async () => { w.requestCount++; w.permission = 'granted'; return 'granted'; };
      const sandbox = {
        document: {readyState: 'complete', visibilityState: 'visible', querySelector: sel => sel === '[data-prayer-audio]' && today ? today.audio : null, querySelectorAll: sel => sel === '[data-device-alerts]' ? rows : sel === '[data-next-prayer]' && today ? [today.hero] : sel === '[data-prayer-at]' && today ? [today.item] : [], addEventListener() {}},
        navigator: {serviceWorker: {ready: Promise.resolve({pushManager: w.pushManager})}, onLine: true, locks},
        PushManager: (today && today.noPush) ? undefined : function () {}, Notification, localStorage: w.store, fetch: w.fetch, JSON, Promise, Date: ClockDate, URL, Uint8Array, atob, setTimeout, clearTimeout, setInterval() {}, clearInterval() {},
        history: {state: null, replaceState() {}}, location: {href: 'https://gyst.test/settings', reload() {}},
        addEventListener: (n, f) => { winEvents[n] = f; },
      };
      if (sandbox.PushManager === undefined) delete sandbox.PushManager;
      sandbox.window = sandbox; sandbox.sessionStorage = {getItem: () => null, setItem() {}};
      if (today) { sandbox.Date = today.Date; sandbox.setInterval = (f) => { today.tick = f; }; }
      // window.localStorage must be the shared store; a throwing store has to be survivable at init.
      vm.runInNewContext(code, sandbox);
      const tab = {rows, notifications, sandbox, winEvents, api: sandbox.GYSTDeviceAlerts, storage: () => winEvents.storage({key: 'gyst-push-device'})};
      w.tabs.push(tab);
      return tab;
    };
    return w;
  }
  const deletes = w => w.calls.filter(c => c[0] === 'DELETE');

  // c1: one DELETE with this browser's endpoint only; the server row goes first, then the browser unsubscribes.
  let w = world(); w.sub = w.mkSub('https://push.example/device-a');
  let t = w.tab(); await flush();
  assert.equal(status(t.rows[0]), 'On in this browser. If alerts stop arriving, turn this off and on again.', 'subscription and no marker shows On');
  offBtn(t.rows[0]).fire('click'); await flush();
  assert.equal(deletes(w).length, 1, 'off sends exactly one DELETE');
  assert.equal(deletes(w)[0][1], '/api/push/subscribe'); assert.equal(deletes(w)[0][2], JSON.stringify({endpoint: 'https://push.example/device-a'}));
  assert.equal(w.unsubscribeCount, 1); assert.equal(w.marker, undefined, 'a clean Off leaves no marker');
  assert.match(status(t.rows[0]), /off on this device/);

  // c2: a refused or failed DELETE leaves alerts On and changes nothing.
  w = world(); w.sub = w.mkSub('https://push.example/device-a'); w.deleteReply = () => ({ok: false, status: 500}); t = w.tab(); await flush();
  offBtn(t.rows[0]).fire('click'); await flush();
  assert.equal(w.unsubscribeCount, 0, '500: no unsubscribe'); assert.equal(w.marker, undefined, '500: no marker');
  assert.equal(note(t.rows[0]), 'Could not turn off; alerts are still on.'); assert.equal(offBtn(t.rows[0]).hidden, false, '500: still On, Off offered');
  // A lost response may have committed (round 2 c4): the tab says Not confirmed, never On and never Off, in every tab.
  for (const [label, reply] of [['response lost, server committed', () => 'commitThrow'], ['request never arrived', () => 'throw']]) {
    w = world(); w.sub = w.mkSub('https://push.example/device-a'); w.rows.add('https://push.example/device-a'); w.deleteReply = reply;
    t = w.tab(); const t2 = w.tab(); await flush();
    offBtn(t.rows[0]).fire('click'); await flush();
    assert.match(status(t.rows[0]), /^Not confirmed/, label); assert.match(note(t.rows[0]), /Could not confirm/); assert.equal(w.unsubscribeCount, 0);
    t2.storage(); await flush(); assert.match(status(t2.rows[0]), /^Not confirmed/, label + ': the other tab too'); assert.match(note(t2.rows[0]), /Alerts may still arrive/); assert.doesNotMatch(note(t2.rows[0]), /stopped sending/);
    assert.equal(w.rows.size, reply() === 'commitThrow' ? 0 : 1, label + ': server membership as modelled');
  }
  // c4: signed out (401) never shows Off.
  w = world(); w.sub = w.mkSub('https://push.example/device-a'); w.deleteReply = () => ({ok: false, status: 401}); t = w.tab(); await flush();
  offBtn(t.rows[0]).fire('click'); await flush();
  assert.equal(note(t.rows[0]), 'Sign in again; alerts are still on.'); assert.equal(w.unsubscribeCount, 0); assert.equal(w.marker, undefined);
  assert.equal(offBtn(t.rows[0]).hidden, false);

  // c2 partial Off: the row is gone but the browser kept its subscription. 'off' survives, a reload unsubscribes.
  w = world(); w.sub = w.mkSub('https://push.example/device-a'); w.unsubscribeResult = false; t = w.tab(); await flush();
  offBtn(t.rows[0]).fire('click'); await flush();
  assert.equal(w.marker, 'off'); assert.match(note(t.rows[0]), /Alerts may still arrive/); assert.doesNotMatch(note(t.rows[0]), /stopped sending/); assert.match(status(t.rows[0]), /^Not confirmed/, 'failed cleanup is never Off');
  // Retrying Off and getting 401 keeps Not confirmed (round 2 c4), it never turns into On.
  w.deleteReply = () => ({ok: false, status: 401}); offBtn(t.rows[0]).fire('click'); await flush();
  assert.match(status(t.rows[0]), /^Not confirmed/); assert.match(note(t.rows[0]), /Sign in again/); w.deleteReply = () => ({ok: true, status: 204});
  w.unsubscribeResult = true; const before = w.unsubscribeCount;
  t = w.tab(); await flush();
  assert.equal(w.unsubscribeCount, before + 1, 'reload after a partial Off unsubscribes again'); assert.equal(w.marker, undefined); assert.match(status(t.rows[0]), /off on this device/);
  // A throwing unsubscribe is the same partial Off.
  w = world(); w.sub = w.mkSub('https://push.example/device-a'); w.unsubscribeResult = 'throw'; t = w.tab(); await flush();
  offBtn(t.rows[0]).fire('click'); await flush();
  assert.equal(w.marker, 'off'); assert.match(status(t.rows[0]), /^Not confirmed/);

  // c3: permission already granted, no subscription: on() subscribes and POSTs, never asks again, clears the marker.
  w = world(); w.marker = 'off'; t = w.tab(); await flush();
  assert.equal(w.marker, undefined, 'no subscription: a stale off is cleared'); assert.equal(onBtn(t.rows[0]).hidden, false);
  onBtn(t.rows[0]).fire('click'); await flush();
  assert.equal(w.requestCount, 0, 'never requestPermission when already granted');
  assert.equal(w.calls.filter(c => c[0] === 'POST').length, 1); assert.equal(w.marker, undefined); assert.match(status(t.rows[0]), /^On in this browser/);
  // On after a partial Off: the kept subscription is reused.
  w = world(); w.sub = w.mkSub('https://push.example/device-a'); w.marker = 'off'; w.unsubscribeResult = false;
  t = w.tab(); await flush(); // load tries to unsubscribe, fails, stays off
  onBtn(t.rows[0]).fire('click'); await flush();
  assert.equal(w.marker, undefined); assert.match(status(t.rows[0]), /^On in this browser/);
  // G3 and reload: a POST that fails is Not confirmed, 'pending' stays, a reload never shows On and never unsubscribes.
  w = world(); w.postReply = () => ({ok: false, status: 500}); t = w.tab(); await flush();
  onBtn(t.rows[0]).fire('click'); await flush();
  assert.equal(w.marker, 'pending'); assert.equal(note(t.rows[0]), 'Could not turn on; try again.'); assert.match(status(t.rows[0]), /^Not confirmed/);
  t = w.tab(); await flush(); const subs = w.unsubscribeCount;
  assert.match(status(t.rows[0]), /^Not confirmed/); assert.equal(w.unsubscribeCount, subs); assert.equal(w.marker, 'pending');
  // vapid key 404: nothing subscribes, Not confirmed.
  w = world(); w.vapidOk = false; t = w.tab(); await flush(); onBtn(t.rows[0]).fire('click'); await flush();
  assert.match(status(t.rows[0]), /^Not confirmed/); assert.equal(w.sub, null);
  // default permission asks once.
  w = world({permission: 'default'}); t = w.tab(); await flush(); onBtn(t.rows[0]).fire('click'); await flush();
  assert.equal(w.requestCount, 1); assert.match(status(t.rows[0]), /^On in this browser/);
  // denied: Blocked, no buttons.
  w = world({permission: 'denied'}); t = w.tab(); await flush();
  assert.match(status(t.rows[0]), /Blocked/); assert.equal(offBtn(t.rows[0]).hidden, true); assert.equal(onBtn(t.rows[0]).hidden, true);

  // G1: only on() clears 'pending'. Tab B loads and re-renders while A's on() is mid-flight.
  w = world(); let release; w.holdPost = new Promise(r => { release = r; });
  const A = w.tab(); await flush(); onBtn(A.rows[0]).fire('click'); await flush();
  assert.equal(w.marker, 'pending');
  const B = w.tab(); await flush(); B.storage(); await flush();
  assert.match(status(B.rows[0]), /^Not confirmed/); assert.equal(w.unsubscribeCount, 0, 'B never unsubscribes under A\'s pending'); assert.equal(deletes(w).length, 0);
  release(); await flush();
  assert.match(status(A.rows[0]), /^On in this browser/); assert.equal(w.marker, undefined, 'A clears its own pending');
  B.storage(); await flush(); assert.match(status(B.rows[0]), /^On in this browser/, 'B re-renders On from the marker, no side effects');

  // c2 / G4 (review round 1): A turns On while B turns Off. The lock refuses B, so delivery never goes live under an Off.
  w = world(); w.sub = w.mkSub('https://push.example/device-a'); w.holdPost = new Promise(r => { release = r; });
  const A4 = w.tab(); await flush(); const B4 = w.tab(); await flush();
  w.marker = undefined; onBtn(A4.rows[0]).fire('click'); await flush();
  assert.equal(w.marker, 'pending');
  offBtn(B4.rows[0]).fire('click'); await flush();
  assert.equal(deletes(w).length, 0, 'B is refused while A is mid-action'); assert.match(status(B4.rows[0]), /^Not confirmed/); assert.match(note(B4.rows[0]), /Another tab is changing alerts/);
  w.holdPost = null; release(); await flush();
  assert.match(status(A4.rows[0]), /^On in this browser/); assert.ok(w.rows.has('https://push.example/device-a'));
  B4.storage(); await flush(); assert.match(status(B4.rows[0]), /^On in this browser/, 'B follows the final state');
  assert.equal(offBtn(B4.rows[0]).hidden, false, 'B shows Off before it is clicked');
  offBtn(B4.rows[0]).fire('click'); await flush();
  assert.equal(w.rows.size, 0, 'B can turn Off once A is done'); assert.equal(w.sub, null);

  // Reconcile when the lock was bypassed (no storage lock, or a race): A's POST lands after B's DELETE and 'off'.
  // A deletes the row it re-created and drops the subscription; failing either, it says Not confirmed, never On, and a reload never says Off.
  for (const [label, unsub] of [['cleanup works', true], ['unsubscribe fails', false]]) {
    w = world(); w.holdPost = new Promise(r => { release = r; }); const A5 = w.tab(); await flush();
    onBtn(A5.rows[0]).fire('click'); await flush();
    delete w.items['gyst-push-lock']; w.marker = 'off'; w.unsubscribeResult = unsub; w.holdPost = null; release(); await flush();
    if (unsub) { assert.equal(w.rows.size, 0, label + ': row removed'); assert.equal(w.sub, null); assert.match(status(A5.rows[0]), /off on this device/); assert.equal(w.marker, undefined); }
    else {
      assert.equal(w.rows.size, 0, label + ': row removed'); assert.match(status(A5.rows[0]), /^Not confirmed/); assert.equal(w.marker, 'off');
      const again = w.tab(); await flush(); assert.match(status(again.rows[0]), /^Not confirmed/, 'reload with failed cleanup is never Off'); assert.match(note(again.rows[0]), /Alerts may still arrive/); assert.doesNotMatch(note(again.rows[0]), /stopped sending/);
    }
  }
  // Cleanup DELETE fails too: Not confirmed with the warning kept.
  w = world(); w.holdPost = new Promise(r => { release = r; }); const A6 = w.tab(); await flush();
  onBtn(A6.rows[0]).fire('click'); await flush();
  delete w.items['gyst-push-lock']; w.marker = 'off'; w.deleteReply = () => ({ok: false, status: 500}); w.holdPost = null; release(); await flush();
  assert.match(status(A6.rows[0]), /^Not confirmed/); assert.match(note(A6.rows[0]), /may still arrive/); assert.equal(w.marker, 'off');

  // c4: a failed DELETE keeps an uncertain state uncertain. A turn-on whose POST failed or whose reply was lost, then DELETE 401.
  for (const [label, reply] of [['POST 500', () => ({ok: false, status: 500})], ['lost POST response', () => 'throw']]) {
    w = world(); w.postReply = reply; t = w.tab(); await flush();
    onBtn(t.rows[0]).fire('click'); await flush();
    assert.equal(w.marker, 'pending', label); assert.ok(w.sub, label + ': browser subscription remains');
    w.deleteReply = () => ({ok: false, status: 401}); offBtn(t.rows[0]).fire('click'); await flush();
    assert.match(status(t.rows[0]), /^Not confirmed/, label + ': never On'); assert.match(note(t.rows[0]), /Sign in again/); assert.equal(w.marker, 'pending'); assert.equal(w.unsubscribeCount, 0);
    w.deleteReply = () => ({ok: false, status: 500}); offBtn(t.rows[0]).fire('click'); await flush();
    assert.match(status(t.rows[0]), /^Not confirmed/); assert.match(note(t.rows[0]), /may still be on/);
  }

  // G1 held-subscribe failure: A's browser subscribe is held and then fails. B loads and re-renders meanwhile: no unsubscribe, no DELETE.
  w = world(); w.holdSubscribe = new Promise(r => { release = r; }); w.subscribeFails = true;
  const A7 = w.tab(); await flush(); onBtn(A7.rows[0]).fire('click'); await flush();
  const B7 = w.tab(); await flush(); B7.storage(); await flush(); offBtn(B7.rows[0]).fire('click'); await flush();
  assert.equal(w.unsubscribeCount, 0); assert.equal(deletes(w).length, 0); assert.match(status(B7.rows[0]), /^Not confirmed/);
  release(); await flush();
  assert.match(status(A7.rows[0]), /^Not confirmed/); assert.equal(w.marker, 'pending'); const C7 = w.tab(); await flush(); assert.match(status(C7.rows[0]), /^Not confirmed/, 'a surviving pending marker is never Off, even before a subscription exists');

  // G2 opposing load: A loads with 'off' and a kept subscription; another tab writes 'pending' between A's two reads. A must not unsubscribe.
  w = world(); w.sub = w.mkSub('https://push.example/device-a'); w.marker = 'off'; w.hooks.push(() => { w.marker = 'pending'; });
  t = w.tab(); await flush();
  assert.equal(w.unsubscribeCount, 0, 'pending written before the re-read stops the unsubscribe'); assert.match(status(t.rows[0]), /^Not confirmed/); assert.equal(w.marker, 'pending');

  // GYST-185 r2 c2: A starts On with no subscription and pauses before subscribe. B sees 'pending' and must not say Off.
  // Then A's POST commits but the reply is lost; A writes 'pending' again with the same value, so (real storage semantics)
  // no second storage event fires in B. B must already say Not confirmed, and A must say so while it waits.
  w = world(); w.holdSubscribe = new Promise(r => { release = r; }); w.postReply = () => 'commitThrow';
  const A10 = w.tab(); const B10 = w.tab(); await flush();
  onBtn(A10.rows[0]).fire('click'); await flush();
  assert.match(status(A10.rows[0]), /^Not confirmed/, 'A shows Not confirmed while its turn-on awaits a reply'); assert.equal(w.marker, 'pending'); assert.equal(w.sub, null);
  B10.storage(); await flush();
  assert.match(status(B10.rows[0]), /^Not confirmed/, 'pending without a subscription is not Off'); assert.equal(w.unsubscribeCount, 0); assert.equal(deletes(w).length, 0);
  release(); await flush();
  assert.ok(w.rows.has('https://push.example/device-a'), 'the server committed the POST'); assert.ok(w.sub, 'delivery is live');
  assert.equal(w.marker, 'pending'); // A rewrote the identical value: the browser fires no storage event, so none is sent to B here
  assert.match(status(A10.rows[0]), /^Not confirmed/); assert.match(status(B10.rows[0]), /^Not confirmed/, 'B never saw a second event and still is not Off');
  assert.notEqual(offBtn(B10.rows[0]).hidden, true);

  // GYST-185 r2 c2: the DELETE never reached the server, so the row is still there. A reload must retry it before it
  // drops the subscription, and while it keeps failing both resources stay and the failure stays visible.
  w = world(); w.sub = w.mkSub('https://push.example/device-a'); w.rows.add('https://push.example/device-a'); w.deleteReply = () => 'throw';
  t = w.tab(); await flush(); offBtn(t.rows[0]).fire('click'); await flush();
  assert.equal(w.marker, 'off'); assert.ok(w.rows.size === 1 && w.sub);
  const deletesBefore = deletes(w).length; const R1 = w.tab(); await flush();
  assert.ok(deletes(w).length > deletesBefore, 'reload retries the DELETE'); assert.equal(w.unsubscribeCount, 0, 'no unsubscribe while the DELETE fails');
  assert.ok(w.sub && w.rows.size === 1, 'the subscription and the row both survive'); assert.match(status(R1.rows[0]), /^Not confirmed/); assert.match(note(R1.rows[0]), /Alerts may still arrive/);
  w.deleteReply = () => ({ok: true, status: 204}); const R2 = w.tab(); await flush();
  assert.equal(w.rows.size, 0, 'the retried DELETE removed the row'); assert.equal(w.sub, null, 'then the subscription went'); assert.match(status(R2.rows[0]), /off on this device/); assert.equal(w.marker, undefined);

  // GYST-262 c2: a 401 or 500 reply to the reload retry (not a thrown DELETE) must also keep the subscription and the row.
  for (const code of [401, 500]) {
    w = world(); w.sub = w.mkSub('https://push.example/device-a'); w.rows.add('https://push.example/device-a'); w.marker = 'off'; w.deleteReply = () => ({ok: false, status: code});
    const F1 = w.tab(); await flush();
    assert.equal(deletes(w).length, 1, code + ': one DELETE retried'); assert.equal(w.unsubscribeCount, 0, code + ': no unsubscribe');
    assert.ok(w.sub && w.rows.size === 1, code + ': the subscription and the row both survive'); assert.equal(w.marker, 'off');
    assert.match(status(F1.rows[0]), /^Not confirmed/); assert.match(note(F1.rows[0]), /Alerts may still arrive\. Reload to retry cleanup\./);
    w.deleteReply = () => ({ok: true, status: 204}); const F2 = w.tab(); await flush();
    assert.match(status(F2.rows[0]), /off on this device/); assert.equal(w.rows.size, 0); assert.equal(w.sub, null);
  }

  // GYST-262 c1: On fails before any subscription exists, then Off. The stale 'pending' marker must go, so every later load says Off.
  for (const [label, setup] of [['subscribe throws', w => { w.holdSubscribe = Promise.resolve(); w.subscribeFails = true; }], ['vapid key 404', w => { w.vapidOk = false; }]]) {
    w = world(); setup(w); t = w.tab(); await flush(); onBtn(t.rows[0]).fire('click'); await flush();
    assert.equal(w.marker, 'pending', label); assert.equal(w.sub, null, label);
    const before = deletes(w).length; offBtn(t.rows[0]).fire('click'); await flush();
    assert.equal(deletes(w).length, before, label + ': no DELETE, nothing was posted'); assert.equal(w.unsubscribeCount, 0);
    assert.equal(w.marker, undefined, label + ': the pending marker is cleared'); assert.match(status(t.rows[0]), /off on this device/);
    for (let i = 0; i < 2; i++) { const L = w.tab(); await flush(); assert.match(status(L.rows[0]), /off on this device/, label + ': reload ' + i + ' shows Off'); }
  }

  // Round 2 c2: the fallback lease expires while A's POST is held. B takes the lock, its DELETE lands, its unsubscribe fails.
  // A's late POST re-adds the row and A's cleanup fails. The row and the subscription survive, so no tab may say Off.
  w = world(); w.holdPost = new Promise(r => { release = r; }); w.clockNow = Date.parse('2027-03-01T10:00:00Z');
  const A8 = w.tab(); const B8 = w.tab(); await flush();
  onBtn(A8.rows[0]).fire('click'); await flush(); assert.equal(w.marker, 'pending');
  B8.storage(); await flush(); assert.equal(offBtn(B8.rows[0]).hidden, false, 'B got the pending event and shows Off before it is clicked');
  w.clockNow += 20000; w.unsubscribeResult = false; w.deleteReply = () => ({ok: true, status: 204});
  offBtn(B8.rows[0]).fire('click'); await flush();
  assert.match(status(B8.rows[0]), /^Not confirmed/, 'B never says Off after a failed unsubscribe'); assert.match(note(B8.rows[0]), /Alerts may still arrive/); assert.doesNotMatch(note(B8.rows[0]), /stopped sending/); assert.equal(w.marker, 'off');
  w.deleteReply = () => ({ok: false, status: 500}); w.holdPost = null; release(); await flush();
  assert.ok(w.rows.has('https://push.example/device-a') && w.sub, 'the row and the subscription survive');
  A8.storage(); B8.storage(); await flush();
  assert.match(status(A8.rows[0]), /^Not confirmed/); assert.match(status(B8.rows[0]), /^Not confirmed/);
  for (const r of [A8, B8]) { assert.match(note(r.rows[0]), /may still arrive/); assert.doesNotMatch(note(r.rows[0]), /stopped sending/); }
  const C8 = w.tab(); await flush(); assert.match(status(C8.rows[0]), /^Not confirmed/, 'a fresh load while cleanup keeps failing is not Off'); assert.match(note(C8.rows[0]), /Alerts may still arrive/); assert.doesNotMatch(note(C8.rows[0]), /stopped sending/);
  w.unsubscribeResult = true; w.deleteReply = () => ({ok: true, status: 204}); const D8 = w.tab(); await flush();
  assert.match(status(D8.rows[0]), /off on this device/); assert.equal(w.sub, null, 'cleanup finally removes the subscription');
  // With Web Locks the lease does not matter: B is refused however long A takes.
  w = world({webLocks: true}); w.holdPost = new Promise(r => { release = r; }); w.clockNow = Date.parse('2027-03-01T10:00:00Z');
  const A9 = w.tab(); const B9 = w.tab(); await flush();
  onBtn(A9.rows[0]).fire('click'); await flush(); w.clockNow += 3600e3;
  offBtn(B9.rows[0]).fire('click'); await flush();
  assert.equal(deletes(w).length, 0); assert.match(note(B9.rows[0]), /Another tab is changing alerts/);
  w.holdPost = null; release(); await flush();
  assert.match(status(A9.rows[0]), /^On in this browser/); assert.ok(w.rows.has('https://push.example/device-a'));

  // Two rows stay in sync, a failed DELETE shows the same text on both.
  w = world(); w.sub = w.mkSub('https://push.example/device-a'); t = w.tab(2); await flush();
  w.deleteReply = () => ({ok: false, status: 500}); offBtn(t.rows[0]).fire('click'); await flush();
  assert.equal(note(t.rows[0]), note(t.rows[1])); assert.equal(offBtn(t.rows[1]).disabled, false);
  w.deleteReply = () => ({ok: true, status: 204}); offBtn(t.rows[1]).fire('click'); await flush();
  assert.match(status(t.rows[0]), /off on this device/); assert.match(status(t.rows[1]), /off on this device/); assert.equal(onBtn(t.rows[0]).hidden, false);
  onBtn(t.rows[0]).fire('click'); await flush();
  assert.match(status(t.rows[1]), /^On in this browser/);

  // Storage that throws: Off and On finish and init does not throw.
  w = world({storageThrows: true}); w.sub = w.mkSub('https://push.example/device-a'); t = w.tab(); await flush();
  offBtn(t.rows[0]).fire('click'); await flush(); assert.match(status(t.rows[0]), /off on this device/);
  onBtn(t.rows[0]).fire('click'); await flush(); assert.match(status(t.rows[0]), /^On in this browser/);


  // c6: with the device Off nothing plays or notifies at a prayer instant; after on() it does; an 'off' storage event stops it.
  function todayParts() {
    const clock = {now: Date.parse('2027-03-01T12:00:00Z') - 5000};
    class FakeDate extends Date { constructor(...a) { if (a.length) super(...a); else super(clock.now); } static now() { return clock.now; } }
    const hero = el(), item = el(), audio = el(); let plays = 0;
    item.dataset = {prayerAt: '2027-03-01T12:00:00Z', prayerName: 'Dhuhr'};
    hero.dataset.nextPrayer = '2027-03-01T12:00:00Z';
    hero.children = {'[data-prayer-countdown]': el(), '[data-prayer-enable]': el(), '[data-prayer-test]': el(), '[data-prayer-alert-state]': el()};
    audio.getAttribute = () => 'athan.mp3'; audio.play = () => { plays++; return Promise.resolve(); }; audio.pause = () => {};
    return {clock, Date: FakeDate, hero, item, audio, plays: () => plays, tick: null};
  }
  async function atInstant(today) { today.clock.now = Date.parse('2027-03-01T12:00:00Z') + 200; today.tick(); await flush(); }
  w = world(); w.sub = w.mkSub('https://push.example/device-a'); w.marker = 'off'; w.unsubscribeResult = false;
  let td = todayParts(); t = w.tab(1, td); await flush();
  assert.match(td.hero.children['[data-prayer-alert-state]'].textContent, /Alerts may still arrive/);
  await atInstant(td); assert.equal(td.plays(), 0, 'Off: no sound'); assert.equal(t.notifications.length, 0, 'Off: no notification');
  w = world(); w.sub = w.mkSub('https://push.example/device-a'); td = todayParts(); t = w.tab(1, td); await flush();
  assert.match(td.hero.children['[data-prayer-alert-state]'].textContent, /^Alerts are enabled/);
  w.marker = 'off'; t.storage(); await flush();
  await atInstant(td); assert.equal(td.plays(), 0, 'an off storage event stops the sound'); assert.equal(t.notifications.length, 0);
  w = world(); td = todayParts(); t = w.tab(1, td); await flush(); td.hero.children['[data-prayer-enable]'].fire('click'); await flush();
  const p0 = td.plays(); await atInstant(td); assert.ok(td.plays() > p0, 'after on() it plays at the prayer instant'); assert.equal(t.notifications.length, 1);

  // c6 (review round 1): sound-only after a tap (push unsupported) plays, but never raises a Notification even if permission reads granted.
  w = world(); td = todayParts(); td.noPush = true; t = w.tab(1, td); await flush(); td.hero.children['[data-prayer-enable]'].fire('click'); await flush();
  const q0 = td.plays(); await atInstant(td);
  assert.ok(td.plays() > q0, 'sound-only still plays'); assert.equal(t.notifications.length, 0, 'sound-only creates no Notification');

  // Regression: no device-alerts rows and no next-prayer hero: init still wires everything else and adds no listener.
  w = world(); t = w.tab(0); await flush(); assert.equal(t.winEvents.storage, undefined);
}
// GYST-188 (a4, Jay's answer 30): the offline page is a plain page with Try again, built while the network is down, so it
// carries its own style and icon and nothing that runs or loads: no script, no src, no outside reference, one empty href.
function offlinePage(html) {
  assert.match(html, /<h1>You are offline<\/h1>/);
  assert(html.includes('<a href="">Try again</a>'), 'Try again must link to the page itself');
  assert.match(html, /<style>[\s\S]*prefers-color-scheme:dark[\s\S]*<\/style>/);
  assert.match(html, /<svg /);
  // GYST-225: opt in to page transitions like ui-components.css, or Chrome throws when a page that has it navigates here.
  const flat = html.replace(/\s+/g, '');
  assert(flat.includes('@view-transition{navigation:auto'), 'offline page lacks the view-transition opt-in');
  assert(flat.includes('@media(prefers-reduced-motion:reduce){@view-transition{navigation:none'), 'offline page lacks the reduced-motion rule');
  assert(!/<script|\ssrc=|<link|<img|<iframe|<use|@import|url\(|https?:|\son[a-z]+=/i.test(html), 'the offline page must be inert and self-contained');
  for (const m of html.matchAll(/href="([^"]*)"/g)) assert.equal(m[1], '', 'only the empty href');
  // Aurora's literal pairs (a4 section 4), light and dark.
  for (const lit of ['#F1EFF9','#FFFFFF','#0D0C16','#4D4961','#FDF1E1','#A64C07','#6163F2','#09080F','#13111F','#F3F2F5','#A7A5B6','#33260C','#FCD062','#96A2FE','#0B0D12']) assert(html.includes(lit), 'missing ' + lit);
}
// GYST-188 c5 (spec a3 section 7): signin.js shows the show button and flips the field, and does nothing else.
function signinChecks() {
  const code = fs.readFileSync('web/static/js/signin.js', 'utf8');
  for (const bad of [/\bfetch\b/, /XMLHttpRequest/, /sendBeacon/, /WebSocket/, /EventSource/, /localStorage|sessionStorage|indexedDB/, /document\.cookie/, /innerHTML|outerHTML|insertAdjacentHTML/, /document\.write/, /\beval\b|\bFunction\s*\(/, /setTimeout|setInterval|requestAnimationFrame/, /import\s*\(|importScripts/, /location\s*[.=]|history\./, /\bvalue\b/])
    assert(!bad.test(code), 'signin.js must not use ' + bad);
  assert(code.split('\n').length <= 19, 'signin.js stays short enough to read line by line');
  // GYST-188 review finding: a readable password reached the Chromium profile (Sessions files) and Back.
  // So: autocomplete off while shown; masked again on submit and pagehide, before anything is sent or kept.
  // GYST-215: the typed password is never read, written, copied or left in a global. The stub input counts
  // every read and write of .value, and the globals are compared before and after every event.
  function run(present) {
    // Every registered callback is kept: a browser runs all of them, so a second listener must not hide the first.
    const events = {}, clicks = {}, formEvents = {}, winEvents = {};
    const reg = (store, n, f) => { (store[n] = store[n] || []).push(f); };
    let reads = 0, writes = 0, held = 'fictional-typed-text';
    const button = {hidden: true, attrs: {'aria-pressed': 'false'}, setAttribute(k, v) { this.attrs[k] = v; }, addEventListener(n, f) { reg(clicks, n, f); }};
    const input = {type: 'password', autocomplete: 'current-password', form: {addEventListener: (n, f) => { reg(formEvents, n, f); }}};
    Object.defineProperty(input, 'value', {get() { reads++; return held; }, set(v) { writes++; held = v; }});
    const win = {addEventListener: (n, f) => { reg(winEvents, n, f); }};
    const doc = {
      addEventListener: (n, f) => { reg(events, n, f); },
      querySelector: sel => { assert.equal(sel, '[data-signin-show]'); return present ? button : null; },
      getElementById: id => { assert.equal(id, 'password'); return input; },
    };
    const context = vm.createContext({document: doc, window: win});
    const keys = () => JSON.stringify([Object.keys(context).sort(), Object.keys(win).sort(), Object.keys(doc).sort()]);
    const before = keys();
    vm.runInContext(code, context);
    // The exact listener set, so a read inside a listener that never fires cannot escape the counters.
    assert.deepEqual(Object.keys(events), ['DOMContentLoaded'], 'signin.js listens to DOMContentLoaded only');
    events.DOMContentLoaded.forEach(f => f());
    const one = store => Object.values(store).every(list => list.length === 1);
    assert(one(events) && one(clicks) && one(formEvents) && one(winEvents), 'signin.js registers one callback per event');
    assert.deepEqual([Object.keys(clicks), Object.keys(formEvents), Object.keys(winEvents)], present ? [['click'], ['submit'], ['pagehide']] : [[], [], []], 'the exact set of listeners');
    const check = () => {
      assert.equal(keys(), before, 'signin.js left a global or a property behind');
      assert.equal(reads, 0, 'signin.js read the password value');
      assert.equal(writes, 0, 'signin.js wrote the password value');
      assert.equal(held, 'fictional-typed-text');
    };
    check();
    return {button, input, check, click: () => { clicks.click.forEach(f => f()); check(); }, submit: () => { formEvents.submit.forEach(f => f()); check(); }, pagehide: () => { winEvents.pagehide.forEach(f => f()); check(); }, formEvents, winEvents};
  }
  const masked = s => { assert.equal(s.input.type, 'password'); assert.equal(s.input.autocomplete, 'current-password'); assert.equal(s.button.attrs['aria-pressed'], 'false'); };
  const s = run(true);
  assert.equal(s.button.hidden, false, 'the button is unhidden when the script runs');
  s.click(); assert.equal(s.input.type, 'text'); assert.equal(s.input.autocomplete, 'off', 'autocomplete is off while shown'); assert.equal(s.button.attrs['aria-pressed'], 'true');
  s.click(); masked(s);
  const sub = run(true); sub.click(); sub.submit(); masked(sub);
  const hide = run(true); hide.click(); hide.pagehide(); masked(hide);
  const idle = run(true); idle.submit(); idle.pagehide(); masked(idle);
  const none = run(false); assert.equal(none.button.hidden, true, 'no button: nothing happens');
  assert.deepEqual([Object.keys(none.formEvents), Object.keys(none.winEvents)], [[], []], 'no button: no listeners');
  masked(none);
}

// GYST-233: x-axis labels never touch, the last one is always drawn and every label stays on the canvas.
function chartHarness(source, type, width, labels, opts) {
  opts = opts || {};
  const calls = []; const timers = [];
  // GYST-233: colour, line, font and size settings are recorded too, in order with the drawing calls.
  const ctx = new Proxy({ textAlign: 'start' }, { set(t, k, v) { t[k] = v; if (typeof v !== 'function') calls.push(['set', k, String(v)]); return true; } });
  const record = name => (...args) => { calls.push([name, ...args, ctx.textAlign]); };
  ['clearRect', 'beginPath', 'moveTo', 'lineTo', 'stroke', 'fill', 'arc', 'quadraticCurveTo', 'closePath', 'save', 'restore', 'roundRect', 'setLineDash', 'rect', 'fillRect', 'setTransform', 'strokeRect'].forEach(n => { ctx[n] = record(n); });
  ctx.fillText = (t, x, y) => calls.push(['fillText', t, x, y, ctx.textAlign]);
  ctx.measureText = t => ({ width: 6.2 * String(t).length });
  ctx.createLinearGradient = () => ({ addColorStop() {} });
  const watch = (name, o) => new Proxy(o, { set(t, k, v) { t[k] = v; calls.push(['set', name + '.' + k, String(v)]); return true; } });
  const canvas = watch('canvas', {
    dataset: { chart: type, labels: labels.join('|'), values: (opts.valueCount === undefined ? labels : labels.slice(0, opts.valueCount).concat(Array(Math.max(0, opts.valueCount - labels.length)).fill('x'))).map((l, i) => String((i * 7) % 100 + 1)).join('|'), mini: opts.mini ? 'true' : 'false' },
    getBoundingClientRect: () => ({ width, height: 260 }), style: watch('style', {}), getContext: () => ctx,
  });
  const listeners = {};
  const win = { devicePixelRatio: 1, addEventListener: (e, f) => { listeners[e] = f; }, clearTimeout() {}, setTimeout: f => { f(); return 1; }, requestAnimationFrame: f => f() };
  const doc = { documentElement: {}, addEventListener: (e, f) => { listeners['doc:' + e] = f; }, querySelectorAll: () => [canvas], readyState: 'complete', fonts: undefined };
  const sandbox = { window: win, document: doc, getComputedStyle: () => ({ getPropertyValue: () => '' }), sessionStorage: { getItem: () => null, setItem() {} }, setTimeout: win.setTimeout, clearTimeout() {}, requestAnimationFrame: win.requestAnimationFrame, ResizeObserver: undefined, Math, Number, Array, String, JSON, Infinity, Object };
  sandbox.window.window = win;
  vm.runInNewContext(source, sandbox);
  Object.keys(listeners).forEach(k => { try { listeners[k](); } catch (e) { /* load handlers need no more than the stubs */ } });
  return { calls, win, canvas, ctx, sandbox };
}
function chartLabelChecks() {
  const source = fs.readFileSync('web/static/js/charts.js', 'utf8');
  const shapes = {
    day: n => Array.from({ length: n }, (_, i) => String(i + 1)),
    jan: n => Array.from({ length: n }, (_, i) => 'Jan ' + (i + 1)),
    weekday: n => Array.from({ length: n }, (_, i) => ['Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun'][i % 7]),
    iso: n => Array.from({ length: n }, (_, i) => '2031-01-' + String(i % 28 + 1).padStart(2, '0')),
    name: n => Array.from({ length: n }, (_, i) => 'Sample project name ' + (i + 1)),
  };
  let cases = 0;
  for (const type of ['line', 'bar']) for (const [shape, make] of Object.entries(shapes)) for (const n of [1, 2, 3, 7, 14, 30, 31, 90]) for (let w = 300; w <= 1280; w += 10) {
    const labels = make(n);
    const run = chartHarness(source, type, w, labels);
    const drawn = run.calls.filter(c => c[0] === 'fillText' && c[3] === 260 - 16);
    const where = type + ' ' + shape + ' n=' + n + ' W=' + w;
    assert.ok(drawn.length >= 1, where + ': at least one label');
    assert.equal(drawn[drawn.length - 1][1], labels[n - 1], where + ': the last label is drawn');
    const canvasW = Math.max(320, w);
    let prevRight = -Infinity;
    for (const [, text, x] of drawn) {
      const half = 6.2 * text.length / 2;
      assert.ok(x - half >= 0 && x + half <= canvasW, where + ': ' + text + ' inside the canvas');
      assert.ok(x - half - prevRight >= 4, where + ': ' + text + ' does not touch the one before');
      prevRight = x + half;
    }
    cases++;
  }
  assert.ok(cases > 3000);
  // Labels and values of different lengths: only as many labels as values, each on its own bar or point.
  for (const type of ['line', 'bar']) {
    const run = chartHarness(source, type, 390, shapes.day(8), { valueCount: 7 });
    const drawn = run.calls.filter(c => c[0] === 'fillText' && c[3] === 244 && c[1] !== '0' && !/^\d{3,}$/.test(c[1]));
    assert.ok(drawn.length >= 1 && drawn.every(c => Number(c[1]) <= 7), type + ': no label past the last value (8 labels, 7 values)');
    assert.equal(drawn[drawn.length - 1][1], '7', type + ': the 7th value keeps its label');
  }
  // Everything except the x-axis labels is drawn exactly as before (hashes captured from the old charts.js).
  const crypto = require('node:crypto');
  const jan = n => Array.from({ length: n }, (_, i) => 'Jan ' + (i + 1));
  const fixtures = [['line', 390, jan(30), {}, '3d602a26ef2a1f70'], ['bar', 390, jan(7), {}, 'b8828fde2fd6d442'], ['line', 390, jan(14), { mini: true }, 'af623f16bc73b4c6'], ['bar', 390, [], {}, 'fb623b5a68f45d8d']];
  for (const [type, w, labels, o, want] of fixtures) {
    const rest = chartHarness(source, type, w, labels, o).calls.filter(c => !(c[0] === 'fillText' && c[3] === 244 && !/^\d+$/.test(c[1])));
    assert.equal(crypto.createHash('sha256').update(JSON.stringify(rest)).digest('hex').slice(0, 16), want, type + ': drawing other than x labels is unchanged');
  }
  const dense = chartHarness(source, 'line', 1280, shapes.jan(30)).calls.filter(c => c[0] === 'fillText' && c[3] === 244);
  assert.ok(dense.length >= 7, 'a wide chart keeps its density: ' + dense.length);
  const pick = chartHarness(source, 'line', 390, ['a']).win.GYSTChartLabels.pick;
  assert.deepEqual(Array.from(pick([], [], 300, 8)), [], 'no labels');
  assert.deepEqual(Array.from(pick([100], [30], 300, 8), p => p.index), [0], 'one label');
  assert.deepEqual(Array.from(pick([50, 250], [200, 200], 300, 8), p => p.index), [1], 'two wide labels keep only the last');
  const xs = Array.from({ length: 30 }, (_, i) => 20 + i * 10);
  const kept = Array.from(pick(xs, xs.map(() => 30), 340, 30), p => p.index);
  assert.ok(kept.includes(29) && !kept.includes(28), 'a label touching the last one is dropped');
}
// GYST-346: navigator.onLine alone showed "Offline - showing saved data" on a reachable page. The banner now
// needs the server to fail a probe too. Fails on the old code (it showed on onLine=false with a working server).
async function offlineBannerChecks() {
  const code = fs.readFileSync('web/static/js/app.js', 'utf8');
  // serverUp: true (200), false (rejects), 'notok' (503), 'hung' (never settles; a late settle is released by hit.release()).
  async function run(onLine, serverUp) {
    const banner = {hidden: true}, win = {}; let probes = 0; const calls = [], timers = []; let release = null;
    const sandbox = {
      document: {readyState: 'complete', body: {appendChild() {}}, createElement: () => ({children: [], attrs: {}, setAttribute() {}, appendChild() {}, addEventListener() {}}),
        querySelector: sel => (sel === '[data-gyst-offline]' ? banner : null), querySelectorAll: () => [], addEventListener() {}},
      navigator: {onLine}, location: {href: 'https://gyst.test/health/training'}, history: {state: null, replaceState() {}},
      fetch: (url, opts) => { probes++; calls.push([url, opts]);
        if (serverUp === 'hung') return new Promise((res, rej) => { release = () => rej(new Error('late')); });
        if (serverUp === 'notok') return Promise.resolve({ok: false, status: 503});
        return serverUp ? Promise.resolve({ok: true}) : Promise.reject(new Error('down')); },
      setTimeout: (f, ms) => { timers.push({f, ms}); return timers.length; }, clearTimeout() {}, Intl, URL, Date,
      addEventListener: (n, f) => { win[n] = f; },
    };
    sandbox.window = sandbox;
    vm.runInNewContext(code, sandbox);
    await new Promise(r => setImmediate(r));
    return {banner, probes, win, sandbox, calls, timers, late: () => release && release()};
  }
  let r = await run(true, true);
  assert.equal(r.banner.hidden, true, 'online: no banner'); assert.equal(r.probes, 0, 'online: no probe');
  r = await run(false, true);
  assert.equal(r.banner.hidden, true, 'onLine false but the server answers: no banner');
  r = await run(false, false);
  assert.equal(r.banner.hidden, false, 'onLine false and the server unreachable: banner shows');
  assert.equal(r.calls[0][0], '/healthz', 'the probe asks /healthz');
  assert.equal(r.calls[0][1] && r.calls[0][1].cache, 'no-store', 'the probe is cache no-store');
  r.sandbox.navigator.onLine = true; r.win.online(); await new Promise(x => setImmediate(x));
  assert.equal(r.banner.hidden, true, 'back online hides it');
  r = await run(false, 'notok');
  assert.equal(r.banner.hidden, true, 'a non-OK (503) probe answer still means reachable: no banner (GYST-346)');
  r = await run(false, 'hung');
  assert.equal(r.banner.hidden, true, 'a hung probe has not decided yet');
  const t = r.timers.find(x => x.ms >= 1000 && x.ms <= 10000);
  assert.ok(t, 'a hung probe gets a timeout of 1-10 seconds');
  t.f(); await new Promise(x => setImmediate(x));
  assert.equal(r.banner.hidden, false, 'a hung probe shows the banner after the timeout');
  // A late probe result must not undo or redo what the online event decided.
  r.sandbox.navigator.onLine = true; r.win.online(); await new Promise(x => setImmediate(x));
  assert.equal(r.banner.hidden, true, 'online hides it after a timeout');
  r.late(); await new Promise(x => setImmediate(x));
  assert.equal(r.banner.hidden, true, 'a late probe failure does not re-show the banner after online');
}
(async()=>{await workerChecks();await offlineBannerChecks();signinChecks();tapTargetChecks();themeChecks();keyboardChecks();allPagesChecks();motionChecks();toastChecks();await failureToastChecks();overlayChecks();launcherChecks();await launcherRaceChecks();dayReloadChecks();dayRolloverChecks();chartLabelChecks();await deviceAlertChecks();console.log('UI shell: private/offline cache policy, 44px tap targets, appearance setting, motion preference, completion toast, overlay helpers, launcher, All pages filter, day reload, chart axis labels and device alerts passed, and the offline page and show-password script are inert');})().catch(error=>{console.error(error);process.exitCode=1;});
