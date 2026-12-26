//go:build windows

package app

import (
	"syscall"
	"time"
)

func processCPU() (time.Duration, bool) {
	h, err := syscall.GetCurrentProcess()
	if err != nil {
		return 0, false
	}
	var creation, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return 0, false
	}
	kernel100 := uint64(kernel.HighDateTime)<<32 | uint64(kernel.LowDateTime)
	user100 := uint64(user.HighDateTime)<<32 | uint64(user.LowDateTime)
	return time.Duration((kernel100 + user100) * 100), true
}
