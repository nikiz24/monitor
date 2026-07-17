package monitor

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	dto "github.com/prometheus/client_model/go"
)

type aggregationGenerationMerger struct {
	builder          *snapshotBuilder
	limits           AggregationLimits
	masterNamespace  string
	masterSubsystem  string
	sourceIDs        map[aggregationSourceKey]struct{}
	sourceIDCapacity int
	sourceIDMapBytes int64
	sources          int64
	families         int64
	expandedSeries   int64
	histogramBuckets int64
}

type aggregationSourceKey struct {
	scope    string
	sourceID string
}

func newAggregationGenerationMerger(capturedAt time.Time, local SourceSnapshotResult, limits AggregationLimits) (*aggregationGenerationMerger, error) {
	merger, err := newAggregationGenerationMergerBuilder(capturedAt, limits, snapshotBuildConfig{unqualifiedNames: true})
	if err != nil {
		return nil, err
	}
	if local.Snapshot != nil {
		merger.masterNamespace = local.Snapshot.Namespace
		merger.masterSubsystem = local.Snapshot.Subsystem
	}
	if err := merger.merge("", local, false); err != nil {
		merger.abort()
		return nil, err
	}
	return merger, nil
}

func newAggregationGenerationMergerBuilder(capturedAt time.Time, limits AggregationLimits, config snapshotBuildConfig) (*aggregationGenerationMerger, error) {
	normalized, err := normalizeAggregationLimits(limits)
	if err != nil {
		return nil, err
	}
	config.capturedAt = capturedAt
	config.maxSeries = normalizedInt64ToInt(normalized.MaxSeries)
	config.maxBytes = normalized.MaxSnapshotBytes
	config.maxLabels = normalizedInt64ToInt(normalized.MaxLabelsPerSeries)
	config.maxLabelBytes = normalizedInt64ToInt(normalized.MaxLabelBytesPerSeries)
	builder, err := newSnapshotBuilder(config)
	if err != nil {
		return nil, aggregationLimitError(err)
	}
	return &aggregationGenerationMerger{
		builder: builder,
		limits:  normalized,
	}, nil
}

func newAggregationDirectGenerationMerger(capturedAt time.Time, namespace, subsystem string, local SourceDescriptor, limits AggregationLimits) (*aggregationGenerationMerger, sourceLabelSetID, error) {
	if !validAggregationNamespaceSubsystem(namespace, subsystem) {
		return nil, 0, fmt.Errorf("%w: invalid local namespace/subsystem", ErrAggregationInvalidConfig)
	}
	merger, err := newAggregationGenerationMergerBuilder(capturedAt, limits, snapshotBuildConfig{
		namespace:    namespace,
		subsystem:    subsystem,
		commonLabels: nil,
	})
	if err != nil {
		return nil, 0, err
	}
	merger.masterNamespace = namespace
	merger.masterSubsystem = subsystem
	sourceID, err := merger.internSource("", local)
	if err != nil {
		merger.abort()
		return nil, 0, err
	}
	return merger, sourceID, nil
}

func (m *aggregationGenerationMerger) Merge(result SourceSnapshotResult) error {
	return m.mergeScoped("", result)
}

func (m *aggregationGenerationMerger) mergeScoped(scope string, result SourceSnapshotResult) error {
	if m == nil || m.builder == nil {
		return fmt.Errorf("%w: merger is not active", ErrAggregationSourceResult)
	}
	if err := m.merge(scope, result, true); err != nil {
		m.abort()
		return err
	}
	return nil
}

func (m *aggregationGenerationMerger) recordScopedSource(scope, sourceID string) error {
	if m == nil || m.builder == nil {
		return fmt.Errorf("%w: merger is not active", ErrAggregationSourceResult)
	}
	if err := validateAggregationSourceID(sourceID); err != nil {
		m.abort()
		return err
	}
	if err := m.reserveSource(scope, sourceID); err != nil {
		m.abort()
		return err
	}
	return nil
}

func (m *aggregationGenerationMerger) Finish() (*snapshot, error) {
	if m == nil || m.builder == nil {
		return nil, fmt.Errorf("%w: merger is not active", ErrAggregationSourceResult)
	}
	built, err := m.builder.Finish()
	m.abort()
	if err != nil {
		return nil, aggregationLimitError(err)
	}
	return built, nil
}

