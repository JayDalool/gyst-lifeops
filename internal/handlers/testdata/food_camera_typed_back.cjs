// GYST-180 TR1: runs the REAL web/static/js/food-camera.js on a tiny DOM and
// prints what the review would post for each scenario. Fictional values only.
// usage: node food_camera_typed_back.cjs <repo root>
const fs = require('fs'), path = require('path');
const root = process.argv[2];
const M = require(path.join(root, 'web/static/js/food-camera-math.js'));
const src = fs.readFileSync(path.join(root, 'web/static/js/food-camera.js'), 'utf8');

class El {
  constructor(t) { this.tag = t; this.children = []; this.l = {}; this.value = ''; this._t = ''; this.hidden = false; this.style = {}; this.parent = null; }
  appendChild(c) { c.parent = this; this.children.push(c); return c; }
  set textContent(v) { this._t = v; this.children = []; } get textContent() { return this._t; }
  get lastChild() { return this.children[this.children.length - 1]; }
  addEventListener(k, f) { (this.l[k] = this.l[k] || []).push(f); }
  fire(k, e) { (this.l[k] || []).forEach(f => f(e || { preventDefault() {} })); }
  setAttribute() {} focus() {} scrollIntoView() {} remove() { const c = this.parent.children; c.splice(c.indexOf(this), 1); }
  getContext() { return { fillRect() {}, drawImage() {} }; } toBlob(f) { f({}); }
}
function find(e, name) { if (e.name === name) return e; for (const c of e.children) { const r = c.children && find(c, name); if (r) return r; } return null; }
const settle = async () => { for (let i = 0; i < 30; i++) await null; await new Promise(r => setImmediate(r)); };

// One scenario: a fresh page, one unmatched food with the AI's numbers, then
// the owner's steps. ops: ['g', text] grams typed, ['type', field, text],
// ['step'] the +10 g key. Returns the posted item, whether the review still
// counts the meal's kcal as the AI's, and the value each field shows.
async function run(est, estGrams, ops) {
  const ids = {}; let review, posted;
  const doc = { getElementById: i => ids[i] || (ids[i] = new El('x')), createElement: t => new El(t), createTextNode: t => ({ nodeValue: t, textContent: t }), body: { contains: () => false }, activeElement: null };
  const win = { FoodCameraMath: M, createImageBitmap: () => Promise.resolve({ width: 4, height: 4 }), location: {} };
  const fetch = (u, o) => { if (/confirm/.test(u)) { posted = JSON.parse(o.body); return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve({ redirect: 'x' }) }); } return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(review) }); };
  ids['camera-input'] = new El('input'); ids['camera-input'].files = [{}];
  new Function('window', 'document', 'fetch', 'FormData', 'createImageBitmap', 'setTimeout', 'clearTimeout', src)(win, doc, fetch, class { append() {} }, win.createImageBitmap, () => 0, () => {});
  review = { nonce: 'n', items: [{ idx: 0, name: 'Test food', est_grams: estGrams, est_nutrition: est, confidence: .9, visible: true, match: null, ask_grams: false }], questions: [], uncertainties: [] };
  ids['camera-input'].fire('change'); await settle();
  const li = ids['cam-items'].children[0], gi = find(li, 'grams');
  const typeInto = (e, t) => { e.value = t; e.fire('input'); };
  const trail = [];
  for (const [o, a, b] of ops) {
    if (o === 'g') typeInto(gi, a);
    else if (o === 'type') typeInto(find(li, a), b);
    else if (o === 'step') gi.fire('keydown', { key: 'ArrowUp', preventDefault() {} });
    trail.push(find(li, 'kcal').value);
  }
  const shown = {}; for (const k of ['kcal', 'protein_g', 'carbs_g', 'fat_g']) shown[k] = find(li, k).value;
  const aiShare = li._aiShare();
  posted = null; ids['cam-form'].fire('submit'); await settle();
  return { item: posted && posted.items[0], aiShare: aiShare === undefined ? 'none' : aiShare, shown, trail };
}

(async () => {
  const out = {};
  // Fictional AI numbers; carbs, fat and protein follow the grams untouched.
  const e22 = { kcal: 22, protein_g: 2, carbs_g: 3, fat_g: 1 };
  const e100 = { kcal: 100, protein_g: 10, carbs_g: 12, fat_g: 4 };
  const e14 = { kcal: 14, protein_g: 2, carbs_g: 3, fat_g: 1 };
  out.a = await run(e22, 50, [['g', '80.5'], ['type', 'kcal', '35.4'], ['g', '104.44']]);
  out.a_comma = await run(e22, 50, [['g', '80,5'], ['type', 'kcal', '35,4'], ['g', '104,44']]);
  out.b = await run(e100, 300, [['g', '100'], ['type', 'kcal', '33.3'], ['g', '300']]);
  out.b_step = await run(e100, 300, [['g', '100'], ['type', 'kcal', '33.3'], ['step']]);
  // Typing through the shown 14 toward 1405: the owner's in the end.
  out.c_through = await run(e14, 100, [['type', 'kcal', '1'], ['type', 'kcal', '14'], ['type', 'kcal', '140'], ['type', 'kcal', '1405'], ['g', '200']]);
  // Stopped on 14: still the AI's, so it follows the grams as the AI's.
  out.c_stop = await run(e14, 100, [['type', 'kcal', '1'], ['type', 'kcal', '14'], ['g', '200']]);
  // Cleared and typed the same again: the AI's.
  out.c_retype = await run(e14, 100, [['type', 'kcal', '1405'], ['type', 'kcal', ''], ['type', 'kcal', '14'], ['g', '200']]);
  // Typed another number and left it: the owner's, kept per gram.
  out.c_owner = await run(e14, 100, [['type', 'kcal', '30'], ['g', '200']]);
  console.log(JSON.stringify(out));
})();
