package app

import (
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

var meterT0 = time.Unix(1700000000, 0)

func TestMeterCountersAndPoP(t *testing.T) {
	m := newMeter(2, 50)
	if m.workers != 2 || m.limiter == nil || m.limiter.bytesPerSecond != 6.25e6 {
		t.Fatalf("unexpected meter config: %+v", m)
	}
	m.offered(100)
	if m.total.Load() != 100 || m.confirmed.Load() != 0 {
		t.Fatalf("offered counters: total=%d confirmed=%d", m.total.Load(), m.confirmed.Load())
	}
	m.accepted(80, 100*time.Millisecond)
	if m.confirmed.Load() != 80 || m.total.Load() != 100 {
		t.Fatalf("accepted counters: total=%d confirmed=%d", m.total.Load(), m.confirmed.Load())
	}
	select {
	case <-m.first:
		t.Fatal("offered must not close first")
	default:
	}
	d := newMeter(1, 0)
	d.received(500)
	<-d.first
	d.received(300)
	if d.limiter != nil || d.total.Load() != 800 {
		t.Fatalf("download counters wrong: limiter=%v total=%d", d.limiter, d.total.Load())
	}
	m.response(http.Header{"Cf-Ray": []string{"9f8e7d6c5b4a3210-SJC"}})
	m.response(http.Header{"Cf-Ray": []string{"0123456789abcdef-SJC"}})
	m.response(http.Header{"Cf-Ray": []string{"0123456789abcdef-fra"}})
	m.response(http.Header{"Cf-Ray": []string{"no-dash"}})
	m.response(http.Header{"Cf-Ray": []string{"0123456789abcdef-AB"}})
	m.response(http.Header{"Cf-Ray": []string{"0123456789abcdef-ABCD"}})
	m.response(http.Header{"Cf-Ray": []string{"0123456789abcdef-1A2"}})
	m.response(http.Header{"Cf-Ray": []string{"SJC"}})
	if m.popFirst != "SJC" || m.popLast != "FRA" || m.popChanges != 1 {
		t.Fatalf("PoP tracking wrong: %q %q %d", m.popFirst, m.popLast, m.popChanges)
	}
}

func TestMeterUploadConfirmedOnlyAndWarmupExcluded(t *testing.T) {
	m := newMeter(2, 0)
	m.upload = true
	m.offered(5_000_000)
	m.accepted(5_000_000, time.Second) // warmup: excluded from MeasuredBytes
	m.begin(meterT0)
	for range 4 {
		m.offered(10_000_000)
		m.accepted(10_000_000, time.Second)
	}
	m.offered(15_000_000) // unconfirmed/in-flight: included in total DataMB, not MeasuredBytes
	m.sample(meterT0.Add(time.Second))
	end := meterT0.Add(2 * time.Second)
	s, err := m.result(end, false)
	if err != nil || s.MeasuredBytes != 40_000_000 || s.DataMB != 60 || math.Abs(s.Mbps-160) > 1e-9 || s.DurationMS != 2000 || !s.Start.Equal(meterT0) || !s.End.Equal(end) {
		t.Fatalf("bad upload metrics: %+v err=%v", s, err)
	}
	if s.Samples != 4 || s.CV > 1e-9 || s.Quality != "ok" {
		t.Fatalf("wall ticks polluted upload stats: samples=%d cv=%f q=%s", s.Samples, s.CV, s.Quality)
	}
	if w := strings.Join(s.Warnings, " "); !strings.Contains(w, "buffering") || !strings.Contains(w, "confirmed 40.00 MB") {
		t.Fatalf("missing buffering diagnostic or diagnostic used DataMB instead of measured: %v", s.Warnings)
	}
}

func TestMeterNoFallbackFailedAndShortWindow(t *testing.T) {
	m := newMeter(2, 0)
	m.upload = true
	m.begin(meterT0)
	m.offered(50_000_000)
	if _, err := m.result(meterT0.Add(2*time.Second), false); err == nil {
		t.Fatal("must not fall back to generated offered bytes")
	}
	d := newMeter(1, 0)
	d.begin(meterT0)
	d.received(10_000_000)
	if _, err := d.result(meterT0.Add(499*time.Millisecond), false); err == nil {
		t.Fatal("window <500ms must error")
	}
	if _, err := d.result(meterT0, false); err == nil {
		t.Fatal("zero elapsed must error")
	}
	g := newMeter(1, 0)
	g.upload = true
	g.begin(meterT0)
	g.offered(20_000_000)
	g.failure(0, errors.New("connection reset"))
	if _, err := g.result(meterT0.Add(2*time.Second), false); err == nil {
		t.Fatal("generated-only and all workers failed must error")
	}
	p := newMeter(2, 0)
	p.begin(meterT0)
	p.received(25_000_000)
	p.failure(0, errors.New("upload HTTP status 503"))
	p.retry(errors.New("download HTTP status 429"))
	s, err := p.result(meterT0.Add(2*time.Second), false)
	if err != nil || s.Quality != "partial" || s.Failures != 1 || s.Retries != 1 || math.Abs(s.Mbps-100) > 1e-9 {
		t.Fatalf("partial failure wrong: %+v err=%v", s, err)
	}
	if j := strings.Join(s.Warnings, " "); !strings.Contains(j, "503") || !strings.Contains(j, "429") || !strings.Contains(j, "limiting") {
		t.Fatalf("HTTP status codes and limiting hints not explicit: %v", s.Warnings)
	}
}

func TestMeterWarmFailuresSafeWarningsAndSparseUpload(t *testing.T) {
	m := newMeter(2, 50)
	m.failure(0, errors.New("dial tcp 10.20.30.40:8443: connect: connection refused key=secret-token"))
	m.retry(errors.New("download HTTP status 429"))
	m.begin(meterT0)
	m.received(25_000_000)
	s, err := m.result(meterT0.Add(2*time.Second), false)
	if err != nil || s.Quality != "partial" || s.Failures != 1 || s.Retries != 1 || s.MeasuredBytes != 25_000_000 {
		t.Fatalf("warmup failure not flagged partial or discarded: %+v err=%v", s, err)
	}
	j := strings.Join(s.Warnings, " ")
	if strings.Contains(j, "10.20.30.40") || strings.Contains(j, "secret-token") {
		t.Fatalf("raw address or credential leaked in warnings: %v", s.Warnings)
	}
	if !strings.Contains(j, "connection refused") || !strings.Contains(j, "429") || !strings.Contains(j, "limiting") || !strings.Contains(j, "cap of 50 Mbps") || strings.Contains(j, "50.0 Mbps") {
		t.Fatalf("missing sanitized reason, status hint, or %%g cap on partial: %v", s.Warnings)
	}

	mAllFail := newMeter(2, 0)
	mAllFail.begin(meterT0)
	mAllFail.received(10_000_000)
	mAllFail.failure(0, io.EOF)
	mAllFail.failure(1, errors.New("read tcp 172.16.5.5:443: i/o timeout"))
	if s, err := mAllFail.result(meterT0.Add(2*time.Second), false); err == nil || s.Failures != 2 {
		t.Fatalf("all workers failed after traffic must error: %+v err=%v", s, err)
	}

	m2 := newMeter(2, 50)
	m2.begin(meterT0)
	m2.received(10_000_000)
	m2.retry(io.EOF)
	m2.failure(1, errors.New("read tcp 172.16.5.5:443: i/o timeout"))
	s2, err := m2.result(meterT0.Add(2*time.Second), true)
	if err != nil || s2.Quality != "interrupted" || s2.Retries != 1 || s2.Failures != 1 {
		t.Fatalf("interrupted must take priority over partial: %+v err=%v", s2, err)
	}
	j2 := strings.Join(s2.Warnings, " ")
	if !strings.Contains(j2, "EOF") || !strings.Contains(j2, "timeout") || strings.Contains(j2, "172.16.5.5") || !strings.Contains(j2, "cap of 50 Mbps") {
		t.Fatalf("interrupted warnings not sanitized or missing %%g cap: %v", s2.Warnings)
	}

	u := newMeter(1, 0)
	u.upload = true
	u.begin(meterT0)
	u.offered(12_500_000)
	u.accepted(12_500_000, time.Second)
	su, err := u.result(meterT0.Add(2*time.Second), false)
	if err != nil || su.Quality != "insufficient" || su.MeasuredBytes != 12_500_000 || math.Abs(su.Mbps-50) > 1e-9 {
		t.Fatalf("sparse upload goodput discarded or wrong quality: %+v err=%v", su, err)
	}
	if w := strings.Join(su.Warnings, " "); !strings.Contains(w, "stability") || !strings.Contains(w, "insufficient") {
		t.Fatalf("sparse upload warning lacks stability explanation: %v", su.Warnings)
	}
}

func TestMeterDownloadTimeWeightedStallsAndFlags(t *testing.T) {
	m := newMeter(1, 0)
	m.begin(meterT0)
	m.received(12_500_000) // 100 Mbps for 1s
	m.sample(meterT0.Add(time.Second))
	m.sample(meterT0.Add(5 * time.Second)) // 4s stall with real dt=4s
	m.received(12_500_000)                 // final 1s at 100 Mbps via result tail
	s, err := m.result(meterT0.Add(6*time.Second), false)
	if err != nil || s.MeasuredBytes != 25_000_000 || math.Abs(s.Mbps-100.0/3) > 1e-9 || s.Samples != 3 {
		t.Fatalf("stall metrics wrong: %+v err=%v", s, err)
	}
	if math.Abs(s.CV-math.Sqrt2) > 1e-6 || s.Quality != "unstable" {
		t.Fatalf("want CV=sqrt(2) unstable, got cv=%f q=%s", s.CV, s.Quality)
	}
	u := newMeter(1, 100)
	u.begin(meterT0)
	for i := 1; i <= 5; i++ {
		u.received(12_500_000)
		u.sample(meterT0.Add(time.Duration(i) * time.Second))
	}
	if s, err := u.result(meterT0.Add(5*time.Second), false); err != nil || math.Abs(s.Mbps-100) > 1e-9 || s.Quality != "limited" {
		t.Fatalf("capped steady stream should be limited: %+v err=%v", s, err)
	}
	s, err = u.result(meterT0.Add(5*time.Second), true)
	if err != nil || s.Quality != "interrupted" || s.CPUCores < 0 {
		t.Fatalf("continuous interruption wrong: %+v err=%v", s, err)
	}
}

func TestMeterUploadRampingDiagnostic(t *testing.T) {
	m := newMeter(1, 0)
	m.upload = true
	m.ramping.Store(true)
	m.begin(meterT0)
	for range 4 {
		m.offered(10_000_000)
		m.accepted(10_000_000, time.Second)
	}
	s, err := m.result(meterT0.Add(4*time.Second), false)
	if err != nil || s.Quality != "ok" || math.Abs(s.Mbps-80) > 1e-9 {
		t.Fatalf("ramping warning must not change metrics or ok quality: %+v err=%v", s, err)
	}
	w := strings.Join(s.Warnings, " ")
	if !strings.Contains(w, "upload calibration did not settle") || !strings.Contains(w, "request size still growing") || !strings.Contains(w, "underfilled") {
		t.Fatalf("missing upload ramping diagnostic warning: %v", s.Warnings)
	}

	m.limiter = newBandwidthLimiter(50)
	s, err = m.result(meterT0.Add(4*time.Second), false)
	if err != nil || s.Quality != "limited" {
		t.Fatalf("ramping warning must not override limited quality: %+v err=%v", s, err)
	}
	if !strings.Contains(strings.Join(s.Warnings, " "), "underfilled") {
		t.Fatalf("ramping warning suppressed on limited result: %v", s.Warnings)
	}

	settled := newMeter(1, 0)
	settled.upload = true
	settled.begin(meterT0)
	for range 4 {
		settled.offered(10_000_000)
		settled.accepted(10_000_000, time.Second)
	}
	ss, err := settled.result(meterT0.Add(4*time.Second), false)
	if err != nil || strings.Contains(strings.Join(ss.Warnings, " "), "underfilled") {
		t.Fatalf("settled upload must not warn about underfilled path: %+v warnings=%v err=%v", ss, ss.Warnings, err)
	}

	d := newMeter(1, 0)
	d.ramping.Store(true)
	d.begin(meterT0)
	d.received(12_500_000)
	d.sample(meterT0.Add(time.Second))
	d.received(12_500_000)
	ds, err := d.result(meterT0.Add(2*time.Second), false)
	if err != nil || ds.Quality != "ok" || strings.Contains(strings.Join(ds.Warnings, " "), "underfilled") {
		t.Fatalf("download meter must not emit upload ramping warning: %+v warnings=%v err=%v", ds, ds.Warnings, err)
	}
}

func TestMeterTwoToOneHalvingUnstable(t *testing.T) {
	d := newMeter(1, 0)
	d.begin(meterT0)
	d.received(25_000_000) // 200 Mbps for 1s
	d.sample(meterT0.Add(time.Second))
	d.received(12_500_000) // 100 Mbps for 1s (2:1 halving)
	ds, err := d.result(meterT0.Add(2*time.Second), false)
	if err != nil {
		t.Fatalf("download halving result error: %v", err)
	}
	if math.Abs(ds.Mbps-150) > 1e-9 {
		t.Fatalf("download weighted Mbps changed by sampling: got %.6f want 150", ds.Mbps)
	}
	if math.Abs(ds.CV-1.0/3.0) > 1e-9 || ds.Quality != "unstable" || ds.Samples != 2 {
		t.Fatalf("download 2:1 halving should be unstable (CV=1/3 > 0.25, previously missed at 0.5): cv=%f q=%s samples=%d", ds.CV, ds.Quality, ds.Samples)
	}
	if !strings.Contains(strings.Join(ds.Warnings, " "), "high temporal throughput variability") {
		t.Fatalf("missing variability warning on unstable download: %v", ds.Warnings)
	}

	u := newMeter(1, 0)
	u.upload = true
	u.begin(meterT0)
	u.offered(25_000_000) // 200 Mbps POST for 1s
	u.accepted(25_000_000, time.Second)
	u.offered(12_500_000) // 100 Mbps POST for 1s (2:1 halving)
	u.accepted(12_500_000, time.Second)
	us, err := u.result(meterT0.Add(2*time.Second), false)
	if err != nil {
		t.Fatalf("upload halving result error: %v", err)
	}
	if math.Abs(us.Mbps-150) > 1e-9 {
		t.Fatalf("upload weighted Mbps wrong: got %.6f want 150", us.Mbps)
	}
	if math.Abs(us.CV-1.0/3.0) > 1e-9 || us.Quality != "unstable" || us.Samples != 2 {
		t.Fatalf("upload 2:1 halving should be unstable: cv=%f q=%s samples=%d", us.CV, us.Quality, us.Samples)
	}
}

func TestMeterLowJitterStaysOK(t *testing.T) {
	// Rates 104, 97, 103, 96 Mbps: all within +/-4% (spread <10%), CV ~0.035.
	rates := []int64{13_000_000, 12_125_000, 12_875_000, 12_000_000}
	d := newMeter(1, 0)
	d.begin(meterT0)
	for i, n := range rates {
		d.received(int(n))
		d.sample(meterT0.Add(time.Duration(i+1) * time.Second))
	}
	ds, err := d.result(meterT0.Add(4*time.Second), false)
	if err != nil || ds.Quality != "ok" || ds.CV >= 0.1 || math.Abs(ds.Mbps-100) > 1e-9 {
		t.Fatalf("download <10%% jitter must stay ok with ~100 Mbps: %+v err=%v", ds, err)
	}

	u := newMeter(1, 0)
	u.upload = true
	u.begin(meterT0)
	for _, n := range rates {
		u.offered(int(n))
		u.accepted(n, time.Second)
	}
	us, err := u.result(meterT0.Add(4*time.Second), false)
	if err != nil || us.Quality != "ok" || us.CV >= 0.1 || math.Abs(us.Mbps-100) > 1e-9 {
		t.Fatalf("upload <10%% jitter must stay ok with ~100 Mbps: %+v err=%v", us, err)
	}
}
