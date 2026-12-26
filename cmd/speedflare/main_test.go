package main

import (
	"context"
	"encoding/json"
	"math"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/mydearniko/speedflare/internal/app"
)

func TestResolveTestMode(t *testing.T) {
	tests := []struct {
		name      string
		upload    bool
		download  bool
		latency   bool
		bidir     bool
		wantMode  app.TestMode
		wantError bool
	}{
		{
			name:     "default",
			wantMode: app.TestModeDefault,
		},
		{
			name:     "upload only",
			upload:   true,
			wantMode: app.TestModeUploadOnly,
		},
		{
			name:     "download only",
			download: true,
			wantMode: app.TestModeDownloadOnly,
		},
		{
			name:     "latency only",
			latency:  true,
			wantMode: app.TestModeLatencyOnly,
		},
		{
			name:     "bidirectional",
			bidir:    true,
			wantMode: app.TestModeBidirectional,
		},
		{
			name:      "upload and download conflict",
			upload:    true,
			download:  true,
			wantError: true,
		},
		{
			name:      "upload and latency conflict",
			upload:    true,
			latency:   true,
			wantError: true,
		},
		{
			name:      "download and latency conflict",
			download:  true,
			latency:   true,
			wantError: true,
		},
		{
			name:      "all three conflict",
			upload:    true,
			download:  true,
			latency:   true,
			wantError: true,
		},
		{
			name:      "bidirectional and upload conflict",
			upload:    true,
			bidir:     true,
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveTestMode(tt.upload, tt.download, tt.latency, tt.bidir)
			if tt.wantError {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.wantMode {
				t.Fatalf("mode mismatch: got %v want %v", got, tt.wantMode)
			}
		})
	}
}

