package app

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	downloadRequestBytes = 250_000_000
	downloadBaseURL      = "https://speed.cloudflare.com/__down"
	uploadBaseURL        = "https://speed.cloudflare.com/__up"
	workerMaxRetries     = 3
	workerRetryAfterMax  = 5 * time.Second
	uploadReqTimeout     = 20 * time.Second
	workerRetryBase      = 200 * time.Millisecond
	uploadDrainMax       = 64 << 10
	warmProbeMin         = 128
	warmProbeStart       = 4 * 1024
	warmMaxPayload       = 32 << 20
	warmMaxGrow          = 8
	warmMaxCalibrate     = 6 * time.Second
)

// uploadPayload is generated once and shared read-only by all streams.
var uploadPayload = sync.OnceValue(func() []byte {
	payload := make([]byte, 1<<20)
	_, _ = cryptorand.Read(payload)
	return payload
})

type uploadStream struct {
	ctx       context.Context
	m         *meter
	payload   []byte
	offset    int
	remaining int64
	complete  atomic.Bool
}

func newUploadStream(ctx context.Context, m *meter, size int64) *uploadStream {
	return &uploadStream{ctx: ctx, m: m, payload: uploadPayload(), remaining: size}
}

// Read is called by one writer goroutine per request; complete may be read concurrently.
func (s *uploadStream) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if s.remaining <= 0 {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if int64(len(p)) > s.remaining {
		p = p[:int(s.remaining)]
	}
	p = p[:s.m.limiter.chunk(len(p))]
	n := len(p)
	for len(p) > 0 {
		c := copy(p, s.payload[s.offset:])
		p, s.offset = p[c:], (s.offset+c)%len(s.payload)
	}
	if err := s.m.limiter.wait(s.ctx, n); err != nil {
		return 0, err
	}
	s.m.offered(n)
	s.remaining -= int64(n)
	if s.remaining == 0 {
		s.complete.Store(true)
	}
	return n, nil
}

func checkDownloadType(h http.Header) error {
	if enc := strings.TrimSpace(h.Get("Content-Encoding")); enc != "" && !strings.EqualFold(enc, "identity") {
		return fmt.Errorf("unsupported download Content-Encoding %q", enc)
	}
	ct := strings.TrimSpace(h.Get("Content-Type"))
	if ct == "" {
		return nil
	}
	if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/octet-stream" {
		return fmt.Errorf("unexpected download Content-Type %q", ct)
	}
	return nil
}

func isHTMLResponse(h http.Header) bool {
	ct := strings.TrimSpace(h.Get("Content-Type"))
	if ct == "" {
		return false
	}
	if mt, _, err := mime.ParseMediaType(ct); err == nil {
		return mt == "text/html" || mt == "application/xhtml+xml"
	}
	ct = strings.ToLower(ct)
	return strings.HasPrefix(ct, "text/html") || strings.HasPrefix(ct, "application/xhtml+xml")
}

func statusRetryable(code int) bool {
	return code == http.StatusTooManyRequests || (code >= 500 && code < 600)
}

func retryDelay(retryAfter string, attempt int) (time.Duration, bool) {
	h := strings.TrimSpace(retryAfter)
	if h == "" {
		return workerRetryBase * time.Duration(1<<min(attempt, 4)), true
	}
	if secs, err := strconv.Atoi(h); err == nil {
		if secs < 0 || int64(secs) > math.MaxInt64/int64(time.Second) {
			return 0, false
		}
		d := time.Duration(secs) * time.Second
		return max(10*time.Millisecond, d), d <= workerRetryAfterMax
	}
	t, terr := http.ParseTime(h)
	if terr != nil {
		return 0, false
	}
	d := max(0, time.Until(t))
	return max(10*time.Millisecond, d), d <= workerRetryAfterMax
}

