package monitor

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// SystemMetricsCollector collects basic system metrics
type SystemMetricsCollector struct {
	BaseCollector

	cpuMu                  sync.Mutex
	readProcessCPUSeconds  func() (float64, error)
	readProcessCPULimit    func() float64
	now                    func() time.Time
	lastCPUSeconds         float64
	lastCPUUsageSeconds    float64
	lastCPUUsageSampleTime time.Time
	hasCPUUsageBaseline    bool
}

type systemSampleAppender func(name string, value float64, metricType MetricType) error

type systemCPUSample struct {
	collectedAt  time.Time
	secondsTotal float64
	limitCores   float64
	usageCores   float64
	usagePercent float64
}

// NewSystemMetricsCollector creates a new system metrics collector
func NewSystemMetricsCollector(logger *zap.Logger) *SystemMetricsCollector {
	return newSystemMetricsCollector(logger, platformProcessCPUSeconds, platformProcessCPULimitCores, time.Now)
}

func newSystemMetricsCollector(
	logger *zap.Logger,
	readCPUSeconds func() (float64, error),
	readCPULimit func() float64,
	now func() time.Time,
) *SystemMetricsCollector {
	return &SystemMetricsCollector{
		BaseCollector:         NewBaseCollector("system", logger),
		readProcessCPUSeconds: readCPUSeconds,
		readProcessCPULimit:   readCPULimit,
		now:                   now,
	}
}

// Collect implements Collector interface
func (s *SystemMetricsCollector) Collect() []Metric {
	var metrics []Metric
	collectedAt, _ := s.collectTo(func(name string, value float64, metricType MetricType) error {
		metrics = append(metrics, Metric{
			Name:       name,
			Value:      value,
			Labels:     map[string]string{},
			MetricType: metricType,
		})
		return nil
	})
	for index := range metrics {
		metrics[index].Timestamp = collectedAt
	}
	return metrics
}

func (s *SystemMetricsCollector) collectTo(appendSample systemSampleAppender) (time.Time, error) {
	cpu := s.sampleCPU()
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
		{name: "process_cpu_seconds_total", value: cpu.secondsTotal, metricType: Counter},
		{name: "process_cpu_limit_cores", value: cpu.limitCores, metricType: Gauge},
		{name: "process_cpu_usage_cores", value: cpu.usageCores, metricType: Gauge},
		{name: "process_cpu_usage_percent", value: cpu.usagePercent, metricType: Gauge},
	}
	for _, sample := range samples {
		if err := appendSample(sample.name, sample.value, sample.metricType); err != nil {
			return cpu.collectedAt, err
		}
	}
	if rss := getProcessRSS(); rss > 0 {
		if err := appendSample("memory_rss_bytes", float64(rss), Gauge); err != nil {
			return cpu.collectedAt, err
		}
	}
	if fdCount := getOpenFileDescriptors(); fdCount > 0 {
		if err := appendSample("file_descriptors_num", float64(fdCount), Gauge); err != nil {
			return cpu.collectedAt, err
		}
	}
	return cpu.collectedAt, nil
}

func (s *SystemMetricsCollector) sampleCPU() systemCPUSample {
	s.cpuMu.Lock()
	defer s.cpuMu.Unlock()

	readCPULimit := s.readProcessCPULimit
	if readCPULimit == nil {
		readCPULimit = platformProcessCPULimitCores
	}
	readCPUSeconds := s.readProcessCPUSeconds
	if readCPUSeconds == nil {
		readCPUSeconds = platformProcessCPUSeconds
	}
	now := s.now
	if now == nil {
		now = time.Now
	}

	limitCores := readCPULimit()
	if limitCores <= 0 || math.IsNaN(limitCores) || math.IsInf(limitCores, 0) {
		limitCores = float64(runtime.GOMAXPROCS(0))
	}

	usageCores := 0.0
	observedCPUSeconds, err := readCPUSeconds()
	collectedAt := now()
	if err == nil && observedCPUSeconds >= 0 && !math.IsNaN(observedCPUSeconds) && !math.IsInf(observedCPUSeconds, 0) {
		if observedCPUSeconds > s.lastCPUSeconds {
			s.lastCPUSeconds = observedCPUSeconds
		}
		if !s.hasCPUUsageBaseline {
			s.lastCPUUsageSampleTime = collectedAt
			s.lastCPUUsageSeconds = s.lastCPUSeconds
			s.hasCPUUsageBaseline = true
		} else if collectedAt.After(s.lastCPUUsageSampleTime) {
			usageCores = (s.lastCPUSeconds - s.lastCPUUsageSeconds) /
				collectedAt.Sub(s.lastCPUUsageSampleTime).Seconds()
			s.lastCPUUsageSampleTime = collectedAt
			s.lastCPUUsageSeconds = s.lastCPUSeconds
		}
	}
	if usageCores < 0 || math.IsNaN(usageCores) || math.IsInf(usageCores, 0) {
		usageCores = 0
	}

	usagePercent := usageCores / limitCores * 100
	if usagePercent > 100 {
		usagePercent = 100
	}

	return systemCPUSample{
		collectedAt:  collectedAt,
		secondsTotal: s.lastCPUSeconds,
		limitCores:   limitCores,
		usageCores:   usageCores,
		usagePercent: usagePercent,
	}
}

// CollectTo appends system metrics directly to a snapshot.
func (s *SystemMetricsCollector) CollectTo(app SnapshotAppender) error {
	if capacityAppender, ok := app.(snapshotCapacityAppender); ok {
		// RSS and FD samples are optional; reserve only the unconditional lower bound.
		if err := capacityAppender.reserveSnapshotCapacity(snapshotCapacityHint{sampleCount: 14, familyCount: 14}); err != nil {
			return err
		}
	}
	_, err := s.collectTo(func(name string, value float64, metricType MetricType) error {
		return app.AppendScalar(name, metricType, value, nil)
	})
	return err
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
