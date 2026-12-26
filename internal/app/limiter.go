package app

import (
	"context"
	"math"
	"time"
)

const (
	bandwidthLimitBurst  = 20 * time.Millisecond
	bandwidthChunkWindow = 15 * time.Millisecond
)

// bandwidthLimiter is a concurrency-safe aggregate pacer shared by all workers
// for one transfer direction. token serializes access to next and is held across
// the pacing sleep so a cancelled waiter never commits unspent delay debt.
type bandwidthLimiter struct {
	bytesPerSecond float64
	token          chan struct{}
	next           time.Time
}

func newBandwidthLimiter(mbps float64) *bandwidthLimiter {
	if mbps <= 0 || math.IsNaN(mbps) || math.IsInf(mbps, 0) {
		return nil
	}
	return &bandwidthLimiter{
		bytesPerSecond: mbps * 1e6 / 8,
		token:          make(chan struct{}, 1),
	}
}

// chunk caps a read or write size to roughly 15 ms of allowance (min 1 byte).
// A nil limiter returns n unchanged with no extra work.
func (l *bandwidthLimiter) chunk(n int) int {
	if l == nil {
		return n
	}
	if n < 1 {
		n = 1
	}
	maxChunk := l.bytesPerSecond * bandwidthChunkWindow.Seconds()
	if maxChunk >= float64(n) {
		return n
	}
	if maxChunk < 1 {
		return 1
	}
	return int(maxChunk)
}

func (l *bandwidthLimiter) wait(ctx context.Context, bytes int) error {
	if l == nil || bytes <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	select {
	case l.token <- struct{}{}:
		defer func() { <-l.token }()
	case <-ctx.Done():
		return ctx.Err()
	}

	seconds := float64(bytes) / l.bytesPerSecond
	maxSeconds := float64(math.MaxInt64) / float64(time.Second)
	var duration time.Duration
	if seconds >= maxSeconds {
		duration = time.Duration(math.MaxInt64)
	} else {
		duration = time.Duration(math.Ceil(seconds * float64(time.Second)))
	}
	if duration < time.Nanosecond {
		duration = time.Nanosecond
	}

	now := time.Now()
	base := l.next
	if burstStart := now.Add(-bandwidthLimitBurst); base.Before(burstStart) {
		base = burstStart
	}
	ready := base.Add(duration)
	if delay := time.Until(ready); delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.next = ready
	return nil
}
