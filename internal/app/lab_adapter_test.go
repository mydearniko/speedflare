//go:build measurement

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

func labMeasure(c *http.Client, p labCase) (speed float64, usedMB float64, begin, end time.Time, quality string, err error) {
	mode := TestModeDownloadOnly
	if p.up {
		mode = TestModeUploadOnly
	}
	dl, ul, err := runTransfers(context.Background(), c, RunOptions{
		Mode:             mode,
		Workers:          p.workers,
		SingleConnection: p.workers == 1,
		JSONOutput:       true,
	}, !p.up, p.up)
	s := dl
	if p.up {
		s = ul
	}
	warnings := s.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	b, merr := json.Marshal(map[string]any{
		"name":      p.name,
		"up":        p.up,
		"workers":   p.workers,
		"warnings":  warnings,
		"samples":   s.Samples,
		"cv":        s.CV,
		"cpu_cores": s.CPUCores,
	})
	if merr != nil {
		panic(fmt.Sprintf("lab: marshal DIAG for %s (up=%v): %v", p.name, p.up, merr))
	}
	if _, perr := fmt.Printf("DIAG %s\n", b); perr != nil {
		panic(fmt.Sprintf("lab: print DIAG for %s (up=%v): %v", p.name, p.up, perr))
	}
	return s.Mbps, s.DataMB, s.Start, s.End, s.Quality, err
}
