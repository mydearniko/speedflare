//go:build measurement

package app

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mydearniko/speedflare/internal/data"
)

func TestPartialLab(t *testing.T) {
	var dReqs, uReqs atomic.Int64
	down := func(w http.ResponseWriter, r *http.Request) {
		if dReqs.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		acStreamDown(w, r)
	}
	up := func(w http.ResponseWriter, r *http.Request) {
		if uReqs.Add(1) == 1 {
			_, _ = io.Copy(io.Discard, r.Body) // drain failed POST so client observes 503 cleanly
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		acHealthyUp(w, r)
	}
	c := acServer(t, acMux(down, up, nil))

	o := acOpts(TestModeDownloadOnly) // finite run without loaded-latency probe traffic
	o.Workers = 2
	o.Continuous = false
	o.DownloadLimitMbps = 5
	o.UploadLimitMbps = 5

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	dl, ul, err := runTransfers(ctx, c, o, true, true)
	if err != nil {
		t.Fatalf("runTransfers: %v", err)
	}
	for _, item := range []struct {
		name string
		s    data.Speed
	}{{"down", dl}, {"up", ul}} {
		s := item.s
		if s.Quality != "partial" || s.Failures != 1 {
			t.Fatalf("%s quality=%q failures=%d, want partial/1: %+v", item.name, s.Quality, s.Failures, s)
		}
		warn503 := false
		for _, w := range s.Warnings {
			if strings.Contains(w, "503") {
				warn503 = true
			}
		}
		if !warn503 {
			t.Fatalf("%s warnings missing 503: %v", item.name, s.Warnings)
		}
		if s.DurationMS <= 0 || !s.End.After(s.Start) || s.Mbps <= 0 {
			t.Fatalf("%s non-positive duration/speed: dur=%.1fms mbps=%.3f", item.name, s.DurationMS, s.Mbps)
		}
	}
	if !dl.Start.Equal(ul.Start) || !dl.End.Equal(ul.End) {
		t.Fatalf("windows differ: dl=[%v,%v] ul=[%v,%v]", dl.Start, dl.End, ul.Start, ul.End)
	}
	if dReqs.Load() < 2 || uReqs.Load() < 2 {
		t.Fatalf("expected post-503 requests in both directions: down=%d up=%d", dReqs.Load(), uReqs.Load())
	}
}
