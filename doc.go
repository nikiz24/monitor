// Package monitor provides a lightweight metrics collection SDK for Go
// applications with Prometheus Remote Write and an optional HTTP pull exporter.
//
// Design goals:
//   - Minimal overhead and allocations for hot paths
//   - Thread-safe primitives built with atomic operations
//   - Bounded memory with TTL and max-series limits for labeled counters
//   - Consistent Prometheus labels across push and pull
//
// Push-only usage remains the default:
//
//	config := monitor.Config{
//	  Namespace:           "myapp",
//	  Subsystem:           "prod",
//	  ServiceName:         "service",
//	  RemoteWriteURL:      "http://prometheus:9090/api/v1/write",
//	  RemoteWriteInterval: 15 * time.Second,
//	}
//
//	if err := monitor.Init(config); err != nil {
//	  log.Fatal(err)
//	}
//	defer monitor.Shutdown()
//
//	monitor.IncrementCounter("requests_total")
//	monitor.SetLabeledCounter("connections", 42, "type", "websocket")
//	monitor.ObserveHistogram("response_time", 0.123)
//
// To enable the pull exporter, set PrometheusExporter explicitly:
//
//	cfg := monitor.Config{
//	  Namespace: "myapp", Subsystem: "prod", ServiceName: "api",
//	  RemoteWriteURL: "http://prometheus:9090/api/v1/write",
//	  RemoteWriteInterval: 15 * time.Second,
//	  PrometheusExporter: &monitor.PrometheusExporterConfig{
//	    ListenAddress: ":9091",
//	    Path:          "/metrics",
//	  },
//	}
//
// Push and pull may run together, but must not deliver to the same logical
// backend: the SDK does not deduplicate or transactionally coordinate them.
package monitor
