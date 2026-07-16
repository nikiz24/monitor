package monitor

import (
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"
)

// PrometheusExporterConfig configures the optional Prometheus pull exporter.
type PrometheusExporterConfig struct {
	ListenAddress          string
	Path                   string
	SnapshotCacheTTL       time.Duration
	MaxConcurrentScrapes   int
	MaxStoredSeries        int
	MaxEstimatedStoreBytes int64
	MaxSnapshotBytes       int64
	MaxLabelsPerSeries     int
	MaxLabelBytesPerSeries int
	RemoteWriteBatchSeries int
	ReadHeaderTimeout      time.Duration
	WriteTimeout           time.Duration
	IdleTimeout            time.Duration
	ShutdownTimeout        time.Duration
}

func normalizeExporterConfig(config *PrometheusExporterConfig) (PrometheusExporterConfig, error) {
	if config == nil {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter config cannot be nil")
	}

	normalized := *config
	normalized.ListenAddress = strings.TrimSpace(normalized.ListenAddress)
	if normalized.ListenAddress == "" {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter listen address cannot be empty")
	}

	if normalized.Path == "" {
		normalized.Path = "/metrics"
	}
	if !path.IsAbs(normalized.Path) || path.Clean(normalized.Path) != normalized.Path {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter path must be absolute and clean")
	}
	if (&url.URL{Path: normalized.Path}).EscapedPath() != normalized.Path {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter path must be a canonical literal ASCII path")
	}

	if normalized.SnapshotCacheTTL < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter snapshot cache TTL cannot be negative")
	}
	if normalized.MaxConcurrentScrapes < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter max concurrent scrapes cannot be negative")
	}
	if normalized.MaxStoredSeries < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter max stored series cannot be negative")
	}
	if normalized.MaxEstimatedStoreBytes < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter max estimated store bytes cannot be negative")
	}
	if normalized.MaxSnapshotBytes < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter max snapshot bytes cannot be negative")
	}
	if normalized.MaxLabelsPerSeries < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter max labels per series cannot be negative")
	}
	if normalized.MaxLabelBytesPerSeries < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter max label bytes per series cannot be negative")
	}
	if normalized.RemoteWriteBatchSeries < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter remote write batch series cannot be negative")
	}
	if normalized.ReadHeaderTimeout < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter read header timeout cannot be negative")
	}
	if normalized.WriteTimeout < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter write timeout cannot be negative")
	}
	if normalized.IdleTimeout < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter idle timeout cannot be negative")
	}
	if normalized.ShutdownTimeout < 0 {
		return PrometheusExporterConfig{}, fmt.Errorf("prometheus exporter shutdown timeout cannot be negative")
	}

	if normalized.SnapshotCacheTTL == 0 {
		normalized.SnapshotCacheTTL = time.Second
	}
	if normalized.MaxConcurrentScrapes == 0 {
		normalized.MaxConcurrentScrapes = 4
	}
	if normalized.MaxStoredSeries == 0 {
		normalized.MaxStoredSeries = 1_000_000
	}
	if normalized.MaxEstimatedStoreBytes == 0 {
		normalized.MaxEstimatedStoreBytes = 256 << 20
	}
	if normalized.MaxSnapshotBytes == 0 {
		normalized.MaxSnapshotBytes = 128 << 20
	}
	if normalized.MaxLabelsPerSeries == 0 {
		normalized.MaxLabelsPerSeries = 32
	}
	if normalized.MaxLabelBytesPerSeries == 0 {
		normalized.MaxLabelBytesPerSeries = 16 << 10
	}
	if normalized.RemoteWriteBatchSeries == 0 {
		normalized.RemoteWriteBatchSeries = 10_000
	}
	if normalized.ReadHeaderTimeout == 0 {
		normalized.ReadHeaderTimeout = 5 * time.Second
	}
	if normalized.WriteTimeout == 0 {
		normalized.WriteTimeout = 10 * time.Second
	}
	if normalized.IdleTimeout == 0 {
		normalized.IdleTimeout = 60 * time.Second
	}
	if normalized.ShutdownTimeout == 0 {
		normalized.ShutdownTimeout = 10 * time.Second
	}

	return normalized, nil
}
