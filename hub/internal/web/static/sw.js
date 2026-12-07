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

// Every push is shown; iPhones stop delivering to an app that doesn't. A
// newer alert for the same room replaces the one shown, and still sounds.
self.addEventListener("push", (event) => {
  let m = {};
  try {
    m = event.data ? event.data.json() : {};
  } catch {
    // Shown with the defaults below.
  }
  const options = {
    body: m.body || "",
    icon: "/static/icon-192.png",
    data: { url: m.url || "/" },
  };
  if (typeof m.tag === "string" && m.tag !== "") {
    options.tag = m.tag;
    options.renotify = true;
  }
  const shown = self.registration.showNotification(
    m.title || "dogwatch",
    options,
  );
  // Tells the hub the push arrived. It starts after the notification and
  // nothing waits for it; a failure changes nothing.
  const receipt = local(m.receipt)
    ? fetch(m.receipt, {
        method: "POST",
        credentials: "same-origin",
        signal: AbortSignal.timeout(10000),
      }).catch(() => {})
    : Promise.resolve();
  event.waitUntil(Promise.all([shown, receipt]));
});

function local(path) {
  return (
    typeof path === "string" && path.startsWith("/") && !path.startsWith("//")
  );
}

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