func (m *aggregationGenerationMerger) merge(scope string, result SourceSnapshotResult, reserveInternalFamilies bool) error {
	if err := validateAggregationSourceResult(result); err != nil {
		return err
	}
	sourceLabelSetID, err := m.internSource(scope, result.Source)
	if err != nil {
		return err
	}
	if err := m.mergeRegistrySnapshot(result.Snapshot, sourceLabelSetID, reserveInternalFamilies); err != nil {
		return err
	}
	return nil
}

func (m *aggregationGenerationMerger) internSource(scope string, source SourceDescriptor) (sourceLabelSetID, error) {
	if err := validateAggregationSourceDescriptor(source); err != nil {
		return 0, err
	}
	if err := m.reserveSource(scope, source.SourceID); err != nil {
		return 0, err
	}
	if err := validateCustomLabels(source.CustomLabels); err != nil {
		return 0, err
	}
	sourceLabelCount := int64(len(source.CustomLabels)) + 3
	if sourceLabelCount < 0 || sourceLabelCount > int64(math.MaxInt) || sourceLabelCount > m.limits.MaxLabelsPerSeries {
		return 0, fmt.Errorf("%w: source labels exceed per-series limits", ErrAggregationLimit)
	}
	sourceLabelScratch, ok := plannedAllocationBytes(int(sourceLabelCount), int64(unsafe.Sizeof(SnapshotLabel{})))
	if !ok || m.builder.checkConstructionPeak(0, sourceLabelScratch) != nil {
		return 0, fmt.Errorf("%w: source labels exceed per-series limits", ErrAggregationLimit)
	}

	sourceLabels, err := exportedCommonLabels(Config{
		ServiceName:  source.ServiceName,
		InstanceIP:   source.InstanceIP,
		CustomLabels: source.CustomLabels,
	})
	if err != nil {
		return 0, err
	}
	sourceLabelBytes, err := snapshotLabelDataBytes(sourceLabels)
	if err != nil {
		return 0, aggregationLimitError(err)
	}
	if int64(len(sourceLabels)) > m.limits.MaxLabelsPerSeries || sourceLabelBytes > m.limits.MaxLabelBytesPerSeries || sourceLabelBytes > m.limits.MaxSnapshotBytes {
		return 0, fmt.Errorf("%w: source labels exceed per-series limits", ErrAggregationLimit)
	}
	ownedWithScratch, ok := addEstimate(m.builder.ownedVariableBytes, sourceLabelScratch)
	if !ok {
		return 0, fmt.Errorf("%w: source label scratch estimate overflows", ErrAggregationLimit)
	}
	m.builder.ownedVariableBytes = ownedWithScratch
	sourceLabelSetID, err := m.builder.internOwnedSourceLabelSet(sourceLabels)
	if err != nil {
		m.builder.ownedVariableBytes -= sourceLabelScratch
		return 0, aggregationLimitError(err)
	}
	m.builder.ownedVariableBytes -= sourceLabelScratch
	return sourceLabelSetID, nil
}

func (m *aggregationGenerationMerger) reserveSource(scope, sourceID string) error {
	if m.sources >= m.limits.MaxSources {
		return fmt.Errorf("%w: sources exceed %d", ErrAggregationLimit, m.limits.MaxSources)
	}
	if int64(len(sourceID)) > m.limits.MaxSourceIDBytes {
		return fmt.Errorf("%w: source ID exceeds %d bytes", ErrAggregationLimit, m.limits.MaxSourceIDBytes)
	}
	key := aggregationSourceKey{scope: scope, sourceID: sourceID}
	if _, exists := m.sourceIDs[key]; exists {
		return fmt.Errorf("%w: duplicate source ID %q", ErrAggregationSourceResult, sourceID)
	}
	if err := m.addSourceID(scope, sourceID); err != nil {
		return err
	}
	m.sources++
	return nil
}

const (
	aggregationSourceIDMapBaseEstimate  = int64(256)
	aggregationSourceIDMapEntryEstimate = int64(80) + int64(unsafe.Sizeof(aggregationSourceKey{}))
)

