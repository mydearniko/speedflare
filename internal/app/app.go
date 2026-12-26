package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fatih/color"
	"github.com/mydearniko/speedflare/internal/client"
	"github.com/mydearniko/speedflare/internal/data"
	"github.com/mydearniko/speedflare/internal/location"
	"github.com/mydearniko/speedflare/internal/output"
)

const (
	speedTestWarmup      = 1500 * time.Millisecond
	speedTestMeasure     = 8 * time.Second
	speedTestHardTimeout = 30 * time.Second
	continuousWatchdog   = 30 * time.Second
	MaxWorkers           = 256
)

type TestMode uint8

const (
	TestModeDefault TestMode = iota
	TestModeUploadOnly
	TestModeDownloadOnly
	TestModeLatencyOnly
	TestModeBidirectional
)

type RunOptions struct {
	LatencyAttempts   int
	Workers           int
	SingleConnection  bool
	JSONOutput        bool
	SuppressIntro     bool
	HideIP            bool
	OriginIP          string
	Locations         []data.Location
	Mode              TestMode
	Continuous        bool
	DownloadLimitMbps float64
	UploadLimitMbps   float64
	Context           context.Context
}

func (m TestMode) runsLatency() bool {
	return m == TestModeDefault || m == TestModeLatencyOnly || m == TestModeBidirectional
}
func (m TestMode) runsDownload() bool {
	return m == TestModeDefault || m == TestModeDownloadOnly || m == TestModeBidirectional
}
func (m TestMode) runsUpload() bool {
	return m == TestModeDefault || m == TestModeUploadOnly || m == TestModeBidirectional
}

// throughputClient drops the setup-wide timeout; throughput lifetime is governed
// by explicit contexts and redirects are never followed.
func throughputClient(base *http.Client) *http.Client {
	c := http.Client{}
	if base != nil {
		c = *base
	}
	c.Timeout = 0
	c.Transport = throughputRoundTripper(c.Transport)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

func throughputRoundTripper(rt http.RoundTripper) http.RoundTripper {
	switch t := rt.(type) {
	case *http.Transport:
		return throughputTransport(t)
	case *client.BrowserTransport:
		if t == nil {
			return throughputTransport(nil)
		}
		clone := *t
		clone.Transport = throughputTransport(t.Transport)
		return &clone
	case nil:
		return throughputTransport(nil)
	default:
		return rt
	}
}

func throughputTransport(base *http.Transport) *http.Transport {
	if base == nil {
		base = http.DefaultTransport.(*http.Transport)
	}
	clone := base.Clone()
	clone.ForceAttemptHTTP2 = false
	clone.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	p := new(http.Protocols)
	p.SetHTTP1(true)
	clone.Protocols = p
	if clone.TLSClientConfig != nil {
		clone.TLSClientConfig.NextProtos = nil
	}
	return clone
}

func RunSpeedTest(c *http.Client, opts RunOptions) (*data.TestResult, error) {
	if opts.Workers > MaxWorkers {
		return nil, fmt.Errorf("workers (%d) exceed maximum %d", opts.Workers, MaxWorkers)
	}
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}
	trace, err := location.GetServerTraceContext(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("failed to get server info: %w", err)
	}
	locs := opts.Locations
	if len(locs) == 0 {
		if locs, err = location.FetchLocationsContext(ctx, c); err != nil {
			return nil, fmt.Errorf("failed to get locations: %w", err)
		}
	}
	server, err := location.FindServerInfo(trace["colo"], locs)
	if err != nil {
		return nil, err
	}
	server.IP = opts.OriginIP
	if !opts.SuppressIntro {
		output.PrintConnectionInfo(trace, server, opts.JSONOutput, opts.HideIP)
	}
	ip := trace["ip"]
	if opts.HideIP {
		ip = "---"
	}
	result := &data.TestResult{IP: ip, Server: server}
	if opts.Mode.runsLatency() {
		attempts := opts.LatencyAttempts
		if attempts <= 0 {
			attempts = 10
		}
		stats, err := measureLatency(ctx, c, attempts)
		if err != nil {
			return nil, fmt.Errorf("latency test failed: %w", err)
		}
		if err := output.PrintLatencyInfo(stats, opts.JSONOutput); err != nil {
			return nil, err
		}
		result.Latency = stats
	}
	if opts.Mode == TestModeLatencyOnly {
		return result, nil
	}
	if opts.Mode == TestModeBidirectional {
		result.Download, result.Upload, err = runTransfers(ctx, c, opts, true, true)
	} else {
		if opts.Mode.runsDownload() {
			result.Download, _, err = runTransfers(ctx, c, opts, true, false)
		}
		if err == nil && opts.Mode.runsUpload() {
			_, result.Upload, err = runTransfers(ctx, c, opts, false, true)
		}
	}
	if err != nil {
		return nil, err
	}

	idle := result.Latency
	downLabel := "Download"
	if result.Download.LoadedLatency != nil && result.Download.LoadedLatency == result.Upload.LoadedLatency {
		downLabel = "Bidirectional"
	}
	for _, item := range []struct {
		label string
		s     *data.Speed
	}{{downLabel, &result.Download}, {"Upload", &result.Upload}} {
		l := item.s.LoadedLatency
		if l == nil {
			continue
		}
		if idle.Method != "" && idle.Method == l.Method && idle.Samples > 0 && l.Samples > 0 {
			delta := l.Value - idle.Value
			l.DeltaMS = &delta
		}
		if opts.JSONOutput || (item.label == "Upload" && l == result.Download.LoadedLatency) {
			continue
		}
		extra := ""
		if l.DeltaMS != nil {
			extra = fmt.Sprintf(", Delta: %+.2f ms", *l.DeltaMS)
		}
		if _, err := fmt.Printf("%s %s loaded latency: %.2f ms (Jitter: %.2f ms%s)\n", color.New(color.FgGreen).SprintFunc()("✓"), item.label, l.Value, l.Jitter, extra); err != nil {
			return nil, err
		}
	}
	return result, nil
}

