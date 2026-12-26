//go:build measurement

package app

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// labMeasure runs the unmodified c01134b runTest loop with the real download/upload
// worker and captures the shared recorder to report baseline's own result alongside
// the window [begin, end) matching summarize's numerator/denominator. Client-side
// rate limiting stays off; p.rate is emulated by the lab server/network, never by
// Speedflare's limiter.
func labMeasure(c *http.Client, p labCase) (speed float64, usedMB float64, begin, end time.Time, quality string, err error) {
	worker := downloadWorker
	name := "Download:"
	if p.up {
		worker = uploadWorker
		name = "Upload:"
	}

	workers := p.workers
	if workers < 1 {
		workers = 1
	}

	var (
		mu  sync.Mutex
		rec *throughputRecorder
	)
	wrapped := func(ctx context.Context, r *throughputRecorder, client *http.Client, continuous bool, limiter *bandwidthLimiter) {
		mu.Lock()
		if rec == nil {
			rec = r
		}
		mu.Unlock()
		worker(ctx, r, client, continuous, limiter)
	}

	res := runTest(name, wrapped, c, workers > 1, workers, true, false, 0)
	finished := time.Now()

	mu.Lock()
	r := rec
	mu.Unlock()
	if r == nil {
		return res.Mbps, res.DataMB, time.Time{}, time.Time{}, "error", fmt.Errorf("baseline runTest did not invoke workers")
	}

	speed = res.Mbps
	usedMB = res.DataMB
	md := r.measuredDuration(finished)
	quality = "ok"
	// summarize() divides measuredBytes by measuredDuration only when md >= 500ms
	// and measuredBytes > 0; otherwise it divides totalBytes by activeDuration.
	fallback := r.measuredBytes.Load() <= 0 || md < 500*time.Millisecond

	if fb := r.firstByteNs.Load(); fb >= 0 {
		if fallback {
			// Approximation: summarize() fell back to totalBytes/activeDuration(now),
			// spanning [firstByte, now). finished is captured right after runTest
			// returns and is the closest observable timestamp to summarize's own
			// time.Now(), so reference bytes integrate over [firstByte, finished).
			quality = "fallback"
			begin = r.start.Add(time.Duration(fb))
			end = finished
		} else {
			begin = r.start.Add(time.Duration(fb) + r.warmup)
			end = begin.Add(md)
		}
	} else {
		begin = r.start
		end = r.start
		quality = "no-window"
	}

	return speed, usedMB, begin, end, quality, nil
}
