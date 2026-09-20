package monitor

import (
	"errors"
	"math"
	"runtime"
	"testing"
	"time"
)

func TestSystemMetricsCollectorReportsCPUUsageAndKeepsCounterMonotonic(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	cpuSeconds := sequenceCPUSeconds(t, 10, 11.5, 11.25, 12.5)
	now := sequenceTimes(t,
		base,
		base.Add(2*time.Second),
		base.Add(4*time.Second),
		base.Add(6*time.Second),
	)
	collector := newSystemMetricsCollector(nil, cpuSeconds, func() float64 { return 2 }, now)

	first := systemMetricsByName(t, collector.Collect())
	assertSystemMetric(t, first, "process_cpu_seconds_total", Counter, 10)
	assertSystemMetric(t, first, "process_cpu_limit_cores", Gauge, 2)
	assertSystemMetric(t, first, "process_cpu_usage_cores", Gauge, 0)
	assertSystemMetric(t, first, "process_cpu_usage_percent", Gauge, 0)

	second := systemMetricsByName(t, collector.Collect())
	assertSystemMetric(t, second, "process_cpu_seconds_total", Counter, 11.5)
	assertSystemMetric(t, second, "process_cpu_usage_cores", Gauge, 0.75)
	assertSystemMetric(t, second, "process_cpu_usage_percent", Gauge, 37.5)

	regressed := systemMetricsByName(t, collector.Collect())
	assertSystemMetric(t, regressed, "process_cpu_seconds_total", Counter, 11.5)
	assertSystemMetric(t, regressed, "process_cpu_usage_cores", Gauge, 0)

	fourth := systemMetricsByName(t, collector.Collect())
	assertSystemMetric(t, fourth, "process_cpu_seconds_total", Counter, 12.5)
	assertSystemMetric(t, fourth, "process_cpu_usage_cores", Gauge, 0.5)
	assertSystemMetric(t, fourth, "process_cpu_usage_percent", Gauge, 25)
}

func TestSystemMetricsCollectorReportsMultipleCoreUsage(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	collector := newSystemMetricsCollector(
		nil,
		sequenceCPUSeconds(t, 20, 23),
		func() float64 { return 2 },
		sequenceTimes(t, base, base.Add(2*time.Second)),
	)

	collector.Collect()
	metrics := systemMetricsByName(t, collector.Collect())
	assertSystemMetric(t, metrics, "process_cpu_usage_cores", Gauge, 1.5)
	assertSystemMetric(t, metrics, "process_cpu_limit_cores", Gauge, 2)
	assertSystemMetric(t, metrics, "process_cpu_usage_percent", Gauge, 75)
}

func TestSystemMetricsCollectorCPUReadFailureDoesNotCreateFalseUsageSpike(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	reads := 0
	collector := newSystemMetricsCollector(nil, func() (float64, error) {
		reads++
		switch reads {
		case 1:
			return 0, errors.New("temporary read failure")
		case 2:
			return 4, nil
		default:
			return 5, nil
		}
	}, func() float64 { return 1 }, sequenceTimes(t, base, base.Add(time.Second), base.Add(2*time.Second)))

	failed := systemMetricsByName(t, collector.Collect())
	assertSystemMetric(t, failed, "process_cpu_seconds_total", Counter, 0)
	assertSystemMetric(t, failed, "process_cpu_usage_cores", Gauge, 0)

	baseline := systemMetricsByName(t, collector.Collect())
	assertSystemMetric(t, baseline, "process_cpu_seconds_total", Counter, 4)
	assertSystemMetric(t, baseline, "process_cpu_usage_cores", Gauge, 0)

	next := systemMetricsByName(t, collector.Collect())
	assertSystemMetric(t, next, "process_cpu_seconds_total", Counter, 5)
	assertSystemMetric(t, next, "process_cpu_usage_cores", Gauge, 1)
	assertSystemMetric(t, next, "process_cpu_usage_percent", Gauge, 100)
}

func TestSystemMetricsCollectorNormalizesInvalidLimitAndCapsPercent(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	gomaxprocs := float64(runtime.GOMAXPROCS(0))
	collector := newSystemMetricsCollector(
		nil,
		sequenceCPUSeconds(t, 1, 1+2*gomaxprocs),
		func() float64 { return math.NaN() },
		sequenceTimes(t, base, base.Add(time.Second)),
	)

	collector.Collect()
	metrics := systemMetricsByName(t, collector.Collect())
	assertSystemMetric(t, metrics, "process_cpu_limit_cores", Gauge, gomaxprocs)
	assertSystemMetric(t, metrics, "process_cpu_usage_cores", Gauge, 2*gomaxprocs)
	assertSystemMetric(t, metrics, "process_cpu_usage_percent", Gauge, 100)
}

func TestSystemMetricsCollectorZeroValueUsesPlatformDefaults(t *testing.T) {
	collector := &SystemMetricsCollector{}
	metrics := systemMetricsByName(t, collector.Collect())
	if metrics["process_cpu_limit_cores"].Value <= 0 {
		t.Fatalf("process_cpu_limit_cores = %v, want positive platform default", metrics["process_cpu_limit_cores"].Value)
	}
	if metrics["process_cpu_seconds_total"].Value < 0 {
		t.Fatalf("process_cpu_seconds_total = %v, want non-negative value", metrics["process_cpu_seconds_total"].Value)
	}
}

func sequenceCPUSeconds(t *testing.T, values ...float64) func() (float64, error) {
	t.Helper()
	index := 0
	return func() (float64, error) {
		if index >= len(values) {
			t.Fatalf("CPU reader called more than %d times", len(values))
		}
		value := values[index]
		index++
		return value, nil
	}
}

func sequenceTimes(t *testing.T, values ...time.Time) func() time.Time {
	t.Helper()
	index := 0
	return func() time.Time {
		if index >= len(values) {
			t.Fatalf("clock called more than %d times", len(values))
		}
		value := values[index]
		index++
		return value
	}
}

func systemMetricsByName(t *testing.T, metrics []Metric) map[string]Metric {
	t.Helper()
	byName := make(map[string]Metric, len(metrics))
	for _, metric := range metrics {
		if _, exists := byName[metric.Name]; exists {
			t.Fatalf("duplicate system metric %q", metric.Name)
		}
		byName[metric.Name] = metric
	}
	return byName
}

func assertSystemMetric(t *testing.T, metrics map[string]Metric, name string, metricType MetricType, want float64) {
	t.Helper()
	metric, exists := metrics[name]
	if !exists {
		t.Fatalf("system metric %q is missing", name)
	}
	if metric.MetricType != metricType {
		t.Fatalf("system metric %q type = %v, want %v", name, metric.MetricType, metricType)
	}
	if math.Abs(metric.Value-want) > 1e-9 {
		t.Fatalf("system metric %q value = %v, want %v", name, metric.Value, want)
	}
}