func TestValidateSpeedLimit(t *testing.T) {
	tests := []struct {
		name      string
		value     float64
		wantError bool
	}{
		{name: "unlimited"},
		{name: "fractional", value: 0.25},
		{name: "high", value: 100_000},
		{name: "tiny positive", value: math.SmallestNonzeroFloat64},
		{name: "overflows bytes per second", value: math.MaxFloat64, wantError: true},
		{name: "huge finite 1e308", value: 1e308, wantError: true},
		{name: "negative", value: -1, wantError: true},
		{name: "nan", value: math.NaN(), wantError: true},
		{name: "positive infinity", value: math.Inf(1), wantError: true},
		{name: "negative infinity", value: math.Inf(-1), wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSpeedLimit("download-limit (-d)", tt.value)
			if tt.wantError && err == nil {
				t.Fatal("expected an error, got nil")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateWorkerCount(t *testing.T) {
	for _, tc := range []struct {
		n    int
		fail bool
	}{
		{n: 1},
		{n: app.MaxWorkers},
		{n: 0, fail: true},
		{n: -2, fail: true},
		{n: app.MaxWorkers + 1, fail: true},
	} {
		err := validateWorkerCount(tc.n)
		if (err != nil) != tc.fail {
			t.Fatalf("validateWorkerCount(%d) error = %v, want failure=%v", tc.n, err, tc.fail)
		}
	}
}

func TestValidateLatencyAttempts(t *testing.T) {
	for _, tc := range []struct {
		n    int
		fail bool
	}{
		{n: 1},
		{n: maxLatencyAttempts},
		{n: 0, fail: true},
		{n: -1, fail: true},
		{n: maxLatencyAttempts + 1, fail: true},
	} {
		err := validateLatencyAttempts(tc.n)
		if (err != nil) != tc.fail {
			t.Fatalf("validateLatencyAttempts(%d) error = %v, want failure=%v", tc.n, err, tc.fail)
		}
	}
}

func TestValidateContinuousFlag(t *testing.T) {
	tests := []struct {
		name      string
		mode      app.TestMode
		enabled   bool
		wantError bool
	}{
		{
			name:    "disabled",
			mode:    app.TestModeDefault,
			enabled: false,
		},
		{
			name:    "upload only",
			mode:    app.TestModeUploadOnly,
			enabled: true,
		},
		{
			name:    "download only",
			mode:    app.TestModeDownloadOnly,
			enabled: true,
		},
		{
			name:      "default mode rejected",
			mode:      app.TestModeDefault,
			enabled:   true,
			wantError: true,
		},
		{
			name:      "latency mode rejected",
			mode:      app.TestModeLatencyOnly,
			enabled:   true,
			wantError: true,
		},
		{
			name:    "bidirectional",
			mode:    app.TestModeBidirectional,
			enabled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateContinuousFlag(tt.mode, tt.enabled)
			if tt.wantError && err == nil {
				t.Fatal("expected an error, got nil")
			}
			if !tt.wantError && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestUseIPv6ForProbing(t *testing.T) {
	tests := []struct {
		name     string
		traceIP  string
		ipv4Only bool
		ipv6Only bool
		wantIPv6 bool
	}{
		{name: "forced IPv4", traceIP: "2001:db8::10", ipv4Only: true},
		{name: "forced IPv6", traceIP: "192.0.2.10", ipv6Only: true, wantIPv6: true},
		{name: "automatic IPv4", traceIP: "192.0.2.10"},
		{name: "automatic IPv6", traceIP: "2001:db8::10", wantIPv6: true},
		{name: "invalid trace defaults to IPv4", traceIP: "not-an-ip"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := useIPv6ForProbing(tt.traceIP, tt.ipv4Only, tt.ipv6Only); got != tt.wantIPv6 {
				t.Fatalf("probe family mismatch: got IPv6=%v want %v", got, tt.wantIPv6)
			}
		})
	}
}

func TestRedactDiagnostic(t *testing.T) {
	rawProxy := "socks5://alice:s3cr3t@proxy.example:1080"
	u, err := url.Parse(rawProxy)
	if err != nil {
		t.Fatal(err)
	}
	secrets := proxySecrets(u, rawProxy)
	secrets = append(secrets, "") // empty secrets must be ignored

	msg := "dial proxy socks5://alice:s3cr3t@proxy.example:1080 password s3cr3t from 203.0.113.44"
	got := redactDiagnostic(msg, false, secrets, []string{"203.0.113.44", ""})
	if strings.Contains(got, "s3cr3t") || strings.Contains(got, "alice") {
		t.Fatalf("credentials leaked: %q", got)
	}
	if !strings.Contains(got, "203.0.113.44") {
		t.Fatalf("IP should remain when hideIP=false: %q", got)
	}

	got = redactDiagnostic(msg, true, secrets, []string{"203.0.113.44", ""})
	if strings.Contains(got, "s3cr3t") || strings.Contains(got, "203.0.113.44") {
		t.Fatalf("secret or hidden IP leaked: %q", got)
	}
	if !strings.Contains(got, "---") || strings.Contains(got, "---s3cr3t") {
		t.Fatalf("expected clean IP placeholder: %q", got)
	}

	if got := redactDiagnostic("plain", false, []string{""}, []string{""}); got != "plain" {
		t.Fatalf("empty secrets must be no-ops: %q", got)
	}
}

func TestRedactDiagnosticShortPassword(t *testing.T) {
	rawProxy := "socks5://user:p%40ss@proxy.example:1080"
	u, err := url.Parse(rawProxy)
	if err != nil {
		t.Fatal(err)
	}
	secrets := proxySecrets(u, rawProxy)

	msg := "proxy connection to proxy.example failed for socks5://user:p%40ss@proxy.example:1080 (user:p%40ss / user:p@ss); password p@ss rejected; proxy timeout"
	got := redactDiagnostic(msg, false, secrets, nil)
	want := "proxy connection to proxy.example failed for [redacted] ([redacted] / [redacted]); password [redacted] rejected; proxy timeout"
	if got != want {
		t.Fatalf("unexpected redaction:\n got: %q\nwant: %q", got, want)
	}

	shortURL := "socks5://user:p@proxy.example:1080"
	su, err := url.Parse(shortURL)
	if err != nil {
		t.Fatal(err)
	}
	shortSecrets := proxySecrets(su, shortURL)
	shortMsg := "proxy auth failed for socks5://user:p@proxy.example:1080 password p via proxy"
	shortGot := redactDiagnostic(shortMsg, false, shortSecrets, nil)
	if shortGot != "proxy auth failed for [redacted] password [redacted] via proxy" {
		t.Fatalf("unexpected short password redaction: %q", shortGot)
	}
}

const mainHelperEnv = "SPEEDFLARE_MAIN_TEST_HELPER"
const mainHelperArgs = "SPEEDFLARE_MAIN_TEST_ARGS"

func TestMainCLIHelperProcess(t *testing.T) {
	if os.Getenv(mainHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv(mainHelperArgs)), &args); err != nil {
		os.Stderr.WriteString("bad helper args\n")
		os.Exit(97)
	}
	os.Args = append([]string{"speedflare"}, args...)
	os.Exit(run())
}

func TestMainInvalidFlagsExitTwoOffline(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"-w", "257"}, 2},
		{[]string{"-w", "1000000000", "--single"}, 2},
		{[]string{"-w", "0"}, 2},
		{[]string{"-l", "1001", "-L", "--json"}, 2},
		{[]string{"-l", "1001"}, 2},
		{[]string{"-l", "0"}, 2},
		{[]string{"-d", "1e309"}, 2},
		{[]string{"-u", "NaN"}, 2},
		{[]string{"--help"}, 0},
	} {
		raw, err := json.Marshal(tc.args)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainCLIHelperProcess$")
		cmd.Env = append(os.Environ(), mainHelperEnv+"=1", mainHelperArgs+"="+string(raw))
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		runErr := cmd.Run()
		ctxErr := ctx.Err()
		cancel()
		if ctxErr != nil {
			t.Fatalf("helper timed out for %v", tc.args)
		}
		code := 0
		if runErr != nil {
			if ee, ok := runErr.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("helper start error: %v", runErr)
			}
		}
		if code != tc.code {
			t.Fatalf("args %v: got exit %d want %d\nstdout:%q\nstderr:%q", tc.args, code, tc.code, stdout.String(), stderr.String())
		}
		if tc.code != 0 && stdout.String() != "" {
			t.Fatalf("args %v: expected empty stdout on CLI error, got %q", tc.args, stdout.String())
		}
	}
}
