package monitor

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
)

// SystemMetricsCollector collects basic system metrics
type SystemMetricsCollector struct {
	BaseCollector
}

type systemSampleAppender func(name string, value float64, metricType MetricType) error

// NewSystemMetricsCollector creates a new system metrics collector
func NewSystemMetricsCollector(logger *zap.Logger) *SystemMetricsCollector {
	return &SystemMetricsCollector{
		BaseCollector: NewBaseCollector("system", logger),
	}
}

// Collect implements Collector interface
func (s *SystemMetricsCollector) Collect() []Metric {
	now := time.Now()
	var metrics []Metric
	_ = s.collectTo(func(name string, value float64, metricType MetricType) error {
		metrics = append(metrics, Metric{
			Name:       name,
			Value:      value,
			Labels:     map[string]string{},
			MetricType: metricType,
			Timestamp:  now,
		})
		return nil
	})
	return metrics
}

func (s *SystemMetricsCollector) collectTo(appendSample systemSampleAppender) error {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	samples := []struct {
		name       string
		value      float64
		metricType MetricType
	}{
		{name: "memory_alloc_bytes", value: float64(ms.Alloc), metricType: Gauge},
		{name: "memory_sys_bytes", value: float64(ms.Sys), metricType: Gauge},
		{name: "memory_heap_alloc_bytes", value: float64(ms.HeapAlloc), metricType: Gauge},
		{name: "memory_heap_inuse_bytes", value: float64(ms.HeapInuse), metricType: Gauge},
		{name: "memory_heap_sys_bytes", value: float64(ms.HeapSys), metricType: Gauge},
		{name: "memory_stack_inuse_bytes", value: float64(ms.StackInuse), metricType: Gauge},
		{name: "memory_stack_sys_bytes", value: float64(ms.StackSys), metricType: Gauge},
		{name: "goroutines_num", value: float64(runtime.NumGoroutine()), metricType: Gauge},
		{name: "gc_runs_total", value: float64(ms.NumGC), metricType: Counter},
		{name: "gc_pause_total_ns", value: float64(ms.PauseTotalNs), metricType: Counter},
	}
	for _, sample := range samples {
		if err := appendSample(sample.name, sample.value, sample.metricType); err != nil {
			return err
		}
	}
	if rss := getProcessRSS(); rss > 0 {
		if err := appendSample("memory_rss_bytes", float64(rss), Gauge); err != nil {
			return err
		}
	}
	if fdCount := getOpenFileDescriptors(); fdCount > 0 {
		if err := appendSample("file_descriptors_num", float64(fdCount), Gauge); err != nil {
			return err
		}
	}
	return nil
}

// CollectTo appends system metrics directly to a snapshot.
func (s *SystemMetricsCollector) CollectTo(app SnapshotAppender) error {
	if capacityAppender, ok := app.(snapshotCapacityAppender); ok {
		// RSS and FD samples are optional; reserve only the unconditional lower bound.
		if err := capacityAppender.reserveSnapshotCapacity(snapshotCapacityHint{sampleCount: 10, familyCount: 10}); err != nil {
			return err
		}
	}
	return s.collectTo(func(name string, value float64, metricType MetricType) error {
		return app.AppendScalar(name, metricType, value, nil)
	})
}

// RegisterSystemMetricsCollector registers the system metrics collector with the global monitor
func RegisterSystemMetricsCollector(logger *zap.Logger) error {
	manager := getGlobalManager()
	if manager == nil {
		return fmt.Errorf("global monitor is not initialized")
	}
	if impl, ok := manager.(*managerImpl); ok {
		return impl.registerSystemMetricsCollector(logger)
	}

	collector := NewSystemMetricsCollector(logger)
	if registrar, ok := manager.(CheckedCollectorRegistrar); ok {
		return registrar.RegisterCollectorChecked(collector)
	}
	manager.RegisterCollector(collector)
	return nil
}

// GCStats represents garbage collection statistics
type GCStats struct {
	LastGC     time.Time
	NumGC      int64
	PauseTotal time.Duration
}

// ReadGCStats reads garbage collection statistics
func ReadGCStats() GCStats {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	return GCStats{
		LastGC:     time.Unix(0, int64(ms.LastGC)),
		NumGC:      int64(ms.NumGC),
		PauseTotal: time.Duration(ms.PauseTotalNs),
	}
}

// GetProcessMemory returns current process memory usage
func GetProcessMemory() (alloc, sys, heapInUse uint64) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.Alloc, ms.Sys, ms.HeapInuse
}

// TriggerGC triggers garbage collection
func TriggerGC() {
	runtime.GC()
}

// getProcessRSS returns the RSS (Resident Set Size) memory usage in bytes
func getProcessRSS() uint64 {
	// Try to read from /proc/self/status on Linux
	if data, err := os.ReadFile("/proc/self/status"); err == nil {
		lines := strings.Split(string(data), "\n")
		for _, line := range lines {
			if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
						return kb * 1024 // Convert KB to bytes
					}
				}
			}
		}
	}
	return 0
}

// getOpenFileDescriptors returns the number of open file descriptors
func getOpenFileDescriptors() uint64 {
	// Try to count files in /proc/self/fd on Linux
	if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
		return uint64(len(entries))
	}
	return 0
}
