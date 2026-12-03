#!/bin/bash

set -u
export PATH=/usr/local/bin:/usr/bin:/bin LC_ALL=C

# to_seconds DURATION: prints a duration such as 24h or 90m in seconds.
to_seconds() {
  [[ $1 =~ ^([1-9][0-9]*)([hm])$ ]] || return 1
  if [ "${BASH_REMATCH[2]}" = h ]; then
    echo $((BASH_REMATCH[1] * 3600))
  else
    echo $((BASH_REMATCH[1] * 60))
  fi
}

if ! run=$(to_seconds "${1:-24h}"); then
  echo "usage: sampler.sh [DURATION], such as 24h (the default), 1h, or 90m" >&2
  exit 2
fi

disk=mmcblk0
common="google.com apple.com microsoft.com wikipedia.org cloudflare.com"
random_parent=example.com
end=$(($(date +%s) + run))

cd "$HOME/dogmon-baseline" || exit 1
[ -s metrics.csv ] || echo "time,load1,cpu_pct,mem_avail_mb,temp_c,throttled,sectors_written" >metrics.csv
[ -s dns.csv ] || echo "time,kind,name,status,ms" >dns.csv

# Sets busy and total to the CPU time counters from /proc/stat.
cpu_times() {
  local user nice system idle iowait irq softirq steal
  read -r _ user nice system idle iowait irq softirq steal _ </proc/stat
  busy=$((user + nice + system + irq + softirq + steal))
  total=$((busy + idle + iowait))
}

random_name() {
  echo "dogmon-$(od -An -N6 -tx1 /dev/urandom | tr -d ' \n').$random_parent"
}

dns_probe() {
  local now=$1 name kind out status ms
  for name in $common "$(random_name)" "$(random_name)"; do
    case $name in *".$random_parent") kind=random ;; *) kind=common ;; esac
    out=$(dig @127.0.0.1 +tries=1 +time=5 "$name" A 2>&1)
    status=$(printf '%s\n' "$out" | sed -n 's/.*->>HEADER<<-.* status: \([A-Z]*\),.*/\1/p')
    ms=$(printf '%s\n' "$out" | sed -n 's/^;; Query time: \([0-9]*\) msec$/\1/p')
    if [ -z "$status" ]; then
      case $out in *"timed out"*) status=TIMEOUT ;; *) status=ERROR ;; esac
      ms=
    fi
    echo "$now,$kind,$name,$status,$ms" >>dns.csv
  done
}

echo "sampler started at $(date -Is), pid $$, ends at $(date -Is -d "@$end")"
# Looks up the common names once, unrecorded, so "common" lookups are cached ones.
for name in $common; do
  dig @127.0.0.1 +tries=1 +time=5 "$name" A >/dev/null 2>&1
done
cpu_times
prev_busy=$busy prev_total=$total
while :; do
  sleep $((60 - $(date +%s) % 60))
  t=$(date +%s)
  [ "$t" -lt "$end" ] || break
  now=$(date -Is -d "@$t")

  cpu_times
  cpu=$(((busy - prev_busy) * 1000 / (total - prev_total)))
  prev_busy=$busy prev_total=$total
  read -r load _ </proc/loadavg
  mem=$(awk '/^MemAvailable:/ { printf "%d", $2 / 1024 }' /proc/meminfo)
  temp=$(awk '{ printf "%.1f", $1 / 1000 }' /sys/class/thermal/thermal_zone0/temp)
  throttled=$(vcgencmd get_throttled 2>/dev/null)
  throttled=${throttled#throttled=}
  read -r _ _ _ _ _ _ sectors _ <"/sys/block/$disk/stat"
  echo "$now,$load,$((cpu / 10)).$((cpu % 10)),$mem,$temp,$throttled,$sectors" >>metrics.csv

  if [ $((t / 60 % 5)) -eq 0 ]; then
    dns_probe "$now" &
  fi
done
wait
echo "sampler finished at $(date -Is)"
