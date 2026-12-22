// GYST-180 step 2: runs the REAL web/static/js/food-camera.js on a tiny DOM for
// each scenario of food_camera_scenarios.json and prints what the review posts.
// Fictional values only. usage: node food_camera_scenarios.cjs <repo root> <scenarios.json>
//
// ops (all on one unmatched food with the AI's four numbers at est_grams):
//   ['g', text]        grams typed (an input event, the field is not left)
//   ['gc', text]       grams typed, then committed (input + change: the field is left)
//   ['gkeys', text]    grams typed one keystroke at a time
//   ['type', f, text]  a nutrient field typed in one go     ['keys', f, text] one keystroke at a time
//   ['restore', f]     the field's own shown text typed again
//   ['x', v]           the portion slider      ['step']  the +10 g key
const fs = require('fs'), path = require('path');
const [root, scenariosFile] = process.argv.slice(2);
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

async function run(s) {
  const ids = {}; let review, posted;
  const doc = { getElementById: i => ids[i] || (ids[i] = new El('x')), createElement: t => new El(t), createTextNode: t => ({ nodeValue: t, textContent: t }), body: { contains: () => false }, activeElement: null };
  const win = { FoodCameraMath: M, createImageBitmap: () => Promise.resolve({ width: 4, height: 4 }), location: {} };
  const fetch = (u, o) => { if (/confirm/.test(u)) { posted = JSON.parse(o.body); if (s.confirmError) return Promise.resolve({ ok: false, status: 400, json: () => Promise.resolve({ error: s.confirmError }) }); return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve({ redirect: 'x' }) }); } return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(review) }); };
  ids['camera-input'] = new El('input'); ids['camera-input'].files = [{}];
  new Function('window', 'document', 'fetch', 'FormData', 'createImageBitmap', 'setTimeout', 'clearTimeout', src)(win, doc, fetch, class { append() {} }, win.createImageBitmap, () => 0, () => {});
  review = { nonce: 'n', items: [{ idx: 0, name: 'Test food', est_grams: s.eg, est_nutrition: s.est, confidence: .9, visible: true, match: null, ask_grams: false }], questions: [], uncertainties: [] };
  ids['camera-input'].fire('change'); await settle();
  const li = ids['cam-items'].children[0], gi = find(li, 'grams');
  const typeInto = (e, t) => { e.value = t; e.fire('input'); };
  const keys = (e, t) => { for (let i = 1; i <= t.length; i++) typeInto(e, t.slice(0, i)); };
  for (const [o, a, b] of s.ops) {
    if (o === 'g') typeInto(gi, a);
    else if (o === 'gc') { typeInto(gi, a); gi.fire('change'); }
    else if (o === 'gkeys') keys(gi, a);
    else if (o === 'type') typeInto(find(li, a), b);
    else if (o === 'keys') keys(find(li, a), b);
    else if (o === 'restore') { const e = find(li, a); typeInto(e, e.value); }
    else if (o === 'x') { ids['cam-portion'].value = a; ids['cam-portion'].fire('input'); }
    else if (o === 'step') gi.fire('keydown', { key: 'ArrowUp', preventDefault() {} });
    else throw new Error('unknown op ' + o);
  }
  posted = null; ids['cam-form'].fire('submit'); await settle();
  // GYST-304: the review's tag texts, so a test can read what the owner is told.
  const tagTexts = (li.children[0] ? li.children[0].children : []).map(c => c.textContent);
  // GYST-304: after a refused save the review must still be on screen with the owner's edits.
  const after = { error: ids['cam-error-text'] ? ids['cam-error-text'].textContent : '', rows: ids['cam-items'].children.length, grams: gi.value };
  return posted ? { item: posted.items[0], portion: posted.portion, tags: tagTexts, after } : null;
}

(async () => {
  const out = {};
  for (const s of JSON.parse(fs.readFileSync(scenariosFile, 'utf8'))) out[s.id] = await run(s);
  console.log(JSON.stringify(out));
})();
