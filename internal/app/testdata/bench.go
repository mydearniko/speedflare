package app

// c01134b hot-path benchmarks. Lives in testdata so normal builds ignore it;
// the external harness copies it to bench_test.go inside a c01134b tree.
// Benchmark names match internal/app/bench_test.go for 1:1 benchstat pairing.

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
	// warmup=0, measure=0 keeps every Add after the first inside the measured
	// window with no end cutoff: the steady-state Add path.
	recorder := newThroughputRecorder(time.Now(), 0, 0)
	recorder.Add(16384) // set firstByteNs and close firstByteCh before timing

	b.SetBytes(16384)
	b.ReportAllocs()
	b.ResetTimer()
	n := b.N
	for range n {
		recorder.Add(16384)
	}
}

func BenchmarkUploadRead(b *testing.B) {
	ctx := context.Background()
	recorder := newThroughputRecorder(time.Now(), 0, 0)
	// 1<<60 bytes cannot be exhausted by b.N iterations of 32 KiB reads.
	stream := newUploadStream(ctx, recorder, 1<<60, nil)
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
	recorder := newThroughputRecorder(time.Now(), 0, 0)
	recorder.Add(16384)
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
				recorder.Add(nr)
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
	recorder := newThroughputRecorder(time.Now(), 0, 0)
	ctx := context.Background()

	b.SetBytes(bodyBytes)
	b.ReportAllocs()
	b.ResetTimer()
	n := b.N
	for range n {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/__up",
			newUploadStream(ctx, recorder, bodyBytes, nil))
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