func (m *aggregationGenerationMerger) addSourceID(scope, sourceID string) error {
	required := len(m.sourceIDs) + 1
	capacity := m.sourceIDCapacity
	if required > capacity {
		var ok bool
		capacity, ok = amortizedCapacity(capacity, required)
		if !ok {
			return fmt.Errorf("%w: source ID map capacity overflows", ErrAggregationLimit)
		}
	}
	mapBytes := m.sourceIDMapBytes
	mapGrowthBytes := int64(0)
	if capacity != m.sourceIDCapacity {
		var ok bool
		mapBytes, ok = aggregationSourceIDMapBytes(capacity)
		if !ok {
			return fmt.Errorf("%w: source ID map estimate overflows", ErrAggregationLimit)
		}
		mapGrowthBytes = mapBytes
	}
	cloneBytes := int64(len(sourceID))
	transientBytes, ok := addEstimate(cloneBytes, mapGrowthBytes)
	if !ok || m.builder.checkConstructionPeak(0, transientBytes) != nil {
		return fmt.Errorf("%w: source ID control peak exceeds snapshot budget", ErrAggregationLimit)
	}

	ownedDelta := cloneBytes
	if capacity != m.sourceIDCapacity {
		mapDelta := mapBytes - m.sourceIDMapBytes
		ownedDelta, ok = addEstimate(ownedDelta, mapDelta)
		if !ok {
			return fmt.Errorf("%w: source ID control estimate overflows", ErrAggregationLimit)
		}
	}
	ownedNext, ok := addEstimate(m.builder.ownedVariableBytes, ownedDelta)
	if !ok {
		return fmt.Errorf("%w: source ID control estimate overflows", ErrAggregationLimit)
	}

	clonedSourceID := strings.Clone(sourceID)
	if capacity != m.sourceIDCapacity {
		grown := make(map[aggregationSourceKey]struct{}, capacity)
		for existing := range m.sourceIDs {
			grown[existing] = struct{}{}
		}
		m.sourceIDs = grown
		m.sourceIDCapacity = capacity
		m.sourceIDMapBytes = mapBytes
	}
	m.sourceIDs[aggregationSourceKey{scope: scope, sourceID: clonedSourceID}] = struct{}{}
	m.builder.ownedVariableBytes = ownedNext
	return nil
}

func aggregationSourceIDMapBytes(capacity int) (int64, bool) {
	if capacity <= 0 {
		return 0, capacity == 0
	}
	entries, ok := multiplyEstimate(int64(capacity), aggregationSourceIDMapEntryEstimate)
	if !ok {
		return 0, false
	}
	return addEstimate(aggregationSourceIDMapBaseEstimate, entries)
}

func validateAggregationSourceResult(result SourceSnapshotResult) error {
	if result.Err != nil {
		return fmt.Errorf("%w: source %q contains error: %w", ErrAggregationSourceResult, result.Source.SourceID, result.Err)
	}
	if result.Snapshot == nil {
		return fmt.Errorf("%w: source %q has nil snapshot", ErrAggregationSourceResult, result.Source.SourceID)
	}
	return validateAggregationSourceDescriptor(result.Source)
}

func validateAggregationSourceDescriptor(source SourceDescriptor) error {
	if err := validateAggregationSourceID(source.SourceID); err != nil {
		return err
	}
	for _, field := range [...]struct {
		name  string
		value string
	}{
		{name: "ServiceName", value: source.ServiceName},
		{name: "InstanceIP", value: source.InstanceIP},
	} {
		if field.value == "" {
			return fmt.Errorf("%w: %s is empty", ErrAggregationSourceResult, field.name)
		}
		if !utf8.ValidString(field.value) {
			return fmt.Errorf("%w: %s is not valid UTF-8", ErrAggregationSourceResult, field.name)
		}
	}
	return nil
}

func validateAggregationSourceID(sourceID string) error {
	if sourceID == "" {
		return fmt.Errorf("%w: SourceID is empty", ErrAggregationSourceResult)
	}
	if !utf8.ValidString(sourceID) {
		return fmt.Errorf("%w: SourceID is not valid UTF-8", ErrAggregationSourceResult)
	}
	return nil
}

