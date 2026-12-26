package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type latencyRTFunc func(*http.Request) (*http.Response, error)

func (f latencyRTFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func latencyTraceHooks(r *http.Request) {
	if tr := httptrace.ContextClientTrace(r.Context()); tr != nil {
		if tr.GotConn != nil {
			tr.GotConn(httptrace.GotConnInfo{})
		}
		time.Sleep(time.Millisecond)
		if tr.GotFirstResponseByte != nil {
			tr.GotFirstResponseByte()
		}
	}
}

func latencyResp(code int, ctype string, body io.Reader) *http.Response {
	h := make(http.Header)
	if ctype != "" {
		h.Set("Content-Type", ctype)
	}
	return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(body)}
}

type latencyErrReader struct{}

func (latencyErrReader) Read([]byte) (int, error) { return 0, errors.New("body read failure") }

func TestLatencySummaryAdjacentJitterAndEmpty(t *testing.T) {
	var empty latencySummary
	if got := empty.stats(); got != nil {
		t.Fatalf("expected nil stats for zero samples, got %+v", got)
	}

	var one latencySummary
	one.failed = 2
	one.add(5)
	s1 := one.stats()
	if s1 == nil || s1.Value != 5 || s1.Min != 5 || s1.Max != 5 || s1.Jitter != 0 || s1.Samples != 1 || s1.Failed != 2 {
		t.Fatalf("unexpected single-sample stats: %+v", s1)
	}

	var s latencySummary
	s.failed = 1
	for _, v := range []float64{10, 13, 11, 20} {
		s.add(v)
	}
	got := s.stats()
	// Adjacent deltas are 3, 2, 9 -> mean 14/3 (not mean absolute deviation from avg).
	if math.Abs(got.Value-13.5) > 1e-9 || math.Abs(got.Jitter-14.0/3.0) > 1e-9 || got.Min != 10 || got.Max != 20 {
		t.Fatalf("unexpected stats: %+v", got)
	}
	if got.Samples != 4 || got.Failed != 1 || got.Method == "" || got.Method != latencyMethod {
		t.Fatalf("unexpected metadata: %+v", got)
	}
}

func TestMeasureLatencyTalliesFailuresAndErrorsWhenAllFail(t *testing.T) {
	t.Run("all 503 fail", func(t *testing.T) {
		var calls int32
		c := &http.Client{Transport: latencyRTFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			latencyTraceHooks(r)
			return latencyResp(http.StatusServiceUnavailable, "text/plain", strings.NewReader("unavailable")), nil
		})}
		st, err := measureLatency(t.Context(), c, 3)
		if err == nil {
			t.Fatalf("expected error when all attempts fail, got %+v", st)
		}
		if st.Samples != 0 || st.Failed != 3 || st.Value != 0 || atomic.LoadInt32(&calls) != 3 {
			t.Fatalf("unexpected all-fail tally: %+v calls=%d", st, calls)
		}
	})

	t.Run("partial failures excluded from average", func(t *testing.T) {
		var calls int32
		c := &http.Client{Transport: latencyRTFunc(func(r *http.Request) (*http.Response, error) {
			latencyTraceHooks(r)
			if atomic.AddInt32(&calls, 1)%2 == 1 {
				return latencyResp(http.StatusBadGateway, "text/plain", strings.NewReader("bad gateway")), nil
			}
			return latencyResp(http.StatusOK, "text/plain", strings.NewReader("ok")), nil
		})}
		st, err := measureLatency(t.Context(), c, 5)
		if err != nil {
			t.Fatalf("expected partial success without error, got %v", err)
		}
		if st.Samples != 2 || st.Failed != 3 || st.Value <= 0 || st.Jitter < 0 {
			t.Fatalf("unexpected partial stats: %+v", st)
		}
	})

	t.Run("invalid attempts and pre-canceled context", func(t *testing.T) {
		var calls int32
		c := &http.Client{Transport: latencyRTFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			latencyTraceHooks(r)
			return latencyResp(http.StatusOK, "text/plain", strings.NewReader("ok")), nil
		})}
		if _, err := measureLatency(t.Context(), c, 0); err == nil {
			t.Fatal("expected error for zero attempts")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := measureLatency(ctx, c, 2); err == nil {
			t.Fatal("expected error for pre-canceled context")
		}
		if atomic.LoadInt32(&calls) != 0 {
			t.Fatalf("pre-canceled context must not probe, got %d calls", calls)
		}
	})

	t.Run("context canceled on final idle attempt returns error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var calls int32
		c := &http.Client{Transport: latencyRTFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			latencyTraceHooks(r)
			resp := latencyResp(http.StatusOK, "text/plain", strings.NewReader("ok"))
			cancel()
			return resp, nil
		})}
		if _, err := measureLatency(ctx, c, 1); err == nil {
			t.Fatal("expected error when context is canceled by final attempt completion")
		}
		if atomic.LoadInt32(&calls) != 1 {
			t.Fatalf("expected exactly 1 probe, got %d", calls)
		}
	})
}

