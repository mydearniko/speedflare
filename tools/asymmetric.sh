#!/usr/bin/env bash
# Asymmetric loaded-latency lab for 127.0.0.1:9443 (usage: tools/asymmetric.sh /abs/lab.test).
set -euo pipefail
export LC_ALL=C
die() { printf 'asymmetric.sh: %s\n' "$*" >&2; exit 2; }
[[ $# -eq 1 ]] || die "usage: tools/asymmetric.sh /absolute/path/lab.test"
BIN=$1
[[ "$BIN" == /* && -f "$BIN" && -x "$BIN" ]] || die "binary must be an executable absolute path: '$BIN'"
for tool in unshare ip tc; do
  command -v "$tool" >/dev/null 2>&1 || { printf 'asymmetric.sh: missing required tool: %s\n' "$tool" >&2; exit 127; }
done
PARENT_NS=$(readlink /proc/self/ns/net)
in_ns() {
  set -euo pipefail
  local bin=$1 parent=$2
  [[ "$(readlink /proc/self/ns/net)" != "$parent" ]]
  ip link set dev lo up mtu 1500
  ip addr replace 127.0.0.1/8 dev lo
  if command -v ethtool >/dev/null 2>&1; then
    ethtool -K lo tso off gso off gro off >/dev/null 2>&1 || true
  fi
  # Unmatched traffic maps to band 2 (1:2); filters pin dport 9443 to 1:1, sport 9443 to 1:2.
  tc qdisc add dev lo root handle 1: prio bands 2 priomap 1 1 1 1 1 1 1 1 1 1 1 1 1 1 1 1
  tc filter add dev lo parent 1: protocol ip pref 10 u32 match ip protocol 6 0xff match ip dport 9443 0xffff flowid 1:1
  tc filter add dev lo parent 1: protocol ip pref 20 u32 match ip protocol 6 0xff match ip sport 9443 0xffff flowid 1:2
  # 100 MTU-packet queues bound buffering (~300ms max at 4mbit) around the 40ms base RTT.
  tc qdisc add dev lo parent 1:1 handle 10: netem limit 100 delay 35ms rate 4mbit
  tc qdisc add dev lo parent 1:2 handle 20: netem limit 100 delay 5ms rate 12mbit
  local rc=0 stats
  SPEEDFLARE_ASYM=1 "$bin" -test.v -test.run '^TestLoadedLab$' || rc=$?
  stats=$(tc -s qdisc show dev lo)
  printf '%s\n' "$stats"
  awk '/^qdisc /{f=0; for(i=1;i<NF;i++) if($i=="parent" && ($(i+1)=="1:1" || $(i+1)=="1:2")) f=1} f && $1=="Sent" && $2>0 {n++} END{exit n!=2}' <<< "$stats" || {
    echo 'asymmetric.sh: qdisc bucket 1:1 or 1:2 unused' >&2; exit 1
  }
  exit "$rc"
}
unshare -Urn bash -euc "$(declare -f in_ns); in_ns \"\$@\"" _ "$BIN" "$PARENT_NS"