func retryFailure(ctx context.Context, m *meter, continuous bool, retries *int, retryable bool, retryAfter string, cause error) bool {
	if ctx.Err() != nil || !continuous || !retryable || *retries >= workerMaxRetries {
		return false
	}
	delay, ok := retryDelay(retryAfter, *retries)
	if !ok {
		return false
	}
	(*retries)++
	m.retry(cause)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func workersExitErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

const downloadIdleTimeout = 20 * time.Second

type downloadStream struct {
	active  atomic.Bool  // delivered since the start of the window or last watchdog tick
	pending atomic.Int32 // read from the socket but still waiting for the limiter
	// Protected by the meter mutex.
	failed bool
	lastAt time.Time
	cancel context.CancelCauseFunc
}

func (s *downloadStream) downloadOnce(ctx context.Context, c *http.Client, m *meter, buf []byte, continuous bool) (retryAfter string, retryable bool, err error) {
	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if continuous {
		m.mu.Lock()
		s.cancel, s.lastAt = cancel, time.Now()
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			s.cancel = nil
			m.mu.Unlock()
			if context.Cause(reqCtx) == errDownloadIdle {
				retryable, err = true, errDownloadIdle
			}
		}()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, fmt.Sprintf("%s?bytes=%d", downloadBaseURL, downloadRequestBytes), nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := c.Do(req)
	if err != nil {
		return "", ctx.Err() == nil, workersExitErr(ctx, err)
	}
	defer func() {
		cancel(nil) // unblock Close without draining an unread or hanging response body
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return resp.Header.Get("Retry-After"), statusRetryable(resp.StatusCode), fmt.Errorf("download HTTP status %d", resp.StatusCode)
	}
	if err := checkDownloadType(resp.Header); err != nil {
		return "", false, err
	}
	if resp.ContentLength != -1 && resp.ContentLength != downloadRequestBytes {
		return "", ctx.Err() == nil, fmt.Errorf("download Content-Length %d, want %d", resp.ContentLength, downloadRequestBytes)
	}
	m.response(resp.Header)
	var got int64
	for {
		n, rerr := resp.Body.Read(buf[:m.limiter.chunk(len(buf))])
		if n > 0 {
			if got+int64(n) > downloadRequestBytes {
				return "", false, fmt.Errorf("download body exceeds %d bytes", downloadRequestBytes)
			}
			if m.limiter != nil {
				s.pending.Store(int32(n))
				if werr := m.limiter.wait(reqCtx, n); werr != nil {
					return "", false, workersExitErr(ctx, werr)
				}
				s.pending.Store(0)
			}
			if !s.active.Load() {
				s.active.Store(true)
			}
			m.received(n)
			got += int64(n)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				if got == downloadRequestBytes {
					return "", false, nil
				}
				rerr = io.ErrUnexpectedEOF
			}
			return "", ctx.Err() == nil, fmt.Errorf("download body (%d/%d bytes): %w", got, downloadRequestBytes, rerr)
		}
	}
}

func (s *downloadStream) run(ctx context.Context, c *http.Client, m *meter, continuous bool) error {
	buf := make([]byte, 32*1024)
	retries := 0
	for ctx.Err() == nil {
		ra, retryable, err := s.downloadOnce(ctx, c, m, buf, continuous)
		if err == nil {
			retries = 0
			continue
		}
		if !retryFailure(ctx, m, continuous, &retries, retryable, ra, err) {
			return workersExitErr(ctx, err)
		}
	}
	return ctx.Err()
}

type uploadResult struct {
	elapsed    time.Duration
	setup      time.Duration
	retryAfter string
	retryable  bool
	err        error
}

