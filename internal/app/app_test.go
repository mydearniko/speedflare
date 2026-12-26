package app

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mydearniko/speedflare/internal/client"
	"github.com/mydearniko/speedflare/internal/data"
)

type acRT func(*http.Request) (*http.Response, error)

func (f acRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type acRC struct {
	io.ReadCloser
	ch chan struct{}
}

func (b *acRC) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		select {
		case b.ch <- struct{}{}:
		default:
		}
	}
	return n, err
}

func acTargetClient(t *testing.T, target string) *http.Client {
	t.Helper()
	_, host, _ := strings.Cut(target, "://")
	tr := &http.Transport{Proxy: nil}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: acRT(func(req *http.Request) (*http.Response, error) {
		r2 := req.Clone(req.Context())
		r2.URL.Scheme, r2.URL.Host, r2.Host = "http", host, ""
		return tr.RoundTrip(r2)
	})}
}

func acServer(t *testing.T, h http.Handler) *http.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return acTargetClient(t, srv.URL)
}

func acOpts(mode TestMode) RunOptions {
	return RunOptions{Mode: mode, Workers: 2, LatencyAttempts: 2, JSONOutput: true, SuppressIntro: true, Locations: []data.Location{{IATA: "SJC", City: "San Jose", CCA2: "US"}}}
}

func acMux(down, up http.HandlerFunc, hits *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		h := map[string]http.HandlerFunc{"/cdn-cgi/trace": func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ip=1.2.3.4\ncolo=SJC\n")) }, "/__down": down, "/__up": up}[r.URL.Path]
		if h == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		h(w, r)
	})
}

func acStatusH(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }
}

func acStreamDown(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	buf, tk := make([]byte, 32768), time.NewTicker(5*time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-tk.C:
			if _, err := w.Write(buf); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}
}

func acHealthyUp(w http.ResponseWriter, r *http.Request) { // full body required for 200
	n, err := io.Copy(io.Discard, r.Body)
	if err != nil || (r.ContentLength >= 0 && n != r.ContentLength) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func acWait[T any](t *testing.T, ch <-chan T) (v T) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case v = <-ch:
		return v
	case <-timer.C:
		t.Fatal("timed out waiting on test channel")
		return v
	}
}

func acRun(t *testing.T, ctx context.Context, c *http.Client, o RunOptions, down, up bool) (dl, ul data.Speed, err error) {
	t.Helper()
	type outcome struct {
		dl, ul data.Speed
		err    error
	}
	ch := make(chan outcome, 1) // buffered so a late finisher never blocks after timeout
	go func() {
		dl, ul, err := runTransfers(ctx, c, o, down, up)
		ch <- outcome{dl, ul, err}
	}()
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.dl, r.ul, r.err
	case <-timer.C:
		t.Fatal("runTransfers exceeded timeout guard")
		return dl, ul, err
	}
}

func acRunSpeed(t *testing.T, c *http.Client, o RunOptions) (res *data.TestResult, err error) {
	t.Helper()
	type outcome struct {
		res *data.TestResult
		err error
	}
	ch := make(chan outcome, 1) // buffered so a late finisher never blocks after timeout
	go func() {
		res, err := RunSpeedTest(c, o)
		ch <- outcome{res, err}
	}()
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	select {
	case got := <-ch:
		if got.err != nil && got.res != nil {
			t.Fatalf("RunSpeedTest returned non-nil result on failure: res=%+v err=%v", got.res, got.err)
		}
		return got.res, got.err
	case <-timer.C:
		t.Fatal("RunSpeedTest exceeded timeout guard (context ignored?)")
		return nil, nil
	}
}

