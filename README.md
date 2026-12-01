# Dogwatch

A self-hosted dog monitor for a Raspberry Pi 5.

Wi-Fi cameras feed [Frigate](https://frigate.video/) for video and detection.
A small Go service, the hub, turns Frigate's events into alerts, activity
states (resting, active, playing, barking, pacing, at the door), and daily and
weekly statistics, and serves an installable web app to phones over a VPN.
Video, audio, and data stay on the Pi; only short, end-to-end encrypted push
labels leave the home.

The design, requirements, and acceptance criteria are in
[docs/blueprint.md](docs/blueprint.md).

## Layout

| Folder                   | Contents                   |
| ------------------------ | -------------------------- |
| [docs/](docs/)           | Public blueprint           |
| [scripts/](scripts/)     | Helper scripts             |
| [deploy/](deploy/)       | Configuration templates    |
| [hub/](hub/)             | The Go service             |
| [.githooks/](.githooks/) | Pre-commit check           |

## Working in this repository

Real configuration and notes stay in an ignored `private/`
folder. A pre-commit check blocks staged changes that look sensitive. Enable
it once per clone:

```sh
git config core.hooksPath .githooks
```

The check needs a `private/denylist.txt` with at least one entry (one string
per line).

## License

MIT. See [LICENSE](LICENSE).
