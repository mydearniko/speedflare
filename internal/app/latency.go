package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"time"

	"github.com/mydearniko/speedflare/internal/data"
)

const (
	latencyProbeURL     = "https://speed.cloudflare.com/cdn-cgi/trace"
	latencyMethod       = "http-trace"
	latencyProbeTimeout = 15 * time.Second
	latencyMaxBody      = 4096
)

// latencySummary keeps constant-space stats with adjacent-delta jitter.
type latencySummary struct {
	n, failed         int
	sum, min, max     float64
	jitterSum, prevMS float64
}

func (s *latencySummary) add(ms float64) {
	if s.n == 0 || ms < s.min {
		s.min = ms
	}
	if s.n == 0 || ms > s.max {
		s.max = ms
	}
	if s.n > 0 {
		s.jitterSum += math.Abs(ms - s.prevMS)
	}
	s.prevMS, s.sum, s.n = ms, s.sum+ms, s.n+1
}

func (s *latencySummary) stats() *data.Stats {
	if s.n == 0 {
		return nil
	}
	jitter := 0.0
	if s.n > 1 {
		jitter = s.jitterSum / float64(s.n-1)
	}
	return &data.Stats{Value: s.sum / float64(s.n), Jitter: jitter, Min: s.min, Max: s.max, Method: latencyMethod, Samples: s.n, Failed: s.failed}
}

func probeLatency(ctx context.Context, c *http.Client) (float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var mu sync.Mutex
	var start, firstByte time.Time
	record := func(dst *time.Time) {
		mu.Lock()
		*dst = time.Now()
		mu.Unlock()
	}
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { record(&start) }, GotFirstResponseByte: func() { record(&firstByte) }}
	ctx, cancel := context.WithTimeout(ctx, latencyProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, latencyProbeURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Cache-Control", "no-cache")
	client := *c
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, latencyMaxBody+1))
	closeErr := resp.Body.Close()
	mu.Lock()
	s0, b0 := start, firstByte
	mu.Unlock()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("latency probe returned status %d", resp.StatusCode)
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type"))), "text/html") || readErr != nil || closeErr != nil || len(body) == 0 || len(body) > latencyMaxBody {
		return 0, errors.New("invalid latency probe body or content type")
	}
	if s0.IsZero() || b0.IsZero() || b0.Sub(s0) <= 0 {
		return 0, errors.New("invalid httptrace latency sample")
	}
	return float64(b0.Sub(s0)) / float64(time.Millisecond), nil
}

func measureLatency(ctx context.Context, c *http.Client, attempts int) (data.Stats, error) {
	if c == nil || attempts <= 0 {
		return data.Stats{}, fmt.Errorf("invalid latency arguments: attempts=%d", attempts)
	}
	var s latencySummary
	var lastErr error
	for range attempts {
		ms, err := probeLatency(ctx, c)
		if err != nil {
			if ctx.Err() != nil {
				return data.Stats{}, ctx.Err()
			}
			s.failed++
			lastErr = err
			continue
		}
		s.add(ms)
	}
	if err := ctx.Err(); err != nil {
		return data.Stats{}, err
	}
	if s.n == 0 {
		return data.Stats{Method: latencyMethod, Failed: s.failed}, fmt.Errorf("all %d latency attempts failed: %w", attempts, lastErr)
	}
	return *s.stats(), nil
}

func measureLoaded(ctx context.Context, c *http.Client) *data.Stats {
	if ctx == nil || c == nil || ctx.Err() != nil {
		return nil
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var s latencySummary
	for ctx.Err() == nil {
		ms, err := probeLatency(ctx, c)
		if err != nil && ctx.Err() == nil {
			s.failed++
		} else if err == nil {
			s.add(ms)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return s.stats()
}
