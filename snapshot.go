package monitor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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

type snapshotSample struct {
	familyID   uint32
	Value      float64
	LabelStart uint32
	LabelCount uint16
	Histogram  *dto.Histogram
}

type snapshotFamily struct {
	Name        string
	MetricType  MetricType
	SampleStart uint32
	SampleCount uint32
}

type snapshot struct {
	CapturedAt     time.Time
	CommonLabels   []snapshotLabel
	Families       []snapshotFamily
	Samples        []snapshotSample
	Labels         []snapshotLabel
	EstimatedBytes int64
	textPayload    []byte
	gzipPayload    []byte
}

type snapshotBuildConfig struct {
	capturedAt    time.Time
	namespace     string
	subsystem     string
	commonLabels  []SnapshotLabel
	maxBytes      int64
	maxLabels     int
	maxLabelBytes int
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

type snapshotCapacityHint struct {
	sampleCount         int
	labelCount          int
	labelDataBytes      int64
	maxSampleLabels     int
	maxSampleLabelBytes int64
}

type builderSample = snapshotSample

type seriesRef struct {
	familyID   uint32
	labelStart uint32
	labelCount uint16
}

type builderFamily struct {
	name       string
	metricType MetricType
}

type preparedFamily struct {
	id         uint32
	name       string
	metricType MetricType
	isNew      bool
}

type snapshotBuilder struct {
	capturedAt       time.Time
	namespace        string
	subsystem        string
	commonLabels     []snapshotLabel
	commonNames      map[string]struct{}
	commonLabelBytes int64
	families         []builderFamily
	familyIDs        map[string]uint32
	familyPrefixLen  int
	samples          []builderSample
	labels           []snapshotLabel
	series           map[uint64]seriesRef
	collisionSeries  map[uint64][]seriesRef
	hashSeries       func(string, []snapshotLabel) uint64
	estimatedBytes   int64
	maxBytes         int64
	maxLabels        int
	maxLabelBytes    int
	finished         bool
}

const (
	// snapshotBaseEstimate conservatively covers fixed snapshot and builder bookkeeping.
	snapshotBaseEstimate   = int64(256)
	snapshotFamilyEstimate = int64(48)
	snapshotSampleEstimate = int64(40)
	snapshotLabelEstimate  = int64(32)
	// snapshotHistogramEstimate covers the generated dto.Histogram value,
	// SampleCount/SampleSum pointees, and allocation padding.
	snapshotHistogramEstimate = int64(384)
	// snapshotHistogramBucketEstimate covers one generated dto.Bucket value,
	// its CumulativeCount/UpperBound pointees, and allocation padding.
	snapshotHistogramBucketEstimate = int64(128)
	// Each normalized bucket also occupies one pointer in the Bucket slice backing.
	snapshotHistogramBucketPointerEstimate = int64(8)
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

	builder := &snapshotBuilder{
		capturedAt:       config.capturedAt,
		namespace:        strings.Clone(config.namespace),
		subsystem:        strings.Clone(config.subsystem),
		commonLabels:     common,
		commonNames:      commonNames,
		commonLabelBytes: commonLabelBytes,
		familyIDs:        make(map[string]uint32),
		familyPrefixLen:  len(config.namespace) + len(config.subsystem) + 2,
		series:           make(map[uint64]seriesRef),
		estimatedBytes:   estimate,
		maxBytes:         config.maxBytes,
		maxLabels:        config.maxLabels,
		maxLabelBytes:    config.maxLabelBytes,
	}
	builder.hashSeries = func(name string, labels []snapshotLabel) uint64 {
		return hashSnapshotSeries(name, builder.commonLabels, labels)
	}
	return builder, nil
}

func (b *snapshotBuilder) reserveSnapshotCapacity(hint snapshotCapacityHint) error {
	if b.finished {
		return ErrSnapshotFinished
	}
	if hint.sampleCount < 0 || hint.labelCount < 0 || hint.labelDataBytes < 0 ||
		hint.maxSampleLabels < 0 || hint.maxSampleLabelBytes < 0 ||
		hint.maxSampleLabels > hint.labelCount || hint.maxSampleLabelBytes > hint.labelDataBytes {
		return ErrSnapshotLimit
	}
	if hint.sampleCount == 0 {
		if hint.labelCount != 0 || hint.labelDataBytes != 0 || hint.maxSampleLabels != 0 || hint.maxSampleLabelBytes != 0 {
			return ErrSnapshotLimit
		}
		return nil
	}
	maxTotalLabels, ok := multiplyEstimate(int64(hint.sampleCount), int64(hint.maxSampleLabels))
	if !ok || int64(hint.labelCount) > maxTotalLabels {
		return ErrSnapshotLimit
	}
	maxTotalLabelBytes, ok := multiplyEstimate(int64(hint.sampleCount), hint.maxSampleLabelBytes)
	if !ok || hint.labelDataBytes > maxTotalLabelBytes {
		return ErrSnapshotLimit
	}
	if hint.sampleCount > math.MaxInt-len(b.samples) || hint.labelCount > math.MaxInt-len(b.labels) ||
		uint64(len(b.samples))+uint64(hint.sampleCount) > math.MaxUint32 ||
		uint64(len(b.labels))+uint64(hint.labelCount) > math.MaxUint32 {
		return ErrSnapshotLimit
	}
	totalSampleLabels := uint64(len(b.commonLabels)) + uint64(hint.maxSampleLabels)
	if totalSampleLabels > math.MaxUint16 || b.maxLabels > 0 && totalSampleLabels > uint64(b.maxLabels) {
		return ErrSnapshotLimit
	}
	totalSampleLabelBytes, ok := addEstimate(b.commonLabelBytes, hint.maxSampleLabelBytes)
	if !ok || b.maxLabelBytes > 0 && totalSampleLabelBytes > int64(b.maxLabelBytes) {
		return ErrSnapshotLimit
	}
	sampleBytes, ok := multiplyEstimate(int64(hint.sampleCount), snapshotSampleEstimate)
	if !ok {
		return ErrSnapshotLimit
	}
	labelBytes, ok := multiplyEstimate(int64(hint.labelCount), snapshotLabelEstimate)
	if !ok {
		return ErrSnapshotLimit
	}
	minimum, ok := addEstimate(sampleBytes, labelBytes)
	if !ok {
		return ErrSnapshotLimit
	}
	minimum, ok = addEstimate(minimum, hint.labelDataBytes)
	if !ok || b.checkEstimate(minimum) != nil {
		return ErrSnapshotLimit
	}

	b.samples = reserveExact(b.samples, hint.sampleCount)
	b.labels = reserveExact(b.labels, hint.labelCount)
	seriesCapacity := len(b.series) + hint.sampleCount
	reservedSeries := make(map[uint64]seriesRef, seriesCapacity)
	for hash, ref := range b.series {
		reservedSeries[hash] = ref
	}
	b.series = reservedSeries
	return nil
}

func reserveExact[T any](values []T, additional int) []T {
	target := len(values) + additional
	if cap(values) >= target {
		return values
	}
	reserved := make([]T, len(values), target)
	copy(reserved, values)
	return reserved
}

func (b *snapshotBuilder) AppendScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel) error {
	if err := b.validateScalarType(metricType); err != nil {
		return err
	}
	return b.appendWithDTO(name, metricType, value, nil, 0, 0, labels)
}

