// GYST-242: runs the REAL web/static/js/food-camera.js on a tiny fake page and
// prints what the camera find list draws for six fictional results: a
// same-origin photo, an outside photo URL, no picture, and paths with a tab, a
// newline and a backslash. A Go test checks that only the first gets an <img>,
// and that every row keeps its category tile.
// usage: node food_camera_find_picture.cjs <repo root>
const fs = require('fs'), path = require('path');
const root = process.argv[2];
const M = require(path.join(root, 'web/static/js/food-camera-math.js'));
const src = fs.readFileSync(path.join(root, 'web/static/js/food-camera.js'), 'utf8');

class El {
  constructor(t) { this.tag = t; this.children = []; this.l = {}; this.value = ''; this._t = ''; this.hidden = false; this.parent = null; this.attrs = {}; }
  appendChild(c) { c.parent = this; this.children.push(c); return c; }
  set textContent(v) { this._t = v; this.children = []; } get textContent() { return this._t || this.children.map(c => c.textContent).join(''); }
  addEventListener(k, f) { (this.l[k] = this.l[k] || []).push(f); }
  fire(k) { (this.l[k] || []).forEach(f => f({ key: '', preventDefault() {} })); }
  setAttribute(k, v) { this.attrs[k] = v; } getAttribute(k) { return this.attrs[k]; }
  cloneNode() { const c = new El(this.tag); c.attrs = { ...this.attrs }; c.className = this.className; return c; }
  focus() {} scrollIntoView() {}
}
const tile = (icon, group) => { const t = new El('span'); t.className = 'hv3-food-pic'; t.attrs = { 'data-icon': icon, 'data-group': group }; return t; };
const tiles = [tile('apple', 'fruit'), tile('bowl', 'other')];
const tpl = new El('template');
tpl.content = {
  querySelectorAll: () => tiles,
  querySelector: () => tiles[1],
};
const ids = {};
const timers = [];
const doc = { getElementById: i => i === 'food-pics' ? tpl : (ids[i] || (ids[i] = new El('x'))), createElement: t => new El(t), createTextNode: t => ({ nodeValue: t, textContent: t }), body: { contains: () => true }, activeElement: null };
const win = { FoodCameraMath: M, createImageBitmap: () => Promise.resolve({ width: 4, height: 4 }), location: {} };
const answer = [
  { food_ref: 'nf:1', name: 'Zqc pear', source: 'database', per_100g: { kcal: 50 }, picture: { icon: 'apple', src: '/static/example/zqc-pear.png' } },
  { food_ref: 'nf:2', name: 'Zqc plum', source: 'database', per_100g: { kcal: 50 }, picture: { icon: 'apple', src: 'https://elsewhere.example/plum.png' } },
  { food_ref: 'nf:3', name: 'Zqc rice', source: 'database', per_100g: { kcal: 50 } },
  // GYST-242: a tab, a newline and a backslash after the first slash must all be
  // refused; the Go test expects the icon tile and no img for each.
  { food_ref: 'nf:4', name: 'Zqc tab', source: 'database', per_100g: { kcal: 50 }, picture: { icon: 'apple', src: '/zqc\ttab.png' } },
  { food_ref: 'nf:5', name: 'Zqc newline', source: 'database', per_100g: { kcal: 50 }, picture: { icon: 'apple', src: '/zqc\nnewline.png' } },
  { food_ref: 'nf:6', name: 'Zqc backslash', source: 'database', per_100g: { kcal: 50 }, picture: { icon: 'apple', src: '/zqc\\backslash.png' } },
];
const fetch = (u) => /photo\/foods/.test(u)
  ? Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(answer) })
  : Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve({ nonce: 'n', items: [], questions: [], uncertainties: [] }) });
ids['camera-input'] = new El('input'); ids['camera-input'].files = [{}];
new Function('window', 'document', 'fetch', 'FormData', 'createImageBitmap', 'setTimeout', 'clearTimeout', src)(win, doc, fetch, class { append() {} }, win.createImageBitmap, f => { timers.push(f); return timers.length; }, () => {});
const tick = async () => { for (let i = 0; i < 6; i++) await new Promise(r => setImmediate(r)); };
(async () => {
  ids['camera-input'].fire('change'); await tick();
  ids['cam-add'].fire('click');
  ids['cam-find-q'].value = 'zqc'; ids['cam-find-q'].fire('input');
  timers.splice(0).forEach(f => f()); await tick();
  const rows = ids['cam-find-list'].children.map(li => {
    const btn = li.children[0];
    const t = btn.children.find(c => c.className === 'hv3-food-pic');
    return { tiles: btn.children.filter(c => c.className === 'hv3-food-pic').length, imgs: (t ? t.children : []).filter(c => c.tag === 'img').map(i => ({ src: i.src, alt: i.alt, w: i.width, h: i.height })) };
  });
  console.log(JSON.stringify({ rows }, null, 1));
})();
