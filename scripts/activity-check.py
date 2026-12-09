#!/usr/bin/env python3

import argparse
import json
import random
import subprocess
import sys
import time
from datetime import datetime
from pathlib import Path

DB = "/srv/dogwatch/hub/data/hub.db"
LABELS = ("not_visible", "resting", "active", "playing")
MOMENTS = 20
SETTLE_MS = 5 * 60 * 1000  # each session's first minutes are left out
PASS_PCT = 85

# Runs where the database is, as the hub's user, and only reads it.
READ = """
import json, sqlite3, sys, time
path, start, end = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
db = sqlite3.connect(f"file:{path}?mode=ro", uri=True)
overlap = "started_at < ? AND (ended_at IS NULL OR ended_at > ?)"
print(json.dumps({
    "now": int(time.time() * 1000),
    "sessions": db.execute(
        "SELECT started_at, ended_at FROM monitoring_session WHERE started_at IS NOT NULL AND " + overlap,
        (end, start)).fetchall(),
    "periods": db.execute(
        "SELECT state, started_at, ended_at FROM state_period WHERE track = 'activity' AND " + overlap +
        " ORDER BY started_at, id", (end, start)).fetchall(),
}))
"""


def day_bounds(day):
    d = datetime.strptime(day, "%Y-%m-%d")
    start = int(time.mktime(d.timetuple()) * 1000)
    nxt = datetime.fromordinal(d.toordinal() + 1)
    return start, int(time.mktime(nxt.timetuple()) * 1000)


def read_day(start, end, db):
    if db:
        cmd = [sys.executable, "-I", "-", db, str(start), str(end)]
    else:
        cmd = [
            "ssh",
            "dogpi",
            "sudo",
            "setpriv",
            "--reuid=10001",
            "--regid=10001",
            "--clear-groups",
            "python3",
            "-I",
            "-",
            DB,
            str(start),
            str(end),
        ]
    out = subprocess.run(cmd, input=READ, capture_output=True, text=True)
    if out.returncode != 0:
        sys.exit("reading the hub's database failed:\n" + out.stderr.strip())
    return json.loads(out.stdout)


def subtract(spans, holes):
    for h0, h1 in holes:
        out = []
        for s0, s1 in spans:
            if h1 <= s0 or h0 >= s1:
                out.append((s0, s1))
                continue
            if s0 < h0:
                out.append((s0, h0))
            if h1 < s1:
                out.append((h1, s1))
        spans = out
    return spans


def eligible(data, start, end):
    stop = min(end, data["now"])
    spans = []
    for s0, s1 in data["sessions"]:
        a, b = max(start, s0 + SETTLE_MS), min(stop, s1 if s1 is not None else stop)
        if a < b:
            spans.append((a, b))
    holes = [
        (p0, p1 if p1 is not None else stop)
        for state, p0, p1 in data["periods"]
        if state == "no_data"
    ]
    return subtract(sorted(spans), holes)


def state_at(periods, t):
    found = "none"
    for state, p0, p1 in periods:
        if p0 <= t and (p1 is None or t < p1):
            found = state
    return found


def clock(ms):
    return datetime.fromtimestamp(ms / 1000).strftime("%H:%M:%S")


def pick(args):
    start, end = day_bounds(args.day)
    txt, hub = args.dir / f"{args.day}.txt", args.dir / f"{args.day}.hub.json"
    if txt.exists() or hub.exists():
        sys.exit(f"{txt} or {hub} exists already; move it away to pick again")
    data = read_day(start, end, args.db)
    spans = eligible(data, start, end)
    seconds = sorted({s for a, b in spans for s in range(-(-a // 1000), -(-b // 1000))})
    if len(seconds) < MOMENTS:
        sys.exit(
            f"only {len(seconds)} s of confirmed monitoring on {args.day}; {MOMENTS} moments are needed"
        )
    chosen = sorted(random.SystemRandom().sample(seconds, MOMENTS))
    moments = {clock(s * 1000): state_at(data["periods"], s * 1000) for s in chosen}
    args.dir.mkdir(parents=True, exist_ok=True)
    hub.write_text(json.dumps({"day": args.day, "states": moments}, indent=1) + "\n")
    lines = [
        f"# Activity check, {args.day}: watch ground_truth in Frigate at each time,",
        "# then write after the time what you see: " + ", ".join(LABELS) + ".",
    ]
    txt.write_text("\n".join(lines + [f"{t} " for t in moments]) + "\n")
    print(
        f"{MOMENTS} moments in {txt}. The hub's states are in {hub}: don't open it before scoring."
    )


def score(args):
    agree = total = 0
    for day in args.day:
        txt, hub = args.dir / f"{day}.txt", args.dir / f"{day}.hub.json"
        states = json.loads(hub.read_text())["states"]
        yours = {}
        for n, line in enumerate(txt.read_text().splitlines(), 1):
            if not line.strip() or line.startswith("#"):
                continue
            parts = line.split()
            if len(parts) == 1 and parts[0] in states:
                continue  # unlabelled: reported below
            if len(parts) != 2 or parts[0] not in states or parts[1] not in LABELS:
                sys.exit(
                    f"{txt}:{n}: want a time from the list and one of {', '.join(LABELS)}: {line!r}"
                )
            yours[parts[0]] = parts[1]
        missing = sorted(set(states) - set(yours))
        if missing:
            sys.exit(f"{txt}: no label for {', '.join(missing)}")
        differ = [
            (t, yours[t], states[t]) for t in sorted(states) if yours[t] != states[t]
        ]
        n_agree = len(states) - len(differ)
        print(
            f"{day}: {n_agree} of {len(states)} agree ({100 * n_agree / len(states):.0f}%)"
        )
        for t, y, h in differ:
            print(f"  {t}  you: {y}, hub: {h}")
        agree, total = agree + n_agree, total + len(states)
    pct = 100 * agree / total
    verdict = "pass" if pct >= PASS_PCT else "fail"
    print(f"All: {agree} of {total} agree ({pct:.0f}%): {verdict}, {PASS_PCT}% needed")


def main():
    root = Path(__file__).resolve().parent.parent
    p = argparse.ArgumentParser(
        description="The activity check: blind random moments, then agreement with the hub's states."
    )
    p.add_argument(
        "--dir",
        type=Path,
        default=root / "private" / "activity-check",
        help="where the files go",
    )
    sub = p.add_subparsers(dest="cmd", required=True)
    pk = sub.add_parser(
        "pick", help=f"pick {MOMENTS} random moments of a day's confirmed monitoring"
    )
    pk.add_argument("day", help="YYYY-MM-DD, local time")
    pk.add_argument(
        "--db", help="read this database file instead of the hub's on the Pi"
    )
    sc = sub.add_parser("score", help="compare your labels with the hub's states")
    sc.add_argument("day", nargs="+", help="YYYY-MM-DD")
    args = p.parse_args()
    if args.cmd == "pick":
        pick(args)
    else:
        score(args)


if __name__ == "__main__":
    main()
