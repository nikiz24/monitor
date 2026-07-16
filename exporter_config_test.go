package monitor

import (
	"testing"
	"time"
)

func TestPrometheusExporterConfigDefaults(t *testing.T) {
	cfg, err := normalizeExporterConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Path != "/metrics" || cfg.SnapshotCacheTTL != time.Second {
		t.Fatalf("unexpected path/ttl: %q %s", cfg.Path, cfg.SnapshotCacheTTL)
	}
	if cfg.MaxConcurrentScrapes != 4 || cfg.MaxStoredSeries != 1_000_000 {
		t.Fatalf("unexpected concurrency/series: %d %d", cfg.MaxConcurrentScrapes, cfg.MaxStoredSeries)
	}
	if cfg.MaxEstimatedStoreBytes != 256<<20 || cfg.MaxSnapshotBytes != 128<<20 {
		t.Fatalf("unexpected byte limits: %d %d", cfg.MaxEstimatedStoreBytes, cfg.MaxSnapshotBytes)
	}
	if cfg.MaxLabelsPerSeries != 32 || cfg.MaxLabelBytesPerSeries != 16<<10 {
		t.Fatalf("unexpected label limits: %d %d", cfg.MaxLabelsPerSeries, cfg.MaxLabelBytesPerSeries)
	}
	if cfg.RemoteWriteBatchSeries != 10_000 {
		t.Fatalf("batch size = %d", cfg.RemoteWriteBatchSeries)
	}
	if cfg.ReadHeaderTimeout != 5*time.Second || cfg.WriteTimeout != 10*time.Second ||
		cfg.IdleTimeout != 60*time.Second || cfg.ShutdownTimeout != 10*time.Second {
		t.Fatalf("unexpected HTTP timeouts: %s %s %s %s", cfg.ReadHeaderTimeout, cfg.WriteTimeout, cfg.IdleTimeout, cfg.ShutdownTimeout)
	}
}

func TestPrometheusExporterConfigRejectsMissingAddressAndNegativeLimit(t *testing.T) {
	for _, cfg := range []*PrometheusExporterConfig{
		nil,
		{},
		{ListenAddress: " \t"},
		{ListenAddress: "127.0.0.1:0", MaxConcurrentScrapes: -1},
		{ListenAddress: "127.0.0.1:0", MaxSnapshotBytes: -1},
		{ListenAddress: "127.0.0.1:0", SnapshotCacheTTL: -1},
		{ListenAddress: "127.0.0.1:0", ReadHeaderTimeout: -1},
		{ListenAddress: "127.0.0.1:0", WriteTimeout: -1},
		{ListenAddress: "127.0.0.1:0", IdleTimeout: -1},
		{ListenAddress: "127.0.0.1:0", ShutdownTimeout: -1},
		{ListenAddress: "127.0.0.1:0", MaxStoredSeries: -1},
		{ListenAddress: "127.0.0.1:0", MaxEstimatedStoreBytes: -1},
		{ListenAddress: "127.0.0.1:0", MaxLabelsPerSeries: -1},
		{ListenAddress: "127.0.0.1:0", MaxLabelBytesPerSeries: -1},
		{ListenAddress: "127.0.0.1:0", RemoteWriteBatchSeries: -1},
	} {
		if _, err := normalizeExporterConfig(cfg); err == nil {
			t.Fatalf("normalizeExporterConfig(%+v) succeeded", cfg)
		}
	}
}

func TestPrometheusExporterConfigRejectsInvalidPath(t *testing.T) {
	for _, path := range []string{"metrics", "/metrics/../metrics", "/metrics/"} {
		cfg := &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0", Path: path}
		if _, err := normalizeExporterConfig(cfg); err == nil {
			t.Fatalf("normalizeExporterConfig accepted path %q", path)
		}
	}
}

func TestPrometheusExporterConfigRequiresCanonicalLiteralRawPath(t *testing.T) {
	for _, invalidPath := range []string{
		"/metrics%2Ftenant",
		"/métrics",
		"/metrics tenant",
		"/metrics?tenant=one",
		"/metrics#fragment",
		"/metrics\tcontrol",
	} {
		t.Run(invalidPath, func(t *testing.T) {
			cfg := &PrometheusExporterConfig{ListenAddress: "127.0.0.1:0", Path: invalidPath}
			if _, err := normalizeExporterConfig(cfg); err == nil {
				t.Fatalf("normalizeExporterConfig accepted unreachable raw path %q", invalidPath)
			}
		})
	}

	for _, validPath := range []string{"/metrics/v1", "/metrics-v1._~"} {
		t.Run(validPath, func(t *testing.T) {
			cfg, err := normalizeExporterConfig(&PrometheusExporterConfig{ListenAddress: "127.0.0.1:0", Path: validPath})
			if err != nil {
				t.Fatalf("normalizeExporterConfig rejected canonical literal path %q: %v", validPath, err)
			}
			if cfg.Path != validPath {
				t.Fatalf("normalized path = %q, want %q", cfg.Path, validPath)
			}
		})
	}
}

func TestNewManagerKeepsPrometheusExporterDisabledByDefault(t *testing.T) {
	mgr, err := NewManager(Config{ServiceName: "test", InstanceIP: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg := mgr.(*managerImpl).exporterConfig; cfg != nil {
		t.Fatalf("exporter config = %+v, want nil", cfg)
	}
}

func TestNewManagerNormalizesPrometheusExporterConfigWithoutMutatingCaller(t *testing.T) {
	exporterCfg := &PrometheusExporterConfig{ListenAddress: " 127.0.0.1:0 "}
	mgr, err := NewManager(Config{
		ServiceName:        "test",
		InstanceIP:         "127.0.0.1",
		PrometheusExporter: exporterCfg,
	})
	if err != nil {
		t.Fatal(err)
	}

	got := mgr.(*managerImpl).exporterConfig
	if got == nil {
		t.Fatal("exporter config is nil")
	}
	if got == exporterCfg {
		t.Fatal("manager retained caller's exporter config pointer")
	}
	if got.ListenAddress != "127.0.0.1:0" || got.Path != "/metrics" {
		t.Fatalf("unexpected normalized config: %+v", got)
	}
	if exporterCfg.ListenAddress != " 127.0.0.1:0 " || exporterCfg.Path != "" {
		t.Fatalf("caller config was mutated: %+v", exporterCfg)
	}
}

func TestNewManagerRejectsInvalidPrometheusExporterConfig(t *testing.T) {
	_, err := NewManager(Config{
		ServiceName:        "test",
		InstanceIP:         "127.0.0.1",
		PrometheusExporter: &PrometheusExporterConfig{},
	})
	if err == nil {
		t.Fatal("NewManager accepted invalid exporter config")
	}
}
