//go:build measurement

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mydearniko/speedflare/internal/data"
)

// Offline CLI harness: each case runs main() in a fresh subprocess of this test
// binary against a loopback HTTP CONNECT proxy tunneling ONLY to a loopback TLS
// origin. Explicit proxy flags and loopback proxy env vars (NO_PROXY cleared)
// prevent any DNS/proxy/origin fallback from reaching external hosts.
const (
	cliHelperEnv     = "SPEEDFLARE_CLI_INTEGRATION_HELPER"
	cliArgsEnv       = "SPEEDFLARE_CLI_INTEGRATION_ARGS"
	cliTraceIP       = "203.0.113.10"
	cliTraceColo     = "AMS"
	cliDownSize      = 250000000
	cliTraceBody     = "ip=" + cliTraceIP + "\ncolo=" + cliTraceColo + "\nloc=NL\nwarp=off\ngateway=off\nhttp=http/1.1\ntls=TLSv1.3\n"
	cliLocationsBody = `[{"iata":"AMS","city":"Amsterdam","cca2":"NL","region":"Europe","lat":52.3105,"lon":8.6821},{"iata":"FRA","city":"Frankfurt","cca2":"DE","region":"Europe","lat":50.1109,"lon":8.6821}]`
)

type cliBackend struct {
	proxyURL, tlsAddr                                                           string
	traceCode, locCode, downCode, upCode, traceHits, downBytes, upBytes, upDone atomic.Int64
	activeDown, maxActiveDown, firstDown, firstUp, bad                          atomic.Int64
	stallDown, stallUp                                                          atomic.Bool
}

func must(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func idleOK(s data.Stats) bool          { return s.Value > 0 && s.Min > 0 && s.Max >= s.Min && s.Jitter >= 0 }
func posSpeed(s data.Speed) bool        { return s.Mbps > 0 && s.DataMB > 0 }
func zeroSpeed(s data.Speed) bool       { return s.Mbps == 0 && s.DataMB == 0 }
func dirOK(s data.Speed, on bool) bool  { return !on && zeroSpeed(s) || on && posSpeed(s) }
func loadedOK(s data.Speed) bool        { return s.LoadedLatency != nil && s.LoadedLatency.Value > 0 }
func contOK(s data.Speed, on bool) bool { return dirOK(s, on) && (!on || s.Quality == "interrupted") }
func (b *cliBackend) badReq(w http.ResponseWriter, msg string) {
	b.bad.Add(1)
	http.Error(w, msg, http.StatusBadRequest)
}

func newCLIBackend(t *testing.T) *cliBackend {
	t.Helper()
	b := &cliBackend{}
	ts := httptest.NewUnstartedServer(http.HandlerFunc(b.serveOrigin))
	ts.EnableHTTP2 = false // HTTP/1.1 matches CONNECT semantics.
	ts.StartTLS()
	ps := httptest.NewServer(http.HandlerFunc(b.serveConnect))
	b.proxyURL, b.tlsAddr = ps.URL, ts.Listener.Addr().String()
	t.Cleanup(func() {
		ps.Close()
		// The child has exited. Don't wait for a blocked TLS write or a
		// deliberately stalled handler to notice the tunnel closing.
		ts.CloseClientConnections()
		ts.Close()
	})
	return b
}

func writeStatus(w http.ResponseWriter, code int64, ctype, body string) {
	if code != 0 {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "upstream unavailable", int(code))
		return
	}
	w.Header().Set("Content-Type", ctype)
	_, _ = io.WriteString(w, body)
}

func (b *cliBackend) serveConnect(w http.ResponseWriter, r *http.Request) {
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	up, err := net.DialTimeout("tcp", b.tlsAddr, 5*time.Second) // never dial r.Host
	if err != nil {
		return
	}
	defer up.Close()
	_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
	_ = rw.Flush()
	done := make(chan struct{}, 2)
	tunnel := func(dst io.Writer, src io.Reader) {
		_, _ = io.Copy(dst, src)
		// Closing both sockets on either EOF/error sends EOF upstream for an
		// aborted request and unblocks the reverse copy before we join it.
		_ = conn.Close()
		_ = up.Close()
		done <- struct{}{}
	}
	go tunnel(up, rw)
	go tunnel(conn, up)
	<-done
	<-done
}

