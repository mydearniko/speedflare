package output

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/mydearniko/speedflare/internal/data"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = old
		r.Close()
		w.Close()
	}()

	fnErr := fn()
	os.Stdout = old
	if err := w.Close(); err != nil {
		t.Fatalf("close stdout pipe: %v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stdout pipe: %v", err)
	}
	return string(out), fnErr
}

func withClosedStdout(t *testing.T, fn func() error) error {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close pipe writer: %v", err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = old
		r.Close()
	}()
	return fn()
}

func locationsClient(status int, body string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})}
}

func TestFormatServerLine(t *testing.T) {
	tests := []struct {
		name   string
		server data.Server
		want   string
	}{
		{
			name: "without origin ip",
			server: data.Server{
				City:    "Prague",
				Country: "CZ",
				IATA:    "PRG",
				Lat:     50.1008,
				Lon:     14.2600,
			},
			want: "Server: Prague, CZ (PRG) [50.1008, 14.2600]",
		},
		{
			name: "with origin ip",
			server: data.Server{
				City:    "Prague",
				Country: "CZ",
				IATA:    "PRG",
				Lat:     50.1008,
				Lon:     14.2600,
				IP:      "104.16.177.1",
			},
			want: "Server: Prague, CZ (PRG) [50.1008, 14.2600] [104.16.177.1]",
		},
		{
			name:   "unknown iata has no phony coordinates",
			server: data.Server{IATA: "ZZZ"},
			want:   "Server: ZZZ",
		},
		{
			name:   "unknown iata with ip omits zero coordinates",
			server: data.Server{IATA: "QZX", IP: "198.51.100.9"},
			want:   "Server: QZX [198.51.100.9]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatServerLine(tt.server)
			if got != tt.want {
				t.Fatalf("format mismatch: got %q want %q", got, tt.want)
			}
			if tt.server.City == "" && strings.Contains(got, "0.0000") {
				t.Fatalf("missing city must not print placeholder coordinates: %q", got)
			}
		})
	}
}

func TestOutputJSON(t *testing.T) {
	in := &data.TestResult{
		IP:       "203.0.113.5",
		Server:   data.Server{IATA: "AMS"},
		Latency:  data.Stats{Value: 10, Jitter: 1, Min: 8, Max: 12},
		Download: data.Speed{Mbps: 123.4, DataMB: 50},
	}
	got, err := captureStdout(t, func() error { return OutputJSON(in) })
	if err != nil {
		t.Fatalf("OutputJSON: %v", err)
	}
	var decoded data.TestResult
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("stdout is not one valid JSON document: %v (%q)", err, got)
	}
	if decoded.IP != in.IP || decoded.Server.IATA != "AMS" || decoded.Download.Mbps != 123.4 {
		t.Fatalf("unexpected JSON roundtrip: %+v", decoded)
	}
}

func TestOutputJSONMarshalErrorWritesNothing(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1)} {
		in := &data.TestResult{Download: data.Speed{Mbps: v}}
		out, err := captureStdout(t, func() error { return OutputJSON(in) })
		if err == nil {
			t.Fatalf("expected marshal error for %v", v)
		}
		if out != "" {
			t.Fatalf("expected empty stdout on marshal failure, got %q", out)
		}
	}
}

func TestOutputJSONPropagatesWriteError(t *testing.T) {
	if err := withClosedStdout(t, func() error { return OutputJSON(&data.TestResult{}) }); err == nil {
		t.Fatal("expected write error from closed stdout")
	}
}

