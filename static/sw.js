const CACHE = 'watch-sync-v4';
// Pre-cached offline assets. '/' is intentionally excluded: it may render
// either the app shell (authenticated) or the login page (unauthenticated),
// so caching it during install would snapshot whichever state the browser
// first hit and serve it to anyone after a network failure. The fetch
// handler treats '/' as network-first with cache-fallback; the rest of the
// assets are pure static.
const SHELL = ['/app.css', '/datastar.js', '/manifest.json', '/icon.svg'];

// Responses that explicitly opt out of caching (the auth'd shell, the login
// page, and any future no-store fragment) must never be written to or read
// from the cache. Otherwise a stale authenticated snapshot can leak to the
// next visitor of a shared machine, or an outdated login page persists
// across a token rotation.
const noStore = (res) => res && res.headers.get('cache-control')?.includes('no-store');

self.addEventListener('install', (e) => {
  e.waitUntil(caches.open(CACHE).then((c) => c.addAll(SHELL)));
  self.skipWaiting();
});

self.addEventListener('activate', (e) => {
  e.waitUntil(
    caches.keys().then((keys) =>
      Promise.all(keys.filter((k) => k !== CACHE).map((k) => caches.delete(k)))
    )
  );
  self.clients.claim();
});

self.addEventListener('fetch', (e) => {
  const url = new URL(e.request.url);
  if (e.request.method !== 'GET' || url.origin !== location.origin) return;

  // The login page (and any no-store shell render) must always hit the
  // network: serving a cached "you're in" shell to a fresh visitor, or a
  // cached login form to an authenticated one, are both wrong.
  if (url.pathname === '/login' || url.pathname === '/') {
    e.respondWith(
      fetch(e.request).then((res) => {
        if (noStore(res)) return res;
        if (res && res.ok) {
          const copy = res.clone();
          caches.open(CACHE).then((c) => c.put(e.request, copy));
        }
        return res;
      }).catch(() => {
        // Offline: fall back to any cached copy. In the rare case of a
        // logged-in session on a shared host this serves stale content, but
        // the shell is fully functional offline so the cost is low.
        return caches.match(e.request);
      })
    );
    return;
  }

  // Other static assets: network-first so updates propagate, cache fallback
  // for offline.
  if (SHELL.includes(url.pathname)) {
    e.respondWith(
      fetch(e.request).then((res) => {
        if (res && res.ok) {
          const copy = res.clone();
          caches.open(CACHE).then((c) => c.put(e.request, copy));
        }
        return res;
      }).catch(() => caches.match(e.request))
    );
    return;
  }

  // Fragments: network-first with cached fallback (last rendered snapshot).
  // no-store fragments never touch the cache.
  e.respondWith(
    fetch(e.request).then((res) => {
      if (noStore(res)) return res;
      if (res && res.ok && res.headers.get('content-type')?.includes('text/html')) {
        const copy = res.clone();
        caches.open(CACHE).then((c) => c.put(e.request, copy));
      }
      return res;
    }).catch(() => caches.match(e.request))
  );
});