func (b *cliBackend) serveOrigin(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/cdn-cgi/trace", "/trace":
		b.traceHits.Add(1)
		writeStatus(w, b.traceCode.Load(), "text/plain; charset=utf-8", cliTraceBody)
	case "/locations", "/cdn-cgi/locations":
		writeStatus(w, b.locCode.Load(), "application/json", cliLocationsBody)
	case "/__down":
		b.serveDown(w, r)
	case "/__up":
		b.serveUp(w, r)
	default:
		b.badReq(w, "unexpected path")
	}
}

func (b *cliBackend) serveDown(w http.ResponseWriter, r *http.Request) {
	if b.stallDown.CompareAndSwap(true, false) {
		<-r.Context().Done()
		return
	}
	if code := b.downCode.Load(); code != 0 {
		writeStatus(w, code, "", "")
		return
	}
	if want, err := strconv.ParseInt(r.URL.Query().Get("bytes"), 10, 64); err != nil || want != cliDownSize {
		b.badReq(w, "want bytes=250000000")
		return
	}
	b.firstDown.CompareAndSwap(0, time.Now().UnixNano())
	cur := b.activeDown.Add(1)
	defer b.activeDown.Add(-1)
	for m := b.maxActiveDown.Load(); cur > m && !b.maxActiveDown.CompareAndSwap(m, cur); m = b.maxActiveDown.Load() {
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(cliDownSize))
	buf := make([]byte, 64<<10)
	for remaining := int64(cliDownSize); remaining > 0 && r.Context().Err() == nil; {
		size := int64(len(buf))
		if remaining < size {
			size = remaining
		}
		n, err := w.Write(buf[:size])
		b.downBytes.Add(int64(n))
		remaining -= int64(n)
		if err != nil || n == 0 {
			return
		}
		if remaining > 0 {
			time.Sleep(3 * time.Millisecond) // ~170 Mbps/stream cap; client limiter paces lower rates.
		}
	}
}

func (b *cliBackend) serveUp(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	if b.stallUp.CompareAndSwap(true, false) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return
	}
	if code := b.upCode.Load(); code != 0 {
		_, _ = io.Copy(io.Discard, r.Body) // drain so early errors are not lost to TCP RST
		writeStatus(w, code, "", "")
		return
	}
	q := r.URL.Query().Get("bytes")
	want, _ := strconv.ParseInt(q, 10, 64)
	n, copyErr := io.Copy(io.Discard, r.Body)
	if copyErr != nil {
		return // client aborted (e.g. SIGINT), not a completed transfer
	}
	if r.Method != http.MethodPost || q == "" || n != want || r.ContentLength != n {
		b.badReq(w, "POST bytes param/ContentLength != drained body")
		return
	}
	b.upBytes.Add(n)
	b.firstUp.CompareAndSwap(0, time.Now().UnixNano())
	b.upDone.Add(1)
	w.Header().Set("Content-Length", "0")
}

func cliEnv(proxyURL, rawArgs string) []string {
	// exec deduplicates env keeping the last value per key, so appending overrides.
	env := append([]string{cliHelperEnv + "=1", cliArgsEnv + "=" + rawArgs, "NO_COLOR=1"}, os.Environ()...)
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		env = append(env, k+"="+proxyURL)
	}
	return append(env, "NO_PROXY=", "no_proxy=")
}

// TestSpeedflareCLIHelperProcess runs main() once inside a fresh test-binary child.
func TestSpeedflareCLIHelperProcess(t *testing.T) {
	if os.Getenv(cliHelperEnv) != "1" {
		t.Skip("helper only")
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv(cliArgsEnv)), &args); err != nil {
		os.Exit(3)
	}
	os.Args = append([]string{"speedflare"}, args...)
	main()
	os.Exit(0) // keep testing.M from appending PASS/ok to JSON stdout.
}

type cliResult struct {
	stdout, stderr string
	code           int
}

func cliCmd(ctx context.Context, b *cliBackend, extra ...string) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
	args := append([]string{"--origin-ip=127.0.0.1", "--insecure", "--proxy=" + b.proxyURL}, extra...)
	raw, _ := json.Marshal(args)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSpeedflareCLIHelperProcess$")
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = cliEnv(b.proxyURL, string(raw))
	out, errBuf := new(bytes.Buffer), new(bytes.Buffer)
	cmd.Stdout, cmd.Stderr = out, errBuf
	return cmd, out, errBuf
}

