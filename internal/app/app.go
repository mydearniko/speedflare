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
		if l.Failed > 0 {
			extra += fmt.Sprintf(", %d failed probes", l.Failed)
		}
		if _, err := fmt.Printf("%s %s loaded latency: %.2f ms (Jitter: %.2f ms%s)\n", color.New(color.FgGreen).SprintFunc()("✓"), item.label, l.Value, l.Jitter, extra); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func formatAmount(value float64) string {
	if value > 0 && value < 0.005 {
		return "<0.01"
	}
	return fmt.Sprintf("%.2f", value)
}

// Render the same window and byte counters as the final result. Short tick
// deltas are misleading for bursty reads and infrequent POST confirmations.
func (d *direction) status(now time.Time) string {
	select {
	case <-d.gate: // publishes the measurement start, counter baseline and stop
	default:
		if !d.m.upload && d.m.total.Load() == 0 {
			return "waiting for first byte..."
		}
		return "warming up..."
	}
	if !d.stop.IsZero() && !now.Before(d.stop) {
		return "waiting for final responses..."
	}
	bytes := d.m.total.Load() - d.m.startTotal
	if d.m.upload {
		bytes = d.m.confirmed.Load() - d.m.startConfirmed
	}
	dt := now.Sub(d.m.start).Seconds()
	if bytes == 0 || dt <= 0 {
		if !d.m.upload {
			return "waiting for data..."
		}
		return "waiting for first confirmation..."
	}
	return formatAmount(float64(bytes)*8/(dt*1e6)) + " Mbps (provisional)"
}

