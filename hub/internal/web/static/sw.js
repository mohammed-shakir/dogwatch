"use strict";

// Shows a page of its own when the hub can't be reached, such as away from
// home with the VPN off. Nothing else is cached, so pages are always current.
const cache = "offline-v1";
const offline = ["/static/offline.html", "/static/app.css"];

self.addEventListener("install", (event) => {
  event.waitUntil(
    caches
      .open(cache)
      .then((c) => c.addAll(offline))
      .then(() => self.skipWaiting()),
  );
});

self.addEventListener("activate", (event) => {
  event.waitUntil(
    caches
      .keys()
      .then((keys) =>
        Promise.all(
          keys.filter((k) => k !== cache).map((k) => caches.delete(k)),
        ),
      )
      .then(() => self.clients.claim()),
  );
});

self.addEventListener("fetch", (event) => {
  const url = new URL(event.request.url);
  if (event.request.mode === "navigate") {
    event.respondWith(
      fetch(event.request).catch(() => caches.match(offline[0])),
    );
  } else if (
    url.origin === location.origin &&
    url.search === "" &&
    offline.includes(url.pathname)
  ) {
    event.respondWith(
      fetch(event.request).catch(() => caches.match(url.pathname)),
    );
  }
});

// Every push is shown; iPhones stop delivering to an app that doesn't.
self.addEventListener("push", (event) => {
  let m = {};
  try {
    m = event.data ? event.data.json() : {};
  } catch {
    // Shown with the defaults below.
  }
  event.waitUntil(
    self.registration.showNotification(m.title || "dogwatch", {
      body: m.body || "",
      icon: "/static/icon-192.png",
      data: { url: m.url || "/" },
    }),
  );
});

// A tap opens the page the push links to, in the app if it shows it already.
self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const url = new URL(event.notification.data?.url || "/", location.origin);
  if (url.origin !== location.origin) {
    return;
  }
  event.waitUntil(
    self.clients
      .matchAll({ type: "window", includeUncontrolled: true })
      .then((list) => {
        const open = list.find((c) => c.url === url.href && "focus" in c);
        return open ? open.focus() : self.clients.openWindow(url.href);
      }),
  );
});
