package monitor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eryajf/promwrite"
	"github.com/miekg/dns"
	"go.uber.org/zap"
)

// Config defines the configuration for the metrics system
type Config struct {
	// Service identification
	Namespace   string
	Subsystem   string
	ServiceName string

	// Remote write configuration
	RemoteWriteURL      string
	RemoteWriteInterval time.Duration
	// RemoteWriteIdleInterval enables a longer interval between writes when metrics are idle.
	// A positive value must exceed the effective RemoteWriteInterval. Zero uses fixed scheduling.
	RemoteWriteIdleInterval time.Duration

	// Instance information
	InstanceIP   string
	Version      string
	BuildCommit  string
	BuildTime    string
	CustomLabels map[string]string

	// Optional logger
	Logger       *zap.Logger
	ErrorHandler func(error)

	// Optional Prometheus pull exporter configuration
	PrometheusExporter *PrometheusExporterConfig

	// Optional transport-independent registry limits. Nil preserves the
	// unbounded v0.2.1 registry behavior.
	RegistryLimits *RegistryLimits

	// Optional multi-source structured snapshot aggregation. Nil preserves the
	// v0.2.1 manager paths.
	Aggregation *AggregationConfig

	// DNS resolver options (optional, for advanced use cases)
	DNSEnable          bool
	DNSCacheTTL        time.Duration
	DNSRefreshInterval time.Duration
	DNSTimeout         time.Duration
	DNSUDPServers      []string // e.g. ["1.1.1.1:53", "8.8.8.8:53"]
	DNSTLSServers      []string // e.g. ["1.1.1.1:853", "9.9.9.9:853"]
	DNSDoHEndpoints    []string // e.g. ["https://cloudflare-dns.com/dns-query"]
}

// DefaultConfig returns a default configuration
func DefaultConfig() Config {
	ip, _ := GetOutboundIPv4()
	return Config{
		Namespace:           "app",
		Subsystem:           "prod",
		ServiceName:         "service",
		RemoteWriteInterval: defaultRemoteWriteInterval,
		InstanceIP:          ip,
		CustomLabels:        make(map[string]string),
	}
}

// Manager is the main interface for metrics collection and reporting
type Manager interface {
	Start() error
	Stop()
	RegisterCollector(collector Collector)
	GetMetrics() []Metric
}

// CheckedCollectorRegistrar exposes collector registration errors without
// changing the legacy Manager interface.
type CheckedCollectorRegistrar interface {
	RegisterCollectorChecked(collector Collector) error
}

// Collector defines a metrics collector that can provide multiple metrics
type Collector interface {
	Collect() []Metric
	Name() string
}

// Metric represents a single metric data point
type Metric struct {
	Name       string
	Value      float64
	Labels     map[string]string
	MetricType MetricType
	Timestamp  time.Time
}

// MetricType represents the type of a metric
type MetricType int

const (
	Counter MetricType = iota
	Gauge
	Histogram
	Summary
)

// managerImpl is the implementation of Manager
type managerImpl struct {
	config            Config
	exporterConfig    *PrometheusExporterConfig
	registryLimits    *RegistryLimits
	aggregationConfig *normalizedAggregationConfig
	aggregationRunner *aggregationRunner
	exporter          *exporterServer
	exporterErrors    *exporterErrorDispatcher
	snapshotCache     *snapshotCache
	commonLabels      []SnapshotLabel
	limiter           *seriesLimiter
	internal          *internalMetrics
	collectors        []Collector
	client            *promwrite.Client
	clientMu          sync.RWMutex
	remoteWriteBusy   atomic.Bool
	remoteWriteWake   chan time.Time
	snapshotBuildGate chan struct{}
	ctx               context.Context
	cancel            context.CancelFunc
	wg                sync.WaitGroup
	mutex             sync.RWMutex
	registrationMu    sync.Mutex
	registrationToken *collectorRegistrationToken
	stopped           bool
	lifecycleMu       sync.Mutex
	started           bool
	stopping          bool
	stopOnce          sync.Once
	lastExporterErr   *exporterError // guarded by lifecycleMu

	systemMetricsMu         sync.Mutex
	systemMetricsRegistered bool

	// DNS functionality
	targetHost  string
	resolvedIPs []string
	lastResolve time.Time
	dnsCfg      dnsConfig
	dnsCache    map[string]dnsCacheEntry
	lookupIP    func(context.Context, string, string) ([]net.IP, error)
	dnsMu       sync.Mutex
}

type dnsConfig struct {
	enabled         bool
	cacheTTL        time.Duration
	refreshInterval time.Duration
	timeout         time.Duration
	udpServers      []string
	tlsServers      []string
	dohEndpoints    []string
}

type dnsCacheEntry struct {
	ips []string
	ttl time.Time
}

