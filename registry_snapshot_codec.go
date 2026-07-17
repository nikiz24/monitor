package monitor

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	dto "github.com/prometheus/client_model/go"
)

var (
	// ErrRegistrySnapshotMalformed identifies invalid or truncated snapshot wire data.
	ErrRegistrySnapshotMalformed = errors.New("malformed registry snapshot")
	// ErrRegistrySnapshotUnknownVersion identifies an unsupported schema or wire version.
	ErrRegistrySnapshotUnknownVersion = errors.New("unknown registry snapshot version")
	// ErrRegistrySnapshotLimit identifies a configured decode limit violation.
	ErrRegistrySnapshotLimit = errors.New("registry snapshot decode limit exceeded")
	// ErrRegistrySnapshotInvalidLimits identifies an invalid DecodeLimits configuration.
	ErrRegistrySnapshotInvalidLimits = errors.New("invalid registry snapshot decode limits")
)

// DecodeLimits bounds both the wire payload and the canonical snapshot built
// from it. Zero fields use DefaultDecodeLimits; negative fields are invalid.
type DecodeLimits struct {
	MaxWireBytes                 int64
	MaxDecodedBytes              int64
	MaxStringBytes               int64
	MaxFamilies                  int64
	MaxSeries                    int64
	MaxTotalLabels               int64
	MaxLabelsPerSeries           int64
	MaxTotalLabelBytes           int64
	MaxLabelBytesPerSeries       int64
	MaxSingleLabelBytes          int64
	MaxHistogramBucketsPerSeries int64
	MaxTotalHistogramBuckets     int64
	MaxExpandedSeries            int64
}

// DefaultDecodeLimits returns finite limits suitable for large registries.
func DefaultDecodeLimits() DecodeLimits {
	return DecodeLimits{
		MaxWireBytes:                 128 << 20,
		MaxDecodedBytes:              128 << 20,
		MaxStringBytes:               16 << 10,
		MaxFamilies:                  100_000,
		MaxSeries:                    1_000_000,
		MaxTotalLabels:               16_000_000,
		MaxLabelsPerSeries:           64,
		MaxTotalLabelBytes:           96 << 20,
		MaxLabelBytesPerSeries:       64 << 10,
		MaxSingleLabelBytes:          16 << 10,
		MaxHistogramBucketsPerSeries: 10_000,
		MaxTotalHistogramBuckets:     16_000_000,
		MaxExpandedSeries:            16_000_000,
	}
}

const registrySnapshotWireVersionV1 byte = 1

const registrySnapshotEncodeBufferBytes = 64 << 10

var registrySnapshotWireMagic = [...]byte{'M', 'R', 'S', 'N'}

const (
	registrySnapshotWireCounter   byte = 1
	registrySnapshotWireGauge     byte = 2
	registrySnapshotWireHistogram byte = 3
)

// Registry snapshot wire v1 is frozen as:
//
//   magic[4], version[1], captured_at_unix_nano[i64], namespace[string],
//   subsystem[string], family_count[uvarint], then each family as
//   name[string], type[u8], sample_count[uvarint]. Each sample starts with
//   label_count[uvarint] and sorted name/value strings. Counter and gauge
//   samples then contain value[f64]. Histogram samples instead contain
//   count[uvarint], sum[f64], bucket_count[uvarint], followed by finite
//   upper_bound[f64]/cumulative_count[uvarint] pairs.
//
// Strings are uvarint byte length followed by UTF-8 bytes. Fixed-width integer
// and IEEE-754 fields use big endian. Numeric version 1 maps to schema "v1".

