package app

// Candidate meter/upload hot-path benchmarks matching the names and workloads
// in testdata/bench.go (c01134b) for 1:1 benchstat pairing. Untagged so external
// `go test -bench` runs them with or without -tags measurement.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

var benchHotPathSink int64

func BenchmarkMeterDownload(b *testing.B) {
	m := newMeter(1, 0) // unlimited: limiter nil / nil-safe
	m.upload = false
	m.begin(time.Now())
	m.received(16384) // close m.first and enter steady state before timing

	b.SetBytes(16384)
	b.ReportAllocs()
	b.ResetTimer()
	n := b.N
	for range n {
		m.received(16384)
	}
}

func BenchmarkUploadRead(b *testing.B) {
	ctx := context.Background()
	m := newMeter(1, 0)
	m.upload = true
	m.begin(time.Now())
	// uploadStream.Read records generation via m.offered on each Read.
	stream := newUploadStream(ctx, m, 1<<60)
	buf := make([]byte, 32*1024)

	b.SetBytes(int64(len(buf)))
	b.ReportAllocs()
	b.ResetTimer()
	n := b.N
	var total int64
	for range n {
		nr, err := stream.Read(buf)
		if err != nil {
			b.Fatal(err)
		}
		if nr != len(buf) {
			b.Fatalf("short upload read: got %d, want %d", nr, len(buf))
		}
		total += int64(nr)
	}
	benchHotPathSink += total
}

// benchLocalTLSHandler serves exact-length 200 responses on GET and drained
// empty 200 responses on POST, so HTTP/1.1 keep-alive connections are reused
// and no retry or error-fallback path can run.
func benchLocalTLSHandler(bodyBytes int) http.Handler {
	payload := make([]byte, bodyBytes)
	for i := range payload {
		payload[i] = byte(i * 131)
	}
	contentLength := strconv.Itoa(bodyBytes)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", contentLength)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		case http.MethodPost:
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		default:
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
}

// benchNewLocalTLSClient starts a loopback-only HTTP/1.1 TLS server and returns
// a keep-alive client trusting only its ephemeral certificate.
func benchNewLocalTLSClient(b *testing.B, bodyBytes int) (*http.Client, string) {
	b.Helper()
	srv := httptest.NewUnstartedServer(benchLocalTLSHandler(bodyBytes))
	srv.EnableHTTP2 = false
	srv.StartTLS()
	b.Cleanup(srv.Close)
	client := srv.Client() // HTTP/1.1, Proxy nil, keep-alives on, local cert root
	b.Cleanup(client.CloseIdleConnections)
	return client, srv.URL
}

func BenchmarkHTTPGetTLS(b *testing.B) {
	const bodyBytes = 4 << 20
	client, baseURL := benchNewLocalTLSClient(b, bodyBytes)
	m := newMeter(1, 0)
	m.upload = false
	m.begin(time.Now())
	m.received(16384)
	ctx := context.Background()
	buf := make([]byte, 32*1024)

	b.SetBytes(bodyBytes)
	b.ReportAllocs()
	b.ResetTimer()
	n := b.N
	for range n {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/__down", nil)
		if err != nil {
			b.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			b.Fatalf("unexpected GET status %d", resp.StatusCode)
		}
		for {
			nr, readErr := resp.Body.Read(buf)
			if nr > 0 {
				m.received(nr)
			}
			if readErr != nil {
				if readErr != io.EOF {
					resp.Body.Close()
					b.Fatal(readErr)
				}
				break
			}
		}
		if err := resp.Body.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHTTPPostTLS(b *testing.B) {
	const bodyBytes = 4 << 20
	client, baseURL := benchNewLocalTLSClient(b, bodyBytes)
	m := newMeter(1, 0)
	m.upload = true
	m.begin(time.Now())
	ctx := context.Background()

	b.SetBytes(bodyBytes)
	b.ReportAllocs()
	b.ResetTimer()
	n := b.N
	for range n {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/__up",
			newUploadStream(ctx, m, bodyBytes))
		if err != nil {
			b.Fatal(err)
		}
		req.ContentLength = bodyBytes
		req.Header.Set("Content-Type", "application/octet-stream")

		resp, err := client.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		_, copyErr := io.Copy(io.Discard, resp.Body)
		closeErr := resp.Body.Close()
		if copyErr != nil {
			b.Fatal(copyErr)
		}
		if closeErr != nil {
			b.Fatal(closeErr)
		}
		if resp.StatusCode != http.StatusOK {
			b.Fatalf("unexpected POST status %d", resp.StatusCode)
		}
	}
}