// NewManager creates a new metrics manager
func NewManager(config Config) (Manager, error) {
	if config.ServiceName == "" {
		return nil, fmt.Errorf("service name cannot be empty")
	}
	if config.RemoteWriteIdleInterval != 0 && config.RemoteWriteIdleInterval <= pickDuration(config.RemoteWriteInterval, defaultRemoteWriteInterval) {
		return nil, fmt.Errorf("RemoteWriteIdleInterval must be greater than the effective RemoteWriteInterval")
	}

	if err := validateMetricName(config.Namespace + "_" + config.Subsystem); err != nil {
		return nil, fmt.Errorf("invalid namespace/subsystem prefix: %w", err)
	}

	if config.InstanceIP == "" {
		ip, err := GetOutboundIPv4()
		if err != nil {
			return nil, fmt.Errorf("failed to get outbound IPv4: %w", err)
		}
		config.InstanceIP = ip
	}

	var exporterConfig *PrometheusExporterConfig
	if config.PrometheusExporter != nil {
		normalized, err := normalizeExporterConfig(config.PrometheusExporter)
		if err != nil {
			return nil, err
		}
		exporterConfig = &normalized
		if err := validateExporterCustomLabels(config.CustomLabels); err != nil {
			return nil, err
		}
	}
	var registryLimits *RegistryLimits
	if config.RegistryLimits != nil {
		normalized, err := normalizeRegistryLimits(config.RegistryLimits)
		if err != nil {
			return nil, err
		}
		registryLimits = &normalized
		config.RegistryLimits = registryLimits
	}
	var aggregationConfig *normalizedAggregationConfig
	if config.Aggregation != nil {
		normalized, err := normalizeAggregationConfig(*config.Aggregation)
		if err != nil {
			return nil, err
		}
		if registryLimits != nil {
			normalized.limits.MaxSeries = minInt64(normalized.limits.MaxSeries, int64(registryLimits.MaxSnapshotSeries))
			normalized.limits.MaxSnapshotBytes = minInt64(normalized.limits.MaxSnapshotBytes, registryLimits.MaxSnapshotBytes)
			normalized.limits.MaxLabelsPerSeries = minInt64(normalized.limits.MaxLabelsPerSeries, int64(registryLimits.MaxLabelsPerSeries))
			normalized.limits.MaxLabelBytesPerSeries = minInt64(normalized.limits.MaxLabelBytesPerSeries, int64(registryLimits.MaxLabelBytesPerSeries))
		}
		aggregationConfig = &normalized
		owned := normalized.ownedPublicConfig()
		config.Aggregation = &owned
	}

	commonLabels, err := exportedCommonLabels(config)
	if err != nil {
		return nil, err
	}
	config.CustomLabels = cloneStringMap(config.CustomLabels)

	ctx, cancel := context.WithCancel(context.Background())

	// Parse target host for DNS refresh
	var host string
	if config.RemoteWriteURL != "" {
		if u, err := url.Parse(config.RemoteWriteURL); err == nil {
			host = u.Hostname()
		}
	}

	mgr := &managerImpl{
		config:            config,
		exporterConfig:    exporterConfig,
		registryLimits:    registryLimits,
		aggregationConfig: aggregationConfig,
		commonLabels:      commonLabels,
		internal:          &internalMetrics{},
		collectors:        []Collector{},
		ctx:               ctx,
		cancel:            cancel,
		targetHost:        host,
		dnsCfg: dnsConfig{
			enabled:         config.DNSEnable,
			cacheTTL:        pickDuration(config.DNSCacheTTL, 10*time.Minute),
			refreshInterval: pickDuration(config.DNSRefreshInterval, 5*time.Minute),
			timeout:         pickDuration(config.DNSTimeout, 800*time.Millisecond),
			udpServers:      append([]string(nil), config.DNSUDPServers...),
			tlsServers:      append([]string(nil), config.DNSTLSServers...),
			dohEndpoints:    append([]string(nil), config.DNSDoHEndpoints...),
		},
		dnsCache: make(map[string]dnsCacheEntry),
		lookupIP: net.DefaultResolver.LookupIP,
		registrationToken: &collectorRegistrationToken{
			limited:                 exporterConfig != nil || registryLimits != nil,
			reserveInternalFamilies: exporterConfig != nil,
		},
	}
	if config.RemoteWriteURL != "" && config.RemoteWriteIdleInterval > 0 {
		mgr.remoteWriteWake = make(chan time.Time, 1)
		mgr.registrationToken.remoteWriteWake = mgr.remoteWriteWake
	}
	mgr.registrationToken.labelNames = make([]string, len(commonLabels))
	for i, label := range commonLabels {
		mgr.registrationToken.labelNames[i] = label.Name
	}
	if exporterConfig != nil || registryLimits != nil {
		var maxSeries int64
		var maxBytes int64
		var maxLabels int
		var maxLabelBytes int
		if registryLimits != nil {
			maxSeries = int64(registryLimits.MaxStoredSeries)
			maxBytes = registryLimits.MaxEstimatedStoreBytes
			maxLabels = registryLimits.MaxLabelsPerSeries
			maxLabelBytes = registryLimits.MaxLabelBytesPerSeries
		}
		namespace := ""
		subsystem := ""
		var limiterCommonLabels []validatedLabel
		unqualifiedNames := true
		if exporterConfig != nil {
			maxSeries = int64(exporterConfig.MaxStoredSeries)
			maxBytes = exporterConfig.MaxEstimatedStoreBytes
			maxLabels = exporterConfig.MaxLabelsPerSeries
			maxLabelBytes = exporterConfig.MaxLabelBytesPerSeries
			namespace = config.Namespace
			subsystem = config.Subsystem
			limiterCommonLabels = append([]validatedLabel(nil), commonLabels...)
			unqualifiedNames = false
			if registryLimits != nil {
				maxSeries = int64(minInt(exporterConfig.MaxStoredSeries, registryLimits.MaxStoredSeries))
				maxBytes = minInt64(exporterConfig.MaxEstimatedStoreBytes, registryLimits.MaxEstimatedStoreBytes)
				maxLabels = minInt(exporterConfig.MaxLabelsPerSeries, registryLimits.MaxLabelsPerSeries)
				maxLabelBytes = minInt(exporterConfig.MaxLabelBytesPerSeries, registryLimits.MaxLabelBytesPerSeries)
			}
		}
		mgr.limiter = &seriesLimiter{
			namespace:        namespace,
			subsystem:        subsystem,
			commonLabels:     limiterCommonLabels,
			unqualifiedNames: unqualifiedNames,
			maxSeries:        maxSeries,
			maxBytes:         maxBytes,
			maxLabels:        maxLabels,
			maxLabelBytes:    maxLabelBytes,
			cleanup:          mgr.cleanupExpiringCollectors,
			now:              time.Now,
		}
	}
	aggregationTransportActive := aggregationConfig != nil && (config.RemoteWriteURL != "" || exporterConfig != nil)
	if aggregationTransportActive {
		mgr.aggregationRunner = &aggregationRunner{config: *aggregationConfig, now: time.Now}
		maxPayloadBytes := aggregationConfig.limits.MaxSnapshotBytes
		if exporterConfig != nil {
			maxPayloadBytes = minInt64(maxPayloadBytes, exporterConfig.MaxSnapshotBytes)
		}
		if exporterConfig != nil {
			mgr.exporterErrors = newExporterErrorDispatcher(config.ErrorHandler)
		}
		mgr.snapshotCache = newSnapshotCache(aggregationConfig.snapshotCacheTTL, func(ctx context.Context) (*snapshot, error) {
			built, err := mgr.collectCanonicalSnapshot(ctx)
			if err != nil {
				mgr.internal.recordSnapshotEncoding(0, 0, err)
				return nil, err
			}
			if exporterConfig != nil {
				if err := encodeExposition(built, maxPayloadBytes); err != nil {
					mgr.internal.recordSnapshotEncoding(0, 0, err)
					return nil, err
				}
				mgr.internal.recordSnapshotEncoding(int64(len(built.textPayload)), int64(len(built.gzipPayload)), nil)
			} else {
				mgr.internal.recordSnapshotEncoding(0, 0, nil)
			}
			return built, nil
		})
		mgr.snapshotCache.onRequest = mgr.internal.recordCacheRequest
		mgr.snapshotCache.onBuildError = mgr.reportExporterSnapshotError
		mgr.snapshotCache.onBuildResult = func(built *snapshot, err error, duration time.Duration) {
			mgr.internal.recordSnapshotBuild(built, err, duration)
			mgr.internal.recordAggregationBuild(built, err, duration)
		}
	} else if exporterConfig != nil {
		maxSnapshotBytes := exporterConfig.MaxSnapshotBytes
		if registryLimits != nil {
			maxSnapshotBytes = minInt64(maxSnapshotBytes, registryLimits.MaxSnapshotBytes)
		}
		mgr.exporterErrors = newExporterErrorDispatcher(config.ErrorHandler)
		mgr.snapshotCache = newSnapshotCache(exporterConfig.SnapshotCacheTTL, func(ctx context.Context) (*snapshot, error) {
			built, err := mgr.collectCanonicalSnapshot(ctx)
			if err != nil {
				mgr.internal.recordSnapshotEncoding(0, 0, err)
				return nil, err
			}
			if err := encodeExposition(built, maxSnapshotBytes); err != nil {
				mgr.internal.recordSnapshotEncoding(0, 0, err)
				return nil, err
			}
			mgr.internal.recordSnapshotEncoding(int64(len(built.textPayload)), int64(len(built.gzipPayload)), nil)
			return built, nil
		})
		mgr.snapshotCache.onRequest = mgr.internal.recordCacheRequest
		mgr.snapshotCache.onBuildError = mgr.reportExporterSnapshotError
		mgr.snapshotCache.onBuildResult = mgr.internal.recordSnapshotBuild
	}
	if mgr.remoteWriteWake != nil && mgr.snapshotCache != nil {
		mgr.snapshotBuildGate = make(chan struct{}, 1)
	}
	mgr.client = mgr.newRemoteWriteClient()
	return mgr, nil
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	cloned := make(map[string]string, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func pickDuration(v time.Duration, def time.Duration) time.Duration {
	if v <= 0 {
		return def
	}
	return v
}

// RegisterCollector implements Manager interface
func (m *managerImpl) RegisterCollector(collector Collector) {
	if err := m.registerCollector(collector); err != nil {
		m.reportCollectorRegistrationError(err)
	}
}

// RegisterCollectorChecked registers a collector and returns ownership errors.
func (m *managerImpl) RegisterCollectorChecked(collector Collector) error {
	return m.registerCollector(collector)
}

func (m *managerImpl) registerCollector(collector Collector) error {
	registered, err := m.registerCollectorWithoutLogging(collector)
	if err != nil {
		return err
	}
	if registered {
		m.logCollectorRegistration(collector)
	}
	return nil
}

func (m *managerImpl) registerCollectorWithoutLogging(collector Collector) (bool, error) {
	m.registrationMu.Lock()
	if m.stopped {
		m.registrationMu.Unlock()
		return false, ErrManagerStopped
	}
	if registered, ok := collector.(managerRegisteredCollector); ok {
		already, err := registered.registerManager(m.registrationToken, m.limiter)
		if err != nil {
			m.registrationMu.Unlock()
			return false, err
		}
		if already {
			m.registrationMu.Unlock()
			return false, nil
		}
	}

	m.mutex.Lock()
	m.collectors = append(m.collectors, collector)
	m.mutex.Unlock()
	m.registrationMu.Unlock()
	signalRemoteWrite(m.remoteWriteWake)
	return true, nil
}

func (m *managerImpl) logCollectorRegistration(collector Collector) {
	if m.config.Logger != nil {
		m.config.Logger.Debug("Registered metrics collector",
			zap.String("collector", collector.Name()))
	}
}

func (m *managerImpl) registerSystemMetricsCollector(logger *zap.Logger) error {
	m.systemMetricsMu.Lock()
	if m.systemMetricsRegistered {
		m.systemMetricsMu.Unlock()
		return nil
	}
	collector := NewSystemMetricsCollector(logger)
	registered, err := m.registerCollectorWithoutLogging(collector)
	if err != nil {
		m.systemMetricsMu.Unlock()
		return err
	}
	m.systemMetricsRegistered = true
	m.systemMetricsMu.Unlock()
	if registered {
		m.logCollectorRegistration(collector)
	}
	return nil
}

func (m *managerImpl) reportCollectorRegistrationError(err error) {
	if m.internal != nil {
		m.internal.collectorRegistrationErrors.Add(1)
	}
	if m.config.Logger != nil {
		func() {
			defer func() { _ = recover() }()
			m.config.Logger.Warn("monitor collector registration rejected", zap.Error(err))
		}()
	}
}

func (m *managerImpl) cleanupExpiringCollectors() {
	collectors := m.registeredCollectors()

	for _, collector := range collectors {
		if expiring, ok := collector.(admissionCleanupCollector); ok {
			expiring.cleanupExpiredForAdmission()
		}
	}
}

// Start implements Manager interface
func (m *managerImpl) Start() error {
	m.lifecycleMu.Lock()
	if m.stopping {
		m.lifecycleMu.Unlock()
		return ErrManagerStopped
	}
	if m.started {
		m.lifecycleMu.Unlock()
		return nil
	}

	if m.getClient() == nil && m.config.RemoteWriteURL != "" {
		m.setClient(m.newRemoteWriteClient())
	}

	if m.exporterConfig != nil {
		if err := m.startExporter(); err != nil {
			m.reportExporterLifecycleError(err)
			m.lifecycleMu.Unlock()
			return err
		}
	}

	if m.getClient() == nil {
		if m.config.Logger != nil {
			m.config.Logger.Warn("Starting metrics manager without remote write URL")
		}
	} else {
		m.wg.Add(1)
		go m.runRemoteWrite()
	}

	// DNS refresh loop
	if m.dnsCfg.enabled && m.targetHost != "" && net.ParseIP(m.targetHost) == nil {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			ticker := time.NewTicker(m.dnsCfg.refreshInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					m.refreshDNS(false)
				case <-m.ctx.Done():
					return
				}
			}
		}()
	}

	m.started = true
	m.lifecycleMu.Unlock()
	return nil
}

