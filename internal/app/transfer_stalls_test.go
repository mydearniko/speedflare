//go:build go1.25

package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

func downloadResponse(r *http.Request, read readFunc) *http.Response {
	resp := workersTestOKResp(r)
	resp.Body, resp.ContentLength = io.NopCloser(read), downloadRequestBytes
	return resp
}

func pacedDownload(r *http.Request) *http.Response {
	return downloadResponse(r, func(p []byte) (int, error) {
		select {
		case <-time.After(100 * time.Millisecond):
			return min(1024, len(p)), nil
		case <-r.Context().Done():
			return 0, r.Context().Err()
		}
	})
}

func TestDownloadStalledWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gets, canceled atomic.Int32
		c := &http.Client{Transport: workerRT(func(r *http.Request) (*http.Response, error) {
			switch gets.Add(1) {
			case 1: // no headers at all
				<-r.Context().Done()
				canceled.Add(1)
				return nil, r.Context().Err()
			case 2: // a byte during warm-up, then no progress
				first := true
				return downloadResponse(r, func([]byte) (int, error) {
					if first {
						first = false
						return 1, nil
					}
					<-r.Context().Done()
					canceled.Add(1)
					return 0, r.Context().Err()
				}), nil
			case 3:
				return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
			}
			return pacedDownload(r), nil
		})}
		o := RunOptions{Mode: TestModeDownloadOnly, Workers: 40, JSONOutput: true}
		d, _, err := runTransfers(t.Context(), c, o, true, false)
		warn := strings.Join(d.Warnings, " ")
		if err != nil || d.Mbps <= 0 || d.Quality != "partial" || d.Failures != 3 || canceled.Load() != 2 || !strings.Contains(warn, "503") || !strings.Contains(warn, "2 download worker(s) stalled") {
			t.Fatalf("canceled=%d download=%+v err=%v", canceled.Load(), d, err)
		}
	})
}

func TestDownloadLimitLateConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var first atomic.Bool
		c := &http.Client{Transport: workerRT(func(r *http.Request) (*http.Response, error) {
			if !first.CompareAndSwap(false, true) {
				time.Sleep(3 * time.Second) // most sockets arrive after the gate
			}
			return downloadResponse(r, func(p []byte) (int, error) { return len(p), nil }), nil
		})}
		o := RunOptions{Mode: TestModeDownloadOnly, Workers: MaxWorkers, DownloadLimitMbps: 0.008, JSONOutput: true}
		d, _, err := runTransfers(t.Context(), c, o, true, false)
		// 1,000 B/s. The read-ahead on 255 late sockets alone is 3,825 B;
		// it is data used but not yet released by the aggregate limiter.
		if err != nil || d.Quality != "limited" || d.MeasuredBytes < 7950 || d.MeasuredBytes > 8050 || d.DataMB < 0.013 {
			t.Fatalf("late sockets bypassed the cap or lost usage: %+v err=%v", d, err)
		}
	})
}

func TestContinuousDuplexRecoversStuckPeers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var gets, posts, canceled atomic.Int32
		c := &http.Client{Transport: workerRT(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/__down":
				if gets.Add(1) > 1 {
					return pacedDownload(r), nil
				}
			case "/__up":
				defer r.Body.Close()
				if err := workersTestConsumeBody(r); err != nil {
					return nil, err
				}
				workersTestWrote(r)
				if posts.Add(1) > 1 {
					return workersTestOKResp(r), nil
				}
			default:
				return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
			}
			<-r.Context().Done()
			canceled.Add(1)
			return nil, r.Context().Err()
		})}
		o := RunOptions{Mode: TestModeBidirectional, Workers: 2, UploadLimitMbps: 0.08, JSONOutput: true, Continuous: true}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(28*time.Second, cancel)
		d, u, err := runTransfers(ctx, c, o, true, true)
		if err != nil || d.Mbps <= 0 || u.Mbps <= 0 || d.Quality != "interrupted" || u.Quality != "interrupted" || !d.Start.Equal(u.Start) || !d.End.Equal(u.End) {
			t.Fatalf("lost shared window: down=%+v up=%+v err=%v", d, u, err)
		}
		if canceled.Load() != 2 || gets.Load() != 3 || d.Retries != 1 || d.Failures != 0 || u.Failures != 1 || !strings.Contains(strings.Join(u.Warnings, " "), "warm-up") {
			t.Fatalf("stalled streams: canceled=%d gets=%d down=%+v up=%+v", canceled.Load(), gets.Load(), d, u)
		}
		if d.LoadedLatency != nil || !strings.Contains(strings.Join(d.Warnings, " "), "loaded latency unavailable") {
			t.Fatalf("missing probes were not disclosed: %+v", d)
		}
	})
}

