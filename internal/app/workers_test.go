package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type workerRT func(*http.Request) (*http.Response, error)

func (f workerRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func workersTestMeter() *meter {
	m := newMeter(1, 0)
	m.upload = true
	m.begin(time.Now())
	return m
}

func workersTestWrote(req *http.Request) {
	if t := httptrace.ContextClientTrace(req.Context()); t != nil && t.WroteRequest != nil {
		t.WroteRequest(httptrace.WroteRequestInfo{})
	}
}

func workersTestFirstByte(req *http.Request) {
	if t := httptrace.ContextClientTrace(req.Context()); t != nil && t.GotFirstResponseByte != nil {
		t.GotFirstResponseByte()
	}
}

func workersTestOKResp(req *http.Request) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/octet-stream"}},
		Body: io.NopCloser(strings.NewReader("")), ContentLength: 0, Request: req}
}

func workersTestConsumeBody(r *http.Request) error {
	n, err := io.Copy(io.Discard, r.Body)
	if err != nil {
		return err
	}
	if n != r.ContentLength || r.ContentLength <= 0 || r.URL.Query().Get("bytes") != strconv.FormatInt(n, 10) {
		return errors.New("body size or bytes parameter mismatch")
	}
	return nil
}

type workersTestCountBody struct {
	r io.Reader
	n int
}

func (b *workersTestCountBody) Read(p []byte) (int, error) { b.n++; return b.r.Read(p) }
func (b *workersTestCountBody) Close() error               { return nil }

func TestWorkerUploadStreamSizesAndCancel(t *testing.T) {
	m := workersTestMeter()
	s := newUploadStream(context.Background(), m, 40*1024)
	buf := make([]byte, 32*1024)
	if n, err := s.Read(buf); n != 32*1024 || err != nil {
		t.Fatalf("first read: n=%d err=%v", n, err)
	}
	if n, err := s.Read(buf); n != 8*1024 || err != nil {
		t.Fatalf("second read: n=%d err=%v", n, err)
	}
	if n, err := s.Read(buf); n != 0 || !errors.Is(err, io.EOF) || m.total.Load() != 40*1024 {
		t.Fatalf("eof read: n=%d err=%v total=%d", n, err, m.total.Load())
	}
	if n, err := newUploadStream(context.Background(), m, 0).Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("zero size: n=%d err=%v", n, err)
	}
	lim := newMeter(1, 0.008)
	// Hold the limiter token so Read blocks inside limiter.wait until ctx expires.
	lim.limiter.token <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	if n, err := newUploadStream(ctx, lim, 32*1024).Read(buf); n != 0 || !errors.Is(err, context.DeadlineExceeded) || lim.total.Load() != 0 {
		t.Fatalf("canceled limit wait: n=%d err=%v total=%d", n, err, lim.total.Load())
	}
	<-lim.limiter.token
	cancel()
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if n, err := newUploadStream(cctx, m, 1024).Read(buf); n != 0 || !errors.Is(err, context.Canceled) || m.total.Load() != 40*1024 {
		t.Fatalf("pre-canceled ctx: n=%d err=%v total=%d", n, err, m.total.Load())
	}
}