func TestThroughputClientTransportHTTP1Only(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS.ServerName != "speed.cloudflare.com" {
			t.Errorf("unexpected SNI: %q", r.TLS.ServerName)
		}
		w.Write([]byte("ok"))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	tr := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "speed.cloudflare.com"}}
	defer tr.CloseIdleConnections()
	proto := func(rt http.RoundTripper) int {
		r, err := (&http.Client{Transport: rt, Timeout: 2 * time.Second}).Get(srv.URL)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		defer r.Body.Close()
		io.Copy(io.Discard, r.Body)
		return r.ProtoMajor
	}
	if proto(tr) != 2 {
		t.Fatal("HTTP/2 transport failed to initialize")
	}
	base := &http.Client{Timeout: 50 * time.Millisecond, Transport: tr}
	tc := throughputClient(base)
	gotTr, ok := tc.Transport.(*http.Transport)
	directTr := throughputTransport(tr)
	bt, btOK := throughputRoundTripper(&client.BrowserTransport{Transport: tr}).(*client.BrowserTransport)
	defer tc.CloseIdleConnections()
	defer bt.CloseIdleConnections()
	if tc == base || tc.Timeout != 0 || !ok || gotTr == tr || gotTr.ForceAttemptHTTP2 || gotTr.TLSNextProto == nil || len(gotTr.TLSNextProto) != 0 || directTr.ForceAttemptHTTP2 || !btOK || bt.Transport.ForceAttemptHTTP2 {
		t.Fatal("throughput transport/client not configured for HTTP/1 without timeout")
	}
	if proto(gotTr) != 1 || proto(bt) != 1 || proto(tr) != 2 || base.Timeout != 50*time.Millisecond || base.Transport != tr {
		t.Fatal("throughput transport negotiated h2 or original client/transport mutated")
	}
}

type acFailRow struct {
	name                 string
	d, u                 http.HandlerFunc
	down, up             bool
	single, cont         bool
	maxHits              int64
	ctxD                 time.Duration
	checkCtx, wantCtxErr bool
}