func TestContinuousNoProgress(t *testing.T) {
	for _, up := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			c := &http.Client{Transport: workerRT(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					defer r.Body.Close()
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			start := time.Now()
			o := RunOptions{Workers: 40, Continuous: true, JSONOutput: true}
			d, u, err := runTransfers(t.Context(), c, o, !up, up)
			if err == nil || !strings.Contains(err.Error(), "stalled") || d.Mbps != 0 || u.Mbps != 0 || time.Since(start) != continuousWatchdog {
				t.Fatalf("upload=%t elapsed=%v d=%+v u=%+v err=%v", up, time.Since(start), d, u, err)
			}
		})
	}
}

func TestLatencyStallBudget(t *testing.T) {
	for _, firstOK := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			attempts := 0
			c := &http.Client{Transport: workerRT(func(r *http.Request) (*http.Response, error) {
				attempts++
				if firstOK && attempts == 1 {
					latencyTraceHooks(r)
					return latencyResp(200, "text/plain", strings.NewReader("ok")), nil
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			s, err := measureLatency(t.Context(), c, 1000)
			if s.Failed != 2 || time.Since(start) > 31*time.Second || (firstOK && (err != nil || s.Samples != 1 || s.Value != 1)) || (!firstOK && !errors.Is(err, context.DeadlineExceeded)) {
				t.Fatalf("firstOK=%t elapsed=%v stats=%+v err=%v", firstOK, time.Since(start), s, err)
			}
		})
	}
}

func TestLateDownloadReadiness(t *testing.T) {
	for _, duplex := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			c := &http.Client{Transport: workerRT(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					time.Sleep(20 * time.Second)
					return pacedDownload(r), nil
				}
				defer r.Body.Close()
				if err := workersTestConsumeBody(r); err != nil {
					return nil, err
				}
				workersTestWrote(r)
				return workersTestOKResp(r), nil
			})}
			o := RunOptions{SingleConnection: true, UploadLimitMbps: 0.008, JSONOutput: true}
			d, u, err := runTransfers(t.Context(), c, o, true, duplex)
			if duplex {
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "download warm-up") || time.Since(start) > 21*time.Second || u.Mbps != 0 {
					t.Fatalf("late download blamed on upload: %v after %v up=%+v", err, time.Since(start), u)
				}
			} else if err != nil || d.Mbps <= 0 || d.End.Sub(d.Start) != speedTestMeasure || time.Since(start) > speedTestHardTimeout {
				t.Fatalf("slow, valid download rejected: %v down=%+v", err, d)
			}
		})
	}
}

func TestOversizedChunkedDownload(t *testing.T) {
	// Simulate an unknown-length response without allocating its payload.
	c := &http.Client{Transport: workerRT(func(r *http.Request) (*http.Response, error) {
		resp := downloadResponse(r, func(p []byte) (int, error) { return len(p), nil })
		resp.ContentLength = -1
		resp.Body = io.NopCloser(io.LimitReader(resp.Body, downloadRequestBytes+1))
		return resp, nil
	})}
	m := newMeter(1, 0)
	err := new(downloadStream).run(t.Context(), c, m, false)
	if err == nil || !strings.Contains(err.Error(), "exceeds") || m.total.Load() > downloadRequestBytes {
		t.Fatalf("excess body counted: %d bytes, err=%v", m.total.Load(), err)
	}
}
