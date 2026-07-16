//go:build checkptr_full

package monitor

func measuredAllocsPerRun(_ int, operation func()) (float64, bool) {
	operation()
	return -1, false
}
