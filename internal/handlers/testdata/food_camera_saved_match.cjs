// GYST-241: runs the REAL web/static/js/food-camera.js on a tiny DOM and prints,
// for a food matched from the owner's saved photo foods, what the review shows:
// the tags, the meal total and the line spoken to a screen reader. The server
// sends per-value flags (match.ai); the script must read them. Fictional values.
// usage: node food_camera_saved_match.cjs <repo root>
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
const find = (e, n) => { if (e.name === n) return e; for (const c of e.children || []) { const r = find(c, n); if (r) return r; } return null; };

async function run(review, afterShow) {
  const ids = {}; let posted;
  const doc = { getElementById: i => ids[i] || (ids[i] = new El('x')), createElement: t => new El(t), createTextNode: t => ({ nodeValue: t, textContent: t }), body: { contains: () => false }, activeElement: null };
  const win = { FoodCameraMath: M, createImageBitmap: () => Promise.resolve({ width: 4, height: 4 }), location: {} };
  const res = v => Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(v) });
  const fetch = (u, o) => /confirm/.test(u) ? (posted = JSON.parse(o.body), res({ redirect: 'x' })) : res(review);
  ids['camera-input'] = new El('input'); ids['camera-input'].files = [{}];
  new Function('window', 'document', 'fetch', 'FormData', 'createImageBitmap', 'setTimeout', 'clearTimeout', src)(win, doc, fetch, class { append() {} }, win.createImageBitmap, f => { f(); return 0; }, () => {});
  const settle = async () => { for (let i = 0; i < 4; i++) await new Promise(r => setImmediate(r)); };
  ids['camera-input'].fire('change'); await settle();
  const li = ids['cam-items'].children[0];
  const gi = find(li, 'grams');
  if (afterShow) afterShow(li, gi);
  const tags = li.children[0].children.map(c => c.textContent).filter(t => /Nutrition/.test(t));
  const aiShare = li._aiShare();
  ids['cam-form'].fire('submit'); await settle();
  return { tags, total: ids['cam-total'].textContent, live: ids['cam-live'].textContent, aiShare: aiShare === undefined ? 'none' : aiShare, posted: posted && posted.items[0] };
}

const per = { kcal: 200, protein_g: 10, carbs_g: 20, fat_g: 6, fiber_g: null };
const all = { kcal: true, protein_g: true, carbs_g: true, fat_g: true };
const protein = { kcal: false, protein_g: true, carbs_g: false, fat_g: false };
const matched = (source, ai) => ({ nonce: 'n', items: [{ idx: 0, name: 'Test goulash', est_grams: 100, confidence: .9, visible: true, match: { food_ref: 'nf:1', name: 'Test goulash', source, per_100g: per, ai } }], questions: [], uncertainties: [] });
const estimate = { nonce: 'n', items: [{ idx: 0, name: 'Test stew', est_grams: 100, est_nutrition: { kcal: 200, protein_g: 10, carbs_g: 20, fat_g: 6 }, confidence: .9, visible: true, match: null }], questions: [], uncertainties: [] };
const setGrams = (li, gi) => { gi.value = '150'; gi.fire('input'); };

(async () => {
  const out = {};
  const typeValues = values => li => {
    for (const [name, value] of Object.entries(values)) {
      const input = find(li, name);
      input.value = value;
      input.fire('input');
    }
  };
  out.unmatchedFull = await run(estimate);
  out.unmatchedPartial = await run(estimate, typeValues({ kcal: '201', carbs_g: '21', fat_g: '7' }));
  out.unmatchedOwner = await run(estimate, typeValues({ kcal: '201', protein_g: '11', carbs_g: '21', fat_g: '7' }));
  out.allAI = await run(matched('My foods, AI estimate', all), setGrams);
  out.partAI = await run(matched('My foods, AI estimate', protein), setGrams);
  out.ownerSaved = await run(matched('My foods', undefined), setGrams);
  out.database = await run(matched('database', undefined), setGrams);
  out.swapToAI = await run(estimate, (li) => { li._swapTo({ food_ref: 'nf:2', name: 'Test pie', source: 'My foods, AI estimate', per_100g: per, ai: all }); });
  out.swapToOwn = await run(estimate, (li) => { li._swapTo({ food_ref: 'nf:2', name: 'Test pie', source: 'My foods', per_100g: per }); });
  console.log(JSON.stringify(out));
})();
