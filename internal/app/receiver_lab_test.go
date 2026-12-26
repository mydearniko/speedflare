//go:build measurement

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const rlabMaxQ = 32 * 1024
const rlabSpoolMax = 32 * 1024 * 1024

type rlabLog struct {
	mu sync.Mutex
	ts []time.Time
	ns []int
}

func (l *rlabLog) add(n int) {
	if n > 0 {
		l.mu.Lock()
		l.ts = append(l.ts, time.Now())
		l.ns = append(l.ns, n)
		l.mu.Unlock()
	}
}

// integrate sums independent Read events in [begin, end) (never client counters).
func (l *rlabLog) integrate(begin, end time.Time) (n int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if end.After(begin) {
		for i, t := range l.ts {
			if !t.Before(begin) && t.Before(end) {
				n += int64(l.ns[i])
			}
		}
	}
	return n
}

type rlabPacer struct {
	mu      sync.Mutex
	epoch   time.Time
	nextT   float64
	base    float64
	pattern string
	unpaced bool
}

func rlabNewPacer(pattern string, rateMbps float64, epoch time.Time) *rlabPacer {
	return &rlabPacer{epoch: epoch, base: rateMbps * 1e6 / 8, pattern: pattern, unpaced: rateMbps <= 0 || math.IsNaN(rateMbps) || math.IsInf(rateMbps, 0)}
}

func (p *rlabPacer) rateAt(t float64) float64 {
	r := p.base
	switch p.pattern {
	case "burst":
		if t < 3 {
			r = math.Min(p.base*8, 1e8)
		}
	case "step":
		if t >= 5 {
			r *= 0.5
		}
	case "stall":
		if math.Mod(t, 1.5) >= 1 {
			r = 0
		} else {
			r *= 1.5
		}
	case "jitter":
		r *= math.Max(0, 1.2+math.Sin(17*t)+0.8*math.Cos(31*t+1.3)+0.5*math.Sin(7*t))
	}
	return r
}

// reserve books ~3ms (max 32KiB) of aggregate rate on a shared absolute schedule
// cursor (zero drift) and sleeps cancellably until release.
func (p *rlabPacer) reserve(ctx context.Context, maxLen int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if p.unpaced {
		return maxLen, nil
	}
	p.mu.Lock()
	t := max(p.nextT, time.Since(p.epoch).Seconds()-0.003)
	r := p.rateAt(t)
	for r <= 0 {
		t += 0.01
		r = p.rateAt(t)
	}
	q := min(max(64, int(r*0.003)), rlabMaxQ, maxLen)
	p.nextT = t + float64(q)/r
	nextT := p.nextT
	p.mu.Unlock()
	if d := time.Until(p.epoch.Add(time.Duration(nextT * float64(time.Second)))); d > 0 {
		tm := time.NewTimer(d)
		defer tm.Stop()
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-tm.C:
		}
	}
	return q, nil
}

func rlabDelay(ctx context.Context, d time.Duration) bool {
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-tm.C:
		return true
	}
}

func rlabSetBuf(c net.Conn, r, w int) {
	if tc, ok := c.(*net.TCPConn); ok {
		if r > 0 {
			_ = tc.SetReadBuffer(r)
		}
		if w > 0 {
			_ = tc.SetWriteBuffer(w)
		}
	}
}

type rlabLn struct {
	net.Listener
	r, w int
}

func (l *rlabLn) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	rlabSetBuf(c, l.r, l.w)
	return c, err
}

type rlabBody struct {
	io.ReadCloser
	l *rlabLog
}

func (b *rlabBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.l.add(n)
	return n, err
}

type rlabRT struct {
	base http.RoundTripper
	addr string
	dn   *rlabLog
}

func (rt *rlabRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/cdn-cgi/trace" {
		s := "ip=127.0.0.1\ncolo=LAB\nloc=US\ntls=TLSv1.3\nhttp=http/1.1\n"
		return &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader(s)), ContentLength: int64(len(s)), Request: req}, nil
	}
	if req.URL.Path != "/__up" && req.URL.Path != "/__down" {
		return nil, fmt.Errorf("lab: refusing non-test URL %s", req.URL)
	}
	r2 := req.Clone(req.Context())
	r2.URL.Scheme, r2.URL.Host, r2.Host, r2.RequestURI = "https", rt.addr, "", ""
	resp, err := rt.base.RoundTrip(r2)
	if err == nil && req.URL.Path == "/__down" {
		resp.Body = &rlabBody{resp.Body, rt.dn}
	}
	return resp, err
}

