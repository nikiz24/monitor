package monitor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"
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
	capturedAt   time.Time
	namespace    string
	subsystem    string
	commonLabels []SnapshotLabel
	maxBytes     int64
}

type SnapshotAppender interface {
	AppendScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel) error
	AppendHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel) error
}

type SnapshotCollector interface {
	Name() string
	CollectTo(SnapshotAppender) error
}

type snapshotPairAppender interface {
	appendScalarPairs(name string, metricType MetricType, value float64, labelPairs []string) error
}

type builderSample struct {
	familyName string
	metricType MetricType
	value      float64
	labelStart uint32
	labelCount uint16
	histogram  *dto.Histogram
}

type seriesRef struct {
	name       string
	labelStart uint32
	labelCount uint16
}

type snapshotBuilder struct {
	capturedAt      time.Time
	namespace       string
	subsystem       string
	commonLabels    []snapshotLabel
	commonNames     map[string]struct{}
	families        map[string]MetricType
	samples         []builderSample
	labels          []snapshotLabel
	series          map[uint64]seriesRef
	collisionSeries map[uint64][]seriesRef
	hashSeries      func(string, []snapshotLabel) uint64
	estimatedBytes  int64
	maxBytes        int64
	finished        bool
}

const (
	// snapshotBaseEstimate conservatively covers fixed snapshot and builder bookkeeping.
	snapshotBaseEstimate   = int64(256)
	snapshotFamilyEstimate = int64(48)
	snapshotSampleEstimate = int64(40)
	snapshotLabelEstimate  = int64(32)
	snapshotDTOEstimate    = int64(32)
)

func newSnapshotBuilder(config snapshotBuildConfig) (*snapshotBuilder, error) {
	estimate := snapshotBaseEstimate
	for i, label := range config.commonLabels {
		if !validPrometheusName(label.Name, false) {
			return nil, fmt.Errorf("%w: invalid common label name %q", ErrInvalidLabels, label.Name)
		}
		if !utf8.ValidString(label.Value) {
			return nil, fmt.Errorf("%w: common label %q has an invalid UTF-8 value", ErrInvalidLabels, label.Name)
		}
		for previous := 0; previous < i; previous++ {
			if config.commonLabels[previous].Name == label.Name {
				return nil, fmt.Errorf("%w: duplicate common label %q", ErrLabelConflict, label.Name)
			}
		}
		added, ok := addEstimate(estimate, labelEstimate(label))
		if !ok {
			return nil, ErrSnapshotLimit
		}
		estimate = added
	}
	if config.maxBytes > 0 && estimate > config.maxBytes {
		return nil, ErrSnapshotLimit
	}

	common := make([]snapshotLabel, len(config.commonLabels))
	commonNames := make(map[string]struct{}, len(config.commonLabels))
	for i, label := range config.commonLabels {
		common[i] = snapshotLabel{Name: strings.Clone(label.Name), Value: strings.Clone(label.Value)}
		commonNames[common[i].Name] = struct{}{}
	}
	sortSnapshotLabels(common)

	builder := &snapshotBuilder{
		capturedAt:     config.capturedAt,
		namespace:      strings.Clone(config.namespace),
		subsystem:      strings.Clone(config.subsystem),
		commonLabels:   common,
		commonNames:    commonNames,
		families:       make(map[string]MetricType),
		series:         make(map[uint64]seriesRef),
		estimatedBytes: estimate,
		maxBytes:       config.maxBytes,
	}
	builder.hashSeries = func(name string, labels []snapshotLabel) uint64 {
		return hashSnapshotSeries(name, builder.commonLabels, labels)
	}
	return builder, nil
}

func (b *snapshotBuilder) AppendScalar(name string, metricType MetricType, value float64, labels []SnapshotLabel) error {
	if err := b.validateScalarType(metricType); err != nil {
		return err
	}
	return b.appendWithDTO(name, metricType, value, nil, 0, labels)
}