func TestWorkerUploadRetriesStatusesAndEarly200(t *testing.T) {
	const size = int64(32 * 1024)
	statusRT := func(code int, h http.Header) workerRT {
		return func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader("")), ContentLength: 0}, nil
		}
	}
	cases := []struct {
		name      string
		rt        workerRT
		wantCalls int32
		wantSub   string
	}{
		{"503 continuous Retry-After 0 speedy", statusRT(503, http.Header{"Retry-After": {"0"}}), workerMaxRetries + 1, "503"},
		{"429 retry-after too long", statusRT(429, http.Header{"Retry-After": {"3600"}}), 1, "429"},
		{"429 retry-after overflows duration seconds", statusRT(429, http.Header{"Retry-After": {"9223372037"}}), 1, "429"},
		{"429 retry-after max int64 seconds", statusRT(429, http.Header{"Retry-After": {"9223372036854775807"}}), 1, "429"},
		{"400 never retried", statusRT(400, make(http.Header)), 1, "400"},
		{"early 200 without wrote rejected", func(r *http.Request) (*http.Response, error) {
			return workersTestOKResp(r), nil
		}, 1, "before full request write"},
		{"first byte before wrote then wrote before status rejected", func(r *http.Request) (*http.Response, error) {
			workersTestFirstByte(r)
			if err := workersTestConsumeBody(r); err != nil {
				t.Error(err)
			}
			workersTestWrote(r)
			return workersTestOKResp(r), nil
		}, 1, "before full request write"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			rt := workerRT(func(r *http.Request) (*http.Response, error) { calls.Add(1); return tc.rt(r) })
			m := workersTestMeter()
			start := time.Now()
			err := uploadWorker(context.Background(), &http.Client{Transport: rt}, m, uploadPlan{size: size}, time.Time{}, true)
			elapsed := time.Since(start)
			if err == nil || (tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub)) {
				t.Fatalf("err=%v, want err containing %q", err, tc.wantSub)
			}
			if calls.Load() != tc.wantCalls || m.confirmed.Load() != 0 {
				t.Fatalf("calls=%d want=%d confirmed=%d", calls.Load(), tc.wantCalls, m.confirmed.Load())
			}
			if tc.name == "503 continuous Retry-After 0 speedy" && elapsed >= time.Second {
				t.Fatalf("Retry-After: 0 retry too slow: %v", elapsed)
			}
		})
	}

	t.Run("wrote without complete body offered rejected", func(t *testing.T) {
		rt := workerRT(func(r *http.Request) (*http.Response, error) {
			workersTestWrote(r)
			return workersTestOKResp(r), nil
		})
		m := workersTestMeter()
		res := doUpload(context.Background(), &http.Client{Transport: rt}, m, size)
		if res.err == nil || !strings.Contains(res.err.Error(), "before full request write") || res.retryable || m.confirmed.Load() != 0 {
			t.Fatalf("incomplete offered stream accepted or retryable: err=%v confirmed=%d", res.err, m.confirmed.Load())
		}
	})

	t.Run("complete body first byte then wrote accepts", func(t *testing.T) {
		rt := workerRT(func(r *http.Request) (*http.Response, error) {
			if err := workersTestConsumeBody(r); err != nil {
				return nil, err
			}
			workersTestFirstByte(r)
			workersTestWrote(r)
			return workersTestOKResp(r), nil
		})
		m := workersTestMeter()
		res := doUpload(context.Background(), &http.Client{Transport: rt}, m, size)
		if res.err != nil || m.confirmed.Load() != size || m.total.Load() != size || res.elapsed <= 0 {
			t.Fatalf("complete body before first byte rejected: err=%v confirmed=%d offered=%d elapsed=%v", res.err, m.confirmed.Load(), m.total.Load(), res.elapsed)
		}
	})

	t.Run("first byte before body consumed rejects with wrote", func(t *testing.T) {
		rt := workerRT(func(r *http.Request) (*http.Response, error) {
			workersTestFirstByte(r)
			if err := workersTestConsumeBody(r); err != nil {
				return nil, err
			}
			workersTestWrote(r)
			return workersTestOKResp(r), nil
		})
		m := workersTestMeter()
		res := doUpload(context.Background(), &http.Client{Transport: rt}, m, size)
		if res.err == nil || !strings.Contains(res.err.Error(), "before full request write") || res.retryable || m.confirmed.Load() != 0 {
			t.Fatalf("early first byte accepted or retryable: err=%v retryable=%v confirmed=%d", res.err, res.retryable, m.confirmed.Load())
		}
	})

	t.Run("complete body first byte without wrote rejects", func(t *testing.T) {
		rt := workerRT(func(r *http.Request) (*http.Response, error) {
			if err := workersTestConsumeBody(r); err != nil {
				return nil, err
			}
			workersTestFirstByte(r)
			return workersTestOKResp(r), nil
		})
		m := workersTestMeter()
		res := doUpload(context.Background(), &http.Client{Transport: rt}, m, size)
		if res.err == nil || !strings.Contains(res.err.Error(), "before full request write") || res.retryable || m.confirmed.Load() != 0 {
			t.Fatalf("missing wrote accepted or retryable: err=%v retryable=%v confirmed=%d", res.err, res.retryable, m.confirmed.Load())
		}
	})

	t.Run("non-200 body is not drained", func(t *testing.T) {
		b := &workersTestCountBody{r: strings.NewReader(strings.Repeat("x", 128*1024))}
		rt := workerRT(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 503, Header: make(http.Header), Body: b, ContentLength: 128 * 1024}, nil
		})
		res := doUpload(context.Background(), &http.Client{Transport: rt}, workersTestMeter(), size)
		if res.err == nil || b.n != 0 {
			t.Fatalf("non-200 body drained or accepted: err=%v reads=%d", res.err, b.n)
		}
	})

	t.Run("real 200ms backoff on non-Retry-After continuous retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var calls atomic.Int32
		rt := workerRT(func(r *http.Request) (*http.Response, error) {
			c := calls.Add(1)
			if c == 2 {
				cancel()
			}
			return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		m := workersTestMeter()
		start := time.Now()
		err := uploadWorker(ctx, &http.Client{Transport: rt}, m, uploadPlan{size: size}, time.Time{}, true)
		if !errors.Is(err, context.Canceled) || calls.Load() != 2 || time.Since(start) < 200*time.Millisecond {
			t.Fatalf("backoff err=%v calls=%d elapsed=%v, want context.Canceled after >=200ms and 2 calls", err, calls.Load(), time.Since(start))
		}
	})

	t.Run("doUpload no internal retry then complete body success", func(t *testing.T) {
		var calls atomic.Int32
		rt := workerRT(func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return nil, io.ErrUnexpectedEOF
			}
			if err := workersTestConsumeBody(r); err != nil {
				return nil, err
			}
			workersTestWrote(r)
			return workersTestOKResp(r), nil
		})
		m := workersTestMeter()
		c := &http.Client{Transport: rt}
		if res := doUpload(context.Background(), c, m, size); res.err == nil || m.confirmed.Load() != 0 || calls.Load() != 1 {
			t.Fatalf("first doUpload must reject once without retry: err=%v confirmed=%d calls=%d", res.err, m.confirmed.Load(), calls.Load())
		}
		res := doUpload(context.Background(), c, m, size)
		if res.err != nil || m.confirmed.Load() != size || m.total.Load() != size || res.elapsed <= 0 || calls.Load() != 2 {
			t.Fatalf("second doUpload failed: err=%v confirmed=%d offered=%d elapsed=%v calls=%d", res.err, m.confirmed.Load(), m.total.Load(), res.elapsed, calls.Load())
		}
	})

	t.Run("200 validation html too large and drain", func(t *testing.T) {
		bigOK := strings.Repeat("x", uploadDrainMax)
		bigBad := strings.Repeat("x", uploadDrainMax+1)
		html := "<html><body>captive portal</body></html>"
		cases := []struct {
			name      string
			resp      *http.Response
			wantErr   bool
			wantRetry bool
		}{
			{"html rejected non-retryable", &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/html; charset=utf-8"}}, Body: io.NopCloser(strings.NewReader(html)), ContentLength: int64(len(html))}, true, false},
			{"exact 64KiB drain allowed", &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/octet-stream"}}, Body: io.NopCloser(strings.NewReader(bigOK)), ContentLength: int64(len(bigOK))}, false, false},
			{"over 64KiB rejected non-retryable", &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/octet-stream"}}, Body: io.NopCloser(strings.NewReader(bigBad)), ContentLength: int64(len(bigBad))}, true, false},
			{"short body vs ContentLength retryable", &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/octet-stream"}}, Body: io.NopCloser(strings.NewReader("short")), ContentLength: 100}, true, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tc.resp.Request = nil
				rt := workerRT(func(r *http.Request) (*http.Response, error) {
					if err := workersTestConsumeBody(r); err != nil {
						return nil, err
					}
					workersTestWrote(r)
					resp := *tc.resp
					resp.Request = r
					return &resp, nil
				})
				m := workersTestMeter()
				res := doUpload(context.Background(), &http.Client{Transport: rt}, m, size)
				if (res.err != nil) != tc.wantErr || res.retryable != tc.wantRetry {
					t.Fatalf("err=%v retryable=%v, want err=%v retryable=%v", res.err, res.retryable, tc.wantErr, tc.wantRetry)
				}
				wantConfirmed := int64(0)
				if !tc.wantErr {
					wantConfirmed = size
				}
				if m.confirmed.Load() != wantConfirmed {
					t.Fatalf("confirmed=%d want=%d", m.confirmed.Load(), wantConfirmed)
				}
			})
		}
		var htmlCalls atomic.Int32
		htmlRT := workerRT(func(r *http.Request) (*http.Response, error) {
			htmlCalls.Add(1)
			_ = workersTestConsumeBody(r)
			workersTestWrote(r)
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/html"}}, Body: io.NopCloser(strings.NewReader(html)), ContentLength: int64(len(html))}, nil
		})
		if err := uploadWorker(context.Background(), &http.Client{Transport: htmlRT}, workersTestMeter(), uploadPlan{size: size}, time.Time{}, true); err == nil || htmlCalls.Load() != 1 {
			t.Fatalf("continuous HTML 200 must fail without retry: err=%v calls=%d", err, htmlCalls.Load())
		}
	})

	if err := uploadWorker(context.Background(), &http.Client{}, workersTestMeter(), uploadPlan{size: size}, time.Now().Add(-time.Second), false); err != nil {
		t.Fatalf("past stop should return nil, got %v", err)
	}
	if err := uploadWorker(context.Background(), &http.Client{}, workersTestMeter(), uploadPlan{size: 0}, time.Time{}, false); err == nil {
		t.Fatal("zero size upload must fail")
	}
}

func TestUploadRejectedResponsesNeverConfirmBytes(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		body := &workersTestCountBody{r: strings.NewReader("")}
		c := &http.Client{Transport: workerRT(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			if err := workersTestConsumeBody(r); err != nil {
				return nil, err
			}
			workersTestWrote(r)
			resp := workersTestOKResp(r)
			resp.Body = body
			if oversized {
				resp.ContentLength = uploadDrainMax + 1
			} else {
				cancel() // 200 racing request cancellation
			}
			return resp, nil
		})}
		m := workersTestMeter()
		res := doUpload(ctx, c, m, 128)
		cancel()
		if res.err == nil || m.confirmed.Load() != 0 || oversized && body.n != 0 || !oversized && !errors.Is(res.err, context.Canceled) {
			t.Fatalf("oversized=%v read=%d confirmed=%d err=%v", oversized, body.n, m.confirmed.Load(), res.err)
		}
	}
}

