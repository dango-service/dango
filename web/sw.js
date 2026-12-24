// Lightweight offline fallback for browser navigations only.
// Never caches API responses, SSE streams, auth redirects, or mutations.
const CACHE_NAME = 'dango-offline-v1';
const OFFLINE_URL = new URL('offline.html', self.registration.scope).href;

self.addEventListener('install', event => {
  event.waitUntil(
    caches.open(CACHE_NAME)
      .then(cache => cache.add(new Request(OFFLINE_URL, { cache: 'reload' })))
      .then(() => self.skipWaiting())
  );
});

self.addEventListener('activate', event => {
  event.waitUntil(
    caches.keys()
      .then(keys => Promise.all(keys.filter(key => key.startsWith('dango-offline-') && key !== CACHE_NAME).map(key => caches.delete(key))))
      .then(() => self.clients.claim())
  );
});

self.addEventListener('fetch', event => {
  const req = event.request;
  if (req.method !== 'GET' || req.mode !== 'navigate') return;
  const url = new URL(req.url);
  if (url.origin !== self.location.origin) return;
  if (/\/(api|oauth|auth)\//.test(url.pathname)) return;

  event.respondWith(
    fetch(req)
      .then(res => {
        if (res.status === 502 || res.status === 503 || res.status === 504) {
          return caches.match(OFFLINE_URL).then(cached => cached || res);
        }
        return res;
      })
      .catch(() => caches.match(OFFLINE_URL))
  );
});
