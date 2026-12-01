#!/usr/bin/env bash

set -euo pipefail
export LC_ALL=C

umask 077
root=$(cd "$(dirname "$0")/../.." && pwd)
day=$(ssh dogpi 'sed -n "2s/T.*//p" dogmon-baseline/metrics.csv')
if [ -z "$day" ]; then
  echo "summarize: no samples on the Pi yet" >&2
  exit 1
fi
out="$root/private/baselines/$day"
mkdir -p "$out"
scp -q dogpi:dogmon-baseline/metrics.csv dogpi:dogmon-baseline/dns.csv "$out/"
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
