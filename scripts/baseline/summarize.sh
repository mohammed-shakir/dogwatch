#!/usr/bin/env bash

set -euo pipefail
export LC_ALL=C

# to_seconds DURATION: prints a duration such as 24h or 90m in seconds.
to_seconds() {
  [[ $1 =~ ^([1-9][0-9]*)([hm])$ ]] || return 1
  if [ "${BASH_REMATCH[2]}" = h ]; then
    echo $((BASH_REMATCH[1] * 3600))
  else
    echo $((BASH_REMATCH[1] * 60))
  fi
}

if ! window=$(to_seconds "${1:-24h}"); then
  echo "usage: summarize.sh [DURATION], such as 24h (the default), 1h, or 90m" >&2
  exit 2
fi

umask 077
root=$(cd "$(dirname "$0")/../.." && pwd)
mkdir -p "$root/private/baselines"
tmp=$(mktemp -d "$root/private/baselines/.summarize.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
scp -q dogpi:dogmon-baseline/metrics.csv dogpi:dogmon-baseline/dns.csv "$tmp/"
last=$(tail -n 1 "$tmp/metrics.csv" | cut -d, -f1)
if [ "$last" = time ]; then
  echo "summarize: no samples on the Pi yet" >&2
  exit 1
fi
start=$(($(date -d "$last" +%s) - window))

# recent FILE: prints the header and the rows from the window.
recent() {
  TZ=UTC awk -F, -v start="$start" '
        # Unix time of an ISO 8601 time with an offset, such as 2026-12-01T17:08:00+01:00.
        function epoch(t,   d, z) {
            d = substr(t, 1, 19); gsub(/[-T:]/, " ", d)
            z = substr(t, 21, 2) * 3600 + substr(t, 24, 2) * 60
            return mktime(d) - (substr(t, 20, 1) == "-" ? -z : z)
        }
        NR == 1 || epoch($1) >= start' "$1"
}
recent "$tmp/metrics.csv" >"$tmp/metrics.recent"
recent "$tmp/dns.csv" >"$tmp/dns.recent"
day=$(sed -n '2s/T.*//p' "$tmp/metrics.recent")
out="$root/private/baselines/$day"
mkdir -p "$out"
mv "$tmp/metrics.recent" "$out/metrics.csv"
mv "$tmp/dns.recent" "$out/dns.csv"
metrics="$out/metrics.csv" dns="$out/dns.csv"

# values FILE N [FILTER]: values of column N, skipping the header and blanks.
values() { awk -F, -v n="$2" "NR > 1 && \$n != \"\" ${3:+&& ($3)} { print \$n }" "$1"; }

# Reads numbers on stdin and prints the median and the 95th percentile.
percentiles() {
  sort -g | awk '
        function rank(p,   r) { r = int(p * NR); if (r < p * NR) r++; return r < 1 ? 1 : r }
        { v[NR] = $1 }
        END { if (NR) printf "%10s %10s\n", v[rank(0.5)], v[rank(0.95)]; else print "   no data" }'
}

row() { printf '%-22s %s\n' "$1" "$(values "${@:2}" | percentiles)"; }

{
  first=$(sed -n '2s/,.*//p' "$metrics")
  last=$(tail -n 1 "$metrics" | cut -d, -f1)
  seconds=$(($(date -d "$last" +%s) - $(date -d "$first" +%s)))
  echo "Baseline $first to $last ($((seconds / 3600)) h $((seconds % 3600 / 60)) min, $(($(wc -l <"$metrics") - 1)) samples)"
  echo
  printf '%-22s %10s %10s\n' "" median p95
  row "Load (1 min)" "$metrics" 2
  row "CPU %" "$metrics" 3
  row "Available memory MB" "$metrics" 4
  row "Temperature C" "$metrics" 5
  row "DNS common ms" "$dns" 5 '$2 == "common" && $4 ~ /^(NOERROR|NXDOMAIN)$/'
  row "DNS random ms" "$dns" 5 '$2 == "random" && $4 ~ /^(NOERROR|NXDOMAIN)$/'
  echo
  awk -F, 'NR > 1 { n++; s[$4]++; if ($4 ~ /^(TIMEOUT|SERVFAIL|ERROR)$/) f++ }
        END {
            printf "DNS failures: %d of %d queries\n", f, n
            printf "DNS statuses:"; for (k in s) printf " %s=%d", k, s[k]; print ""
        }' "$dns"
  echo "Max temperature: $(values "$metrics" 5 | sort -g | tail -n 1) C"
  echo "Min available memory: $(values "$metrics" 4 | sort -g | head -n 1) MB"
  echo "Throttled flags seen: $(values "$metrics" 6 | sort -u | paste -sd ' ')"
  # The sector counter restarts at boot, so a drop means a reboot.
  awk -F, -v seconds="$seconds" '
        NR > 2 { w += ($7 >= prev) ? $7 - prev : $7 }
        NR > 1 { prev = $7 }
        END {
            gb = w * 512 / 1e9
            printf "SD card writes: %.2f GB in total, %.2f GB per day\n", gb, seconds ? gb * 86400 / seconds : 0
        }' "$metrics"
} | tee "$out/summary.txt"
