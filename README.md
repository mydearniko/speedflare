# speedflare - Cloudflare Speed Test CLI

[![Go Version](https://img.shields.io/github/go-mod/go-version/mydearniko/speedflare)](https://go.dev/)
[![Release](https://img.shields.io/github/v/release/mydearniko/speedflare)](https://github.com/mydearniko/speedflare/releases)

**speedflare is a terminal-based Cloudflare speed test CLI for measuring HTTP latency, jitter, and application-level download and upload throughput through `speed.cloudflare.com`.**

Use it as a terminal alternative to a browser speed test when you want scriptable JSON output, IPv4/IPv6 control, or a quick look at which Cloudflare PoP is serving you.

<img src=".github/assets/speedflare.gif" alt="speedflare Cloudflare speed test CLI demonstration" />

## Installation

### Prebuilt Binaries

Download the latest binary for your operating system and CPU architecture from the [GitHub Releases page](https://github.com/mydearniko/speedflare/releases/latest).

Linux, macOS and Termux users can install the matching release asset with:

```bash
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m | sed 's/^x86_64$/amd64/;s/^aarch64$/arm64/;s/^armv.*/arm/;s/^i.86$/i386/')
curl -fLo speedflare "https://github.com/mydearniko/speedflare/releases/latest/download/speedflare_${OS}_${ARCH}" &&
chmod +x speedflare &&
if [ -n "${TERMUX_VERSION:-}" ]; then
  mv speedflare "$PREFIX/bin/"
else
  sudo mv speedflare /usr/local/bin/
fi
```

On Termux, install or update `ca-certificates` with `pkg install ca-certificates`. When the system trust store is unavailable, Speedflare checks Termux's `$PREFIX/etc/tls/cert.pem` before using its embedded roots. To select the bundle explicitly (also works on v1.4.0), run `SSL_CERT_FILE="$PREFIX/etc/tls/cert.pem" speedflare`. This keeps TLS verification enabled.

### Go Install

```bash
go install github.com/mydearniko/speedflare/cmd/speedflare@latest
```

### Build from Source

```bash
git clone https://github.com/mydearniko/speedflare.git
cd speedflare
go build -o speedflare ./cmd/speedflare/main.go
```

Go 1.24 or newer is recommended for source builds.

## Quick Start

```bash
# Run a Cloudflare speed test from the terminal
speedflare

# Output speed test results as JSON
speedflare --json

# Force IPv4 or IPv6
speedflare --ipv4
speedflare --ipv6
```

## Why speedflare?

Most speed test tools answer one question: "How fast is this connection?" speedflare also helps answer "Which Cloudflare datacenter am I reaching, and is my ISP routing me to a strange PoP?"

That makes it useful for:

- Cloudflare speed tests from Linux, macOS, Windows, BSD, servers, VPS instances, and CI jobs.
- Terminal diagnostics for `speed.cloudflare.com` without opening a browser.
- Checking HTTP latency, jitter, and app-level download/upload goodput against Cloudflare's edge network.
- Finding fragmented or unexpected Cloudflare routing, such as being sent to a distant PoP.
- Comparing IPv4 and IPv6 behavior with explicit `--ipv4` and `--ipv6` modes.
- Producing machine-readable JSON for monitoring, dashboards, and shell scripts.

## Features

- **Cloudflare speed test CLI**: Measures app-level HTTP goodput and latency using Cloudflare's edge network.
- **PoP and routing diagnostics**: Detects your current Cloudflare Point of Presence and can probe alternate IPv4 or IPv6 datacenters.
- **Interactive datacenter selection**: Offers country-preferred and distance-sorted Cloudflare colos when multiple options are reachable (interactive terminal in human mode only).
- **Latency, jitter, and loaded latency**: Reports `GotConn`-to-first-byte mean, jitter, min, and max, plus loaded summaries and delta when applicable.
- **Download and upload goodput**: Supports multi-worker and single-connection tests with quality labels and diagnostic warnings.
- **Aggregate bandwidth limits**: Pace download and upload throughput independently across all workers per direction.
- **IPv4 and IPv6 control**: Force IPv4-only or IPv6-only target connections from the terminal.
- **Source interface control**: Test from a specific network interface or source IP with `--interface`.
- **Proxy support**: Route speed tests and colo probes through an explicit HTTP, HTTPS, SOCKS5, or SOCKS5H proxy with `--proxy`, or standard proxy environment variables.
- **JSON output**: Use `--json` for automation and monitoring integrations.
- **Targeted test modes**: Run download-only, upload-only, latency-only, simultaneous bidirectional, or continuous throughput tests.
- **Privacy option**: `--hide-ip` hides your IP locally in terminal and JSON output, redacts it in stderr diagnostics, and skips the third-party GeoIP lookup.

## How It Works

Setup fetches Cloudflare trace and locations (`--list` lists and exits). Unless `--origin-ip` is set, HTTPS probes check `/cdn-cgi/trace`, requiring HTTP 200 and valid colo, falling back to `speed.cloudflare.com`. Limits: at most 2 IPv4s per built-in range (6 in two `198.41` ranges with `--198`); 2 IPv6s per `/48` plus up to 2 extra seeds. `--ipv4`/`--ipv6` pick target family.

### IPv6 Colo Discovery

IPv6 seeds mix built-in, narrow layout/hitlist, and (only without a proxy or source binding) local AAAA answers, downsampled per range.

Tests use HTTP/1.1. Default mode runs idle latency, then download, then upload; `--bidirectional` measures both over one shared window, and `-U`, `-D`, or `-L` runs just one part. After warm-up and upload payload calibration, the measured window aims for 8 seconds and stretches up to 15 seconds on long upload request cycles so several full requests fit, before draining in-flight uploads, all within a 30-second hard limit. Reported speed (`mbps`) is HTTP 200 body goodput inside that window, not line rate, while `data_mb` also counts warm-up bytes. Upload sizes adapt between requests toward a 1 to 4 second target guided by inferred per-request overhead (zero for capped uploads or download-only runs); this sizing never changes reported speeds, and `-d` and `-u` cap aggregate download and upload Mbps.

Progress shows the average since measurement began. Before the first data or confirmation, during warm-up and while waiting for final responses, the terminal shows the current phase instead of a zero rate. A download stream that delivers no data for the entire window or an upload stream that times out makes a finite result `partial` if other workers succeed. Unfinished POSTs and bytes still waiting for the download limiter do not count toward `mbps`.

Latency is HTTP time from connection acquisition to the first response byte, excluding DNS, TCP and TLS setup. Jitter is the mean absolute difference between consecutive successful measurements. Idle probing stops after 30 seconds without a successful sample; previous samples are kept. Default and bidirectional tests also probe latency under load about once a second. `--single` uses one connection per direction, skips loaded probes and ignores `--workers`. `loaded_latency` requires successful probes; `delta_ms` is the loaded mean minus the idle mean. If all loaded probes fail, a warning accompanies the throughput result.

`cv` describes throughput variation across ~250 ms download intervals or completed upload requests. Quality is `ok`, `limited` (capped), `unstable` (high variation), `insufficient` (one completed upload), `partial` (some workers failed), or `interrupted`. Check `warnings` even when quality is `ok`. No result is reported for a window shorter than 500 ms, no measured data in a requested direction, or failure of all its workers.

`--continuous` runs until Ctrl-C or SIGTERM. It retries individual stalled downloads, but fails if a requested direction makes no progress for 30 seconds. Stopping a valid continuous measurement returns `interrupted` with exit code `0`. Interrupting a finite measurement fails. Exit codes: `0` success, `1` runtime failure, `2` invalid flags, `130` handled interruption without a result. Errors go to stderr, not JSON. See [MEASUREMENT.md](MEASUREMENT.md).

## Examples

```bash
# Use a single throughput connection (no loaded latency probes; ignores --workers)
speedflare --single

# Set worker count explicitly (1-256)
speedflare --workers 4

# Use a specific network interface or source IP
speedflare --interface eth0
speedflare --interface 192.0.2.10

# Use a specific Cloudflare origin IP (skips GeoIP and colo probing)
speedflare --origin-ip 104.16.177.1

# Route through a proxy (http, https, socks5, or socks5h)
speedflare --proxy http://127.0.0.1:8080
speedflare --proxy socks5h://127.0.0.1:1080
speedflare --ipv6 --proxy socks5h://127.0.0.1:1080

# Run one part of the test (-U/-D/-L/-B are mutually exclusive)
speedflare --latency-only
speedflare --download-only
speedflare --upload-only

# Measure upload and download concurrently over one shared window
speedflare --bidirectional

# Cap aggregate download and upload throughput in decimal Mbps (0 = unlimited)
speedflare --download-limit 100 --upload-limit 25
speedflare -B -C -d 100 -u 25

# Continuous throughput until Ctrl-C/SIGTERM (-C requires -D, -U, or -B)
speedflare --download-only --continuous
speedflare --upload-only --continuous
speedflare --bidirectional --continuous

# Skip third-party GeoIP and hide/redact your IP locally
speedflare --hide-ip

# List Cloudflare server locations (JSON array with --json)
speedflare --list
speedflare --list --json
```

## JSON Output

Use `--json` when you want to collect Cloudflare speed test results from a script, cron job, monitoring check, or CI workflow.

```bash
speedflare --json
```

On success, stdout contains a single JSON document. Illustrative shape for a measured default-mode run (values are examples only, not expected or promised performance):

```json
{
  "ip": "203.0.113.10",
  "server": {
    "iata": "AMS",
    "city": "Amsterdam",
    "country": "NL",
    "lat": 52.3105,
    "lon": 4.7683,
    "ip": "104.16.177.1"
  },
  "latency": {
    "value_ms": 18.42,
    "jitter_ms": 1.31,
    "min_ms": 16.98,
    "max_ms": 21.77,
    "method": "http-trace",
    "samples": 10
  },
  "download": {
    "mbps": 400,
    "data_mb": 435.2,
    "duration_ms": 8000,
    "measured_bytes": 400000000,
    "quality": "ok",
    "loaded_latency": {
      "value_ms": 24.1,
      "jitter_ms": 2.3,
      "min_ms": 18,
      "max_ms": 39.5,
      "method": "http-trace",
      "samples": 7,
      "delta_ms": 5.68
    },
    "samples": 9,
    "cv": 0.08,
    "cpu_cores": 1.2
  },
  "upload": {
    "mbps": 100,
    "data_mb": 115.6,
    "duration_ms": 8200,
    "measured_bytes": 102500000,
    "quality": "ok",
    "loaded_latency": {
      "value_ms": 29.4,
      "jitter_ms": 3.1,
      "min_ms": 20.2,
      "max_ms": 44.8,
      "method": "http-trace",
      "samples": 7,
      "delta_ms": 10.98
    },
    "samples": 96,
    "cv": 0.14,
    "cpu_cores": 0.8
  }
}
```

- **Existing fields are preserved**: `ip`, `server` (`iata`, `city`, `country`, `lat`, `lon`, plus `omitempty` `ip` and `distance`), `latency` (`value_ms`, `jitter_ms`, `min_ms`, `max_ms`), and `download`/`upload` (`mbps`, `data_mb`). `ip` is your egress IP from trace, or `"---"` with `--hide-ip`; `server.ip` is the Cloudflare origin/colo IP selected (omitted if unset); `server.distance` is omitted when no estimate is attached.
- **Skipped and unmeasured sections stay at zero**: `latency`, `download`, and `upload` are value objects and are always present in test JSON. Unrun latency is `{"value_ms": 0, "jitter_ms": 0, "min_ms": 0, "max_ms": 0}` and an unrun direction is `{"mbps": 0, "data_mb": 0}`. Those zeros mean **not measured**, not a measured 0 ms or 0 Mbps; check `method`/`samples` on latency and `quality`/`duration_ms`/`measured_bytes` on directions.
- **Additive `omitempty` metadata**: `Stats` adds `method`, `samples`, `failed` (omitted when 0), and `delta_ms` (omitted unless set, and set in practice on `loaded_latency`). `Speed` adds `duration_ms`, `measured_bytes`, `quality`, `warnings`, `loaded_latency`, `samples`, `cv`, `failures`, `retries`, and `cpu_cores` (each omitted when zero/empty/nil). Optional fields can be absent; decode them as optional.
- `--list --json` is a separate schema: a JSON array of location objects (`iata`, `city`, `cca2`, `region`, `lat`, `lon`), not a `TestResult`.

## Command-Line Options

```text
  -j, --json              Output results in JSON format.
      --list              List all Cloudflare server locations.
  -4, --ipv4              Use IPv4 only connection.
  -6, --ipv6              Use IPv6 only connection.
  -I, --interface         Network interface or source IP address to use.
  -O, --origin-ip         Override speed.cloudflare.com with a specific origin IP address.
      --proxy             Proxy URL for HTTP(S) requests (http, https, socks5, or socks5h).
  -l, --latency-attempts  Number of latency attempts (default: 10, range 1-1000).
  -s, --single            Use a single throughput connection and no loaded latency probes.
  -U, --upload-only       Run only the upload test.
  -D, --download-only     Run only the download test.
  -L, --latency-only      Run only the latency test.
  -B, --bidirectional     Run upload and download tests at the same time.
  -C, --continuous        Run upload-only, download-only, or bidirectional continuously until interrupted.
  -d, --download-limit    Limit aggregate download speed in Mbps (0 = unlimited).
  -u, --upload-limit      Limit aggregate upload speed in Mbps (0 = unlimited).
  -w, --workers           Number of workers for multithreaded speedtests (default: 6, range 1-256).
      --198               Use only 198.41.192.0/21 and 198.41.200.0/21 for IPv4 datacenter probing.
      --insecure          Skip TLS certificate verification (UNSAFE).
      --hide-ip           Hide the IP address in output and skip GeoIP lookup.
```

Validation enforced by `cmd/speedflare/main.go` (exit code `2` on violation):

- `-4` and `-6` cannot be combined. `--origin-ip` must be a valid IP matching `-4` or `-6` when either is set.
- `-U`, `-D`, `-L`, and `-B` are mutually exclusive. `-C` requires `-U`, `-D`, or `-B` (plain default mode with `-C` is rejected).
- `-l` must be `1..1000`; `-w` must be `1..256`; `-d` and `-u` must be finite and `>= 0` (`0` disables the cap).
- `--198` affects IPv4 colo probing only: it restricts candidates to `198.41.192.0/21` and `198.41.200.0/21` and samples up to 6 IPs per range instead of 2 (IPv6 stays at ≤2 per range). `--insecure` skips TLS verification for the Cloudflare HTTP client and colo probes (GeoIP TLS verification stays enabled).

## Privacy and External Services

`--hide-ip` skips `ipwho.is` entirely, shows `"---"` in terminal output and JSON `ip`, and redacts known public/source IPs on stderr (proxy credentials are always redacted). Absent `--hide-ip`/`--origin-ip`/`--list`, GeoIP puts your public IP in `https://ipwho.is/<public-IP>` requests, with bounded attempts that can disclose it even if one fails or stalls. `--hide-ip` does not hide your IP from Cloudflare, proxies, or the network.

Cloudflare sees your connecting (or proxy egress) IP and PoP. `--proxy` accepts `http`, `https` (TLS-encrypted proxy hop), `socks5`, and `socks5h` (bare `host:port` uses HTTP), falling back to proxy environment variables. Target hostnames use CONNECT or SOCKS5 domain addressing; proxy hostnames use system DNS, and `--ipv4`/`--ipv6` constrain only the Cloudflare target family.

Direct DNS tries public DNS-over-HTTPS resolvers outside the HTTP proxy, then system and UDP DNS, so resolvers can see your real IP. Direct colo probes bypass environment proxies. Nothing personal is stored on disk.

## Related Search Terms

People looking for this tool may search for Cloudflare speed test CLI, speed.cloudflare.com CLI, Cloudflare speed test terminal, Cloudflare PoP routing diagnostic, Cloudflare colo latency test, or command-line internet speed test with JSON output.
