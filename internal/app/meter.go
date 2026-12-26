package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mydearniko/speedflare/internal/data"
)

const minWindow = 500 * time.Millisecond
const unstableCV = 0.25

var httpStatusRe = regexp.MustCompile(`HTTP status ([0-9]{3})\b`)

var (
	errUploadWarmTimeout     = errors.New("upload warm-up timed out")
	errDownloadIdle          = errors.New("download timed out waiting for data")
	errUploadResponseTimeout = errors.New("upload timed out waiting for final responses; unfinished requests excluded")
)

// rateStats holds constant-space weighted mean and variance of rates.
type rateStats struct {
	w, wr, wr2 float64
	n          int
}

func (s *rateStats) add(r, w float64) { s.w, s.wr, s.wr2, s.n = s.w+w, s.wr+w*r, s.wr2+w*r*r, s.n+1 }
func (s *rateStats) cv() float64 {
	if s.w <= 0 || s.wr <= 0 {
		return 0
	}
	mean := s.wr / s.w
	return math.Sqrt(math.Max(0, s.wr2/s.w-mean*mean)) / mean
}

// describeError maps worker errors to safe summaries without raw addresses, URLs, or bodies.
func describeError(err error) string {
	if err == nil {
		return "request failed"
	}
	if err == errUploadWarmTimeout || err == errUploadResponseTimeout || err == errDownloadIdle {
		return err.Error()
	}
	if m := httpStatusRe.FindStringSubmatch(err.Error()); m != nil {
		if code, convErr := strconv.Atoi(m[1]); convErr == nil {
			switch {
			case code == 429:
				return "HTTP status 429 (server rate limiting)"
			case code >= 500 && code < 600:
				return fmt.Sprintf("HTTP status %d (server limiting or overload)", code)
			default:
				return fmt.Sprintf("HTTP status %d", code)
			}
		}
	}
	var timeoutErr interface{ Timeout() bool }
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeoutErr) && timeoutErr.Timeout()) {
		return "request timeout"
	}
	s := strings.ToLower(err.Error())
	switch {
	case strings.Contains(s, "timeout") || strings.Contains(s, "timed out") || strings.Contains(s, "deadline exceeded"):
		return "request timeout"
	case errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(s, "unexpected eof"):
		return "unexpected EOF"
	case errors.Is(err, io.EOF) || strings.Contains(s, "eof"):
		return "EOF (peer closed connection)"
	case strings.Contains(s, "connection refused"):
		return "connection refused"
	case strings.Contains(s, "connection reset") || strings.Contains(s, "broken pipe"):
		return "connection reset"
	case strings.Contains(s, "connection") || strings.Contains(s, "dial") || strings.Contains(s, "no such host") ||
		strings.Contains(s, "network is unreachable") || strings.Contains(s, "tls"):
		return "connection error"
	default:
		return "request failed"
	}
}

// meter tracks offered/generated (total) and confirmed upload bytes (confirmed).
// Workers update counters concurrently; begin, sample, result are coordinator-only.
type meter struct {
	workers, popChanges, retries, fails                    int
	limiter                                                *bandwidthLimiter
	downloads                                              []downloadStream
	first                                                  chan struct{}
	total, confirmed                                       atomic.Int64
	ramping                                                atomic.Bool
	upload, started, cpuOK                                 bool
	mu                                                     sync.Mutex
	firstOnce                                              sync.Once
	start, lastSampleT, firstDone, lastDone                time.Time
	startTotal, startConfirmed, lastSampleTotal, completed int64
	maxGap, cpuStart                                       time.Duration
	lastRetryErr, lastFailErr, popFirst, popLast           string
	down, up                                               rateStats // download: real-dt weighted intervals; upload: duration-weighted POST rates
}

func newMeter(workers int, limitMbps float64) *meter {
	return &meter{workers: workers, limiter: newBandwidthLimiter(limitMbps), first: make(chan struct{})}
}