func runCLISync(t *testing.T, timeout time.Duration, b *cliBackend, extra ...string) cliResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	cmd, out, errBuf := cliCmd(ctx, b, extra...)
	runErr := cmd.Run()
	must(t, ctx.Err() == nil && cmd.ProcessState != nil, "CLI failed/timed out after %s (args=%v): %v\nstdout:\n%s\nstderr:\n%s",
		timeout, extra, runErr, out.String(), errBuf.String())
	return cliResult{out.String(), errBuf.String(), cmd.ProcessState.ExitCode()}
}

// runContinuousInterrupt signals os.Interrupt only after each wanted direction has
// >=4s elapsed from its first server-observed request and positive ongoing transfer
// (plus completed HTTP 200 POSTs for upload) in a full trailing 1s window.
func runContinuousInterrupt(t *testing.T, b *cliBackend, args []string, wantDown, wantUp bool) cliResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd, out, errBuf := cliCmd(ctx, b, args...)
	err := cmd.Start()
	must(t, err == nil, "start continuous CLI: %v", err)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { cancel(); <-done }) // cancel kills any surviving child; WaitDelay bounds pipes.

	var sustained bool
	for deadline := time.Now().Add(15 * time.Second); !sustained && time.Now().Before(deadline); {
		d0, u0, n0 := b.downBytes.Load(), b.upBytes.Load(), b.upDone.Load()
		select {
		case <-done:
			code := -1
			if cmd.ProcessState != nil {
				code = cmd.ProcessState.ExitCode()
			}
			t.Fatalf("continuous CLI exited unexpectedly before SIGINT (exit=%d):\nstderr:\n%s", code, errBuf.String())
		case <-time.After(time.Second):
		}
		d1, u1, n1 := b.downBytes.Load(), b.upBytes.Load(), b.upDone.Load()
		dOK := !wantDown || (d1-d0 > 128<<10 && time.Since(time.Unix(0, b.firstDown.Load())) >= 4*time.Second)
		uOK := !wantUp || (u1-u0 > 128<<10 && n1 > n0 && time.Since(time.Unix(0, b.firstUp.Load())) >= 4*time.Second)
		sustained = dOK && uOK
	}
	must(t, sustained, "transfer not sustained >=4s (down=%d up=%d upDone=%d)", b.downBytes.Load(), b.upBytes.Load(), b.upDone.Load())
	err = cmd.Process.Signal(os.Interrupt)
	must(t, err == nil, "send os.Interrupt: %v", err)
	select {
	case <-done:
	case <-time.After(12 * time.Second):
		cmd.Process.Kill()
		<-done
		t.Fatalf("CLI did not exit within 12s of SIGINT\nstdout:\n%s\nstderr:\n%s", out.String(), errBuf.String())
	}
	must(t, ctx.Err() == nil, "continuous CLI exceeded safety context:\n%s", errBuf.String())
	return cliResult{out.String(), errBuf.String(), cmd.ProcessState.ExitCode()}
}

func decodeResult(t *testing.T, b *cliBackend, res cliResult) data.TestResult {
	t.Helper()
	must(t, res.code == 0 && b.bad.Load() == 0, "exit=%d backendBad=%d\nstdout:\n%s\nstderr:\n%s", res.code, b.bad.Load(), res.stdout, res.stderr)
	var raw map[string]json.RawMessage
	err := json.Unmarshal([]byte(res.stdout), &raw)
	must(t, err == nil, "decode JSON object: %v\n%s", err, res.stdout)
	var out data.TestResult
	for k, dst := range map[string]any{"ip": &out.IP, "server": &out.Server, "latency": &out.Latency, "download": &out.Download, "upload": &out.Upload} {
		must(t, json.Unmarshal(raw[k], dst) == nil, "JSON key %q missing or wrong type:\n%s", k, res.stdout)
	}
	return out
}

func runHuman(t *testing.T, b *cliBackend, args []string, want ...string) {
	t.Helper()
	res := runCLISync(t, 60*time.Second, b, args...)
	must(t, res.code == 0 && b.bad.Load() == 0 && !strings.Contains(res.stderr, "Error"), "human failed (%d):\n%s\n%s", res.code, res.stdout, res.stderr)
	for _, s := range want {
		must(t, strings.Contains(res.stdout, s), "human output missing %q:\n%s", s, res.stdout)
	}
}

