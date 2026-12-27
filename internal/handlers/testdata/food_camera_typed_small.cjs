// GYST-193: runs the REAL web/static/js/food-camera.js on a tiny DOM and prints
// what the photo review shows and posts when a small or exact typed value meets
// the portion slider, Reset and the grams. Fictional values only.
// usage: node food_camera_typed_small.cjs <repo root>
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


// items: [{name, eg, est (AI numbers or null)}]. ops act on row 0 unless
// ['row', n]. ['type', f, text] a nutrient typed; ['x', v] the portion slider;
// ['reset']; ['g', text] grams typed; ['step', +1|-1] the +10 g / -10 g key.
// Returns what row 0 shows, the meal line, the AI tags and what Save posts.
async function run(items, ops) {
  const ids = {}; let review, posted;
  const doc = { getElementById: i => ids[i] || (ids[i] = new El('x')), createElement: t => new El(t), createTextNode: t => ({ nodeValue: t, textContent: t }), body: { contains: () => false }, activeElement: null };
  const win = { FoodCameraMath: M, createImageBitmap: () => Promise.resolve({ width: 4, height: 4 }), location: {} };
  const fetch = (u, o) => { if (/confirm/.test(u)) { posted = JSON.parse(o.body); return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve({ redirect: 'x' }) }); } return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(review) }); };
  ids['camera-input'] = new El('input'); ids['camera-input'].files = [{}];
  new Function('window', 'document', 'fetch', 'FormData', 'createImageBitmap', 'setTimeout', 'clearTimeout', src)(win, doc, fetch, class { append() {} }, win.createImageBitmap, () => 0, () => {});
  review = { nonce: 'n', items: items.map((s, i) => ({ idx: i, name: s.name, est_grams: s.eg, est_nutrition: s.est, confidence: .9, visible: true, match: null, ask_grams: false })), questions: [], uncertainties: [] };
  ids['camera-input'].fire('change'); await settle();
  const rows = ids['cam-items'].children;
  let li = rows[0];
  const typeInto = (e, t) => { e.value = t; e.fire('input'); };
  for (const [o, a, b] of ops) {
    const gi = find(li, 'grams');
    if (o === 'row') li = rows[a];
    else if (o === 'type') typeInto(find(li, a), b);
    else if (o === 'g') typeInto(gi, a);
    else if (o === 'x') { ids['cam-portion'].value = a; ids['cam-portion'].fire('input'); }
    else if (o === 'swap') li._swapTo({ name: 'Test oats', food_ref: 'f-test', per_100g: { kcal: 380, protein_g: 13, carbs_g: 60, fat_g: 7, fiber_g: 10 } });
    else if (o === 'reset') ids['cam-portion-reset'].fire('click');
    else if (o === 'step') gi.fire('keydown', { key: a > 0 ? 'ArrowUp' : 'ArrowDown', preventDefault() {} });
    else throw new Error('unknown op ' + o);
  }
  const l0 = rows[0];
  // A database food shows its values in <dd> cells, read through _macro.
  const shown = {}; for (const k of ['kcal', 'protein_g', 'carbs_g', 'fat_g']) { const e = find(l0, k); shown[k] = e ? e.value : String(l0._macro(k)); }
  const tags = (l0.children[0] ? l0.children[0].children : []).map(c => c.textContent);
  const total = ids['cam-total'].textContent;
  posted = null; ids['cam-form'].fire('submit'); await settle();
  const typedState = l0._typedState();
  return { typedState, item: posted && posted.items[0], portion: posted && posted.portion, shown, tags, total };
}