// EncodeRegistrySnapshot streams a canonical registry snapshot to w.
func EncodeRegistrySnapshot(w io.Writer, value *RegistrySnapshot) error {
	if w == nil {
		return fmt.Errorf("%w: nil writer", ErrRegistrySnapshotMalformed)
	}
	if value == nil || value.snapshot == nil {
		return fmt.Errorf("%w: nil snapshot", ErrRegistrySnapshotMalformed)
	}
	if value.SchemaVersion != RegistrySnapshotSchemaVersionV1 {
		return fmt.Errorf("%w: schema %q", ErrRegistrySnapshotUnknownVersion, value.SchemaVersion)
	}
	canonical := value.snapshot
	if len(canonical.CommonLabels) != 0 {
		return fmt.Errorf("%w: wire v1 cannot encode common labels", ErrRegistrySnapshotMalformed)
	}
	if len(canonical.SourceLabelSets) != 0 || len(canonical.SourceLabels) != 0 {
		return fmt.Errorf("%w: wire v1 cannot encode source label sets", ErrRegistrySnapshotMalformed)
	}
	for index, sample := range canonical.Samples {
		if sample.SourceLabelSetID != 0 {
			return fmt.Errorf("%w: wire v1 cannot encode sample %d source label set ID %d", ErrRegistrySnapshotMalformed, index, sample.SourceLabelSetID)
		}
	}
	written, err := w.Write(registrySnapshotWireMagic[:])
	if err != nil {
		return err
	}
	if written != len(registrySnapshotWireMagic) {
		return io.ErrShortWrite
	}
	buffered := bufio.NewWriterSize(w, registrySnapshotEncodeBufferBytes)
	encoder := registrySnapshotEncoder{w: buffered}
	encoder.byte(registrySnapshotWireVersionV1)
	encoder.uint64(uint64(value.CapturedAt.UnixNano()))
	encoder.string(value.Namespace)
	encoder.string(value.Subsystem)
	encoder.uvarint(uint64(len(canonical.Families)))
	if encoder.err != nil {
		return encoder.err
	}
	for _, family := range canonical.Families {
		encoder.string(family.Name)
		wireType, ok := registrySnapshotMetricTypeToWire(family.MetricType)
		if !ok {
			return fmt.Errorf("%w: unsupported metric type %d", ErrRegistrySnapshotMalformed, family.MetricType)
		}
		encoder.byte(wireType)
		encoder.uvarint(uint64(family.SampleCount))
		if encoder.err != nil {
			return encoder.err
		}
		start := uint64(family.SampleStart)
		end := start + uint64(family.SampleCount)
		if end < start || end > uint64(len(canonical.Samples)) {
			return fmt.Errorf("%w: invalid family sample range", ErrRegistrySnapshotMalformed)
		}
		for sampleIndex := start; sampleIndex < end; sampleIndex++ {
			sample := canonical.Samples[sampleIndex]
			labelStart := uint64(sample.LabelStart)
			labelEnd := labelStart + uint64(sample.LabelCount)
			if labelEnd < labelStart || labelEnd > uint64(len(canonical.Labels)) {
				return fmt.Errorf("%w: invalid sample label range", ErrRegistrySnapshotMalformed)
			}
			encoder.uvarint(uint64(sample.LabelCount))
			for _, label := range canonical.Labels[labelStart:labelEnd] {
				encoder.string(label.Name)
				encoder.string(label.Value)
			}
			if encoder.err != nil {
				return encoder.err
			}
			switch family.MetricType {
			case Counter, Gauge:
				if sample.Histogram != nil {
					return fmt.Errorf("%w: scalar sample contains histogram", ErrRegistrySnapshotMalformed)
				}
				encoder.float64(sample.Value)
			case Histogram:
				if sample.Histogram == nil {
					return fmt.Errorf("%w: histogram sample has no histogram", ErrRegistrySnapshotMalformed)
				}
				histogram := sample.Histogram
				encoder.uvarint(histogram.GetSampleCount())
				encoder.float64(histogram.GetSampleSum())
				encoder.uvarint(uint64(len(histogram.Bucket)))
				for _, bucket := range histogram.Bucket {
					if bucket == nil {
						return fmt.Errorf("%w: nil histogram bucket", ErrRegistrySnapshotMalformed)
					}
					encoder.float64(bucket.GetUpperBound())
					encoder.uvarint(bucket.GetCumulativeCount())
					if encoder.err != nil {
						return encoder.err
					}
				}
			}
			if encoder.err != nil {
				return encoder.err
			}
		}
	}
	if encoder.err != nil {
		return encoder.err
	}
	return buffered.Flush()
}