func doUpload(ctx context.Context, c *http.Client, m *meter, size int64) uploadResult {
	if size <= 0 {
		return uploadResult{err: fmt.Errorf("invalid upload size %d", size)}
	}
	reqCtx, cancel := context.WithTimeout(ctx, uploadReqTimeout)
	defer cancel()
	start := time.Now()
	body := newUploadStream(reqCtx, m, size)
	var wroteOK, earlyResponse atomic.Bool
	var connSetup atomic.Int64
	trace := &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) {
			connSetup.Store(int64(time.Since(start)))
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wroteOK.Store(true)
			}
		},
		GotFirstResponseByte: func() {
			if !body.complete.Load() {
				earlyResponse.Store(true)
			}
		},
	}
	reqCtx = httptrace.WithClientTrace(reqCtx, trace)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, fmt.Sprintf("%s?bytes=%d", uploadBaseURL, size), io.NopCloser(body))
	if err != nil {
		return uploadResult{err: err}
	}
	req.ContentLength, req.GetBody = size, nil
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.Do(req)
	wroteAtReturn := wroteOK.Load()
	bodyDone := body.complete.Load()
	if err != nil {
		if ctx.Err() != nil {
			return uploadResult{err: ctx.Err()}
		}
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return uploadResult{retryable: true, err: fmt.Errorf("upload request timed out after %s: %w", uploadReqTimeout, err)}
		}
		return uploadResult{retryable: resp == nil, err: err}
	}
	bodyClosed := false
	defer func() {
		cancel()
		if !bodyClosed {
			_ = resp.Body.Close()
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return uploadResult{retryAfter: resp.Header.Get("Retry-After"), retryable: statusRetryable(resp.StatusCode), err: fmt.Errorf("upload HTTP status %d", resp.StatusCode)}
	}
	if earlyResponse.Load() || !wroteAtReturn || !bodyDone {
		return uploadResult{err: fmt.Errorf("upload HTTP %d response before full request write", resp.StatusCode)}
	}
	if isHTMLResponse(resp.Header) {
		return uploadResult{err: fmt.Errorf("upload rejected html response (Content-Type %q)", resp.Header.Get("Content-Type"))}
	}
	if resp.ContentLength > uploadDrainMax {
		return uploadResult{err: fmt.Errorf("upload response exceeds %d bytes", uploadDrainMax)}
	}
	n, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, uploadDrainMax+1))
	elapsed := time.Since(start)
	if drainErr != nil {
		return uploadResult{retryable: ctx.Err() == nil, err: fmt.Errorf("upload response drain: %w", drainErr)}
	}
	if n > uploadDrainMax {
		return uploadResult{err: fmt.Errorf("upload response exceeds %d bytes", uploadDrainMax)}
	}
	if resp.ContentLength > 0 && n != resp.ContentLength {
		return uploadResult{retryable: ctx.Err() == nil, err: fmt.Errorf("upload incomplete response body (%d/%d bytes)", n, resp.ContentLength)}
	}
	closeErr := resp.Body.Close()
	bodyClosed = true
	if closeErr != nil {
		return uploadResult{retryable: ctx.Err() == nil, err: fmt.Errorf("upload response close: %w", closeErr)}
	}
	if err := reqCtx.Err(); err != nil {
		return uploadResult{retryable: ctx.Err() == nil, err: err}
	}
	m.response(resp.Header)
	m.accepted(size, elapsed)
	return uploadResult{elapsed: elapsed, setup: time.Duration(connSetup.Load())}
}

func uploadWorker(ctx context.Context, c *http.Client, m *meter, plan uploadPlan, stop time.Time, continuous bool) error {
	size := plan.size
	if size <= 0 {
		return fmt.Errorf("invalid upload size %d", size)
	}
	size = capLimitShare(m, size)
	retries := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !stop.IsZero() && !time.Now().Before(stop) {
			return nil
		}
		res := doUpload(ctx, c, m, size)
		if res.err == nil {
			retries = 0
			dur := max(res.elapsed-res.setup, time.Duration(0))
			plan.overhead = min(plan.overhead, dur)
			size = nextUploadSize(m, size, dur, plan.overhead)
			continue
		}
		if !retryFailure(ctx, m, continuous, &retries, res.retryable, res.retryAfter, res.err) {
			return workersExitErr(ctx, res.err)
		}
	}
}

// uploadTarget returns the desired payload transfer duration, bounded to [1s, 4s].
func uploadTarget(overhead time.Duration) time.Duration {
	return max(time.Second, 4*min(overhead, time.Second))
}

// probeOverhead estimates fixed per-request cost from two setup-excluded durations
// where the second probe sent double the payload of the first.
func probeOverhead(d1, d2 time.Duration) time.Duration {
	return max(0, min(d1, d2, 2*d1-d2))
}

