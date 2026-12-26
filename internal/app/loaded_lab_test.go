//go:build measurement

package app

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/mydearniko/speedflare/internal/data"
)

const labTraceBody = "fl=123abc\nh=speed.cloudflare.com\nip=127.0.0.1\nts=1735200000.000\nvisit_scheme=https\nuag=speedflare-lab\ncolo=LAX\nsliver=none\nhttp=http/1.1\nloc=US\ntls=TLSv1.3\nsni=plaintext\nwarp=off\ngateway=off\n"

func mustLab(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func newLoadedLab(t *testing.T, asym bool) (*http.Client, *rlabEnv) {
	t.Helper()
	env := &rlabEnv{payload: make([]byte, rlabMaxQ), pacer: rlabNewPacer("", 0, time.Now())}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cdn-cgi/trace" {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, labTraceBody)
			return
		}
		env.handle(w, r)
	}))
	t.Cleanup(srv.Close)
	srv.EnableHTTP2 = false
	if asym {
		ln, err := net.Listen("tcp4", "127.0.0.1:9443")
		mustLab(t, err == nil, "listen 127.0.0.1:9443: %v", err)
		_ = srv.Listener.Close()
		srv.Listener = ln
	}
	srv.StartTLS()
	t.Cleanup(srv.CloseClientConnections)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig.ServerName = "127.0.0.1"
	addr := srv.Listener.Addr().String()
	d := &net.Dialer{Timeout: 5 * time.Second}
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) { return d.DialContext(ctx, "tcp4", addr) }
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}, env
}

func runLoadedLab(t *testing.T, c *http.Client, env *rlabEnv, opts RunOptions, down, up bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle, err := measureLatency(ctx, c, 5)
	mustLab(t, err == nil && idle.Samples > 0, "idle latency: n=%d err=%v", idle.Samples, err)
	limit := 60 * time.Second
	if opts.Continuous {
		tm := time.AfterFunc(65*time.Second, cancel)
		defer tm.Stop()
		limit = 110 * time.Second
	}
	var dl, ul data.Speed
	done := make(chan struct{})
	go func() { defer close(done); dl, ul, err = runTransfers(ctx, c, opts, down, up) }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("deadlock: runTransfers still running after %v", limit)
	}
	mustLab(t, err == nil, "runTransfers: %v", err)
	mustLab(t, !down || (dl.LoadedLatency != nil && dl.LoadedLatency.Samples > 0), "down loaded samples: %+v", dl.LoadedLatency)
	mustLab(t, !up || (ul.LoadedLatency != nil && ul.LoadedLatency.Samples > 0), "up loaded samples: %+v", ul.LoadedLatency)
	ll := dl.LoadedLatency
	if up {
		ll = ul.LoadedLatency
	}
	srvPost := env.up.integrate(ul.Start, ul.End)
	t.Logf("idle=%.2fms (jitter=%.2fms n=%d) loaded=%.2fms (jitter=%.2fms n=%d) delta=%.2fms", idle.Value, idle.Jitter, idle.Samples, ll.Value, ll.Jitter, ll.Samples, ll.Value-idle.Value)
	t.Logf("down=%.3fMbps (%s dur=%.1fms bytes=%d) up=%.3fMbps (%s dur=%.1fms bytes=%d) serverPOST=%dB postGap=%dB", dl.Mbps, dl.Quality, dl.DurationMS, dl.MeasuredBytes, ul.Mbps, ul.Quality, ul.DurationMS, ul.MeasuredBytes, srvPost, srvPost-ul.MeasuredBytes)
	mustLab(t, !down || (dl.MeasuredBytes > 0 && dl.DurationMS > 0 && dl.Quality != "insufficient"), "bad down: %+v", dl)
	mustLab(t, !up || (ul.MeasuredBytes > 0 && ul.DurationMS > 0 && ul.Quality != "insufficient"), "bad up: %+v", ul)
	mustLab(t, !opts.Continuous || (dl.Quality == "interrupted" && ul.Quality == "interrupted"), "soak not interrupted: %s/%s", dl.Quality, ul.Quality)
	mustLab(t, !down || opts.DownloadLimitMbps <= 0 || dl.Mbps <= opts.DownloadLimitMbps*1.05, "down cap exceeded: %.3f > %.3f", dl.Mbps, opts.DownloadLimitMbps)
	mustLab(t, !up || opts.UploadLimitMbps <= 0 || ul.Mbps <= opts.UploadLimitMbps*1.05, "up cap exceeded: %.3f > %.3f", ul.Mbps, opts.UploadLimitMbps)
	mustLab(t, !(down && up) || (dl.Start.Equal(ul.Start) && dl.End.Equal(ul.End)), "bidi boundaries: dl=[%v,%v] ul=[%v,%v]", dl.Start, dl.End, ul.Start, ul.End)
	mustLab(t, !up || opts.Continuous || srvPost == ul.MeasuredBytes, "finite POST mismatch: server=%d measured=%d", srvPost, ul.MeasuredBytes)
}

func TestLoadedLab(t *testing.T) {
	asym := os.Getenv("SPEEDFLARE_ASYM") == "1"
	for _, name := range []string{"down", "up", "bidi"} {
		t.Run(name, func(t *testing.T) {
			c, env := newLoadedLab(t, asym)
			dlCap, upCap := 50.0, 20.0
			if asym {
				dlCap, upCap = 0, 0
			}
			opts := RunOptions{Mode: TestModeDefault, Workers: 2, JSONOutput: true, LatencyAttempts: 5, DownloadLimitMbps: dlCap, UploadLimitMbps: upCap}
			runLoadedLab(t, c, env, opts, name != "up", name != "down")
		})
	}
}

func TestDuplexSoak(t *testing.T) {
	if os.Getenv("SPEEDFLARE_SOAK") != "1" {
		t.Skip("set SPEEDFLARE_SOAK=1 to run duplex soak")
	}
	c, env := newLoadedLab(t, os.Getenv("SPEEDFLARE_ASYM") == "1")
	opts := RunOptions{Mode: TestModeDefault, Workers: 2, JSONOutput: true, LatencyAttempts: 5, Continuous: true, DownloadLimitMbps: 6, UploadLimitMbps: 2}
	runLoadedLab(t, c, env, opts, true, true)
}