// DecodeRegistrySnapshot reads one complete wire payload and rebuilds the
// private canonical backing through snapshotBuilder validation.
func DecodeRegistrySnapshot(r io.Reader, limits DecodeLimits) (*RegistrySnapshot, error) {
	normalized, err := normalizeRegistrySnapshotDecodeLimits(limits)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("%w: nil reader", ErrRegistrySnapshotMalformed)
	}
	wire, err := readRegistrySnapshotWire(r, normalized)
	if err != nil {
		if errors.Is(err, ErrRegistrySnapshotLimit) {
			return nil, ErrRegistrySnapshotLimit
		}
		return nil, fmt.Errorf("%w: read payload: %w", ErrRegistrySnapshotMalformed, err)
	}
	return decodeRegistrySnapshotPayload(wire, normalized)
}

const (
	registrySnapshotReadInitialCapacity = 4 << 10
	registrySnapshotMaxEmptyReads       = 100
)

func readRegistrySnapshotWire(r io.Reader, limits DecodeLimits) ([]byte, error) {
	maxCapacity := int64(math.MaxInt)
	if limits.MaxWireBytes < maxCapacity {
		maxCapacity = limits.MaxWireBytes
	}
	readBudget := limits.MaxDecodedBytes / 2
	if readBudget == 0 {
		readBudget = 1
	}
	initialCapacity := min(int64(registrySnapshotReadInitialCapacity), maxCapacity, readBudget)
	wire := make([]byte, 0, int(initialCapacity))
	limited := io.LimitReader(r, limits.MaxWireBytes+1)
	emptyReads := 0
	for {
		if len(wire) == cap(wire) {
			var probe [1]byte
			n, err := limited.Read(probe[:])
			if n < 0 || n > len(probe) {
				return nil, fmt.Errorf("invalid reader count %d", n)
			}
			if n == 0 {
				if err == io.EOF {
					return wire, nil
				}
				if err != nil {
					return nil, err
				}
				emptyReads++
				if emptyReads >= registrySnapshotMaxEmptyReads {
					return nil, io.ErrNoProgress
				}
				continue
			}
			emptyReads = 0
			if len(wire) >= int(maxCapacity) {
				return nil, ErrRegistrySnapshotLimit
			}
			grown, growErr := growRegistrySnapshotWire(wire, int(maxCapacity), limits.MaxDecodedBytes)
			if growErr != nil {
				return nil, growErr
			}
			wire = append(grown, probe[0])
			if err == io.EOF {
				return wire, nil
			}
			if err != nil {
				return nil, err
			}
			continue
		}

		available := cap(wire) - len(wire)
		n, err := limited.Read(wire[len(wire):cap(wire)])
		if n < 0 || n > available {
			return nil, fmt.Errorf("invalid reader count %d", n)
		}
		wire = wire[:len(wire)+n]
		if n == 0 && err == nil {
			emptyReads++
			if emptyReads >= registrySnapshotMaxEmptyReads {
				return nil, io.ErrNoProgress
			}
			continue
		}
		if n > 0 {
			emptyReads = 0
		}
		if err == io.EOF {
			return wire, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func growRegistrySnapshotWire(wire []byte, maxCapacity int, maxDecodedBytes int64) ([]byte, error) {
	oldCapacity := cap(wire)
	newCapacity := oldCapacity * 2
	if newCapacity < oldCapacity || newCapacity > maxCapacity {
		newCapacity = maxCapacity
	}
	if newCapacity <= oldCapacity || int64(oldCapacity) > maxDecodedBytes-int64(newCapacity) {
		return nil, ErrRegistrySnapshotLimit
	}
	grown := make([]byte, len(wire), newCapacity)
	copy(grown, wire)
	return grown, nil
}

func decodeRegistrySnapshotPayload(wire []byte, normalized DecodeLimits) (*RegistrySnapshot, error) {
	if int64(cap(wire)) >= normalized.MaxDecodedBytes {
		return nil, ErrRegistrySnapshotLimit
	}
	// The bounded wire buffer stays live throughout parsing, so the builder gets
	// only the remainder of the shared decoded-memory peak budget.
	normalized.MaxDecodedBytes -= int64(cap(wire))
	decoder := registrySnapshotDecoder{data: wire, limits: normalized}
	decoded, err := decoder.decode()
	if err != nil {
		return nil, err
	}
	return decoded, nil
}

type registrySnapshotEncoder struct {
	w       io.Writer
	err     error
	scratch [binary.MaxVarintLen64]byte
}

func (e *registrySnapshotEncoder) bytes(value []byte) {
	if e.err != nil {
		return
	}
	written, err := e.w.Write(value)
	if err == nil && written != len(value) {
		err = io.ErrShortWrite
	}
	if err != nil {
		e.err = err
	}
}

func (e *registrySnapshotEncoder) byte(value byte) {
	e.scratch[0] = value
	e.bytes(e.scratch[:1])
}

func (e *registrySnapshotEncoder) uint64(value uint64) {
	binary.BigEndian.PutUint64(e.scratch[:8], value)
	e.bytes(e.scratch[:8])
}

func (e *registrySnapshotEncoder) float64(value float64) {
	e.uint64(math.Float64bits(value))
}

func (e *registrySnapshotEncoder) uvarint(value uint64) {
	n := binary.PutUvarint(e.scratch[:], value)
	e.bytes(e.scratch[:n])
}

func (e *registrySnapshotEncoder) string(value string) {
	e.uvarint(uint64(len(value)))
	if e.err == nil && len(value) > 0 {
		e.bytes(unsafe.Slice(unsafe.StringData(value), len(value)))
	}
}

type registrySnapshotDecoder struct {
	data   []byte
	offset int
	limits DecodeLimits

	totalSeries     uint64
	totalLabels     uint64
	totalLabelBytes uint64
	totalBuckets    uint64
	expandedSeries  uint64
}

func (d *registrySnapshotDecoder) decode() (*RegistrySnapshot, error) {
	magic, err := d.fixed(len(registrySnapshotWireMagic))
	if err != nil || !bytes.Equal(magic, registrySnapshotWireMagic[:]) {
		return nil, fmt.Errorf("%w: invalid magic", ErrRegistrySnapshotMalformed)
	}
	version, err := d.byte()
	if err != nil {
		return nil, err
	}
	if version != registrySnapshotWireVersionV1 {
		return nil, fmt.Errorf("%w: numeric version %d", ErrRegistrySnapshotUnknownVersion, version)
	}
	capturedAtBits, err := d.uint64()
	if err != nil {
		return nil, err
	}
	namespace, err := d.string(d.limits.MaxStringBytes)
	if err != nil {
		return nil, err
	}
	subsystem, err := d.string(d.limits.MaxStringBytes)
	if err != nil {
		return nil, err
	}
	builder, err := newSnapshotBuilder(snapshotBuildConfig{
		capturedAt:       time.Unix(0, int64(capturedAtBits)).UTC(),
		namespace:        namespace,
		subsystem:        subsystem,
		maxBytes:         d.limits.MaxDecodedBytes,
		maxLabels:        normalizedInt64ToInt(d.limits.MaxLabelsPerSeries),
		maxLabelBytes:    normalizedInt64ToInt(d.limits.MaxLabelBytesPerSeries),
		unqualifiedNames: true,
	})
	if err != nil {
		return nil, d.builderError(err)
	}
	familyCount, err := d.uvarint()
	if err != nil {
		return nil, err
	}
	if familyCount > uint64(d.limits.MaxFamilies) {
		return nil, ErrRegistrySnapshotLimit
	}
	if familyCount > uint64(d.remaining()/3) {
		return nil, fmt.Errorf("%w: impossible family count", ErrRegistrySnapshotMalformed)
	}
	for familyIndex := uint64(0); familyIndex < familyCount; familyIndex++ {
		name, err := d.string(d.limits.MaxStringBytes)
		if err != nil {
			return nil, err
		}
		wireType, err := d.byte()
		if err != nil {
			return nil, err
		}
		metricType, ok := registrySnapshotMetricTypeFromWire(wireType)
		if !ok {
			return nil, fmt.Errorf("%w: unsupported metric type %d", ErrRegistrySnapshotMalformed, wireType)
		}
		sampleCount, err := d.uvarint()
		if err != nil {
			return nil, err
		}
		if sampleCount == 0 {
			return nil, fmt.Errorf("%w: family has no samples", ErrRegistrySnapshotMalformed)
		}
		if err := d.addSeries(sampleCount, metricType); err != nil {
			return nil, err
		}
		if sampleCount > uint64(d.remaining()/2) {
			return nil, fmt.Errorf("%w: impossible sample count", ErrRegistrySnapshotMalformed)
		}
		for sampleIndex := uint64(0); sampleIndex < sampleCount; sampleIndex++ {
			labels, err := d.labels()
			if err != nil {
				return nil, err
			}
			switch metricType {
			case Counter, Gauge:
				value, err := d.float64()
				if err != nil {
					return nil, err
				}
				if err := builder.AppendScalar(name, metricType, value, labels); err != nil {
					return nil, d.builderError(err)
				}
			case Histogram:
				histogram, err := d.histogram()
				if err != nil {
					return nil, err
				}
				if err := builder.AppendHistogram(name, histogram, labels); err != nil {
					return nil, d.builderError(err)
				}
			}
		}
	}
	if d.remaining() != 0 {
		return nil, fmt.Errorf("%w: trailing bytes", ErrRegistrySnapshotMalformed)
	}
	canonical, err := builder.Finish()
	if err != nil {
		return nil, d.builderError(err)
	}
	return &RegistrySnapshot{
		SchemaVersion: RegistrySnapshotSchemaVersionV1,
		CapturedAt:    canonical.CapturedAt,
		Namespace:     strings.Clone(namespace),
		Subsystem:     strings.Clone(subsystem),
		snapshot:      canonical,
	}, nil
}

func (d *registrySnapshotDecoder) labels() ([]SnapshotLabel, error) {
	count, err := d.uvarint()
	if err != nil {
		return nil, err
	}
	if count > uint64(d.limits.MaxLabelsPerSeries) || count > uint64(math.MaxInt) {
		return nil, ErrRegistrySnapshotLimit
	}
	if count > uint64(d.remaining()/2) {
		return nil, fmt.Errorf("%w: impossible label count", ErrRegistrySnapshotMalformed)
	}
	if d.totalLabels > math.MaxUint64-count || d.totalLabels+count > uint64(d.limits.MaxTotalLabels) {
		return nil, ErrRegistrySnapshotLimit
	}
	d.totalLabels += count
	labels := make([]SnapshotLabel, int(count))
	seriesBytes := uint64(0)
	for i := range labels {
		name, err := d.string(d.limits.MaxSingleLabelBytes)
		if err != nil {
			return nil, err
		}
		value, err := d.string(d.limits.MaxSingleLabelBytes)
		if err != nil {
			return nil, err
		}
		labelBytes := uint64(len(name)) + uint64(len(value))
		if labelBytes > uint64(d.limits.MaxSingleLabelBytes) {
			return nil, ErrRegistrySnapshotLimit
		}
		if seriesBytes > math.MaxUint64-labelBytes {
			return nil, ErrRegistrySnapshotLimit
		}
		seriesBytes += labelBytes
		if seriesBytes > uint64(d.limits.MaxLabelBytesPerSeries) ||
			d.totalLabelBytes > math.MaxUint64-seriesBytes ||
			d.totalLabelBytes+seriesBytes > uint64(d.limits.MaxTotalLabelBytes) {
			return nil, ErrRegistrySnapshotLimit
		}
		labels[i] = SnapshotLabel{Name: name, Value: value}
	}
	d.totalLabelBytes += seriesBytes
	return labels, nil
}

func (d *registrySnapshotDecoder) histogram() (*dto.Histogram, error) {
	count, err := d.uvarint()
	if err != nil {
		return nil, err
	}
	sum, err := d.float64()
	if err != nil {
		return nil, err
	}
	bucketCount, err := d.uvarint()
	if err != nil {
		return nil, err
	}
	if bucketCount > uint64(d.limits.MaxHistogramBucketsPerSeries) || bucketCount > uint64(math.MaxInt) {
		return nil, ErrRegistrySnapshotLimit
	}
	if bucketCount > uint64(d.remaining()/9) {
		return nil, fmt.Errorf("%w: impossible histogram bucket count", ErrRegistrySnapshotMalformed)
	}
	if d.totalBuckets > math.MaxUint64-bucketCount || d.totalBuckets+bucketCount > uint64(d.limits.MaxTotalHistogramBuckets) {
		return nil, ErrRegistrySnapshotLimit
	}
	d.totalBuckets += bucketCount
	expanded := bucketCount + 3
	if expanded < bucketCount || d.expandedSeries > math.MaxUint64-expanded || d.expandedSeries+expanded > uint64(d.limits.MaxExpandedSeries) {
		return nil, ErrRegistrySnapshotLimit
	}
	d.expandedSeries += expanded
	histogram := &dto.Histogram{SampleCount: &count, SampleSum: &sum, Bucket: make([]*dto.Bucket, int(bucketCount))}
	for i := range histogram.Bucket {
		upperBound, err := d.float64()
		if err != nil {
			return nil, err
		}
		if math.IsNaN(upperBound) || math.IsInf(upperBound, 0) {
			return nil, fmt.Errorf("%w: non-finite histogram bucket", ErrRegistrySnapshotMalformed)
		}
		cumulativeCount, err := d.uvarint()
		if err != nil {
			return nil, err
		}
		histogram.Bucket[i] = &dto.Bucket{UpperBound: &upperBound, CumulativeCount: &cumulativeCount}
	}
	return histogram, nil
}

func (d *registrySnapshotDecoder) addSeries(count uint64, metricType MetricType) error {
	if d.totalSeries > math.MaxUint64-count || d.totalSeries+count > uint64(d.limits.MaxSeries) {
		return ErrRegistrySnapshotLimit
	}
	d.totalSeries += count
	if metricType != Histogram {
		if d.expandedSeries > math.MaxUint64-count || d.expandedSeries+count > uint64(d.limits.MaxExpandedSeries) {
			return ErrRegistrySnapshotLimit
		}
		d.expandedSeries += count
	}
	return nil
}

func (d *registrySnapshotDecoder) fixed(length int) ([]byte, error) {
	if length < 0 || length > d.remaining() {
		return nil, fmt.Errorf("%w: truncated payload", ErrRegistrySnapshotMalformed)
	}
	start := d.offset
	d.offset += length
	return d.data[start:d.offset], nil
}

func (d *registrySnapshotDecoder) byte() (byte, error) {
	value, err := d.fixed(1)
	if err != nil {
		return 0, err
	}
	return value[0], nil
}

func (d *registrySnapshotDecoder) uint64() (uint64, error) {
	value, err := d.fixed(8)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(value), nil
}

func (d *registrySnapshotDecoder) float64() (float64, error) {
	value, err := d.uint64()
	if err != nil {
		return 0, err
	}
	return math.Float64frombits(value), nil
}

func (d *registrySnapshotDecoder) uvarint() (uint64, error) {
	value, length := binary.Uvarint(d.data[d.offset:])
	switch {
	case length == 0:
		return 0, fmt.Errorf("%w: truncated varint", ErrRegistrySnapshotMalformed)
	case length < 0:
		return 0, fmt.Errorf("%w: overflow varint", ErrRegistrySnapshotMalformed)
	default:
		d.offset += length
		return value, nil
	}
}

func (d *registrySnapshotDecoder) string(maxBytes int64) (string, error) {
	length, err := d.uvarint()
	if err != nil {
		return "", err
	}
	if length > uint64(math.MaxInt) || maxBytes > 0 && length > uint64(maxBytes) {
		return "", ErrRegistrySnapshotLimit
	}
	value, err := d.fixed(int(length))
	if err != nil {
		return "", err
	}
	if !utf8.Valid(value) {
		return "", fmt.Errorf("%w: invalid UTF-8 string", ErrRegistrySnapshotMalformed)
	}
	if len(value) == 0 {
		return "", nil
	}
	// The view is valid only while decode owns data. Family names are cloned by
	// prepareFamily, labels are copied into labelArena by Finish, and public
	// metadata is cloned before the wire buffer becomes unreachable.
	return unsafe.String(unsafe.SliceData(value), len(value)), nil
}

func (d *registrySnapshotDecoder) remaining() int {
	return len(d.data) - d.offset
}

func (d *registrySnapshotDecoder) builderError(err error) error {
	if errors.Is(err, ErrSnapshotLimit) {
		return ErrRegistrySnapshotLimit
	}
	for _, sentinel := range [...]error{
		ErrInvalidMetricName,
		ErrInvalidLabels,
		ErrLabelConflict,
		ErrDuplicateSeries,
		ErrMetricTypeConflict,
		ErrMalformedHistogram,
		ErrUnsupportedSummary,
	} {
		if errors.Is(err, sentinel) {
			return fmt.Errorf("%w: %w", ErrRegistrySnapshotMalformed, sentinel)
		}
	}
	return ErrRegistrySnapshotMalformed
}

func registrySnapshotMetricTypeToWire(metricType MetricType) (byte, bool) {
	switch metricType {
	case Counter:
		return registrySnapshotWireCounter, true
	case Gauge:
		return registrySnapshotWireGauge, true
	case Histogram:
		return registrySnapshotWireHistogram, true
	default:
		return 0, false
	}
}

func registrySnapshotMetricTypeFromWire(wireType byte) (MetricType, bool) {
	switch wireType {
	case registrySnapshotWireCounter:
		return Counter, true
	case registrySnapshotWireGauge:
		return Gauge, true
	case registrySnapshotWireHistogram:
		return Histogram, true
	default:
		return 0, false
	}
}

func normalizeRegistrySnapshotDecodeLimits(limits DecodeLimits) (DecodeLimits, error) {
	defaults := DefaultDecodeLimits()
	values := []*int64{
		&limits.MaxWireBytes,
		&limits.MaxDecodedBytes,
		&limits.MaxStringBytes,
		&limits.MaxFamilies,
		&limits.MaxSeries,
		&limits.MaxTotalLabels,
		&limits.MaxLabelsPerSeries,
		&limits.MaxTotalLabelBytes,
		&limits.MaxLabelBytesPerSeries,
		&limits.MaxSingleLabelBytes,
		&limits.MaxHistogramBucketsPerSeries,
		&limits.MaxTotalHistogramBuckets,
		&limits.MaxExpandedSeries,
	}
	defaultValues := []int64{
		defaults.MaxWireBytes,
		defaults.MaxDecodedBytes,
		defaults.MaxStringBytes,
		defaults.MaxFamilies,
		defaults.MaxSeries,
		defaults.MaxTotalLabels,
		defaults.MaxLabelsPerSeries,
		defaults.MaxTotalLabelBytes,
		defaults.MaxLabelBytesPerSeries,
		defaults.MaxSingleLabelBytes,
		defaults.MaxHistogramBucketsPerSeries,
		defaults.MaxTotalHistogramBuckets,
		defaults.MaxExpandedSeries,
	}
	for i, value := range values {
		if *value < 0 {
			return DecodeLimits{}, fmt.Errorf("%w: field %d is negative", ErrRegistrySnapshotInvalidLimits, i)
		}
		if *value == 0 {
			*value = defaultValues[i]
		}
	}
	if limits.MaxWireBytes == math.MaxInt64 {
		return DecodeLimits{}, fmt.Errorf("%w: MaxWireBytes is too large", ErrRegistrySnapshotInvalidLimits)
	}
	return limits, nil
}

func normalizedInt64ToInt(value int64) int {
	if value > int64(math.MaxInt) {
		return math.MaxInt
	}
	return int(value)
}