func TestRunTransfersFailuresAndFreshContext(t *testing.T) {
	rows := []acFailRow{}
	for _, code := range []int{400, 403, 404, 429, 500, 502, 503} {
		rows = append(rows, acFailRow{name: http.StatusText(code), d: acStatusH(code), down: true, maxHits: 2, ctxD: 2 * time.Second, checkCtx: true})
	}
	rows = append(rows,
		acFailRow{name: "upload 503", u: acStatusH(503), up: true, maxHits: 2, ctxD: 2 * time.Second, checkCtx: true},
		acFailRow{name: "single-conn 503", d: acStatusH(503), down: true, single: true, maxHits: 1, ctxD: 2 * time.Second, checkCtx: true},
		acFailRow{name: "redirect", d: func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/cdn-cgi/trace", http.StatusFound) }, down: true, single: true, maxHits: 1, ctxD: 2 * time.Second, checkCtx: true},
		acFailRow{name: "partial EOF", d: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", "1000000")
			w.Write(make([]byte, 32768))
		}, down: true, maxHits: 2, ctxD: 2 * time.Second, checkCtx: true},
		acFailRow{name: "hang 25ms base timeout", d: func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, down: true, single: true, maxHits: 1, ctxD: 300 * time.Millisecond, checkCtx: true, wantCtxErr: true},
		acFailRow{name: "continuous 429 retry-after 30", d: func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Retry-After", "30"); w.WriteHeader(429) }, down: true, cont: true, maxHits: 4, ctxD: 600 * time.Millisecond},
	)
	for _, tc := range rows {
		var hits atomic.Int64
		c := acServer(t, acMux(tc.d, tc.u, &hits))
		c.Timeout = 25 * time.Millisecond // must be cleared for throughput and never mutated
		ctx, cancel := context.WithTimeout(context.Background(), tc.ctxD)
		t.Cleanup(cancel)
		o := acOpts(TestModeBidirectional)
		o.SingleConnection, o.Continuous = tc.single, tc.cont
		dl, ul, err := acRun(t, ctx, c, o, tc.down, tc.up)
		ctxErr := ctx.Err()
		cancel()
		if err == nil || dl.Mbps != 0 || ul.Mbps != 0 || c.Timeout != 25*time.Millisecond || hits.Load() < 1 || hits.Load() > tc.maxHits {
			t.Fatalf("%s: dl=%+v ul=%+v err=%v baseTimeout=%v hits=%d", tc.name, dl, ul, err, c.Timeout, hits.Load())
		}
		if tc.checkCtx && (ctxErr != nil) != tc.wantCtxErr {
			t.Fatalf("%s: unexpected ctx.Err()=%v (want non-nil=%v)", tc.name, ctxErr, tc.wantCtxErr)
		}
	}
}

func TestRunTransfersFreshContextAfterInternalCancel(t *testing.T) {
	var hits atomic.Int64
	c := acServer(t, acMux(acStatusH(503), nil, &hits))
	ctx := context.Background()
	acRun(t, ctx, c, acOpts(TestModeDownloadOnly), true, false)
	prev := hits.Load()
	// Same caller ctx and client reused after first run canceled internally: second run issues fresh work.
	_, _, err := acRun(t, ctx, c, acOpts(TestModeDownloadOnly), true, false)
	if err == nil || ctx.Err() != nil || hits.Load() <= prev {
		t.Fatalf("second run on same ctx failed to start fresh work: err=%v hits %d->%d", err, prev, hits.Load())
	}
}

func TestPartialDirectionFailure(t *testing.T) {
	for _, failDown := range []bool{false, true} {
		bad := acStatusH(http.StatusBadGateway)
		c := acServer(t, acMux(map[bool]http.HandlerFunc{false: acStreamDown, true: bad}[failDown], map[bool]http.HandlerFunc{false: bad, true: acHealthyUp}[failDown], nil))
		ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
		t.Cleanup(cancel)
		_, _, err := acRun(t, ctx, c, acOpts(TestModeBidirectional), true, true)
		ctxErr := ctx.Err()
		cancel()
		_, rerr := acRunSpeed(t, c, acOpts(TestModeBidirectional))
		if err == nil || ctxErr != nil || rerr == nil {
			t.Fatalf("failDown=%v: partial failure not rejected promptly: runErr=%v ctxErr=%v speedTestErr=%v", failDown, err, ctxErr, rerr)
		}
	}
}

func TestRefusedEndpoint(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c := acTargetClient(t, "http://"+addr)
	dl, ul, rerr := acRun(t, ctx, c, acOpts(TestModeBidirectional), true, true)
	_, serr := acRunSpeed(t, c, acOpts(TestModeDefault))
	if rerr == nil || ctx.Err() != nil || dl.Mbps != 0 || ul.Mbps != 0 || serr == nil {
		t.Fatalf("refused endpoint accepted: rerr=%v serr=%v ctxErr=%v", rerr, serr, ctx.Err())
	}
}

func TestRunSpeedTestModesAndContext(t *testing.T) {
	cases := []struct {
		name               string
		mode               TestMode
		wantErr            bool
		wantDown, wantUp   bool
		eitherDir          bool
		minTrace, maxTrace int64
	}{
		{"latency-only nil ctx", TestModeLatencyOnly, false, false, false, false, 2, 1 << 20},
		{"download-only", TestModeDownloadOnly, true, true, false, false, 0, 1},
		{"upload-only", TestModeUploadOnly, true, false, true, false, 0, 1},
		{"bidirectional", TestModeBidirectional, true, false, false, true, 0, 1 << 20},
		{"default", TestModeDefault, true, true, false, false, 2, 1 << 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d, u, tr atomic.Int64
			dh := func(w http.ResponseWriter, r *http.Request) { d.Add(1); w.WriteHeader(503) }
			uh := func(w http.ResponseWriter, r *http.Request) { u.Add(1); w.WriteHeader(503) }
			inner := acMux(dh, uh, nil)
			c := acServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/cdn-cgi/trace" {
					tr.Add(1)
				}
				inner.ServeHTTP(w, r)
			}))
			res, err := acRunSpeed(t, c, acOpts(tc.mode)) // nil Context defaults to Background
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && (res == nil || res.Latency.Value <= 0 || res.Download.Mbps != 0 || res.Upload.Mbps != 0) {
				t.Fatalf("bad latency-only result: %+v", res)
			}
			dn, up, tn := d.Load(), u.Load(), tr.Load()
			if tc.eitherDir {
				// Concurrent sides race: one side's failure may cancel the other before its first request.
				if dn+up < 1 || tn < tc.minTrace || tn > tc.maxTrace {
					t.Fatalf("hits down=%d up=%d trace=%d, want >=1 attempted request and trace [%d,%d]", dn, up, tn, tc.minTrace, tc.maxTrace)
				}
			} else if (dn > 0) != tc.wantDown || (up > 0) != tc.wantUp || tn < tc.minTrace || tn > tc.maxTrace {
				t.Fatalf("hits down=%d up=%d trace=%d, want down=%v up=%v trace [%d,%d]", dn, up, tn, tc.wantDown, tc.wantUp, tc.minTrace, tc.maxTrace)
			}
		})
	}

	// Pre-canceled opts.Context must be honored (not silently replaced by Background).
	o := acOpts(TestModeDownloadOnly)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	o.Context = ctx
	if _, err := acRunSpeed(t, acServer(t, acMux(acStreamDown, nil, nil)), o); err == nil {
		t.Fatal("RunSpeedTest ignored pre-canceled opts.Context")
	}
}