func (m *aggregationGenerationMerger) mergeRegistrySnapshot(value *RegistrySnapshot, sourceLabelSetID sourceLabelSetID, reserveInternalFamilies bool) error {
	if value != nil && value.snapshot != nil && aggregationCountExceeds(int64(len(m.builder.samples)), int64(len(value.snapshot.Samples)), m.limits.MaxSeries) {
		return fmt.Errorf("%w: logical series exceed %d", ErrAggregationLimit, m.limits.MaxSeries)
	}
	if err := validateAggregationRegistrySnapshot(value, m.builder); err != nil {
		return err
	}
	canonical := value.snapshot
	appender := sourceSnapshotAppender{builder: m.builder, sourceLabelSetID: sourceLabelSetID}
	storedSourceLabels, err := m.builder.sourceLabelsForSet(sourceLabelSetID)
	if err != nil {
		return err
	}
	for _, family := range canonical.Families {
		if reserveInternalFamilies {
			if err := validateAggregationBusinessMetricFamily(family.Name); err != nil {
				return err
			}
		}
		start := uint64(family.SampleStart)
		end := start + uint64(family.SampleCount)
		if family.SampleCount == 0 || end < start || end > uint64(len(canonical.Samples)) {
			return fmt.Errorf("%w: invalid family sample range", ErrRegistrySnapshotMalformed)
		}
		qualifiedBytes, ok := addEstimate(int64(len(value.Namespace)), int64(len(value.Subsystem)))
		if !ok {
			return fmt.Errorf("%w: qualified family name overflows", ErrAggregationLimit)
		}
		qualifiedBytes, ok = addEstimate(qualifiedBytes, int64(len(family.Name)))
		if ok {
			qualifiedBytes, ok = addEstimate(qualifiedBytes, 2)
		}
		if !ok || qualifiedBytes > int64(math.MaxInt) || qualifiedBytes > m.limits.MaxSnapshotBytes {
			return fmt.Errorf("%w: qualified family name exceeds snapshot budget", ErrAggregationLimit)
		}
		if m.builder.checkConstructionPeak(0, qualifiedBytes) != nil {
			return fmt.Errorf("%w: qualified family name exceeds construction peak", ErrAggregationLimit)
		}
		qualifiedName := fullyQualifiedMetricName(value.Namespace, value.Subsystem, family.Name)
		if reserveInternalFamilies {
			if err := m.validateProviderMetricFamily(qualifiedName); err != nil {
				return err
			}
		}
		familyKey := snapshotFamilyIndexKey{namespace: value.Namespace, subsystem: value.Subsystem, name: family.Name}
		_, structuredFamily := m.builder.familyIDs[familyKey]
		_, canonicalFamily := m.builder.canonicalFamilyIDs[qualifiedName]
		existingFamily := structuredFamily || canonicalFamily
		if !existingFamily && m.families >= m.limits.MaxFamilies {
			return fmt.Errorf("%w: families exceed %d", ErrAggregationLimit, m.limits.MaxFamilies)
		}
		ownedWithFamilyScratch, ok := addEstimate(m.builder.ownedVariableBytes, qualifiedBytes)
		if !ok {
			return fmt.Errorf("%w: qualified family scratch estimate overflows", ErrAggregationLimit)
		}
		m.builder.ownedVariableBytes = ownedWithFamilyScratch
		familyNameTransferred := false
		for sampleIndex := start; sampleIndex < end; sampleIndex++ {
			sample := canonical.Samples[sampleIndex]
			labelStart := uint64(sample.LabelStart)
			labelEnd := labelStart + uint64(sample.LabelCount)
			if labelEnd < labelStart || labelEnd > uint64(len(canonical.Labels)) {
				return fmt.Errorf("%w: invalid sample label range", ErrRegistrySnapshotMalformed)
			}
			inputLabels := canonical.Labels[labelStart:labelEnd]
			labelDataBytes, err := snapshotLabelDataBytes(inputLabels)
			if err != nil {
				return aggregationLimitError(err)
			}
			if labelDataBytes > m.limits.MaxSnapshotBytes || m.builder.validateLabelLimitsWithSourceLabels(storedSourceLabels, len(inputLabels), labelDataBytes) != nil {
				return fmt.Errorf("%w: labels for %q exceed per-series limits", ErrAggregationLimit, qualifiedName)
			}
			expanded := int64(1)
			buckets := int64(0)
			if family.MetricType == Histogram {
				buckets = int64(len(sample.Histogram.Bucket))
				if buckets > m.limits.MaxHistogramBucketsPerSeries {
					return fmt.Errorf("%w: histogram %q has %d buckets, limit %d", ErrAggregationLimit, qualifiedName, buckets, m.limits.MaxHistogramBucketsPerSeries)
				}
				expanded = buckets + 3
			}
			if aggregationCountExceeds(m.expandedSeries, expanded, m.limits.MaxExpandedSeries) {
				return fmt.Errorf("%w: expanded series exceed %d", ErrAggregationLimit, m.limits.MaxExpandedSeries)
			}
			if aggregationCountExceeds(m.histogramBuckets, buckets, m.limits.MaxTotalHistogramBuckets) {
				return fmt.Errorf("%w: histogram buckets exceed %d", ErrAggregationLimit, m.limits.MaxTotalHistogramBuckets)
			}
			var appendErr error
			ownFamilyName := !existingFamily
			switch family.MetricType {
			case Counter, Gauge:
				appendErr = appender.appendOwnedScalar(qualifiedName, familyKey, family.MetricType, sample.Value, inputLabels, ownFamilyName)
			case Histogram:
				appendErr = appender.appendOwnedHistogram(qualifiedName, familyKey, sample.Histogram, inputLabels, ownFamilyName)
			default:
				appendErr = fmt.Errorf("%w: unsupported metric type %d", ErrMetricTypeConflict, family.MetricType)
			}
			if appendErr != nil {
				if !familyNameTransferred {
					m.builder.ownedVariableBytes -= qualifiedBytes
				}
				return aggregationLimitError(appendErr)
			}
			if ownFamilyName {
				familyNameTransferred = true
				m.families++
				existingFamily = true
			}
			m.expandedSeries += expanded
			m.histogramBuckets += buckets
		}
		if !familyNameTransferred {
			m.builder.ownedVariableBytes -= qualifiedBytes
		}
	}
	return nil
}

