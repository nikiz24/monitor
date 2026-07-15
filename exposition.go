package monitor

import (
	"compress/gzip"
	"fmt"
	"io"
	"math"
	"unicode/utf8"
	"unsafe"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

const (
	// MetricFamilyToText uses a pooled 4 KiB bufio.Writer when its destination
	// only implements io.Writer. Leave additional room for the encoder shell.
	expositionEncoderWorkingEstimate = int64(8 << 10)
	// Go's default flate compressor owns a 64 KiB window, hash tables, tokens,
	// and Huffman state. The total live working set is below this fixed charge.
	gzipWorkingMemoryEstimate = int64(1 << 20)
	// The DTO is built in fixed-size slices. This covers allocation headers,
	// protobuf scalar pointees, and allocator size-class rounding.
	familyDTOAllocationPadding = int64(64 << 10)
	maxPrometheusFloatBytes    = int64(24)
	flateBlockInputBytes       = int64(16 << 10)
	gzipFramingAllowance       = int64(64)
)

type expositionEncoder interface {
	Encode(*dto.MetricFamily) error
	Close() error
}

type expositionWriteCloser interface {
	io.Writer
	io.Closer
}

type expositionOps struct {
	newEncoder    func(io.Writer) (expositionEncoder, error)
	newGzipWriter func(io.Writer) (expositionWriteCloser, error)
}

var defaultExpositionOps = expositionOps{
	newEncoder: func(writer io.Writer) (expositionEncoder, error) {
		// Canonical validation has already enforced legacy metric and label
		// names. Disabling name escaping avoids expfmt constructing a second
		// family-sized metric pointer slice; label values are still escaped by
		// MetricFamilyToText itself.
		format := expfmt.NewFormat(expfmt.TypeTextPlain).WithEscapingScheme(model.NoEscaping)
		encoder := expfmt.NewEncoder(writer, format)
		closer, ok := encoder.(expfmt.Closer)
		if !ok {
			return nil, fmt.Errorf("prometheus text encoder does not implement Close")
		}
		return struct {
			expfmt.Encoder
			expfmt.Closer
		}{Encoder: encoder, Closer: closer}, nil
	},
	newGzipWriter: func(writer io.Writer) (expositionWriteCloser, error) {
		return gzip.NewWriterLevel(writer, gzip.DefaultCompression)
	},
}

type expositionPlan struct {
	textCapacity    int64
	gzipCapacity    int64
	dtoWorkingBytes int64
	requiredBytes   int64
}

// fixedPayloadBuffer never grows. Its capacity is charged before allocation,
// and the retained payload exposes that same backing without a second copy.
type fixedPayloadBuffer struct {
	backing []byte
	length  int
}

func newFixedPayloadBuffer(capacity int64) (*fixedPayloadBuffer, error) {
	if capacity < 0 || capacity > int64(math.MaxInt) {
		return nil, ErrSnapshotLimit
	}
	return &fixedPayloadBuffer{backing: make([]byte, int(capacity))}, nil
}

func (b *fixedPayloadBuffer) Write(payload []byte) (int, error) {
	if len(payload) > len(b.backing)-b.length {
		return 0, ErrSnapshotLimit
	}
	copy(b.backing[b.length:], payload)
	b.length += len(payload)
	return len(payload), nil
}

func (b *fixedPayloadBuffer) payload() []byte {
	return b.backing[:b.length]
}

func encodeExposition(snapshot *snapshot, maxBytes int64) error {
	return encodeExpositionWithOps(snapshot, maxBytes, defaultExpositionOps)
}

func encodeExpositionWithOps(snapshot *snapshot, maxBytes int64, ops expositionOps) (err error) {
	if snapshot == nil {
		return fmt.Errorf("encode Prometheus exposition: nil snapshot")
	}
	// Re-encoding must never retain an earlier successful payload or a partial
	// replacement, regardless of which stage fails.
	snapshot.textPayload = nil
	snapshot.gzipPayload = nil
	defer func() {
		if err != nil {
			snapshot.textPayload = nil
			snapshot.gzipPayload = nil
		}
	}()

	plan, err := planExposition(snapshot, maxBytes)
	if err != nil {
		return err
	}
	text, err := newFixedPayloadBuffer(plan.textCapacity)
	if err != nil {
		return err
	}
	if ops.newEncoder == nil {
		return fmt.Errorf("encode Prometheus exposition: nil encoder factory")
	}
	encoder, err := ops.newEncoder(text)
	if err != nil {
		return fmt.Errorf("create Prometheus text encoder: %w", err)
	}
	if encoder == nil {
		return fmt.Errorf("create Prometheus text encoder: nil encoder")
	}
	for familyIndex := range snapshot.Families {
		if err := encodeSnapshotFamily(encoder, snapshot, familyIndex); err != nil {
			_ = encoder.Close()
			return err
		}
	}
	if err := encoder.Close(); err != nil {
		return fmt.Errorf("close Prometheus text encoder: %w", err)
	}

	compressed, err := newFixedPayloadBuffer(plan.gzipCapacity)
	if err != nil {
		return err
	}
	if ops.newGzipWriter == nil {
		return fmt.Errorf("encode Prometheus exposition: nil gzip factory")
	}
	compressor, err := ops.newGzipWriter(compressed)
	if err != nil {
		return fmt.Errorf("create gzip encoder: %w", err)
	}
	if compressor == nil {
		return fmt.Errorf("create gzip encoder: nil writer")
	}
	written, writeErr := compressor.Write(text.payload())
	closeErr := compressor.Close()
	if writeErr == nil && written != len(text.payload()) {
		writeErr = io.ErrShortWrite
	}
	if writeErr != nil {
		return fmt.Errorf("write gzip payload: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close gzip encoder: %w", closeErr)
	}

	snapshot.textPayload = text.payload()
	snapshot.gzipPayload = compressed.payload()
	return nil
}

func encodeSnapshotFamily(encoder expositionEncoder, snapshot *snapshot, familyIndex int) error {
	family, err := snapshotFamilyDTO(snapshot, familyIndex)
	if err != nil {
		return err
	}
	if err := encoder.Encode(family); err != nil {
		return fmt.Errorf("encode Prometheus family %q: %w", family.GetName(), err)
	}
	return nil
}

func planExposition(snapshot *snapshot, maxBytes int64) (expositionPlan, error) {
	if maxBytes <= 0 || snapshot.EstimatedBytes < 0 || snapshot.EstimatedBytes > maxBytes {
		return expositionPlan{}, ErrSnapshotLimit
	}
	textCapacity, dtoWorkingBytes, err := validateAndEstimateExposition(snapshot)
	if err != nil {
		return expositionPlan{}, err
	}
	gzipCapacity, ok := gzipPayloadCapacity(textCapacity)
	if !ok {
		return expositionPlan{}, ErrSnapshotLimit
	}
	retained, ok := addEstimate(snapshot.EstimatedBytes, textCapacity)
	if !ok {
		return expositionPlan{}, ErrSnapshotLimit
	}
	retained, ok = addEstimate(retained, gzipCapacity)
	if !ok {
		return expositionPlan{}, ErrSnapshotLimit
	}
	textPeak, ok := addEstimate(snapshot.EstimatedBytes, textCapacity)
	if !ok {
		return expositionPlan{}, ErrSnapshotLimit
	}
	textPeak, ok = addEstimate(textPeak, dtoWorkingBytes)
	if !ok {
		return expositionPlan{}, ErrSnapshotLimit
	}
	textPeak, ok = addEstimate(textPeak, expositionEncoderWorkingEstimate)
	if !ok {
		return expositionPlan{}, ErrSnapshotLimit
	}
	gzipPeak, ok := addEstimate(retained, gzipWorkingMemoryEstimate)
	if !ok {
		return expositionPlan{}, ErrSnapshotLimit
	}
	required := max(retained, max(textPeak, gzipPeak))
	if required > maxBytes || textCapacity > int64(math.MaxInt) || gzipCapacity > int64(math.MaxInt) {
		return expositionPlan{}, ErrSnapshotLimit
	}
	return expositionPlan{
		textCapacity:    textCapacity,
		gzipCapacity:    gzipCapacity,
		dtoWorkingBytes: dtoWorkingBytes,
		requiredBytes:   required,
	}, nil
}

func validateAndEstimateExposition(snapshot *snapshot) (textCapacity, maxDTOBytes int64, err error) {
	commonBody, commonPairs, err := validateExpositionLabels(snapshot.CommonLabels, true)
	if err != nil {
		return 0, 0, err
	}
	expectedSampleStart := uint64(0)
	previousFamilyName := ""
	for familyIndex := range snapshot.Families {
		family := snapshot.Families[familyIndex]
		if !validPrometheusName(family.Name, true) {
			return 0, 0, fmt.Errorf("%w: snapshot family %d name %q", ErrInvalidMetricName, familyIndex, family.Name)
		}
		if familyIndex > 0 && family.Name <= previousFamilyName {
			return 0, 0, fmt.Errorf("malformed snapshot: family %q is not in strict name order", family.Name)
		}
		previousFamilyName = family.Name
		if _, err := dtoType(family.MetricType); err != nil {
			return 0, 0, err
		}
		start := uint64(family.SampleStart)
		count := uint64(family.SampleCount)
		end := start + count
		if count == 0 || start != expectedSampleStart || end < start || end > uint64(len(snapshot.Samples)) {
			return 0, 0, fmt.Errorf("malformed snapshot: family %q sample range [%d,%d) for %d samples", family.Name, start, end, len(snapshot.Samples))
		}
		expectedSampleStart = end

		familyText, ok := addEstimate(int64(len("# TYPE ")), int64(len(family.Name)))
		if !ok {
			return 0, 0, ErrSnapshotLimit
		}
		familyText, ok = addEstimate(familyText, int64(len(" histogram\n")))
		if !ok {
			return 0, 0, ErrSnapshotLimit
		}
		familyLabelPairs := int64(0)
		var previousLabels []snapshotLabel
		for sampleIndex := start; sampleIndex < end; sampleIndex++ {
			sample := snapshot.Samples[sampleIndex]
			labelStart := uint64(sample.LabelStart)
			labelEnd := labelStart + uint64(sample.LabelCount)
			if labelEnd < labelStart || labelEnd > uint64(len(snapshot.Labels)) {
				return 0, 0, fmt.Errorf("malformed snapshot: sample %d label range [%d,%d) for %d labels", sampleIndex, labelStart, labelEnd, len(snapshot.Labels))
			}
			labels := snapshot.Labels[labelStart:labelEnd]
			labelBody, labelPairs, err := validateExpositionLabels(labels, false)
			if err != nil {
				return 0, 0, fmt.Errorf("sample %d: %w", sampleIndex, err)
			}
			if err := validateCommonLabelConflicts(snapshot.CommonLabels, labels); err != nil {
				return 0, 0, fmt.Errorf("sample %d: %w", sampleIndex, err)
			}
			if sampleIndex > start {
				order := compareSnapshotLabels(previousLabels, labels)
				if order == 0 {
					return 0, 0, fmt.Errorf("%w: family %q sample %d", ErrDuplicateSeries, family.Name, sampleIndex)
				}
				if order > 0 {
					return 0, 0, fmt.Errorf("malformed snapshot: family %q samples are not in label order", family.Name)
				}
			}
			previousLabels = labels

			combinedBody, ok := addEstimate(commonBody, labelBody)
			if !ok {
				return 0, 0, ErrSnapshotLimit
			}
			combinedPairs, ok := addEstimate(commonPairs, labelPairs)
			if !ok {
				return 0, 0, ErrSnapshotLimit
			}
			familyLabelPairs, ok = addEstimate(familyLabelPairs, combinedPairs)
			if !ok {
				return 0, 0, ErrSnapshotLimit
			}
			baseLabelSection := combinedBody
			if combinedPairs > 0 {
				baseLabelSection, ok = addEstimate(baseLabelSection, 1)
				if !ok {
					return 0, 0, ErrSnapshotLimit
				}
			}
			switch family.MetricType {
			case Counter, Gauge:
				if sample.Histogram != nil {
					return 0, 0, fmt.Errorf("malformed snapshot: scalar family %q sample %d has histogram data", family.Name, sampleIndex)
				}
				lineBytes, ok := scalarSampleTextCapacity(int64(len(family.Name)), baseLabelSection)
				if !ok {
					return 0, 0, ErrSnapshotLimit
				}
				familyText, ok = addEstimate(familyText, lineBytes)
				if !ok {
					return 0, 0, ErrSnapshotLimit
				}
			case Histogram:
				bucketCount, _, err := validateAndEstimateSnapshotHistogram(sample.Histogram)
				if err != nil {
					return 0, 0, fmt.Errorf("family %q sample %d: %w", family.Name, sampleIndex, err)
				}
				histogramBytes, ok := histogramSampleTextCapacity(int64(len(family.Name)), baseLabelSection, combinedBody, int64(bucketCount))
				if !ok {
					return 0, 0, ErrSnapshotLimit
				}
				familyText, ok = addEstimate(familyText, histogramBytes)
				if !ok {
					return 0, 0, ErrSnapshotLimit
				}
			}
		}
		textCapacity, ok = addEstimate(textCapacity, familyText)
		if !ok {
			return 0, 0, ErrSnapshotLimit
		}
		dtoBytes, ok := familyDTOWorkingEstimate(int64(family.SampleCount), familyLabelPairs, family.MetricType)
		if !ok {
			return 0, 0, ErrSnapshotLimit
		}
		maxDTOBytes = max(maxDTOBytes, dtoBytes)
	}
	if expectedSampleStart != uint64(len(snapshot.Samples)) {
		return 0, 0, fmt.Errorf("malformed snapshot: families cover %d of %d samples", expectedSampleStart, len(snapshot.Samples))
	}
	return textCapacity, maxDTOBytes, nil
}

func validateExpositionLabels(labels []snapshotLabel, common bool) (bodyBytes, pairCount int64, err error) {
	previousName := ""
	for index := range labels {
		label := labels[index]
		if !validPrometheusName(label.Name, false) {
			return 0, 0, fmt.Errorf("%w: invalid label name %q", ErrInvalidLabels, label.Name)
		}
		if !utf8.ValidString(label.Value) {
			return 0, 0, fmt.Errorf("%w: label %q has an invalid UTF-8 value", ErrInvalidLabels, label.Name)
		}
		if index > 0 && label.Name <= previousName {
			return 0, 0, fmt.Errorf("%w: duplicate or unsorted label %q", ErrLabelConflict, label.Name)
		}
		previousName = label.Name
		if label.Name == "__name__" || label.Name == "le" || label.Name == "quantile" || !common && isReservedLabel(label.Name) {
			return 0, 0, fmt.Errorf("%w: label %q is reserved", ErrLabelConflict, label.Name)
		}
		escapedValueBound, ok := multiplyEstimate(int64(len(label.Value)), 2)
		if !ok {
			return 0, 0, ErrSnapshotLimit
		}
		pairBytes, ok := addEstimate(int64(len(label.Name)), escapedValueBound)
		if !ok {
			return 0, 0, ErrSnapshotLimit
		}
		// Separator, equals, two quotes. The final brace is charged once by
		// the caller when at least one label is present.
		pairBytes, ok = addEstimate(pairBytes, 4)
		if !ok {
			return 0, 0, ErrSnapshotLimit
		}
		bodyBytes, ok = addEstimate(bodyBytes, pairBytes)
		if !ok {
			return 0, 0, ErrSnapshotLimit
		}
		pairCount++
	}
	return bodyBytes, pairCount, nil
}

func validateCommonLabelConflicts(common, labels []snapshotLabel) error {
	commonIndex := 0
	labelIndex := 0
	for commonIndex < len(common) && labelIndex < len(labels) {
		switch {
		case common[commonIndex].Name < labels[labelIndex].Name:
			commonIndex++
		case common[commonIndex].Name > labels[labelIndex].Name:
			labelIndex++
		default:
			return fmt.Errorf("%w: duplicate label %q", ErrLabelConflict, common[commonIndex].Name)
		}
	}
	return nil
}

func scalarSampleTextCapacity(nameBytes, labelSectionBytes int64) (int64, bool) {
	lineBytes, ok := addEstimate(nameBytes, labelSectionBytes)
	if !ok {
		return 0, false
	}
	// Space, float, newline.
	return addEstimate(lineBytes, maxPrometheusFloatBytes+2)
}

func histogramSampleTextCapacity(nameBytes, baseLabelSection, labelBody, finiteBuckets int64) (int64, bool) {
	// Histogram encoding always adds le="..." and always has braces. The
	// additional pair uses a separator, `le="`, a float, and the closing quote;
	// one more byte closes the label set.
	bucketLabels, ok := addEstimate(labelBody, int64(len("le"))+maxPrometheusFloatBytes+5)
	if !ok {
		return 0, false
	}
	bucketLine, ok := scalarSampleTextCapacity(nameBytes+int64(len("_bucket")), bucketLabels)
	if !ok {
		return 0, false
	}
	bucketLines, ok := multiplyEstimate(finiteBuckets+1, bucketLine)
	if !ok {
		return 0, false
	}
	sumLine, ok := scalarSampleTextCapacity(nameBytes+int64(len("_sum")), baseLabelSection)
	if !ok {
		return 0, false
	}
	countLine, ok := scalarSampleTextCapacity(nameBytes+int64(len("_count")), baseLabelSection)
	if !ok {
		return 0, false
	}
	total, ok := addEstimate(bucketLines, sumLine)
	if !ok {
		return 0, false
	}
	return addEstimate(total, countLine)
}

func familyDTOWorkingEstimate(sampleCount, labelPairCount int64, metricType MetricType) (int64, bool) {
	bytes := familyDTOAllocationPadding + int64(unsafe.Sizeof(dto.MetricFamily{}))
	perSample := int64(unsafe.Sizeof((*dto.Metric)(nil))) + int64(unsafe.Sizeof(dto.Metric{}))
	switch metricType {
	case Counter:
		perSample += int64(unsafe.Sizeof(dto.Counter{})) + int64(unsafe.Sizeof(float64(0)))
	case Gauge:
		perSample += int64(unsafe.Sizeof(dto.Gauge{})) + int64(unsafe.Sizeof(float64(0)))
	case Histogram:
		// Histogram DTOs are immutable canonical storage and are not copied.
	default:
		return 0, false
	}
	sampleBytes, ok := multiplyEstimate(sampleCount, perSample)
	if !ok {
		return 0, false
	}
	bytes, ok = addEstimate(bytes, sampleBytes)
	if !ok {
		return 0, false
	}
	perPair := int64(unsafe.Sizeof((*dto.LabelPair)(nil))) + int64(unsafe.Sizeof(dto.LabelPair{}))
	pairBytes, ok := multiplyEstimate(labelPairCount, perPair)
	if !ok {
		return 0, false
	}
	return addEstimate(bytes, pairBytes)
}

// gzipPayloadCapacity follows Go's compress/flate block selection. A full
// block contains at least 16,384 input bytes (one byte per token), and flate
// chooses a stored block whenever Huffman output would exceed input+5 bytes.
// The fixed allowance covers the final block padding plus the 10-byte gzip
// header and 8-byte trailer. The encoder is given one Write and no Flush, so
// callers cannot introduce additional short blocks.
func gzipPayloadCapacity(textCapacity int64) (int64, bool) {
	if textCapacity < 0 {
		return 0, false
	}
	blocks := int64(0)
	if textCapacity > 0 {
		var ok bool
		blocks, ok = addEstimate(textCapacity, flateBlockInputBytes-1)
		if !ok {
			return 0, false
		}
		blocks /= flateBlockInputBytes
	}
	blockOverhead, ok := multiplyEstimate(blocks, 5)
	if !ok {
		return 0, false
	}
	capacity, ok := addEstimate(textCapacity, blockOverhead)
	if !ok {
		return 0, false
	}
	return addEstimate(capacity, gzipFramingAllowance)
}

func snapshotFamilyDTO(snapshot *snapshot, familyIndex int) (*dto.MetricFamily, error) {
	if snapshot == nil || familyIndex < 0 || familyIndex >= len(snapshot.Families) {
		return nil, fmt.Errorf("malformed snapshot: family index %d out of range", familyIndex)
	}
	family := &snapshot.Families[familyIndex]
	metricType, err := dtoType(family.MetricType)
	if err != nil {
		return nil, err
	}
	start := int(family.SampleStart)
	count := int(family.SampleCount)
	if start < 0 || count <= 0 || start > len(snapshot.Samples)-count {
		return nil, fmt.Errorf("malformed snapshot: family %q sample range", family.Name)
	}
	totalLabelPairs := 0
	for sampleIndex := start; sampleIndex < start+count; sampleIndex++ {
		sample := snapshot.Samples[sampleIndex]
		if len(snapshot.CommonLabels) > math.MaxInt-int(sample.LabelCount) ||
			totalLabelPairs > math.MaxInt-len(snapshot.CommonLabels)-int(sample.LabelCount) {
			return nil, ErrSnapshotLimit
		}
		totalLabelPairs += len(snapshot.CommonLabels) + int(sample.LabelCount)
	}

	metricFamily := &dto.MetricFamily{Name: &family.Name, Type: &metricType}
	metrics := make([]dto.Metric, count)
	metricPointers := make([]*dto.Metric, count)
	pairs := make([]dto.LabelPair, totalLabelPairs)
	pairPointers := make([]*dto.LabelPair, totalLabelPairs)
	values := make([]float64, 0)
	counters := make([]dto.Counter, 0)
	gauges := make([]dto.Gauge, 0)
	switch family.MetricType {
	case Counter:
		values = make([]float64, count)
		counters = make([]dto.Counter, count)
	case Gauge:
		values = make([]float64, count)
		gauges = make([]dto.Gauge, count)
	case Histogram:
	default:
		return nil, fmt.Errorf("unsupported metric type %d", family.MetricType)
	}

	pairOffset := 0
	for relativeIndex := 0; relativeIndex < count; relativeIndex++ {
		sample := snapshot.Samples[start+relativeIndex]
		labelStart := int(sample.LabelStart)
		labelCount := int(sample.LabelCount)
		if labelStart < 0 || labelCount < 0 || labelStart > len(snapshot.Labels)-labelCount {
			return nil, fmt.Errorf("malformed snapshot: sample %d label range", start+relativeIndex)
		}
		sampleLabels := snapshot.Labels[labelStart : labelStart+labelCount]
		metricLabelStart := pairOffset
		commonIndex := 0
		sampleLabelIndex := 0
		for commonIndex < len(snapshot.CommonLabels) || sampleLabelIndex < len(sampleLabels) {
			var label *snapshotLabel
			if sampleLabelIndex >= len(sampleLabels) || commonIndex < len(snapshot.CommonLabels) && snapshot.CommonLabels[commonIndex].Name < sampleLabels[sampleLabelIndex].Name {
				label = &snapshot.CommonLabels[commonIndex]
				commonIndex++
			} else {
				label = &sampleLabels[sampleLabelIndex]
				sampleLabelIndex++
			}
			pairs[pairOffset] = dto.LabelPair{Name: &label.Name, Value: &label.Value}
			pairPointers[pairOffset] = &pairs[pairOffset]
			pairOffset++
		}
		metrics[relativeIndex].Label = pairPointers[metricLabelStart:pairOffset:pairOffset]
		switch family.MetricType {
		case Counter:
			values[relativeIndex] = sample.Value
			counters[relativeIndex].Value = &values[relativeIndex]
			metrics[relativeIndex].Counter = &counters[relativeIndex]
		case Gauge:
			values[relativeIndex] = sample.Value
			gauges[relativeIndex].Value = &values[relativeIndex]
			metrics[relativeIndex].Gauge = &gauges[relativeIndex]
		case Histogram:
			if sample.Histogram == nil {
				return nil, fmt.Errorf("malformed snapshot: histogram family %q sample %d is nil", family.Name, start+relativeIndex)
			}
			metrics[relativeIndex].Histogram = sample.Histogram
		}
		metricPointers[relativeIndex] = &metrics[relativeIndex]
	}
	metricFamily.Metric = metricPointers
	return metricFamily, nil
}

func dtoType(metricType MetricType) (dto.MetricType, error) {
	switch metricType {
	case Counter:
		return dto.MetricType_COUNTER, nil
	case Gauge:
		return dto.MetricType_GAUGE, nil
	case Histogram:
		return dto.MetricType_HISTOGRAM, nil
	case Summary:
		return 0, ErrUnsupportedSummary
	default:
		return 0, fmt.Errorf("unsupported metric type %d", metricType)
	}
}
