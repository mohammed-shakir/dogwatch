# dogwatch

A private, self-hosted dog monitor for a Raspberry Pi 5.

Wi-Fi cameras feed [Frigate](https://frigate.video/) for video and detection.
A small Go service, the hub, turns Frigate's events into alerts, activity
states (resting, active, playing, barking, pacing, at the door), and daily and
weekly statistics, and serves an installable web app to phones over a VPN.
Video, audio, and data stay on the Pi; only short, end-to-end encrypted push
labels leave the home.

The system runs next to services already on the Pi without disturbing them.
It is built and proven on one camera before growing to three, and cameras are
configuration, not code.

Status: planning. There is no application code yet.

## Milestones

| Milestone | Delivers |
| --- | --- |
| M0 Prototype | One camera end to end: baselines, Frigate, HTTPS over the VPN, a thin hub slice, a test campaign, and a 7-day soak |
| M1 Alerts (v1) | Camera registry and data model for any number of cameras, bark alert rules with cooldowns, per-person settings, events with snapshot and clip |
| M2 Operations (v1) | Health monitoring, "no data" sessions, storage caps, nightly backup, restart and unlock flow, covered-lens check, end-of-session summary |
| M3 Zones and presence (v2) | Zones per camera, one fused location across cameras, resting, active, and not visible |
| M4 Sound and play (v2) | Bark episodes, best-effort whining and howling, playing |
| M5 Anxiety signals (v2) | Time to settle, pacing, time at the door, with optional alerts |
| M6 Timeline and bark log (v3) | Day timeline with "no data" gaps, links to clips, exportable bark log |
| M7 Summaries (v3) | Daily and weekly totals per monitored hour, labelled with camera coverage |
| M8 Data lifecycle (v3) | Roll-up of detail older than 90 days, database size cap, export |
| M9 Three cameras | Two more cameras added through configuration only, load and fault tests, 7-day soak |

The design, requirements, and acceptance criteria are in
[docs/blueprint.md](docs/blueprint.md).

## Layout

| Folder | Contents |
| --- | --- |
| [docs/](docs/) | Public blueprint |
| [scripts/](scripts/) | Helper scripts (none yet) |
| [deploy/](deploy/) | Configuration templates (later) |
| [hub/](hub/) | The Go service (later) |
| [.githooks/](.githooks/) | Pre-commit check |

## Working in this repository

This repository is public. It holds code and `*.example` configuration
templates only; real configuration and notes stay in an ignored `private/`
folder. A pre-commit check blocks staged changes that look sensitive. Enable
it once per clone:

```sh
git config core.hooksPath .githooks
```

The check needs a `private/denylist.txt` with at least one entry (one string
per line; lines starting with `#` are comments).

## License

MIT. See [LICENSE](LICENSE).