func TestLatencySkipsKnownBadResponseBodies(t *testing.T) {
	for _, resp := range []*http.Response{
		{StatusCode: 503},
		{StatusCode: 200, ContentLength: latencyMaxBody + 1},
		{StatusCode: 200, Header: http.Header{"Content-Type": {"application/xhtml+xml"}}},
	} {
		body := &workersTestCountBody{r: strings.NewReader("not a latency sample")}
		resp.Body = body
		c := &http.Client{Transport: latencyRTFunc(func(r *http.Request) (*http.Response, error) {
			latencyTraceHooks(r)
			return resp, nil
		})}
		st, err := measureLatency(t.Context(), c, 1)
		if err == nil || st.Failed != 1 || body.n != 0 {
			t.Fatalf("status=%d header=%v length=%d reads=%d stats=%+v err=%v", resp.StatusCode, resp.Header, resp.ContentLength, body.n, st, err)
		}
	}
}

func TestMeasureLatencyRejectsInvalidBodiesAndRedirects(t *testing.T) {
	cases := []struct {
		name  string
		code  int
		ctype string
		body  io.Reader
	}{
		{"html", http.StatusOK, "text/html; charset=utf-8", strings.NewReader("<html>ok</html>")},
		{"empty body", http.StatusOK, "text/plain", strings.NewReader("")},
		{"oversize body", http.StatusOK, "text/plain", strings.NewReader(strings.Repeat("a", latencyMaxBody+1))},
		{"failed body read", http.StatusOK, "text/plain", latencyErrReader{}},
		{"redirect", http.StatusFound, "text/plain", strings.NewReader("redirecting")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			c := &http.Client{Transport: latencyRTFunc(func(r *http.Request) (*http.Response, error) {
				atomic.AddInt32(&calls, 1)
				latencyTraceHooks(r)
				resp := latencyResp(tc.code, tc.ctype, tc.body)
				if tc.code == http.StatusFound {
					resp.Header.Set("Location", "/landing")
				}
				return resp, nil
			})}
			if st, err := measureLatency(t.Context(), c, 1); err == nil || st.Samples != 0 {
				t.Fatalf("expected failure for %s, got stats=%+v err=%v", tc.name, st, err)
			}
			if atomic.LoadInt32(&calls) != 1 {
				t.Fatalf("expected 1 request (redirect must not be followed), got %d", calls)
			}
			if c.CheckRedirect != nil {
				t.Fatal("original client CheckRedirect must not be mutated")
			}
		})
	}
}

// newLatencyOrigin starts a local TLS origin that accepts only exact GET /cdn-cgi/trace
// requests with the original Host preserved, delaying 1ms so samples are >= 1ms.
func newLatencyOrigin(t *testing.T) (*httptest.Server, *int32, <-chan error) {
	t.Helper()
	var hits int32
	errCh := make(chan error, 16)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/cdn-cgi/trace" || r.Host != "speed.cloudflare.com" {
			select {
			case errCh <- fmt.Errorf("unexpected origin request: method=%s uri=%q host=%q", r.Method, r.URL.RequestURI(), r.Host):
			default:
			}
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		time.Sleep(time.Millisecond)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits, errCh
}

func drainLatencyErr(t *testing.T, errCh <-chan error) {
	t.Helper()
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
}

