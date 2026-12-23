// GYST-171: the worker stores only answers the server marked immutable.
// Runs the real worker file in a node vm with stubbed caches and fetch.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync('web/static/service-worker.js', 'utf8');

function answer(cacheControl, extra) {
  return Object.assign({
    ok: true, type: 'basic', redirected: false,
    headers: {get: name => (name.toLowerCase() === 'cache-control' ? cacheControl : null)},
    clone() { return this; },
  }, extra);
}

async function run(responseFor) {
  const stores = new Map();
  const listeners = {};
  const caches = {
    open: async name => {
      if (!stores.has(name)) stores.set(name, new Map());
      const m = stores.get(name);
      return {put: async (req, res) => { m.set(typeof req === 'string' ? req : req.url, res); }};
    },
    keys: async () => [...stores.keys()],
    delete: async name => stores.delete(name),
    match: async () => undefined,
  };
  const ctx = {
    self: {location: {origin: 'https://example.test'}, addEventListener: (n, f) => { listeners[n] = f; }, skipWaiting() {}, clients: {claim() {}}},
    caches, URL, Response: class { static error() { return {}; } }, console,
    fetch: async url => responseFor(typeof url === 'string' ? url : url.url),
  };
  ctx.self.clients = ctx.self.clients;
  vm.runInNewContext(source + '\nthis.__CACHE = CACHE; this.__SHELL = SHELL; this.__keepable = keepable;', Object.assign(ctx, {addEventListener: ctx.self.addEventListener, clients: ctx.self.clients}));
  return {ctx, listeners, stores};
}

(async () => {
  // install: only the immutable shell answers are stored
  {
    const {ctx, listeners, stores} = await run(url => (url.includes('theme.js') ? answer('no-store') : answer('private, max-age=31536000, immutable')));
    let done;
    listeners.install({waitUntil: p => { done = p; }});
    await done;
    const stored = stores.get(ctx.__CACHE);
    assert.ok(stored && stored.size === ctx.__SHELL.length - 1, 'every immutable shell answer, and only those, is stored');
    assert.ok(![...stored.keys()].some(k => k.includes('theme.js')), 'a no-store answer is not stored');
    assert.ok(!ctx.__SHELL.some(u => u.includes('favicon.svg')), 'unversioned favicon is not in SHELL');
  }
  // runtime: an old ?v= answered 200 without Cache-Control is not stored; an immutable one is; navigations never
  {
    const {ctx, listeners, stores} = await run(url => (url.includes('old-1') ? answer(null) : answer('private, max-age=31536000, immutable')));
    const handle = async (url, mode) => {
      let p;
      listeners.fetch({request: {method: 'GET', url, mode: mode || 'no-cors', headers: {has: () => false}}, respondWith: x => { p = x; }});
      if (p) await p;
    };
    await handle('https://example.test/static/css/ui-nav.css?v=old-1');
    await handle('https://example.test/static/css/ui-nav.css?v=nav-8');
    await handle('https://example.test/today', 'navigate');
    const keys = [...(stores.get(ctx.__CACHE) || new Map()).keys()];
    assert.deepEqual(keys, ['https://example.test/static/css/ui-nav.css?v=nav-8']);
  }
  // keepable: no-store is refused even beside immutable, and so is anything that is not a pinned /static file
  {
    const {ctx} = await run(() => answer(null));
    const immutable = 'private, max-age=31536000, immutable';
    assert.equal(ctx.__keepable(answer(immutable), '/static/css/ui-nav.css?v=nav-8'), true, 'immutable /static is kept');
    assert.equal(ctx.__keepable(answer('no-store, immutable'), '/static/css/ui-nav.css?v=nav-8'), false, 'no-store is refused');
    assert.equal(ctx.__keepable(answer(immutable), '/today'), false, 'a private page is refused');
    assert.equal(ctx.__keepable(answer(immutable), 'https://example.test/api/me'), false, 'an API answer is refused');
  }
  // activate: an older shell cache is purged
  {
    const {ctx, listeners, stores} = await run(() => answer(null));
    stores.set('lifeops-shell-v1-old', new Map());
    stores.set(ctx.__CACHE, new Map());
    let done;
    listeners.activate({waitUntil: p => { done = p; }});
    await done;
    assert.ok(!stores.has('lifeops-shell-v1-old') && stores.has(ctx.__CACHE), 'old caches are purged');
  }
  console.log('check-service-worker-cache: ok');
})().catch(e => { console.error(e); process.exit(1); });