type rlabEnv struct {
	pattern string
	pacer   *rlabPacer
	up, dn  rlabLog
	// spoolIn counts bufferUp ingress r.Body.Read bytes only; independent of up/dn.
	spoolIn rlabLog
	spool   sync.Pool
	payload []byte
	srv     *httptest.Server
	tr      *http.Transport
	client  *http.Client
	cancel  context.CancelFunc
	closeOK sync.Once
}

func rlabNewEnv(p labCase) *rlabEnv {
	ctx, cancel := context.WithCancel(context.Background())
	e := &rlabEnv{pattern: p.pattern, pacer: rlabNewPacer(p.pattern, p.rate, time.Now()), payload: make([]byte, rlabMaxQ), cancel: cancel}
	e.spool.New = func() any { return make([]byte, rlabSpoolMax) }
	bw := map[string][2]int{"small": {32 * 1024, 32 * 1024}, "large": {4 * 1024 * 1024, 4 * 1024 * 1024}}[p.pattern]
	srv := httptest.NewUnstartedServer(http.HandlerFunc(e.handle))
	srv.EnableHTTP2 = false
	srv.Config.BaseContext = func(net.Listener) context.Context { return ctx }
	wg := os.Getenv("SPEEDFLARE_LAB_WG") == "1"
	if wg {
		ln, err := net.Listen("tcp4", "192.0.2.1:9443")
		if err != nil {
			panic(err)
		}
		_ = srv.Listener.Close()
		srv.Listener = ln
	}
	if bw[0] > 0 {
		srv.Listener = &rlabLn{srv.Listener, bw[0], bw[1]}
	}
	srv.StartTLS()
	e.srv = srv
	addr := srv.Listener.Addr().String()
	tlsCfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	if wg {
		tlsCfg.ServerName = "127.0.0.1"
	}
	tr := &http.Transport{TLSClientConfig: tlsCfg, ForceAttemptHTTP2: false, Proxy: nil, MaxIdleConns: 256, MaxIdleConnsPerHost: max(32, p.workers*2+16), IdleConnTimeout: 30 * time.Second, TLSHandshakeTimeout: 10 * time.Second}
	d := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	tr.DialContext = func(dctx context.Context, _, a string) (net.Conn, error) {
		if a != addr {
			return nil, fmt.Errorf("lab: blocked non-local dial %s", a)
		}
		netw, target := "tcp", addr
		if wg {
			netw, target = "tcp4", "192.0.2.2:8443"
		}
		c, err := d.DialContext(dctx, netw, target)
		if err == nil {
			rlabSetBuf(c, bw[0], bw[1])
		}
		return c, err
	}
	e.tr = tr
	e.client = &http.Client{Timeout: 0, Transport: &rlabRT{tr, addr, &e.dn}}
	return e
}

func (e *rlabEnv) close() {
	e.closeOK.Do(func() {
		e.cancel()
		e.tr.CloseIdleConnections()
		e.srv.CloseClientConnections()
		e.srv.Close()
	})
}