func (m *aggregationGenerationMerger) validateProviderMetricFamily(name string) error {
	for _, internalName := range internalMetricFamilyNames {
		for _, suffix := range aggregationInternalMetricSuffixes {
			if aggregationCanonicalFamilyMatches(name, m.masterNamespace, m.masterSubsystem, internalName, suffix) {
				return fmt.Errorf("%w: metric %q is reserved for monitor self-metrics", ErrReservedMetricName, name)
			}
		}
	}
	for _, internalName := range aggregationInternalMetricFamilyNames {
		for _, suffix := range aggregationInternalMetricSuffixes {
			if aggregationCanonicalFamilyMatches(name, m.masterNamespace, m.masterSubsystem, internalName, suffix) {
				return fmt.Errorf("%w: metric %q is reserved for monitor self-metrics", ErrReservedMetricName, name)
			}
		}
	}
	return nil
}

var aggregationInternalMetricSuffixes = [...]string{"", "_bucket", "_sum", "_count"}

func validateAggregationBusinessMetricFamily(name string) error {
	if err := validateBusinessMetricFamily(name); err != nil {
		return err
	}
	const aggregationPrefix = "monitor_aggregation_"
	if len(name) < len(aggregationPrefix) || name[:len(aggregationPrefix)] != aggregationPrefix {
		return nil
	}
	for _, internalName := range aggregationInternalMetricFamilyNames {
		for _, suffix := range aggregationInternalMetricSuffixes {
			if metricFamilyMatches(name, internalName, suffix) {
				return fmt.Errorf("%w: metric %q is reserved for monitor aggregation self-metrics", ErrReservedMetricName, name)
			}
		}
	}
	return nil
}

func metricFamilyMatches(name, family, suffix string) bool {
	return len(name) == len(family)+len(suffix) && name[:len(family)] == family && name[len(family):] == suffix
}

