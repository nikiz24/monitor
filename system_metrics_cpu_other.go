//go:build !linux

package monitor

import (
	"errors"
	"runtime"
)

func platformProcessCPUSeconds() (float64, error) {
	return 0, errors.New("process CPU time is unavailable on this platform")
}

func platformProcessCPULimitCores() float64 {
	return float64(runtime.GOMAXPROCS(0))
}