func (m *meter) received(n int) {
	m.total.Add(int64(n))
	m.firstOnce.Do(func() { close(m.first) })
}
func (m *meter) offered(n int) { m.total.Add(int64(n)) }

func (m *meter) accepted(n int64, duration time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now, w := time.Now(), duration.Seconds()
	m.confirmed.Add(n)
	if m.started && n > 0 && duration > 0 {
		m.up.add(float64(n)/w, w) // duration-weighted completed POST rate (bytes/s)
		if m.completed == 0 {
			m.firstDone = now
		} else if gap := now.Sub(m.lastDone); gap > m.maxGap {
			m.maxGap = gap
		}
		m.completed++
		m.lastDone = now
	}
}

func (m *meter) failure(worker int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.downloads != nil {
		m.downloads[worker].failed = true
	}
	m.fails++
	m.lastFailErr = describeError(err)
}
func (m *meter) retry(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retries++
	m.lastRetryErr = describeError(err)
}

// response records only the PoP suffix of Cf-Ray (never the private ray id).
func (m *meter) response(header http.Header) {
	ray := strings.TrimSpace(header.Get("Cf-Ray"))
	i := strings.LastIndexByte(ray, '-')
	if i <= 0 {
		return
	}
	pop := strings.ToUpper(strings.TrimSpace(ray[i+1:]))
	if len(pop) != 3 || strings.IndexFunc(pop, func(r rune) bool { return r < 'A' || r > 'Z' }) != -1 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.popFirst == "" {
		m.popFirst = pop
	} else if pop != m.popLast {
		m.popChanges++
	}
	m.popLast = pop
}

// In continuous mode, progress on one socket must not mask indefinitely
// blocked reads on other sockets. Cancel only the GET, not the worker:
// the normal retry policy still applies.
func (m *meter) cancelIdleDownloads(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.downloads {
		s := &m.downloads[i]
		if s.active.Swap(false) || s.pending.Load() > 0 {
			s.lastAt = now
		} else if s.cancel != nil && now.Sub(s.lastAt) >= downloadIdleTimeout {
			s.cancel(errDownloadIdle)
			s.cancel = nil
		}
	}
}

func (m *meter) begin(t time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.start, m.lastSampleT = t, t
	for i := range m.downloads {
		m.downloads[i].active.Store(false)
	}
	m.startTotal, m.startConfirmed = m.total.Load(), m.confirmed.Load()
	m.lastSampleTotal = m.startTotal
	m.down, m.up = rateStats{}, rateStats{}
	m.completed, m.maxGap, m.firstDone, m.lastDone = 0, 0, time.Time{}, time.Time{}
	m.cpuStart, m.cpuOK = processCPU()
	m.started = true
}

func (m *meter) sampleLocked(t time.Time, total int64) {
	if !m.started || !t.After(m.lastSampleT) {
		return
	}
	dt := t.Sub(m.lastSampleT).Seconds()
	if !m.upload {
		m.down.add(float64(max(int64(0), total-m.lastSampleTotal))/dt, dt)
	}
	m.lastSampleT, m.lastSampleTotal = t, total
}

// sample records one download delta over real elapsed time (stalls included).
// Upload skips wall ticks so completion quantization never fabricates zero rates.
func (m *meter) sample(t time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sampleLocked(t, m.total.Load())
}

