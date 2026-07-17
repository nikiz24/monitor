package monitor

import "fmt"

// RegistryLimits bounds the transport-independent in-process registry.
type RegistryLimits struct {
	MaxStoredSeries        int
	MaxEstimatedStoreBytes int64
	MaxSnapshotSeries      int
	MaxSnapshotBytes       int64
	MaxLabelsPerSeries     int
	MaxLabelBytesPerSeries int
}

// DefaultRegistryLimits returns the limits used for zero-valued fields when
// registry limits are explicitly enabled.
func DefaultRegistryLimits() RegistryLimits {
	return RegistryLimits{
		MaxStoredSeries:        1_000_000,
		MaxEstimatedStoreBytes: 256 << 20,
		MaxSnapshotSeries:      1_000_000,
		MaxSnapshotBytes:       128 << 20,
		MaxLabelsPerSeries:     32,
		MaxLabelBytesPerSeries: 16 << 10,
	}
}

func normalizeRegistryLimits(limits *RegistryLimits) (RegistryLimits, error) {
	if limits == nil {
		return RegistryLimits{}, fmt.Errorf("registry limits cannot be nil")
	}
	if limits.MaxStoredSeries < 0 {
		return RegistryLimits{}, fmt.Errorf("registry max stored series cannot be negative")
	}
	if limits.MaxEstimatedStoreBytes < 0 {
		return RegistryLimits{}, fmt.Errorf("registry max estimated store bytes cannot be negative")
	}
	if limits.MaxSnapshotSeries < 0 {
		return RegistryLimits{}, fmt.Errorf("registry max snapshot series cannot be negative")
	}
	if limits.MaxSnapshotBytes < 0 {
		return RegistryLimits{}, fmt.Errorf("registry max snapshot bytes cannot be negative")
	}
	if limits.MaxLabelsPerSeries < 0 {
		return RegistryLimits{}, fmt.Errorf("registry max labels per series cannot be negative")
	}
	if limits.MaxLabelBytesPerSeries < 0 {
		return RegistryLimits{}, fmt.Errorf("registry max label bytes per series cannot be negative")
	}

	normalized := *limits
	defaults := DefaultRegistryLimits()
	if normalized.MaxStoredSeries == 0 {
		normalized.MaxStoredSeries = defaults.MaxStoredSeries
	}
	if normalized.MaxEstimatedStoreBytes == 0 {
		normalized.MaxEstimatedStoreBytes = defaults.MaxEstimatedStoreBytes
	}
	if normalized.MaxSnapshotSeries == 0 {
		normalized.MaxSnapshotSeries = defaults.MaxSnapshotSeries
	}
	if normalized.MaxSnapshotBytes == 0 {
		normalized.MaxSnapshotBytes = defaults.MaxSnapshotBytes
	}
	if normalized.MaxLabelsPerSeries == 0 {
		normalized.MaxLabelsPerSeries = defaults.MaxLabelsPerSeries
	}
	if normalized.MaxLabelBytesPerSeries == 0 {
		normalized.MaxLabelBytesPerSeries = defaults.MaxLabelBytesPerSeries
	}
	return normalized, nil
}

func minInt(left, right int) int {
	if left < right {
		return left
	}
	return right
}

func minInt64(left, right int64) int64 {
	if left < right {
		return left
	}
	return right
}
