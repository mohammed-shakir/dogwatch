"use strict";

if ("serviceWorker" in navigator) {
  navigator.serviceWorker.register("/sw.js").catch(() => {});
}

// A phone app opened from the Home Screen suggests its own device name.
const device = document.querySelector("input[data-app]");
if (
  device &&
  (navigator.standalone || matchMedia("(display-mode: standalone)").matches)
) {
  device.value = device.dataset.app;
}

// The Live screen follows the hub's updates: each replaces an element by id.
// The first update after connecting is the whole view, so a phone coming
// back from the background reconnects and is current again.
if (document.getElementById("live")) {
  let updates;
  const connect = () => {
    updates = new EventSource("/updates");
    updates.addEventListener("swap", (event) => {
      const { id, html } = JSON.parse(event.data);
      const old = document.getElementById(id);
      if (old) {
        const t = document.createElement("template");
        t.innerHTML = html;
        old.replaceWith(t.content);
        document.dispatchEvent(new CustomEvent("swapped", { detail: id }));
      }
    });
  };
  connect();
  document.addEventListener("visibilitychange", () => {
    if (
      document.visibilityState === "visible" &&
      updates.readyState === EventSource.CLOSED
    ) {
      connect();
    }
  });
}

// Notifications are asked for from a tap, as iPhones require, and only work
// there in the app opened from the Home Screen.
const push = document.querySelector("#push[data-key]");
const pushButton = push && push.querySelector("button.push-on");
if (pushButton) {
  const note = push.querySelector(".push-note");
  const say = (text) => {
    note.textContent = text;
    note.hidden = false;
  };
  if (
    !("serviceWorker" in navigator) ||
    !("PushManager" in window) ||
    !("Notification" in window)
  ) {
    say(
      "This browser can't show notifications. On an iPhone, open dogwatch from the Home Screen.",
    );
  } else if (Notification.permission === "denied") {
    say("Notifications are blocked for dogwatch in this device's settings.");
  } else {
    pushButton.hidden = false;
    pushButton.addEventListener("click", async () => {
      pushButton.disabled = true;
      try {
        // Asked before anything else, while the tap still counts.
        if ((await Notification.requestPermission()) !== "granted") {
          throw new Error("Notifications were not allowed.");
        }
        const reg = await navigator.serviceWorker.ready;
        const sub = await reg.pushManager.subscribe({
          userVisibleOnly: true,
          applicationServerKey: fromBase64url(push.dataset.key),
        });
        const res = await fetch("/settings/push", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(sub),
        });
        if (!res.ok) {
          throw new Error(`The hub refused it (${res.status}).`);
        }
        location.reload();
      } catch (err) {
        say(err.message || "Turning on notifications failed.");
        pushButton.disabled = false;
      }
    });
  }
}

function fromBase64url(s) {
  const bytes = atob(s.replace(/-/g, "+").replace(/_/g, "/"));
  return Uint8Array.from(bytes, (c) => c.charCodeAt(0));
}
