package monitor

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// Global monitor instance
var (
	globalManager         Manager
	globalCounters        atomic.Pointer[CounterCollector]
	globalHistograms      atomic.Pointer[HistogramCollector]
	globalLabeledCounters atomic.Pointer[LabeledCounterCollector]
	globalMu              sync.RWMutex
)

// Init initializes the global monitoring system
func Init(config Config) error {
	globalMu.Lock()
	defer globalMu.Unlock()

	if globalManager != nil {
		return nil
	}

	mgr, err := NewManager(config)
	if err != nil {
		return err
	}

	counters := NewCounterCollector("counters", config.Logger)
	mgr.RegisterCollector(counters)

	histograms := NewHistogramCollector("histograms", config.Logger)
	mgr.RegisterCollector(histograms)

	labeledCounters := NewLabeledCounterCollector("labeled_counters", config.Logger)
	labeledCounters.setCustomLabels(mgr.(*managerImpl).config.CustomLabels)
	labeledCounters.SetTTL(60 * time.Minute)
	mgr.RegisterCollector(labeledCounters)

	if err := mgr.Start(); err != nil {
		mgr.Stop()
		return err
	}

	globalCounters.Store(counters)
	globalHistograms.Store(histograms)
	globalLabeledCounters.Store(labeledCounters)
	globalManager = mgr

	if config.Logger != nil {
		config.Logger.Info("monitor system initialized",
			zap.String("namespace", config.Namespace),
			zap.String("subsystem", config.Subsystem),
			zap.String("service", config.ServiceName))
	}

	return nil
}

// Counter functions

// IncrementCounter increments a counter by 1
func IncrementCounter(name string) {
	if counters := getGlobalCounters(); counters != nil {
		counters.Inc(name)
	}
}

// DecrementCounter decrements a counter by 1
func DecrementCounter(name string) {
	if counters := getGlobalCounters(); counters != nil {
		if err := counters.add(name, -1); err != nil {
			reportGlobalMetricError(err)
			return
		}
		reportGlobalMetricError(ErrNonMonotonicCounter)
	}
}

// AddCounter adds a specific value to a counter
func AddCounter(name string, delta int64) {
	if counters := getGlobalCounters(); counters != nil {
		if err := counters.add(name, delta); err != nil {
			reportGlobalMetricError(err)
			return
		}
		if delta < 0 {
			reportGlobalMetricError(ErrNonMonotonicCounter)
		}
	}
}

// TryAddCounter adds a non-negative value to a counter and returns validation errors.
func TryAddCounter(name string, delta int64) error {
	counters := getGlobalCounters()
	if counters == nil {
		return fmt.Errorf("monitor system not initialized")
	}
	return counters.tryAdd(name, delta)
}

// SetCounter sets a counter to a specific value
func SetCounter(name string, value int64) {
	if counters := getGlobalCounters(); counters != nil {
		if err := counters.trySet(name, value); err != nil {
			reportGlobalMetricError(err)
		}
	}
}

// GetCounter gets the current value of a counter
func GetCounter(name string) int64 {
	if counters := getGlobalCounters(); counters != nil {
		return counters.Get(name)
	}
	return 0
}

// Labeled counter functions

// IncrementLabeledCounter increments a labeled counter
// labels should be provided as [key1, value1, key2, value2, ...]
func IncrementLabeledCounter(name string, labels ...string) {
	if err := TryIncrementLabeledCounter(name, labels...); err != nil {
		reportGlobalMetricError(err)
	}
}

// TryIncrementLabeledCounter increments a labeled counter and returns validation errors.
func TryIncrementLabeledCounter(name string, labels ...string) error {
	counters := getGlobalLabeledCounters()
	if counters == nil {
		return fmt.Errorf("monitor system not initialized")
	}
	return counters.tryInc(name, labels...)
}

// DecrementLabeledCounter decrements a labeled counter
func DecrementLabeledCounter(name string, labels ...string) {
	counters := getGlobalLabeledCounters()
	if counters == nil {
		return
	}
	if err := counters.dec(name, labels); err != nil {
		reportGlobalMetricError(err)
		return
	}
	reportGlobalMetricError(ErrNonMonotonicCounter)
}

// TryDecrementLabeledCounter rejects a non-monotonic labeled-counter operation.
func TryDecrementLabeledCounter(name string, labels ...string) error {
	counters := getGlobalLabeledCounters()
	if counters == nil {
		return fmt.Errorf("monitor system not initialized")
	}
	return counters.tryDec(name, labels...)
}

// SetLabeledCounter sets a labeled counter to a specific value
func SetLabeledCounter(name string, value float64, labels ...string) {
	if err := TrySetLabeledCounter(name, value, labels...); err != nil {
		reportGlobalMetricError(err)
	}
}

// TrySetLabeledCounter sets a labeled gauge and returns validation errors.
func TrySetLabeledCounter(name string, value float64, labels ...string) error {
	counters := getGlobalLabeledCounters()
	if counters == nil {
		return fmt.Errorf("monitor system not initialized")
	}
	return counters.trySet(name, value, labels...)
}

