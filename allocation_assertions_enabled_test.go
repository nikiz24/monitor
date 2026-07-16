//go:build !checkptr_full

package monitor

import "testing"

func measuredAllocsPerRun(runs int, operation func()) (float64, bool) {
	return testing.AllocsPerRun(runs, operation), true
}
