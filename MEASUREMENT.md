# Speedflare measurement methodology and reproducible lab

## What is measured

Speedflare measures HTTPS body goodput over monotonic `[Start, End)`: `mbps = measured_bytes*8/(elapsed_seconds*1e6)` (decimal Mbps, `1 MB = 10^6 B`). Stalls and overhead stay in the denominator; `data_mb` (`used_mb`) includes warmup for budgeting, not goodput. Per [RFC 5136](https://www.rfc-editor.org/rfc/rfc5136#section-2.3), app goodput is neither line rate nor available capacity.

With `-d`, the limiter releases bytes to the meter after each read. Pending reads at the end count toward usage, not goodput. A socket delivering no data throughout a finite window counts as a stalled worker, unless it is waiting on the limiter. Continuous runs retry individual GETs after 20s idle, without timing out a healthy long-running response; each direction has a 30s no-progress watchdog. Once the first continuous upload worker is ready, its peers have up to 9s more to finish calibration. Waiting at the shared gate does not consume the upload watchdog.

Download warms up ~1.5s from first byte. Upload calibration precedes the shared gate (warm-up counts only in `data_mb`), starting at `max(128,4096/workers)` B (~4 KiB total, 128 B floor, subject to `-u` share); the second uncapped POST doubles the first. With `d=max(elapsed-setup,0)`, inferred overhead is `H=max(0,min(d1,d2,2*d1-d2))` from the first two setup-excluded durations (the second payload twice the first, a two-point linear estimate of fixed per-request cost plus size-proportional transfer), then bounded above by later observed durations (`H=min(H,d)`; `H=0` when capped). Per-worker target is `uploadTarget(H)=clamp(4H,1s,4s)`. Calibration checks convergence between requests at >=1.5s wall including setup with >=2 completed POSTs (next size within `0.5x..2x` of current, or max payload reached), or stops after 6s excluding first setup. Finite tests also time out outstanding probes at 13s, reserving 8s for measurement and up to 9s for final responses within the 30s limit.

The finite adaptive window is computed once at the shared gate, never re-picked to select a fastest interval. With `h=min(max calibration overhead of successful workers,1s)` (`h=0` for capped upload or download-only), `target=uploadTarget(h)`, `tail=2*target+h` and `remaining` the time left until the 30s deadline, `window=max(8s,min(3*(target+h),remaining-tail))`. After this 8–15s window no new POSTs start. Once the first worker finishes normally, peers have up to `tail` (2–9s) to finish, still subject to the 30s overall and 20s per-POST deadlines. A single stream does not lose its final POST merely because it takes longer than `tail`. The denominator includes the actual wait for responses. Timed-out workers count as failures, not zero-speed samples; completed POSTs remain counted, including earlier ones from those workers. All workers failing is an error.

During measurement, resize after each successful POST only when `d-H` falls outside 0.5x..2x target, bounded by <=8x per-step growth, <=32 MiB (128 B floor), and `-u` share (possibly below 128 B). Neither `H` nor `window` ever corrects counts or rates: overhead and setup never reduce `mbps`, `measured_bytes`, `data_mb`, CV weights, or elapsed time. Uncapped upload warns on unconverged 6s exit or >2x post-cap growth, changing no labels or rates.

Diagnostic limits: inferred `H` comes from only the first one or two calibration round trips, so queueing, server processing variance, or pacing can bias it, and it guides sizing/scheduling only. `cv` is the duration-weighted coefficient of variation (download ~250ms wall intervals that include stalls; upload POST round-trip weights that miss sub-request stalls and emphasize long requests), so a low `cv` proves neither smoothness nor saturation. HTTP 200 window bytes and fully written POSTs give `mbps` (not line rate); download reads after start and upload bodies offered pre-response prove neither delivery order nor downstream delivery past an acknowledging edge. Initial failures add `partial`/warnings; failed upload bytes excluded; no result <500ms, zero measured bytes, or all workers failing. Priority: `interrupted`>`partial`>`insufficient`(<2 upload POSTs; one gives goodput)>`limited`(cap)>`unstable`(`cv`>0.25)>`ok`.

## Why window means and queues

Lossless FIFO identity `Q = G - D` gives delivered mean = generated mean minus `dQ/dt`: source counting overstates filling queues and understates draining ones (`Q/c` drain at rate `c`). Per [RFC 6349](https://www.rfc-editor.org/rfc/rfc6349), buffers under BDP (`RTT * bandwidth`) throttle; larger ones queue.

Reported `mbps` is window bytes over window wall time, never P90/median or fastest-picked workers, seeds, or slices (argmax = winner's curse, hiding stalls).

`cv` is the duration-weighted population coefficient of variation (`sqrt(E_w[r^2]-E_w[r]^2)/E_w[r]` with weights `w` = sample durations, `Samples = n`). Download skips per-request samples and takes wall samples from a ticker reset to ~250 ms whenever download runs (download-only, default sequential download, or `-B`): each tick is timestamped with `time.Now()` when handled (not the scheduled tick time) and records `(bytes_now - bytes_prev)/dt` weighted by actual `dt`, with a final tail interval folded in at `End`, so pauses/stalls (0-byte intervals) and scheduler delays stay in the series; loaded-latency probes keep their own ~1 s ticker and cadence. Upload skips wall ticks and adds one sample per measured POST completed after `Start` in `accepted`: `r = size/elapsed` weighted by `w = elapsed` (full POST duration including connection setup and response drain, not `dur-overhead`); warm-up POSTs finish before `Start` and are excluded. Per-POST upload CV can miss sub-request stalls (averaged inside that POST's rate and hidden by concurrent transfers) and mixes all workers' POST completions into one duration-weighted series (whose weights sum to aggregate POST durations, potentially exceeding window wall time with >1 worker), so cross-worker rate spread also contributes. `unstable` is `CV > 0.25` (`unstableCV = 0.25`), evaluated only after `interrupted`, `partial`, `insufficient`, and `limited`, leaving priority unchanged. Two equal-duration intervals at an exact 2:1 rate ratio (`r` and `r/2`) have weighted mean `0.75r`, population std `0.25r`, and exact CV `1/3` (~0.333 > 0.25), which the old `0.5` threshold missed; ~10% two-level jitter gives CV ~0.05, well under `0.25`. Neither `cv` nor `quality` is a capacity or saturation measurement.

Offline simulator `tools/estimators.py` (virtual time only, not network data) yields `stalls` exact **99.75 Mbps** vs median/P90 **140.00 Mbps**. [`cloudflare/speedtest`](https://github.com/cloudflare/speedtest) takes P90 of duration-filtered request rates; [ndt7](https://github.com/m-lab/ndt-server/blob/master/spec/ndt7-protocol.md) uses one WebSocket+TLS flow with server `AppInfo.NumBytes` uploads.

Generation, socket write, TCP ACK, app read, and `200` differ; [RFC 9110 §10.1.1](https://www.rfc-editor.org/rfc/rfc9110.html#section-10.1.1) allows final status before body read. All body offered before the first response byte, `WroteRequest` success by response headers, and `200` reject early answers directly, but proxies/edges can buffer and answer `200` after edge ingress before downstream delivery — only receiver/sink logs prove downstream delivery. HTTP/1.1 is forced (no redirects/gzip). Cloudflare's [overview](https://developers.cloudflare.com/network-quality/) and [docs](https://developers.cloudflare.com/network-quality/reference/measurement-endpoints/) cover a private beta API, not byte acknowledgement.

## Offline lab and reference boundaries

Local TLS/trace servers, no proxies, and blocked non-local dials (`-tags measurement`) give zero public traffic. Reference integrates server POST reads (up) or client reads (down) over `begin <= t < end`: `reference = received_bytes*8/(durS*1e6)` (`durS` = window seconds). Read-completion timestamps, client counter snapshots before cancel, and ~3 ms pacing quanta bound precision; exact agreement is still **no proof of saturation** or capacity.

`tools/baseline.sh` (`c01134b`) uses `[firstByte+warmup, +measuredDuration)` (`ok`), or on legacy fallback (`totalBytes/activeDuration` with warmup at 0 bytes/<500 ms) integrates `[start+firstByte, finished)` (return time approximating clock) as `fallback`/`no-window` — rejected by `--check`.

`stress` `buffer` upload RAM-spools requests then drains at a paced sink before `200`: `spool_in_bytes` (ingress) contrasts with `received_bytes`/`reference` (downstream). Default 15 rows include held-out `hold-*` (~300 MB payload/repetition); `SPEEDFLARE_LAB` picks `net`/`stress`/`fast`/`constrained`, where `asym-*` cases are plain paced 0.5/2 Mbps rates, not asymmetric.

`TestLoadedLab` checks loaded samples, non-`insufficient` results, caps ≤1.05x, **EXACT `Start`/`End` equality** in `bidi`, and finite server POST bytes over `[ul.Start, ul.End)` equal to `MeasuredBytes`; 50/20 Mbps caps standalone (`limited`), uncapped under `asymmetric.sh` on `127.0.0.1:9443`. `TestDuplexSoak` (`SPEEDFLARE_SOAK=1`, 65 s cancel) requires `interrupted` and exact bounds, skipping byte equality since `postGap` may be >0 from aborted in-flight POSTs. Both log `-test.v` text, candidate-only.

`TestAcknowledgingEdgeLab` (`edge_lab_test.go`, `-tags measurement`) is a coded negative control, not an accuracy row or `LAB` log entry: a local TLS terminator reads whole POST bodies through a 10 Mbps aggregate ingress pacer and answers `200` (`Content-Length: 0`) upon enqueueing edge ingress while an independent background 2 Mbps sink pacer drains the queue, and a one-worker uncapped upload integrates both byte logs over exact `[s.Start, s.End)`. It asserts finite success, client `MeasuredBytes` and `s.Mbps` equal to edge ingress bytes and Mbps (within 1e-9), and edge ingress ahead of the count-only sink (`sinkBytes > 0`, `sinkBytes < edgeBytes`, `s.Mbps > sinkMbps`, logging client/sink Mbps, byte counts, queue delta, and quality) rather than comparing against the nominal 10/2 Mbps pacer values: client counts and `200`s credit edge ingress while only independent sink logs expose the queueing gap to downstream delivery.

## Reproducing offline runs

Run from repo root; `SPEEDFLARE_BASE_BIN` must be an absolute non-existing path. Match `-count`/`-parallel` (`-test.parallel 1` is an optional CPU-isolated variant).

```sh
tmp="$(cd "$(mktemp -d)" && pwd -P)"; trap 'rm -rf "$tmp"' EXIT
f='-test.v -test.run ^TestReceiverLab$ -test.timeout 20m'
L='python3 tools/labstats.py --per-case'
T="/usr/bin/time -a -p -o $tmp/time.log"
go test -tags measurement -c -o "$tmp/cand.test" ./internal/app
SPEEDFLARE_BASE_BIN="$tmp/base.test" tools/baseline.sh
tools/netem.sh --list   # 22 rows (append indices to select a subset)
for k in base cand; do
  b="$tmp/$k.test"
  "$b" -test.run '^$' -test.bench '^(BenchmarkMeterDownload|BenchmarkUploadRead|BenchmarkHTTPGetTLS|BenchmarkHTTPPostTLS)$' -test.benchmem -test.count 3 -test.benchtime 200ms >"$tmp/bench-$k.log" 2>&1
  "$b" $f -test.parallel 5 -test.count 3 >"$tmp/s-$k.log" 2>&1
  $L --check "$tmp/s-$k.log"; echo "$k gate=$?"
  SPEEDFLARE_LAB=stress "$b" $f -test.parallel 5 -test.count 1 >"$tmp/st-$k.log" 2>&1
  $L "$tmp/st-$k.log"
  $T env SPEEDFLARE_LAB=fast "$b" $f -test.parallel 1 -test.count 1 >"$tmp/f-$k.log" 2>&1
  $T env GOMAXPROCS=1 GOMEMLIMIT=64MiB SPEEDFLARE_LAB=constrained "$b" $f -test.parallel 1 -test.count 1 >"$tmp/c-$k.log" 2>&1
  $L "$tmp/f-$k.log"; $L "$tmp/c-$k.log"
  tools/netem.sh "$b" >"$tmp/n-$k.log" 2>&1; echo "$k netem=$?"; $L "$tmp/n-$k.log"
  tools/wireguard.sh "$b" >"$tmp/w-$k.log" 2>&1; echo "$k wg=$?"; $L "$tmp/w-$k.log"
done
python3 tools/labstats_test.py   # optional self-test; CPU times in $tmp/time.log
tools/asymmetric.sh "$tmp/cand.test"; echo "asym=$?"
SPEEDFLARE_SOAK=1 "$tmp/cand.test" -test.v -test.run '^TestDuplexSoak$' -test.timeout 120s
go test -tags measurement -count=1 -run '^TestCLIIntegration' ./cmd/speedflare
go test -v -tags measurement -count=1 -run '^Test(PartialLab|LoadedLab|AcknowledgingEdgeLab)$' ./internal/app
```

The added benchmark line runs the four hot-path comparables shared by candidate `internal/app/bench_test.go` and baseline `testdata/bench.go` (copied to `bench_test.go` by `tools/baseline.sh`) for 1:1 `benchstat` pairing of `$tmp/bench-base.log` and `$tmp/bench-cand.log`. CPU and memory profiles are optional: append `-test.cpuprofile "$tmp/cpu-$k.prof"` and/or `-test.memprofile "$tmp/mem-$k.prof"` (prefer one profile type per invocation) to save profiles in the `$tmp` directory for `go tool pprof`.

The last two `go test` commands are local-only e2e/lab checks from repo root needing no netem, unshare, or internet (`-count=1` skips caching): `^TestCLIIntegration` covers modes, shared-window caps/loaded latency, continuous interrupt handling (skips on Windows), HTTP errors, and exit 2 via loopback HTTP CONNECT proxy and TLS origin; `^Test(PartialLab|LoadedLab|AcknowledgingEdgeLab)$` runs 503-injection `TestPartialLab` (`partial`, shared window), standalone `TestLoadedLab` without `SPEEDFLARE_ASYM` on ephemeral loopback TLS ports with 50/20 Mbps caps, and `TestAcknowledgingEdgeLab`.
`netem.sh` caps at `50mbit` with `RTT/2` delay both ways; `wireguard.sh` bridges WireGuard namespaces over TCP via `socat` (its `wga` interface counters are not wire-byte totals); `asymmetric.sh` shapes TCP/9443 unequally and checks both queues.
`SPEEDFLARE_LAB_WORKERS=6 tools/netem.sh "$tmp/cand.test" 11` repeats the RTT 1000 ms row (index 11, absolute binary path required) with 6 workers: `SPEEDFLARE_LAB_WORKERS` (strict integer 1..256, panics otherwise) overrides `workers` for `net` cases only (both directions `net-w6`, unset keeps 1 worker, other suites never read it, works in baseline and candidate via shared `lab_cases_test.go`) and on candidate logs extra non-`LAB` `DIAG` JSON lines (`name`, `up`, `workers`, `warnings`, `samples`, `cv`, `cpu_cores`) ignored by `labstats.py` — inspect subset logs with `labstats.py --per-case` without default-15 `--check`.

`labstats.py` reports `mbps` vs `reference` errors, APE percentiles, and `MB` (`used_mb`), keeping failed/non-`ok` rows in averages; compare per `(name, up)`, direction, and `hold-*`. `warn` (`quality != "ok"`) overlaps `succ`, `nod` (`reference == 0`) skips `%` stats. Without `--check` failures still exit 0 — inspect `fail`/`warn`. Optional `--check` (default 15 rows only; 0 pass, 1 fail, 2 input error) requires balanced pairs, valid consistent positive windows/bytes, `error == ""`, quality not in `partial,insufficient,interrupted,fallback,no-window,invalid,error,failed` (`ok`/`unstable`/`limited` pass), and median APE ≤2% / P95 ≤5% for non-hold up/down and hold up/down.

Prerequisites: Go 1.24+, `git`, Python 3.9+; Linux unprivileged userns, `unshare`, `ip`, `tc` (optional `ethtool`; `iperf3` for row 22); `wg` (userns kernel support), `nsenter`, `setsid`, `socat`, `mktemp`, `timeout` for WireGuard; `/usr/bin/time`. No `sudo` or host changes (`unshare -Urn`, netns check, traps); parallel runs share CPU.

## Live internet CLI checks

Separate from the lab: these hit **live public internet** (Cloudflare plus GeoIP unless `--hide-ip` or `--origin-ip`), never for `labstats.py`. `-U`/`-D`/`-L`/`-B` exclude each other; `-C` needs `-U`/`-D`/`-B`; `-d`/`-u` set caps; `--proxy` takes HTTP(S)/SOCKS5/SOCKS5H or env.

```sh
go build -o "$tmp/speedflare" ./cmd/speedflare
"$tmp/speedflare" --json
"$tmp/speedflare" --single
"$tmp/speedflare" --bidirectional
"$tmp/speedflare" --download-only --download-limit 100
"$tmp/speedflare" -B -C -d 100 -u 25
```
