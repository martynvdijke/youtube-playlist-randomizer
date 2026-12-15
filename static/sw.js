// PWA Service Worker — cache static assets for faster loads and offline support
const CACHE = "ypr-static-v2";
const STATIC_ASSETS = [
  "/static/style.css",
  "/static/js/app.js",
  "/static/manifest.json",
  "/static/logo.svg"
];

self.addEventListener("install", (event) => {
  event.waitUntil(
    caches.open(CACHE).then((cache) => cache.addAll(STATIC_ASSETS))
  );
  self.skipWaiting();
});

self.addEventListener("activate", (event) => {
  event.waitUntil(
    caches.keys().then((keys) =>
      Promise.all(keys.filter((k) => k !== CACHE).map((k) => caches.delete(k)))
    )
  );
  self.clients.claim();
});

self.addEventListener("fetch", (event) => {
  // Only handle GET requests for the same origin
  const req = event.request;
  if (req.method !== "GET" || !req.url.startsWith(self.location.origin)) {
    return;
  }

  const url = new URL(req.url);

  // Don't cache API calls, admin pages, auth routes or the worker itself
  if (
    url.pathname.startsWith("/api/") ||
    url.pathname.startsWith("/admin/") ||
    url.pathname === "/sw.js" ||
    url.pathname === "/login" ||
    url.pathname === "/logout" ||
    url.pathname === "/callback"
  ) {
    return;
  }

  // HTML pages: network-first so users never get a stale page; fall back to
  // the last successful response when offline.
  if (req.mode === "navigate" || (req.headers.get("accept") || "").includes("text/html")) {
    event.respondWith(
      fetch(req)
        .then((res) => {
          if (res && res.ok) {
            const copy = res.clone();
            caches.open(CACHE).then((cache) => cache.put(req, copy));
          }
          return res;
        })
        .catch(() =>
          caches.match(req).then((cached) => cached || caches.match("/"))
        )
    );
    return;
  }

  // Static assets: cache-first with runtime caching for anything not precached.
  if (url.pathname.startsWith("/static/")) {
    event.respondWith(
      caches.match(req).then(
        (cached) =>
          cached ||
          fetch(req).then((res) => {
            if (res && res.ok) {
              const copy = res.clone();
              caches.open(CACHE).then((cache) => cache.put(req, copy));
            }
            return res;
          })
      )
    );
  }
});