func TestCancellationBeforeReadyAndMidTransfer(t *testing.T) {
	t.Run("before ready", func(t *testing.T) {
		seen := make(chan struct{}, 8)
		c := acServer(t, acMux(func(w http.ResponseWriter, r *http.Request) { seen <- struct{}{}; <-r.Context().Done() }, nil, nil))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		o := acOpts(TestModeDownloadOnly)
		done := make(chan error, 1)
		go func() { _, _, err := runTransfers(ctx, c, o, true, false); done <- err }()
		acWait(t, seen) // request reached server; no first byte produced (not ready)
		cancel()
		if err := acWait(t, done); err == nil {
			t.Fatal("cancel before ready returned nil error")
		}
	})
	for _, dir := range []string{"read", "write"} {
		t.Run("mid real "+dir, func(t *testing.T) {
			ch := make(chan struct{}, 1)
			c := acServer(t, acMux(acStreamDown, acHealthyUp, nil))
			inner := c.Transport
			c.Transport = acRT(func(req *http.Request) (*http.Response, error) {
				if dir == "write" && req.Method == http.MethodPost && req.Body != nil {
					req.Body = &acRC{ReadCloser: req.Body, ch: ch}
				}
				resp, err := inner.RoundTrip(req)
				if err == nil && dir == "read" && strings.Contains(req.URL.Path, "__down") {
					resp.Body = &acRC{ReadCloser: resp.Body, ch: ch}
				}
				return resp, err
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, _, err := runTransfers(ctx, c, acOpts(TestModeDefault), dir == "read", dir == "write")
				done <- err
			}()
			acWait(t, ch) // real bytes observed crossing client body Read boundary
			cancel()
			if err := acWait(t, done); err == nil {
				t.Fatalf("finite cancel mid-%s returned nil error", dir)
			}
		})
	}
}

func TestMeasurementWindow(t *testing.T) {
	cases := []struct {
		name      string
		overhead  time.Duration
		remaining time.Duration
		want      time.Duration
	}{
		{"down zero overhead full budget", 0, speedTestHardTimeout, 8 * time.Second},
		{"down zero overhead with 22s left", 0, 22 * time.Second, 8 * time.Second},
		{"100ms overhead with 22s left", 100 * time.Millisecond, 22 * time.Second, 8 * time.Second},
		{"100ms overhead full budget", 100 * time.Millisecond, speedTestHardTimeout, 8 * time.Second},
		{"1s overhead with 22s left gives 13s", time.Second, 22 * time.Second, 13 * time.Second},
		{"1s overhead with full budget gives 15s maximum", time.Second, speedTestHardTimeout, 15 * time.Second},
		{"4s hint clamped to 1s full budget", 4 * time.Second, speedTestHardTimeout, 15 * time.Second},
		{"4s hint clamped to 1s with 22s left", 4 * time.Second, 22 * time.Second, 13 * time.Second},
		{"too little remaining keeps 8s", time.Second, 12 * time.Second, 8 * time.Second},
		{"remaining below reserve still keeps 8s", time.Second, 5 * time.Second, 8 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := measurementWindow(tc.overhead, tc.remaining); got != tc.want {
				t.Fatalf("measurementWindow(%v, %v) = %v, want %v", tc.overhead, tc.remaining, got, tc.want)
			}
		})
	}
}
