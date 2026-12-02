#!/bin/bash

set -euo pipefail
export PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C

name=dogwatch
mnt=/srv/dogwatch

die() {
  echo "dogwatch-lock: $*" >&2
  exit 1
}

[ "$(id -u)" -eq 0 ] || die "run it with sudo"

# Containers keep their data only in bind mounts under the mount point.
if systemctl is-active --quiet docker; then
  for id in $(docker ps -q); do
    sources=$(docker inspect -f '{{range .Mounts}}{{println .Source}}{{end}}' "$id")
    if grep -qE "^$mnt(/|$)" <<<"$sources"; then
      echo "Stopping container $(docker inspect -f '{{.Name}}' "$id" | tr -d /)"
      docker stop "$id" >/dev/null
    fi
  done
fi

if mountpoint -q "$mnt"; then
  umount "$mnt" || die "unmount failed, still unlocked; see what uses it with: sudo fuser -vm $mnt"
fi
if [ -e "/dev/mapper/$name" ]; then
  cryptsetup close "$name"
fi

flags=$(lsattr -d "$mnt" | cut -d' ' -f1)
[[ $flags == *i* ]] || die "locked, but $mnt is not immutable; fix with: sudo chattr +i $mnt"
echo "Locked: $mnt is unmounted and immutable."