func TestCLIIntegrationStalledPeers(t *testing.T) {
	t.Parallel()
	b := newCLIBackend(t)
	b.stallDown.Store(true)
	b.stallUp.Store(true)
	out := decodeResult(t, b, runCLISync(t, 45*time.Second, b, "--json", "--hide-ip", "-B", "-w40", "-l1", "-d24", "-u16"))
	d, u := out.Download, out.Upload
	for _, s := range []data.Speed{d, u} {
		must(t, posSpeed(s) && s.Quality == "partial" && s.Failures == 1 && len(s.Warnings) > 0, "lost partial data: %+v", s)
	}
	must(t, d.DurationMS == u.DurationMS && d.Mbps <= 25 && u.Mbps <= 17, "different windows or cap exceeded: %+v %+v", d, u)
}

func TestCLIIntegrationModes(t *testing.T) {
	t.Run("human_small_download", func(t *testing.T) {
		t.Parallel()
		b := newCLIBackend(t)
		runHuman(t, b, []string{"-D", "-w40", "-d0.001"}, "Download: <0.01 Mbps (Used: <0.01 MB)")
	})

	for _, tc := range []struct {
		name, ip, srvIP                       string
		args                                  []string
		down, up, idle, seq, bidi, one, multi bool
		minTrace                              int
	}{
		{name: "json_hide_ip_latency", args: []string{"--json", "--hide-ip", "-L", "-l", "4"}, ip: "---", idle: true, minTrace: 5},
		{name: "default_full_sequential", args: []string{"--json", "-l", "3", "-d", "30", "-u", "20"}, ip: cliTraceIP, srvIP: "127.0.0.1", down: true, up: true, idle: true, seq: true},
		{name: "single_connection", args: []string{"--json", "--single", "-D", "-l", "2"}, down: true, one: true},
		{name: "bidirectional_rate_limited_loaded_latency", args: []string{"--json", "-B", "-d", "5", "-u", "2", "-w", "2", "-l", "3"}, down: true, up: true, idle: true, bidi: true},
		{name: "multi_workers", args: []string{"--json", "-D", "-w", "3", "-l", "2"}, down: true, multi: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newCLIBackend(t)
			out := decodeResult(t, b, runCLISync(t, 60*time.Second, b, tc.args...))
			must(t, (tc.ip == "" || out.IP == tc.ip) && out.Server.IATA == cliTraceColo && (tc.srvIP == "" || out.Server.IP == tc.srvIP), "metadata: %+v", out)
			must(t, !tc.idle || idleOK(out.Latency), "idle latency: %+v", out.Latency)
			must(t, dirOK(out.Download, tc.down) && dirOK(out.Upload, tc.up) && (b.firstDown.Load() > 0) == tc.down && (b.firstUp.Load() > 0) == tc.up, "directions: %+v", out)
			must(t, b.traceHits.Load() >= int64(tc.minTrace), "trace hits=%d want>=%d", b.traceHits.Load(), tc.minTrace)
			must(t, (!tc.one || b.maxActiveDown.Load() == 1) && (!tc.multi || b.maxActiveDown.Load() >= 2), "maxActiveDown=%d", b.maxActiveDown.Load())
			d, u := out.Download, out.Upload
			must(t, !tc.bidi || (d.Mbps >= 4.5 && d.Mbps <= 5.5 && u.Mbps >= 1.8 && u.Mbps <= 2.2), "bidi ±10%% limits (5/2): down=%.3f up=%.3f", d.Mbps, u.Mbps)
			must(t, !tc.bidi || (loadedOK(d) && loadedOK(u)), "bidi loaded_latency: %+v %+v", d.LoadedLatency, u.LoadedLatency)
			must(t, !tc.bidi || (d.DurationMS > 0 && d.DurationMS == u.DurationMS), "shared bidi DurationMS: %v vs %v", d.DurationMS, u.DurationMS)
			must(t, !tc.seq || b.firstUp.Load() > b.firstDown.Load(), "not sequential down->up")
		})
	}

	t.Run("human_latency_only", func(t *testing.T) {
		t.Parallel()
		b := newCLIBackend(t)
		runHuman(t, b, []string{"--latency-only", "-l", "3"}, "speedflare v", "Your IP: "+cliTraceIP, "Latency:", "Jitter:", "ms")
		must(t, b.firstDown.Load() == 0 && b.firstUp.Load() == 0, "human latency-only ran throughput")
	})

	t.Run("human_download_only", func(t *testing.T) {
		t.Parallel()
		b := newCLIBackend(t)
		runHuman(t, b, []string{"-D", "-w", "2"}, "Download:", "Mbps")
	})
}

