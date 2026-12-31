// GYST-181: runs the REAL web/static/js/food-camera.js on a tiny DOM and prints what
// the review shows and posts for a My food with no weight (a serving row).
// Fictional values only. usage: node food_camera_serving.cjs <repo root> <loose ref> <gram ref>
const fs = require('fs'), path = require('path');
const root = process.argv[2], looseRef = process.argv[3], gramRef = process.argv[4];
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
function text(e) { return [e._t || ''].concat((e.children || []).map(text)).join(' '); }
const settle = async () => { for (let i = 0; i < 30; i++) await null; await new Promise(r => setImmediate(r)); };

// Per serving of the weightless food (fictional): 150 kcal, 12 g protein.
const loose = { food_ref: looseRef, name: 'Test loose', source: 'My foods', per_100g: {}, unit: 'serving', per_serving: { kcal: 150, protein_g: 20 }, serving: '1 scoop', note: 'No serving weight yet. A meal photo can only match foods with a weight in grams. You can still log this one by the serving.' };
const gram = { food_ref: gramRef, name: 'Test powder', source: 'My foods', per_100g: { kcal: 250, protein_g: 50 } };

async function page() {
  const ids = {}; let review, posted;
  const doc = { getElementById: i => ids[i] || (ids[i] = new El('x')), createElement: t => new El(t), createTextNode: t => ({ nodeValue: t, textContent: t }), body: { contains: () => false }, activeElement: null };
  const win = { FoodCameraMath: M, createImageBitmap: () => Promise.resolve({ width: 4, height: 4 }), location: {} };
  const fetch = (u, o) => { if (/confirm/.test(u)) { posted = JSON.parse(o.body); return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve({ redirect: 'x' }) }); } return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(review) }); };
  ids['camera-input'] = new El('input'); ids['camera-input'].files = [{}];
  new Function('window', 'document', 'fetch', 'FormData', 'createImageBitmap', 'setTimeout', 'clearTimeout', src)(win, doc, fetch, class { append() {} }, win.createImageBitmap, () => 0, () => {});
  review = { nonce: 'n', items: [{ idx: 0, name: 'Test rice', est_grams: 150, est_nutrition: null, confidence: .9, visible: true, match: null, ask_grams: false }], questions: [], uncertainties: [] };
  ids['camera-input'].fire('change'); await settle();
  const li = ids['cam-items'].children[0];
  return { ids, li, gi: find(li, 'grams'), post: async () => { posted = null; ids['cam-form'].fire('submit'); await settle(); return posted && posted.items[0]; } };
}
const portion = (p, v) => { p.ids['cam-portion'].value = String(v); p.ids['cam-portion'].fire('input'); };

(async () => {
  const out = {};
  const p = await page();
  p.li._swapTo(loose);
  const all = text(p.li);
  out.swapped = { value: p.gi.value, label: all.includes('Servings'), gramsLabel: /Grams/.test(all), zeroG: /(^|[^\d.,])0(\.0)? g\b/.test(all), note: all.includes('No serving weight yet'), kcalIsInput: !!find(p.li, 'kcal'), kcal: p.li._macro('kcal'), tags: all.includes('You chose servings') && all.includes('Nutrition from My foods: Test loose') };
  portion(p, 1.5);
  out.x15 = { value: p.gi.value, kcal: p.li._macro('kcal') };
  portion(p, 1);
  out.x1 = { value: p.gi.value };
  // Typing 2 at x1.5 sets the base to 2 / 1.5; back at x1 it shows 1.33.
  portion(p, 1.5);
  p.gi.value = '2'; p.gi.fire('input');
  out.typed = { kcal: p.li._macro('kcal') };
  portion(p, 1);
  out.typedBack = { value: p.gi.value };
  // The posted JSON at x1.5 carries the unit and the servings, never grams.
  portion(p, 1.5);
  p.gi.value = '1.5'; p.gi.fire('input');
  out.posted = await p.post();
  // A swap back to a gram food restores the grams the AI gave (at x1).
  portion(p, 1);
  p.li._swapTo(gram);
  out.back = { value: p.gi.value, gramsLabel: /Grams/.test(text(p.li)), kcal: p.li._macro('kcal') };
  // A serving food added by hand starts at 1 serving.
  const q = await page();
  q.li._swapTo(gram); q.li._swapTo(loose);
  out.again = { value: q.gi.value };
  out.rounding = [[150, 1], [150, 1.5], [33.3, 0.75], [12.34, 0.33], [7.25, 1.25], [0.05, 0.5]].map(([per, s]) => ({ per, s, shown: M.servingMacro(per, s) }));
  console.log(JSON.stringify(out));
})();
