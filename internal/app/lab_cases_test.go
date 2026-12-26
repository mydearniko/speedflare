//go:build measurement

package app

import (
	"fmt"
	"os"
	"strconv"
)

type labCase struct {
	name    string
	up      bool
	rate    float64
	workers int
	pattern string
}

func labCases() []labCase {
	mode := os.Getenv("SPEEDFLARE_LAB")
	switch mode {
	case "stress":
		return []labCase{
			{name: "burst-down-25", up: false, rate: 25, workers: 1, pattern: "burst"},
			{name: "burst-up-50", up: true, rate: 50, workers: 1, pattern: "burst"},
			{name: "step-down-10", up: false, rate: 10, workers: 1, pattern: "step"},
			{name: "step-up-25", up: true, rate: 25, workers: 1, pattern: "step"},
			{name: "stall-down-5", up: false, rate: 5, workers: 1, pattern: "stall"},
			{name: "stall-up-10", up: true, rate: 10, workers: 1, pattern: "stall"},
			{name: "buffer-up-25", up: true, rate: 25, workers: 1, pattern: "buffer"},
			{name: "jitter-down-50", up: false, rate: 50, workers: 1, pattern: "jitter"},
			{name: "jitter-up-25", up: true, rate: 25, workers: 1, pattern: "jitter"},
			{name: "small-down-100", up: false, rate: 100, workers: 1, pattern: "small"},
			{name: "small-up-50", up: true, rate: 50, workers: 1, pattern: "small"},
			{name: "large-down-250", up: false, rate: 250, workers: 1, pattern: "large"},
			{name: "large-up-100", up: true, rate: 100, workers: 1, pattern: "large"},
			{name: "delay-down-500", up: false, rate: 500, workers: 1, pattern: "delay"},
			{name: "delay-up-250", up: true, rate: 250, workers: 1, pattern: "delay"},
			{name: "asym-down-0.5", up: false, rate: 0.5, workers: 1, pattern: ""},
			{name: "asym-up-0.5", up: true, rate: 0.5, workers: 1, pattern: ""},
			{name: "asym-up-2", up: true, rate: 2, workers: 1, pattern: ""},
		}
	case "net":
		workers := 1
		name := "net"
		if raw, ok := os.LookupEnv("SPEEDFLARE_LAB_WORKERS"); ok {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > 256 {
				panic(fmt.Sprintf("lab: invalid SPEEDFLARE_LAB_WORKERS=%q (want integer 1..256)", raw))
			}
			workers = n
			name = fmt.Sprintf("net-w%d", workers)
		}
		return []labCase{
			{name: name, up: true, rate: 0, workers: workers, pattern: ""},
			{name: name, up: false, rate: 0, workers: workers, pattern: ""},
		}
	case "fast":
		return []labCase{
			{name: "fast-1000", up: true, rate: 1000, workers: 1, pattern: ""},
			{name: "fast-1000", up: false, rate: 1000, workers: 1, pattern: ""},
			{name: "fast-2500", up: true, rate: 2500, workers: 1, pattern: ""},
			{name: "fast-2500", up: false, rate: 2500, workers: 1, pattern: ""},
			{name: "fast-5000", up: true, rate: 5000, workers: 1, pattern: ""},
			{name: "fast-5000", up: false, rate: 5000, workers: 1, pattern: ""},
			{name: "fast-10000", up: true, rate: 10000, workers: 1, pattern: ""},
			{name: "fast-10000", up: false, rate: 10000, workers: 1, pattern: ""},
			{name: "fast-25000", up: true, rate: 25000, workers: 3, pattern: ""},
			{name: "fast-25000", up: false, rate: 25000, workers: 3, pattern: ""},
		}
	case "constrained":
		return []labCase{
			{name: "constrained", up: true, rate: 0, workers: 6, pattern: ""},
			{name: "constrained", up: false, rate: 0, workers: 6, pattern: ""},
			{name: "multi6-0.1", up: true, rate: 0.1, workers: 6, pattern: ""},
			{name: "multi6-0.1", up: false, rate: 0.1, workers: 6, pattern: ""},
		}
	case "":
		return []labCase{
			{name: "single-0.1", up: true, rate: 0.1, workers: 1, pattern: ""},
			{name: "single-0.1", up: false, rate: 0.1, workers: 1, pattern: ""},
			{name: "single-1", up: true, rate: 1, workers: 1, pattern: ""},
			{name: "single-1", up: false, rate: 1, workers: 1, pattern: ""},
			{name: "single-10", up: true, rate: 10, workers: 1, pattern: ""},
			{name: "single-10", up: false, rate: 10, workers: 1, pattern: ""},
			{name: "single-50", up: true, rate: 50, workers: 1, pattern: ""},
			{name: "single-50", up: false, rate: 50, workers: 1, pattern: ""},
			{name: "multi3-5", up: true, rate: 5, workers: 3, pattern: ""},
			{name: "multi3-5", up: false, rate: 5, workers: 3, pattern: ""},
			{name: "multi3-25", up: true, rate: 25, workers: 3, pattern: ""},
			{name: "multi3-25", up: false, rate: 25, workers: 3, pattern: ""},
			{name: "hold-2", up: true, rate: 2, workers: 1, pattern: ""},
			{name: "hold-17", up: false, rate: 17, workers: 1, pattern: ""},
			{name: "hold-100", up: false, rate: 100, workers: 1, pattern: ""},
		}
	default:
		panic("lab: unknown SPEEDFLARE_LAB=" + mode)
	}
}
