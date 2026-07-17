package monitor

import (
	"bytes"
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
	familyDTOAllocationPadding  = int64(64 << 10)
	payloadCompactionPadding    = int64(64 << 10)
	maxPrometheusFloatBytes     = int64(24)
	flateBlockInputBytes        = int64(16 << 10)
	gzipFramingAllowance        = int64(64)
	expositionFamilyChunkSeries = 10_000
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
	validateCanonical func(*snapshot) error
	newEncoder        func(io.Writer) (expositionEncoder, error)
	newGzipWriter     func(io.Writer) (expositionWriteCloser, error)
}

var defaultExpositionOps = expositionOps{
	validateCanonical: validateCanonicalSnapshot,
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
	dtoWorkspace    familyDTOWorkspacePlan
}

type familyDTOWorkspacePlan struct {
	metricCapacity       int
	labelPairCapacity    int
	labelPointerCapacity int
	counterCapacity      int
	gaugeCapacity        int
	workingBytes         int64
}

type familyDTOWorkspace struct {
	family         dto.MetricFamily
	metricType     dto.MetricType
	metrics        []dto.Metric
	metricPointers []*dto.Metric
	labelPairs     []dto.LabelPair
	labelPointers  []*dto.LabelPair
	counters       []dto.Counter
	gauges         []dto.Gauge
}

// fixedPayloadBuffer never grows. Its capacity is charged before allocation,
// and the retained payload exposes that same backing without a second copy.
type fixedPayloadBuffer struct {
	backing []byte
	length  int
}

// expositionMetadataWriter removes the duplicate TYPE line emitted when one
// metric family is encoded in multiple bounded DTO chunks.
type expositionMetadataWriter struct {
	writer               io.Writer
	filterMetadata       bool
	droppingMetadataLine bool
	prefix               [len("# HELP ")]byte
	prefixLength         int
	prefixOffset         int
	pendingPrefix        bool
}

func (w *expositionMetadataWriter) beginChunk(dropMetadata bool) {
	w.filterMetadata = dropMetadata
	w.droppingMetadataLine = false
	w.prefixLength = 0
	w.prefixOffset = 0
	w.pendingPrefix = false
}

func (w *expositionMetadataWriter) Write(payload []byte) (int, error) {
	consumed := 0
	if w.pendingPrefix {
		if err := w.flushPendingPrefix(); err != nil {
			return 0, err
		}
	}
	bufferedBeforeCall := w.prefixLength
	for consumed < len(payload) {
		if !w.filterMetadata {
			written, err := writeExpositionPayload(w.writer, payload[consumed:])
			return consumed + written, err
		}
		if w.droppingMetadataLine {
			newline := bytes.IndexByte(payload[consumed:], '\n')
			if newline < 0 {
				return len(payload), nil
			}
			consumed += newline + 1
			w.droppingMetadataLine = false
			bufferedBeforeCall = 0
			continue
		}
		if w.prefixLength == 0 && payload[consumed] != '#' {
			w.filterMetadata = false
			continue
		}

		w.prefix[w.prefixLength] = payload[consumed]
		w.prefixLength++
		consumed++
		possible, complete := expositionMetadataPrefix(w.prefix[:w.prefixLength])
		if complete {
			w.prefixLength = 0
			bufferedBeforeCall = 0
			w.droppingMetadataLine = true
			continue
		}
		if possible {
			continue
		}

		prefixCurrentBytes := w.prefixLength - bufferedBeforeCall
		currentConsumedBeforePrefix := consumed - prefixCurrentBytes
		if bufferedBeforeCall > 0 {
			w.prefixLength = bufferedBeforeCall
			w.prefixOffset = 0
			w.pendingPrefix = true
			if err := w.flushPendingPrefix(); err != nil {
				return currentConsumedBeforePrefix, err
			}
		} else {
			w.prefixLength = 0
			w.filterMetadata = false
		}
		consumed = currentConsumedBeforePrefix
		bufferedBeforeCall = 0
	}
	return len(payload), nil
}

func (w *expositionMetadataWriter) flushPendingPrefix() error {
	written, err := writeExpositionPayload(w.writer, w.prefix[w.prefixOffset:w.prefixLength])
	w.prefixOffset += written
	if w.prefixOffset == w.prefixLength {
		w.prefixLength = 0
		w.prefixOffset = 0
		w.pendingPrefix = false
		w.filterMetadata = false
	}
	return err
}

