// GYST-242 (c1): runs the REAL web/static/js/app.js with a fake document and
// fires a capture-phase image error for a food-tile photo and for an image
// outside a tile. Prints which images were removed. A Go test checks that only
// the tile image goes, so the category icon is left as the tile's picture.
// usage: node food_pic_error.cjs <repo root>
const fs = require('fs'), path = require('path');
const src = fs.readFileSync(path.join(process.argv[2], 'web/static/js/app.js'), 'utf8');
const listeners = [];
const sw = (w, cs) => { const o = { complete: true, naturalWidth: w, currentSrc: cs, removed: false, remove() { o.removed = true; } }; return o; };
const sweptBroken = sw(0, '/static/example/missing.png'), sweptLoaded = sw(40, '/static/example/ok.png'), sweptLazy = sw(0, '');
const doc = new Proxy({
  addEventListener: (k, f, capture) => listeners.push({ k, f, capture }),
  querySelector: () => null, querySelectorAll: (sel) => (sel === '.hv3-food-pic img' ? [sweptBroken, sweptLoaded, sweptLazy] : []), getElementById: () => null,
  readyState: 'complete', documentElement: { classList: { add() {}, remove() {} }, dataset: {} }, body: null,
}, { get: (t, k) => (k in t ? t[k] : () => null) });
const win = new Proxy({ addEventListener() {}, matchMedia: () => ({ matches: false, addEventListener() {} }), location: { pathname: '/' }, localStorage: { getItem: () => null, setItem() {} } },
  { get: (t, k) => (k in t ? t[k] : () => null) });
try { new Function('window', 'document', 'navigator', 'localStorage', src)(win, doc, {}, win.localStorage); } catch (e) { /* later page wiring may need a real DOM; the listener is registered first */ }
const mk = (inTile) => { const o = { tagName: 'IMG', removed: false, closest: (s) => (inTile && s === '.hv3-food-pic' ? {} : null), remove() { o.removed = true; } }; return o; };
// The sweep must already have run at registration, before any error event.
const sweep = { broken: sweptBroken.removed, loaded: sweptLoaded.removed, lazy: sweptLazy.removed };
const tileImg = mk(true), otherImg = mk(false);
const errs = listeners.filter(l => l.k === 'error');
errs.forEach(l => { l.f({ target: tileImg }); l.f({ target: otherImg }); });
console.log(JSON.stringify({ capture: errs.every(l => l.capture === true), n: errs.length, tileRemoved: tileImg.removed, otherRemoved: otherImg.removed, sweepBrokenRemoved: sweep.broken, sweepLoadedRemoved: sweep.loaded, sweepLazyRemoved: sweep.lazy }));