// Stop implements Manager interface
func (m *managerImpl) Stop() {
	m.stopOnce.Do(func() {
		m.lifecycleMu.Lock()
		m.stopping = true
		m.lifecycleMu.Unlock()

		if m.aggregationConfig != nil && m.snapshotCache != nil {
			m.cancel()
			m.snapshotCache.Close()
			m.stopExporter()
		} else {
			m.stopExporter()
			m.cancel()
		}
		m.wg.Wait()
		m.exporterErrors.Stop()
		m.detachRegisteredCollectors()
	})
}

func (m *managerImpl) detachRegisteredCollectors() {
	m.registrationMu.Lock()
	defer m.registrationMu.Unlock()
	if m.stopped {
		return
	}
	m.stopped = true
	collectors := m.registeredCollectors()
	for _, collector := range collectors {
		if registered, ok := collector.(managerRegisteredCollector); ok {
			registered.unregisterManager(m.registrationToken)
		}
	}
}

// registeredCollectors takes a stable copy so callbacks can register new
// collectors without holding the manager lock during collection.
func (m *managerImpl) registeredCollectors() []Collector {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	return append([]Collector(nil), m.collectors...)
}

// GetMetrics implements Manager interface
func (m *managerImpl) GetMetrics() []Metric {
	var metrics []Metric
	for _, collector := range m.registeredCollectors() {
		metrics = append(metrics, collector.Collect()...)
	}

	return metrics
}