func aggregationCanonicalFamilyMatches(name, namespace, subsystem, family, suffix string) bool {
	namespaceEnd := len(namespace)
	subsystemStart := namespaceEnd + 1
	familyStart := subsystemStart + len(subsystem) + 1
	if len(name) != familyStart+len(family)+len(suffix) {
		return false
	}
	return name[:namespaceEnd] == namespace && name[namespaceEnd] == '_' &&
		name[subsystemStart:subsystemStart+len(subsystem)] == subsystem && name[familyStart-1] == '_' &&
		name[familyStart:familyStart+len(family)] == family && name[familyStart+len(family):] == suffix
}

type aggregationDirectSourceAppender struct {
	merger                     *aggregationGenerationMerger
	appender                   sourceSnapshotAppender
	reserveAggregationFamilies bool
}

func newAggregationDirectSourceAppender(merger *aggregationGenerationMerger, sourceID sourceLabelSetID, reserveInternalFamilies bool) aggregationDirectSourceAppender {
	return aggregationDirectSourceAppender{
		merger:                     merger,
		reserveAggregationFamilies: reserveInternalFamilies,
		appender: sourceSnapshotAppender{
			builder:                 merger.builder,
			sourceLabelSetID:        sourceID,
			reserveInternalFamilies: reserveInternalFamilies,
		},
	}
}

func (a aggregationDirectSourceAppender) AppendScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel) error {
	newFamily, err := a.preflight(name, metricType, 1, 0)
	if err != nil {
		return err
	}
	if err := a.appender.AppendScalar(name, metricType, value, labels); err != nil {
		return aggregationLimitError(err)
	}
	a.commit(newFamily, 1, 0)
	return nil
}

func (a aggregationDirectSourceAppender) AppendHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel) error {
	normalizedBucketCount, dtoBytes, err := validateAndEstimateSnapshotHistogram(histogram)
	if err != nil {
		return aggregationLimitError(err)
	}
	buckets := int64(normalizedBucketCount)
	expanded := buckets + 3
	newFamily, err := a.preflight(name, Histogram, expanded, buckets)
	if err != nil {
		return err
	}
	if err := a.appender.appendValidatedHistogram(name, histogram, normalizedBucketCount, dtoBytes, labels); err != nil {
		return aggregationLimitError(err)
	}
	a.commit(newFamily, expanded, buckets)
	return nil
}

func (a aggregationDirectSourceAppender) appendScalarPairs(name string, metricType MetricType, value float64, labelPairs []string) error {
	newFamily, err := a.preflight(name, metricType, 1, 0)
	if err != nil {
		return err
	}
	if err := a.appender.appendScalarPairs(name, metricType, value, labelPairs); err != nil {
		return aggregationLimitError(err)
	}
	a.commit(newFamily, 1, 0)
	return nil
}

func (a aggregationDirectSourceAppender) reserveSnapshotCapacity(hint snapshotCapacityHint) error {
	return aggregationLimitError(a.appender.reserveSnapshotCapacity(hint))
}

func (a aggregationDirectSourceAppender) preflight(name string, metricType MetricType, expanded, buckets int64) (bool, error) {
	if a.merger == nil || a.merger.builder == nil {
		return false, fmt.Errorf("%w: merger is not active", ErrAggregationSourceResult)
	}
	if a.reserveAggregationFamilies {
		if err := validateAggregationBusinessMetricFamily(name); err != nil {
			return false, err
		}
	}
	_, existingFamily := a.merger.builder.familyIDs[a.merger.builder.localFamilyIndexKey(name)]
	if !existingFamily && a.merger.families >= a.merger.limits.MaxFamilies {
		return false, fmt.Errorf("%w: families exceed %d", ErrAggregationLimit, a.merger.limits.MaxFamilies)
	}
	if buckets > a.merger.limits.MaxHistogramBucketsPerSeries {
		return false, fmt.Errorf("%w: histogram %q has %d buckets, limit %d", ErrAggregationLimit, name, buckets, a.merger.limits.MaxHistogramBucketsPerSeries)
	}
	if aggregationCountExceeds(a.merger.expandedSeries, expanded, a.merger.limits.MaxExpandedSeries) {
		return false, fmt.Errorf("%w: expanded series exceed %d", ErrAggregationLimit, a.merger.limits.MaxExpandedSeries)
	}
	if aggregationCountExceeds(a.merger.histogramBuckets, buckets, a.merger.limits.MaxTotalHistogramBuckets) {
		return false, fmt.Errorf("%w: histogram buckets exceed %d", ErrAggregationLimit, a.merger.limits.MaxTotalHistogramBuckets)
	}
	return !existingFamily, nil
}

