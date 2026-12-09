"use strict";

const player = document.getElementById("player");
if (player) {
  const MS = window.ManagedMediaSource || window.MediaSource;
  const video = player.querySelector("video");
  const clock = player.querySelector(".phone-clock");
  const status = player.querySelector(".player-status");
  const soundButton = player.querySelector('[data-act="sound"]');
  const stopButton = player.querySelector('[data-act="stop"]');
  const statsButton = player.querySelector('[data-act="stats"]');
  const statsBox = player.querySelector(".stats");
  const out = {};
  for (const el of statsBox.querySelectorAll("[data-stat]")) {
    out[el.dataset.stat] = el;
  }
  const retryAfter = [1000, 3000, 10000];
  const offText = "Live video plays only while monitoring is on.";
  const waitText = "Live video starts again once monitoring is on.";

  let camera = null; // the camera wanted, as its button names it; null when stopped
  let run = null; // the connection playing now
  let retries = 0;
  let retryTimer = 0;
  let ticker = 0;
  let watcher = 0;
  let s = fresh(0);
  const opens = []; // seconds from a tap to the first frame

  function fresh(tapAt) {
    return {
      tapAt,
      firstAt: 0,
      stoppedAt: 0,
      delay: 0,
      maxDelay: 0,
      stalls: 0,
      stallAt: 0, // when the picture stopped; 0 while it moves
      stalledMs: 0,
      movedAt: 0, // when currentTime last moved
      movedTo: 0,
      dataAt: 0, // when the last bytes arrived
      trimAt: 0, // when the last remove started
      ahead: 0, // buffered ahead of playback when the last stall began
      dataGap: 0, // the longest wait for bytes during the last stall
      last: "", // the last stall, for the stats
      jumps: 0,
      reconnects: 0,
      bytes: 0,
      lastBytes: 0,
      lastAt: tapAt,
      rate: 0,
      started: 0,
      ended: 0,
    };
  }

  // off, turning_on, on, or turning_off; empty while the hub is still checking
  const monitoring = () => document.getElementById("live")?.dataset.monitoring;
  const goingOff = (state) => state === "off" || state === "turning_off";

  const say = (text) => {
    status.textContent = text;
    status.hidden = !text;
  };

  // The tap on a camera's button is what lets the video play with sound.
  document.addEventListener("click", (event) => {
    const tile = event.target.closest("button[data-camera]");
    if (!tile) {
      return;
    }
    player.hidden = false;
    if (!MS) {
      say("This browser can't play live video.");
      return;
    }
    camera = tile.dataset.camera;
    retries = 0;
    s = fresh(performance.now());
    video.muted = false;
    connect();
    play();
    mark();
  });

  function play() {
    video.play().catch((err) => {
      if (err.name !== "NotAllowedError" || !run) {
        return;
      }
      if (!video.muted) {
        video.muted = true;
        play();
      } else {
        say("Tap the video to play.");
      }
    });
  }

  function connect() {
    disconnect();
    clearTimeout(retryTimer);
    retryTimer = 0;
    const r = {
      camera,
      ctl: new AbortController(),
      ms: new MS(),
      sb: null,
      queue: [],
      url: "",
      shown: false, // a frame has been shown; waits before it are opening, not stalls
      shownAt: 0,
    };
    run = r;
    r.ms.addEventListener("sourceopen", () => feed(r), { once: true });
    // ManagedMediaSource's hints that it has enough data, or wants more. A live
    // stream can't wait, so they are only counted.
    r.ms.addEventListener("startstreaming", () => s.started++);
    r.ms.addEventListener("endstreaming", () => s.ended++);
    if (window.ManagedMediaSource) {
      video.disableRemotePlayback = true;
      video.srcObject = r.ms;
    } else {
      r.url = URL.createObjectURL(r.ms);
      video.src = r.url;
    }
    video.hidden = soundButton.hidden = stopButton.hidden = false;
    if (!ticker) {
      ticker = setInterval(tick, 1000);
      watcher = setInterval(watch, 100);
    }
    const seen = () => {
      if (run !== r) {
        return;
      }
      const now = performance.now();
      r.shown = true;
      r.shownAt = now;
      say("");
      s.firstAt ||= now;
      if (s.tapAt) {
        opens.push((now - s.tapAt) / 1000);
        s.tapAt = 0;
      }
    };
    if (video.requestVideoFrameCallback) {
      video.requestVideoFrameCallback(seen);
    } else {
      video.addEventListener("playing", seen, { once: true });
    }
  }

  async function feed(r) {
    let res;
    try {
      res = await fetch(`/live/${r.camera}`, {
        signal: r.ctl.signal,
        cache: "no-store",
      });
    } catch {
      lost(r);
      return;
    }
    if (!res.ok) {
      const text = (await res.text().catch(() => "")).trim();
      if (run !== r) {
        return;
      }
      // 409 is also what a hub that has just restarted says until it has
      // confirmed monitoring is on again.
      if (res.status >= 500 || res.status === 409) {
        lost(r, text);
      } else {
        stop(text || "Live video stopped.");
      }
      return;
    }
    const type = res.headers.get("Content-Type") || "";
    if (run !== r) {
      return;
    }
    if (!MS.isTypeSupported(type)) {
      stop("This browser can't play this camera's video.");
      return;
    }
    try {
      r.sb = r.ms.addSourceBuffer(type);
    } catch {
      lost(r);
      return;
    }
    r.sb.addEventListener("updateend", () => {
      edge(r);
      pump(r);
    });
    const reader = res.body.getReader();
    try {
      for (;;) {
        const { done, value } = await reader.read();
        if (done || run !== r) {
          break;
        }
        const now = performance.now();
        if (s.stallAt && s.dataAt) {
          s.dataGap = Math.max(s.dataGap, now - s.dataAt);
        }
        s.dataAt = now;
        s.bytes += value.byteLength;
        r.queue.push(value);
        pump(r);
      }
    } catch {
      // Aborted or cut off; lost tells which.
    }
    lost(r);
  }

  function pump(r) {
    const sb = r.sb;
    if (run !== r || !sb || sb.updating || r.queue.length === 0) {
      return;
    }
    const data = r.queue.length === 1 ? r.queue[0] : join(r.queue);
    r.queue = [];
    try {
      sb.appendBuffer(data);
    } catch (err) {
      if (err.name === "QuotaExceededError" && trim(r, 1)) {
        r.queue.unshift(data); // appended once the oldest is gone
      } else {
        lost(r);
      }
    }
  }

  function join(parts) {
    const all = new Uint8Array(parts.reduce((n, p) => n + p.byteLength, 0));
    let at = 0;
    for (const p of parts) {
      all.set(p, at);
      at += p.byteLength;
    }
    return all;
  }

  // Keeps playback near the newest frame: a player that fell behind jumps
  // ahead instead of speeding up, which would bend the sound.
  function edge(r) {
    const b = r.sb.buffered;
    if (run !== r || b.length === 0) {
      return;
    }
    const start = b.start(0);
    const end = b.end(b.length - 1);
    const gap = end - video.currentTime;
    if (r.shown) {
      s.maxDelay = Math.max(s.maxDelay, gap);
    }
    if (video.currentTime < start) {
      video.currentTime = start;
    } else if (gap > 1.5) {
      video.currentTime = end - 0.3;
      if (r.shown) {
        s.jumps++;
      }
    }
  }

  // Drops what is more than keep seconds behind playback; true if it does.
  function trim(r, keep) {
    const b = r.sb.buffered;
    if (r.sb.updating || b.length === 0) {
      return false;
    }
    const to = video.currentTime - keep;
    if (to - b.start(0) < 0.5) {
      return false;
    }
    r.sb.remove(b.start(0), to);
    s.trimAt = performance.now();
    return true;
  }

  function tick() {
    const r = run;
    // Retries start over only once a stream has played a while, so two
    // pages taking the stream from each other give up.
    if (r && r.shown && performance.now() - r.shownAt >= 10000) {
      retries = 0;
    }
    if (r && r.sb && r.sb.buffered.length) {
      const b = r.sb.buffered;
      s.delay = b.end(b.length - 1) - video.currentTime;
      if (video.currentTime - b.start(0) > 15) {
        trim(r, 10);
      }
    }
    const now = performance.now();
    s.rate = ((s.bytes - s.lastBytes) * 8) / (now - s.lastAt); // kbit/s
    s.lastBytes = s.bytes;
    s.lastAt = now;
    show();
  }

  // The stream ended or failed by itself: try again a few times while the
  // page is in view and monitoring is on, or wait while it turns on.
  function lost(r, why) {
    if (run !== r) {
      return;
    }
    disconnect();
    const state = monitoring();
    if (state === "on") {
      if (
        document.visibilityState === "visible" &&
        retries < retryAfter.length
      ) {
        say("Reconnecting…");
        s.reconnects++;
        retryTimer = setTimeout(() => {
          retryTimer = 0;
          connect();
          play();
        }, retryAfter[retries++]);
      } else {
        stop(why || "Live video stopped. Tap the camera to try again.");
      }
    } else if (goingOff(state)) {
      stop(offText);
    } else {
      say(waitText); // the update to "on" starts it again
    }
  }

  function disconnect() {
    const r = run;
    run = null;
    if (s.stallAt) {
      s.stalledMs += performance.now() - s.stallAt;
      s.stallAt = 0;
    }
    if (!r) {
      return;
    }
    r.ctl.abort();
    video.removeAttribute("src");
    video.srcObject = null;
    video.load();
    if (r.url) {
      URL.revokeObjectURL(r.url);
    }
  }

  function stop(why) {
    camera = null;
    clearTimeout(retryTimer);
    retryTimer = 0;
    disconnect();
    clearInterval(ticker);
    clearInterval(watcher);
    ticker = watcher = 0;
    if (s.firstAt && !s.stoppedAt) {
      s.stoppedAt = performance.now();
    }
    video.hidden = soundButton.hidden = stopButton.hidden = true;
    say(why);
    mark();
    show();
  }

  function mark() {
    for (const b of document.querySelectorAll("button[data-camera]")) {
      b.setAttribute("aria-pressed", String(b.dataset.camera === camera));
    }
  }

  // A page out of view lets its stream go, so a phone in a pocket doesn't
  // keep a camera streaming. It starts again when the page is back.
  function pause() {
    if (!camera || (!run && !retryTimer)) {
      return;
    }
    clearTimeout(retryTimer);
    retryTimer = 0;
    disconnect();
    say("Paused while dogwatch is out of view.");
  }

  function resume() {
    if (
      !camera ||
      run ||
      retryTimer ||
      document.visibilityState !== "visible"
    ) {
      return;
    }
    const state = monitoring();
    if (goingOff(state)) {
      stop(offText);
    } else if (state !== "on") {
      say(waitText);
    } else {
      retries = 0;
      say("");
      connect();
      play();
    }
  }

  document.addEventListener("visibilitychange", () =>
    document.visibilityState === "visible" ? resume() : pause(),
  );
  addEventListener("pagehide", pause);
  addEventListener("pageshow", (event) => {
    if (event.persisted) {
      resume();
    }
  });

  // The Live screen's updates say when monitoring turns off, when it is on
  // again after the hub restarted, and when a camera leaves the session.
  document.addEventListener("swapped", () => {
    const state = monitoring();
    if (camera === null) {
      // nothing playing
    } else if (goingOff(state)) {
      stop(offText);
    } else if (state !== "on") {
      // Turning on: the hub has closed its streams, and "on" starts it again.
      if (run || retryTimer) {
        clearTimeout(retryTimer);
        retryTimer = 0;
        disconnect();
        say(waitText);
      }
    } else if (!document.querySelector(`button[data-camera="${camera}"]`)) {
      stop("That camera isn't being watched.");
    } else {
      resume();
    }
    mark();
  });

  // A stall is the picture standing still while it should play: currentTime
  // not moving for stallAfter ms, after the first frame and not paused or
  // seeking. Safari doesn't always fire waiting for one, so the time decides.
  const stallAfter = 300;
  function watch() {
    const now = performance.now();
    if (!run?.shown || video.paused || video.seeking) {
      s.movedAt = now;
      s.movedTo = video.currentTime;
      return;
    }
    if (video.currentTime !== s.movedTo) {
      if (s.stallAt) {
        stallEnded(now);
      }
      s.movedAt = now;
      s.movedTo = video.currentTime;
    } else if (!s.stallAt && now - s.movedAt >= stallAfter) {
      s.stalls++;
      s.stallAt = s.movedAt;
      const b = run.sb?.buffered;
      s.ahead = b?.length ? b.end(b.length - 1) - video.currentTime : 0;
      s.dataGap = s.dataAt ? now - s.dataAt : 0;
    }
  }

  // Says when the stall came, how much was buffered ahead, how long bytes
  // took to come, and how long before it the buffer was last trimmed: a
  // long data gap with little ahead means the stream came late.
  function stallEnded(now) {
    const sec = (ms) => (ms / 1000).toFixed(1);
    s.dataGap = Math.max(s.dataGap, now - s.dataAt);
    s.last =
      `last at ${sec(s.stallAt - s.firstAt)} s for ${sec(now - s.stallAt)} s: ` +
      `${s.ahead.toFixed(1)} s ahead, no data for ${sec(s.dataGap)} s, ` +
      (s.trimAt
        ? `trimmed ${sec(s.stallAt - s.trimAt)} s before`
        : "not trimmed");
    s.stalledMs += now - s.stallAt;
    s.stallAt = 0;
  }
  video.addEventListener("error", () => {
    if (run && video.error) {
      lost(run);
    }
  });
  video.addEventListener("click", () => {
    if (run && video.paused) {
      say("");
      play();
    }
  });
  video.addEventListener("volumechange", () => {
    soundButton.textContent = video.muted ? "Sound on" : "Sound off";
  });

  soundButton.addEventListener("click", () => {
    video.muted = !video.muted;
    if (!video.muted) {
      play();
    }
  });
  stopButton.addEventListener("click", () => stop("Stopped."));
  statsButton.addEventListener("click", () => {
    statsBox.hidden = clock.hidden = !statsBox.hidden;
    statsButton.setAttribute("aria-expanded", String(!statsBox.hidden));
    if (!statsBox.hidden) {
      requestAnimationFrame(clockFrame);
    }
    show();
  });

  // The phone's own clock, under the video, so one frame of a screen
  // recording shows both the camera's time and the phone's.
  function clockFrame() {
    if (statsBox.hidden) {
      return;
    }
    const d = new Date();
    const two = (n) => String(n).padStart(2, "0");
    clock.textContent = `${two(d.getHours())}:${two(d.getMinutes())}:${two(d.getSeconds())}.${String(d.getMilliseconds()).padStart(3, "0")}`;
    requestAnimationFrame(clockFrame);
  }

  // The numbers stay in this page; nothing is sent anywhere.
  function show() {
    if (statsBox.hidden) {
      return;
    }
    const sec = (ms) => `${(ms / 1000).toFixed(1)} s`;
    const stalled =
      s.stalledMs + (s.stallAt ? performance.now() - s.stallAt : 0);
    out.open.textContent = opens.length
      ? opens
          .slice(-5)
          .map((x) => x.toFixed(1))
          .join(", ") + " s"
      : "–";
    out.delay.textContent = s.firstAt
      ? `${s.delay.toFixed(1)} s now, ${s.maxDelay.toFixed(1)} s at most`
      : "–";
    out.stalls.textContent =
      `${s.stalls}, ${sec(stalled)} in all` + (s.last ? `; ${s.last}` : "");
    out.jumps.textContent = String(s.jumps);
    out.reconnects.textContent = String(s.reconnects);
    out.rate.textContent = run ? `${Math.round(s.rate)} kbit/s` : "–";
    if (s.firstAt) {
      const ms = (s.stoppedAt || performance.now()) - s.firstAt;
      out.watched.textContent = `${Math.floor(ms / 60000)} min ${Math.floor(ms / 1000) % 60} s`;
    } else {
      out.watched.textContent = "–";
    }
    out.streaming.textContent = `${s.started} started, ${s.ended} ended`;
  }
}
