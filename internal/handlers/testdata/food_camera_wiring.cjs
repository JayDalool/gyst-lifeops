// GYST-192: runs the REAL web/static/js/food-camera.js on a tiny fake page and
// prints what four review behaviours produce, so a Go test can fail when one is
// undone: (1) typing in a field is never rewritten, (2) the nutrient ratio is
// captured before grams move, (3) a stale catalogue search answer is dropped,
// (4) the spoken line names an AI estimate. The El fake is copied from the
// sibling harnesses on purpose (they stay untouched). Fictional values only.
// usage: node food_camera_wiring.cjs <repo root>
const fs = require('fs'), path = require('path');
const root = process.argv[2];
const M = require(path.join(root, 'web/static/js/food-camera-math.js'));
const src = fs.readFileSync(path.join(root, 'web/static/js/food-camera.js'), 'utf8');

class El {
  constructor(t) { this.tag = t; this.children = []; this.l = {}; this.value = ''; this._t = ''; this.hidden = false; this.parent = null; this.disabled = false; }
  appendChild(c) { c.parent = this; this.children.push(c); return c; }
  set textContent(v) { this._t = v; this.children = []; } get textContent() { return this._t || this.children.map(c => c.textContent).join(''); }
  get lastChild() { return this.children[this.children.length - 1]; }
  addEventListener(k, f) { (this.l[k] = this.l[k] || []).push(f); }
  fire(k, e) { (this.l[k] || []).forEach(f => f(e || { key: '', preventDefault() {} })); }
  getContext() { return { fillRect() {}, drawImage() {} }; } toBlob(f) { f({}); }
  setAttribute() {} focus() {} scrollIntoView() {} remove() { const c = this.parent.children; c.splice(c.indexOf(this), 1); }
}
const find = (e, n) => { if (e.name === n) return e; for (const c of e.children || []) { const r = find(c, n); if (r) return r; } return null; };
const tick = async () => { for (let i = 0; i < 6; i++) await new Promise(r => setImmediate(r)); };

async function page(review) {
  const ids = {}, timers = new Map(), searches = [];
  let tid = 0;
  const st = (f) => { timers.set(++tid, f); return tid; };
  const ct = (i) => { timers.delete(i); };
  // The search debounce only fires when the scenario says so.
  const flush = () => { const fs2 = [...timers.values()]; timers.clear(); fs2.forEach(f => f()); };
  const doc = { getElementById: i => ids[i] || (ids[i] = new El('x')), createElement: t => new El(t), createTextNode: t => ({ nodeValue: t, textContent: t }), body: { contains: () => true }, activeElement: null };
  const win = { FoodCameraMath: M, createImageBitmap: () => Promise.resolve({ width: 4, height: 4 }), location: {} };
  const ok = v => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(v) });
  // A /photo/foods answer is held until the scenario releases it, in any order.
  const fetch = (u, o) => {
    if (/photo\/foods/.test(u)) { let res; const p = new Promise(r => { res = r; }); searches.push({ q: JSON.parse(o.body).q, answer: v => res({ ok: true, status: 200, json: () => Promise.resolve(v) }) }); return p; }
    return ok(review);
  };
  ids['camera-input'] = new El('input'); ids['camera-input'].files = [{}];
  new Function('window', 'document', 'fetch', 'FormData', 'createImageBitmap', 'setTimeout', 'clearTimeout', src)(win, doc, fetch, class { append() {} }, win.createImageBitmap, st, ct);
  ids['camera-input'].fire('change'); await tick();
  return { ids, flush, searches, rows: () => ids['cam-items'].children };
}
// Real typing appends to what the field holds now, so a rewrite shows.
const keys = (e, t) => { const seen = []; for (const ch of t) { e.value = e.value + ch; e.fire('input'); seen.push(e.value); } return seen; };
const set = (e, t) => { e.value = t; e.fire('input'); };
const up = (e) => e.fire('keydown', { key: 'ArrowUp', preventDefault() {} });
const stew = { nonce: 'n', items: [{ idx: 0, name: 'Test stew', est_grams: 100, est_nutrition: { kcal: 200, protein_g: 10, carbs_g: 20, fat_g: 6 }, confidence: .9, visible: true, match: null }], questions: [], uncertainties: [] };
const empty = { nonce: 'n', items: [], questions: [], uncertainties: [] };
const food = (n) => ({ food_ref: 'nf:' + n, name: 'Test food ' + n, source: 'database', per_100g: { kcal: 100, protein_g: 1, carbs_g: 1, fat_g: 1, fiber_g: null } });
const list = (p) => ({ n: p.ids['cam-find-list'].children.length, text: p.ids['cam-find-list'].textContent, note: p.ids['cam-find-note'] ? p.ids['cam-find-note'].textContent : '' });

async function own() { // a blank row from "Add" > "Type my own numbers"
  const p = await page(empty);
  p.ids['cam-add'].fire('click'); p.ids['cam-find-own'].fire('click');
  return p;
}
const out = {};
(async () => {
  { const p = await own(); const li = p.rows()[0]; set(find(li, 'grams'), '100'); const k = find(li, 'kcal'); k.value = ''; out.typing_owner = keys(k, '0.05'); }
  { const p = await page(stew); const li = p.rows()[0]; const k = find(li, 'kcal'); k.value = ''; out.typing_ai = keys(k, '0200.0'); }
  { const p = await own(); const li = p.rows()[0]; set(find(li, 'kcal'), '50'); set(find(li, 'grams'), '100'); up(find(li, 'grams')); out.capture_step = find(li, 'kcal').value; }
  { const p = await own(); const li = p.rows()[0]; set(find(li, 'kcal'), '50'); set(find(li, 'grams'), '100'); p.ids['cam-portion'].value = '2'; p.ids['cam-portion'].fire('input'); out.capture_slider = find(li, 'kcal').value; }
  { const p = await page(empty); p.ids['cam-add'].fire('click'); set(p.ids['cam-find-q'], 'te'); p.flush(); set(p.ids['cam-find-q'], 'test'); p.flush();
    p.searches[1].answer([food(2)]); await tick(); p.searches[0].answer([food(1), food(3)]); await tick(); out.stale_order = list(p); }
  { const p = await page(empty); p.ids['cam-add'].fire('click'); set(p.ids['cam-find-q'], 'te'); p.flush(); set(p.ids['cam-find-q'], 'tes'); p.searches[0].answer([food(1)]); await tick(); out.stale_typing = list(p); }
  { const p = await page(stew); const li = p.rows()[0]; li.children[4].children[0].fire('click'); set(p.ids['cam-find-q'], 'te'); p.flush(); p.ids['cam-add'].fire('click'); p.searches[0].answer([food(1)]); await tick();
    out.stale_reopen = { list: list(p), name: find(li, 'name') ? find(li, 'name').value : null, grams: find(li, 'grams').value, rows: p.rows().length }; }
  { const p = await page(stew); const li = p.rows()[0]; up(find(li, 'grams')); p.flush(); out.speech_ai = p.ids['cam-live'].textContent; }
  { const p = await page(stew); const li = p.rows()[0]; set(find(li, 'kcal'), '250'); up(find(li, 'grams')); p.flush(); out.speech_owner = p.ids['cam-live'].textContent; }
  { const p = await page(stew); const li = p.rows()[0]; set(find(li, 'protein_g'), '12'); up(find(li, 'grams')); p.flush(); out.speech_partial = p.ids['cam-live'].textContent; }
  console.log(JSON.stringify(out, null, 1));
})();