func (e *rlabEnv) handle(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.URL.Path == "/__up" {
		if e.pattern == "buffer" {
			e.bufferUp(w, r)
			return
		}
		buf := make([]byte, rlabMaxQ)
		remaining := r.ContentLength
		for remaining > 0 && ctx.Err() == nil {
			quantum, err := e.pacer.reserve(ctx, int(min(int64(len(buf)), remaining)))
			if err != nil {
				return
			}
			n, err := io.ReadFull(r.Body, buf[:quantum])
			e.up.add(n)
			remaining -= int64(n)
			if err != nil {
				http.Error(w, "incomplete upload", http.StatusBadRequest)
				return
			}
		}
		if remaining == 0 && ctx.Err() == nil && (e.pattern != "delay" || rlabDelay(ctx, 150*time.Millisecond)) {
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		}
		return
	}
	total, _ := strconv.ParseInt(r.URL.Query().Get("bytes"), 10, 64)
	total = min(max(total, 0), 1<<32)
	if total == 0 {
		total = 2147483648
	}
	if e.pattern == "delay" {
		if !rlabDelay(ctx, 150*time.Millisecond) {
			return
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
	for rem := total; rem > 0 && ctx.Err() == nil; {
		n, err := e.pacer.reserve(ctx, int(min(rem, rlabMaxQ)))
		if err != nil {
			return
		}
		if _, werr := w.Write(e.payload[:n]); werr != nil {
			return
		}
		w.(http.Flusher).Flush()
		rem -= int64(n)
	}
}

// bufferUp intentionally simulates a buffering intermediary before a paced sink:
// it first spools request bytes in memory, then drains the spool to io.Discard at
// the pacer's rate. It therefore uses two independent receiver-side counters:
//   - e.spoolIn logs ingress r.Body.Read events as bytes arrive from the client.
//   - e.up logs downstream paced-sink drain writes only (not ingress reads).
//
// The two event logs have independent timestamps and can diverge over a window:
// ingress may fill the spool early while sink delivery continues later. Independent
// reference Mbps keeps using downstream e.up bytes; spool_in_bytes is reported
// alongside it for the buffer case to expose ingress-vs-downstream differences.
func (e *rlabEnv) bufferUp(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sp := e.spool.Get().([]byte)[:rlabSpoolMax]
	defer e.spool.Put(sp)
	var filled int64
	for filled < rlabSpoolMax && ctx.Err() == nil {
		n, err := r.Body.Read(sp[filled:min(filled+rlabMaxQ, rlabSpoolMax)])
		e.spoolIn.add(n)
		filled += int64(n)
		if err != nil {
			break
		}
	}
	for pos := int64(0); pos < filled && ctx.Err() == nil; {
		n, err := e.pacer.reserve(ctx, int(min(filled-pos, rlabMaxQ)))
		if err != nil {
			return
		}
		n = int(min(int64(n), filled-pos))
		wn, _ := io.Discard.Write(sp[pos : pos+int64(n)])
		e.up.add(wn)
		pos += int64(wn)
	}
	if ctx.Err() != nil {
		return
	}
	if r.ContentLength != filled {
		http.Error(w, "incomplete upload", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusOK)
}

func TestReceiverLab(t *testing.T) {
	cases := labCases()
	if len(cases) == 0 {
		t.Fatal("lab integrity: empty labCases")
	}
	for _, tc := range cases {
		p := tc
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			w0 := time.Now()
			env := rlabNewEnv(p)
			defer env.close()
			speed, usedMB, begin, end, quality, merr := labMeasure(env.client, p)
			env.close()

			var rb int64
			var durS, ref float64
			errS := ""
			if merr != nil {
				errS = merr.Error()
			}
			noWindow := begin.IsZero() || end.IsZero() || !end.After(begin)
			if !noWindow {
				durS = end.Sub(begin).Seconds()
				lg := &env.dn
				if p.up {
					lg = &env.up
				}
				rb = lg.integrate(begin, end)
				ref = float64(rb) * 8 / (durS * 1e6)
			} else if errS == "" {
				errS = "lab: invalid measurement window"
			}
			if errS != "" && (quality == "" || quality == "ok" || quality == "baseline") {
				quality = "error"
			}
			if quality == "" {
				quality = "ok"
			}
			nonFinite := false
			for _, v := range []*float64{&speed, &ref, &usedMB, &durS} {
				if math.IsNaN(*v) || math.IsInf(*v, 0) {
					nonFinite = true
					*v = 0
					quality = "invalid"
					if errS == "" {
						errS = "lab: non-finite measurement value"
					}
				}
			}
			row := map[string]any{"name": p.name, "up": p.up, "mbps": speed, "reference": ref, "received_bytes": rb, "used_mb": usedMB, "duration_s": durS, "wall_s": time.Since(w0).Seconds(), "quality": quality, "error": errS}
			if p.pattern == "buffer" {
				// Ingress spool bytes only; received_bytes/reference stay downstream e.up.
				row["spool_in_bytes"] = env.spoolIn.integrate(begin, end)
			}
			b, _ := json.Marshal(row)
			fmt.Printf("LAB %s\n", b)

			// Judge every emitted row only after its LAB JSON line is printed.
			var invalid []string
			if errS != "" || quality == "error" || quality == "failed" {
				invalid = append(invalid, fmt.Sprintf("error (quality=%s, error=%q)", quality, errS))
			}
			if noWindow || durS <= 0 || quality == "no-window" {
				invalid = append(invalid, "invalid measurement window (no-window)")
			}
			if speed <= 0 || ref <= 0 {
				invalid = append(invalid, fmt.Sprintf("nonpositive rate/reference (mbps=%g, reference=%g)", speed, ref))
			}
			if rb <= 0 {
				invalid = append(invalid, fmt.Sprintf("no received data (received_bytes=%d)", rb))
			}
			if nonFinite || quality == "invalid" {
				invalid = append(invalid, "invalid/non-finite measurement value")
			}
			if len(invalid) > 0 {
				t.Error(fmt.Sprintf("invalid lab row %s (up=%v): %s", p.name, p.up, strings.Join(invalid, "; ")))
				return
			}
			if quality == "fallback" {
				// Nonzero fallback is preserved as a warning, not a row failure.
				t.Logf("warning: lab row %s (up=%v) used fallback estimator/window with nonzero result (mbps=%.3f, reference=%.3f, duration_s=%.3f)", p.name, p.up, speed, ref, durS)
			}
		})
	}
}