func (m *managerImpl) buildSnapshot(ctx context.Context) (built *snapshot, err error) {
	started := time.Now()
	defer func() {
		m.internal.recordSnapshotBuild(built, err, time.Since(started))
	}()
	return m.buildSnapshotUnrecorded(ctx)
}

func (m *managerImpl) buildSnapshotUnrecorded(ctx context.Context) (*snapshot, error) {
	return m.buildSnapshotWithProfile(ctx, false)
}

func (m *managerImpl) collectCanonicalSnapshot(ctx context.Context) (*snapshot, error) {
	// Idle-mode pushes bypass the pull cache but still share its collection slot.
	if m.snapshotBuildGate != nil {
		select {
		case m.snapshotBuildGate <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-m.snapshotBuildGate }()
	}
	if m.aggregationConfig != nil {
		return m.buildAggregatedSnapshotUnrecorded(ctx)
	}
	return m.buildSnapshotUnrecorded(ctx)
}

func (m *managerImpl) buildLegacyRemoteWriteSnapshot(ctx context.Context) (built *snapshot, err error) {
	started := time.Now()
	defer func() {
		m.internal.recordSnapshotBuild(built, err, time.Since(started))
	}()
	return m.buildSnapshotWithProfile(ctx, true)
}

func (m *managerImpl) buildSnapshotWithProfile(ctx context.Context, legacyRemoteWrite bool) (*snapshot, error) {
	maxSeries := 0
	maxBytes := int64(0)
	maxLabels := 0
	maxLabelBytes := 0
	if m.registryLimits != nil {
		maxSeries = m.registryLimits.MaxSnapshotSeries
		maxBytes = m.registryLimits.MaxSnapshotBytes
		maxLabels = m.registryLimits.MaxLabelsPerSeries
		maxLabelBytes = m.registryLimits.MaxLabelBytesPerSeries
	}
	if m.exporterConfig != nil && m.registryLimits == nil {
		maxBytes = m.exporterConfig.MaxSnapshotBytes
		maxLabels = m.exporterConfig.MaxLabelsPerSeries
		maxLabelBytes = m.exporterConfig.MaxLabelBytesPerSeries
	} else if m.exporterConfig != nil {
		maxBytes = minInt64(maxBytes, m.exporterConfig.MaxSnapshotBytes)
		maxLabels = minInt(maxLabels, m.exporterConfig.MaxLabelsPerSeries)
		maxLabelBytes = minInt(maxLabelBytes, m.exporterConfig.MaxLabelBytesPerSeries)
	}
	return m.collectSnapshot(ctx, snapshotBuildConfig{
		capturedAt:        time.Now(),
		namespace:         m.config.Namespace,
		subsystem:         m.config.Subsystem,
		commonLabels:      m.commonLabels,
		maxSeries:         maxSeries,
		maxBytes:          maxBytes,
		maxLabels:         maxLabels,
		maxLabelBytes:     maxLabelBytes,
		legacyRemoteWrite: legacyRemoteWrite,
	}, !legacyRemoteWrite, m.exporterConfig != nil && !legacyRemoteWrite)
}

