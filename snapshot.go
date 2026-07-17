package monitor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	dto "github.com/prometheus/client_model/go"
)

var (
	ErrDuplicateSeries    = errors.New("duplicate metric series")
	ErrMetricTypeConflict = errors.New("metric family type conflict")
	ErrUnsupportedSummary = errors.New("summary requires structured collector")
	ErrMalformedHistogram = errors.New("malformed legacy histogram")
	ErrSnapshotLimit      = errors.New("snapshot byte limit reached")
	ErrSnapshotFinished   = errors.New("snapshot builder already finished")
)

type snapshotLabel = SnapshotLabel

type sourceLabelSetID uint32

type snapshotLabelSet struct {
	LabelStart uint32
	LabelCount uint16
}

type snapshotSample struct {
	// familyID and sortKey* are builder-only and are zeroed before publication.
	familyID         uint32
	sortKeyStart     uint32
	sortKeyLength    uint32
	SourceLabelSetID sourceLabelSetID
	Value            float64
	LabelStart       uint32
	LabelCount       uint16
	Histogram        *dto.Histogram
}

type snapshotFamily struct {
	Name        string
	MetricType  MetricType
	SampleStart uint32
	SampleCount uint32
}

type snapshot struct {
	CapturedAt      time.Time
	CommonLabels    []snapshotLabel
	SourceLabelSets []snapshotLabelSet
	SourceLabels    []snapshotLabel
	Families        []snapshotFamily
	Samples         []snapshotSample
	// Labels retain insertion-order backing; each sorted sample addresses its
	// own deterministically sorted label run through LabelStart/LabelCount.
	Labels         []snapshotLabel
	EstimatedBytes int64
	aggregation    aggregationSnapshotMetrics
	// legacyTimestamps is allocated only for push-only compatibility snapshots.
	legacyRemoteWrite bool
	legacyTimestamps  []int64
	// labelArena owns the immutable bytes referenced by CommonLabels and Labels.
	labelArena  string
	textPayload []byte
	gzipPayload []byte
}

type aggregationSnapshotMetrics struct {
	Valid            bool
	Partial          bool
	SucceededSources int64
	FailedSources    int64
}

func snapshotSeriesCount(value *snapshot) int {
	if value == nil {
		return 0
	}
	return len(value.Samples)
}

func snapshotCanonicalBytes(value *snapshot) int64 {
	if value == nil {
		return 0
	}
	return value.EstimatedBytes
}

type snapshotBuildConfig struct {
	capturedAt        time.Time
	namespace         string
	subsystem         string
	commonLabels      []SnapshotLabel
	maxSeries         int
	maxBytes          int64
	maxLabels         int
	maxLabelBytes     int
	legacyRemoteWrite bool
	// unqualifiedNames is used by the registry contract, where namespace
	// and subsystem are metadata rather than part of each business family name.
	unqualifiedNames bool
}

// SnapshotAppender is valid only for the synchronous duration of a
// SnapshotCollector.CollectTo call. Collectors must not retain it or use it
// concurrently.
type SnapshotAppender interface {
	AppendScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel) error
	AppendHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel) error
}

type SnapshotCollector interface {
	Collector
	CollectTo(SnapshotAppender) error
}

type snapshotPairAppender interface {
	appendScalarPairs(name string, metricType MetricType, value float64, labelPairs []string) error
}

// snapshotCapacityAppender is deliberately private so only SDK-owned
// collectors can request allocation based on already validated topology.
type snapshotCapacityAppender interface {
	reserveSnapshotCapacity(snapshotCapacityHint) error
}

// internalSnapshotAppender exempts fixed SDK-owned labels from limits intended
// for caller-controlled business labels. The underlying builder still charges
// every self-series against the snapshot byte budget.
type internalSnapshotAppender struct {
	builder *snapshotBuilder
}

func (a internalSnapshotAppender) AppendScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel) error {
	maxLabels, maxLabelBytes := a.builder.maxLabels, a.builder.maxLabelBytes
	a.builder.maxLabels, a.builder.maxLabelBytes = 0, 0
	defer func() {
		a.builder.maxLabels, a.builder.maxLabelBytes = maxLabels, maxLabelBytes
	}()
	return a.builder.AppendScalar(name, metricType, value, labels)
}

func (a internalSnapshotAppender) AppendHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel) error {
	maxLabels, maxLabelBytes := a.builder.maxLabels, a.builder.maxLabelBytes
	a.builder.maxLabels, a.builder.maxLabelBytes = 0, 0
	defer func() {
		a.builder.maxLabels, a.builder.maxLabelBytes = maxLabels, maxLabelBytes
	}()
	return a.builder.AppendHistogram(name, histogram, labels)
}

// businessSnapshotAppender prevents caller-owned collectors from adding or
// extending SDK-owned metric families while preserving private fast paths.
type businessSnapshotAppender struct {
	builder                 *snapshotBuilder
	reserveInternalFamilies bool
}

// sourceSnapshotAppender binds one immutable, generation-local source label
// set to every sample appended through it. Keeping the ID on the appender
// value avoids mutable source state on snapshotBuilder.
type sourceSnapshotAppender struct {
	builder                 *snapshotBuilder
	sourceLabelSetID        sourceLabelSetID
	reserveInternalFamilies bool
}