type liveRate struct {
	at    time.Time
	total int64
}

func (r *liveRate) next(m *meter, now time.Time) float64 {
	v, dt := m.total.Load(), now.Sub(r.at).Seconds()
	delta := v - r.total
	r.at, r.total = now, v
	if dt <= 0 || delta <= 0 {
		return 0
	}
	return float64(delta) * 8 / (dt * 1e6)
}

func printSpeedLine(name string, s data.Speed) error {
	if _, err := fmt.Printf("\r\033[K%s %s: %.2f Mbps (Used: %.2f MB)\n", color.New(color.FgGreen).SprintFunc()("✓"), name, s.Mbps, s.DataMB); err != nil {
		return err
	}
	if s.Quality != "" && s.Quality != "ok" {
		if _, err := fmt.Printf("  Quality: %s\n", s.Quality); err != nil {
			return err
		}
	}
	for _, w := range s.Warnings {
		if _, err := fmt.Printf("  Note: %s\n", w); err != nil {
			return err
		}
	}
	return nil
}

type direction struct {
	label       string
	upload      bool
	m           *meter
	wg          sync.WaitGroup
	measureDone chan struct{}
	warmCh      chan time.Duration
	firstFail   atomic.Pointer[string]
	lastN       int64
	lastAt      time.Time
}

// measurementWindow elongates a finite window past 8s only when the hard budget fits
// ~3 upload cycles of target duration plus setup hint h (capped at 1s for scheduling
// only) while reserving 2*target+h for an expected long POST tail. It never shrinks
// below 8s, avoiding short false "success" windows; hardCtx still caps the deadline.
func measurementWindow(overhead, remaining time.Duration) time.Duration {
	h := min(max(overhead, 0), time.Second)
	target := uploadTarget(h)
	return max(speedTestMeasure, min(3*(target+h), remaining-(2*target+h)))
}

func (d *direction) launch(workerCtx context.Context, c *http.Client, opts RunOptions, workers int, gate <-chan struct{}, stopAt *time.Time) {
	if d.upload {
		d.warmCh = make(chan time.Duration, workers)
	}
	d.measureDone = make(chan struct{})
	d.lastAt = time.Now()
	for range workers {
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			var err error
			if d.upload {
				var plan uploadPlan
				plan, err = warmUpload(workerCtx, c, d.m, opts.Continuous)
				if err != nil {
					plan.overhead = 0
				}
				d.warmCh <- plan.overhead
				if err == nil {
					select {
					case <-gate:
						err = uploadWorker(workerCtx, c, d.m, plan, *stopAt, opts.Continuous)
					case <-workerCtx.Done():
					}
				}
			} else {
				err = downloadWorker(workerCtx, c, d.m, opts.Continuous)
			}
			if err != nil && workerCtx.Err() == nil {
				d.m.failure(err)
				s := err.Error()
				d.firstFail.CompareAndSwap(nil, &s)
			}
		}()
	}
	go func() { d.wg.Wait(); close(d.measureDone) }()
}

