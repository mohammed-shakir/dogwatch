# Dog monitor: blueprint

This is the public version of the project's working blueprint. Details specific to one home, such as its location, network, router, household routine, and the current state of a particular setup, have been removed or generalised.

A private dog monitor on an existing Raspberry Pi 5: three Wi-Fi cameras, Frigate for video and detection, and one small Go service for alerts, activity, and stats. It is built and tested end to end on one camera, then extended to three. New hardware is limited to three budget cameras and a few small accessories, there are no recurring fees, and no video, audio, or data leaves the home.

## At a glance

```text
Cameras ──RTSP──▶ Frigate (go2rtc, detection, clips)
                     │  MQTT via Mosquitto
                     ▼
                    Hub ──▶ SQLite
                     │
                     └──▶ Web Push (encrypted label) ──▶ Apple / Google ──▶ Phones

Phones ──WireGuard VPN──▶ Caddy (HTTPS) ──▶ Hub: pages, logins, settings
                                   └──────▶ Frigate: live stream, once the hub approves the session
```

Phones talk only to Caddy, over the VPN. Frigate handles the cameras and video, the hub decides what matters, and only encrypted push labels leave the home.

## Requirements

The system does four things, in priority order: live video, alerts, activity recognition, and history.

| Area                 | Requirement                                                                                                                                                                                                  |
| -------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Cameras              | Three with microphones: living room, dining area and kitchen, hallway and entrance. Daylight only. Built and proven on one camera first, and designed for any number.                                        |
| Live view            | An installable web app on iPhone and Android, reachable only at home or over the VPN. Two accounts.                                                                                                          |
| Clips                | Event-triggered, with pre-roll and a snapshot. Kept 3 days. Frigate deletes the oldest if the encrypted container runs low, and the health page warns at 80% full. No continuous recording.                  |
| Alerts               | Encrypted push with a short label, within about 10 seconds. Duration and cooldown rules, per-person settings.                                                                                                |
| Activity             | Not visible, resting, active, playing, barking, whining or howling, pacing, at the door, time to settle.                                                                                                     |
| History              | Day timeline, bark log, daily and weekly summaries. Detail kept 90 days, then rolled up, under a database size cap.                                                                                          |
| Monitoring on/off    | One toggle for either user, and every change notifies both phones. Off means no camera connections, no analysis, and no storage. The period is logged as "no data". Manual lens covers add a physical layer. |
| Privacy              | All video, audio, and data stay on the Pi. Only the two users have access.                                                                                                                                   |
| Existing Pi services | Pi-hole, Unbound, WireGuard, SSH, VNC, and printing must be unaffected.                                                                                                                                      |
| Cost                 | A small one-off budget as a soft cap, roughly the price of three budget indoor cameras plus accessories, with no recurring fees.                                                                             |
| Approach             | Existing open-source software for the heavy work. Custom code only for activity logic, stats, and the app. Simple and maintainable over clever.                                                              |

Out of scope: safety sounds, night vision, model training, native apps, and two-way audio.

Planned for after v3: routine deviation alerts, presence awareness, feedback buttons, and a web unlock page.

## Hardware

The existing Pi and home router stay, and the only real purchase is three identical cameras, one first and two more once v3 works.

