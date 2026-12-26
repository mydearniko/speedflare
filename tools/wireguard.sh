#!/usr/bin/env bash
# Usage: tools/wireguard.sh /absolute/path/lab.test [extra test args]
set -euo pipefail
export LC_ALL=C
umask 077
die() { printf 'wireguard.sh: %s\n' "$*" >&2; exit 2; }
SELF="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)/$(basename "${BASH_SOURCE[0]}")"
if [[ "${1:-}" != "--inner" ]]; then
  [[ "$(uname -s)" == "Linux" ]] || die "requires Linux"
  for t in unshare nsenter setsid ip tc socat wg mktemp timeout; do
    command -v "$t" >/dev/null 2>&1 || { printf 'wireguard.sh: missing tool: %s\n' "$t" >&2; exit 127; }
  done
  bin="${1:-}"
  [[ "$bin" == /* && -f "$bin" && -x "$bin" ]] || die "expected absolute executable lab.test path"
  ns="$(readlink /proc/self/ns/net)" || die "cannot read current netns"
  exec unshare -Urn "$SELF" --inner "$ns" "$@"
fi
[[ $# -ge 3 ]] || die "internal argument error"
parent_ns="$2" bin="$3"
shift 3
[[ "$(readlink /proc/self/ns/net)" != "$parent_ns" ]] || die "refusing outside fresh netns"
[[ "$(id -u)" == "0" ]] || die "expected root in user namespace"
tmp="" child="" socat_pid=""
alive() {
  local p s
  for p in $socat_pid $child; do
    [[ -n "$p" ]] || continue
    s=""
    { read -r _ _ s _ 2>/dev/null <"/proc/$p/stat"; } || true
    [[ -z "$s" || "$s" == "Z" ]] || return 0
  done
  return 1
}
cleanup() {
  trap - EXIT INT TERM
  local p i
  for p in $socat_pid $child; do
    [[ -z "$p" ]] || { kill -TERM -- "-$p" 2>/dev/null || true; kill -TERM "$p" 2>/dev/null || true; }
  done
  for ((i = 0; i < 20; i++)); do alive || break; sleep 0.05; done
  for p in $socat_pid $child; do
    [[ -z "$p" ]] || { kill -KILL -- "-$p" 2>/dev/null || true; kill -KILL "$p" 2>/dev/null || true; wait "$p" 2>/dev/null || true; }
  done
  [[ -z "$tmp" ]] || rm -rf -- "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
ip link set lo up
ip addr add 127.0.0.1/8 dev lo 2>/dev/null || true
ip link add wga type wireguard
ip link add wgb type wireguard
tmp="$(mktemp -d)"
wg genkey >"$tmp/a.key"
wg genkey >"$tmp/b.key"
pa="$(wg pubkey <"$tmp/a.key")" pb="$(wg pubkey <"$tmp/b.key")"
wg set wga listen-port 51820 private-key "$tmp/a.key" peer "$pb" allowed-ips 192.0.2.2/32 endpoint 127.0.0.1:51821 persistent-keepalive 5
wg set wgb listen-port 51821 private-key "$tmp/b.key" peer "$pa" allowed-ips 192.0.2.1/32 endpoint 127.0.0.1:51820 persistent-keepalive 5
rm -f -- "$tmp/a.key" "$tmp/b.key"; unset pa pb
setsid unshare -n bash -c 'echo ok >"$1"; exec sleep infinity' _ "$tmp/ready" &
child=$!
for ((i = 0; i < 100; i++)); do [[ -s "$tmp/ready" ]] && break; sleep 0.05; done
[[ -s "$tmp/ready" ]] || die "child network namespace setup timed out"
ip link set wgb netns "$child"
ip addr add 192.0.2.1/24 dev wga
ip link set wga up
nsenter -t "$child" -n ip link set lo up
nsenter -t "$child" -n ip addr add 192.0.2.2/24 dev wgb
nsenter -t "$child" -n ip link set wgb up
setsid nsenter -t "$child" -n socat TCP4-LISTEN:8443,bind=192.0.2.2,reuseaddr,fork TCP4:192.0.2.1:9443 &
socat_pid=$!
ok=0
for ((i = 0; i < 50; i++)); do
  if timeout 2 bash -c 'exec 3<>/dev/tcp/192.0.2.2/8443' 2>/dev/null; then ok=1; break; fi
  kill -0 "$child" 2>/dev/null || die "namespace child exited early"
  kill -0 "$socat_pid" 2>/dev/null || die "socat exited early"
  sleep 0.2
done
[[ "$ok" == "1" ]] || die "192.0.2.2:8443 unreachable over WireGuard"
tc qdisc add dev wga root netem rate 50mbit
printf '[wireguard] wga counters before:\n' >&2
ip -s link show dev wga >&2
rc=0
SPEEDFLARE_LAB=net SPEEDFLARE_LAB_WG=1 "$bin" -test.v -test.run '^TestReceiverLab$' -test.parallel 1 "$@" || rc=$?
printf '[wireguard] wga counters after:\n' >&2
ip -s link show dev wga >&2 || true
exit "$rc"