func expositionMetadataPrefix(prefix []byte) (possible, complete bool) {
	for _, metadata := range [...]string{"# HELP ", "# TYPE "} {
		if len(prefix) <= len(metadata) && bytes.Equal(prefix, []byte(metadata[:len(prefix)])) {
			possible = true
			if len(prefix) == len(metadata) {
				complete = true
			}
		}
	}
	return possible, complete
}

func writeExpositionPayload(writer io.Writer, payload []byte) (int, error) {
	written, err := writer.Write(payload)
	if written < 0 || written > len(payload) {
		return 0, io.ErrShortWrite
	}
	if err == nil && written != len(payload) {
		err = io.ErrShortWrite
	}
	return written, err
}

func newFixedPayloadBuffer(capacity int64) (*fixedPayloadBuffer, error) {
	if capacity < 0 || capacity > int64(math.MaxInt) || uint64(capacity) >= runtimeAllocationLimitBytes() {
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

	plan, err := planExpositionWithValidator(snapshot, maxBytes, ops.validateCanonical)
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
	metadataWriter := &expositionMetadataWriter{writer: text}
	encoder, err := ops.newEncoder(metadataWriter)
	if err != nil {
		return fmt.Errorf("create Prometheus text encoder: %w", err)
	}
	if encoder == nil {
		return fmt.Errorf("create Prometheus text encoder: nil encoder")
	}
	workspace := newFamilyDTOWorkspace(plan.dtoWorkspace)
	for familyIndex := range snapshot.Families {
		if err := encodeSnapshotFamilyChunksValidated(encoder, &workspace, snapshot, familyIndex, metadataWriter); err != nil {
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

	gzipPayload := compressed.payload()
	if shouldCompactGzipPayload(plan, maxBytes, gzipPayload) {
		compacted := make([]byte, len(gzipPayload))
		copy(compacted, gzipPayload)
		gzipPayload = compacted
	}
	snapshot.textPayload = text.payload()
	snapshot.gzipPayload = gzipPayload
	return nil
}

func shouldCompactGzipPayload(plan expositionPlan, maxBytes int64, payload []byte) bool {
	if len(payload) == cap(payload) {
		return false
	}
	peak, ok := addEstimate(plan.requiredBytes, int64(len(payload)))
	if !ok {
		return false
	}
	peak, ok = addEstimate(peak, payloadCompactionPadding)
	return ok && peak <= maxBytes
}

func encodeSnapshotFamily(encoder expositionEncoder, workspace *familyDTOWorkspace, snapshot *snapshot, familyIndex int) error {
	if err := validateCanonicalSnapshot(snapshot); err != nil {
		return err
	}
	return encodeSnapshotFamilyChunksValidated(encoder, workspace, snapshot, familyIndex, nil)
}

func encodeSnapshotFamilyChunks(encoder expositionEncoder, workspace *familyDTOWorkspace, snapshot *snapshot, familyIndex int, metadataWriter *expositionMetadataWriter) error {
	if err := validateCanonicalSnapshot(snapshot); err != nil {
		return err
	}
	return encodeSnapshotFamilyChunksValidated(encoder, workspace, snapshot, familyIndex, metadataWriter)
}

func encodeSnapshotFamilyChunksValidated(encoder expositionEncoder, workspace *familyDTOWorkspace, snapshot *snapshot, familyIndex int, metadataWriter *expositionMetadataWriter) error {
	if snapshot == nil || familyIndex < 0 || familyIndex >= len(snapshot.Families) {
		if workspace != nil {
			workspace.clear()
		}
		return fmt.Errorf("malformed snapshot: family index %d out of range", familyIndex)
	}
	familySampleCount := int(snapshot.Families[familyIndex].SampleCount)
	for offset := 0; offset < familySampleCount; offset += expositionFamilyChunkSeries {
		count := min(expositionFamilyChunkSeries, familySampleCount-offset)
		family, err := snapshotFamilyDTOChunkValidated(workspace, snapshot, familyIndex, offset, count)
		if err != nil {
			workspace.clear()
			return err
		}
		if metadataWriter != nil {
			metadataWriter.beginChunk(offset != 0)
		}
		encodeErr := encoder.Encode(family)
		familyName := family.GetName()
		workspace.clear()
		if encodeErr != nil {
			return fmt.Errorf("encode Prometheus family %q: %w", familyName, encodeErr)
		}
	}
	return nil
}

func planExposition(snapshot *snapshot, maxBytes int64) (expositionPlan, error) {
	return planExpositionWithValidator(snapshot, maxBytes, validateCanonicalSnapshot)
}

func planExpositionWithValidator(snapshot *snapshot, maxBytes int64, validate func(*snapshot) error) (expositionPlan, error) {
	if snapshot == nil {
		return expositionPlan{}, fmt.Errorf("malformed snapshot: nil canonical snapshot")
	}
	if maxBytes <= 0 || snapshot.EstimatedBytes < 0 || snapshot.EstimatedBytes > maxBytes {
		return expositionPlan{}, ErrSnapshotLimit
	}
	textCapacity, dtoWorkspace, err := validateAndEstimateExpositionWithValidator(snapshot, validate)
	if err != nil {
		return expositionPlan{}, err
	}
	dtoWorkingBytes := dtoWorkspace.workingBytes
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
		dtoWorkspace:    dtoWorkspace,
	}, nil
}

func validateCanonicalSnapshot(snapshot *snapshot) error {
	if snapshot == nil {
		return fmt.Errorf("malformed snapshot: nil canonical snapshot")
	}
	if err := validateSnapshotLabels(snapshot.CommonLabels, true); err != nil {
		return err
	}
	if err := validateCanonicalSourceLabelSets(snapshot); err != nil {
		return err
	}

	expectedSampleStart := uint64(0)
	previousFamilyName := ""
	for familyIndex := range snapshot.Families {
		family := snapshot.Families[familyIndex]
		if !validPrometheusName(family.Name, true) {
			return fmt.Errorf("%w: snapshot family %d name %q", ErrInvalidMetricName, familyIndex, family.Name)
		}
		if familyIndex > 0 && family.Name <= previousFamilyName {
			return fmt.Errorf("malformed snapshot: family %q is not in strict name order", family.Name)
		}
		previousFamilyName = family.Name
		if _, err := dtoType(family.MetricType); err != nil {
			return err
		}
		start := uint64(family.SampleStart)
		count := uint64(family.SampleCount)
		end := start + count
		if count == 0 || start != expectedSampleStart || end < start || end > uint64(len(snapshot.Samples)) {
			return fmt.Errorf("malformed snapshot: family %q sample range [%d,%d) for %d samples", family.Name, start, end, len(snapshot.Samples))
		}
		expectedSampleStart = end

		var previousSample snapshotSample
		hasPreviousSample := false
		for sampleIndex := start; sampleIndex < end; sampleIndex++ {
			sample := snapshot.Samples[sampleIndex]
			sourceLabels, err := snapshotSourceLabels(snapshot, sample.SourceLabelSetID)
			if err != nil {
				return fmt.Errorf("sample %d: %w", sampleIndex, err)
			}
			labelStart := uint64(sample.LabelStart)
			labelEnd := labelStart + uint64(sample.LabelCount)
			if labelEnd < labelStart || labelEnd > uint64(len(snapshot.Labels)) {
				return fmt.Errorf("malformed snapshot: sample %d label range [%d,%d) for %d labels", sampleIndex, labelStart, labelEnd, len(snapshot.Labels))
			}
			labels := snapshot.Labels[labelStart:labelEnd]
			if err := validateSnapshotLabels(labels, false); err != nil {
				return fmt.Errorf("sample %d: %w", sampleIndex, err)
			}
			if err := validateCommonLabelConflicts(snapshot.CommonLabels, labels); err != nil {
				return fmt.Errorf("sample %d: %w", sampleIndex, err)
			}
			if err := validateCommonLabelConflicts(sourceLabels, labels); err != nil {
				return fmt.Errorf("sample %d source labels: %w", sampleIndex, err)
			}
			if hasPreviousSample {
				order := comparePublishedSampleLabels(
					snapshot.CommonLabels, snapshot.SourceLabelSets, snapshot.SourceLabels, snapshot.Labels,
					previousSample, sample,
				)
				if order == 0 {
					return fmt.Errorf("%w: family %q sample %d", ErrDuplicateSeries, family.Name, sampleIndex)
				}
				if order > 0 {
					return fmt.Errorf("malformed snapshot: family %q samples are not in label order", family.Name)
				}
			}
			previousSample = sample
			hasPreviousSample = true

			switch family.MetricType {
			case Counter, Gauge:
				if sample.Histogram != nil {
					return fmt.Errorf("malformed snapshot: scalar family %q sample %d has histogram data", family.Name, sampleIndex)
				}
			case Histogram:
				if _, _, err := validateAndEstimateSnapshotHistogram(sample.Histogram); err != nil {
					return fmt.Errorf("family %q sample %d: %w", family.Name, sampleIndex, err)
				}
			}
		}
	}
	if expectedSampleStart != uint64(len(snapshot.Samples)) {
		return fmt.Errorf("malformed snapshot: families cover %d of %d samples", expectedSampleStart, len(snapshot.Samples))
	}
	return nil
}

func validateAndEstimateExposition(snapshot *snapshot) (textCapacity int64, dtoWorkspace familyDTOWorkspacePlan, err error) {
	return validateAndEstimateExpositionWithValidator(snapshot, validateCanonicalSnapshot)
}

func validateAndEstimateExpositionWithValidator(snapshot *snapshot, validate func(*snapshot) error) (textCapacity int64, dtoWorkspace familyDTOWorkspacePlan, err error) {
	if validate == nil {
		return 0, dtoWorkspace, fmt.Errorf("malformed snapshot: nil canonical validator")
	}
	if err := validate(snapshot); err != nil {
		return 0, dtoWorkspace, err
	}
	return estimateExpositionValidated(snapshot)
}

func estimateExpositionValidated(snapshot *snapshot) (textCapacity int64, dtoWorkspace familyDTOWorkspacePlan, err error) {
	commonBody, commonPairs, err := estimateValidatedExpositionLabels(snapshot.CommonLabels)
	if err != nil {
		return 0, dtoWorkspace, err
	}
	for familyIndex := range snapshot.Families {
		family := snapshot.Families[familyIndex]
		start := uint64(family.SampleStart)
		end := start + uint64(family.SampleCount)

		familyText, ok := addEstimate(int64(len("# TYPE ")), int64(len(family.Name)))
		if !ok {
			return 0, dtoWorkspace, ErrSnapshotLimit
		}
		familyText, ok = addEstimate(familyText, int64(len(" histogram\n")))
		if !ok {
			return 0, dtoWorkspace, ErrSnapshotLimit
		}
		chunkLabelPairs := int64(0)
		chunkSampleLabelPairs := int64(0)
		chunkSamples := 0
		for sampleIndex := start; sampleIndex < end; sampleIndex++ {
			sample := snapshot.Samples[sampleIndex]
			sourceLabels := publishedSourceLabels(snapshot.SourceLabelSets, snapshot.SourceLabels, sample.SourceLabelSetID)
			labelStart := uint64(sample.LabelStart)
			labelEnd := labelStart + uint64(sample.LabelCount)
			labels := snapshot.Labels[labelStart:labelEnd]
			labelBody, labelPairs, err := estimateValidatedExpositionLabels(labels)
			if err != nil {
				return 0, dtoWorkspace, err
			}

			sourceBody, sourcePairs, err := estimateValidatedExpositionLabels(sourceLabels)
			if err != nil {
				return 0, dtoWorkspace, err
			}
			combinedBody, ok := addEstimate(commonBody, sourceBody)
			if !ok {
				return 0, dtoWorkspace, ErrSnapshotLimit
			}
			combinedBody, ok = addEstimate(combinedBody, labelBody)
			if !ok {
				return 0, dtoWorkspace, ErrSnapshotLimit
			}
			combinedPairs, ok := addEstimate(commonPairs, sourcePairs)
			if !ok {
				return 0, dtoWorkspace, ErrSnapshotLimit
			}
			combinedPairs, ok = addEstimate(combinedPairs, labelPairs)
			if !ok {
				return 0, dtoWorkspace, ErrSnapshotLimit
			}
			chunkLabelPairs, ok = addEstimate(chunkLabelPairs, combinedPairs)
			if !ok {
				return 0, dtoWorkspace, ErrSnapshotLimit
			}
			chunkSampleLabelPairs, ok = addEstimate(chunkSampleLabelPairs, labelPairs)
			if !ok {
				return 0, dtoWorkspace, ErrSnapshotLimit
			}
			chunkSamples++
			baseLabelSection := combinedBody
			if combinedPairs > 0 {
				baseLabelSection, ok = addEstimate(baseLabelSection, 1)
				if !ok {
					return 0, dtoWorkspace, ErrSnapshotLimit
				}
			}
			switch family.MetricType {
			case Counter, Gauge:
				lineBytes, ok := scalarSampleTextCapacity(int64(len(family.Name)), baseLabelSection)
				if !ok {
					return 0, dtoWorkspace, ErrSnapshotLimit
				}
				familyText, ok = addEstimate(familyText, lineBytes)
				if !ok {
					return 0, dtoWorkspace, ErrSnapshotLimit
				}
			case Histogram:
				histogramBytes, ok := histogramSampleTextCapacity(int64(len(family.Name)), baseLabelSection, combinedBody, int64(len(sample.Histogram.Bucket)))
				if !ok {
					return 0, dtoWorkspace, ErrSnapshotLimit
				}
				familyText, ok = addEstimate(familyText, histogramBytes)
				if !ok {
					return 0, dtoWorkspace, ErrSnapshotLimit
				}
			}
			if chunkSamples == expositionFamilyChunkSeries || sampleIndex+1 == end {
				chunkPairStructs, ok := addEstimate(commonPairs, int64(len(snapshot.SourceLabels)))
				if !ok {
					return 0, dtoWorkspace, ErrSnapshotLimit
				}
				chunkPairStructs, ok = addEstimate(chunkPairStructs, chunkSampleLabelPairs)
				if !ok || chunkLabelPairs > int64(math.MaxInt) || chunkPairStructs > int64(math.MaxInt) {
					return 0, dtoWorkspace, ErrSnapshotLimit
				}
				dtoWorkspace.metricCapacity = max(dtoWorkspace.metricCapacity, chunkSamples)
				dtoWorkspace.labelPairCapacity = max(dtoWorkspace.labelPairCapacity, int(chunkPairStructs))
				dtoWorkspace.labelPointerCapacity = max(dtoWorkspace.labelPointerCapacity, int(chunkLabelPairs))
				switch family.MetricType {
				case Counter:
					dtoWorkspace.counterCapacity = max(dtoWorkspace.counterCapacity, chunkSamples)
				case Gauge:
					dtoWorkspace.gaugeCapacity = max(dtoWorkspace.gaugeCapacity, chunkSamples)
				}
				chunkLabelPairs = 0
				chunkSampleLabelPairs = 0
				chunkSamples = 0
			}
		}
		textCapacity, ok = addEstimate(textCapacity, familyText)
		if !ok {
			return 0, dtoWorkspace, ErrSnapshotLimit
		}
	}
	workingBytes, ok := familyDTOWorkspaceBytes(dtoWorkspace)
	if !ok {
		return 0, dtoWorkspace, ErrSnapshotLimit
	}
	dtoWorkspace.workingBytes = workingBytes
	return textCapacity, dtoWorkspace, nil
}

func validateCanonicalSourceLabelSets(snapshot *snapshot) error {
	expectedStart := uint64(0)
	for index, set := range snapshot.SourceLabelSets {
		start := uint64(set.LabelStart)
		end := start + uint64(set.LabelCount)
		if set.LabelCount == 0 || start != expectedStart || end < start || end > uint64(len(snapshot.SourceLabels)) {
			return fmt.Errorf("malformed snapshot: source label set %d range [%d,%d) for %d labels", index+1, start, end, len(snapshot.SourceLabels))
		}
		labels := snapshot.SourceLabels[start:end]
		if err := validateSnapshotLabels(labels, true); err != nil {
			return fmt.Errorf("source label set %d: %w", index+1, err)
		}
		if err := validateCommonLabelConflicts(snapshot.CommonLabels, labels); err != nil {
			return fmt.Errorf("source label set %d: %w", index+1, err)
		}
		expectedStart = end
	}
	if expectedStart != uint64(len(snapshot.SourceLabels)) {
		return fmt.Errorf("malformed snapshot: source label sets cover %d of %d labels", expectedStart, len(snapshot.SourceLabels))
	}
	return nil
}

func snapshotSourceLabels(snapshot *snapshot, id sourceLabelSetID) ([]snapshotLabel, error) {
	if id == 0 {
		return nil, nil
	}
	index := uint64(id - 1)
	if index >= uint64(len(snapshot.SourceLabelSets)) {
		return nil, fmt.Errorf("malformed snapshot: source label set ID %d out of range", id)
	}
	set := snapshot.SourceLabelSets[index]
	start := uint64(set.LabelStart)
	end := start + uint64(set.LabelCount)
	if end < start || end > uint64(len(snapshot.SourceLabels)) {
		return nil, fmt.Errorf("malformed snapshot: source label set ID %d range [%d,%d)", id, start, end)
	}
	return snapshot.SourceLabels[start:end], nil
}

func estimateValidatedExpositionLabels(labels []snapshotLabel) (bodyBytes, pairCount int64, err error) {
	for _, label := range labels {
		escapedValueBound, ok := multiplyEstimate(int64(len(label.Value)), 2)
		if !ok {
			return 0, 0, ErrSnapshotLimit
		}
		pairBytes, ok := addEstimate(int64(len(label.Name)), escapedValueBound)
		if !ok {
			return 0, 0, ErrSnapshotLimit
		}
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

func validateSnapshotLabels(labels []snapshotLabel, sdkOwned bool) error {
	previousName := ""
	for index := range labels {
		label := labels[index]
		if !validPrometheusName(label.Name, false) {
			return fmt.Errorf("%w: invalid label name %q", ErrInvalidLabels, label.Name)
		}
		if !utf8.ValidString(label.Value) {
			return fmt.Errorf("%w: label %q has an invalid UTF-8 value", ErrInvalidLabels, label.Name)
		}
		if index > 0 && label.Name <= previousName {
			return fmt.Errorf("%w: duplicate or unsorted label %q", ErrLabelConflict, label.Name)
		}
		previousName = label.Name
		if label.Name == "__name__" || label.Name == "le" || label.Name == "quantile" || !sdkOwned && isReservedLabel(label.Name) {
			return fmt.Errorf("%w: label %q is reserved", ErrLabelConflict, label.Name)
		}
	}
	return nil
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

func familyDTOWorkspaceBytes(plan familyDTOWorkspacePlan) (int64, bool) {
	bytes := familyDTOAllocationPadding + int64(unsafe.Sizeof(familyDTOWorkspace{}))
	slabs := []struct {
		capacity int
		size     int64
	}{
		{capacity: plan.metricCapacity, size: int64(unsafe.Sizeof(dto.Metric{}))},
		{capacity: plan.metricCapacity, size: int64(unsafe.Sizeof((*dto.Metric)(nil)))},
		{capacity: plan.labelPairCapacity, size: int64(unsafe.Sizeof(dto.LabelPair{}))},
		{capacity: plan.labelPointerCapacity, size: int64(unsafe.Sizeof((*dto.LabelPair)(nil)))},
		{capacity: plan.counterCapacity, size: int64(unsafe.Sizeof(dto.Counter{}))},
		{capacity: plan.gaugeCapacity, size: int64(unsafe.Sizeof(dto.Gauge{}))},
	}
	for _, slab := range slabs {
		if slab.capacity < 0 {
			return 0, false
		}
		slabBytes, ok := plannedAllocationBytes(slab.capacity, slab.size)
		if !ok {
			return 0, false
		}
		bytes, ok = addEstimate(bytes, slabBytes)
		if !ok {
			return 0, false
		}
	}
	return bytes, true
}

func newFamilyDTOWorkspace(plan familyDTOWorkspacePlan) familyDTOWorkspace {
	return familyDTOWorkspace{
		metrics:        make([]dto.Metric, 0, plan.metricCapacity),
		metricPointers: make([]*dto.Metric, 0, plan.metricCapacity),
		labelPairs:     make([]dto.LabelPair, 0, plan.labelPairCapacity),
		labelPointers:  make([]*dto.LabelPair, 0, plan.labelPointerCapacity),
		counters:       make([]dto.Counter, 0, plan.counterCapacity),
		gauges:         make([]dto.Gauge, 0, plan.gaugeCapacity),
	}
}

func (workspace *familyDTOWorkspace) clear() {
	clear(workspace.metricPointers)
	clear(workspace.labelPointers)
	clear(workspace.metrics)
	clear(workspace.labelPairs)
	clear(workspace.counters)
	clear(workspace.gauges)
	workspace.family = dto.MetricFamily{}
	workspace.metricType = 0
	workspace.metrics = workspace.metrics[:0]
	workspace.metricPointers = workspace.metricPointers[:0]
	workspace.labelPairs = workspace.labelPairs[:0]
	workspace.labelPointers = workspace.labelPointers[:0]
	workspace.counters = workspace.counters[:0]
	workspace.gauges = workspace.gauges[:0]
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

func snapshotFamilyDTO(workspace *familyDTOWorkspace, snapshot *snapshot, familyIndex int) (result *dto.MetricFamily, err error) {
	if err := validateCanonicalSnapshot(snapshot); err != nil {
		return nil, err
	}
	if snapshot == nil || familyIndex < 0 || familyIndex >= len(snapshot.Families) {
		return nil, fmt.Errorf("malformed snapshot: family index %d out of range", familyIndex)
	}
	return snapshotFamilyDTOChunkValidated(workspace, snapshot, familyIndex, 0, int(snapshot.Families[familyIndex].SampleCount))
}

func snapshotFamilyDTOChunk(workspace *familyDTOWorkspace, snapshot *snapshot, familyIndex, relativeStart, count int) (result *dto.MetricFamily, err error) {
	if err := validateCanonicalSnapshot(snapshot); err != nil {
		return nil, err
	}
	return snapshotFamilyDTOChunkValidated(workspace, snapshot, familyIndex, relativeStart, count)
}

func snapshotFamilyDTOChunkValidated(workspace *familyDTOWorkspace, snapshot *snapshot, familyIndex, relativeStart, count int) (result *dto.MetricFamily, err error) {
	if workspace == nil {
		return nil, fmt.Errorf("convert Prometheus family: nil DTO workspace")
	}
	workspace.clear()
	defer func() {
		if err != nil {
			workspace.clear()
		}
	}()
	if snapshot == nil || familyIndex < 0 || familyIndex >= len(snapshot.Families) {
		return nil, fmt.Errorf("malformed snapshot: family index %d out of range", familyIndex)
	}
	family := &snapshot.Families[familyIndex]
	metricType := dtoTypeValidated(family.MetricType)
	familyStart := int(family.SampleStart)
	familyCount := int(family.SampleCount)
	if relativeStart < 0 || count <= 0 || count > familyCount || relativeStart > familyCount-count || count > cap(workspace.metrics) {
		return nil, fmt.Errorf("malformed snapshot: family %q sample range", family.Name)
	}
	start := familyStart + relativeStart
	totalLabelPairs := 0
	totalSampleLabelPairs := 0
	for sampleIndex := start; sampleIndex < start+count; sampleIndex++ {
		sample := snapshot.Samples[sampleIndex]
		sourceLabels := publishedSourceLabels(snapshot.SourceLabelSets, snapshot.SourceLabels, sample.SourceLabelSetID)
		if len(snapshot.CommonLabels) > math.MaxInt-len(sourceLabels) ||
			len(snapshot.CommonLabels)+len(sourceLabels) > math.MaxInt-int(sample.LabelCount) ||
			totalLabelPairs > math.MaxInt-len(snapshot.CommonLabels)-len(sourceLabels)-int(sample.LabelCount) ||
			totalSampleLabelPairs > math.MaxInt-int(sample.LabelCount) {
			return nil, ErrSnapshotLimit
		}
		totalLabelPairs += len(snapshot.CommonLabels) + len(sourceLabels) + int(sample.LabelCount)
		totalSampleLabelPairs += int(sample.LabelCount)
	}
	if len(snapshot.CommonLabels) > math.MaxInt-len(snapshot.SourceLabels) ||
		len(snapshot.CommonLabels)+len(snapshot.SourceLabels) > math.MaxInt-totalSampleLabelPairs {
		return nil, ErrSnapshotLimit
	}
	pairStructCount := len(snapshot.CommonLabels) + len(snapshot.SourceLabels) + totalSampleLabelPairs
	if pairStructCount > cap(workspace.labelPairs) || totalLabelPairs > cap(workspace.labelPointers) {
		return nil, ErrSnapshotLimit
	}

	workspace.metricType = metricType
	workspace.metrics = workspace.metrics[:count]
	workspace.metricPointers = workspace.metricPointers[:count]
	workspace.labelPairs = workspace.labelPairs[:pairStructCount]
	workspace.labelPointers = workspace.labelPointers[:totalLabelPairs]
	switch family.MetricType {
	case Counter:
		if count > cap(workspace.counters) {
			return nil, ErrSnapshotLimit
		}
		workspace.counters = workspace.counters[:count]
	case Gauge:
		if count > cap(workspace.gauges) {
			return nil, ErrSnapshotLimit
		}
		workspace.gauges = workspace.gauges[:count]
	case Histogram:
	}
	workspace.family = dto.MetricFamily{
		Name:   &family.Name,
		Type:   &workspace.metricType,
		Metric: workspace.metricPointers,
	}

	for index := range snapshot.CommonLabels {
		label := &snapshot.CommonLabels[index]
		workspace.labelPairs[index] = dto.LabelPair{Name: &label.Name, Value: &label.Value}
	}
	for index := range snapshot.SourceLabels {
		label := &snapshot.SourceLabels[index]
		workspace.labelPairs[len(snapshot.CommonLabels)+index] = dto.LabelPair{Name: &label.Name, Value: &label.Value}
	}
	pairOffset := 0
	samplePairOffset := len(snapshot.CommonLabels) + len(snapshot.SourceLabels)
	for relativeIndex := 0; relativeIndex < count; relativeIndex++ {
		sample := &snapshot.Samples[start+relativeIndex]
		sourceLabels := publishedSourceLabels(snapshot.SourceLabelSets, snapshot.SourceLabels, sample.SourceLabelSetID)
		sourceLabelStart := 0
		if sample.SourceLabelSetID != 0 {
			sourceLabelStart = int(snapshot.SourceLabelSets[int(sample.SourceLabelSetID)-1].LabelStart)
		}
		labelStart := int(sample.LabelStart)
		labelCount := int(sample.LabelCount)
		sampleLabels := snapshot.Labels[labelStart : labelStart+labelCount]
		metricLabelStart := pairOffset
		cursor := newSnapshotLabelMergeCursor(snapshot.CommonLabels, sourceLabels, sampleLabels)
		for {
			_, stream, streamIndex, ok := cursor.nextFrom()
			if !ok {
				break
			}
			switch stream {
			case 0:
				workspace.labelPointers[pairOffset] = &workspace.labelPairs[streamIndex]
			case 1:
				workspace.labelPointers[pairOffset] = &workspace.labelPairs[len(snapshot.CommonLabels)+sourceLabelStart+streamIndex]
			case 2:
				label := &sampleLabels[streamIndex]
				workspace.labelPairs[samplePairOffset] = dto.LabelPair{Name: &label.Name, Value: &label.Value}
				workspace.labelPointers[pairOffset] = &workspace.labelPairs[samplePairOffset]
				samplePairOffset++
			}
			pairOffset++
		}
		workspace.metrics[relativeIndex].Label = workspace.labelPointers[metricLabelStart:pairOffset:pairOffset]
		switch family.MetricType {
		case Counter:
			workspace.counters[relativeIndex].Value = &sample.Value
			workspace.metrics[relativeIndex].Counter = &workspace.counters[relativeIndex]
		case Gauge:
			workspace.gauges[relativeIndex].Value = &sample.Value
			workspace.metrics[relativeIndex].Gauge = &workspace.gauges[relativeIndex]
		case Histogram:
			workspace.metrics[relativeIndex].Histogram = sample.Histogram
		}
		workspace.metricPointers[relativeIndex] = &workspace.metrics[relativeIndex]
	}
	return &workspace.family, nil
}

func dtoTypeValidated(metricType MetricType) dto.MetricType {
	switch metricType {
	case Counter:
		return dto.MetricType_COUNTER
	case Gauge:
		return dto.MetricType_GAUGE
	case Histogram:
		return dto.MetricType_HISTOGRAM
	default:
		panic("validated snapshot has unsupported metric type")
	}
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