func (a sourceSnapshotAppender) AppendScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel) error {
	if a.reserveInternalFamilies {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return a.builder.appendScalarWithSourceLabelSet(name, metricType, value, labels, a.sourceLabelSetID)
}

func (a sourceSnapshotAppender) AppendHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel) error {
	if a.reserveInternalFamilies {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return a.builder.appendHistogramWithSourceLabelSet(name, histogram, labels, a.sourceLabelSetID)
}

func (a sourceSnapshotAppender) appendValidatedHistogram(name string, histogram *dto.Histogram, normalizedBucketCount int, dtoBytes int64, labels []SnapshotLabel) error {
	if a.reserveInternalFamilies {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return a.builder.appendValidatedHistogramWithSourceLabelSet(name, histogram, normalizedBucketCount, dtoBytes, labels, a.sourceLabelSetID)
}

func (a sourceSnapshotAppender) appendOwnedScalar(name string, familyKey snapshotFamilyIndexKey, metricType MetricType, value float64, labels []SnapshotLabel, ownFamilyName bool) error {
	if a.reserveInternalFamilies {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return a.builder.appendOwnedScalarWithSourceLabelSet(name, familyKey, metricType, value, labels, a.sourceLabelSetID, ownFamilyName)
}

func (a sourceSnapshotAppender) appendOwnedHistogram(name string, familyKey snapshotFamilyIndexKey, histogram *dto.Histogram, labels []SnapshotLabel, ownFamilyName bool) error {
	if a.reserveInternalFamilies {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return a.builder.appendOwnedHistogramWithSourceLabelSet(name, familyKey, histogram, labels, a.sourceLabelSetID, ownFamilyName)
}

func (a sourceSnapshotAppender) appendScalarPairs(name string, metricType MetricType, value float64, labelPairs []string) error {
	if a.reserveInternalFamilies {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return a.builder.appendScalarPairsWithSourceLabelSet(name, metricType, value, labelPairs, a.sourceLabelSetID)
}

func (a sourceSnapshotAppender) reserveSnapshotCapacity(hint snapshotCapacityHint) error {
	return a.builder.reserveSnapshotCapacityWithSourceLabelSet(a.sourceLabelSetID, hint)
}

type legacyTimestampSnapshotAppender interface {
	appendLegacyScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel, timestamp time.Time) error
	appendLegacyHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel, timestamp time.Time) error
}

func (a businessSnapshotAppender) AppendScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel) error {
	if a.reserveInternalFamilies {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return a.builder.AppendScalar(name, metricType, value, labels)
}

func (a businessSnapshotAppender) AppendHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel) error {
	if a.reserveInternalFamilies {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return a.builder.AppendHistogram(name, histogram, labels)
}

func (a businessSnapshotAppender) appendScalarPairs(name string, metricType MetricType, value float64, labelPairs []string) error {
	if a.reserveInternalFamilies {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return a.builder.appendScalarPairs(name, metricType, value, labelPairs)
}

func (a businessSnapshotAppender) reserveSnapshotCapacity(hint snapshotCapacityHint) error {
	return a.builder.reserveSnapshotCapacity(hint)
}

func (a businessSnapshotAppender) appendLegacyScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel, timestamp time.Time) error {
	if a.reserveInternalFamilies {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return a.builder.appendScalarAt(name, metricType, value, labels, timestamp.UnixMilli())
}

func (a businessSnapshotAppender) appendLegacyHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel, timestamp time.Time) error {
	if a.reserveInternalFamilies {
		if err := validateBusinessMetricFamily(name); err != nil {
			return err
		}
	}
	return a.builder.appendHistogramAt(name, histogram, labels, timestamp.UnixMilli())
}

func validateBusinessMetricFamily(name string) error {
	const internalPrefix = "monitor_"
	if len(name) < len(internalPrefix) || name[:len(internalPrefix)] != internalPrefix {
		return nil
	}
	if isInternalMetricFamily(name) {
		return fmt.Errorf("%w: metric %q is reserved for monitor self-metrics", ErrReservedMetricName, name)
	}
	return nil
}

type snapshotCapacityHint struct {
	sampleCount         int
	familyCount         int
	labelCount          int
	labelDataBytes      int64
	maxSampleLabels     int
	maxSampleLabelBytes int64
}

type builderSample = snapshotSample

type seriesRef struct {
	familyID         uint32
	labelStart       uint32
	labelCount       uint16
	sourceLabelSetID sourceLabelSetID
}

type builderFamily struct {
	name       string
	metricType MetricType
}

type preparedFamily struct {
	id         uint32
	name       string
	indexKey   snapshotFamilyIndexKey
	metricType MetricType
	isNew      bool
}

type snapshotFamilyIndexKey struct {
	namespace string
	subsystem string
	name      string
}

type legacySampleSorter struct {
	samples         []builderSample
	timestamps      []int64
	families        []builderFamily
	sortKeys        []byte
	commonLabels    []snapshotLabel
	sourceLabelSets []snapshotLabelSet
	sourceLabels    []snapshotLabel
	labels          []snapshotLabel
}

func (s legacySampleSorter) Len() int { return len(s.samples) }

func (s legacySampleSorter) Less(left, right int) bool {
	leftSample, rightSample := s.samples[left], s.samples[right]
	leftFamily, rightFamily := s.families[leftSample.familyID], s.families[rightSample.familyID]
	if order := compareSnapshotStrings(leftFamily.name, rightFamily.name); order != 0 {
		return order < 0
	}
	if leftSample.SourceLabelSetID != 0 || rightSample.SourceLabelSetID != 0 {
		return comparePublishedSampleLabels(
			s.commonLabels, s.sourceLabelSets, s.sourceLabels, s.labels, leftSample, rightSample,
		) < 0
	}
	leftKey := s.sortKeys[int(leftSample.sortKeyStart) : int(leftSample.sortKeyStart)+int(leftSample.sortKeyLength)]
	rightKey := s.sortKeys[int(rightSample.sortKeyStart) : int(rightSample.sortKeyStart)+int(rightSample.sortKeyLength)]
	return bytes.Compare(leftKey, rightKey) < 0
}

func (s legacySampleSorter) Swap(left, right int) {
	s.samples[left], s.samples[right] = s.samples[right], s.samples[left]
	s.timestamps[left], s.timestamps[right] = s.timestamps[right], s.timestamps[left]
}

type snapshotBuilder struct {
	capturedAt                   time.Time
	namespace                    string
	subsystem                    string
	commonLabels                 []snapshotLabel
	commonNames                  map[string]struct{}
	commonLabelBytes             int64
	sourceLabelSets              []snapshotLabelSet
	sourceLabels                 []snapshotLabel
	sourceLabelSetIDs            map[uint64][]sourceLabelSetID
	sourceLabelSetIndexCapacity  int
	sourceLabelSetIDCapacity     int
	hashSourceLabelSet           func([]snapshotLabel) uint64
	families                     []builderFamily
	familyIDs                    map[snapshotFamilyIndexKey]uint32
	canonicalFamilyIDs           map[string]uint32
	familyPrefixLen              int
	samples                      []builderSample
	labels                       []snapshotLabel
	series                       map[uint64]seriesRef
	seriesCapacity               int
	collisionSeries              map[uint64][]seriesRef
	collisionIndexCapacity       int
	collisionBucketCapacity      int
	familyIndexCapacity          int
	canonicalFamilyIndexCapacity int
	hashSeries                   func(string, []snapshotLabel) uint64
	ownedVariableBytes           int64
	estimatedBytes               int64
	maxSeries                    int
	maxBytes                     int64
	maxLabels                    int
	maxLabelBytes                int
	finished                     bool
	legacyRemoteWrite            bool
	legacyTimestamps             []int64
	unqualifiedNames             bool
}

const (
	// snapshotBaseEstimate covers the fixed snapshot value on the target architecture.
	snapshotBaseEstimate   = int64(unsafe.Sizeof(snapshot{}))
	snapshotFamilyEstimate = int64(128)
	// snapshotSampleEstimate includes the retained sample plus conservative
	// primary/collision dedup-index growth overhead per series.
	snapshotSampleEstimate = int64(192)
	// snapshotLabelEstimate includes the retained header plus conservative
	// slice-growth and common-label index overhead.
	snapshotLabelEstimate               = int64(64)
	snapshotSourceLabelSetEstimate      = int64(64)
	snapshotSourceLabelSetIDEstimate    = int64(4)
	snapshotSeriesIndexCapacityEstimate = int64(96)
	// seriesRef is 12 bytes on 64-bit platforms; round up for allocation padding.
	snapshotCollisionRefCapacityEstimate = int64(16)
	snapshotFamilyIndexCapacityEstimate  = int64(160)
	// The canonical flat-name index has one owned string key and uint32 value.
	snapshotCanonicalFamilyIndexCapacityEstimate = int64(96)
	snapshotArenaAllocationPadding               = int64(64 << 10)
	// snapshotHistogramEstimate covers the generated dto.Histogram value,
	// SampleCount/SampleSum pointees, and allocation padding.
	snapshotHistogramEstimate = int64(384)
	// snapshotHistogramBucketEstimate covers one generated dto.Bucket value,
	// its CumulativeCount/UpperBound pointees, and allocation padding.
	snapshotHistogramBucketEstimate = int64(128)
	// Each normalized bucket also occupies one pointer in the Bucket slice backing.
	snapshotHistogramBucketPointerEstimate = int64(8)
	snapshotLegacyTimestampEstimate        = int64(8)
)

func newSnapshotBuilder(config snapshotBuildConfig) (*snapshotBuilder, error) {
	if len(config.commonLabels) > math.MaxUint16 {
		return nil, ErrSnapshotLimit
	}
	if config.maxLabels > 0 && len(config.commonLabels) > config.maxLabels {
		return nil, ErrSnapshotLimit
	}
	estimate := snapshotBaseEstimate
	commonLabelBytes := int64(0)
	overLimit := config.maxBytes > 0 && estimate > config.maxBytes
	for _, label := range config.commonLabels {
		if !validPrometheusName(label.Name, false) {
			return nil, fmt.Errorf("%w: invalid common label name %q", ErrInvalidLabels, label.Name)
		}
		if !utf8.ValidString(label.Value) {
			return nil, fmt.Errorf("%w: common label %q has an invalid UTF-8 value", ErrInvalidLabels, label.Name)
		}
		dataBytes, ok := addEstimate(int64(len(label.Name)), int64(len(label.Value)))
		if !ok {
			overLimit = true
			continue
		}
		commonLabelBytes, ok = addEstimate(commonLabelBytes, dataBytes)
		if !ok {
			overLimit = true
			continue
		}
		labelBytes, ok := addEstimate(snapshotLabelEstimate, dataBytes)
		if !ok {
			overLimit = true
			continue
		}
		estimate, ok = addEstimate(estimate, labelBytes)
		if !ok {
			overLimit = true
			continue
		}
		if config.maxLabelBytes > 0 && commonLabelBytes > int64(config.maxLabelBytes) ||
			config.maxBytes > 0 && estimate > config.maxBytes {
			overLimit = true
		}
	}
	if overLimit {
		return nil, ErrSnapshotLimit
	}
	commonSliceBytes, ok := plannedAllocationBytes(len(config.commonLabels), int64(unsafe.Sizeof(snapshotLabel{})))
	if !ok {
		return nil, ErrSnapshotLimit
	}
	commonIndexBytes, ok := plannedAllocationBytes(len(config.commonLabels), snapshotFamilyIndexCapacityEstimate)
	if !ok {
		return nil, ErrSnapshotLimit
	}
	commonIndexBytes, ok = multiplyEstimate(commonIndexBytes, 2)
	if !ok {
		return nil, ErrSnapshotLimit
	}
	ownedConfigBytes, ok := addEstimate(int64(len(config.namespace)), int64(len(config.subsystem)))
	if !ok {
		return nil, ErrSnapshotLimit
	}
	newBackingBytes, ok := addEstimate(commonSliceBytes, commonIndexBytes)
	if !ok {
		return nil, ErrSnapshotLimit
	}
	newBackingBytes, ok = addEstimate(newBackingBytes, ownedConfigBytes)
	if !ok {
		return nil, ErrSnapshotLimit
	}
	constructionPeak, ok := addEstimate(estimate, snapshotBaseEstimate)
	if !ok {
		return nil, ErrSnapshotLimit
	}
	constructionPeak, ok = addEstimate(constructionPeak, newBackingBytes)
	if !ok || config.maxBytes > 0 && constructionPeak > config.maxBytes {
		return nil, ErrSnapshotLimit
	}

	seenCommonNames := make(map[string]struct{}, len(config.commonLabels))
	for _, label := range config.commonLabels {
		if _, exists := seenCommonNames[label.Name]; exists {
			return nil, fmt.Errorf("%w: duplicate common label %q", ErrLabelConflict, label.Name)
		}
		seenCommonNames[label.Name] = struct{}{}
	}

	common := make([]snapshotLabel, len(config.commonLabels))
	commonNames := make(map[string]struct{}, len(config.commonLabels))
	for i, label := range config.commonLabels {
		common[i] = snapshotLabel{Name: label.Name, Value: label.Value}
		commonNames[common[i].Name] = struct{}{}
	}
	sortSnapshotLabels(common)

	familyPrefixLen := len(config.namespace) + len(config.subsystem) + 2
	if config.unqualifiedNames {
		familyPrefixLen = 0
	}
	builder := &snapshotBuilder{
		capturedAt:         config.capturedAt,
		namespace:          strings.Clone(config.namespace),
		subsystem:          strings.Clone(config.subsystem),
		commonLabels:       common,
		commonNames:        commonNames,
		commonLabelBytes:   commonLabelBytes,
		familyIDs:          make(map[snapshotFamilyIndexKey]uint32),
		canonicalFamilyIDs: make(map[string]uint32),
		familyPrefixLen:    familyPrefixLen,
		series:             make(map[uint64]seriesRef),
		ownedVariableBytes: ownedConfigBytes,
		estimatedBytes:     estimate,
		maxSeries:          config.maxSeries,
		maxBytes:           config.maxBytes,
		maxLabels:          config.maxLabels,
		maxLabelBytes:      config.maxLabelBytes,
		legacyRemoteWrite:  config.legacyRemoteWrite,
		unqualifiedNames:   config.unqualifiedNames,
	}
	return builder, nil
}

func (b *snapshotBuilder) internSourceLabelSet(labels []SnapshotLabel) (sourceLabelSetID, error) {
	return b.internSourceLabelSetWithOwnership(labels, false)
}

func (b *snapshotBuilder) internOwnedSourceLabelSet(labels []SnapshotLabel) (sourceLabelSetID, error) {
	return b.internSourceLabelSetWithOwnership(labels, true)
}

func (b *snapshotBuilder) internSourceLabelSetWithOwnership(labels []SnapshotLabel, ownLabelBytes bool) (sourceLabelSetID, error) {
	if b.finished {
		return 0, ErrSnapshotFinished
	}
	if len(labels) == 0 {
		return 0, nil
	}
	if len(labels) > math.MaxUint16 || uint64(len(b.sourceLabelSets)) >= math.MaxUint32 ||
		uint64(len(b.sourceLabels))+uint64(len(labels)) > math.MaxUint32 {
		return 0, ErrSnapshotLimit
	}

	labelDataBytes := int64(0)
	labelLogicalBytes := int64(0)
	for _, label := range labels {
		if err := b.validateSourceLabel(label.Name, label.Value); err != nil {
			return 0, err
		}
		dataBytes, ok := addEstimate(int64(len(label.Name)), int64(len(label.Value)))
		if !ok {
			return 0, ErrSnapshotLimit
		}
		labelDataBytes, ok = addEstimate(labelDataBytes, dataBytes)
		if !ok {
			return 0, ErrSnapshotLimit
		}
		labelLogicalBytes, ok = addEstimate(labelLogicalBytes, snapshotLabelEstimate+dataBytes)
		if !ok {
			return 0, ErrSnapshotLimit
		}
	}
	if err := b.validateLabelLimits(len(labels), labelDataBytes); err != nil {
		return 0, err
	}

	var inlineLabels [16]snapshotLabel
	var prepared []snapshotLabel
	scratchBytes := int64(0)
	if len(labels) <= len(inlineLabels) {
		prepared = inlineLabels[:len(labels)]
	} else {
		var ok bool
		scratchBytes, ok = plannedAllocationBytes(len(labels), int64(unsafe.Sizeof(snapshotLabel{})))
		if !ok || b.checkConstructionPeak(0, scratchBytes) != nil {
			return 0, ErrSnapshotLimit
		}
		prepared = make([]snapshotLabel, len(labels))
	}
	copy(prepared, labels)
	sortSnapshotLabels(prepared)
	if duplicate, ok := duplicateSnapshotLabelName(prepared); ok {
		return 0, fmt.Errorf("%w: duplicate source label %q", ErrLabelConflict, duplicate)
	}

	hash := hashSnapshotLabelSet(prepared)
	if b.hashSourceLabelSet != nil {
		hash = b.hashSourceLabelSet(prepared)
	}
	for _, existingID := range b.sourceLabelSetIDs[hash] {
		existing, err := b.sourceLabelsForSet(existingID)
		if err != nil {
			return 0, err
		}
		if snapshotLabelsEqual(existing, prepared) {
			return existingID, nil
		}
	}

	charge, ok := addEstimate(snapshotSourceLabelSetEstimate, labelLogicalBytes)
	if !ok || b.checkEstimate(charge) != nil {
		return 0, ErrSnapshotLimit
	}
	setCapacity, ok := amortizedCapacity(cap(b.sourceLabelSets), len(b.sourceLabelSets)+1)
	if !ok {
		return 0, ErrSnapshotLimit
	}
	labelCapacity, ok := amortizedCapacity(cap(b.sourceLabels), len(b.sourceLabels)+len(prepared))
	if !ok {
		return 0, ErrSnapshotLimit
	}
	ids := b.sourceLabelSetIDs[hash]
	idCapacity, ok := amortizedCapacity(cap(ids), len(ids)+1)
	if !ok {
		return 0, ErrSnapshotLimit
	}
	indexCapacity := b.sourceLabelSetIndexCapacity
	if _, exists := b.sourceLabelSetIDs[hash]; !exists {
		indexCapacity, ok = amortizedCapacity(indexCapacity, len(b.sourceLabelSetIDs)+1)
		if !ok {
			return 0, ErrSnapshotLimit
		}
	}
	newBackingBytes := int64(0)
	for _, item := range []struct {
		changed bool
		count   int
		size    int64
	}{
		{setCapacity != cap(b.sourceLabelSets), setCapacity, int64(unsafe.Sizeof(snapshotLabelSet{}))},
		{labelCapacity != cap(b.sourceLabels), labelCapacity, int64(unsafe.Sizeof(snapshotLabel{}))},
		{indexCapacity != b.sourceLabelSetIndexCapacity, indexCapacity, snapshotSeriesIndexCapacityEstimate},
		{idCapacity != cap(ids), idCapacity, snapshotSourceLabelSetIDEstimate},
	} {
		if !item.changed {
			continue
		}
		added, ok := plannedAllocationBytes(item.count, item.size)
		if !ok {
			return 0, ErrSnapshotLimit
		}
		newBackingBytes, ok = addEstimate(newBackingBytes, added)
		if !ok {
			return 0, ErrSnapshotLimit
		}
	}
	peakBytes, ok := addEstimate(newBackingBytes, scratchBytes)
	if ok && ownLabelBytes {
		peakBytes, ok = addEstimate(peakBytes, labelDataBytes)
	}
	if !ok || b.checkConstructionPeak(charge, peakBytes) != nil {
		return 0, ErrSnapshotLimit
	}

	if setCapacity != cap(b.sourceLabelSets) {
		reserved := make([]snapshotLabelSet, len(b.sourceLabelSets), setCapacity)
		copy(reserved, b.sourceLabelSets)
		b.sourceLabelSets = reserved
	}
	if labelCapacity != cap(b.sourceLabels) {
		reserved := make([]snapshotLabel, len(b.sourceLabels), labelCapacity)
		copy(reserved, b.sourceLabels)
		b.sourceLabels = reserved
	}
	if indexCapacity != b.sourceLabelSetIndexCapacity {
		reserved := make(map[uint64][]sourceLabelSetID, indexCapacity)
		for existingHash, existingIDs := range b.sourceLabelSetIDs {
			reserved[existingHash] = existingIDs
		}
		b.sourceLabelSetIDs = reserved
		b.sourceLabelSetIndexCapacity = indexCapacity
	}
	if idCapacity != cap(ids) {
		reserved := make([]sourceLabelSetID, len(ids), idCapacity)
		copy(reserved, ids)
		b.sourceLabelSetIDCapacity += idCapacity - cap(ids)
		ids = reserved
	}

	labelStart := len(b.sourceLabels)
	if ownLabelBytes {
		for i := range prepared {
			prepared[i].Name = strings.Clone(prepared[i].Name)
			prepared[i].Value = strings.Clone(prepared[i].Value)
		}
	}
	b.sourceLabels = append(b.sourceLabels, prepared...)
	b.sourceLabelSets = append(b.sourceLabelSets, snapshotLabelSet{LabelStart: uint32(labelStart), LabelCount: uint16(len(prepared))})
	id := sourceLabelSetID(len(b.sourceLabelSets))
	b.sourceLabelSetIDs[hash] = append(ids, id)
	b.estimatedBytes += charge
	if ownLabelBytes {
		b.ownedVariableBytes += labelDataBytes
	}
	return id, nil
}

func (b *snapshotBuilder) validateSourceLabel(name, value string) error {
	if !validPrometheusName(name, false) {
		return fmt.Errorf("%w: invalid source label name %q", ErrInvalidLabels, name)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: source label %q has an invalid UTF-8 value", ErrInvalidLabels, name)
	}
	if name == "__name__" || name == "le" || name == "quantile" {
		return fmt.Errorf("%w: source label %q is reserved", ErrLabelConflict, name)
	}
	if _, exists := b.commonNames[name]; exists {
		return fmt.Errorf("%w: source label %q conflicts with common label", ErrLabelConflict, name)
	}
	return nil
}

func (b *snapshotBuilder) sourceLabelsForSet(id sourceLabelSetID) ([]snapshotLabel, error) {
	if id == 0 {
		return nil, nil
	}
	index := uint64(id - 1)
	if index >= uint64(len(b.sourceLabelSets)) {
		return nil, fmt.Errorf("%w: source label set ID %d out of range", ErrInvalidLabels, id)
	}
	set := b.sourceLabelSets[index]
	start := uint64(set.LabelStart)
	end := start + uint64(set.LabelCount)
	if end < start || end > uint64(len(b.sourceLabels)) {
		return nil, fmt.Errorf("%w: source label set ID %d has invalid range", ErrInvalidLabels, id)
	}
	return b.sourceLabels[start:end], nil
}

func (b *snapshotBuilder) reserveSnapshotCapacity(hint snapshotCapacityHint) error {
	return b.reserveSnapshotCapacityWithSourceLabelSet(0, hint)
}

func (b *snapshotBuilder) reserveSnapshotCapacityWithSourceLabelSet(sourceID sourceLabelSetID, hint snapshotCapacityHint) error {
	if b.finished {
		return ErrSnapshotFinished
	}
	sourceLabels, err := b.sourceLabelsForSet(sourceID)
	if err != nil {
		return err
	}
	minimum, err := b.validateCapacityHintWithSourceLabels(hint, sourceLabels)
	if err != nil || hint.sampleCount == 0 {
		return err
	}
	return b.ensureSnapshotCapacity(hint, minimum, false, 0, collisionCapacityPlan{})
}

func (b *snapshotBuilder) validateCapacityHint(hint snapshotCapacityHint) (int64, error) {
	return b.validateCapacityHintWithSourceLabels(hint, nil)
}

func (b *snapshotBuilder) validateCapacityHintWithSourceLabels(hint snapshotCapacityHint, sourceLabels []snapshotLabel) (int64, error) {
	if hint.sampleCount < 0 || hint.familyCount < 0 || hint.familyCount > hint.sampleCount ||
		hint.labelCount < 0 || hint.labelDataBytes < 0 ||
		hint.maxSampleLabels < 0 || hint.maxSampleLabelBytes < 0 ||
		hint.maxSampleLabels > hint.labelCount || hint.maxSampleLabelBytes > hint.labelDataBytes {
		return 0, ErrSnapshotLimit
	}
	if hint.sampleCount == 0 {
		if hint.familyCount != 0 || hint.labelCount != 0 || hint.labelDataBytes != 0 || hint.maxSampleLabels != 0 || hint.maxSampleLabelBytes != 0 {
			return 0, ErrSnapshotLimit
		}
		return 0, nil
	}
	if err := b.checkSeriesLimit(hint.sampleCount); err != nil {
		return 0, err
	}
	maxTotalLabels, ok := multiplyEstimate(int64(hint.sampleCount), int64(hint.maxSampleLabels))
	if !ok || int64(hint.labelCount) > maxTotalLabels {
		return 0, ErrSnapshotLimit
	}
	maxTotalLabelBytes, ok := multiplyEstimate(int64(hint.sampleCount), hint.maxSampleLabelBytes)
	if !ok || hint.labelDataBytes > maxTotalLabelBytes {
		return 0, ErrSnapshotLimit
	}
	if hint.sampleCount > math.MaxInt-len(b.samples) || hint.familyCount > math.MaxInt-len(b.families) ||
		hint.labelCount > math.MaxInt-len(b.labels) ||
		uint64(len(b.samples))+uint64(hint.sampleCount) > math.MaxUint32 ||
		uint64(len(b.families))+uint64(hint.familyCount) > math.MaxUint32 ||
		uint64(len(b.labels))+uint64(hint.labelCount) > math.MaxUint32 {
		return 0, ErrSnapshotLimit
	}
	totalSampleLabels := uint64(len(b.commonLabels)) + uint64(len(sourceLabels)) + uint64(hint.maxSampleLabels)
	if totalSampleLabels > math.MaxUint16 || b.maxLabels > 0 && totalSampleLabels > uint64(b.maxLabels) {
		return 0, ErrSnapshotLimit
	}
	sourceLabelBytes, err := snapshotLabelDataBytes(sourceLabels)
	if err != nil {
		return 0, err
	}
	totalSampleLabelBytes, ok := addEstimate(b.commonLabelBytes, sourceLabelBytes)
	if !ok {
		return 0, ErrSnapshotLimit
	}
	totalSampleLabelBytes, ok = addEstimate(totalSampleLabelBytes, hint.maxSampleLabelBytes)
	if !ok || b.maxLabelBytes > 0 && totalSampleLabelBytes > int64(b.maxLabelBytes) {
		return 0, ErrSnapshotLimit
	}
	sampleBytes, ok := multiplyEstimate(int64(hint.sampleCount), snapshotSampleEstimate)
	if !ok {
		return 0, ErrSnapshotLimit
	}
	if b.legacyRemoteWrite {
		timestampBytes, ok := multiplyEstimate(int64(hint.sampleCount), snapshotLegacyTimestampEstimate)
		if !ok {
			return 0, ErrSnapshotLimit
		}
		sampleBytes, ok = addEstimate(sampleBytes, timestampBytes)
		if !ok {
			return 0, ErrSnapshotLimit
		}
	}
	labelBytes, ok := multiplyEstimate(int64(hint.labelCount), snapshotLabelEstimate)
	if !ok {
		return 0, ErrSnapshotLimit
	}
	minimum, ok := addEstimate(sampleBytes, labelBytes)
	if !ok {
		return 0, ErrSnapshotLimit
	}
	minimum, ok = addEstimate(minimum, hint.labelDataBytes)
	if !ok || b.checkEstimate(minimum) != nil {
		return 0, ErrSnapshotLimit
	}
	return minimum, nil
}

type snapshotCapacityPlan struct {
	sampleCapacity               int
	labelCapacity                int
	seriesCapacity               int
	familyCapacity               int
	familyIndexCapacity          int
	canonicalFamilyIndexCapacity int
}

type collisionCapacityPlan struct {
	hash                uint64
	indexCapacity       int
	bucketCapacity      int
	totalBucketCapacity int
	required            bool
}

func (b *snapshotBuilder) ensureSnapshotCapacity(hint snapshotCapacityHint, logicalAdded int64, addFamily bool, extraOwnedBytes int64, collisionPlan collisionCapacityPlan) error {
	plan, err := b.planSnapshotCapacity(hint, addFamily)
	if err != nil {
		return err
	}
	newBackingBytes, err := b.newCapacityBackingBytes(plan)
	if err != nil {
		return err
	}
	collisionBackingBytes, err := b.newCollisionBackingBytes(collisionPlan)
	if err != nil {
		return err
	}
	newBackingBytes, ok := addEstimate(newBackingBytes, collisionBackingBytes)
	if !ok {
		return ErrSnapshotLimit
	}
	newBackingBytes, ok = addEstimate(newBackingBytes, extraOwnedBytes)
	if !ok || b.checkConstructionPeak(logicalAdded, newBackingBytes) != nil {
		return ErrSnapshotLimit
	}

	if plan.sampleCapacity != cap(b.samples) {
		reserved := make([]builderSample, len(b.samples), plan.sampleCapacity)
		copy(reserved, b.samples)
		b.samples = reserved
	}
	if b.legacyRemoteWrite && plan.sampleCapacity != cap(b.legacyTimestamps) {
		reserved := make([]int64, len(b.legacyTimestamps), plan.sampleCapacity)
		copy(reserved, b.legacyTimestamps)
		b.legacyTimestamps = reserved
	}
	if plan.labelCapacity != cap(b.labels) {
		reserved := make([]snapshotLabel, len(b.labels), plan.labelCapacity)
		copy(reserved, b.labels)
		b.labels = reserved
	}
	if plan.familyCapacity != cap(b.families) {
		reserved := make([]builderFamily, len(b.families), plan.familyCapacity)
		copy(reserved, b.families)
		b.families = reserved
	}
	if plan.seriesCapacity != b.seriesCapacity {
		reserved := make(map[uint64]seriesRef, plan.seriesCapacity)
		for hash, ref := range b.series {
			reserved[hash] = ref
		}
		b.series = reserved
		b.seriesCapacity = plan.seriesCapacity
	}
	if plan.familyIndexCapacity != b.familyIndexCapacity {
		reserved := make(map[snapshotFamilyIndexKey]uint32, plan.familyIndexCapacity)
		for name, id := range b.familyIDs {
			reserved[name] = id
		}
		b.familyIDs = reserved
		b.familyIndexCapacity = plan.familyIndexCapacity
	}
	if plan.canonicalFamilyIndexCapacity != b.canonicalFamilyIndexCapacity {
		reserved := make(map[string]uint32, plan.canonicalFamilyIndexCapacity)
		for name, id := range b.canonicalFamilyIDs {
			reserved[name] = id
		}
		b.canonicalFamilyIDs = reserved
		b.canonicalFamilyIndexCapacity = plan.canonicalFamilyIndexCapacity
	}
	b.applyCollisionCapacityPlan(collisionPlan)
	return nil
}

func (b *snapshotBuilder) planSnapshotCapacity(hint snapshotCapacityHint, addFamily bool) (snapshotCapacityPlan, error) {
	plan := snapshotCapacityPlan{
		sampleCapacity:               cap(b.samples),
		labelCapacity:                cap(b.labels),
		seriesCapacity:               b.seriesCapacity,
		familyCapacity:               cap(b.families),
		familyIndexCapacity:          b.familyIndexCapacity,
		canonicalFamilyIndexCapacity: b.canonicalFamilyIndexCapacity,
	}
	var ok bool
	if plan.sampleCapacity, ok = amortizedCapacity(plan.sampleCapacity, len(b.samples)+hint.sampleCount); !ok {
		return snapshotCapacityPlan{}, ErrSnapshotLimit
	}
	if plan.labelCapacity, ok = amortizedCapacity(plan.labelCapacity, len(b.labels)+hint.labelCount); !ok {
		return snapshotCapacityPlan{}, ErrSnapshotLimit
	}
	if plan.seriesCapacity, ok = amortizedCapacity(plan.seriesCapacity, len(b.samples)+hint.sampleCount); !ok {
		return snapshotCapacityPlan{}, ErrSnapshotLimit
	}
	familyCount := hint.familyCount
	if addFamily {
		if familyCount == math.MaxInt {
			return snapshotCapacityPlan{}, ErrSnapshotLimit
		}
		familyCount++
	}
	if familyCount > 0 {
		if familyCount > math.MaxInt-len(b.families) || familyCount > math.MaxInt-len(b.familyIDs) ||
			familyCount > math.MaxInt-len(b.canonicalFamilyIDs) {
			return snapshotCapacityPlan{}, ErrSnapshotLimit
		}
		familyTarget := len(b.families) + familyCount
		familyIndexTarget := len(b.familyIDs) + familyCount
		canonicalFamilyTarget := len(b.canonicalFamilyIDs) + familyCount
		if plan.familyCapacity, ok = amortizedCapacity(plan.familyCapacity, familyTarget); !ok {
			return snapshotCapacityPlan{}, ErrSnapshotLimit
		}
		if plan.familyIndexCapacity, ok = amortizedCapacity(plan.familyIndexCapacity, familyIndexTarget); !ok {
			return snapshotCapacityPlan{}, ErrSnapshotLimit
		}
		if plan.canonicalFamilyIndexCapacity, ok = amortizedCapacity(plan.canonicalFamilyIndexCapacity, canonicalFamilyTarget); !ok {
			return snapshotCapacityPlan{}, ErrSnapshotLimit
		}
	}
	return plan, nil
}

func (b *snapshotBuilder) planCollisionCapacity(hash uint64) (collisionCapacityPlan, error) {
	if _, exists := b.series[hash]; !exists {
		return collisionCapacityPlan{}, nil
	}
	plan := collisionCapacityPlan{
		hash:                hash,
		indexCapacity:       b.collisionIndexCapacity,
		bucketCapacity:      cap(b.collisionSeries[hash]),
		totalBucketCapacity: b.collisionBucketCapacity,
		required:            true,
	}
	var ok bool
	if _, exists := b.collisionSeries[hash]; !exists {
		plan.indexCapacity, ok = amortizedCapacity(plan.indexCapacity, len(b.collisionSeries)+1)
		if !ok {
			return collisionCapacityPlan{}, ErrSnapshotLimit
		}
	}
	oldBucketCapacity := plan.bucketCapacity
	plan.bucketCapacity, ok = amortizedCapacity(plan.bucketCapacity, len(b.collisionSeries[hash])+1)
	if !ok || plan.bucketCapacity < oldBucketCapacity || plan.bucketCapacity-oldBucketCapacity > math.MaxInt-plan.totalBucketCapacity {
		return collisionCapacityPlan{}, ErrSnapshotLimit
	}
	plan.totalBucketCapacity += plan.bucketCapacity - oldBucketCapacity
	return plan, nil
}

func (b *snapshotBuilder) newCollisionBackingBytes(plan collisionCapacityPlan) (int64, error) {
	if !plan.required {
		return 0, nil
	}
	bytes := int64(0)
	if plan.indexCapacity != b.collisionIndexCapacity {
		added, ok := plannedAllocationBytes(plan.indexCapacity, snapshotSeriesIndexCapacityEstimate)
		if !ok {
			return 0, ErrSnapshotLimit
		}
		bytes = added
	}
	if plan.bucketCapacity != cap(b.collisionSeries[plan.hash]) {
		added, ok := plannedAllocationBytes(plan.bucketCapacity, snapshotCollisionRefCapacityEstimate)
		if !ok {
			return 0, ErrSnapshotLimit
		}
		bytes, ok = addEstimate(bytes, added)
		if !ok {
			return 0, ErrSnapshotLimit
		}
	}
	return bytes, nil
}

func (b *snapshotBuilder) applyCollisionCapacityPlan(plan collisionCapacityPlan) {
	if !plan.required {
		return
	}
	if plan.indexCapacity != b.collisionIndexCapacity {
		reserved := make(map[uint64][]seriesRef, plan.indexCapacity)
		for hash, refs := range b.collisionSeries {
			reserved[hash] = refs
		}
		b.collisionSeries = reserved
		b.collisionIndexCapacity = plan.indexCapacity
	}
	refs := b.collisionSeries[plan.hash]
	if plan.bucketCapacity != cap(refs) {
		reserved := make([]seriesRef, len(refs), plan.bucketCapacity)
		copy(reserved, refs)
		b.collisionSeries[plan.hash] = reserved
	}
	b.collisionBucketCapacity = plan.totalBucketCapacity
}

func (b *snapshotBuilder) newCapacityBackingBytes(plan snapshotCapacityPlan) (int64, error) {
	bytes := int64(0)
	if b.legacyRemoteWrite && plan.sampleCapacity != cap(b.legacyTimestamps) {
		added, ok := plannedAllocationBytes(plan.sampleCapacity, snapshotLegacyTimestampEstimate)
		if !ok {
			return 0, ErrSnapshotLimit
		}
		bytes = added
	}
	for _, item := range []struct {
		changed bool
		count   int
		size    int64
	}{
		{plan.sampleCapacity != cap(b.samples), plan.sampleCapacity, int64(unsafe.Sizeof(builderSample{}))},
		{plan.labelCapacity != cap(b.labels), plan.labelCapacity, int64(unsafe.Sizeof(snapshotLabel{}))},
		{plan.familyCapacity != cap(b.families), plan.familyCapacity, int64(unsafe.Sizeof(builderFamily{}))},
		{plan.seriesCapacity != b.seriesCapacity, plan.seriesCapacity, snapshotSeriesIndexCapacityEstimate},
		{plan.familyIndexCapacity != b.familyIndexCapacity, plan.familyIndexCapacity, snapshotFamilyIndexCapacityEstimate},
		{plan.canonicalFamilyIndexCapacity != b.canonicalFamilyIndexCapacity, plan.canonicalFamilyIndexCapacity, snapshotCanonicalFamilyIndexCapacityEstimate},
	} {
		if !item.changed {
			continue
		}
		added, ok := plannedAllocationBytes(item.count, item.size)
		if !ok {
			return 0, ErrSnapshotLimit
		}
		bytes, ok = addEstimate(bytes, added)
		if !ok {
			return 0, ErrSnapshotLimit
		}
	}
	return bytes, nil
}

func (b *snapshotBuilder) currentOwnedBackingBytes() (int64, error) {
	bytes := snapshotBaseEstimate
	for _, item := range []struct {
		count int
		size  int64
	}{
		{cap(b.commonLabels), int64(unsafe.Sizeof(snapshotLabel{}))},
		{len(b.commonLabels), snapshotFamilyIndexCapacityEstimate},
		{cap(b.sourceLabelSets), int64(unsafe.Sizeof(snapshotLabelSet{}))},
		{cap(b.sourceLabels), int64(unsafe.Sizeof(snapshotLabel{}))},
		{b.sourceLabelSetIndexCapacity, snapshotSeriesIndexCapacityEstimate},
		{b.sourceLabelSetIDCapacity, snapshotSourceLabelSetIDEstimate},
		{cap(b.samples), int64(unsafe.Sizeof(builderSample{}))},
		{cap(b.legacyTimestamps), snapshotLegacyTimestampEstimate},
		{cap(b.labels), int64(unsafe.Sizeof(snapshotLabel{}))},
		{cap(b.families), int64(unsafe.Sizeof(builderFamily{}))},
		{b.seriesCapacity, snapshotSeriesIndexCapacityEstimate},
		{b.collisionIndexCapacity, snapshotSeriesIndexCapacityEstimate},
		{b.collisionBucketCapacity, snapshotCollisionRefCapacityEstimate},
		{b.familyIndexCapacity, snapshotFamilyIndexCapacityEstimate},
		{b.canonicalFamilyIndexCapacity, snapshotCanonicalFamilyIndexCapacityEstimate},
	} {
		added, ok := multiplyEstimate(int64(item.count), item.size)
		if !ok {
			return 0, ErrSnapshotLimit
		}
		bytes, ok = addEstimate(bytes, added)
		if !ok {
			return 0, ErrSnapshotLimit
		}
	}
	var ok bool
	bytes, ok = addEstimate(bytes, b.ownedVariableBytes)
	if !ok {
		return 0, ErrSnapshotLimit
	}
	return bytes, nil
}

func (b *snapshotBuilder) checkConstructionPeak(logicalAdded, newBackingBytes int64) error {
	logicalNext, ok := addEstimate(b.estimatedBytes, logicalAdded)
	if !ok {
		return ErrSnapshotLimit
	}
	currentOwned, err := b.currentOwnedBackingBytes()
	if err != nil {
		return err
	}
	peak, ok := addEstimate(logicalNext, currentOwned)
	if !ok {
		return ErrSnapshotLimit
	}
	peak, ok = addEstimate(peak, newBackingBytes)
	if !ok || b.maxBytes > 0 && peak > b.maxBytes {
		return ErrSnapshotLimit
	}
	return nil
}

func amortizedCapacity(current, required int) (int, bool) {
	if current < 0 || required < 0 {
		return 0, false
	}
	if current >= required {
		return current, true
	}
	if current == 0 {
		return required, true
	}
	if current > math.MaxInt/2 {
		return required, true
	}
	doubled := current * 2
	if doubled < required {
		return required, true
	}
	return doubled, true
}

func (b *snapshotBuilder) AppendScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel) error {
	return b.appendScalarWithSourceLabelSet(name, metricType, value, labels, 0)
}

func (b *snapshotBuilder) appendScalarWithSourceLabelSet(name string, metricType MetricType, value float64, labels []SnapshotLabel, sourceID sourceLabelSetID) error {
	return b.appendScalarAtWithSourceLabelSet(name, metricType, value, labels, b.defaultSampleTimestampMillis(), sourceID)
}

func (b *snapshotBuilder) appendScalarAt(name string, metricType MetricType, value float64, labels []SnapshotLabel, timestampMillis int64) error {
	return b.appendScalarAtWithSourceLabelSet(name, metricType, value, labels, timestampMillis, 0)
}

func (b *snapshotBuilder) appendScalarAtWithSourceLabelSet(name string, metricType MetricType, value float64, labels []SnapshotLabel, timestampMillis int64, sourceID sourceLabelSetID) error {
	return b.appendScalarAtWithSourceLabelSetOwnership(name, snapshotFamilyIndexKey{}, metricType, value, labels, timestampMillis, sourceID, false, false)
}

func (b *snapshotBuilder) appendOwnedScalarWithSourceLabelSet(name string, familyKey snapshotFamilyIndexKey, metricType MetricType, value float64, labels []SnapshotLabel, sourceID sourceLabelSetID, ownFamilyName bool) error {
	return b.appendScalarAtWithSourceLabelSetOwnership(name, familyKey, metricType, value, labels, b.defaultSampleTimestampMillis(), sourceID, true, ownFamilyName)
}

func (b *snapshotBuilder) appendScalarAtWithSourceLabelSetOwnership(name string, familyKey snapshotFamilyIndexKey, metricType MetricType, value float64, labels []SnapshotLabel, timestampMillis int64, sourceID sourceLabelSetID, ownLabelBytes, ownFamilyName bool) error {
	if err := b.validateScalarType(metricType); err != nil {
		return err
	}
	if err := b.checkSeriesLimit(1); err != nil {
		return err
	}
	return b.appendWithDTO(name, familyKey, metricType, value, nil, 0, 0, labels, timestampMillis, sourceID, ownLabelBytes, ownLabelBytes, ownFamilyName)
}

func (b *snapshotBuilder) AppendHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel) error {
	return b.appendHistogramWithSourceLabelSet(name, histogram, labels, 0)
}

func (b *snapshotBuilder) appendHistogramWithSourceLabelSet(name string, histogram *dto.Histogram, labels []SnapshotLabel, sourceID sourceLabelSetID) error {
	return b.appendHistogramAtWithSourceLabelSet(name, histogram, labels, b.defaultSampleTimestampMillis(), sourceID)
}

func (b *snapshotBuilder) appendValidatedHistogramWithSourceLabelSet(name string, histogram *dto.Histogram, normalizedBucketCount int, dtoBytes int64, labels []SnapshotLabel, sourceID sourceLabelSetID) error {
	if b.finished {
		return ErrSnapshotFinished
	}
	if err := b.checkSeriesLimit(1); err != nil {
		return err
	}
	return b.appendWithDTO(name, snapshotFamilyIndexKey{}, Histogram, 0, histogram, normalizedBucketCount, dtoBytes, labels, b.defaultSampleTimestampMillis(), sourceID, false, false, false)
}

func (b *snapshotBuilder) appendHistogramAt(name string, histogram *dto.Histogram, labels []SnapshotLabel, timestampMillis int64) error {
	return b.appendHistogramAtWithSourceLabelSet(name, histogram, labels, timestampMillis, 0)
}

func (b *snapshotBuilder) appendHistogramAtWithSourceLabelSet(name string, histogram *dto.Histogram, labels []SnapshotLabel, timestampMillis int64, sourceID sourceLabelSetID) error {
	return b.appendHistogramAtWithSourceLabelSetOwnership(name, snapshotFamilyIndexKey{}, histogram, labels, timestampMillis, sourceID, false, false)
}

func (b *snapshotBuilder) appendOwnedHistogramWithSourceLabelSet(name string, familyKey snapshotFamilyIndexKey, histogram *dto.Histogram, labels []SnapshotLabel, sourceID sourceLabelSetID, ownFamilyName bool) error {
	return b.appendHistogramAtWithSourceLabelSetOwnership(name, familyKey, histogram, labels, b.defaultSampleTimestampMillis(), sourceID, true, ownFamilyName)
}

func (b *snapshotBuilder) appendHistogramAtWithSourceLabelSetOwnership(name string, familyKey snapshotFamilyIndexKey, histogram *dto.Histogram, labels []SnapshotLabel, timestampMillis int64, sourceID sourceLabelSetID, ownLabelBytes, ownFamilyName bool) error {
	if b.finished {
		return ErrSnapshotFinished
	}
	if err := b.checkSeriesLimit(1); err != nil {
		return err
	}
	normalizedBucketCount, dtoBytes, err := validateAndEstimateSnapshotHistogram(histogram)
	if err != nil {
		return err
	}
	return b.appendWithDTO(name, familyKey, Histogram, 0, histogram, normalizedBucketCount, dtoBytes, labels, timestampMillis, sourceID, ownLabelBytes, ownLabelBytes, ownFamilyName)
}

func (b *snapshotBuilder) defaultSampleTimestampMillis() int64 {
	if !b.legacyRemoteWrite {
		return 0
	}
	return b.capturedAt.UnixMilli()
}

func (b *snapshotBuilder) appendScalarPairs(name string, metricType MetricType, value float64, labelPairs []string) error {
	return b.appendScalarPairsWithSourceLabelSet(name, metricType, value, labelPairs, 0)
}

func (b *snapshotBuilder) appendScalarPairsWithSourceLabelSet(name string, metricType MetricType, value float64, labelPairs []string, sourceID sourceLabelSetID) error {
	if b.finished {
		return ErrSnapshotFinished
	}
	if err := b.validateScalarType(metricType); err != nil {
		return err
	}
	if err := b.checkSeriesLimit(1); err != nil {
		return err
	}
	if len(labelPairs)%2 != 0 {
		return fmt.Errorf("%w: labels must be key/value pairs", ErrInvalidLabels)
	}
	sourceLabels, err := b.sourceLabelsForSet(sourceID)
	if err != nil {
		return err
	}
	labelCount := len(labelPairs) / 2
	labelBytes, labelDataBytes := int64(0), int64(0)
	for i := 0; i < len(labelPairs); i += 2 {
		labelName, labelValue := labelPairs[i], labelPairs[i+1]
		if err := b.validateSampleLabel(labelName, labelValue); err != nil {
			return err
		}
		var ok bool
		dataBytes := int64(len(labelName)) + int64(len(labelValue))
		labelDataBytes, ok = addEstimate(labelDataBytes, dataBytes)
		if !ok {
			return ErrSnapshotLimit
		}
		labelBytes, ok = addEstimate(labelBytes, snapshotLabelEstimate+dataBytes)
		if !ok {
			return ErrSnapshotLimit
		}
	}
	for i := 0; i < len(labelPairs); i += 2 {
		if sourceLabelNameExists(sourceLabels, labelPairs[i]) {
			return fmt.Errorf("%w: label %q conflicts with source label", ErrLabelConflict, labelPairs[i])
		}
	}
	if err := b.validateLabelLimitsWithSourceLabels(sourceLabels, labelCount, labelDataBytes); err != nil {
		return err
	}
	family, err := b.prepareFamily(name, metricType)
	if err != nil {
		return err
	}
	charge, err := b.prepareCharge(family, labelCount, labelBytes, 0)
	if err != nil {
		return err
	}
	hint := snapshotCapacityHint{
		sampleCount:         1,
		labelCount:          labelCount,
		labelDataBytes:      labelDataBytes,
		maxSampleLabels:     labelCount,
		maxSampleLabelBytes: labelDataBytes,
	}
	if _, err := b.validateCapacityHintWithSourceLabels(hint, sourceLabels); err != nil {
		return err
	}
	ownedBytes := int64(0)
	if family.isNew {
		ownedBytes = int64(len(family.name))
	}
	var inlineLabels [16]snapshotLabel
	var prepared []snapshotLabel
	scratchBytes := int64(0)
	if labelCount <= len(inlineLabels) {
		prepared = inlineLabels[:labelCount]
	} else {
		var ok bool
		scratchBytes, ok = plannedAllocationBytes(labelCount, int64(unsafe.Sizeof(snapshotLabel{})))
		if !ok || b.checkConstructionPeak(charge, scratchBytes) != nil {
			return ErrSnapshotLimit
		}
		prepared = make([]snapshotLabel, labelCount)
	}
	for i := 0; i < len(labelPairs); i += 2 {
		prepared[i/2] = snapshotLabel{Name: labelPairs[i], Value: labelPairs[i+1]}
	}
	sortSnapshotLabels(prepared)
	if duplicate, ok := duplicateSnapshotLabelName(prepared); ok {
		return fmt.Errorf("%w: duplicate label %q", ErrLabelConflict, duplicate)
	}
	if conflict, ok := conflictingSnapshotLabelName(sourceLabels, prepared); ok {
		return fmt.Errorf("%w: label %q conflicts with source label", ErrLabelConflict, conflict)
	}
	hash := b.hashPreparedSeries(family.name, sourceID, sourceLabels, prepared)
	if b.isDuplicate(hash, family.id, sourceID, sourceLabels, prepared) {
		return fmt.Errorf("%w: %q", ErrDuplicateSeries, family.name)
	}
	collisionPlan, err := b.planCollisionCapacity(hash)
	if err != nil {
		return err
	}
	peakOwnedBytes, ok := addEstimate(ownedBytes, scratchBytes)
	if !ok || b.ensureSnapshotCapacity(hint, charge, family.isNew, peakOwnedBytes, collisionPlan) != nil {
		return ErrSnapshotLimit
	}
	labelStart := len(b.labels)
	b.labels = append(b.labels, prepared...)
	b.commitAppend(family, value, nil, charge, ownedBytes, uint32(labelStart), uint16(len(prepared)), sourceID, hash, b.defaultSampleTimestampMillis())
	return nil
}

func (b *snapshotBuilder) checkSeriesLimit(added int) error {
	if added < 0 || added > math.MaxInt-len(b.samples) ||
		b.maxSeries > 0 && added > b.maxSeries-len(b.samples) {
		return ErrSnapshotLimit
	}
	return nil
}

func (b *snapshotBuilder) validateScalarType(metricType MetricType) error {
	if b.finished {
		return ErrSnapshotFinished
	}
	switch metricType {
	case Counter, Gauge:
		return nil
	case Summary:
		return ErrUnsupportedSummary
	case Histogram:
		return ErrMalformedHistogram
	default:
		return fmt.Errorf("%w: unsupported metric type %d", ErrMetricTypeConflict, metricType)
	}
}

func (b *snapshotBuilder) appendWithDTO(name string, familyKey snapshotFamilyIndexKey, metricType MetricType, value float64, histogram *dto.Histogram, normalizedBucketCount int, dtoBytes int64, labels []SnapshotLabel, timestampMillis int64, sourceID sourceLabelSetID, ownLabelBytes, ownedFamilyLookup, ownFamilyName bool) error {
	if b.finished {
		return ErrSnapshotFinished
	}
	sourceLabels, err := b.sourceLabelsForSet(sourceID)
	if err != nil {
		return err
	}
	labelBytes, labelDataBytes := int64(0), int64(0)
	for _, label := range labels {
		if err := b.validateSampleLabel(label.Name, label.Value); err != nil {
			return err
		}
		var ok bool
		dataBytes := int64(len(label.Name)) + int64(len(label.Value))
		labelDataBytes, ok = addEstimate(labelDataBytes, dataBytes)
		if !ok {
			return ErrSnapshotLimit
		}
		labelBytes, ok = addEstimate(labelBytes, snapshotLabelEstimate+dataBytes)
		if !ok {
			return ErrSnapshotLimit
		}
	}
	for _, label := range labels {
		if sourceLabelNameExists(sourceLabels, label.Name) {
			return fmt.Errorf("%w: label %q conflicts with source label", ErrLabelConflict, label.Name)
		}
	}
	if err := b.validateLabelLimitsWithSourceLabels(sourceLabels, len(labels), labelDataBytes); err != nil {
		return err
	}
	var family preparedFamily
	if ownedFamilyLookup {
		family, err = b.prepareOwnedFamily(name, familyKey, metricType)
	} else {
		family, err = b.prepareFamily(name, metricType)
	}
	if err != nil {
		return err
	}
	charge, err := b.prepareCharge(family, len(labels), labelBytes, dtoBytes)
	if err != nil {
		return err
	}
	hint := snapshotCapacityHint{
		sampleCount:         1,
		labelCount:          len(labels),
		labelDataBytes:      labelDataBytes,
		maxSampleLabels:     len(labels),
		maxSampleLabelBytes: labelDataBytes,
	}
	if _, err := b.validateCapacityHintWithSourceLabels(hint, sourceLabels); err != nil {
		return err
	}
	ownedBytes := dtoBytes
	if ownLabelBytes {
		var ok bool
		ownedBytes, ok = addEstimate(ownedBytes, labelDataBytes)
		if !ok {
			return ErrSnapshotLimit
		}
	}
	if family.isNew && !ownFamilyName {
		ownedBytes, _ = addEstimate(ownedBytes, int64(len(family.name)))
	}
	var inlineLabels [16]snapshotLabel
	var prepared []snapshotLabel
	scratchBytes := int64(0)
	if len(labels) <= len(inlineLabels) {
		prepared = inlineLabels[:len(labels)]
	} else {
		var ok bool
		scratchBytes, ok = plannedAllocationBytes(len(labels), int64(unsafe.Sizeof(snapshotLabel{})))
		if !ok || b.checkConstructionPeak(charge, scratchBytes) != nil {
			return ErrSnapshotLimit
		}
		prepared = make([]snapshotLabel, len(labels))
	}
	copy(prepared, labels)
	sortSnapshotLabels(prepared)
	if duplicate, ok := duplicateSnapshotLabelName(prepared); ok {
		return fmt.Errorf("%w: duplicate label %q", ErrLabelConflict, duplicate)
	}
	if conflict, ok := conflictingSnapshotLabelName(sourceLabels, prepared); ok {
		return fmt.Errorf("%w: label %q conflicts with source label", ErrLabelConflict, conflict)
	}
	hash := b.hashPreparedSeries(family.name, sourceID, sourceLabels, prepared)
	if b.isDuplicate(hash, family.id, sourceID, sourceLabels, prepared) {
		return fmt.Errorf("%w: %q", ErrDuplicateSeries, family.name)
	}
	collisionPlan, err := b.planCollisionCapacity(hash)
	if err != nil {
		return err
	}
	peakOwnedBytes, ok := addEstimate(ownedBytes, scratchBytes)
	if !ok || b.ensureSnapshotCapacity(hint, charge, family.isNew, peakOwnedBytes, collisionPlan) != nil {
		return ErrSnapshotLimit
	}
	if ownLabelBytes {
		for i := range prepared {
			prepared[i].Name = strings.Clone(prepared[i].Name)
			prepared[i].Value = strings.Clone(prepared[i].Value)
		}
	}
	labelStart := len(b.labels)
	b.labels = append(b.labels, prepared...)

	if histogram != nil {
		histogram = copySnapshotHistogram(histogram, normalizedBucketCount)
	}
	b.commitAppend(family, value, histogram, charge, ownedBytes, uint32(labelStart), uint16(len(prepared)), sourceID, hash, timestampMillis)
	return nil
}

func (b *snapshotBuilder) prepareFamily(name string, metricType MetricType) (preparedFamily, error) {
	if err := validateMetricName(name); err != nil {
		return preparedFamily{}, err
	}
	indexKey := b.localFamilyIndexKey(name)
	if familyID, exists := b.familyIDs[indexKey]; exists {
		family := b.families[familyID]
		if family.metricType != metricType {
			return preparedFamily{}, fmt.Errorf("%w: %q is %d and %d", ErrMetricTypeConflict, family.name, family.metricType, metricType)
		}
		return preparedFamily{id: familyID, name: family.name, metricType: family.metricType}, nil
	}
	familyName := name
	familyNameBytes := int64(len(name))
	qualifiedName := !b.unqualifiedNames
	if qualifiedName {
		var ok bool
		familyNameBytes, ok = addEstimate(int64(len(b.namespace)), int64(len(b.subsystem)))
		if !ok {
			return preparedFamily{}, ErrSnapshotLimit
		}
		familyNameBytes, ok = addEstimate(familyNameBytes, int64(len(name)))
		if !ok {
			return preparedFamily{}, ErrSnapshotLimit
		}
		familyNameBytes, ok = addEstimate(familyNameBytes, 2)
		if !ok {
			return preparedFamily{}, ErrSnapshotLimit
		}
	}
	if familyNameBytes > int64(math.MaxInt) {
		return preparedFamily{}, ErrSnapshotLimit
	}
	if _, ok := plannedAllocationBytes(int(familyNameBytes), 1); !ok {
		return preparedFamily{}, ErrSnapshotLimit
	}
	if b.checkConstructionPeak(0, familyNameBytes) != nil {
		return preparedFamily{}, ErrSnapshotLimit
	}
	if qualifiedName {
		familyName = fullyQualifiedMetricName(b.namespace, b.subsystem, name)
	} else {
		familyName = strings.Clone(name)
	}
	if err := validateMetricName(familyName); err != nil {
		return preparedFamily{}, err
	}
	if family, exists, err := b.lookupCanonicalFamily(familyName, metricType); exists || err != nil {
		return family, err
	}
	if err := b.validateHistogramFamilySchema(familyName, metricType, false); err != nil {
		return preparedFamily{}, err
	}
	if uint64(len(b.families)) == uint64(math.MaxUint32) {
		return preparedFamily{}, ErrSnapshotLimit
	}
	familyLogicalBytes, ok := addEstimate(snapshotFamilyEstimate, familyNameBytes)
	if !ok || b.checkConstructionPeak(familyLogicalBytes, familyNameBytes) != nil {
		return preparedFamily{}, ErrSnapshotLimit
	}
	indexKey = snapshotFamilyIndexKey{name: familyName}
	if qualifiedName {
		indexKey = snapshotFamilyIndexKeyFromQualifiedName(familyName, len(b.namespace), len(b.subsystem))
	}
	return preparedFamily{
		id: uint32(len(b.families)), name: familyName, indexKey: indexKey, metricType: metricType, isNew: true,
	}, nil
}

func (b *snapshotBuilder) prepareOwnedFamily(name string, indexKey snapshotFamilyIndexKey, metricType MetricType) (preparedFamily, error) {
	if err := validateMetricName(name); err != nil {
		return preparedFamily{}, err
	}
	if !snapshotFamilyIndexKeyMatchesQualifiedName(indexKey, name) {
		return preparedFamily{}, ErrSnapshotLimit
	}
	if familyID, exists := b.familyIDs[indexKey]; exists {
		family := b.families[familyID]
		if family.metricType != metricType {
			return preparedFamily{}, fmt.Errorf("%w: %q is %d and %d", ErrMetricTypeConflict, family.name, family.metricType, metricType)
		}
		return preparedFamily{id: familyID, name: family.name, metricType: family.metricType}, nil
	}
	if family, exists, err := b.lookupCanonicalFamily(name, metricType); exists || err != nil {
		return family, err
	}
	if err := b.validateHistogramFamilySchema(name, metricType, true); err != nil {
		return preparedFamily{}, err
	}
	if uint64(len(b.families)) == uint64(math.MaxUint32) {
		return preparedFamily{}, ErrSnapshotLimit
	}
	familyNameBytes := int64(len(name))
	if familyNameBytes > int64(math.MaxInt) {
		return preparedFamily{}, ErrSnapshotLimit
	}
	if _, ok := plannedAllocationBytes(int(familyNameBytes), 1); !ok {
		return preparedFamily{}, ErrSnapshotLimit
	}
	familyLogicalBytes, ok := addEstimate(snapshotFamilyEstimate, familyNameBytes)
	if !ok || b.checkConstructionPeak(familyLogicalBytes, 0) != nil {
		return preparedFamily{}, ErrSnapshotLimit
	}
	ownedIndexKey := snapshotFamilyIndexKeyFromQualifiedName(name, len(indexKey.namespace), len(indexKey.subsystem))
	return preparedFamily{id: uint32(len(b.families)), name: name, indexKey: ownedIndexKey, metricType: metricType, isNew: true}, nil
}

func (b *snapshotBuilder) lookupCanonicalFamily(name string, metricType MetricType) (preparedFamily, bool, error) {
	familyID, exists := b.canonicalFamilyIDs[name]
	if !exists {
		return preparedFamily{}, false, nil
	}
	family := b.families[familyID]
	if family.metricType != metricType {
		return preparedFamily{}, true, fmt.Errorf("%w: %q is %d and %d", ErrMetricTypeConflict, family.name, family.metricType, metricType)
	}
	return preparedFamily{id: familyID, name: family.name, metricType: family.metricType}, true, nil
}

func (b *snapshotBuilder) localFamilyIndexKey(name string) snapshotFamilyIndexKey {
	if b.unqualifiedNames {
		return snapshotFamilyIndexKey{name: name}
	}
	return snapshotFamilyIndexKey{namespace: b.namespace, subsystem: b.subsystem, name: name}
}

func snapshotFamilyIndexKeyFromQualifiedName(name string, namespaceLength, subsystemLength int) snapshotFamilyIndexKey {
	subsystemStart := namespaceLength + 1
	rawNameStart := subsystemStart + subsystemLength + 1
	return snapshotFamilyIndexKey{
		namespace: name[:namespaceLength],
		subsystem: name[subsystemStart : subsystemStart+subsystemLength],
		name:      name[rawNameStart:],
	}
}

func snapshotFamilyIndexKeyMatchesQualifiedName(key snapshotFamilyIndexKey, name string) bool {
	expectedLength := len(key.namespace) + len(key.subsystem) + len(key.name) + 2
	if len(name) != expectedLength {
		return false
	}
	subsystemStart := len(key.namespace) + 1
	rawNameStart := subsystemStart + len(key.subsystem) + 1
	return name[:len(key.namespace)] == key.namespace && name[len(key.namespace)] == '_' &&
		name[subsystemStart:subsystemStart+len(key.subsystem)] == key.subsystem && name[rawNameStart-1] == '_' &&
		name[rawNameStart:] == key.name
}

func (b *snapshotBuilder) validateHistogramFamilySchema(name string, metricType MetricType, preflightDerivedScratch bool) error {
	for _, suffix := range [...]string{"_bucket", "_sum", "_count"} {
		if metricType == Histogram {
			if preflightDerivedScratch {
				derivedBytes, ok := addEstimate(int64(len(name)), int64(len(suffix)))
				if !ok || derivedBytes > int64(math.MaxInt) {
					return ErrSnapshotLimit
				}
				if _, ok := plannedAllocationBytes(int(derivedBytes), 1); !ok || b.checkConstructionPeak(0, derivedBytes) != nil {
					return ErrSnapshotLimit
				}
			}
			derived := name + suffix
			if _, exists := b.canonicalFamilyIDs[derived]; exists {
				return fmt.Errorf("%w: histogram family %q expands to explicit family %q", ErrMetricTypeConflict, name, derived)
			}
		}
		if strings.HasSuffix(name, suffix) {
			base := strings.TrimSuffix(name, suffix)
			if familyID, exists := b.canonicalFamilyIDs[base]; exists && b.families[familyID].metricType == Histogram {
				return fmt.Errorf("%w: explicit family %q conflicts with histogram family %q", ErrMetricTypeConflict, name, base)
			}
		}
	}
	return nil
}

func (b *snapshotBuilder) prepareCharge(family preparedFamily, labelCount int, labelBytes, dtoBytes int64) (int64, error) {
	if uint64(len(b.labels))+uint64(labelCount) > uint64(math.MaxUint32) || uint64(len(b.samples)) == uint64(math.MaxUint32) {
		return 0, ErrSnapshotLimit
	}
	charge, ok := addEstimate(snapshotSampleEstimate, dtoBytes)
	if !ok {
		return 0, ErrSnapshotLimit
	}
	if b.legacyRemoteWrite {
		charge, ok = addEstimate(charge, snapshotLegacyTimestampEstimate)
		if !ok {
			return 0, ErrSnapshotLimit
		}
	}
	charge, ok = addEstimate(charge, labelBytes)
	if !ok {
		return 0, ErrSnapshotLimit
	}
	if family.isNew {
		charge, ok = addEstimate(charge, snapshotFamilyEstimate+int64(len(family.name)))
		if !ok {
			return 0, ErrSnapshotLimit
		}
	}
	if err := b.checkEstimate(charge); err != nil {
		return 0, err
	}
	return charge, nil
}

func (b *snapshotBuilder) commitAppend(family preparedFamily, value float64, histogram *dto.Histogram, charge, ownedBytes int64, labelStart uint32, labelCount uint16, sourceID sourceLabelSetID, hash uint64, timestampMillis int64) {
	if family.isNew {
		b.families = append(b.families, builderFamily{name: family.name, metricType: family.metricType})
		b.familyIDs[family.indexKey] = family.id
		b.canonicalFamilyIDs[family.name] = family.id
	}
	ref := seriesRef{familyID: family.id, labelStart: labelStart, labelCount: labelCount, sourceLabelSetID: sourceID}
	b.addSeries(hash, ref)
	b.samples = append(b.samples, builderSample{
		familyID:         family.id,
		SourceLabelSetID: sourceID,
		Value:            value,
		LabelStart:       labelStart,
		LabelCount:       labelCount,
		Histogram:        histogram,
	})
	if b.legacyRemoteWrite {
		b.legacyTimestamps = append(b.legacyTimestamps, timestampMillis)
	}
	b.estimatedBytes += charge
	b.ownedVariableBytes += ownedBytes
}

func (b *snapshotBuilder) validateSampleLabel(name, value string) error {
	if !validPrometheusName(name, false) {
		return fmt.Errorf("%w: invalid label name %q", ErrInvalidLabels, name)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: label %q has an invalid UTF-8 value", ErrInvalidLabels, name)
	}
	if isReservedLabel(name) {
		return fmt.Errorf("%w: label %q is reserved", ErrLabelConflict, name)
	}
	if _, exists := b.commonNames[name]; exists {
		return fmt.Errorf("%w: label %q conflicts with common label", ErrLabelConflict, name)
	}
	return nil
}

func (b *snapshotBuilder) validateLabelLimits(labelCount int, labelDataBytes int64) error {
	return b.validateLabelLimitsWithSourceLabels(nil, labelCount, labelDataBytes)
}

func (b *snapshotBuilder) validateLabelLimitsWithSourceLabels(sourceLabels []snapshotLabel, labelCount int, labelDataBytes int64) error {
	totalCount := uint64(len(b.commonLabels)) + uint64(len(sourceLabels)) + uint64(labelCount)
	if totalCount > math.MaxUint16 || b.maxLabels > 0 && totalCount > uint64(b.maxLabels) {
		return ErrSnapshotLimit
	}
	sourceLabelBytes, err := snapshotLabelDataBytes(sourceLabels)
	if err != nil {
		return err
	}
	totalBytes, ok := addEstimate(b.commonLabelBytes, sourceLabelBytes)
	if !ok {
		return ErrSnapshotLimit
	}
	totalBytes, ok = addEstimate(totalBytes, labelDataBytes)
	if !ok || b.maxLabelBytes > 0 && totalBytes > int64(b.maxLabelBytes) {
		return ErrSnapshotLimit
	}
	return nil
}

func (b *snapshotBuilder) checkEstimate(charge int64) error {
	next, ok := addEstimate(b.estimatedBytes, charge)
	if !ok || b.maxBytes > 0 && next > b.maxBytes {
		return ErrSnapshotLimit
	}
	return nil
}

func (b *snapshotBuilder) hashPreparedSeries(name string, sourceID sourceLabelSetID, sourceLabels, labels []snapshotLabel) uint64 {
	if b.hashSeries == nil {
		return hashSnapshotSeriesMerged(name, b.commonLabels, sourceLabels, labels)
	}
	if sourceID == 0 {
		return b.hashSeries(name, slices.Clone(labels))
	}
	return b.hashSeries(name, nil)
}

func (b *snapshotBuilder) isDuplicate(hash uint64, familyID uint32, sourceID sourceLabelSetID, sourceLabels, labels []snapshotLabel) bool {
	first, exists := b.series[hash]
	if !exists {
		return false
	}
	if b.seriesEqual(first, familyID, sourceID, sourceLabels, labels) {
		return true
	}
	for _, ref := range b.collisionSeries[hash] {
		if b.seriesEqual(ref, familyID, sourceID, sourceLabels, labels) {
			return true
		}
	}
	return false
}

func (b *snapshotBuilder) seriesEqual(ref seriesRef, familyID uint32, sourceID sourceLabelSetID, sourceLabels, labels []snapshotLabel) bool {
	if ref.familyID != familyID {
		return false
	}
	stored := b.labels[int(ref.labelStart) : int(ref.labelStart)+int(ref.labelCount)]
	if ref.sourceLabelSetID == 0 && sourceID == 0 {
		return snapshotLabelsEqual(stored, labels)
	}
	storedSource, err := b.sourceLabelsForSet(ref.sourceLabelSetID)
	if err != nil || len(storedSource)+len(stored) != len(sourceLabels)+len(labels) {
		return false
	}
	return mergedSnapshotLabelsEqual(storedSource, stored, sourceLabels, labels)
}

func (b *snapshotBuilder) addSeries(hash uint64, ref seriesRef) {
	if _, exists := b.series[hash]; !exists {
		b.series[hash] = ref
		return
	}
	refs, exists := b.collisionSeries[hash]
	if !exists || len(refs) == cap(refs) {
		panic("snapshot collision capacity was not reserved")
	}
	refs = refs[:len(refs)+1]
	refs[len(refs)-1] = ref
	b.collisionSeries[hash] = refs
}

func (b *snapshotBuilder) Finish() (*snapshot, error) {
	if b.finished {
		return nil, ErrSnapshotFinished
	}
	b.finished = true
	labelDataBytes := b.commonLabelBytes
	for _, collection := range [][]snapshotLabel{b.sourceLabels, b.labels} {
		for _, label := range collection {
			labelBytes, ok := addEstimate(int64(len(label.Name)), int64(len(label.Value)))
			if !ok {
				return nil, ErrSnapshotLimit
			}
			labelDataBytes, ok = addEstimate(labelDataBytes, labelBytes)
			if !ok || labelDataBytes > int64(math.MaxInt) {
				return nil, ErrSnapshotLimit
			}
		}
	}
	if _, ok := plannedAllocationBytes(int(labelDataBytes), 1); !ok {
		return nil, ErrSnapshotLimit
	}
	sortKeyBytes := int64(0)
	for _, sample := range b.samples {
		if sample.SourceLabelSetID != 0 {
			continue
		}
		sampleKeyBytes, ok := snapshotLabelTupleKeySize(b.sampleLabels(sample))
		if !ok {
			return nil, ErrSnapshotLimit
		}
		sortKeyBytes, ok = addEstimate(sortKeyBytes, sampleKeyBytes)
		if !ok || sortKeyBytes > int64(math.MaxInt) || sortKeyBytes > int64(math.MaxUint32) {
			return nil, ErrSnapshotLimit
		}
	}
	if _, ok := plannedAllocationBytes(int(sortKeyBytes), 1); !ok {
		return nil, ErrSnapshotLimit
	}
	newBackingBytes := int64(0)
	if labelDataBytes > 0 {
		var ok bool
		newBackingBytes, ok = addEstimate(labelDataBytes, snapshotArenaAllocationPadding)
		if !ok {
			return nil, ErrSnapshotLimit
		}
	}
	if sortKeyBytes > 0 {
		sortKeyBackingBytes, ok := addEstimate(sortKeyBytes, snapshotArenaAllocationPadding)
		if !ok {
			return nil, ErrSnapshotLimit
		}
		newBackingBytes, ok = addEstimate(newBackingBytes, sortKeyBackingBytes)
		if !ok {
			return nil, ErrSnapshotLimit
		}
	}
	resultFamilyBytes, ok := plannedAllocationBytes(len(b.families), int64(unsafe.Sizeof(snapshotFamily{})))
	if !ok {
		return nil, ErrSnapshotLimit
	}
	newBackingBytes, ok = addEstimate(newBackingBytes, resultFamilyBytes)
	if !ok || b.checkConstructionPeak(0, newBackingBytes) != nil {
		return nil, ErrSnapshotLimit
	}

	sortKeyArena := make([]byte, 0, int(sortKeyBytes))
	for i := range b.samples {
		pending := &b.samples[i]
		if pending.SourceLabelSetID != 0 {
			continue
		}
		start := len(sortKeyArena)
		sortKeyArena = appendSnapshotLabelTupleKey(sortKeyArena, b.sampleLabels(*pending))
		pending.sortKeyStart = uint32(start)
		pending.sortKeyLength = uint32(len(sortKeyArena) - start)
	}
	if b.legacyRemoteWrite {
		if len(b.legacyTimestamps) != len(b.samples) {
			return nil, ErrSnapshotLimit
		}
		sort.Sort(legacySampleSorter{
			samples: b.samples, timestamps: b.legacyTimestamps, families: b.families, sortKeys: sortKeyArena,
			commonLabels: b.commonLabels, sourceLabelSets: b.sourceLabelSets, sourceLabels: b.sourceLabels, labels: b.labels,
		})
	} else {
		slices.SortFunc(b.samples, func(left, right builderSample) int {
			leftFamily := b.families[left.familyID]
			rightFamily := b.families[right.familyID]
			if order := compareSnapshotStrings(leftFamily.name, rightFamily.name); order != 0 {
				return order
			}
			if left.SourceLabelSetID != 0 || right.SourceLabelSetID != 0 {
				return b.compareSampleLabels(left, right)
			}
			leftKey := sortKeyArena[int(left.sortKeyStart) : int(left.sortKeyStart)+int(left.sortKeyLength)]
			rightKey := sortKeyArena[int(right.sortKeyStart) : int(right.sortKeyStart)+int(right.sortKeyLength)]
			return bytes.Compare(leftKey, rightKey)
		})
	}

	families := make([]snapshotFamily, 0, len(b.families))
	for i := range b.samples {
		pending := &b.samples[i]
		family := b.families[pending.familyID]
		if len(families) == 0 || families[len(families)-1].Name != family.name {
			families = append(families, snapshotFamily{
				Name:        family.name,
				MetricType:  family.metricType,
				SampleStart: uint32(i),
			})
		}
		families[len(families)-1].SampleCount++
		pending.familyID = 0
		pending.sortKeyStart = 0
		pending.sortKeyLength = 0
	}
	labelArena := compactSnapshotLabelBytes(b.commonLabels, b.sourceLabels, b.labels, int(labelDataBytes))

	result := &snapshot{
		CapturedAt:        b.capturedAt,
		CommonLabels:      b.commonLabels,
		SourceLabelSets:   b.sourceLabelSets,
		SourceLabels:      b.sourceLabels,
		Families:          families,
		Samples:           b.samples,
		Labels:            b.labels,
		EstimatedBytes:    b.estimatedBytes,
		legacyRemoteWrite: b.legacyRemoteWrite,
		legacyTimestamps:  b.legacyTimestamps,
		labelArena:        labelArena,
	}
	b.commonLabels = nil
	b.sourceLabelSets = nil
	b.sourceLabels = nil
	b.sourceLabelSetIDs = nil
	b.sourceLabelSetIndexCapacity = 0
	b.sourceLabelSetIDCapacity = 0
	b.hashSourceLabelSet = nil
	b.families = nil
	b.familyIDs = nil
	b.canonicalFamilyIDs = nil
	b.samples = nil
	b.legacyTimestamps = nil
	b.labels = nil
	b.series = nil
	b.seriesCapacity = 0
	b.collisionSeries = nil
	b.collisionIndexCapacity = 0
	b.collisionBucketCapacity = 0
	b.familyIndexCapacity = 0
	b.canonicalFamilyIndexCapacity = 0
	b.commonNames = nil
	b.hashSeries = nil
	b.ownedVariableBytes = 0
	return result, nil
}

func compactSnapshotLabelBytes(commonLabels, sourceLabels, labels []snapshotLabel, totalBytes int) string {
	if totalBytes == 0 {
		return ""
	}
	arenaBytes := make([]byte, totalBytes)
	offset := 0
	for _, collection := range [][]snapshotLabel{commonLabels, sourceLabels, labels} {
		for _, label := range collection {
			offset += copy(arenaBytes[offset:], label.Name)
			offset += copy(arenaBytes[offset:], label.Value)
		}
	}
	arena := unsafe.String(unsafe.SliceData(arenaBytes), len(arenaBytes))
	offset = 0
	for _, collection := range [][]snapshotLabel{commonLabels, sourceLabels, labels} {
		for i := range collection {
			nameLength := len(collection[i].Name)
			valueLength := len(collection[i].Value)
			collection[i].Name = arena[offset : offset+nameLength]
			offset += nameLength
			collection[i].Value = arena[offset : offset+valueLength]
			offset += valueLength
		}
	}
	return arena
}

func snapshotLabelTupleKeySize(labels []snapshotLabel) (int64, bool) {
	total := int64(2)
	for _, label := range labels {
		for _, value := range []string{label.Name, label.Value} {
			encodedBytes, ok := addEstimate(int64(len(value)), int64(strings.Count(value, "\x00")))
			if !ok {
				return 0, false
			}
			encodedBytes, ok = addEstimate(encodedBytes, 2)
			if !ok {
				return 0, false
			}
			total, ok = addEstimate(total, encodedBytes)
			if !ok {
				return 0, false
			}
		}
	}
	return total, true
}

func appendSnapshotLabelTupleKey(dst []byte, labels []snapshotLabel) []byte {
	for _, label := range labels {
		dst = appendSnapshotTupleString(dst, label.Name)
		dst = appendSnapshotTupleString(dst, label.Value)
	}
	return append(dst, 0, 0)
}

func appendSnapshotTupleString(dst []byte, value string) []byte {
	for {
		nul := strings.IndexByte(value, 0)
		if nul < 0 {
			dst = append(dst, value...)
			break
		}
		dst = append(dst, value[:nul]...)
		dst = append(dst, 0, 0xff)
		value = value[nul+1:]
	}
	return append(dst, 0, 0)
}

func (b *snapshotBuilder) sampleLabels(sample builderSample) []snapshotLabel {
	start := int(sample.LabelStart)
	return b.labels[start : start+int(sample.LabelCount)]
}

func (b *snapshotBuilder) compareSampleLabels(left, right builderSample) int {
	leftSource, _ := b.sourceLabelsForSet(left.SourceLabelSetID)
	rightSource, _ := b.sourceLabelsForSet(right.SourceLabelSetID)
	return compareMergedSnapshotLabelStreams(
		b.commonLabels, leftSource, b.sampleLabels(left),
		b.commonLabels, rightSource, b.sampleLabels(right),
	)
}

func comparePublishedSampleLabels(common []snapshotLabel, sets []snapshotLabelSet, sourceLabels, labels []snapshotLabel, left, right snapshotSample) int {
	leftSource := publishedSourceLabels(sets, sourceLabels, left.SourceLabelSetID)
	rightSource := publishedSourceLabels(sets, sourceLabels, right.SourceLabelSetID)
	leftLabels := labels[int(left.LabelStart) : int(left.LabelStart)+int(left.LabelCount)]
	rightLabels := labels[int(right.LabelStart) : int(right.LabelStart)+int(right.LabelCount)]
	return compareMergedSnapshotLabelStreams(common, leftSource, leftLabels, common, rightSource, rightLabels)
}

func publishedSourceLabels(sets []snapshotLabelSet, labels []snapshotLabel, id sourceLabelSetID) []snapshotLabel {
	if id == 0 {
		return nil
	}
	set := sets[int(id)-1]
	return labels[int(set.LabelStart) : int(set.LabelStart)+int(set.LabelCount)]
}

func fullyQualifiedMetricName(namespace, subsystem, name string) string {
	return namespace + "_" + subsystem + "_" + name
}

func validateAndEstimateSnapshotHistogram(histogram *dto.Histogram) (int, int64, error) {
	// Created timestamps are rejected with native fields because canonical
	// classic histogram output has no path that preserves them.
	if histogram == nil || histogram.SampleCount == nil || histogram.SampleSum == nil || histogram.SampleCountFloat != nil ||
		histogram.CreatedTimestamp != nil || histogram.Schema != nil || histogram.ZeroThreshold != nil ||
		histogram.ZeroCount != nil || histogram.ZeroCountFloat != nil || len(histogram.NegativeSpan) != 0 ||
		len(histogram.NegativeDelta) != 0 || len(histogram.NegativeCount) != 0 || len(histogram.PositiveSpan) != 0 ||
		len(histogram.PositiveDelta) != 0 || len(histogram.PositiveCount) != 0 || len(histogram.Exemplars) != 0 ||
		len(histogram.ProtoReflect().GetUnknown()) != 0 {
		return 0, 0, ErrMalformedHistogram
	}
	var previousBound float64
	var previousCount uint64
	normalizedBucketCount := len(histogram.Bucket)
	for i, bucket := range histogram.Bucket {
		if bucket == nil || bucket.CumulativeCount == nil || bucket.UpperBound == nil || bucket.CumulativeCountFloat != nil ||
			bucket.Exemplar != nil || len(bucket.ProtoReflect().GetUnknown()) != 0 {
			return 0, 0, ErrMalformedHistogram
		}
		bound := bucket.GetUpperBound()
		count := bucket.GetCumulativeCount()
		if math.IsInf(bound, 1) {
			if i != len(histogram.Bucket)-1 || count != histogram.GetSampleCount() {
				return 0, 0, ErrMalformedHistogram
			}
			normalizedBucketCount--
		} else if math.IsNaN(bound) || math.IsInf(bound, -1) || i > 0 && bound <= previousBound {
			return 0, 0, ErrMalformedHistogram
		}
		if count < previousCount || count > histogram.GetSampleCount() {
			return 0, 0, ErrMalformedHistogram
		}
		previousBound = bound
		previousCount = count
	}
	estimate, ok := estimateSnapshotHistogramBytes(int64(normalizedBucketCount))
	if !ok {
		return 0, 0, ErrSnapshotLimit
	}
	return normalizedBucketCount, estimate, nil
}

func estimateSnapshotHistogramBytes(bucketCount int64) (int64, bool) {
	if bucketCount < 0 || bucketCount > int64(math.MaxInt) {
		return 0, false
	}
	perBucket, ok := addEstimate(snapshotHistogramBucketEstimate, snapshotHistogramBucketPointerEstimate)
	if !ok {
		return 0, false
	}
	bucketBytes, ok := plannedAllocationBytes(int(bucketCount), perBucket)
	if !ok {
		return 0, false
	}
	return addEstimate(snapshotHistogramEstimate, bucketBytes)
}

func copySnapshotHistogram(histogram *dto.Histogram, bucketCount int) *dto.Histogram {
	sampleCount := histogram.GetSampleCount()
	sampleSum := histogram.GetSampleSum()
	copy := &dto.Histogram{
		SampleCount: &sampleCount,
		SampleSum:   &sampleSum,
		Bucket:      make([]*dto.Bucket, bucketCount),
	}
	for i := 0; i < bucketCount; i++ {
		cumulativeCount := histogram.Bucket[i].GetCumulativeCount()
		upperBound := histogram.Bucket[i].GetUpperBound()
		copy.Bucket[i] = &dto.Bucket{CumulativeCount: &cumulativeCount, UpperBound: &upperBound}
	}
	return copy
}

func adaptLegacyMetrics(ctx context.Context, app SnapshotAppender, metrics []Metric) error {
	groups := make(map[string]*legacyHistogramGroup)
	orderedGroups := make([]*legacyHistogramGroup, 0)
	timestampAppender, preserveTimestamps := app.(legacyTimestampSnapshotAppender)
	for _, metric := range metrics {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch metric.MetricType {
		case Counter, Gauge:
			labels := snapshotLabelsFromMap(metric.Labels)
			var err error
			if preserveTimestamps {
				err = timestampAppender.appendLegacyScalar(metric.Name, metric.MetricType, metric.Value, labels, metric.Timestamp)
			} else {
				err = app.AppendScalar(metric.Name, metric.MetricType, metric.Value, labels)
			}
			if err != nil {
				return err
			}
		case Summary:
			return ErrUnsupportedSummary
		case Histogram:
			group, err := addLegacyHistogramMetric(groups, metric)
			if err != nil {
				return err
			}
			if group.newGroup {
				group.newGroup = false
				orderedGroups = append(orderedGroups, group)
			}
		default:
			return fmt.Errorf("%w: unsupported metric type %d", ErrMetricTypeConflict, metric.MetricType)
		}
	}

	sort.Slice(orderedGroups, func(i, j int) bool {
		if orderedGroups[i].baseName != orderedGroups[j].baseName {
			return orderedGroups[i].baseName < orderedGroups[j].baseName
		}
		return compareSnapshotLabels(orderedGroups[i].labels, orderedGroups[j].labels) < 0
	})
	for _, group := range orderedGroups {
		if err := ctx.Err(); err != nil {
			return err
		}
		histogram, err := group.finish()
		if err != nil {
			return err
		}
		if preserveTimestamps {
			err = timestampAppender.appendLegacyHistogram(group.baseName, histogram, group.labels, group.timestamp)
		} else {
			err = app.AppendHistogram(group.baseName, histogram, group.labels)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

type legacyHistogramBucket struct {
	bound float64
	count uint64
}

type legacyHistogramGroup struct {
	baseName     string
	labels       []snapshotLabel
	sum          *float64
	count        *uint64
	buckets      []legacyHistogramBucket
	infCount     *uint64
	newGroup     bool
	timestamp    time.Time
	timestampSet bool
}

func addLegacyHistogramMetric(groups map[string]*legacyHistogramGroup, metric Metric) (*legacyHistogramGroup, error) {
	baseName, component, ok := legacyHistogramComponent(metric.Name)
	if !ok || baseName == "" {
		return nil, fmt.Errorf("%w: unexpected histogram component %q", ErrMalformedHistogram, metric.Name)
	}

	labels, le, hasLE := legacyHistogramLabels(metric.Labels)
	if component == "bucket" && !hasLE || component != "bucket" && hasLE {
		return nil, fmt.Errorf("%w: invalid le label on %q", ErrMalformedHistogram, metric.Name)
	}
	key := histogramGroupKey(baseName, labels)
	group := groups[key]
	if group == nil {
		group = &legacyHistogramGroup{baseName: baseName, labels: labels, newGroup: true}
		groups[key] = group
	}
	if !group.timestampSet {
		group.timestamp = metric.Timestamp
		group.timestampSet = true
	} else if !group.timestamp.Equal(metric.Timestamp) {
		return nil, fmt.Errorf("%w: inconsistent timestamps for histogram %q", ErrMalformedHistogram, baseName)
	}

	switch component {
	case "sum":
		if group.sum != nil {
			return nil, fmt.Errorf("%w: duplicate sum for %q", ErrMalformedHistogram, baseName)
		}
		value := metric.Value
		group.sum = &value
	case "count":
		if group.count != nil {
			return nil, fmt.Errorf("%w: duplicate count for %q", ErrMalformedHistogram, baseName)
		}
		count, ok := legacyCount(metric.Value)
		if !ok {
			return nil, fmt.Errorf("%w: invalid count for %q", ErrMalformedHistogram, baseName)
		}
		group.count = &count
	case "bucket":
		count, ok := legacyCount(metric.Value)
		if !ok {
			return nil, fmt.Errorf("%w: invalid bucket count for %q", ErrMalformedHistogram, baseName)
		}
		if le == "+Inf" {
			if group.infCount != nil {
				return nil, fmt.Errorf("%w: duplicate +Inf bucket for %q", ErrMalformedHistogram, baseName)
			}
			group.infCount = &count
			break
		}
		bound, err := strconv.ParseFloat(le, 64)
		if err != nil || math.IsNaN(bound) || math.IsInf(bound, 0) {
			return nil, fmt.Errorf("%w: invalid bucket bound %q", ErrMalformedHistogram, le)
		}
		group.buckets = append(group.buckets, legacyHistogramBucket{bound: bound, count: count})
	}
	return group, nil
}

func (g *legacyHistogramGroup) finish() (*dto.Histogram, error) {
	if g.sum == nil || g.count == nil || g.infCount == nil || len(g.buckets) == 0 || *g.infCount != *g.count {
		return nil, fmt.Errorf("%w: incomplete histogram %q", ErrMalformedHistogram, g.baseName)
	}
	sort.Slice(g.buckets, func(i, j int) bool { return g.buckets[i].bound < g.buckets[j].bound })
	buckets := make([]*dto.Bucket, 0, len(g.buckets))
	var previousCount uint64
	for i, bucket := range g.buckets {
		if i > 0 && bucket.bound <= g.buckets[i-1].bound || bucket.count < previousCount || bucket.count > *g.count {
			return nil, fmt.Errorf("%w: invalid buckets for %q", ErrMalformedHistogram, g.baseName)
		}
		count := bucket.count
		bound := bucket.bound
		buckets = append(buckets, &dto.Bucket{CumulativeCount: &count, UpperBound: &bound})
		previousCount = bucket.count
	}
	count := *g.count
	sum := *g.sum
	return &dto.Histogram{SampleCount: &count, SampleSum: &sum, Bucket: buckets}, nil
}

func legacyHistogramComponent(name string) (string, string, bool) {
	for _, component := range []string{"sum", "count", "bucket"} {
		suffix := "_" + component
		if strings.HasSuffix(name, suffix) {
			return strings.TrimSuffix(name, suffix), component, true
		}
	}
	return "", "", false
}

func legacyHistogramLabels(values map[string]string) ([]snapshotLabel, string, bool) {
	labels := make([]snapshotLabel, 0, len(values))
	le := ""
	hasLE := false
	for name, value := range values {
		if name == "le" {
			le = value
			hasLE = true
			continue
		}
		labels = append(labels, snapshotLabel{Name: name, Value: value})
	}
	sortSnapshotLabels(labels)
	return labels, le, hasLE
}

func snapshotLabelsFromMap(values map[string]string) []snapshotLabel {
	labels := make([]snapshotLabel, 0, len(values))
	for name, value := range values {
		labels = append(labels, snapshotLabel{Name: name, Value: value})
	}
	sortSnapshotLabels(labels)
	return labels
}

func legacyCount(value float64) (uint64, bool) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || math.Trunc(value) != value || value >= math.Ldexp(1, 64) {
		return 0, false
	}
	return uint64(value), true
}

func histogramGroupKey(name string, labels []snapshotLabel) string {
	var key strings.Builder
	key.Grow(len(name) + len(labels)*16)
	appendKeyPart(&key, name)
	for _, label := range labels {
		appendKeyPart(&key, label.Name)
		appendKeyPart(&key, label.Value)
	}
	return key.String()
}

func appendKeyPart(builder *strings.Builder, value string) {
	builder.WriteString(strconv.Itoa(len(value)))
	builder.WriteByte(':')
	builder.WriteString(value)
	builder.WriteByte(';')
}

func hashSnapshotSeries(name string, common, labels []snapshotLabel) uint64 {
	const offset64 = uint64(14695981039346656037)
	const prime64 = uint64(1099511628211)
	hash := offset64
	write := func(value string) {
		length := uint64(len(value))
		for i := 0; i < 8; i++ {
			hash ^= length & 0xff
			hash *= prime64
			length >>= 8
		}
		for i := 0; i < len(value); i++ {
			hash ^= uint64(value[i])
			hash *= prime64
		}
	}
	write(name)
	for _, label := range common {
		write(label.Name)
		write(label.Value)
	}
	for _, label := range labels {
		write(label.Name)
		write(label.Value)
	}
	return hash
}

func hashSnapshotLabelSet(labels []snapshotLabel) uint64 {
	return hashSnapshotSeries("", nil, labels)
}

func hashSnapshotSeriesMerged(name string, common, source, labels []snapshotLabel) uint64 {
	const offset64 = uint64(14695981039346656037)
	const prime64 = uint64(1099511628211)
	hash := offset64
	write := func(value string) {
		length := uint64(len(value))
		for i := 0; i < 8; i++ {
			hash ^= length & 0xff
			hash *= prime64
			length >>= 8
		}
		for i := 0; i < len(value); i++ {
			hash ^= uint64(value[i])
			hash *= prime64
		}
	}
	write(name)
	cursor := newSnapshotLabelMergeCursor(common, source, labels)
	for {
		label, ok := cursor.next()
		if !ok {
			return hash
		}
		write(label.Name)
		write(label.Value)
	}
}

type snapshotLabelMergeCursor struct {
	streams [3][]snapshotLabel
	indexes [3]int
}

func newSnapshotLabelMergeCursor(first, second, third []snapshotLabel) snapshotLabelMergeCursor {
	return snapshotLabelMergeCursor{streams: [3][]snapshotLabel{first, second, third}}
}

func (c *snapshotLabelMergeCursor) next() (snapshotLabel, bool) {
	label, _, _, ok := c.nextFrom()
	return label, ok
}

func (c *snapshotLabelMergeCursor) nextFrom() (snapshotLabel, int, int, bool) {
	selected := -1
	for stream := range c.streams {
		if c.indexes[stream] >= len(c.streams[stream]) {
			continue
		}
		if selected < 0 || compareSnapshotLabel(c.streams[stream][c.indexes[stream]], c.streams[selected][c.indexes[selected]]) < 0 {
			selected = stream
		}
	}
	if selected < 0 {
		return snapshotLabel{}, 0, 0, false
	}
	index := c.indexes[selected]
	label := c.streams[selected][index]
	c.indexes[selected]++
	return label, selected, index, true
}

func mergedSnapshotLabelsEqual(leftSource, leftLabels, rightSource, rightLabels []snapshotLabel) bool {
	left := newSnapshotLabelMergeCursor(nil, leftSource, leftLabels)
	right := newSnapshotLabelMergeCursor(nil, rightSource, rightLabels)
	for {
		leftLabel, leftOK := left.next()
		rightLabel, rightOK := right.next()
		if leftOK != rightOK {
			return false
		}
		if !leftOK {
			return true
		}
		if leftLabel != rightLabel {
			return false
		}
	}
}

func compareMergedSnapshotLabelStreams(leftFirst, leftSecond, leftThird, rightFirst, rightSecond, rightThird []snapshotLabel) int {
	left := newSnapshotLabelMergeCursor(leftFirst, leftSecond, leftThird)
	right := newSnapshotLabelMergeCursor(rightFirst, rightSecond, rightThird)
	for {
		leftLabel, leftOK := left.next()
		rightLabel, rightOK := right.next()
		if !leftOK {
			if rightOK {
				return -1
			}
			return 0
		}
		if !rightOK {
			return 1
		}
		if order := compareSnapshotLabel(leftLabel, rightLabel); order != 0 {
			return order
		}
	}
}

func conflictingSnapshotLabelName(left, right []snapshotLabel) (string, bool) {
	leftIndex, rightIndex := 0, 0
	for leftIndex < len(left) && rightIndex < len(right) {
		switch {
		case left[leftIndex].Name < right[rightIndex].Name:
			leftIndex++
		case left[leftIndex].Name > right[rightIndex].Name:
			rightIndex++
		default:
			return left[leftIndex].Name, true
		}
	}
	return "", false
}

func sourceLabelNameExists(sourceLabels []snapshotLabel, name string) bool {
	index, found := slices.BinarySearchFunc(sourceLabels, name, func(label snapshotLabel, target string) int {
		return compareSnapshotStrings(label.Name, target)
	})
	return found && index < len(sourceLabels)
}

func snapshotLabelDataBytes(labels []snapshotLabel) (int64, error) {
	total := int64(0)
	for _, label := range labels {
		bytes, ok := addEstimate(int64(len(label.Name)), int64(len(label.Value)))
		if !ok {
			return 0, ErrSnapshotLimit
		}
		total, ok = addEstimate(total, bytes)
		if !ok {
			return 0, ErrSnapshotLimit
		}
	}
	return total, nil
}

func compareSnapshotLabel(left, right snapshotLabel) int {
	if left.Name < right.Name {
		return -1
	}
	if left.Name > right.Name {
		return 1
	}
	return compareSnapshotStrings(left.Value, right.Value)
}

func sortSnapshotLabels(labels []snapshotLabel) {
	slices.SortFunc(labels, compareSnapshotLabel)
}

func duplicateSnapshotLabelName(labels []snapshotLabel) (string, bool) {
	for i := 1; i < len(labels); i++ {
		if labels[i-1].Name == labels[i].Name {
			return labels[i].Name, true
		}
	}
	return "", false
}

func compareSnapshotLabels(left, right []snapshotLabel) int {
	limit := len(left)
	if len(right) < limit {
		limit = len(right)
	}
	for i := 0; i < limit; i++ {
		if order := compareSnapshotStrings(left[i].Name, right[i].Name); order != 0 {
			return order
		}
		if order := compareSnapshotStrings(left[i].Value, right[i].Value); order != 0 {
			return order
		}
	}
	if len(left) < len(right) {
		return -1
	}
	if len(left) > len(right) {
		return 1
	}
	return 0
}

func compareSnapshotStrings(left, right string) int {
	if len(left) == len(right) && unsafe.StringData(left) == unsafe.StringData(right) {
		return 0
	}
	return strings.Compare(left, right)
}

func snapshotLabelsEqual(left, right []snapshotLabel) bool {
	return compareSnapshotLabels(left, right) == 0
}

func addEstimate(current, added int64) (int64, bool) {
	if added < 0 || current > math.MaxInt64-added {
		return 0, false
	}
	return current + added, true
}

func multiplyEstimate(value, multiplier int64) (int64, bool) {
	if value < 0 || multiplier < 0 || value != 0 && multiplier > math.MaxInt64/value {
		return 0, false
	}
	return value * multiplier, true
}

func runtimeAllocationLimitBytes() uint64 {
	return runtimeAllocationLimitBytesFor(runtime.GOOS, runtime.GOARCH, strconv.IntSize)
}

func runtimeAllocationLimitBytesFor(goos, goarch string, intSize int) uint64 {
	if goarch == "wasm" {
		return uint64(1) << 32
	}
	if intSize == 32 {
		if goarch == "mips" || goarch == "mipsle" {
			return (uint64(1) << 31) - 1
		}
		return math.MaxUint32
	}
	if goos == "ios" && goarch == "arm64" {
		return uint64(1) << 40
	}
	return uint64(1) << 48
}

func plannedAllocationBytes(count int, elementBytes int64) (int64, bool) {
	return plannedAllocationBytesWithinLimit(count, elementBytes, runtimeAllocationLimitBytes())
}

func plannedAllocationBytesWithinLimit(count int, elementBytes int64, exclusiveLimit uint64) (int64, bool) {
	if count < 0 || elementBytes < 0 {
		return 0, false
	}
	bytes, ok := multiplyEstimate(int64(count), elementBytes)
	if !ok || uint64(bytes) >= exclusiveLimit {
		return 0, false
	}
	return bytes, true
}