const localAggregationSourceID = "monitor-local"

func (m *managerImpl) buildAggregatedSnapshotUnrecorded(ctx context.Context) (*snapshot, error) {
	if m.aggregationConfig == nil || m.aggregationRunner == nil {
		return nil, fmt.Errorf("%w: manager runner is not initialized", ErrAggregationInvalidConfig)
	}
	gatherCtx, cancel := context.WithTimeout(ctx, m.aggregationConfig.gatherTimeout)
	defer cancel()

	result, err := m.aggregationRunner.runWithLocalCollector(gatherCtx, SourceDescriptor{
		SourceID:     localAggregationSourceID,
		ServiceName:  m.config.ServiceName,
		InstanceIP:   m.config.InstanceIP,
		CustomLabels: m.config.CustomLabels,
	}, m.config.Namespace, m.config.Subsystem, func(collectCtx context.Context, business, internal SnapshotAppender) error {
		if err := m.internal.reserveAggregationCapacity(internal); err != nil {
			return fmt.Errorf("collector %q aggregation capacity: %w", m.internal.Name(), err)
		}
		// The current attempt is recorded only after publication completes, so
		// these atomics intentionally become visible in the next generation.
		if err := m.internal.CollectAggregationTo(internal); err != nil {
			return fmt.Errorf("collector %q aggregation metrics: %w", m.internal.Name(), err)
		}
		if err := m.collectIntoAppenders(collectCtx, business, internal, true); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	result.Snapshot.aggregation = aggregationSnapshotMetrics{
		Valid:            true,
		Partial:          result.Partial,
		SucceededSources: result.SucceededSources,
		FailedSources:    result.FailedSources,
	}
	return result.Snapshot, nil
}

func (m *managerImpl) collectSnapshot(ctx context.Context, config snapshotBuildConfig, includeInternal, reserveInternalFamilies bool) (*snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	builder, err := newSnapshotBuilder(config)
	if err != nil {
		return nil, err
	}
	if err := m.collectIntoBuilder(ctx, builder, includeInternal, reserveInternalFamilies); err != nil {
		return nil, err
	}
	return builder.Finish()
}

func (m *managerImpl) collectIntoBuilder(ctx context.Context, builder *snapshotBuilder, includeInternal, reserveInternalFamilies bool) error {
	return m.collectIntoAppenders(ctx, businessSnapshotAppender{
		builder:                 builder,
		reserveInternalFamilies: reserveInternalFamilies,
	}, internalSnapshotAppender{builder: builder}, includeInternal)
}

func (m *managerImpl) collectIntoAppenders(ctx context.Context, business, internal SnapshotAppender, includeInternal bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	collectors := m.registeredCollectors()

	if includeInternal {
		if err := m.internal.CollectTo(internal); err != nil {
			return fmt.Errorf("collector %q: %w", m.internal.Name(), err)
		}
	}

	for _, collector := range collectors {
		if err := ctx.Err(); err != nil {
			return err
		}
		if fast, ok := collector.(SnapshotCollector); ok {
			if err := fast.CollectTo(business); err != nil {
				return fmt.Errorf("collector %q: %w", collector.Name(), err)
			}
		} else {
			if err := adaptLegacyMetrics(ctx, business, collector.Collect()); err != nil {
				return fmt.Errorf("collector %q: %w", collector.Name(), err)
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

// writeMetrics sends collected metrics to remote write endpoint
func (m *managerImpl) writeMetrics() error {
	if !m.remoteWriteBusy.CompareAndSwap(false, true) {
		return ErrRemoteWriteBusy
	}
	defer m.remoteWriteBusy.Store(false)

	if m.getClient() == nil {
		return fmt.Errorf("no remote write client configured")
	}

	var current *snapshot
	if m.snapshotCache != nil && m.remoteWriteWake == nil {
		cached, release, err := m.snapshotCache.AcquireSnapshot(m.ctx, cachePush)
		if err == nil {
			defer release()
			current = cached.snapshot
		} else {
			var publishErr *snapshotPublishError
			if !errors.As(err, &publishErr) || publishErr.snapshot == nil {
				return err
			}
			current = publishErr.snapshot
		}
	} else {
		built, err := m.buildRemoteWriteSnapshot(m.ctx)
		if err != nil {
			return err
		}
		current = built
	}

	ctx, cancel := context.WithTimeout(m.ctx, 15*time.Second)
	defer cancel()
	return m.writeSnapshot(ctx, current)
}

// RefreshDNS exposes DNS refresh functionality for external use
func (m *managerImpl) RefreshDNS(force bool) bool {
	return m.refreshDNS(force)
}

func (m *managerImpl) refreshDNS(force bool) bool {
	return m.refreshDNSContext(m.ctx, force)
}

// refreshDNSContext resolves the target host and recreates the client if IP set changed.
func (m *managerImpl) refreshDNSContext(ctx context.Context, force bool) bool {
	m.dnsMu.Lock()
	defer m.dnsMu.Unlock()

	if ctx.Err() != nil || m.targetHost == "" {
		return false
	}

	// Throttle resolves
	if !force && time.Since(m.lastResolve) < 1*time.Minute {
		return false
	}

	// Try cache first
	if ce, ok := m.dnsCache[m.targetHost]; ok && time.Now().Before(ce.ttl) && !force {
		if !stringSlicesEqual(ce.ips, m.resolvedIPs) {
			m.resolvedIPs = ce.ips
			m.lastResolve = time.Now()
			if m.config.RemoteWriteURL != "" {
				m.setClient(m.newRemoteWriteClient())
			}
			if m.config.Logger != nil {
				m.config.Logger.Info("DNS cache hit, refreshed client",
					zap.String("host", m.targetHost), zap.Strings("ips", ce.ips))
			}
			return true
		}
		m.lastResolve = time.Now()
		return false
	}

	var (
		newSet []string
		err    error
	)
	if m.dnsCfg.enabled {
		resolveCtx, cancel := context.WithTimeout(ctx, m.dnsCfg.timeout)
		newSet, err = m.resolveFastestWithContext(resolveCtx, m.targetHost)
		cancel()
	} else {
		lookupIP := m.lookupIP
		if lookupIP == nil {
			lookupIP = net.DefaultResolver.LookupIP
		}
		sysIPs, e := lookupIP(ctx, "ip", m.targetHost)
		err = e
		for _, ip := range sysIPs {
			newSet = append(newSet, ip.String())
		}
	}
	if ctx.Err() != nil {
		return false
	}

	if err != nil || len(newSet) == 0 {
		if m.config.Logger != nil {
			m.config.Logger.Warn("DNS lookup failed", zap.String("host", m.targetHost), zap.Error(err))
		}
		m.lastResolve = time.Now()
		return false
	}

	changed := !stringSlicesEqual(newSet, m.resolvedIPs)
	m.resolvedIPs = newSet
	m.lastResolve = time.Now()

	// Cache the result
	if m.dnsCfg.enabled {
		m.dnsCache[m.targetHost] = dnsCacheEntry{ips: newSet, ttl: time.Now().Add(m.dnsCfg.cacheTTL)}
	}

	if changed || force {
		// Recreate client to force new connections
		if m.config.RemoteWriteURL != "" {
			m.setClient(m.newRemoteWriteClient())
			if m.config.Logger != nil {
				m.config.Logger.Info("Refreshed remote write client after DNS update",
					zap.String("host", m.targetHost), zap.Strings("ips", m.resolvedIPs))
			}
		}
		return true
	}
	return false
}

func (m *managerImpl) getClient() *promwrite.Client {
	m.clientMu.RLock()
	defer m.clientMu.RUnlock()
	return m.client
}

func (m *managerImpl) setClient(client *promwrite.Client) {
	m.clientMu.Lock()
	m.client = client
	m.clientMu.Unlock()
}

func (m *managerImpl) newRemoteWriteClient() *promwrite.Client {
	if m.config.RemoteWriteURL == "" {
		return nil
	}
	if !m.dnsCfg.enabled || m.targetHost == "" || net.ParseIP(m.targetHost) != nil {
		return promwrite.NewClient(m.config.RemoteWriteURL)
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	baseDialer := &net.Dialer{}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || !stringsEqualFold(host, m.targetHost) {
			return baseDialer.DialContext(ctx, network, address)
		}

		ips, err := m.resolveHostForDial(ctx, host)
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := baseDialer.DialContext(ctx, network, net.JoinHostPort(ip, port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("no resolved ips for %s", host)
	}

	return promwrite.NewClient(m.config.RemoteWriteURL, promwrite.HttpClient(&http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
	}))
}

func (m *managerImpl) resolveHostForDial(ctx context.Context, host string) ([]string, error) {
	m.dnsMu.Lock()
	if ce, ok := m.dnsCache[host]; ok && time.Now().Before(ce.ttl) {
		ips := append([]string(nil), ce.ips...)
		m.resolvedIPs = ips
		m.lastResolve = time.Now()
		m.dnsMu.Unlock()
		return ips, nil
	}
	m.dnsMu.Unlock()

	resolveCtx, cancel := context.WithTimeout(ctx, m.dnsCfg.timeout)
	defer cancel()

	ips, err := m.resolveFastestWithContext(resolveCtx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no dns result")
	}

	m.dnsMu.Lock()
	ipCopy := append([]string(nil), ips...)
	m.resolvedIPs = ipCopy
	m.lastResolve = time.Now()
	m.dnsCache[host] = dnsCacheEntry{ips: ipCopy, ttl: time.Now().Add(m.dnsCfg.cacheTTL)}
	m.dnsMu.Unlock()
	return ips, nil
}

// resolveFastest queries all configured resolvers concurrently and returns first success
func (m *managerImpl) resolveFastest(host string) ([]string, error) {
	ctx, cancel := context.WithTimeout(m.ctx, m.dnsCfg.timeout)
	defer cancel()
	return m.resolveFastestWithContext(ctx, host)
}

func (m *managerImpl) resolveFastestWithContext(ctx context.Context, host string) ([]string, error) {
	type result struct {
		ips []string
		err error
	}
	attempts := 1 + len(m.dnsCfg.udpServers) + len(m.dnsCfg.tlsServers) + len(m.dnsCfg.dohEndpoints)
	ch := make(chan result, attempts)
	var wg sync.WaitGroup

	// UDP servers
	for _, srv := range m.dnsCfg.udpServers {
		s := srv
		wg.Add(1)
		go func() {
			defer wg.Done()
			ips, err := resolveUDP(ctx, host, s)
			select {
			case ch <- result{ips, err}:
			case <-ctx.Done():
			}
		}()
	}

	// TLS servers (DoT)
	for _, srv := range m.dnsCfg.tlsServers {
		s := srv
		wg.Add(1)
		go func() {
			defer wg.Done()
			ips, err := resolveTLS(ctx, host, s)
			select {
			case ch <- result{ips, err}:
			case <-ctx.Done():
			}
		}()
	}

	// DoH endpoints
	for _, ep := range m.dnsCfg.dohEndpoints {
		e := ep
		wg.Add(1)
		go func() {
			defer wg.Done()
			ips, err := resolveDoH(ctx, host, e)
			select {
			case ch <- result{ips, err}:
			case <-ctx.Done():
			}
		}()
	}

	// System resolver as fallback
	wg.Add(1)
	go func() {
		defer wg.Done()
		netIPs, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		ips := make([]string, 0, len(netIPs))
		for _, ip := range netIPs {
			ips = append(ips, ip.String())
		}
		select {
		case ch <- result{ips, err}:
		case <-ctx.Done():
		}
	}()

	var firstErr error
	for i := 0; i < attempts; i++ {
		select {
		case r := <-ch:
			if r.err == nil && len(r.ips) > 0 {
				return r.ips, nil
			}
			if firstErr == nil {
				firstErr = r.err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	wg.Wait()
	if firstErr == nil {
		firstErr = fmt.Errorf("no dns result")
	}
	return nil, firstErr
}

func stringsEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ca := a[i]
		cb := b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func resolveUDP(ctx context.Context, host, server string) ([]string, error) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(host), dns.TypeA)
	c := &dns.Client{Net: "udp", Timeout: 800 * time.Millisecond}
	r, _, err := c.ExchangeContext(ctx, m, server)
	if err != nil || r == nil || r.Rcode != dns.RcodeSuccess {
		return nil, fmt.Errorf("udp dns failed: %v", err)
	}
	ips := make([]string, 0, len(r.Answer))
	for _, ans := range r.Answer {
		if a, ok := ans.(*dns.A); ok {
			ips = append(ips, a.A.String())
		}
	}
	return ips, nil
}

func resolveTLS(ctx context.Context, host, server string) ([]string, error) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(host), dns.TypeA)
	c := &dns.Client{Net: "tcp-tls", Timeout: 800 * time.Millisecond}
	r, _, err := c.ExchangeContext(ctx, m, server)
	if err != nil || r == nil || r.Rcode != dns.RcodeSuccess {
		return nil, fmt.Errorf("tls dns failed: %v", err)
	}
	ips := make([]string, 0, len(r.Answer))
	for _, ans := range r.Answer {
		if a, ok := ans.(*dns.A); ok {
			ips = append(ips, a.A.String())
		}
	}
	return ips, nil
}

func resolveDoH(ctx context.Context, host, endpoint string) ([]string, error) {
	q := new(dns.Msg)
	q.SetQuestion(dns.Fqdn(host), dns.TypeA)
	payload, err := q.Pack()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/dns-message")
	req.Header.Set("Accept", "application/dns-message")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("doh status: %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var r dns.Msg
	if err := r.Unpack(body); err != nil {
		return nil, err
	}
	if r.Rcode != dns.RcodeSuccess {
		return nil, fmt.Errorf("doh rcode: %d", r.Rcode)
	}
	ips := make([]string, 0, len(r.Answer))
	for _, ans := range r.Answer {
		if a, ok := ans.(*dns.A); ok {
			ips = append(ips, a.A.String())
		}
	}
	return ips, nil
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// GetOutboundIPv4 gets the outbound IPv4 address of the local machine
func GetOutboundIPv4() (string, error) {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return "", err
	}
	defer conn.Close()

	localAddr := conn.LocalAddr().(*net.UDPAddr)
	return localAddr.IP.String(), nil
}