func TestWorkerUploadTimeoutAndRealHTTP(t *testing.T) {
	for _, continuous := range []bool{false, true} {
		var active atomic.Int32
		rt := workerRT(func(r *http.Request) (*http.Response, error) {
			active.Add(1)
			defer active.Add(-1)
			<-r.Context().Done()
			r.Body.Close()
			return nil, r.Context().Err()
		})
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		start := time.Now()
		err := uploadWorker(ctx, &http.Client{Transport: rt}, workersTestMeter(), uploadPlan{size: 1 << 20}, time.Time{}, continuous)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second || active.Load() != 0 {
			t.Fatalf("parent timeout continuous=%v: err=%v elapsed=%v active=%d, want context deadline error", continuous, err, time.Since(start), active.Load())
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status" {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		n, _ := io.Copy(io.Discard, r.Body)
		if n != r.ContentLength || r.ContentLength <= 0 {
			http.Error(w, "short", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer srv.Client().CloseIdleConnections()
	u, _ := url.Parse(srv.URL)
	transport := srv.Client().Transport
	rewrite := func(path string) workerRT {
		return func(r *http.Request) (*http.Response, error) {
			r2 := r.Clone(r.Context())
			r2.URL.Path, r2.URL.Scheme, r2.URL.Host = path, u.Scheme, u.Host
			return transport.RoundTrip(r2)
		}
	}
	c := &http.Client{Transport: rewrite("/__up")}
	m := workersTestMeter()
	const sz = int64(256 * 1024)
	if res := doUpload(context.Background(), c, m, sz); res.err != nil || m.confirmed.Load() != sz || m.total.Load() != sz {
		t.Fatalf("real http upload failed: confirmed=%d offered=%d err=%v", m.confirmed.Load(), m.total.Load(), res.err)
	}
	m2 := workersTestMeter()
	err := uploadWorker(context.Background(), &http.Client{Transport: rewrite("/status")}, m2, uploadPlan{size: sz}, time.Time{}, false)
	if err == nil || !strings.Contains(err.Error(), "503") || m2.confirmed.Load() != 0 {
		t.Fatalf("expected 503 failure, err=%v confirmed=%d", err, m2.confirmed.Load())
	}
}

type workersTestBody struct {
	cancel context.CancelFunc
	sent   bool
}

func (b *workersTestBody) Read(p []byte) (int, error) {
	if b.sent {
		b.cancel()
		return 0, context.Canceled
	}
	b.sent = true
	return len(p), nil
}
func (b *workersTestBody) Close() error { return nil }

func TestWorkerDownloadStatusesShortAndCancel(t *testing.T) {
	respRT := func(code int, h http.Header, body string, cl int64) workerRT {
		return func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: h, ContentLength: cl, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
	}
	cases := []struct {
		name       string
		continuous bool
		ctxTimeout time.Duration
		rt         workerRT
		wantCalls  int32
		wantCtxErr bool
	}{
		{"200 html rejected", true, 0, respRT(200, http.Header{"Content-Type": {"text/html"}}, "<html>", downloadRequestBytes), 1, false},
		{"gzip rejected", true, 0, respRT(200, http.Header{"Content-Encoding": {"gzip"}, "Content-Type": {"application/octet-stream"}}, "x", downloadRequestBytes), 1, false},
		{"known bad ContentLength retries bounded with real backoff", true, 0, respRT(200, http.Header{"Content-Type": {"application/octet-stream"}}, "0123456789", 10), workerMaxRetries + 1, false},
		{"truncated unknown length retries then parent timeout", true, 350 * time.Millisecond, respRT(200, http.Header{"Content-Type": {"application/octet-stream"}}, "0123456789", -1), 2, true},
		{"503 bounded speedy Retry-After 0", true, 0, respRT(503, http.Header{"Retry-After": {"0"}}, "", 0), workerMaxRetries + 1, false},
		{"503 finite no retry", false, 0, respRT(503, make(http.Header), "", 0), 1, false},
		{"302 redirect rejected", true, 0, respRT(302, make(http.Header), "", 0), 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cancel := context.CancelFunc(func() {})
			if tc.ctxTimeout > 0 {
				ctx, cancel = context.WithTimeout(ctx, tc.ctxTimeout)
			}
			defer cancel()
			var calls atomic.Int32
			rt := workerRT(func(r *http.Request) (*http.Response, error) { calls.Add(1); return tc.rt(r) })
			m := newMeter(1, 0)
			start := time.Now()
			err := new(downloadStream).run(ctx, &http.Client{Transport: rt}, m, tc.continuous)
			elapsed := time.Since(start)
			if err == nil || calls.Load() != tc.wantCalls {
				t.Fatalf("err=%v calls=%d, want err and calls=%d", err, calls.Load(), tc.wantCalls)
			}
			if tc.wantCtxErr {
				if !errors.Is(err, context.DeadlineExceeded) || m.total.Load() == 0 || elapsed < 200*time.Millisecond {
					t.Fatalf("expected context deadline after real 200ms retry backoff, err=%v total=%d elapsed=%v", err, m.total.Load(), elapsed)
				}
			}
			if tc.name == "known bad ContentLength retries bounded with real backoff" {
				if elapsed < 1400*time.Millisecond {
					t.Fatalf("expected real 200ms base exponential backoff (>=1.4s for 3 retries), got %v", elapsed)
				}
			}
			if (tc.name == "200 html rejected" || tc.name == "gzip rejected") && m.total.Load() != 0 {
				t.Fatalf("rejected body counted: %d", m.total.Load())
			}
		})
	}
	m := newMeter(1, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := &workersTestBody{cancel: cancel}
	rt := workerRT(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/octet-stream"}}, ContentLength: -1, Body: body}, nil
	})
	if err := new(downloadStream).run(ctx, &http.Client{Transport: rt}, m, true); !errors.Is(err, context.Canceled) || m.total.Load() == 0 {
		t.Fatalf("expected cancellation after bytes, err=%v total=%d", err, m.total.Load())
	}
	select {
	case <-m.first:
	default:
		t.Fatal("m.first not closed after received bytes")
	}
}

func TestWorkerAdaptWarmSizeAndInitialSize(t *testing.T) {
	// Exact uncapped cases: target=max(1s,4*overhead), xfer=max(dur-overhead,5ms).
	if next := adaptWarmSize(4096, time.Second, 500*time.Millisecond); next != 16384 {
		t.Fatalf("4*overhead target: got %d want 16384", next)
	}
	if next := adaptWarmSize(4096, 600*time.Millisecond, 100*time.Millisecond); next != 8192 {
		t.Fatalf("1s min target with overhead subtracted: got %d want 8192", next)
	}
	// High RTT with large setup overhead must not stay trapped at current size.
	if next := adaptWarmSize(4096, 1200*time.Millisecond, time.Second); next <= 4096 || next > 8*4096 {
		t.Fatalf("high RTT size out of growth bounds: %d", next)
	}
	// dur == overhead must use the 5ms transfer floor and never divide by zero or exceed 8x.
	if next := adaptWarmSize(4096, 50*time.Millisecond, 50*time.Millisecond); next != 8*4096 {
		t.Fatalf("zero xfer floor cap: got %d want %d", next, int64(8*4096))
	}
	if next := adaptWarmSize(warmProbeMin, 10*time.Second, 0); next != warmProbeMin {
		t.Fatalf("slow link below floor: got %d want %d", next, int64(warmProbeMin))
	}
	for _, cur := range []int64{20 << 20, warmMaxPayload, 2 * warmMaxPayload} {
		if next := adaptWarmSize(cur, 10*time.Millisecond, 0); next > warmMaxPayload || next < warmProbeMin {
			t.Fatalf("max payload cap exceeded: cur=%d next=%d", cur, next)
		}
	}
	if next := adaptWarmSize(20<<20, 10*time.Millisecond, 0); next != warmMaxPayload {
		t.Fatalf("8x growth must still cap at 32MiB: got %d want %d", next, int64(warmMaxPayload))
	}

	if s := initialWarmSize(newMeter(1, 0)); s != 4096 {
		t.Fatalf("1 worker unlimited initial size: got %d want 4096", s)
	}
	if s := initialWarmSize(newMeter(4, 0)); s != 1024 {
		t.Fatalf("4 workers unlimited initial size: got %d want 1024", s)
	}
	if s := initialWarmSize(newMeter(64, 0)); s != warmProbeMin {
		t.Fatalf("64 workers initial size floor: got %d want %d", s, int64(warmProbeMin))
	}
	// 0.008 Mbps = 1000 B/s total: 2 workers -> 500 B/s each -> 100ms share = 50 bytes (< warmProbeMin).
	if s := initialWarmSize(newMeter(2, 0.008)); s != 50 {
		t.Fatalf("100ms user share cap: got %d want 50", s)
	}
	// 1 B/s -> 100ms share is 0.1 bytes -> clamped to minimum 1 byte.
	if s := initialWarmSize(newMeter(1, 0.000008)); s != 1 {
		t.Fatalf("minimum 1 byte share floor: got %d want 1", s)
	}
}

func TestWorkerWarmRequestCompleteAndBytesParam(t *testing.T) {
	const size = int64(4096)
	var count int
	rt := workerRT(func(r *http.Request) (*http.Response, error) {
		count++
		if r.Method != http.MethodPost || r.GetBody != nil {
			t.Errorf("unexpected method/GetBody: %s %v", r.Method, r.GetBody != nil)
		}
		if err := workersTestConsumeBody(r); err != nil {
			t.Errorf("request not complete or bad bytes param: %v", err)
		}
		workersTestWrote(r)
		return workersTestOKResp(r), nil
	})
	m := workersTestMeter()
	res := doUpload(context.Background(), &http.Client{Transport: rt}, m, size)
	if res.err != nil || res.elapsed <= 0 || count != 1 || m.confirmed.Load() != size || m.total.Load() != size {
		t.Fatalf("complete warm-sized POST: err=%v elapsed=%v count=%d confirmed=%d offered=%d",
			res.err, res.elapsed, count, m.confirmed.Load(), m.total.Load())
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if plan, err := warmUpload(ctx, &http.Client{Transport: rt}, workersTestMeter(), false); !errors.Is(err, context.Canceled) || plan != (uploadPlan{}) || count != 1 {
		t.Fatalf("pre-canceled warmUpload: plan=%+v err=%v count=%d", plan, err, count)
	}

	badRT := workerRT(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), ContentLength: 0}, nil
	})
	errMeter := workersTestMeter()
	if plan, err := warmUpload(context.Background(), &http.Client{Transport: badRT}, errMeter, false); err == nil || plan != (uploadPlan{}) {
		t.Fatalf("error warmUpload must return empty plan and error: plan=%+v err=%v", plan, err)
	}
	if errMeter.ramping.Load() {
		t.Fatal("ramping must not be set on warmUpload error")
	}
}

func TestWorkerUploadMeasurementSizing(t *testing.T) {
	t.Run("1s RTT and 1.2s observed escapes tiny POST trap toward max", func(t *testing.T) {
		m := workersTestMeter()
		cur := int64(4096)
		next := nextUploadSize(m, cur, 1200*time.Millisecond, time.Second)
		if next != 8*cur {
			t.Fatalf("tiny POST trap step: got %d want %d", next, 8*cur)
		}
		if !m.ramping.Load() {
			t.Fatal("expected m.ramping set for >2x unlimited growth")
		}
		for i := 0; cur < warmMaxPayload && i < 16; i++ {
			cur = nextUploadSize(m, cur, 1200*time.Millisecond, time.Second)
		}
		if cur != warmMaxPayload {
			t.Fatalf("did not escape tiny POST trap toward max: got %d want %d", cur, warmMaxPayload)
		}
	})

	t.Run("10s elapsed shrinks", func(t *testing.T) {
		m := workersTestMeter()
		const cur = int64(1 << 20)
		next := nextUploadSize(m, cur, 10*time.Second, time.Second)
		if next >= cur || next < warmProbeMin {
			t.Fatalf("10s elapsed must shrink within bounds: got %d from %d", next, cur)
		}
		if m.ramping.Load() {
			t.Fatal("ramping must not be set when shrinking")
		}
	})

	t.Run("steady 1s remains steady at overhead 0", func(t *testing.T) {
		m := workersTestMeter()
		const cur = int64(64 << 10)
		if next := nextUploadSize(m, cur, time.Second, 0); next != cur {
			t.Fatalf("steady 1s at overhead 0 changed size: got %d want %d", next, cur)
		}
		if m.ramping.Load() {
			t.Fatal("ramping must not be set when steady")
		}
	})

	t.Run("cap share kept after adjustments incl sub-128", func(t *testing.T) {
		m := newMeter(1, 0.008) // 1000 B/s -> 1s share = 1000 bytes
		if next := nextUploadSize(m, 4096, 1200*time.Millisecond, time.Second); next != 1000 {
			t.Fatalf("grow capped by limit share: got %d want 1000", next)
		}
		if m.ramping.Load() {
			t.Fatal("ramping must not be set when limited")
		}
		sub := newMeter(1, 0.0008) // 100 B/s -> 1s share = 100 bytes (< warmProbeMin)
		if next := nextUploadSize(sub, 100, 1200*time.Millisecond, time.Second); next != 100 {
			t.Fatalf("sub-128 share cap after grow: got %d want 100", next)
		}
		if next := nextUploadSize(sub, 100, 10*time.Second, time.Second); next != 100 {
			t.Fatalf("sub-128 share cap after shrink: got %d want 100", next)
		}
	})
}

func TestWorkerProbeOverheadCalibration(t *testing.T) {
	t.Run("identical 4s d1/d2 overhead 4s escapes lock", func(t *testing.T) {
		overhead := probeOverhead(4*time.Second, 4*time.Second)
		if overhead != 4*time.Second {
			t.Fatalf("probeOverhead(4s,4s)=%v want 4s", overhead)
		}
		m := newMeter(1, 0)
		cur := int64(2 * 4096)
		next := nextUploadSize(m, cur, 4*time.Second, min(overhead, 4*time.Second))
		if next != 8*cur {
			t.Fatalf("4s fixed cost first step must escape 1.33x lock: got %d want %d", next, 8*cur)
		}
		cur = next
		for i := 0; cur < warmMaxPayload && i < 16; i++ {
			cur = nextUploadSize(m, cur, 4*time.Second, overhead)
		}
		if cur != warmMaxPayload {
			t.Fatalf("4s fixed cost did not escape lock to max payload: got %d want %d", cur, warmMaxPayload)
		}
	})

	t.Run("4s/8s payload-only slow no growth", func(t *testing.T) {
		overhead := probeOverhead(4*time.Second, 8*time.Second)
		if overhead != 0 {
			t.Fatalf("probeOverhead(4s,8s)=%v want 0", overhead)
		}
		m := newMeter(1, 0)
		const cur = int64(2 * 4096)
		next := nextUploadSize(m, cur, 8*time.Second, min(overhead, 8*time.Second))
		if next >= cur || next < warmProbeMin {
			t.Fatalf("payload-only slow must shrink, not grow: got %d from %d", next, cur)
		}
		if m.ramping.Load() {
			t.Fatal("ramping must not be set when shrinking")
		}
	})

	t.Run("1.2/1.4 yields 1.0", func(t *testing.T) {
		if got := probeOverhead(1200*time.Millisecond, 1400*time.Millisecond); got != time.Second {
			t.Fatalf("probeOverhead(1.2s,1.4s)=%v want 1s", got)
		}
	})

	t.Run("d2>2*d1 jitter no negative", func(t *testing.T) {
		for _, tc := range [][2]time.Duration{
			{time.Second, 3 * time.Second},
			{100 * time.Millisecond, 250 * time.Millisecond},
			{0, 5 * time.Second},
		} {
			if got := probeOverhead(tc[0], tc[1]); got != 0 {
				t.Fatalf("probeOverhead(%v,%v)=%v want 0 (non-negative)", tc[0], tc[1], got)
			}
		}
	})
}
