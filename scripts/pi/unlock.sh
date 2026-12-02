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

[ "$(id -u)" -eq 0 ] || die "run it with sudo"
[ -t 0 ] || die "run it in an interactive terminal (ssh -t), so you can type the passphrase"

if mountpoint -q "$mnt"; then
  echo "Already unlocked: $mnt is mounted."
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