func TestMeasureLatencyDirectAndThroughExplicitProxy(t *testing.T) {
	origin, originHits, originErrs := newLatencyOrigin(t)
	originAddr := origin.Listener.Addr().String()
	tlsCfg := &tls.Config{InsecureSkipVerify: true, ServerName: "speed.cloudflare.com"} // local test cert

	t.Run("direct", func(t *testing.T) {
		before := atomic.LoadInt32(originHits)
		tr := &http.Transport{
			TLSClientConfig: tlsCfg,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, originAddr)
			},
		}
		t.Cleanup(tr.CloseIdleConnections)
		st, err := measureLatency(t.Context(), &http.Client{Transport: tr}, 3)
		if err != nil {
			t.Fatalf("direct measureLatency failed: %v", err)
		}
		if st.Value < 1 || st.Min < 1 || st.Max < st.Min || st.Jitter < 0 || st.Samples != 3 || st.Failed != 0 {
			t.Fatalf("unexpected direct stats: %+v", st)
		}
		if got := atomic.LoadInt32(originHits) - before; got != 3 {
			t.Fatalf("direct origin request count: got %d want 3", got)
		}
		drainLatencyErr(t, originErrs)
	})

	t.Run("explicit HTTP proxy", func(t *testing.T) {
		var proxyConns int32
		proxyErrs := make(chan error, 16)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&proxyConns, 1)
			if r.Method != http.MethodConnect || r.Host != "speed.cloudflare.com:443" {
				err := fmt.Errorf("unexpected proxy request: %s %s host=%s", r.Method, r.URL.String(), r.Host)
				select {
				case proxyErrs <- err:
				default:
				}
				http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
				return
			}
			// Tunnel ONLY to the local loopback origin; never dial r.Host.
			up, err := net.DialTimeout("tcp", originAddr, 2*time.Second)
			if err != nil {
				http.Error(w, "upstream unavailable", http.StatusBadGateway)
				return
			}
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				_ = up.Close()
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
			_ = rw.Flush()
			go func() {
				_, _ = io.Copy(up, conn)
				_ = up.Close()
			}()
			_, _ = io.Copy(conn, up)
			_ = conn.Close()
			_ = up.Close()
		}))
		t.Cleanup(proxy.Close)

		proxyURL, err := url.Parse(proxy.URL)
		if err != nil {
			t.Fatalf("parse proxy URL: %v", err)
		}
		tr := &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: tlsCfg,
		}
		t.Cleanup(tr.CloseIdleConnections)
		httpClient := &http.Client{Transport: tr}

		before := atomic.LoadInt32(originHits)
		result, err := measureLatency(context.Background(), httpClient, 2)
		if err != nil {
			drainLatencyErr(t, proxyErrs)
			drainLatencyErr(t, originErrs)
			t.Fatalf("measureLatency returned error: %v", err)
		}
		if result.Value <= 0 {
			t.Fatalf("expected positive average latency, got %.2f", result.Value)
		}
		if got := atomic.LoadInt32(originHits) - before; got != 2 {
			t.Fatalf("proxied origin request count mismatch: got %d want 2", got)
		}
		if atomic.LoadInt32(&proxyConns) < 1 {
			t.Fatal("expected requests to traverse explicit proxy")
		}
		if result.Samples != 2 || result.Failed != 0 || result.Method != latencyMethod {
			t.Fatalf("unexpected proxied stats metadata: %+v", result)
		}
		drainLatencyErr(t, proxyErrs)
		drainLatencyErr(t, originErrs)
	})
}

func TestMeasureLoadedPacingAndNilSemantics(t *testing.T) {
	t.Run("pre-canceled returns nil without probing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var calls int32
		c := &http.Client{Transport: latencyRTFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return latencyResp(http.StatusOK, "text/plain", strings.NewReader("ok")), nil
		})}
		if got := measureLoaded(ctx, c); got != nil || atomic.LoadInt32(&calls) != 0 {
			t.Fatalf("expected nil and zero probes, got %+v calls=%d", got, calls)
		}
	})

	t.Run("failures without samples until cancel returns nil", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
		defer cancel()
		var calls int32
		c := &http.Client{Transport: latencyRTFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return latencyResp(http.StatusServiceUnavailable, "text/plain", strings.NewReader("down")), nil
		})}
		if got := measureLoaded(ctx, c); got != nil {
			t.Fatalf("expected nil when no samples succeed, got %+v", got)
		}
		if atomic.LoadInt32(&calls) != 1 {
			t.Fatalf("expected single immediate failed attempt before cancel, got %d calls", calls)
		}
	})

	t.Run("first success then cancel without waiting 1s", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		timer := time.AfterFunc(100*time.Millisecond, cancel)
		defer timer.Stop()
		c := &http.Client{Transport: latencyRTFunc(func(r *http.Request) (*http.Response, error) {
			latencyTraceHooks(r)
			return latencyResp(http.StatusOK, "text/plain", strings.NewReader("ok")), nil
		})}
		st := measureLoaded(ctx, c)
		if ctx.Err() == nil {
			t.Fatal("measureLoaded returned before ctx was done")
		}
		if st == nil || st.Samples != 1 || st.Failed != 0 || st.Value <= 0 || st.Method != latencyMethod {
			t.Fatalf("expected exactly 1 sample from immediate probe, got %+v", st)
		}
	})

	t.Run("no request flood before next tick", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		var calls int32
		c := &http.Client{Transport: latencyRTFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			latencyTraceHooks(r)
			return latencyResp(http.StatusOK, "text/plain", strings.NewReader("ok")), nil
		})}
		st := measureLoaded(ctx, c)
		n := atomic.LoadInt32(&calls)
		// Exactly one immediate probe before the first multi-second tick.
		if n != 1 {
			t.Fatalf("loaded latency flooded endpoint: got %d requests in <1s, want 1", n)
		}
		if st == nil || int32(st.Samples) != n || st.Failed != 0 {
			t.Fatalf("unexpected stats for paced samples: %+v calls=%d", st, n)
		}
	})
}