// GetLabeledCounter gets the current value of a labeled counter
func GetLabeledCounter(name string, labels ...string) int64 {
	if counters := getGlobalLabeledCounters(); counters != nil {
		return counters.Get(name, labels...)
	}
	return 0
}

// DeleteLabeledCounter deletes a specific labeled counter
func DeleteLabeledCounter(name string, labels ...string) {
	if counters := getGlobalLabeledCounters(); counters != nil {
		counters.Delete(name, labels...)
	}
}

// Histogram functions

// ObserveHistogram records a value in a histogram
func ObserveHistogram(name string, value float64) {
	if histograms := getGlobalHistograms(); histograms != nil {
		histograms.Observe(name, value)
	}
}

// RegisterHistogramBuckets registers custom histogram buckets
func RegisterHistogramBuckets(name string, buckets []float64) {
	if histograms := getGlobalHistograms(); histograms != nil {
		if err := histograms.tryRegisterHistogram(name, buckets); err != nil {
			reportGlobalMetricError(err)
		}
	}
}

// Collector registration

// RegisterCollector registers a custom metrics collector
func RegisterCollector(collector Collector) error {
	manager := getGlobalManager()
	if manager == nil {
		return fmt.Errorf("global monitor is not initialized")
	}

	if registrar, ok := manager.(CheckedCollectorRegistrar); ok {
		return registrar.RegisterCollectorChecked(collector)
	}
	manager.RegisterCollector(collector)
	return nil
}

// Shutdown shuts down the global monitoring system
func Shutdown() {
	globalMu.Lock()
	manager := globalManager
	globalManager = nil
	globalCounters.Store(nil)
	globalHistograms.Store(nil)
	globalLabeledCounters.Store(nil)
	globalMu.Unlock()

	if manager != nil {
		manager.Stop()
	}
}

// HealthCheck performs a health check on the monitoring system
func HealthCheck() error {
	manager := getGlobalManager()
	if manager == nil {
		return fmt.Errorf("monitor system not initialized")
	}
	if impl, ok := manager.(*managerImpl); ok {
		if err := impl.exporterHealth(); err != nil {
			return err
		}
	}

	// Try to get a simple metric to verify the system is working
	_ = GetCounter("monitor_heartbeat")
	return nil
}

// RefreshConnection attempts to refresh the remote write connection
// This is useful for DNS changes or network connectivity issues
func RefreshConnection() error {
	manager := getGlobalManager()
	if manager == nil {
		return fmt.Errorf("monitor system not initialized")
	}

	// Get the underlying implementation to access refresh functionality
	if impl, ok := manager.(*managerImpl); ok {
		// Force a DNS refresh if DNS is enabled
		refreshed := impl.RefreshDNS(true)
		if refreshed {
			return nil
		}
		// If no refresh happened, it might be because DNS is not enabled or no target host
		// This is not necessarily an error
		return nil
	}

	return fmt.Errorf("unable to refresh connection: implementation not available")
}

// GetStatus returns the current status of the monitoring system
func GetStatus() map[string]interface{} {
	status := map[string]interface{}{"exporter_enabled": false}

	manager := getGlobalManager()
	if manager == nil {
		status["initialized"] = false
		status["error"] = "monitor system not initialized"
		return status
	}

	status["initialized"] = true
	counters := getGlobalCounters()
	status["counters_available"] = counters != nil
	status["histograms_available"] = getGlobalHistograms() != nil
	status["labeled_counters_available"] = getGlobalLabeledCounters() != nil
	if impl, ok := manager.(*managerImpl); ok {
		impl.addExporterStatus(status)
	}

	// Get some basic metrics for health check
	if counters != nil {
		status["total_connections"] = GetCounter("total_connections")
		status["heartbeat"] = GetCounter("monitor_heartbeat")
	}

	return status
}

// ForceWrite immediately writes all current metrics to the remote endpoint
// This is useful for health checks and testing
func ForceWrite() error {
	manager := getGlobalManager()
	if manager == nil {
		return fmt.Errorf("monitor system not initialized")
	}

	// Get the underlying implementation to access write functionality
	if impl, ok := manager.(*managerImpl); ok {
		return impl.writeMetrics()
	}

	return fmt.Errorf("unable to force write: implementation not available")
}

// Factory functions for creating application-specific collectors

// NewApplicationCollector creates an application-specific collector
func NewApplicationCollector(name string, logger *zap.Logger) *LabeledCounterCollector {
	collector := NewLabeledCounterCollector(name, logger)
	if manager := getGlobalManager(); manager != nil {
		if impl, ok := manager.(*managerImpl); ok {
			collector.setCustomLabels(impl.config.CustomLabels)
		}
		manager.RegisterCollector(collector)
	}
	return collector
}

func getGlobalManager() Manager {
	globalMu.RLock()
	defer globalMu.RUnlock()
	return globalManager
}

func getGlobalCounters() *CounterCollector {
	return globalCounters.Load()
}

func getGlobalHistograms() *HistogramCollector {
	return globalHistograms.Load()
}

func getGlobalLabeledCounters() *LabeledCounterCollector {
	return globalLabeledCounters.Load()
}
