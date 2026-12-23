// Lets the web app open without a connection: the interface is kept, the
// meetings are not.
const cache = 'botless-ui'
self.addEventListener('install', () => self.skipWaiting())
self.addEventListener('activate', (e) => e.waitUntil(self.clients.claim()))
self.addEventListener('fetch', (e) => {
  const u = new URL(e.request.url)
  if (e.request.method !== 'GET' || u.origin !== location.origin || !u.pathname.startsWith('/app/')) return
  e.respondWith(fetch(e.request).then((r) => { if (r.ok) { const c = r.clone(); e.waitUntil(caches.open(cache).then((x) => x.put(e.request, c))) } return r }).catch(async () => (await caches.match(e.request, { ignoreSearch: true })) || Response.error()))
})
