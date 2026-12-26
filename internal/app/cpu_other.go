//go:build !linux && !darwin && !freebsd && !openbsd && !windows

package app

import "time"

func processCPU() (time.Duration, bool) {
	return 0, false
}
