package app

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

func TestNewBandwidthLimiterTreatsZeroAsUnlimited(t *testing.T) {
	for _, value := range []float64{0, -1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if limiter := newBandwidthLimiter(value); limiter != nil {
			t.Fatalf("expected %v Mbps to disable limiting", value)
		}
	}
}

func TestBandwidthLimiterCapsAggregateConcurrentRate(t *testing.T) {
	const (
		limitMbps  = 8.0 // 1 MB/s
		chunkBytes = 20_000
		chunks     = 6
	)

	limiter := newBandwidthLimiter(limitMbps)
	start := time.Now()
	done := make(chan error, chunks)
	for range chunks {
		go func() {
			done <- limiter.wait(context.Background(), chunkBytes)
		}()
	}
	for range chunks {
		if err := <-done; err != nil {
			t.Fatalf("unexpected limiter error: %v", err)
		}
	}

	elapsed := time.Since(start)
	// 120 KB at 1 MB/s takes 120 ms. The limiter permits a 20 ms initial
	// burst, so completing materially sooner than 100 ms would exceed the cap.
	if elapsed < 90*time.Millisecond {
		t.Fatalf("aggregate limit was exceeded: completed in %v", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("limiter took unexpectedly long: %v", elapsed)
	}
}

func TestBandwidthLimiterWaitStopsOnContextCancellation(t *testing.T) {
	limiter := newBandwidthLimiter(0.008) // 1 KB/s
	ctx, cancel := context.WithCancel(context.Background())

	result := make(chan error, 1)
	go func() {
		result <- limiter.wait(ctx, 10_000)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context cancellation, got %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("limiter did not stop promptly after cancellation")
	}
}

func TestBandwidthLimiterChunkCapsAndNil(t *testing.T) {
	var nilLimiter *bandwidthLimiter
	if got := nilLimiter.chunk(65_536); got != 65_536 {
		t.Fatalf("nil limiter chunk = %d, want 65536", got)
	}
	if err := nilLimiter.wait(context.Background(), 65_536); err != nil {
		t.Fatalf("nil limiter wait error: %v", err)
	}
	allocs := testing.AllocsPerRun(50, func() {
		_ = nilLimiter.chunk(1024)
		_ = nilLimiter.wait(context.Background(), 1024)
	})
	if allocs != 0 {
		t.Fatalf("nil limiter allocated per chunk: %v", allocs)
	}

	slow := newBandwidthLimiter(0.008) // 1000 B/s -> 15 bytes per 15 ms
	if got := slow.chunk(65_536); got < 10 || got > 20 {
		t.Fatalf("slow chunk = %d, want ~10-20 bytes", got)
	}
	if got := slow.chunk(3); got != 3 {
		t.Fatalf("small request chunk = %d, want 3", got)
	}
	for _, n := range []int{0, -10} {
		if got := slow.chunk(n); got != 1 {
			t.Fatalf("chunk(%d) = %d, want min 1", n, got)
		}
	}
	tiny := newBandwidthLimiter(1e-6) // 0.125 B/s
	if got := tiny.chunk(4096); got != 1 {
		t.Fatalf("tiny rate chunk = %d, want 1", got)
	}
	huge := newBandwidthLimiter(1e300)
	maxInt := int(^uint(0) >> 1)
	if got := huge.chunk(maxInt); got != maxInt {
		t.Fatalf("huge rate chunk overflowed: got %d, want %d", got, maxInt)
	}
}

func TestBandwidthLimiterSlowCapAggregate(t *testing.T) {
	limiter := newBandwidthLimiter(0.16) // 20 KB/s -> 300 B per 15 ms
	const workers, rounds = 3, 4
	var wg sync.WaitGroup
	start := time.Now()
	errs := make(chan error, workers*rounds)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range rounds {
				n := limiter.chunk(4096)
				if n < 200 || n > 400 {
					errs <- errors.New("chunk size outside 10-20 ms allowance")
					return
				}
				errs <- limiter.wait(context.Background(), n)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	// 3600 B at 20 KB/s = 180 ms of allowance minus at most 20 ms burst.
	elapsed := time.Since(start)
	if elapsed < 130*time.Millisecond {
		t.Fatalf("slow aggregate cap exceeded: %v", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("slow aggregate cap too slow: %v", elapsed)
	}
}

func TestBandwidthLimiterHugeDebtOverflowWaitsUntilCancel(t *testing.T) {
	limiter := newBandwidthLimiter(1e-300) // bytesPerSecond ~1.25e-295 -> Inf seconds
	maxInt := int(^uint(0) >> 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- limiter.wait(ctx, maxInt) }()
	time.Sleep(25 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation for overflowing duration, got %v", err)
		}
		if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
			t.Fatalf("overflowed duration returned early after %v", elapsed)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("overflowing duration did not stop on cancel")
	}
}

func TestBandwidthLimiterCancelledWaitLeavesNoDebt(t *testing.T) {
	limiter := newBandwidthLimiter(0.008) // 1000 B/s
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()

	aDone := make(chan error, 1)
	go func() { aDone <- limiter.wait(ctxA, 1_000_000) }() // 1000 s of debt
	time.Sleep(20 * time.Millisecond)

	// B queues behind A with a small 180 ms request; C queues and cancels.
	bDone := make(chan error, 1)
	go func() { bDone <- limiter.wait(context.Background(), 180) }()
	ctxC, cancelC := context.WithCancel(context.Background())
	cDone := make(chan error, 1)
	go func() { cDone <- limiter.wait(ctxC, 500) }()
	time.Sleep(10 * time.Millisecond)
	cancelC()
	cancelA()

	select {
	case err := <-aDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("A: expected context.Canceled, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("A did not return promptly on cancel")
	}
	select {
	case err := <-cDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("C: expected context.Canceled while queued, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("C did not cancel promptly while queued on token")
	}

	select {
	case err := <-bDone:
		if err != nil {
			t.Fatalf("B: unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("B blocked behind debt left by cancelled A")
	}
}
