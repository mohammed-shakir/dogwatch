# CLAUDE.md

Instructions for Claude Code in this repository.

## Project

dogwatch is a private, self-hosted dog monitor that runs on a Raspberry Pi 5.
Wi-Fi cameras feed Frigate for video and detection. A small Go service, the
hub, turns Frigate's events into alerts, activity states, and statistics, and
serves a web app to two phones over a VPN. Video, audio, and data stay on the
Pi; only encrypted push labels leave the home.

- docs/blueprint.md: public design (requirements, architecture, roadmap M0 to M9)
- private/blueprint-full.md: the working reference (ignored, local only)

## Public repository safety (highest priority)

- This repository is public. Never commit credentials, secrets, keys,
  personal information, IP addresses, hostnames, MAC addresses, Wi-Fi
  details, device names, real configuration, logs, baseline output, camera
  images, or video.
- Everything sensitive lives in private/ (ignored). Configuration in the
  repository is templates only (\*.example) with placeholders such as
  <CAMERA_HOST>. If an example address is unavoidable, use 192.0.2.x.
- Committed test data is synthetic, or derived from real recordings with
  timestamps moved to a fixed fake date and camera, zone, and other
  home-specific names replaced. Raw recordings stay in private/.
- Stage files by name; never use "git add -A" or "git add .". Never bypass
  the pre-commit check. Never push and never rewrite history; I push myself.
- Commit with the Git identity configured for this repository; never
  override the author or committer. Do not add Claude co-author trailers,
  Claude session links, or AI-generated footers to commit messages.
  .claude/settings.json turns Claude Code's attribution off.
- If you are unsure whether something is sensitive, treat it as sensitive
  and ask me.
- private/blueprint-full.md is the working reference. docs/blueprint.md is
  its public version; regenerate it only when I ask.

Safeguards in place:

- .gitignore excludes private/, env files, secrets/, keys and certificates,
  every \*.conf (WireGuard), real config files, CSV, logs, databases,
  backups, and camera media. Files ending in .example stay tracked.
- .githooks/pre-commit (enable per clone with
  `git config core.hooksPath .githooks`) scans staged lines and file names
  for entries in private/denylist.txt, private IPv4 and MAC addresses,
  private-key material, and email addresses other than GitHub noreply
  addresses and the commit author's. It blocks every commit while the
  denylist is missing or empty.
- If the hook blocks a commit, fix the content. Never use --no-verify, and
  never loosen the hook, the denylist, or .gitignore to get a commit
  through; propose such changes to me instead.

## Camera data

- Images, video, and sound from the real cameras are never read, viewed,
  or sent by Claude Code, including screenshots of Frigate's interface or
  the app. Only metadata, such as packet counts, codecs, sizes, and
  scores.

## Raspberry Pi safety

- The Pi also runs the home's DNS (Pi-hole, Unbound) and VPN (WireGuard).
  Never run a command on the Pi that installs, removes, restarts, or
  reconfigures anything, or reboots it, without showing me the exact
  command and waiting for my approval. Read-only commands are fine.
- Reach the Pi only over SSH using the host alias dogpi.
- Never run netfilter-persistent save while Docker runs; it would save
  Docker's and WireGuard's runtime rules. netfilter-persistent and
  iptables-persistent are held.
- Run any write-heavy operation on the Pi, such as an image pull or
  formatting, under a write cap with the DNS probe running; unthrottled
  writes to the SD card can stall DNS.

## Engineering

- If a task conflicts with the blueprint, stop and say so.
- Design decisions and their reasoning live only in the blueprint. Don't add
  documents that repeat it, such as a decision log.
- Hub: Go 1.27, standard library first. The only approved external modules
  are modernc.org/sqlite, eclipse/paho.mqtt.golang,
  SherClockHolmes/webpush-go, and golang.org/x/crypto. Ask before adding
  any other dependency.
- The activity engine is pure logic with no I/O.
- Cameras are data, not code. Nothing may assume a fixed number of cameras
  or a specific camera model.
- Pin every container image and tool version.
- Pin dependencies and images to releases at least two weeks old, unless
  a newer one fixes a problem that affects this project.
- Before writing configuration for Frigate, go2rtc, Mosquitto, Caddy,
  Docker, or the camera, check the current official documentation for
  the pinned version instead of relying on memory.
- Container logs stay outside the encrypted container. They must not
  record event details, labels, or when monitoring turns on or off; those
  belong in the database. Set log levels accordingly, Frigate's included.
- Prefer the simplest thing that works. No speculative features.
- One task per commit; run tests before each commit once tests exist.
- End every task with a short report: what changed, what was run, and what
  you could not verify.

## Architecture

One Raspberry Pi 5 (4 GB) runs the stack in containers next to its existing
services, which must stay unaffected.

| Component                      | Job                                                                                       |
| ------------------------------ | ----------------------------------------------------------------------------------------- |
| Frigate 0.18 (built-in go2rtc) | Camera streams, dog and bark detection, zones, event clips with pre-roll, 3-day retention |
| Mosquitto                      | MQTT bus between Frigate and the hub                                                      |
| Hub (Go)                       | Activity engine, alert rules, stats, Web Push, logins, pages, health checks               |
| Caddy                          | HTTPS and certificate renewal; passes everything to the hub                               |
| Web app                        | Live, Events, Timeline and stats, Settings; served by the hub                             |

The hub is one process with four parts:

- ingest: subscribes to Frigate's MQTT messages per camera by topic pattern
  and records raw messages (metadata only).
- engine: pure logic. Turns detections and sounds into timed states (not
  visible, resting, active, playing, barking, pacing, at the door, and so
  on) and keeps one fused "where is he" estimate across any number of
  cameras. A recorded day can be replayed through it.
- store: database/sql with modernc.org/sqlite. Every event, state period,
  alert, and health sample carries a camera; monitoring sessions record
  which cameras were active. Thresholds are settings in the database.
- web: net/http, html/template with embedded templates and static files,
  server-sent events, SVG charts, sessions, Argon2id password hashes.

It ships as one static binary in a minimal container. Tests use the standard
testing package and replay recorded Frigate messages for one, two, and three
cameras.

Constraints to keep in mind:

- Containers have CPU, memory, disk-write, and log-size caps. Nothing binds
  to the ports Pi-hole uses; only the app's HTTPS port is open on the LAN
  and VPN.
- Live video is H.264 passed through without transcoding and played with MSE.
- Monitoring off disables every camera in Frigate; the hub confirms it, logs
  the period as "no data", and notifies both phones.
- Clips, databases, and keys live in an encrypted container that is unlocked
  after each boot. Only the push key and the phones' push addresses stay
  outside it, so the restart notice can go out before unlock.
- Left out on purpose: Home Assistant, Frigate's AI extras, WebRTC, a
  separate database server, and Frigate's own notifications.

## Layout

- docs/: the public blueprint
- scripts/: helper scripts
- deploy/: configuration templates, \*.example only (later)
- hub/: the Go service (later)
- .githooks/: the pre-commit check
- .claude/settings.json: project settings for Claude Code (attribution off)
- private/: ignored, never committed
