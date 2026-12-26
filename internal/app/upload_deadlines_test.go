//go:build go1.25

package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Run the actual 30-second budget on a virtual clock. Read the whole body
// before withholding a response: a successful local write is not a sample.
func TestUploadWorkerDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stallAfter time.Duration
		all        bool
		wantPhase  string
	}{
		{"one slow probe", time.Second, false, "warm-up"},
		{"one missing final response", 10 * time.Second, false, "final responses"},
		{"all probes stall", 0, true, "warm-up"},
		{"all final responses stall", 10 * time.Second, true, "final responses"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var blocked atomic.Bool
				var canceled atomic.Int32
				var mu sync.Mutex
				type response struct {
					at time.Time
					n  int64
				}
				var responses []response
				c := &http.Client{Transport: workerRT(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					if err := workersTestConsumeBody(r); err != nil {
						return nil, err
					}
					workersTestWrote(r)
					if time.Since(start) >= tc.stallAfter && (tc.all || blocked.CompareAndSwap(false, true)) {
						<-r.Context().Done()
						canceled.Add(1)
						return nil, r.Context().Err()
					}
					// The small probes take 100/200 ms. Larger POSTs take 1.14s,
					// so a final request starts just before the 8s window ends.
					delay := time.Duration(r.ContentLength) * 100 * time.Millisecond / 128
					if r.ContentLength >= 512 {
						delay = 1140 * time.Millisecond
					}
					select {
					case <-time.After(delay):
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					mu.Lock()
					responses = append(responses, response{time.Now(), r.ContentLength})
					mu.Unlock()
					return workersTestOKResp(r), nil
				})}
				o := RunOptions{Workers: 40, Mode: TestModeUploadOnly, JSONOutput: true}
				_, up, err := runTransfers(context.Background(), c, o, false, true)
				if time.Since(start) > speedTestHardTimeout {
					t.Fatalf("exceeded finite budget: %s", time.Since(start))
				}
				if tc.all {
					if err == nil || !strings.Contains(err.Error(), tc.wantPhase) || up.Mbps != 0 || canceled.Load() != 40 {
						t.Fatalf("all stalled: err=%v canceled=%d result=%+v", err, canceled.Load(), up)
					}
					return
				}
				if err != nil || up.Quality != "partial" || up.Failures != 1 || canceled.Load() != 1 || !strings.Contains(strings.Join(up.Warnings, " "), tc.wantPhase) {
					t.Fatalf("partial run: err=%v canceled=%d result=%+v", err, canceled.Load(), up)
				}
				var bytes int64
				for _, resp := range responses {
					if resp.at.After(up.Start) && !resp.at.After(up.End) {
						bytes += resp.n
					}
				}
				elapsed := up.End.Sub(up.Start)
				if elapsed < speedTestMeasure || up.MeasuredBytes != bytes || bytes <= 0 || up.Mbps != float64(bytes)*8/(elapsed.Seconds()*1e6) {
					t.Fatalf("expected %d confirmed bytes over %s, got %+v", bytes, elapsed, up)
				}
			})
		})
	}
}

func TestUploadSlowTailAndCallerDeadline(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			ctx := context.Background()
			if interrupt {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 12*time.Second)
				defer cancel()
			}
			c := &http.Client{Transport: workerRT(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				if err := workersTestConsumeBody(r); err != nil {
					return nil, err
				}
				workersTestWrote(r)
				delay := time.Second
				if time.Since(start) >= 9*time.Second {
					delay = 5 * time.Second
				}
				select {
				case <-time.After(delay):
					return workersTestOKResp(r), nil
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			})}
			o := RunOptions{Mode: TestModeUploadOnly, SingleConnection: true, UploadLimitMbps: 0.008, JSONOutput: true}
			_, up, err := runTransfers(ctx, c, o, false, true)
			if interrupt {
				if !errors.Is(err, context.DeadlineExceeded) || up.Mbps != 0 || time.Since(start) != 12*time.Second {
					t.Fatalf("caller deadline: elapsed=%v err=%v result=%+v", time.Since(start), err, up)
				}
			} else if err != nil || up.Failures != 0 || up.End.Sub(up.Start) <= speedTestMeasure+2*time.Second || up.MeasuredBytes == 0 {
				t.Fatalf("slow completed POST discarded: err=%v result=%+v", err, up)
			}
		})
	}
}