(async () => {
  const assert = require('assert');
  // c2 unit: the pure helpers. showTyped never gives "0" for a positive value,
  // never an exponent, and always reads back through the review's own parser.
  assert.strictEqual(M.showTyped(0.028), '0.028');
  assert.strictEqual(M.showTyped(0.04), '0.04');
  assert.strictEqual(M.showTyped(0), '0');
  assert.strictEqual(M.showTyped(null), '');
  assert.strictEqual(M.showTyped(NaN), '');
  assert.strictEqual(M.showTyped(1.25), M.num(1.25));
  assert.strictEqual(M.showTyped(0.0996), '0.1');
  for (const v of [1e-6, 3.3e-9, 0.0999, 0.01, 0.0123456]) {
    const t = M.showTyped(v);
    assert.ok(!/e/i.test(t) && t !== '0', 'showTyped(' + v + ') = ' + t);
    assert.ok(Math.abs(M.parseAmount(t) - v) <= v * 0.06, 'reads back ' + t);
  }
  assert.deepStrictEqual(M.followTyped({a: 0.04 / 30}, {a: {text: '0.04', g: 30}}, 30), {a: '0.04'});
  assert.deepStrictEqual(M.followTyped({a: 0.04 / 30}, {}, 21), {a: '0.028'});
  assert.deepStrictEqual(M.followTyped({a: 0.04 / 30}, {a: {text: '0.04', g: 30}}, 0), {});
  const out = {};
  const hand = [{ name: 'Test dip', eg: 30, est: null }];
  const T = [['type', 'protein_g', '0.04'], ['type', 'fat_g', '1.25']];
  // c1: typed text comes back exactly, by the slider, Reset, the stepper and retyped grams.
  out.c1_slider = await run(hand, [...T, ['x', 1.5], ['x', 1]]);
  out.c1_reset = await run(hand, [...T, ['x', 0.7], ['x', 1.35], ['reset']]);
  out.c1_step = await run(hand, [...T, ['step', 1], ['step', -1]]);
  out.c1_grams = await run(hand, [...T, ['g', '3'], ['g', '30']]);
  out.c1_comma = await run(hand, [['type', 'fat_g', '1,25'], ['x', 1.5], ['x', 1]]);
  // c2: a small typed value is never 0 at another portion; blank stays null, typed 0 stays 0.
  out.c2_x05 = await run(hand, [...T, ['x', 0.5]]);
  out.c2_x07 = await run(hand, [...T, ['x', 0.7]]);
  out.c2_x2 = await run(hand, [...T, ['x', 2]]);
  out.c2_blank = await run(hand, [['type', 'fat_g', '1.25'], ['x', 1.5]]);
  out.c2_zero = await run(hand, [['type', 'protein_g', '0'], ['x', 0.5], ['x', 2], ['x', 1]]);
  // c3: typed after the portion moved is kept as typed at that portion.
  out.c3 = await run(hand, [['x', 1.5], ['type', 'protein_g', '0.04'], ['x', 2], ['x', 1.5]]);
  // c5: the meal line says when a food has no protein and never counts it as 0.
  const two = [{ name: 'Test dip', eg: 30, est: null }, { name: 'Test bean', eg: 50, est: null }];
  out.c5_missing = await run(two, [['type', 'protein_g', '7'], ['row', 1], ['type', 'kcal', '80']]);
  out.c5_small = await run(two, [['type', 'protein_g', '0.04'], ['row', 1], ['type', 'protein_g', '0.04']]);
  out.c5_small_one = await run(hand, [['type', 'protein_g', '0.04']]);
  // c6: an AI food whose protein the owner typed keeps the AI label on the other three.
  const ai = [{ name: 'Test rice', eg: 100, est: { kcal: 130, protein_g: 2.7, carbs_g: 28, fat_g: 0.3 } }];
  out.c6_ai = await run(ai, [['type', 'protein_g', '0.04'], ['x', 1.5], ['x', 1]]);
  out.c6_ai_x15 = await run(ai, [['type', 'protein_g', '0.04'], ['x', 1.5]]);
  // Tech review: Swap drops the remembered typed text. The database food's own
  // values show at x1 and back at x1 (13 g protein per 100 g at 30 g = 3.9).
  out.swap = await run(hand, [...T, ['x', 1.5], ['swap'], ['x', 1]]);
  out.swap_x15 = await run(hand, [...T, ['swap'], ['x', 1.5]]);
  // State, not screen: after Swap the typed ratio and anchor are empty. A swapped
  // row never reads them (match guards), so only this shows the reset ran.
  out.swap_state_before = await run(hand, [...T]);
  assert.deepStrictEqual(out.swap_state_before.typedState, { ratio: ['protein_g', 'fat_g'], anchors: ['protein_g', 'fat_g'] });
  assert.deepStrictEqual(out.swap.typedState, { ratio: [], anchors: [] });
  console.log(JSON.stringify(out));
})();
