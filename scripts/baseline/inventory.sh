#!/usr/bin/env bash

set -euo pipefail

umask 077
root=$(cd "$(dirname "$0")/../.." && pwd)
out="$root/private/baselines/$(date +%F)"
mkdir -p "$out"

redact() {
  awk '
    function public(ip,   o) {
        split(ip, o, ".")
        if (o[1] > 255 || o[2] > 255 || o[3] > 255 || o[4] > 255) return 0
        if (o[1] == 0 || o[1] == 10 || o[1] == 127 || o[1] >= 224) return 0
        if (o[1] == 100 && o[2] >= 64 && o[2] < 128) return 0
        if (o[1] == 169 && o[2] == 254) return 0
        if (o[1] == 172 && o[2] >= 16 && o[2] < 32) return 0
        if (o[1] == 192 && o[2] == 168) return 0
        return 1
    }
    function scrub(t,   r, q) {
        if (t ~ /^[23][0-9A-Fa-f][0-9A-Fa-f][0-9A-Fa-f]:.*:/) return "<global-ipv6>"
        r = ""
        while (match(t, /[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/)) {
            q = substr(t, RSTART, RLENGTH)
            r = r substr(t, 1, RSTART - 1) (public(q) ? "<public-ipv4>" : q)
            t = substr(t, RSTART + RLENGTH)
        }
        return r t
    }
    {
        gsub(/[A-Za-z0-9+\/]{43}=/, "<key>")
        s = $0; line = ""
        while (match(s, /[0-9A-Fa-f.:]+/)) {
            start = RSTART; len = RLENGTH    # scrub() calls match() too
            line = line substr(s, 1, start - 1) scrub(substr(s, start, len))
            s = substr(s, start + len)
        }
        print line s
    }'
}

remote=$(
  cat <<'REMOTE'
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C
if ! sudo -n true 2>/dev/null; then
    echo "inventory: sudo asks for a password on the Pi; nothing captured." >&2
    exit 1
fi

section() { printf '\n## %s\n' "$1"; }
run() {
    local out status=0
    printf '\n$ %s\n' "$1"
    out=$(bash -c "$1" 2>&1) || status=$?
    printf '%s\n' "${out:-(no output)}"
    [ "$status" -eq 0 ] || echo "(exit status $status)"
}

section "Capture"
run 'date -Is'
run 'uptime'

section "Hardware and OS"
run 'tr -d "\0" < /proc/device-tree/model; echo'
run 'grep -E "^(PRETTY_NAME|VERSION_ID|VERSION_CODENAME)=" /etc/os-release'
run 'uname -srvm'
run 'dpkg --print-architecture'
run 'getconf PAGESIZE'

section "Memory cgroup controller"
run 'stat -fc %T /sys/fs/cgroup'
run 'cat /sys/fs/cgroup/cgroup.controllers'
run 'grep -qw memory /sys/fs/cgroup/cgroup.controllers && echo "memory controller: enabled" || echo "memory controller: NOT enabled"'
run 'tr " " "\n" < /proc/cmdline | grep cgroup || echo "(no cgroup options on the kernel command line)"'

section "Memory, swap, temperature, throttling"
run 'free -m'
run 'swapon --show'
run 'zramctl'
run 'vcgencmd measure_temp'
run 'vcgencmd get_throttled'

section "Disk"
run 'df -hT -x tmpfs -x devtmpfs'
run 'lsblk -e 1,7 -o NAME,TYPE,SIZE,FSTYPE,MOUNTPOINT'

section "Listening TCP and UDP ports"
run 'sudo -n ss -tulpn'

section "IP forwarding"
run 'sysctl net.ipv4.ip_forward net.ipv6.conf.all.forwarding'
run 'grep -rsH forward /etc/sysctl.conf /etc/sysctl.d /usr/lib/sysctl.d | grep -v ":[[:space:]]*#" || echo "(not set in any sysctl file)"'

section "Firewall"
run 'iptables -V'
run 'update-alternatives --query iptables | grep -E "^(Status|Value):"'
run 'for u in nftables netfilter-persistent ufw firewalld; do echo "$u: $(systemctl is-enabled $u 2>&1)"; done'
run 'command -v ufw > /dev/null && sudo -n ufw status verbose || echo "ufw: not installed"'
run 'sudo -n iptables-save'
run 'sudo -n ip6tables-save'
run 'for t in ip ip6; do if [ -e /proc/net/${t}_tables_names ]; then sudo -n ${t}tables-legacy-save | grep . || echo "legacy ${t}tables: no rules"; else echo "legacy ${t}tables: not loaded"; fi; done'
run 'sudo -n nft list ruleset'

section "Running services"
run 'systemctl list-units --type=service --state=running --no-pager --no-legend --plain'
run 'systemctl list-units --state=failed --no-pager --no-legend --plain'

section "Pi-hole, Unbound, WireGuard, PiVPN"
run 'pihole -v'
run 'sudo -n awk "/^[[:space:]]*\[/ {s = /^[[:space:]]*\[webserver\]/; next} s && /^[[:space:]]*port[[:space:]]*=/" /etc/pihole/pihole.toml'
run 'sudo -n ss -tlnpH | grep pihole-FTL'
run 'unbound -V | head -1'
run 'wg --version'
run 'for i in $(sudo -n wg show interfaces); do echo "$i: listen port $(sudo -n wg show $i listen-port), $(sudo -n wg show $i peers | wc -l) peers"; done'
run 'git -c safe.directory=/usr/local/src/pivpn -C /usr/local/src/pivpn describe --tags --always'

section "Containers"
run 'for c in docker podman; do command -v $c || echo "$c: not installed"; done'

section "Time sync"
run 'timedatectl status'
run 'for u in systemd-timesyncd chrony ntpsec; do echo "$u: $(systemctl is-active $u 2>&1)"; done'
REMOTE
)

if ! ssh dogpi 'bash -s' <<<"$remote" | redact >"$out/inventory.txt"; then
  rm -f "$out/inventory.txt"
  exit 1
fi
echo "Wrote $out/inventory.txt"
