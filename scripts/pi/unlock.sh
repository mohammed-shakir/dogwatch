#!/bin/bash

set -euo pipefail
export PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C

image=/var/lib/dogwatch/container.img
name=dogwatch
mnt=/srv/dogwatch

die() {
  echo "dogwatch-unlock: $*" >&2
  exit 1
}

# The compose file lives in the container, so the stack can only start once
# it is unlocked.
start_stack() {
  if [ -f "$mnt/compose.yml" ]; then
    docker compose -f "$mnt/compose.yml" up -d
  fi
}

# Tells both phones, after a real unlock only. A failed notice doesn't undo
# the unlock.
unlock_notice() {
  if [ -f "$mnt/compose.yml" ]; then
    docker compose -f "$mnt/compose.yml" exec -T hub /hub unlock-notice </dev/null ||
      echo "dogwatch-unlock: the unlock notice failed; the stack is up" >&2
  fi
}

[ "$(id -u)" -eq 0 ] || die "run it with sudo"
[ -t 0 ] || die "run it in an interactive terminal (ssh -t), so you can type the passphrase"

if mountpoint -q "$mnt"; then
  echo "Already unlocked: $mnt is mounted."
  start_stack
  exit 0
fi
# While locked the mount point is immutable and empty. Anything in it was
# written unencrypted, and mounting over it would hide that.
[ -z "$(ls -A "$mnt")" ] || die "$mnt is not empty while locked; check what wrote there before unlocking"

[ -e "/dev/mapper/$name" ] || cryptsetup open --type luks2 "$image" "$name"
if ! mount -o nodev,nosuid,noatime "/dev/mapper/$name" "$mnt"; then
  cryptsetup close "$name"
  die "mount failed; the container is locked again"
fi
echo "Unlocked: $mnt is mounted."
start_stack
unlock_notice