func (a aggregationDirectSourceAppender) commit(newFamily bool, expanded, buckets int64) {
	if newFamily {
		a.merger.families++
	}
	a.merger.expandedSeries += expanded
	a.merger.histogramBuckets += buckets
}

func aggregationCountExceeds(current, added, limit int64) bool {
	return added < 0 || current < 0 || current > limit || added > limit-current
}

func validateAggregationRegistrySnapshot(value *RegistrySnapshot, builder *snapshotBuilder) error {
	if value.SchemaVersion != RegistrySnapshotSchemaVersionV1 {
		return fmt.Errorf("%w: schema %q", ErrRegistrySnapshotUnknownVersion, value.SchemaVersion)
	}
	if value.snapshot == nil {
		return fmt.Errorf("%w: nil canonical snapshot", ErrRegistrySnapshotMalformed)
	}
	canonical := value.snapshot
	if !validAggregationNamespaceSubsystem(value.Namespace, value.Subsystem) {
		return fmt.Errorf("%w: invalid namespace/subsystem", ErrRegistrySnapshotMalformed)
	}
	if len(canonical.CommonLabels) != 0 || len(canonical.SourceLabelSets) != 0 || len(canonical.SourceLabels) != 0 {
		return fmt.Errorf("%w: registry snapshot contains exported source labels", ErrRegistrySnapshotMalformed)
	}
	if canonical.legacyRemoteWrite || len(canonical.legacyTimestamps) != 0 || len(canonical.textPayload) != 0 || len(canonical.gzipPayload) != 0 {
		return fmt.Errorf("%w: registry snapshot contains transport state", ErrRegistrySnapshotMalformed)
	}

	coverageWords := len(canonical.Labels) / 64
	if len(canonical.Labels)%64 != 0 {
		coverageWords++
	}
	coverageBytes, ok := plannedAllocationBytes(coverageWords, int64(unsafe.Sizeof(uint64(0))))
	if !ok || builder.checkConstructionPeak(0, coverageBytes) != nil {
		return fmt.Errorf("%w: label coverage validation exceeds snapshot budget", ErrAggregationLimit)
	}
	labelCoverage := make([]uint64, coverageWords)
	expectedSampleStart := uint64(0)
	totalLabels := uint64(0)
	previousFamilyName := ""
	for familyIndex, family := range canonical.Families {
		if family.SampleCount == 0 || uint64(family.SampleStart) != expectedSampleStart {
			return fmt.Errorf("%w: family %d has invalid sample range", ErrRegistrySnapshotMalformed, familyIndex)
		}
		end := expectedSampleStart + uint64(family.SampleCount)
		if end < expectedSampleStart || end > uint64(len(canonical.Samples)) {
			return fmt.Errorf("%w: family %d has invalid sample range", ErrRegistrySnapshotMalformed, familyIndex)
		}
		if err := validateMetricName(family.Name); err != nil {
			return fmt.Errorf("%w: family %d: %v", ErrRegistrySnapshotMalformed, familyIndex, err)
		}
		if familyIndex > 0 && family.Name <= previousFamilyName {
			return fmt.Errorf("%w: families are not strictly sorted", ErrRegistrySnapshotMalformed)
		}
		previousFamilyName = family.Name
		switch family.MetricType {
		case Counter, Gauge, Histogram:
		default:
			return fmt.Errorf("%w: family %q has unsupported type %d", ErrRegistrySnapshotMalformed, family.Name, family.MetricType)
		}

		var previousLabels []snapshotLabel
		hasPreviousSample := false
		for sampleIndex := expectedSampleStart; sampleIndex < end; sampleIndex++ {
			sample := canonical.Samples[sampleIndex]
			if sample.SourceLabelSetID != 0 {
				return fmt.Errorf("%w: sample %d has source label set ID %d", ErrRegistrySnapshotMalformed, sampleIndex, sample.SourceLabelSetID)
			}
			labelStart := uint64(sample.LabelStart)
			labelEnd := labelStart + uint64(sample.LabelCount)
			if labelEnd < labelStart || labelEnd > uint64(len(canonical.Labels)) {
				return fmt.Errorf("%w: sample %d has invalid label range", ErrRegistrySnapshotMalformed, sampleIndex)
			}
			labels := canonical.Labels[labelStart:labelEnd]
			if err := validateAggregationBusinessLabels(labels); err != nil {
				return fmt.Errorf("%w: sample %d: %v", ErrRegistrySnapshotMalformed, sampleIndex, err)
			}
			if hasPreviousSample && compareMergedSnapshotLabelStreams(nil, nil, previousLabels, nil, nil, labels) >= 0 {
				return fmt.Errorf("%w: family %q samples are not strictly sorted", ErrRegistrySnapshotMalformed, family.Name)
			}
			previousLabels = labels
			hasPreviousSample = true
			for labelIndex := labelStart; labelIndex < labelEnd; labelIndex++ {
				word := labelIndex / 64
				bit := uint64(1) << (labelIndex % 64)
				if labelCoverage[word]&bit != 0 {
					return fmt.Errorf("%w: sample label ranges overlap", ErrRegistrySnapshotMalformed)
				}
				labelCoverage[word] |= bit
			}
			totalLabels += uint64(sample.LabelCount)
			if totalLabels > uint64(len(canonical.Labels)) {
				return fmt.Errorf("%w: sample label ranges overlap", ErrRegistrySnapshotMalformed)
			}
			switch family.MetricType {
			case Counter, Gauge:
				if sample.Histogram != nil {
					return fmt.Errorf("%w: scalar sample %d contains histogram", ErrRegistrySnapshotMalformed, sampleIndex)
				}
			case Histogram:
				bucketCount, _, err := validateAndEstimateSnapshotHistogram(sample.Histogram)
				if err != nil || bucketCount != len(sample.Histogram.GetBucket()) || sample.Value != 0 {
					return fmt.Errorf("%w: histogram sample %d is invalid", ErrRegistrySnapshotMalformed, sampleIndex)
				}
			}
		}
		expectedSampleStart = end
	}
	if expectedSampleStart != uint64(len(canonical.Samples)) || totalLabels != uint64(len(canonical.Labels)) {
		return fmt.Errorf("%w: canonical sample or label data is not fully covered", ErrRegistrySnapshotMalformed)
	}
	return nil
}