func (m *meter) result(end time.Time, interrupted bool) (data.Speed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	totalEnd, confEnd := m.total.Load(), m.confirmed.Load()
	res := data.Speed{Start: m.start, End: end, Quality: "insufficient"}
	elapsed := end.Sub(m.start)
	if !m.started || elapsed < minWindow {
		return res, fmt.Errorf("unopened or insufficient measurement window: %.0fms (need >=500ms and positive)", elapsed.Seconds()*1000)
	}
	m.sampleLocked(end, totalEnd) // fold final tail interval using the same counter snapshot
	measured := totalEnd - m.startTotal
	if m.upload {
		measured = confEnd - m.startConfirmed // never fall back to offered bytes
	}
	res.MeasuredBytes, res.DataMB = measured, float64(totalEnd)/1e6
	res.DurationMS = elapsed.Seconds() * 1000
	res.Mbps = float64(measured) * 8 / (elapsed.Seconds() * 1e6)
	retries, fails := m.retries, m.fails
	missing := 0
	for i := range m.downloads {
		s := &m.downloads[i]
		if pending := s.pending.Load(); pending > 0 {
			res.DataMB += float64(pending) / 1e6
		} else if !interrupted && !s.failed && !s.active.Load() {
			missing++
		}
	}
	res.Retries, res.Failures = retries, fails+missing
	if m.workers > 0 && fails >= m.workers {
		return res, fmt.Errorf("no successful workers (%d of %d failed)", fails, m.workers)
	}
	if measured <= 0 {
		return res, fmt.Errorf("no measured data in window")
	}
	if missing > 0 && res.Failures == m.workers {
		return res, errors.New("all download workers failed or stalled during measurement")
	}
	if m.upload {
		res.Samples, res.CV = m.up.n, m.up.cv()
	} else {
		res.Samples, res.CV = m.down.n, m.down.cv()
	}
	add := func(format string, args ...any) {
		res.Warnings = append(res.Warnings, fmt.Sprintf(format, args...))
	}
	if cpuEnd, ok := processCPU(); ok && m.cpuOK {
		cores := max(0, (cpuEnd-m.cpuStart).Seconds()/elapsed.Seconds())
		res.CPUCores = cores
		if procs := float64(runtime.GOMAXPROCS(0)); cores >= 0.85*procs {
			add("client CPU used %.2f cores per wall second near GOMAXPROCS=%.0f; possible client CPU saturation may influence throughput", cores, procs)
		}
	}
	if m.upload {
		gen := totalEnd - m.startTotal
		if diff := gen - measured; diff > measured/4 && diff > 65536 {
			add("generated %.2f MB exceeds confirmed %.2f MB by %.2f MB; excess may reflect in-flight requests or client/proxy buffering", float64(gen)/1e6, float64(measured)/1e6, float64(diff)/1e6)
		}
		if m.completed >= 2 {
			meanGap := m.lastDone.Sub(m.firstDone) / time.Duration(m.completed-1)
			if m.maxGap >= 2*time.Second && m.maxGap > 3*meanGap {
				add("response cadence uneven (max gap %.2fs vs mean %.2fs); bursts may reflect response buffering or batching", m.maxGap.Seconds(), meanGap.Seconds())
			}
		}
		if m.ramping.Load() {
			add("upload calibration did not settle or request size still growing; path may be underfilled")
		}
	}
	if retries > 0 {
		add("%d transient retries including warmup (last error: %s)", retries, m.lastRetryErr)
	}
	if fails > 0 {
		add("%d worker failure(s) including warmup (last error: %s)", fails, m.lastFailErr)
	}
	if missing > 0 {
		add("%d download worker(s) stalled: no data throughout the measurement window", missing)
	}
	if m.popChanges > 0 {
		add("Cf-Ray PoP suffix changed %d time(s) (%s to %s); different edge locations may serve requests", m.popChanges, m.popFirst, m.popLast)
	}
	if m.limiter != nil {
		add("explicit bandwidth cap of %g Mbps active; throughput intentionally limited", m.limiter.bytesPerSecond*8/1e6)
	}
	switch {
	case interrupted:
		res.Quality = "interrupted"
		add("measurement interrupted before planned end; metrics cover measured window only")
	case res.Failures > 0:
		res.Quality = "partial"
	case m.upload && res.Samples < 2:
		res.Quality = "insufficient"
		add("only %d measured upload completion(s) in window; insufficient samples to infer throughput stability", res.Samples)
	case m.limiter != nil:
		res.Quality = "limited"
	case res.CV > unstableCV:
		res.Quality = "unstable"
		add("high temporal throughput variability (CV=%.2f across %d samples); stalls or rate fluctuations present", res.CV, res.Samples)
	default:
		res.Quality = "ok"
	}
	return res, nil
}