func TestShowLocationsJSONAndSorting(t *testing.T) {
	const body = `[
		{"iata":"AMS","city":"Amsterdam","cca2":"NL","region":"Europe","lat":52.31,"lon":4.76},
		{"iata":"FRA","city":"Frankfurt","cca2":"DE","region":"Europe","lat":50.11,"lon":8.68}
	]`
	out, err := captureStdout(t, func() error {
		return ShowLocations(locationsClient(http.StatusOK, body), true)
	})
	if err != nil {
		t.Fatalf("ShowLocations JSON: %v", err)
	}
	var locs []data.Location
	if err := json.Unmarshal([]byte(out), &locs); err != nil {
		t.Fatalf("invalid JSON: %v (%q)", err, out)
	}
	if len(locs) != 2 || locs[0].IATA != "FRA" || locs[1].IATA != "AMS" {
		t.Fatalf("expected CCA2-sorted locations [FRA AMS], got %+v", locs)
	}

	human, err := captureStdout(t, func() error {
		return ShowLocations(locationsClient(http.StatusOK, body), false)
	})
	if err != nil {
		t.Fatalf("ShowLocations table: %v", err)
	}
	if !strings.Contains(human, "IATA") || strings.Index(human, "FRA") > strings.Index(human, "AMS") {
		t.Fatalf("unexpected table output: %q", human)
	}
}

func TestShowLocationsErrorsPropagate(t *testing.T) {
	out, err := captureStdout(t, func() error {
		return ShowLocations(locationsClient(http.StatusServiceUnavailable, "unavailable"), true)
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "location") {
		t.Fatalf("expected location error, got %v", err)
	}
	if out != "" {
		t.Fatalf("expected no stdout on fetch error, got %q", out)
	}

	if err := withClosedStdout(t, func() error {
		return ShowLocations(locationsClient(http.StatusOK, `[{"iata":"AMS","city":"Amsterdam","cca2":"NL","lat":52.3,"lon":4.7}]`), true)
	}); err == nil {
		t.Fatal("expected JSON write error on closed stdout")
	}
	if err := withClosedStdout(t, func() error {
		return ShowLocations(locationsClient(http.StatusOK, `[{"iata":"AMS","city":"Amsterdam","cca2":"NL","lat":52.3,"lon":4.7}]`), false)
	}); err == nil {
		t.Fatal("expected table write error on closed stdout")
	}
}

func TestPrintLatencyInfoIncludesMethodAndJSONSilent(t *testing.T) {
	out, err := captureStdout(t, func() error {
		return PrintLatencyInfo(data.Stats{Value: 12.34, Jitter: 1.5, Min: 10, Max: 14.5, Method: "HTTP GET trace", Samples: 7, Failed: 3}, false)
	})
	if err != nil {
		t.Fatalf("PrintLatencyInfo: %v", err)
	}
	for _, want := range []string{"Latency:", "Jitter:", "ms", "12.34", "HTTP GET trace", "7 successful", "3 failed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("latency output missing %q: %q", want, out)
		}
	}

	out, err = captureStdout(t, func() error {
		return PrintLatencyInfo(data.Stats{Value: 12.34, Method: "HTTP"}, true)
	})
	if err != nil || out != "" {
		t.Fatalf("jsonOutput latency print should be silent: out=%q err=%v", out, err)
	}
}

func TestBidirectionalProgressRendererUpdatesBothLinesInPlace(t *testing.T) {
	var output bytes.Buffer
	renderer := bidirectionalProgressRenderer{writer: &output}

	renderer.render("D1", "U1", "100.00 Mbps", "50.00 Mbps")
	renderer.render("D2", "U2", "110.00 Mbps", "55.00 Mbps")
	renderer.clear()

	want := "\r\033[KD1 Download: 100.00 Mbps\n" +
		"\r\033[KU1 Upload:   50.00 Mbps" +
		"\033[1A\r\033[KD2 Download: 110.00 Mbps\n" +
		"\r\033[KU2 Upload:   55.00 Mbps" +
		"\r\033[K\033[1A\r\033[K"
	if got := output.String(); got != want {
		t.Fatalf("rendered output mismatch:\n got: %q\nwant: %q", got, want)
	}
	if renderer.rendered {
		t.Fatal("expected clear to reset the rendered state")
	}
}

func TestBidirectionalProgressRendererClearBeforeFirstRenderIsNoop(t *testing.T) {
	var output bytes.Buffer
	renderer := bidirectionalProgressRenderer{writer: &output}

	renderer.clear()

	if got := output.String(); got != "" {
		t.Fatalf("expected no output, got %q", got)
	}
}