func (b *snapshotBuilder) AppendHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel) error {
	if b.finished {
		return ErrSnapshotFinished
	}
	normalizedBucketCount, dtoBytes, err := validateAndEstimateSnapshotHistogram(histogram)
	if err != nil {
		return err
	}
	return b.appendWithDTO(name, Histogram, 0, histogram, normalizedBucketCount, dtoBytes, labels)
}

func (b *snapshotBuilder) appendScalarPairs(name string, metricType MetricType, value float64, labelPairs []string) error {
	if b.finished {
		return ErrSnapshotFinished
	}
	if err := b.validateScalarType(metricType); err != nil {
		return err
	}
	if len(labelPairs)%2 != 0 {
		return fmt.Errorf("%w: labels must be key/value pairs", ErrInvalidLabels)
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
	if err := b.validateLabelLimits(labelCount, labelDataBytes); err != nil {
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

	originalLabels := b.labels
	labelStart := len(originalLabels)
	for i := 0; i < len(labelPairs); i += 2 {
		b.labels = append(b.labels, snapshotLabel{Name: labelPairs[i], Value: labelPairs[i+1]})
	}
	labels := b.labels[labelStart:]
	sortSnapshotLabels(labels)
	if duplicate, ok := duplicateSnapshotLabelName(labels); ok {
		b.rollbackLabels(originalLabels, labelStart)
		return fmt.Errorf("%w: duplicate label %q", ErrLabelConflict, duplicate)
	}
	hash := b.hashSeries(family.name, labels)
	if b.isDuplicate(hash, family.id, labels) {
		b.rollbackLabels(originalLabels, labelStart)
		return fmt.Errorf("%w: %q", ErrDuplicateSeries, family.name)
	}
	b.commitAppend(family, value, nil, charge, uint32(labelStart), uint16(len(labels)), hash)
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

func (b *snapshotBuilder) appendWithDTO(name string, metricType MetricType, value float64, histogram *dto.Histogram, normalizedBucketCount int, dtoBytes int64, labels []SnapshotLabel) error {
	if b.finished {
		return ErrSnapshotFinished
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
	if err := b.validateLabelLimits(len(labels), labelDataBytes); err != nil {
		return err
	}
	family, err := b.prepareFamily(name, metricType)
	if err != nil {
		return err
	}
	charge, err := b.prepareCharge(family, len(labels), labelBytes, dtoBytes)
	if err != nil {
		return err
	}

	originalLabels := b.labels
	labelStart := len(originalLabels)
	for _, label := range labels {
		b.labels = append(b.labels, snapshotLabel{Name: label.Name, Value: label.Value})
	}
	prepared := b.labels[labelStart:]
	sortSnapshotLabels(prepared)
	if duplicate, ok := duplicateSnapshotLabelName(prepared); ok {
		b.rollbackLabels(originalLabels, labelStart)
		return fmt.Errorf("%w: duplicate label %q", ErrLabelConflict, duplicate)
	}
	hash := b.hashSeries(family.name, prepared)
	if b.isDuplicate(hash, family.id, prepared) {
		b.rollbackLabels(originalLabels, labelStart)
		return fmt.Errorf("%w: %q", ErrDuplicateSeries, family.name)
	}

	if histogram != nil {
		histogram = copySnapshotHistogram(histogram, normalizedBucketCount)
	}
	b.commitAppend(family, value, histogram, charge, uint32(labelStart), uint16(len(prepared)), hash)
	return nil
}

func (b *snapshotBuilder) prepareFamily(name string, metricType MetricType) (preparedFamily, error) {
	if err := validateMetricName(name); err != nil {
		return preparedFamily{}, err
	}
	if familyID, exists := b.familyIDs[name]; exists {
		family := b.families[familyID]
		if family.metricType != metricType {
			return preparedFamily{}, fmt.Errorf("%w: %q is %d and %d", ErrMetricTypeConflict, family.name, family.metricType, metricType)
		}
		return preparedFamily{id: familyID, name: family.name, metricType: family.metricType}, nil
	}
	if len(b.families) == math.MaxUint32 {
		return preparedFamily{}, ErrSnapshotLimit
	}
	qualifiedName := fullyQualifiedMetricName(b.namespace, b.subsystem, name)
	if err := validateMetricName(qualifiedName); err != nil {
		return preparedFamily{}, err
	}
	return preparedFamily{id: uint32(len(b.families)), name: qualifiedName, metricType: metricType, isNew: true}, nil
}

func (b *snapshotBuilder) prepareCharge(family preparedFamily, labelCount int, labelBytes, dtoBytes int64) (int64, error) {
	if uint64(len(b.labels))+uint64(labelCount) > math.MaxUint32 || len(b.samples) == math.MaxUint32 {
		return 0, ErrSnapshotLimit
	}
	charge, ok := addEstimate(snapshotSampleEstimate, dtoBytes)
	if !ok {
		return 0, ErrSnapshotLimit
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

func (b *snapshotBuilder) commitAppend(family preparedFamily, value float64, histogram *dto.Histogram, charge int64, labelStart uint32, labelCount uint16, hash uint64) {
	if family.isNew {
		b.families = append(b.families, builderFamily{name: family.name, metricType: family.metricType})
		b.familyIDs[family.name[b.familyPrefixLen:]] = family.id
	}
	ref := seriesRef{familyID: family.id, labelStart: labelStart, labelCount: labelCount}
	b.addSeries(hash, ref)
	b.samples = append(b.samples, builderSample{
		familyID:   family.id,
		Value:      value,
		LabelStart: labelStart,
		LabelCount: labelCount,
		Histogram:  histogram,
	})
	b.estimatedBytes += charge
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
	totalCount := uint64(len(b.commonLabels)) + uint64(labelCount)
	if totalCount > math.MaxUint16 || b.maxLabels > 0 && totalCount > uint64(b.maxLabels) {
		return ErrSnapshotLimit
	}
	totalBytes, ok := addEstimate(b.commonLabelBytes, labelDataBytes)
	if !ok || b.maxLabelBytes > 0 && totalBytes > int64(b.maxLabelBytes) {
		return ErrSnapshotLimit
	}
	return nil
}

func (b *snapshotBuilder) rollbackLabels(original []snapshotLabel, appendedStart int) {
	clear(b.labels[appendedStart:])
	b.labels = original
}

func (b *snapshotBuilder) checkEstimate(charge int64) error {
	next, ok := addEstimate(b.estimatedBytes, charge)
	if !ok || b.maxBytes > 0 && next > b.maxBytes {
		return ErrSnapshotLimit
	}
	return nil
}

func (b *snapshotBuilder) isDuplicate(hash uint64, familyID uint32, labels []snapshotLabel) bool {
	first, exists := b.series[hash]
	if !exists {
		return false
	}
	if b.seriesEqual(first, familyID, labels) {
		return true
	}
	for _, ref := range b.collisionSeries[hash] {
		if b.seriesEqual(ref, familyID, labels) {
			return true
		}
	}
	return false
}

func (b *snapshotBuilder) seriesEqual(ref seriesRef, familyID uint32, labels []snapshotLabel) bool {
	if ref.familyID != familyID || int(ref.labelCount) != len(labels) {
		return false
	}
	stored := b.labels[int(ref.labelStart) : int(ref.labelStart)+int(ref.labelCount)]
	return snapshotLabelsEqual(stored, labels)
}

func (b *snapshotBuilder) addSeries(hash uint64, ref seriesRef) {
	if _, exists := b.series[hash]; !exists {
		b.series[hash] = ref
		return
	}
	if b.collisionSeries == nil {
		b.collisionSeries = make(map[uint64][]seriesRef)
	}
	b.collisionSeries[hash] = append(b.collisionSeries[hash], ref)
}

func (b *snapshotBuilder) Finish() (*snapshot, error) {
	if b.finished {
		return nil, ErrSnapshotFinished
	}
	b.finished = true

	slices.SortFunc(b.samples, func(left, right builderSample) int {
		leftFamily := b.families[left.familyID]
		rightFamily := b.families[right.familyID]
		if leftFamily.name < rightFamily.name {
			return -1
		}
		if leftFamily.name > rightFamily.name {
			return 1
		}
		return compareSnapshotLabels(b.sampleLabels(left), b.sampleLabels(right))
	})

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
	}

	result := &snapshot{
		CapturedAt:     b.capturedAt,
		CommonLabels:   b.commonLabels,
		Families:       families,
		Samples:        b.samples,
		Labels:         b.labels,
		EstimatedBytes: b.estimatedBytes,
	}
	b.commonLabels = nil
	b.families = nil
	b.familyIDs = nil
	b.samples = nil
	b.labels = nil
	b.series = nil
	b.collisionSeries = nil
	b.commonNames = nil
	b.hashSeries = nil
	return result, nil
}

func (b *snapshotBuilder) sampleLabels(sample builderSample) []snapshotLabel {
	start := int(sample.LabelStart)
	return b.labels[start : start+int(sample.LabelCount)]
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
	perBucket, ok := addEstimate(snapshotHistogramBucketEstimate, snapshotHistogramBucketPointerEstimate)
	if !ok {
		return 0, false
	}
	bucketBytes, ok := multiplyEstimate(bucketCount, perBucket)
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

func adaptLegacyMetrics(ctx context.Context, builder *snapshotBuilder, metrics []Metric) error {
	groups := make(map[string]*legacyHistogramGroup)
	orderedGroups := make([]*legacyHistogramGroup, 0)
	for _, metric := range metrics {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch metric.MetricType {
		case Counter, Gauge:
			labels := snapshotLabelsFromMap(metric.Labels)
			if err := builder.AppendScalar(metric.Name, metric.MetricType, metric.Value, labels); err != nil {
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
		if err := builder.AppendHistogram(group.baseName, histogram, group.labels); err != nil {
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
	baseName string
	labels   []snapshotLabel
	sum      *float64
	count    *uint64
	buckets  []legacyHistogramBucket
	infCount *uint64
	newGroup bool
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

func sortSnapshotLabels(labels []snapshotLabel) {
	slices.SortFunc(labels, func(left, right snapshotLabel) int {
		if left.Name < right.Name {
			return -1
		}
		if left.Name > right.Name {
			return 1
		}
		if left.Value < right.Value {
			return -1
		}
		if left.Value > right.Value {
			return 1
		}
		return 0
	})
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
		if left[i].Name < right[i].Name {
			return -1
		}
		if left[i].Name > right[i].Name {
			return 1
		}
		if left[i].Value < right[i].Value {
			return -1
		}
		if left[i].Value > right[i].Value {
			return 1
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