func TestCLIIntegrationContinuous(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Interrupt process signalling is not supported on Windows")
	}
	for _, tc := range []struct {
		name     string
		args     []string
		down, up bool
	}{
		{"continuous_upload_C_U", []string{"--json", "-C", "-U", "-w", "2"}, false, true},
		{"continuous_download_C_D", []string{"--json", "-C", "-D", "-w", "2"}, true, false},
		{"continuous_bidirectional_C_B", []string{"--json", "-C", "-B", "-w", "2", "-l", "3"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newCLIBackend(t)
			out := decodeResult(t, b, runContinuousInterrupt(t, b, tc.args, tc.down, tc.up))
			must(t, contOK(out.Download, tc.down) && contOK(out.Upload, tc.up), "after SIGINT: down=%+v up=%+v", out.Download, out.Upload)
		})
	}
}

func TestCLIIntegrationHTTPErrors(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		args                 []string
		down, up, loc, trace int
		wantErr              string
	}{
		{"download_429", []string{"-D", "--json"}, 429, 0, 0, 0, "429"},
		{"download_503", []string{"-D", "--json"}, 503, 0, 0, 0, "503"},
		{"upload_429", []string{"-U", "--json"}, 0, 429, 0, 0, "429"},
		{"upload_503", []string{"-U", "--json"}, 0, 503, 0, 0, "503"},
		{"upload_503_after_download", []string{"--json", "-l1", "-d5", "-w2"}, 0, 503, 0, 0, "503"},
		{"trace_503_latency", []string{"-L", "--json"}, 0, 0, 0, 503, ""},
		{"list_error_locations_503", []string{"--list"}, 0, 0, 503, 0, "location"},
		{"list_json_error_locations_503", []string{"--list", "--json"}, 0, 0, 503, 0, "location"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newCLIBackend(t)
			b.downCode.Store(int64(tc.down))
			b.upCode.Store(int64(tc.up))
			b.locCode.Store(int64(tc.loc))
			b.traceCode.Store(int64(tc.trace))
			res := runCLISync(t, 25*time.Second, b, tc.args...)
			must(t, res.code == 1 && strings.TrimSpace(res.stdout) == "" && strings.TrimSpace(res.stderr) != "", "want exit 1 + empty stdout + stderr, got %d\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
			must(t, tc.wantErr == "" || strings.Contains(strings.ToLower(res.stderr), tc.wantErr), "stderr missing %q:\n%s", tc.wantErr, res.stderr)
		})
	}

	t.Run("list_success", func(t *testing.T) {
		t.Parallel()
		b := newCLIBackend(t)
		res := runCLISync(t, 20*time.Second, b, "--list", "--json")
		var locs []data.Location
		err := json.Unmarshal([]byte(res.stdout), &locs)
		must(t, res.code == 0 && err == nil && len(locs) == 2 &&
			locs[0].CCA2 == "DE" && locs[0].IATA == "FRA" && locs[1].CCA2 == "NL" && locs[1].IATA == cliTraceColo,
			"--list --json expected DE then NL (code=%d, err=%v):\n%s", res.code, err, res.stdout)
	})
}

func TestCLIIntegrationInvalidCLI(t *testing.T) {
	for name, args := range map[string][]string{
		"unknown_flag":                    {"--no-such-speedflare-flag"},
		"conflict_U_D":                    {"-U", "-D"},
		"conflict_B_U":                    {"-B", "-U"},
		"conflict_ipv4_ipv6":              {"-4", "-6"},
		"continuous_without_mode":         {"-C"},
		"continuous_latency_only":         {"-C", "-L"},
		"workers_zero":                    {"-w", "0"},
		"workers_negative":                {"-w", "-3"},
		"workers_above_max_256":           {"-w", "257", "-D", "--json"},
		"latency_attempts_zero":           {"-l", "0"},
		"latency_attempts_above_max_1000": {"-l", "1001", "-L", "--json"},
		"download_limit_negative":         {"-d", "-1"},
		"upload_limit_negative":           {"-u", "-2.5"},
		"upload_limit_nan":                {"-u", "NaN"},
		"origin_ip_invalid":               {"--origin-ip=not-an-ip"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newCLIBackend(t)
			res := runCLISync(t, 15*time.Second, b, args...)
			must(t, res.code == 2 && !strings.Contains(strings.ToLower(res.stderr), "panic:"), "args %v: want exit 2 without panic, got %d\nstdout:\n%s\nstderr:\n%s", args, res.code, res.stdout, res.stderr)
		})
	}
}