func validAggregationNamespaceSubsystem(namespace, subsystem string) bool {
	if namespace == "" {
		for index := range len(subsystem) {
			if !validPrometheusSubsequent(subsystem[index], true) {
				return false
			}
		}
		return true
	}
	if !validPrometheusInitial(namespace[0], true) {
		return false
	}
	for index := 1; index < len(namespace); index++ {
		if !validPrometheusSubsequent(namespace[index], true) {
			return false
		}
	}
	for index := range len(subsystem) {
		if !validPrometheusSubsequent(subsystem[index], true) {
			return false
		}
	}
	return true
}

func validateAggregationBusinessLabels(labels []snapshotLabel) error {
	previousName := ""
	for index, label := range labels {
		if !validPrometheusName(label.Name, false) {
			return fmt.Errorf("invalid label name %q", label.Name)
		}
		if !utf8.ValidString(label.Value) {
			return fmt.Errorf("label %q has invalid UTF-8 value", label.Name)
		}
		if isReservedLabel(label.Name) {
			return fmt.Errorf("label %q is reserved", label.Name)
		}
		if index > 0 && label.Name <= previousName {
			return fmt.Errorf("labels are not strictly sorted by unique name")
		}
		previousName = label.Name
	}
	return nil
}

func aggregationLimitError(err error) error {
	if errors.Is(err, ErrSnapshotLimit) {
		return fmt.Errorf("%w: %w", ErrAggregationLimit, err)
	}
	return err
}

func (m *aggregationGenerationMerger) abort() {
	if m == nil {
		return
	}
	m.builder = nil
	m.masterNamespace = ""
	m.masterSubsystem = ""
	m.sourceIDs = nil
	m.sourceIDCapacity = 0
	m.sourceIDMapBytes = 0
	m.sources = 0
	m.families = 0
	m.expandedSeries = 0
	m.histogramBuckets = 0
}
