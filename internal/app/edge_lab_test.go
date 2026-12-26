//go:build measurement

package app

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// TestAcknowledgingEdgeLab is a negative control, not an accuracy row: a trusted
// HTTP terminator ACKs a full body once read at 10 Mbps and enqueued, while an
// independent 2 Mbps sink drains the bounded lossless queue in the background.
func TestAcknowledgingEdgeLab(t *testing.T) {
	const frontMbps, sinkRate = 10.0, 2.0
	epoch := time.Now()
	front := rlabNewPacer("", frontMbps, epoch)
	sinkPacer := rlabNewPacer("", sinkRate, epoch)
	credits := make(chan int, 12000) // byte-count credits only (lossless by size)
	var edgeLog, sinkLog rlabLog

	wctx, wcancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // background sink draining queued byte counts at aggregate 2 Mbps
		defer wg.Done()
		for {
			var size int
			select {
			case size = <-credits:
			case <-wctx.Done():
				return
			}
			for rem := size; rem > 0; {
				q, err := sinkPacer.reserve(wctx, min(rem, rlabMaxQ))
				if err != nil {
					return
				}
				sinkLog.add(q) // actual drained bytes logged after paced release
				rem -= q
			}
		}
	}()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		buf := make([]byte, rlabMaxQ)
		remaining := r.ContentLength
		for remaining > 0 && ctx.Err() == nil {
			q, err := front.reserve(ctx, int(min(int64(len(buf)), remaining)))
			if err != nil {
				return
			}
			n, rerr := io.ReadFull(r.Body, buf[:q])
			if n > 0 {
				edgeLog.add(n)
				select {
				case credits <- n:
				case <-ctx.Done():
					return
				}
				remaining -= int64(n)
			}
			if rerr != nil {
				if ctx.Err() == nil {
					http.Error(w, "incomplete upload", http.StatusBadRequest)
				}
				return
			}
		}
		if ctx.Err() == nil && remaining == 0 { // ACK after full read + enqueue, before sink delivery
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer func() {
		wcancel()
		wg.Wait()
		srv.CloseClientConnections()
		srv.Close()
		srv.Client().Transport.(*http.Transport).CloseIdleConnections()
	}()

	client := &http.Client{Transport: &rlabRT{base: srv.Client().Transport, addr: srv.Listener.Addr().String()}}
	_, s, err := runTransfers(context.Background(), client, RunOptions{
		Mode: TestModeUploadOnly, Workers: 1, SingleConnection: true, JSONOutput: true,
	}, false, true)
	durS := s.End.Sub(s.Start).Seconds()
	edgeBytes := edgeLog.integrate(s.Start, s.End)
	sinkBytes := sinkLog.integrate(s.Start, s.End)
	sinkMbps := float64(sinkBytes) * 8 / (durS * 1e6)
	t.Logf("client=%.3fMbps sink=%.3fMbps client_bytes=%d edge_ingress=%d sink_bytes=%d queue_delta=%d quality=%s",
		s.Mbps, sinkMbps, s.MeasuredBytes, edgeBytes, sinkBytes, edgeBytes-sinkBytes, s.Quality)
	if err != nil || durS <= 0 || math.IsNaN(s.Mbps) || math.IsInf(s.Mbps, 0) || math.IsNaN(sinkMbps) || math.IsInf(sinkMbps, 0) {
		t.Fatalf("expected finite success: err=%v clientMbps=%g sinkMbps=%g durS=%g", err, s.Mbps, sinkMbps, durS)
	}
	if s.MeasuredBytes != edgeBytes {
		t.Fatalf("client MeasuredBytes=%d != edge ingress=%d", s.MeasuredBytes, edgeBytes)
	}
	if sinkBytes <= 0 || sinkBytes >= edgeBytes {
		t.Fatalf("sink bytes must be positive and strictly smaller than edge ingress: sink=%d edge=%d", sinkBytes, edgeBytes)
	}
	edgeMbps := float64(edgeBytes) * 8 / (durS * 1e6)
	if math.Abs(s.Mbps-edgeMbps) > 1e-9 || s.Mbps <= sinkMbps {
		t.Fatalf("reported %g Mbps, edge %g Mbps, downstream %g Mbps", s.Mbps, edgeMbps, sinkMbps)
	}
}
