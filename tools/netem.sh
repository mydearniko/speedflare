#!/usr/bin/env bash
# Representative netem matrix for the measurement lab binary (built with -tags measurement -c).
# Usage: tools/netem.sh --list
#        tools/netem.sh /absolute/path/lab.test [row index ...]   (no indices = all rows)
# Each row runs unconditionally in its own `unshare -Urn` namespace touching only lo.
# One-way delay is RTT/2 because loopback egress traverses the qdisc in both directions.
set -euo pipefail
export LC_ALL=C

declare -A HALF=( [0.1]=0.05 [1]=0.5 [5]=2.5 [10]=5 [30]=15 [50]=25 [100]=50 [200]=100 [300]=150 [500]=250 [1000]=500 )
# Fixed rows (no Cartesian product): "rtt_ms loss_pct jitter_ms reorder_pct compete".
SPECS=(
  "0.1 0 0 0 0" "1 0 0 0 0" "5 0 0 0 0" "10 0 0 0 0" "30 0 0 0 0" "50 0 0 0 0"
  "100 0 0 0 0" "200 0 0 0 0" "300 0 0 0 0" "500 0 0 0 0" "1000 0 0 0 0"
  "30 0.01 0 0 0" "30 0.1 0 0 0" "30 0.5 0 0 0" "30 1 0 0 0" "30 2 0 0 0" "30 5 0 0 0" "30 10 0 0 0"
  "100 0 30 0 0" "50 0 0 5 0" "300 0.5 40 0 0"
  "30 0 0 0 1"
)
NROWS=${#SPECS[@]}

if [[ "${1:-}" == "--list" ]]; then
  [[ $# -eq 1 ]] || { echo "netem.sh: --list takes no arguments" >&2; exit 2; }
  printf 'index\trtt_ms\tdelay_ms\tloss_pct\tjitter_ms\treorder_pct\tcompete\tseed\n'
  for ((n = 1; n <= NROWS; n++)); do
    read -r rtt loss jit reo comp <<< "${SPECS[n-1]}"
    printf '%d\t%s\t%s\t%s\t%s\t%s\t%s\t%d\n' "$n" "$rtt" "${HALF[$rtt]}" "$loss" "$jit" "$reo" "$comp" "$((1000 + n))"
  done
  exit 0
fi

die() { printf 'netem.sh: %s\n' "$*" >&2; exit 2; }
[[ $# -ge 1 ]] || die "usage: tools/netem.sh --list | tools/netem.sh /absolute/path/lab.test [row index ...]"
BIN=$1
shift
[[ "$BIN" == /* && -f "$BIN" && -x "$BIN" ]] || die "binary must be an executable absolute path: '$BIN'"
for tool in unshare ip tc; do
  command -v "$tool" >/dev/null 2>&1 || { printf 'netem.sh: missing required tool: %s\n' "$tool" >&2; exit 127; }
done

SELECTED=()
if [[ $# -eq 0 ]]; then
  for ((n = 1; n <= NROWS; n++)); do SELECTED+=("$n"); done
else
  for n in "$@"; do
    [[ "$n" =~ ^[0-9]+$ ]] && (( 10#$n >= 1 && 10#$n <= NROWS )) || die "row index out of range 1..$NROWS: '$n'"
    SELECTED+=("$((10#$n))")
  done
fi

PARENT_NS=$(readlink /proc/self/ns/net)
for n in "${SELECTED[@]}"; do
  read -r rtt loss jit reo comp <<< "${SPECS[n-1]}"
  TAG="row${n}_rtt${rtt}_loss${loss}_j${jit}_re${reo}"
  [[ "$comp" == "0" ]] || TAG+="_compete"
  printf '[netem] row %d/%d: %s seed=%d\n' "$n" "$NROWS" "$TAG" "$((1000 + n))" >&2
  unshare -Urn bash -euc '
    set -o pipefail
    bin=$1 parent=$2 n=$3 half=$4 jit=$5 loss=$6 reo=$7 tag=$8 comp=$9
    [[ "$(readlink /proc/self/ns/net)" != "$parent" ]]
    ip link set dev lo up mtu 1500
    ip addr replace 127.0.0.1/8 dev lo
    if command -v ethtool >/dev/null 2>&1; then
      ethtool -K lo tso off gso off gro off >/dev/null 2>&1 || true
    fi
    q=(qdisc add dev lo root netem limit 10000 delay "${half}ms" "${jit}ms" loss "${loss}%")
    if [[ "$reo" != "0" ]]; then q+=(reorder "${reo}%"); fi
    q+=(rate 50mbit seed "$((1000 + n))")
    tc "${q[@]}"
    tc -s qdisc show dev lo >&2
    if [[ "$comp" != "0" ]]; then
      command -v iperf3 >/dev/null 2>&1 || { echo "netem.sh: iperf3 required for competing row" >&2; exit 127; }
      iperf3 -s -1 -B 127.0.0.1 >/dev/null 2>&1 &
      spid=$!
      sleep 0.5
      kill -0 "$spid"
      iperf3 -c 127.0.0.1 -t 120 >/dev/null 2>&1 &
      cpid=$!
      trap "kill \$spid \$cpid 2>/dev/null || true; wait \$spid \$cpid 2>/dev/null || true" EXIT
    fi
    rc=0
    SPEEDFLARE_LAB=net "$bin" -test.v -test.run "^TestReceiverLab\$" -test.parallel 1 2>&1 |
      sed "s/\"name\":\"/\"name\":\"${tag}_/" || rc=$?
    if [[ "$comp" != "0" ]]; then
      if ! kill -0 "$cpid" 2>/dev/null || ! kill -0 "$spid" 2>/dev/null; then
        echo "netem.sh: competitor iperf3 exited before test finished: $tag" >&2
        exit 1
      fi
    fi
    exit "$rc"
  ' _ "$BIN" "$PARENT_NS" "$n" "${HALF[$rtt]}" "$jit" "$loss" "$reo" "$TAG" "$comp"
done