func printSpeedLine(name string, s data.Speed) error {
	if _, err := fmt.Printf("\r\033[K%s %s: %s Mbps (Used: %s MB)\n", color.New(color.FgGreen).SprintFunc()("✓"), name, formatAmount(s.Mbps), formatAmount(s.DataMB)); err != nil {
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
	m           *meter
	measureDone chan struct{}
	gate        chan struct{}
	stop        time.Time
	firstFail   atomic.Pointer[string]
	lastN       int64
	lastAt      time.Time
}

// Reserve a long POST (twice the sizing target plus fixed overhead). Use the
// same allowance for stragglers once a worker has actually finished normally.
func uploadTailBudget(overhead time.Duration) time.Duration {
	h := min(max(overhead, 0), time.Second)
	return 2*uploadTarget(h) + h
}

// Aim for three upload cycles when the finite budget permits it.
func measurementWindow(overhead, remaining time.Duration) time.Duration {
	h := min(max(overhead, 0), time.Second)
	target := uploadTarget(h)
	return max(speedTestMeasure, min(3*(target+h), remaining-uploadTailBudget(h)))
}

func (d *direction) launch(ctx context.Context, run func(int) error) {
	var wg sync.WaitGroup
	d.measureDone = make(chan struct{})
	d.lastAt = time.Now()
	for i := range d.m.workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := run(i); err != nil && ctx.Err() == nil {
				d.m.failure(i, err)
				s := err.Error()
				d.firstFail.CompareAndSwap(nil, &s)
			}
		}()
	}
	go func() { wg.Wait(); close(d.measureDone) }()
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
	if d.m.upload {
		v = d.m.confirmed.Load()
	} else {
		d.m.cancelIdleDownloads(now)
		v = d.m.total.Load()
	}
	if v != d.lastN {
		d.lastN, d.lastAt = v, now
	}
	return now.Sub(d.lastAt) >= continuousWatchdog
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
	gate := make(chan struct{})
	if down {
		dm = &direction{label: "Download", gate: gate, m: newMeter(workers, opts.DownloadLimitMbps)}
		dm.m.downloads = make([]downloadStream, workers)
		dirs = append(dirs, dm)
	}
	if up {
		um = &direction{label: "Upload", gate: gate, m: newMeter(workers, opts.UploadLimitMbps)}
		um.m.upload = true
		dirs = append(dirs, um)
	}

	workerCtx, workerCancel := context.WithCancel(parent)
	defer workerCancel()
	var deadline time.Time
	var startLimit <-chan time.Time
	if !opts.Continuous {
		deadline = time.Now().Add(speedTestHardTimeout)
		if down {
			startLimit = time.After(speedTestHardTimeout - speedTestMeasure)
		}
	}
	if down {
		dm.launch(workerCtx, func(i int) error {
			return dm.m.downloads[i].run(workerCtx, c, dm.m, opts.Continuous)
		})
	}

	var upWarmC <-chan uploadPlan
	var warmLimit <-chan time.Time
	var firstFinished <-chan struct{}
	var stopWarm, stopUploads context.CancelFunc
	if up {
		var warmCtx context.Context
		postCtx := workerCtx
		if opts.Continuous {
			warmCtx, stopWarm = context.WithCancel(workerCtx)
		} else {
			// A single stuck probe must leave time for a full measurement and
			// its tail, even before we know the slowest worker's overhead.
			warmCtx, stopWarm = context.WithDeadline(workerCtx, deadline.Add(-speedTestMeasure-uploadTailBudget(time.Second)))
			postCtx, stopUploads = context.WithDeadline(workerCtx, deadline)
			defer stopUploads()
		}
		defer stopWarm()
		warm := make(chan uploadPlan, workers)
		first := make(chan struct{})
		var once sync.Once
		upWarmC, firstFinished = warm, first
		um.launch(workerCtx, func(int) error {
			plan, err := warmUpload(warmCtx, c, um.m, opts.Continuous)
			warm <- plan
			if err != nil {
				if warmCtx.Err() != nil {
					return errUploadWarmTimeout
				}
				return err
			}
			select {
			case <-workerCtx.Done():
				return workerCtx.Err()
			case <-gate:
			}
			err = uploadWorker(postCtx, c, um.m, plan, um.stop, opts.Continuous)
			if err == nil {
				once.Do(func() { close(first) })
			} else if postCtx.Err() != nil {
				return errUploadResponseTimeout
			}
			return err
		})
	}

	progressDone, uiExited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(uiExited)
		if down && up {
			output.BidirectionalProgressReporter(progressDone, opts.JSONOutput, func() (string, string) {
				t := time.Now()
				return dm.status(t), um.status(t)
			})
			return
		}
		d := dirs[0]
		output.ProgressReporter(d.label+":", progressDone, opts.JSONOutput, func() string {
			return d.status(time.Now())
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
	if down {
		downDoneC = dm.measureDone
	}
	if up {
		upDoneC = um.measureDone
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
		case <-startLimit:
			runErr = fmt.Errorf("download warm-up timed out before the measurement window: %w", context.DeadlineExceeded)
		case <-firstCh:
			firstCh, warmupC = nil, time.After(speedTestWarmup)
		case <-warmupC:
			warmupC, startLimit, downReady = nil, nil, true
		case plan := <-upWarmC:
			warmLeft--
			if plan.size > 0 {
				maxOverhead = max(maxOverhead, plan.overhead)
				// A ready stream is parked at the gate and cannot feed the
				// watchdog while another stream retries a stalled probe.
				if opts.Continuous && warmLeft > 0 && warmLimit == nil {
					warmLimit = time.After(uploadTailBudget(time.Second))
				}
			}
			if warmLeft == 0 {
				upWarmC, warmLimit, upReady = nil, nil, true
				if !downReady && !opts.Continuous {
					// A late first download byte must leave room for the POSTs
					// already calibrated for this shared window.
					startLimit = time.After(time.Until(deadline) - speedTestMeasure - uploadTailBudget(maxOverhead))
				}
			}
		case <-warmLimit:
			warmLimit = nil
			stopWarm()
		case <-downDoneC:
			downDoneC = nil
			runErr = dm.failErr()
		case <-upDoneC:
			upDoneC = nil
			if opts.Continuous || !started || um.m.fails == workers {
				runErr = um.failErr()
			} else {
				finished = true
			}
		case <-firstFinished:
			// Don't cut off a slow single stream or a whole slow path. Once a
			// worker has completed the window, bound the wait for its peers.
			firstFinished = nil
			stopC = time.After(uploadTailBudget(maxOverhead))
		case <-stopC:
			stopC = nil
			if up {
				stopUploads()
			} else {
				finished = true
			}
		case <-ticker.C:
			t := time.Now()
			if started && down {
				dm.m.sample(t)
			}
			if opts.Continuous {
				for _, d := range dirs {
					if d == um && upReady && !started {
						continue // upload is deliberately idle until download is ready
					}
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
				d.lastAt = start
			}
			sampleInterval := time.Second
			if down {
				sampleInterval = 250 * time.Millisecond
			}
			ticker.Reset(sampleInterval)
			if !opts.Continuous {
				if up {
					um.stop = start.Add(measurementWindow(maxOverhead, deadline.Sub(start)))
				} else {
					stopC = time.After(speedTestMeasure)
				}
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
	for _, d := range dirs {
		s := &dl
		if d.m.upload {
			s = &ul
		}
		s.LoadedLatency = loaded
		if loadedCancel != nil && loaded == nil {
			s.Warnings = append(s.Warnings, "loaded latency unavailable: no successful probes during measurement")
		}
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
