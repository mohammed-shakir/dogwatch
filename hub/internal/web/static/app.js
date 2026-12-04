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