// nextUploadSize chooses the next measurement payload from completed requests.
// Overhead guides payload sizing only and never adjusts measured rates.
func nextUploadSize(m *meter, cur int64, dur, overhead time.Duration) int64 {
	xfer := dur - overhead
	target := uploadTarget(overhead)
	next := cur
	if xfer < target/2 || xfer > 2*target {
		next = adaptWarmSize(cur, dur, overhead)
	}
	next = capLimitShare(m, next)
	if next > 2*cur && m.limiter == nil {
		m.ramping.Store(true)
	}
	return next
}

// adaptWarmSize chooses the next probe payload from completed requests only.
// Overhead is subtracted solely to size future payloads, never from reported metrics.
func adaptWarmSize(cur int64, dur, overhead time.Duration) int64 {
	if cur <= 0 {
		return warmProbeMin
	}
	target := uploadTarget(overhead)
	xfer := max(dur-overhead, 5*time.Millisecond)
	next := float64(cur) * float64(target) / float64(xfer)
	lo := float64(warmProbeMin)
	hi := math.Min(float64(cur)*float64(warmMaxGrow), float64(warmMaxPayload))
	return int64(math.Min(hi, math.Max(lo, next)))
}

// limitByteShare returns this worker's share of the bandwidth cap over window, at least 1 byte.
func limitByteShare(m *meter, window time.Duration) (int64, bool) {
	if m.limiter == nil || m.limiter.bytesPerSecond <= 0 {
		return 0, false
	}
	share := m.limiter.bytesPerSecond / float64(max(1, m.workers)) * window.Seconds()
	if math.IsNaN(share) || share <= 1 {
		return 1, true
	}
	if share >= float64(math.MaxInt64) {
		return math.MaxInt64, true
	}
	return int64(share), true
}

func capLimitShare(m *meter, size int64) int64 {
	if share, ok := limitByteShare(m, time.Second); ok {
		size = min(size, share)
	}
	return max(size, int64(1))
}

func initialWarmSize(m *meter) int64 {
	workers := max(1, m.workers)
	size := min(int64(warmProbeStart), max(int64(warmProbeMin), int64(warmProbeStart)/int64(workers)))
	if share, ok := limitByteShare(m, 100*time.Millisecond); ok {
		size = min(size, share)
	}
	return size
}

type uploadPlan struct {
	size     int64
	overhead time.Duration
}

func warmUpload(ctx context.Context, c *http.Client, m *meter, continuous bool) (uploadPlan, error) {
	start := time.Now()
	size := initialWarmSize(m)
	limited := m.limiter != nil
	var d1, overhead, firstSetup time.Duration
	done, retries := 0, 0
	converged := false
	for {
		if err := ctx.Err(); err != nil {
			return uploadPlan{}, err
		}
		since := time.Since(start)
		if done > 0 && ((since >= speedTestWarmup && converged) || since-firstSetup >= warmMaxCalibrate) {
			if !limited && !converged {
				m.ramping.Store(true)
				if done == 1 {
					// No second observation: use only the completed probe's rate.
					size = adaptWarmSize(initialWarmSize(m), d1, 0)
				}
			}
			return uploadPlan{size: size, overhead: overhead}, nil
		}
		res := doUpload(ctx, c, m, size)
		if res.err != nil {
			if !retryFailure(ctx, m, continuous, &retries, res.retryable, res.retryAfter, res.err) {
				return uploadPlan{}, workersExitErr(ctx, res.err)
			}
			continue
		}
		retries = 0
		done++
		if done == 1 {
			firstSetup = res.setup
			d1 = max(res.elapsed-res.setup, time.Duration(0))
			if !limited {
				size *= 2
			}
			continue
		}
		dur := max(res.elapsed-res.setup, time.Duration(0))
		if !limited {
			if done == 2 {
				overhead = probeOverhead(d1, dur)
			} else {
				overhead = min(overhead, dur)
			}
		}
		next := capLimitShare(m, adaptWarmSize(size, dur, overhead))
		converged = (next >= size/2 && next <= size*2) || size >= warmMaxPayload
		size = next
	}
}