func (b *snapshotBuilder) AppendHistogram(name string, histogram *dto.Histogram, labels []SnapshotLabel) error {
	if b.finished {
		return ErrSnapshotFinished
	}
	if err := validateSnapshotHistogram(histogram); err != nil {
		return err
	}
	dtoBytes, ok := estimateHistogramBytes(histogram)
	if !ok {
		return ErrSnapshotLimit
	}
	return b.appendWithDTO(name, Histogram, 0, histogram, dtoBytes, labels)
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
	if len(labelPairs)/2 > math.MaxUint16 {
		return ErrSnapshotLimit
	}
	qualifiedName, err := b.prepareFamily(name, metricType)
	if err != nil {
		return err
	}
	labelBytes := int64(0)
	for i := 0; i < len(labelPairs); i += 2 {
		name, value := labelPairs[i], labelPairs[i+1]
		if err := b.validatePairLabel(labelPairs, i, name, value); err != nil {
			return err
		}
		var ok bool
		labelBytes, ok = addEstimate(labelBytes, snapshotLabelEstimate+int64(len(name))+int64(len(value)))
		if !ok {
			return ErrSnapshotLimit
		}
	}
	charge, err := b.prepareCharge(qualifiedName, len(labelPairs)/2, labelBytes, 0)
	if err != nil {
		return err
	}

	labelStart := len(b.labels)
	for i := 0; i < len(labelPairs); i += 2 {
		b.labels = append(b.labels, snapshotLabel{Name: strings.Clone(labelPairs[i]), Value: strings.Clone(labelPairs[i+1])})
	}
	labels := b.labels[labelStart:]
	sortSnapshotLabels(labels)
	hash := b.hashSeries(qualifiedName, labels)
	if b.isDuplicate(hash, qualifiedName, labels) {
		clear(b.labels[labelStart:])
		b.labels = b.labels[:labelStart]
		return fmt.Errorf("%w: %q", ErrDuplicateSeries, qualifiedName)
	}
	b.commitAppend(qualifiedName, metricType, value, nil, charge, uint32(labelStart), uint16(len(labels)), hash)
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

func (b *snapshotBuilder) appendWithDTO(name string, metricType MetricType, value float64, histogram *dto.Histogram, dtoBytes int64, labels []SnapshotLabel) error {
	if b.finished {
		return ErrSnapshotFinished
	}
	if len(labels) > math.MaxUint16 {
		return ErrSnapshotLimit
	}
	if err := b.validateSampleLabels(labels); err != nil {
		return err
	}
	qualifiedName, err := b.prepareFamily(name, metricType)
	if err != nil {
		return err
	}
	labelBytes := int64(0)
	for _, label := range labels {
		var ok bool
		labelBytes, ok = addEstimate(labelBytes, labelEstimate(label))
		if !ok {
			return ErrSnapshotLimit
		}
	}
	charge, err := b.prepareCharge(qualifiedName, len(labels), labelBytes, dtoBytes)
	if err != nil {
		return err
	}

	prepared := make([]snapshotLabel, len(labels))
	for i, label := range labels {
		prepared[i] = snapshotLabel{Name: strings.Clone(label.Name), Value: strings.Clone(label.Value)}
	}
	sortSnapshotLabels(prepared)
	hash := b.hashSeries(qualifiedName, prepared)
	if b.isDuplicate(hash, qualifiedName, prepared) {
		return fmt.Errorf("%w: %q", ErrDuplicateSeries, qualifiedName)
	}

	var clonedHistogram *dto.Histogram
	if histogram != nil {
		clonedHistogram = proto.Clone(histogram).(*dto.Histogram)
	}
	labelStart := uint32(len(b.labels))
	b.labels = append(b.labels, prepared...)
	b.commitAppend(qualifiedName, metricType, value, clonedHistogram, charge, labelStart, uint16(len(prepared)), hash)
	return nil
}

func (b *snapshotBuilder) prepareFamily(name string, metricType MetricType) (string, error) {
	if err := validateMetricName(name); err != nil {
		return "", err
	}
	qualifiedName := fullyQualifiedMetricName(b.namespace, b.subsystem, name)
	if err := validateMetricName(qualifiedName); err != nil {
		return "", err
	}
	if current, exists := b.families[qualifiedName]; exists && current != metricType {
		return "", fmt.Errorf("%w: %q is %d and %d", ErrMetricTypeConflict, qualifiedName, current, metricType)
	}
	return qualifiedName, nil
}

func (b *snapshotBuilder) prepareCharge(qualifiedName string, labelCount int, labelBytes, dtoBytes int64) (int64, error) {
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
	if _, exists := b.families[qualifiedName]; !exists {
		charge, ok = addEstimate(charge, snapshotFamilyEstimate+int64(len(qualifiedName)))
		if !ok {
			return 0, ErrSnapshotLimit
		}
	}
	if err := b.checkEstimate(charge); err != nil {
		return 0, err
	}
	return charge, nil
}

func (b *snapshotBuilder) commitAppend(qualifiedName string, metricType MetricType, value float64, histogram *dto.Histogram, charge int64, labelStart uint32, labelCount uint16, hash uint64) {
	ref := seriesRef{name: strings.Clone(qualifiedName), labelStart: labelStart, labelCount: labelCount}
	b.addSeries(hash, ref)
	if _, exists := b.families[qualifiedName]; !exists {
		b.families[ref.name] = metricType
	}
	b.samples = append(b.samples, builderSample{
		familyName: ref.name,
		metricType: metricType,
		value:      value,
		labelStart: labelStart,
		labelCount: labelCount,
		histogram:  histogram,
	})
	b.estimatedBytes += charge
}

func (b *snapshotBuilder) validateSampleLabels(labels []SnapshotLabel) error {
	for i, label := range labels {
		if !validPrometheusName(label.Name, false) {
			return fmt.Errorf("%w: invalid label name %q", ErrInvalidLabels, label.Name)
		}
		if !utf8.ValidString(label.Value) {
			return fmt.Errorf("%w: label %q has an invalid UTF-8 value", ErrInvalidLabels, label.Name)
		}
		if isReservedLabel(label.Name) {
			return fmt.Errorf("%w: label %q is reserved", ErrLabelConflict, label.Name)
		}
		if _, exists := b.commonNames[label.Name]; exists {
			return fmt.Errorf("%w: label %q conflicts with common label", ErrLabelConflict, label.Name)
		}
		for previous := 0; previous < i; previous++ {
			if labels[previous].Name == label.Name {
				return fmt.Errorf("%w: duplicate label %q", ErrLabelConflict, label.Name)
			}
		}
	}
	return nil
}

func (b *snapshotBuilder) validatePairLabel(pairs []string, index int, name, value string) error {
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
	for previous := 0; previous < index; previous += 2 {
		if pairs[previous] == name {
			return fmt.Errorf("%w: duplicate label %q", ErrLabelConflict, name)
		}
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

func (b *snapshotBuilder) isDuplicate(hash uint64, name string, labels []snapshotLabel) bool {
	first, exists := b.series[hash]
	if !exists {
		return false
	}
	if b.seriesEqual(first, name, labels) {
		return true
	}
	for _, ref := range b.collisionSeries[hash] {
		if b.seriesEqual(ref, name, labels) {
			return true
		}
	}
	return false
}

func (b *snapshotBuilder) seriesEqual(ref seriesRef, name string, labels []snapshotLabel) bool {
	if ref.name != name || int(ref.labelCount) != len(labels) {
		return false
	}
	stored := b.labels[int(ref.labelStart) : int(ref.labelStart)+int(ref.labelCount)]
	return snapshotLabelsEqual(stored, labels)
}

func (b *snapshotBuilder) addSeries(hash uint64, ref seriesRef) {
	first, exists := b.series[hash]
	if !exists {
		b.series[hash] = ref
		return
	}
	if b.collisionSeries == nil {
		b.collisionSeries = make(map[uint64][]seriesRef)
	}
	if _, exists := b.collisionSeries[hash]; !exists {
		b.collisionSeries[hash] = []seriesRef{first, ref}
		return
	}
	b.collisionSeries[hash] = append(b.collisionSeries[hash], ref)
}

func (b *snapshotBuilder) Finish() (*snapshot, error) {
	if b.finished {
		return nil, ErrSnapshotFinished
	}
	b.finished = true

	sort.Slice(b.samples, func(i, j int) bool {
		left, right := b.samples[i], b.samples[j]
		if left.familyName != right.familyName {
			return left.familyName < right.familyName
		}
		return compareSnapshotLabels(b.sampleLabels(left), b.sampleLabels(right)) < 0
	})

	samples := make([]snapshotSample, 0, len(b.samples))
	labels := make([]snapshotLabel, 0, len(b.labels))
	families := make([]snapshotFamily, 0, len(b.families))
	for _, pending := range b.samples {
		if len(families) == 0 || families[len(families)-1].Name != pending.familyName {
			families = append(families, snapshotFamily{
				Name:        pending.familyName,
				MetricType:  pending.metricType,
				SampleStart: uint32(len(samples)),
			})
		}
		sampleLabels := b.sampleLabels(pending)
		labelStart := uint32(len(labels))
		labels = append(labels, sampleLabels...)
		samples = append(samples, snapshotSample{
			Value:      pending.value,
			LabelStart: labelStart,
			LabelCount: pending.labelCount,
			Histogram:  pending.histogram,
		})
		families[len(families)-1].SampleCount++
	}

	result := &snapshot{
		CapturedAt:     b.capturedAt,
		CommonLabels:   b.commonLabels,
		Families:       families,
		Samples:        samples,
		Labels:         labels,
		EstimatedBytes: b.estimatedBytes,
	}
	b.commonLabels = nil
	b.families = nil
	b.samples = nil
	b.labels = nil
	b.series = nil
	b.collisionSeries = nil
	b.commonNames = nil
	b.hashSeries = nil
	return result, nil
}

func (b *snapshotBuilder) sampleLabels(sample builderSample) []snapshotLabel {
	start := int(sample.labelStart)
	return b.labels[start : start+int(sample.labelCount)]
}

func fullyQualifiedMetricName(namespace, subsystem, name string) string {
	return namespace + "_" + subsystem + "_" + name
}

func validateSnapshotHistogram(histogram *dto.Histogram) error {
	if histogram == nil || histogram.SampleCount == nil || histogram.SampleSum == nil || histogram.SampleCountFloat != nil {
		return ErrMalformedHistogram
	}
	var previousBound float64
	var previousCount uint64
	for i, bucket := range histogram.Bucket {
		if bucket == nil || bucket.CumulativeCount == nil || bucket.UpperBound == nil || bucket.CumulativeCountFloat != nil {
			return ErrMalformedHistogram
		}
		bound := bucket.GetUpperBound()
		count := bucket.GetCumulativeCount()
		if math.IsInf(bound, 1) {
			if i != len(histogram.Bucket)-1 || count != histogram.GetSampleCount() {
				return ErrMalformedHistogram
			}
		} else if math.IsNaN(bound) || math.IsInf(bound, -1) || i > 0 && bound <= previousBound {
			return ErrMalformedHistogram
		}
		if count < previousCount || count > histogram.GetSampleCount() {
			return ErrMalformedHistogram
		}
		previousBound = bound
		previousCount = count
	}
	return nil
}

func estimateHistogramBytes(histogram *dto.Histogram) (int64, bool) {
	estimate := snapshotDTOEstimate + 512 + int64(proto.Size(histogram))
	components := int64(len(histogram.Bucket))*192 +
		int64(len(histogram.NegativeSpan)+len(histogram.PositiveSpan))*96 +
		int64(len(histogram.NegativeDelta)+len(histogram.PositiveDelta))*8 +
		int64(len(histogram.NegativeCount)+len(histogram.PositiveCount))*8 +
		int64(len(histogram.Exemplars))*256
	return addEstimate(estimate, components)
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
		labels = append(labels, snapshotLabel{Name: strings.Clone(name), Value: strings.Clone(value)})
	}
	sortSnapshotLabels(labels)
	return labels, le, hasLE
}

func snapshotLabelsFromMap(values map[string]string) []snapshotLabel {
	labels := make([]snapshotLabel, 0, len(values))
	for name, value := range values {
		labels = append(labels, snapshotLabel{Name: strings.Clone(name), Value: strings.Clone(value)})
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
	sort.Slice(labels, func(i, j int) bool {
		if labels[i].Name != labels[j].Name {
			return labels[i].Name < labels[j].Name
		}
		return labels[i].Value < labels[j].Value
	})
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

func labelEstimate(label snapshotLabel) int64 {
	return snapshotLabelEstimate + int64(len(label.Name)) + int64(len(label.Value))
}

func addEstimate(current, added int64) (int64, bool) {
	if added < 0 || current > math.MaxInt64-added {
		return 0, false
	}
	return current + added, true
}