func (d *direction) failErr() error {
	name := strings.ToLower(d.label)
	if p := d.firstFail.Load(); p != nil {
		return fmt.Errorf("all %s workers failed: %s", name, *p)
	}
	return fmt.Errorf("all %s workers failed", name)
}

func (d *direction) stalled(now time.Time) bool {
	var v int64
	if d.upload {
		v = d.m.confirmed.Load()
	} else {
		v = d.m.total.Load()
	}
	if v != d.lastN {
		d.lastN, d.lastAt = v, now
	}
	return now.Sub(d.lastAt) > continuousWatchdog
}

func runTransfers(ctx context.Context, base *http.Client, opts RunOptions, down, up bool) (dl, ul data.Speed, err error) {
	if !down && !up {
		return dl, ul, errors.New("no transfer direction requested")
	}
	if opts.Workers > MaxWorkers {
		return dl, ul, fmt.Errorf("workers (%d) exceed maximum %d", opts.Workers, MaxWorkers)
	}
	parent := ctx
	if parent == nil {
		parent = opts.Context
	}
	if parent == nil {
		parent = context.Background()
	}
	if base == nil {
		base = http.DefaultClient
	}
	workers := opts.Workers
	if opts.SingleConnection || workers < 1 {
		workers = 1
	}
	c := throughputClient(base)
	defer func() {
		switch t := c.Transport.(type) {
		case *http.Transport:
			t.CloseIdleConnections()
		case *client.BrowserTransport:
			if t != nil && t.Transport != nil {
				t.Transport.CloseIdleConnections()
			}
		}
	}()
	var dm, um *direction
	var dirs []*direction
	if down {
		dm = &direction{label: "Download", m: newMeter(workers, opts.DownloadLimitMbps)}
		dm.m.upload = false
		dirs = append(dirs, dm)
	}
	if up {
		um = &direction{label: "Upload", upload: true, m: newMeter(workers, opts.UploadLimitMbps)}
		um.m.upload = true
		dirs = append(dirs, um)
	}

	hardCtx := parent
	var hardC <-chan struct{}
	if !opts.Continuous {
		var hardCancel context.CancelFunc
		hardCtx, hardCancel = context.WithTimeout(parent, speedTestHardTimeout)
		defer hardCancel()
		hardC = hardCtx.Done()
	}
	workerCtx, workerCancel := context.WithCancel(hardCtx)
	defer workerCancel()

	gate := make(chan struct{})
	var stopTime time.Time
	for _, d := range dirs {
		d.launch(workerCtx, c, opts, workers, gate, &stopTime)
	}

	progressDone, uiExited := make(chan struct{}), make(chan struct{})
	now := time.Now()
	dlRate, ulRate := &liveRate{at: now}, &liveRate{at: now}
	go func() {
		defer close(uiExited)
		if down && up {
			output.BidirectionalProgressReporter(progressDone, opts.JSONOutput, func() (string, string) {
				t := time.Now()
				return fmt.Sprintf("%.2f Mbps (provisional)", dlRate.next(dm.m, t)), fmt.Sprintf("%.2f Mbps (provisional)", ulRate.next(um.m, t))
			})
			return
		}
		name, d, r := "Download:", dm, dlRate
		if !down {
			name, d, r = "Upload:", um, ulRate
		}
		output.ProgressReporter(name, progressDone, opts.JSONOutput, func() string {
			return fmt.Sprintf("%.2f Mbps (provisional)", r.next(d.m, time.Now()))
		})
	}()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	downReady, upReady := !down, !up
	warmLeft := workers
	var maxOverhead time.Duration
	var firstCh <-chan struct{}
	if down {
		firstCh = dm.m.first
	}
	var downDoneC, upDoneC <-chan struct{}
	var upWarmC <-chan time.Duration
	if down {
		downDoneC = dm.measureDone
	}
	if up {
		upDoneC, upWarmC = um.measureDone, um.warmCh
	}
	var warmupC, stopC <-chan time.Time
	var loadedCh chan *data.Stats
	var loadedCancel context.CancelFunc
	var runErr error
	var interrupted, finished, started bool

	for !finished && runErr == nil {
		select {
		case <-parent.Done():
			finished = true
		case <-hardC:
			finished = true
		case <-firstCh:
			firstCh, warmupC = nil, time.After(speedTestWarmup)
		case <-warmupC:
			warmupC, downReady = nil, true
		case h := <-upWarmC:
			if h > maxOverhead {
				maxOverhead = h
			}
			if warmLeft--; warmLeft == 0 {
				upWarmC, upReady = nil, true
			}
		case <-downDoneC:
			downDoneC = nil
			runErr = dm.failErr()
		case <-upDoneC:
			upDoneC = nil
			if opts.Continuous || !started || time.Now().Before(stopTime) {
				runErr = um.failErr()
			} else {
				finished = true
			}
		case <-stopC:
			stopC = nil
			if !up {
				finished = true
			}
		case <-ticker.C:
			t := time.Now()
			if started {
				for _, d := range dirs {
					d.m.sample(t)
				}
			}
			if opts.Continuous {
				for _, d := range dirs {
					if d.stalled(t) {
						runErr = fmt.Errorf("%s stalled: no progress for %s", strings.ToLower(d.label), continuousWatchdog)
						break
					}
				}
			}
		}
		if finished || runErr != nil {
			break
		}
		if !started && downReady && upReady {
			start := time.Now()
			for _, d := range dirs {
				d.m.begin(start)
			}
			sampleInterval := time.Second
			if down {
				sampleInterval = 250 * time.Millisecond
			}
			ticker.Reset(sampleInterval)
			if !opts.Continuous {
				deadline, _ := hardCtx.Deadline()
				stopTime = start.Add(measurementWindow(maxOverhead, deadline.Sub(start)))
				stopC = time.After(time.Until(stopTime))
			}
			close(gate)
			started = true
			if opts.Mode.runsLatency() && !opts.SingleConnection {
				loadedCtx, cancel := context.WithCancel(parent)
				loadedCancel = cancel
				loadedCh = make(chan *data.Stats, 1)
				go func() { loadedCh <- measureLoaded(loadedCtx, base) }()
			}
		}
	}

	if perr := parent.Err(); perr != nil {
		if opts.Continuous && started && errors.Is(perr, context.Canceled) {
			interrupted, runErr = true, nil
		} else {
			interrupted = false
			runErr = fmt.Errorf("interrupted: %w", context.Cause(parent))
		}
	} else if hardCtx.Err() != nil {
		interrupted = false
		runErr = fmt.Errorf("test stopped: %w", context.Cause(hardCtx))
	}

	end := time.Now()
	var resErr error
	if runErr == nil && started {
		if down {
			if dl, resErr = dm.m.result(end, interrupted); resErr != nil {
				resErr = fmt.Errorf("download: %w", resErr)
			}
		}
		if up && resErr == nil {
			if ul, resErr = um.m.result(end, interrupted); resErr != nil {
				resErr = fmt.Errorf("upload: %w", resErr)
			}
		}
	}
	workerCancel()
	if loadedCancel != nil {
		loadedCancel()
	}
	close(progressDone)
	<-uiExited
	for _, d := range dirs {
		<-d.measureDone
	}
	var loaded *data.Stats
	if loadedCancel != nil {
		loaded = <-loadedCh
	}
	if runErr != nil || !started {
		if runErr == nil {
			runErr = errors.New("stopped before measurement began")
		}
		return data.Speed{}, data.Speed{}, runErr
	}
	if resErr != nil {
		return data.Speed{}, data.Speed{}, resErr
	}
	if down {
		dl.LoadedLatency = loaded
	}
	if up {
		ul.LoadedLatency = loaded
	}
	if !opts.JSONOutput {
		if down {
			if err := printSpeedLine("Download", dl); err != nil {
				return data.Speed{}, data.Speed{}, err
			}
		}
		if up {
			if err := printSpeedLine("Upload", ul); err != nil {
				return data.Speed{}, data.Speed{}, err
			}
		}
	}
	return dl, ul, nil
}