| Item                                                                                        | Qty       | Notes                                                                                |
| ------------------------------------------------------------------------------------------- | --------- | ------------------------------------------------------------------------------------ |
| Raspberry Pi 5, 4 GB, 128 GB card, active cooler                                            | 1         | Existing. Also runs the home's DNS and VPN.                                          |
| Home router                                                                                 | 1         | Existing. Must support address reservations and blocking a device from the internet. |
| [TP-Link Tapo C100](https://www.tapo.com/en/product/tapo-c100-security-camera/specs) camera | 3         | One for the prototype, two more at M9 once v3 works                                  |
| Cable trunking, clips, cord protectors                                                      | As needed | For one camera first, the rest at M9                                                 |
| Lens covers that stay attached                                                              | 3         | One first, two at M9                                                                 |
| Mounting putty and removable strips                                                         | As needed |                                                                                      |

The first purchase, one camera with its accessories, is about a third of the total.

The C100 was chosen for its local RTSP and ONVIF streams, H.264 video, built-in microphone, 98.8° horizontal view, 70 g weight, and 3 m power cord. A fixed lens keeps the view still, which zones depend on.

No new storage is planned. A small SSD would cost roughly half the hardware budget, and event-only clips should write only a few GB a day.

Deferred until the prototype shows a need:

- A Hailo accelerator, if CPU-only detection cannot keep up.
- Dedicated storage, if daily writes are higher than estimated.
- A nightly camera restart or smart plugs, if cameras hang.
- A USB microphone, if camera audio is too poor for sound detection.
- Switched socket adapters, if you want a true power-off for lens and microphone.

## Privacy and network

Besides the existing dynamic DNS updates, only encrypted push messages, certificate requests with their DNS records, the one-time camera setup, and software downloads leave the home.

| Threat                       | Control                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| ---------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Someone on the internet      | WireGuard is the only open port. No camera or app is exposed.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| Camera firmware phoning home | The router blocks each camera from the internet. One-time setup uses the vendor account.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| Another device on the Wi-Fi  | Streams and the app need credentials. Visitors use a guest network.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| Lost or stolen phone         | One revocable VPN profile and app session per phone.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| Stolen Pi                    | Clips, databases, and keys sit in a 40 GB encrypted container, unlocked by passphrase after each boot. Only the push key and the phones' push addresses stay outside it, so the restart notice can go out before unlock. Docker's images and its size-capped container logs also stay outside it; the logs carry no event details or monitoring times. Frigate's temporary files, including the snapshots and clips its web server buffers, are kept in memory, so they never touch the card. Swap stays in compressed memory and containers write no crash dumps, so process memory never reaches the card either. |
| Push relays (Apple, Google)  | Web Push encrypts each message end to end. The payload is a short label such as "Barking, living room". Every push is padded to the same size, and the hub sends only to the known push services, so a stored address can't point it at a device in the home.                                                                                                                                                                                                                                                                                                                                                       |
| The other user               | Every toggle change notifies both phones.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |

- **Camera network:** cameras join the main Wi-Fi with reserved addresses, and a router rule blocks them from the internet. Guest networks are not used for the cameras, because they typically isolate clients from the rest of the home network, including the Pi.
- **Remote access:** the existing WireGuard VPN, with on-demand activation on iPhone and always-on VPN on Android.
- **HTTPS:** a Let's Encrypt certificate on a free subdomain, validated by a DNS record and renewed by Caddy. The name is a second name at the dynamic DNS provider, with the Pi's private LAN address as its public address, so it leads to the Pi only at home or over the VPN.
- **Router hardening:** latest firmware, UPnP and WPS off, and the router's remote administration and cloud features off.
- **Software-only off:** when monitoring is off the cameras stay powered, so their microphones are live but unreachable. Lens covers handle video physically. Frigate listens only for barking, howling, and whining; its speech and yell labels stay off, so conversations never start events or recordings, though a bark clip keeps whatever is said in the room during it. Frigate tracks only dogs and cats, so people never become events either.

| Who                                                                  | What they see                           | Why                      |
| -------------------------------------------------------------------- | --------------------------------------- | ------------------------ |
| Apple and Google push services                                       | Encrypted message, timing, target phone | Alerts                   |
| Let's Encrypt, the dynamic DNS provider, and public certificate logs | One hostname                            | HTTPS certificate        |
| Dynamic DNS provider                                                 | The home IP address                     | VPN endpoint             |
| Camera vendor                                                        | Setup data, once                        | Onboarding               |
| Software sources                                                     | That updates are downloaded             | OS and container updates |

## Software architecture

Frigate does the video and detection work, and one small Go service, the hub, does everything specific to this project.

| Component                                                                                                                        | Job                                                                         | Origin                    |
| -------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------- | ------------------------- |
| [Frigate](https://docs.frigate.video/) 0.18, with built-in go2rtc and one upstream audio fix carried until a release includes it | Camera streams, dog and bark detection, zones, event clips, 3-day retention | Open source               |
| Mosquitto                                                                                                                        | Message bus between Frigate and the hub                                     | Open source               |
| Hub                                                                                                                              | Activity engine, alert rules, stats, push, logins, pages, health checks     | Custom, Go                |
| Caddy                                                                                                                            | HTTPS and certificate renewal; passes everything to the hub                 | Open source               |
| Web app                                                                                                                          | Four screens: Live, Events, Timeline and stats, Settings                    | Custom, served by the hub |

### The hub

The hub is written in Go 1.27 with the standard library first and four external modules.

| Need                          | Choice                                                                  |
| ----------------------------- | ----------------------------------------------------------------------- |
| HTTP server and routing       | `net/http`                                                              |
| Pages                         | `html/template`, with templates and static files embedded in the binary |
| Live updates in the app       | Server-sent events plus a few lines of plain JavaScript                 |
| Charts and day timeline       | SVG rendered by the templates                                           |
| Database                      | `database/sql` with `modernc.org/sqlite` (no cgo)                       |
| MQTT                          | `eclipse/paho.mqtt.golang`                                              |
| Web Push                      | `SherClockHolmes/webpush-go`                                            |
| Password hashing              | `golang.org/x/crypto` (Argon2id)                                        |
| Sessions, logging, scheduling | Standard library                                                        |
| Tests                         | Standard `testing`, replaying recorded Frigate messages                 |

The hub is one process with four parts: ingest, engine, store, and web. The engine is pure logic with no I/O, so a recorded day can be replayed through it when tuning. It ships as a single static binary in a minimal container.

### Key flows

- **Live view:** the phone reaches Caddy over the VPN, the hub checks the session and streams the camera's video from Frigate's built-in go2rtc over plain HTTP. It refuses streams while monitoring is off and closes open ones when it turns off. Video is H.264, never transcoded, played with the MSE player on the HTTPS port. iPhones need iOS 17.1 or later.
- **Alert:** Frigate hears a bark, the hub applies duration and cooldown rules, and an encrypted push goes out. Each person can mute bark alerts for a while; notices about monitoring itself are never muted. Whines and howls are recorded but don't alert. Tapping it opens the event with its snapshot and clip.
- **Monitoring off:** the hub switches a Frigate profile that disables all cameras, confirms each one reports disabled and no stream is connected, logs the period as "no data", and notifies both phones. If a camera ever runs while monitoring is off, the hub turns it off again, and after a restart or unlock, monitoring returns to its last state.
- **Boot:** existing services start on their own, a boot task pushes a restart notice, either user unlocks the container over SSH, and the stack starts. The unlock script sends the unlock notice, because the hub can't tell an unlock from a restart. The container is never opened during boot, so boot can't wait on a passphrase. Its empty mount point is write-protected, so nothing lands on the card unencrypted while it's locked, and containers keep their data only in bind mounts inside it.

### Multi-camera from the start

Cameras are data, not code, so adding the second and third camera at M9 should need configuration only.

- **Camera registry:** the hub keeps a table of cameras with a name, room, and status (planned, active, retired). Living room, dining area, and hallway exist from day one, with two marked as planned.
- **Camera on every record:** events, state periods, alerts, and health samples all carry a camera. Monitoring sessions record which cameras were active, so history stays comparable when coverage grows.
- **Fusion always runs:** the fused "where is he" step takes any number of cameras. With one camera it passes the single view through the same code path.
- **Zone types:** door, bowls, couch, and bed are global types mapped to per-camera zones, so rules never name a specific camera.
- **Screens and settings:** the Live screen, health page, and thresholds are lists over the registry.
- **Frigate and network:** messages are subscribed per camera by pattern, the "off" profile covers every camera, and addresses for all three cameras are reserved on the router from the start.
- **Tests:** replay tests cover one, two, and three cameras from the first milestone, including one camera offline while the others run.

Nothing in the hub is specific to the Tapo C100. Any camera that passes the acceptance test can be added.

### Protecting existing services

- Every container has CPU, memory, and disk-write caps, because unthrottled writes to an SD card can stall DNS. Writes into the encrypted container are capped on its decrypted device, because a cap on the card doesn't see them. Frigate starts at 3 of 4 cores and 1.8 GB.
- Nothing binds to the ports Pi-hole uses, including 80 and 443 for its web interface, so Caddy serves the app on its own HTTPS port, 8443, published only on the Pi's LAN address. Only that port is open on the LAN and VPN. Caddy shares a network only with the hub, so the front door can't reach Frigate, go2rtc, or the broker.
- Container logs have size limits, so they cannot fill the card. Frigate's container logs are off, because its web server logs every request; its own logs stay in memory. Caddy logs only its start-up and certificate messages, never requests.
- Frigate runs lean: the camera's sub stream for detection, at about 5 frames per second, with its AI extras and Birdseye off.

Left out on purpose: Home Assistant, Frigate's AI extras, WebRTC, a separate database server, and Frigate's own notifications.

## Activity definitions

Every activity is derived from simple signals that existing models already provide, so accuracy is good enough for trends, not perfect.

| State              | How it is detected                                                                              |
| ------------------ | ----------------------------------------------------------------------------------------------- |
| Not visible        | No dog detected on any camera                                                                   |
| Resting            | Visible and nearly motionless for several minutes. Sleep cannot be told apart from lying awake. |
| Active             | Moving around, changing position or zone                                                        |
| Playing            | Sustained fast movement                                                                         |
| Barking            | Bark sound above a loudness threshold, grouped into episodes                                    |
| Whining or howling | Sound classification, best effort                                                               |
| Pacing             | Repeated back-and-forth between the same zones in a short window                                |
| At the door        | In the door zone beyond a time threshold. Scratching itself is unlikely to be detectable.       |
| Time to settle     | Time from monitoring turning on to the first sustained rest                                     |
| No data            | Monitoring off, or a camera offline                                                             |

Engine rules:

- States use timers so they do not flicker.
- If he was last seen lying still and nothing has moved since, he still counts as resting.
- "Cat" detections count as him, since generic models confuse the two.
- One fused "where is he" estimate is kept across all cameras.
- While a camera is offline, his state stands only if a working camera has him; otherwise it is "no data".
- Every threshold is a setting in the database, editable in the app.

Zones are the couch, the bowls, and the door, with his bed as an optional extra. Zone names are unique and never match a camera name, because both share one MQTT topic level. Frigate judges zone presence by the bottom centre of his detection box, so each zone is drawn where the bottom of his body will be.

Masks are kept to a minimum, for example an object mask and a motion mask over a TV screen, and an object mask over a mirror.

## Prototype

One camera in the living room has to prove every risky assumption before the full build starts.

1. **Baselines:** record baselines and an inventory of the Pi (DNS response time, memory, CPU, temperature, open ports, firewall rules, VPN), and run the camera acceptance test.
2. **Foundation:** install Docker, enable the kernel's memory cgroup controller so container memory caps take effect, create the encrypted container and unlock procedure, and reboot. If the Frigate image needs the 4K-page kernel, switch to it in the same reboot. Do this when a short DNS outage at home is acceptable.
3. **Frigate alone:** run one camera with dog and bark detection and clips with pre-roll, viewed over an SSH tunnel. Then feed the stream in three times to simulate three cameras.
4. **Front door:** set up the subdomain, certificate, Caddy, local DNS name, and automatic VPN on both phones.
5. **Hub slice:** build login, live view, the on/off toggle, bark alerts with snapshot and clip, health and restart notices, three activity states, and message recording.
6. **Test campaign:** fault injection, privacy checks, then a 7-day soak in normal use.
7. **Decision:** review, tune, and decide on deferred hardware before the full build.

The camera acceptance test is: set up with the vendor account, update firmware, create the stream login, turn off cloud features, block it at the router, then confirm the stream survives a power cycle, a Wi-Fi restart, and two days blocked. The first camera passed it in December 2026; the two days blocked were shown by a partial watch and a later check.

| Area                      | Pass when                                                                                                                                                                                                                                                  |
| ------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Existing services         | No failed DNS lookups. Cached lookups within 10 ms of baseline at the 95th percentile, and uncached lookups within 10 ms of baseline at the median, because their slowest answers mostly reflect internet latency. VPN, SSH, VNC, and printing unaffected. |
| Pi resources, three feeds | Below 75 °C. At least 500 MB memory available. No throttling, out-of-memory kills, or skipped detection frames.                                                                                                                                            |
| Camera offline operation  | With internet blocked throughout, the stream returns unaided after a camera power cut, a router Wi-Fi restart, a Pi reboot with unlock, and 10 Frigate restarts.                                                                                           |
| Live view                 | Opens within 5 s on both phones, at home and on mobile data. Under 3 s delay, with sound, for 10 minutes without stalling.                                                                                                                                 |
| Dog detection             | Found in at least 90% of 30 spot checks while clearly in view. At most one false detection a day in an empty room.                                                                                                                                         |
| Bark detection            | At least 9 of 10 staged barks caught. At most one false bark alert a day.                                                                                                                                                                                  |
| Alerts                    | Push within 10 s in 9 of 10 trials on both locked phones. The tap opens a snapshot and a clip starting at least 5 s before the trigger.                                                                                                                    |
| Activity states           | At least 85% agreement with a manual check of 20 random moments a day over 3 days.                                                                                                                                                                         |
| Privacy                   | Outside scan shows only WireGuard. The app is unusable without VPN and login. The camera has no successful internet contact. "Off" leaves zero camera connections and no new files. Locked storage is unreadable. A revoked phone is locked out.           |
| Storage                   | Daily writes measured. Clips older than 3 days are gone. The size cap deletes oldest first.                                                                                                                                                                |
| Reliability               | 7 days with no manual intervention. Monitoring available at least 99% of "on" time.                                                                                                                                                                        |

Ground truth for the activity check comes from three days of continuous recording, as an agreed exception under five conditions: only while monitoring is on, local and encrypted, storage watched, automatic deletion, and an alert if it is still enabled after the test window. The recording uses the camera's sub stream without sound, and once it has run 72 hours, the hub pushes a daily reminder to both phones until it's off. The same exception applies at M3 on one camera, and at M9 on three cameras at low resolution.

Three feeds from one camera triple the processing load but not the Wi-Fi traffic, so three-camera Wi-Fi is confirmed only at M9.

| If this fails                               | Response                                                                                                    |
| ------------------------------------------- | ----------------------------------------------------------------------------------------------------------- |
| CPU, memory, or heat                        | Lower the detection rate, then ventilate or move the Pi, then choose between two cameras and an accelerator |
| Camera hangs or needs the cloud             | Change the model before buying more, or add a nightly restart or a smart plug                               |
| Sound detection                             | Add the USB microphone                                                                                      |
| Card writes too high                        | Add dedicated storage                                                                                       |
| Existing services degraded despite the caps | Stop, remove the monitoring stack, and reconsider separate hardware for monitoring                          |

## Roadmap

Ten milestones build all three versions on one camera, and the last one adds the other two cameras.

The work runs in five phases: the prototype (M0), v1 (M1 to M2), v2 (M3 to M5), v3 (M6 to M8), and expansion (M9), with a gate between consecutive phases. The gate after v3 is the one that releases the purchase of the other two cameras.

| Version   | Milestone                | Delivers                                                                                                                                                                               | Done when                                                                                                                                  |
| --------- | ------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------ |
|           | M0 Prototype             | The seven prototype stages, on one camera                                                                                                                                              | All gates pass                                                                                                                             |
| v1        | M1 Alerts                | Camera registry and data model for any number of cameras, rule engine (instant vs. sustained barking, cooldowns), per-person settings, events screen with snapshot and clip            | Prototype alert criteria still pass. Replay tests pass for one, two, and three cameras.                                                    |
| v1        | M2 Operations            | Full health monitoring, "no data" sessions, storage caps, nightly backup, hardened restart and unlock flow for both operators, covered-lens check, configurable end-of-session summary | 7-day one-camera soak passes. A restore from backup works.                                                                                 |
| v2        | M3 Zones and presence    | Zones per logical camera, the fused "where is he" estimate, resting, active, and not visible on the Live screen                                                                        | 85% spot-check agreement in the living room. Fusion passes on synthetic three-camera days.                                                 |
| v2        | M4 Sound and play        | Bark episodes (start, end, count, loudness), best-effort whining and howling, playing                                                                                                  | Bark log matches a manual review of two days                                                                                               |
| v2        | M5 Anxiety signals       | Time to settle, pacing, door time, with optional alerts. The camera spends a test period in the hallway for the door zone.                                                             | Signals look right on a week of replayed data, including hallway days                                                                      |
| v3        | M6 Timeline and bark log | Day strip with "no data" gaps, taps through to clips, exportable bark log                                                                                                              | A day reads correctly against its clips                                                                                                    |
| v3        | M7 Summaries             | Daily and weekly totals per monitored hour, labelled with camera coverage, compared with his typical week                                                                              | Totals match the timelines they summarise                                                                                                  |
| v3        | M8 Data lifecycle        | Roll-up of detail older than 90 days, database size cap, export                                                                                                                        | Roll-up and cap verified on test data                                                                                                      |
| Expansion | M9 Three cameras         | Three-feed load test repeated with everything running, two more cameras bought and acceptance-tested, placement, zones and thresholds for the new rooms                                | No code changes needed. All three stream after the fault tests. 7-day three-camera soak passes. 85% spot-check agreement in the new rooms. |

The whole build is roughly 30–40 focused working days plus the observation periods. There are no calendar dates, by choice. All code, configuration, and tests are written with Claude Code in the project repository, with this blueprint as its reference. The repository, dogwatch, is public under the MIT license, so it holds only code, templates with placeholders, and this sanitized copy of the blueprint. Real values, baselines, and the full blueprint stay in an ignored private folder, and a pre-commit check blocks sensitive content.

Working method:

- **Slices:** each milestone ends with something usable on the phones and a written acceptance check.
- **Record first, interpret later:** from the prototype's hub slice (stage 5), the hub logs Frigate's raw messages (metadata only) for 30 days, with automatic deletion and a size cap.
- **Data model up front:** tables for cameras, sessions, state periods, bark episodes, alerts, and health are designed once at the start, for any number of cameras.
- **Safe deploys:** pinned versions, tests before each deploy, a database backup before any schema change, and one-command rollback.
- **Time boxes:** each of M3 to M5 gets a time box, because activity tuning is open-ended.

One camera cannot show everything, so three techniques cover the gaps until M9:

- **Three feeds:** the one stream is fed in three times to test load, at the prototype and again just before buying.
- **Room rotation:** the camera spends test periods in the hallway and dining area, so the door and bowl zones are built on real data. Each room is its own logical camera with its own zones, so moving it changes no code.
- **Synthetic days:** recordings from different rooms are merged into three-camera replay days, which exercise the fused location, room changes, and pacing.

Only three-camera Wi-Fi and truly simultaneous views wait for M9.

| Decision waiting on a test                                   | Decided by                               | Affects     |
| ------------------------------------------------------------ | ---------------------------------------- | ----------- |
| Detection settings, Pi placement and ventilation             | Prototype resource and temperature gates | M1 onward   |
| USB microphone, and whether whining detection stays in scope | Prototype bark-detection gate            | M1, M4      |
| Nightly camera restart or smart plugs                        | How often the camera hangs               | M2          |
| Dedicated storage                                            | Measured daily writes                    | M2          |
| Keeping the Tapo C100 for the other two                      | Offline-operation gate and a year of use | M9 purchase |
| Two vs. three cameras, accelerator                           | Three-feed tests at M0 and M9            | M9          |

## Installation and dog-proofing

Each camera sits about 2 m up on a shelf or removable adhesive, tilted so the floor fills the frame, with nothing he can reach or chew.

Placement rules:

- **Height:** about 2 m, and not above furniture he can climb.
- **Tilt:** the floor should fill most of the frame. Expect a blind strip of roughly a metre directly below each camera.
- **Blind strips:** he sleeps on the floor anywhere, so each strip should fall on furniture or be covered by another camera.
- **Distance:** keep his main resting spots within about 5 m of a camera.
- **Light:** place cameras beside or on the window wall, looking away from the glass.
- **Overlap:** every doorway between areas is visible to at least one camera.
- **Wi-Fi:** check each camera's signal at its intended spot before fixing it.

| Area                    | Must be in view                                                 | Watch for                                                                                                                     |
| ----------------------- | --------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------- |
| Living room             | The couch, his bed, the floor between them                      | Windows in the background. A TV screen in view needs a mask.                                                                  |
| Dining area and kitchen | The bowls and the floor around them                             | Furniture that hides the floor from a high camera, so pick a side angle that can see it. Appliance noise near the microphone. |
| Hallway and entrance    | The inside of the front door and the floor 1–2 m in front of it | A mirror in view needs a mask so he is not detected twice. Noise from outside the door.                                       |

Mounting without drilling:

- **Shelf first:** set the camera back from the edge and fix the base with removable putty so it cannot be nudged.
- **Adhesive otherwise:** removable strips rated well above 70 g, on a clean, smooth, painted surface.
- **Fall protection:** clip the cable close to the camera, so a fallen camera hangs high.

Dog-proofing:

- **Cables:** behind furniture where possible, in trunking or a cord protector where exposed, with no hanging loops.
- **Adapters:** in outlets behind furniture.
- **Small parts:** lens covers that stay attached, because loose caps can be swallowed.
- **Inspection:** check each room from his eye level and tug every cable.

Turning monitoring off goes with closing the lens covers, and opening the covers goes with turning it back on. When monitoring turns on, the hub warns you if a lens still looks covered.

Installation sequence, for the living-room camera first and the other two at M9:

1. Bench-test each camera and set it up in the app, with its own detection and notifications off.
2. Place it temporarily and check floor coverage, glare, and Wi-Fi signal.
3. Walk him through his spots while watching Frigate's debug view, and fix blind spots.
4. Fix the mount and save a reference snapshot, so the view can be restored after a bump.
5. Route and protect the cables, then inspect from his eye level.
6. Draw the zones and masks, and confirm each zone with him in it.
7. Log a normal day of ambient sound, then set each camera's loudness threshold.
8. For the first week, watch how he reacts to the cameras and re-check the adhesive.

## Operations and maintenance

The system looks after itself and asks for about 15 minutes a month.

What runs by itself:

- **Retention:** clips are deleted after 3 days, raw messages after 30, and detailed stats roll up after 90, each under its size cap.
- **Certificates:** Caddy renews them, and the hub warns if expiry gets close.
- **Recovery:** containers restart on failure, and the hub reports anything that stays down.
- **Proof of life:** a short push when each monitoring session ends, which each person can switch off.
- **Backups:** a nightly copy of the hub database and Frigate configuration, kept inside the encrypted container.

| When                             | Task                                                                                                                                                     |
| -------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Monthly                          | Install Pi OS updates, holding back a kernel, bootloader, or network package younger than two weeks; reboot at a convenient time, then unlock            |
| Monthly                          | Glance at the health page: free space, temperature, camera drop-outs, last backup                                                                        |
| Monthly                          | Wipe the lenses, and check adhesive and cables                                                                                                           |
| Quarterly                        | Upgrade Frigate, Caddy, and Mosquitto deliberately, one at a time. After a Frigate upgrade, check that its container layer on the card holds nothing new |
| Quarterly                        | Rebuild the hub on the current Go release and scan its dependencies for known vulnerabilities                                                            |
| Quarterly                        | Repeat the privacy checks: outside port scan, LAN port scan, camera block                                                                                |
| Quarterly                        | Restore last night's backup to a scratch location                                                                                                        |
| Quarterly                        | Review VPN profiles and app sessions, and revoke anything unused                                                                                         |
| Yearly                           | Check that the router still receives security updates, and plan a replacement if not                                                                     |
| Yearly                           | Confirm the DNS account is still active                                                                                                                  |
| After any router update or reset | Confirm the camera block, address reservations, and port forward survived                                                                                |

A quick test of the camera block: open the Tapo app on mobile data, and the cameras must show as offline.

Update policy:

- **Pinned versions:** nothing in the stack updates itself; the Pi's own Debian security updates still install each night between 02:30 and 03:00, under a write cap. For Frigate, wait for the first point release of a new version. Docker's packages and netfilter-persistent are held, so routine updates can't restart Docker or wipe its firewall rules, and netfilter-persistent's save command is never run while Docker runs.
- **Upgrade routine:** read the release notes, back up, upgrade, run the replay tests, then spot-check live view and one alert.
- **Camera firmware:** update rarely and deliberately, but apply important security updates. Do one camera first and repeat the acceptance test.
- **Phones:** re-test push and the installed app after each major iOS or Android update.

Backups are kept on the Pi, inside the encrypted container. Configuration templates, without real values or secrets, live in the project repository.

Both users can operate the system. The storage passphrase and a one-page quick card live in a shared password-manager entry. Each phone has an SSH app whose key can only unlock and restart.

| Situation                   | Response                                                                                                                                                                                                 |
| --------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Pi restarted                | Unlock over SSH, then confirm the cameras and the health page                                                                                                                                            |
| Camera offline              | Both phones are told after 2 minutes without a picture while monitoring is on, and again when it's back. Power-cycle it. If it recurs, apply the nightly restart or smart plug decided in the prototype. |
| Phone lost                  | Revoke its VPN profile and app sessions, remove its push address, and change that person's password                                                                                                      |
| Card failure                | Reinstall the Pi on a new card, set up the existing services again, recreate the container, and rebuild from the repository                                                                              |
| Pi stolen                   | Rebuild with new VPN keys for every device, change the Wi-Fi password, and replace the DNS token, certificate, and push keys                                                                             |
| Moving home or a new router | Re-create the reservations, block rule, port forward, and local DNS name, then repeat the privacy checks                                                                                                 |
| Shutting the system down    | Destroy the container key, factory-reset the cameras, and remove the cameras from the Tapo account, and delete the app's DNS name                                                                        |

The only recurring cost is electricity, about 100 kWh a year by estimate. Each camera typically draws 2.5 W.

## Accepted risks and open decisions

The design runs Frigate outside its recommended setup in two ways, and the prototype exists to find out whether that holds.

| Risk                                                                     | Why it is accepted                                                | Check or exit                                                                                                                      |
| ------------------------------------------------------------------------ | ----------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------- |
| CPU-only detection, which Frigate's documentation does not recommend     | An accelerator would use most of the budget                       | Prototype resource gate. Hailo accelerator as fallback.                                                                            |
| Wi-Fi cameras, which Frigate's maintainers advise against                | Wired cameras in three rooms are beyond the budget                | Reconnect handling, fault tests, and the 7-day soaks                                                                               |
| Three real cameras are tested last                                       | Spending is deferred until everything works on one camera         | Three-feed load tests, synthetic three-camera days, and a design with no per-camera code. Fallback: two cameras or an accelerator. |
| The C100 may be changed or discontinued by M9                            | Buying all three now would defeat the staged plan                 | Any camera that passes the acceptance test can be added                                                                            |
| History before M9 covers one room                                        | The other rooms have no camera yet                                | Every session records its camera coverage, and the baseline restarts at M9                                                         |
| Tapo cameras blocked from the internet sometimes hang until power-cycled | Nothing else at this price is as widely used locally              | Acceptance test, then a nightly restart, a smart plug, or another model                                                            |
| Monitoring off is software-only                                          | A master toggle and lens covers were preferred to power switching | Optional switched socket adapters                                                                                                  |
| Activity states are approximate                                          | Existing models only, no training                                 | 85% spot-check gates and time-boxed tuning                                                                                         |
| iPhone alerts depend on Apple keeping Home Screen web apps               | A native app needs a paid developer account                       | Re-test after each major iOS update                                                                                                |

No open decisions remain beyond those waiting on the prototype's tests.

## Sources

Facts were looked up during planning in November 2026.

- **Camera:** [Tapo C100 specifications](https://www.tapo.com/en/product/tapo-c100-security-camera/specs), [Tapo C100 datasheet](https://static.tp-link.com/upload/product-overview/2024/202407/20240715/Tapo%20C100%205.0&5.6&5.8_Datasheet.pdf), [local streams and blocking](https://www.xda-developers.com/tapo-c210-camera-local-onvif-rtsp-puts-cloud-only-cameras-to-shame/)
- **Camera hang reports:** [Frigate discussion 20551](https://github.com/blakeblackshear/frigate/discussions/20551), [go2rtc issue 1922](https://github.com/AlexxIT/go2rtc/issues/1922)
- **Frigate:** [0.18 release notes](https://github.com/blakeblackshear/frigate/discussions/24252), [MQTT topics](https://docs.frigate.video/integrations/mqtt/), [object detectors](https://docs.frigate.video/configuration/object_detectors/), [recommended hardware](https://docs.frigate.video/frigate/hardware/), [live view](https://docs.frigate.video/configuration/live), [zones](https://docs.frigate.video/configuration/zones), [masks](https://docs.frigate.video/configuration/masks)
- **Go stack:** [Go 1.27 release notes](https://go.dev/doc/go1.27), [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite@v1.60.1), [webpush-go package](https://packages.debian.org/source/sid/golang-github-sherclockholmes-webpush-go)
- **HTTPS:** [Let's Encrypt DNS challenge for internal services](https://community.letsencrypt.org/t/how-to-get-ssl-behind-a-shared-public-ip/198371)
