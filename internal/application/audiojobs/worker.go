package audiojobs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// SplitOptions is the job's snapshot of the audio processing settings and
// Ruby's current bounds on the source. Ruby decides the values; the worker
// keeps its own safety bounds and uses the smaller.
type SplitOptions struct {
	BitrateKbps            int     `json:"bitrate_kbps"`
	MinimumSilenceMS       int     `json:"minimum_silence_ms"`
	NoiseDB                float64 `json:"noise_db"`
	PaddingMS              int     `json:"padding_ms"`
	BrowserTranscription   bool    `json:"browser_transcription"`
	MaximumDurationMS      int64   `json:"maximum_duration_ms"`
	MaximumSegments        int     `json:"maximum_segments"`
	MaximumSegmentMS       int64   `json:"maximum_segment_ms"`
	CompressionEnabled     *bool   `json:"compression_enabled"`
	CompressionThresholdDB *int    `json:"compression_threshold_db"`
	// The speech kept before and after voiced spans in the audio sent for
	// recognition. A Ruby that sends neither has every material sent whole.
	RecognitionBeforeMS *int `json:"recognition_before_ms"`
	RecognitionAfterMS  *int `json:"recognition_after_ms"`
	// NamingOnly keeps the source as it is: the segments are ranges of it,
	// sent without files, and nothing is encoded.
	NamingOnly bool `json:"naming_only"`
	// PlanTranscription asks for the requests the recording's transcription
	// will be sent in, planned from the recognition ranges and sent with the
	// completion. A Ruby that plans them itself does not ask.
	PlanTranscription bool `json:"plan_transcription"`
	// NormalizeVolume brings the whole recording to one loudness before
	// speech detection. VolumeGainDB is the gain already chosen for it (by
	// the browser that detected its speech, or reported by an earlier
	// attempt); without it the worker measures the recording.
	NormalizeVolume bool     `json:"normalize_volume"`
	VolumeGainDB    *float64 `json:"volume_gain_db"`
}

type Job struct {
	ID             int64
	OrganizationID int64
	SourcePath     string
	Token          string
	BrowserVAD     *audio.BrowserVAD
	SplitOptions   *SplitOptions
	// Published is how many segments an earlier attempt already published,
	// and where the last one ended. A Ruby that takes segments only in one
	// completion does not send it.
	Published *Published
	// Metrics are measured by this attempt and sent with the completion.
	Metrics *SplitMetrics
	// Batches are the planned transcription requests, sent with the
	// completion when the job asks for them (nil otherwise).
	Batches []audio.RecognitionBatch
	// GainDB is the normalization gain the segments were made with, sent
	// with every part so that Ruby keeps it for transcription (nil when the
	// volume is not normalized).
	GainDB *float64
}

// SplitMetrics are what the split of one source took, for operators to
// compare the audio kept at each stage with its cost. Lengths of segments
// and ranges are counted by Ruby from what is published.
type SplitMetrics struct {
	SourceDurationMS int64  `json:"source_duration_ms"`
	Detection        string `json:"detection"`
	// DetectMS is the server's speech detection; a browser's detection ran
	// before the job was claimed and is not counted here.
	DetectMS int64 `json:"detect_ms"`
	// EncodeMS is the time spent writing segment files (0 when the source is
	// kept as it is).
	EncodeMS int64 `json:"encode_ms"`
	// Compression is set when the recognition ranges were compressed further
	// than the speech detection's (see audio.Compression).
	Compression *CompressionMetrics `json:"compression,omitempty"`
	// Volume is set when the volume was normalized.
	Volume *VolumeMetrics `json:"volume,omitempty"`
}

// VolumeMetrics is the normalization gain and, when this attempt measured
// it, the loudness it came from.
type VolumeMetrics struct {
	GainDB float64 `json:"gain_db"`
	// Measured is false when the gain was given (by the browser, or kept from
	// an earlier attempt).
	Measured       bool     `json:"measured"`
	IntegratedLUFS *float64 `json:"integrated_lufs,omitempty"`
	PeakDBFS       *float64 `json:"peak_dbfs,omitempty"`
	// FloorDBFS is the background's level (nil when the recording has none
	// but digital silence).
	FloorDBFS *float64 `json:"floor_dbfs,omitempty"`
}

// CompressionMetrics is what each stage after the speech detection took off
// the recognition ranges, and the time spent reading the features.
type CompressionMetrics struct {
	Stages []string `json:"stages"`
	// InputMS is the length of the speech detection's ranges.
	InputMS             int64 `json:"input_ms"`
	PausesRemovedMS     int64 `json:"pauses_removed_ms"`
	StationaryRemovedMS int64 `json:"stationary_removed_ms"`
	AnalysisMS          int64 `json:"analysis_ms"`
}

type Published struct {
	Segments int
	UntilMS  int64
}

type Queue interface {
	Claim(ctx context.Context) (*Job, error)
	Generating(ctx context.Context, job Job) error
	// Append publishes a part of the segments. offset is the number already
	// published. Ruby extends the lease on each part.
	Append(ctx context.Context, job Job, offset int, segments []audiosplit.Segment) error
	// Complete publishes the last part and ends the split. A nil offset sends
	// every segment at once, for a Ruby that takes no parts.
	Complete(ctx context.Context, job Job, offset *int, segments []audiosplit.Segment) error
	Fail(ctx context.Context, job Job) error
}

// The worker's own bounds. Ruby's bounds are smaller; these hold even if a
// job carries larger ones.
const (
	safetyDuration = 12 * time.Hour
	safetySegments = 2000
)

// A part is the internal unit of work for a long recording: it bounds the
// staged files, the request to Ruby (Rack takes at most 128 multipart parts
// and Ruby at most 128 MB a request) and the time one step takes. Parts never
// move the material boundaries, which the plan fixes for the whole source.
const (
	partSegments = 50
	partBytes    = 48 << 20
	// Detection must end within Ruby's 15-minute lease from the claim.
	detectTimeout = 12 * time.Minute
	partTimeout   = 10 * time.Minute
)

type Worker struct {
	Queue    Queue
	Splitter audiosplit.Splitter
	Settings audiosplit.Settings
	Stage    func() (path string, cleanup func(), err error)
	// BatchMS is the longest audio one transcription request carries
	// (DefaultBatchMS when zero).
	BatchMS int64
}

// DefaultBatchMS leaves one second of the provider's hour for MP3 framing.
const DefaultBatchMS = 3_599_000

func (w Worker) RunOne(ctx context.Context) (bool, error) {
	claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	job, err := w.Queue.Claim(claimCtx)
	cancel()
	if err != nil || job == nil {
		return false, err
	}

	runErr := w.process(ctx, *job)
	if runErr == nil {
		return true, nil
	}
	// A canceled process still returns its lease so the job can fail promptly.
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return true, errors.Join(runErr, w.Queue.Fail(failCtx, *job))
}

// settings applies the job's options to the worker's defaults. The defaults
// only serve jobs from a Ruby that sends no options or no bounds.
func (w Worker) settings(job Job) audiosplit.Settings {
	settings := w.Settings
	options := job.SplitOptions
	if options == nil {
		return settings
	}
	settings.BitrateKbps = options.BitrateKbps
	settings.MinimumSilence = time.Duration(options.MinimumSilenceMS) * time.Millisecond
	settings.NoiseDB = options.NoiseDB
	settings.Padding = time.Duration(options.PaddingMS) * time.Millisecond
	if options.MaximumDurationMS > 0 {
		settings.MaximumDuration = min(time.Duration(options.MaximumDurationMS)*time.Millisecond, safetyDuration)
	}
	if options.MaximumSegments > 0 {
		settings.MaximumSegments = min(options.MaximumSegments, safetySegments)
	}
	if options.MaximumSegmentMS > 0 {
		settings.MaximumSegmentDuration = time.Duration(options.MaximumSegmentMS) * time.Millisecond
	} else if options.BrowserTranscription {
		settings.MaximumSegmentDuration = 299 * time.Second
	}
	if options.CompressionEnabled != nil {
		settings.Compression.Pauses.Enabled = *options.CompressionEnabled
		settings.Compression.Stationary.Enabled = *options.CompressionEnabled
	}
	if threshold := options.CompressionThresholdDB; threshold != nil && *threshold >= 0 && *threshold <= 80 {
		settings.Compression.Pauses.BelowSpeechDB = float64(*threshold)
	}
	settings.Volume = audiosplit.Volume{Normalize: options.NormalizeVolume, GainDB: options.VolumeGainDB}
	before, after := options.RecognitionBeforeMS, options.RecognitionAfterMS
	if before != nil && after != nil && *before >= 0 && *after >= 0 {
		settings.Recognition = audio.Recognition{Enabled: true,
			Before: time.Duration(*before) * time.Millisecond, After: time.Duration(*after) * time.Millisecond}
	}
	return settings
}

func (w Worker) process(ctx context.Context, job Job) error {
	dir, cleanup, err := w.Stage()
	if err != nil {
		return err
	}
	defer cleanup()
	settings := w.settings(job)
	detectCtx, cancel := context.WithTimeout(ctx, detectTimeout)
	detecting := time.Now()
	plan, err := w.Splitter.Plan(detectCtx, job.SourcePath, settings, job.BrowserVAD)
	cancel()
	if err != nil {
		return err
	}
	metrics := &SplitMetrics{SourceDurationMS: plan.Source.Duration.Milliseconds(), Detection: "silence",
		DetectMS: time.Since(detecting).Milliseconds()}
	if compressed := plan.Compressed; compressed != nil {
		metrics.DetectMS = max(metrics.DetectMS-compressed.AnalysisMS, 0)
		metrics.Compression = &CompressionMetrics{Stages: compressed.Stages, InputMS: compressed.InputMS,
			PausesRemovedMS: compressed.PausesRemovedMS, StationaryRemovedMS: compressed.StationaryRemovedMS,
			AnalysisMS: compressed.AnalysisMS}
	}
	if job.BrowserVAD != nil {
		metrics.Detection = "browser_vad"
	}
	if gain := plan.GainDB; gain != nil {
		job.GainDB = gain
		metrics.Volume = &VolumeMetrics{GainDB: *gain}
		if loudness := plan.Loudness; loudness != nil {
			metrics.Volume.Measured = true
			if loudness.Measured {
				lufs, peak := round1(loudness.IntegratedLUFS), round1(loudness.PeakDBFS)
				metrics.Volume.IntegratedLUFS, metrics.Volume.PeakDBFS = &lufs, &peak
				if !math.IsInf(loudness.FloorDBFS, 0) {
					floor := round1(loudness.FloorDBFS)
					metrics.Volume.FloorDBFS = &floor
				}
			}
		}
	}
	job.Metrics = metrics
	if job.SplitOptions != nil && job.SplitOptions.PlanTranscription {
		job.Batches = planBatches(plan.Recognition, w.BatchMS)
	}
	if len(plan.Intervals) > 0 {
		if err := w.Queue.Generating(ctx, job); err != nil {
			return err
		}
	}
	encode := timed(w.Splitter.Encode, &metrics.EncodeMS)
	if job.SplitOptions != nil && job.SplitOptions.NamingOnly {
		encode = describe
	}
	if job.Published == nil {
		return w.completeAtOnce(ctx, job, dir, encode, plan, settings.BitrateKbps)
	}
	offset, err := resume(plan.Intervals, *job.Published)
	if err != nil {
		return err
	}
	parts := partition(plan.Intervals[offset:], settings.BitrateKbps)
	if len(parts) == 0 {
		return w.Queue.Complete(ctx, job, &offset, nil)
	}
	for i, part := range parts {
		if err := w.sendPart(ctx, job, dir, encode, plan, offset, offset+len(part), settings.BitrateKbps, i == len(parts)-1); err != nil {
			return err
		}
		offset += len(part)
	}
	return nil
}

func round1(value float64) float64 {
	return math.Round(value*10) / 10
}

// planBatches plans the transcription requests of the recording; an empty,
// non-nil list says there is nothing to send.
func planBatches(recognition []audio.Interval, batchMS int64) []audio.RecognitionBatch {
	if batchMS <= 0 {
		batchMS = DefaultBatchMS
	}
	ranges := make([][2]int64, 0, len(recognition))
	for _, r := range recognition {
		if start, end := r.Start.Milliseconds(), r.End.Milliseconds(); end > start {
			ranges = append(ranges, [2]int64{start, end})
		}
	}
	batches := audio.PlanRecognitionBatches(ranges, batchMS)
	if batches == nil {
		batches = []audio.RecognitionBatch{}
	}
	return batches
}

// encoder makes the segments of a part: Splitter.Encode writes their files,
// describe only names the ranges of the source.
type encoder func(ctx context.Context, source, dir string, plan audiosplit.Plan, first, end, bitrateKbps int) ([]audiosplit.Segment, error)

// timed adds the time encode takes to total.
func timed(encode encoder, total *int64) encoder {
	return func(ctx context.Context, source, dir string, plan audiosplit.Plan, first, end, bitrateKbps int) ([]audiosplit.Segment, error) {
		started := time.Now()
		defer func() { *total += time.Since(started).Milliseconds() }()
		return encode(ctx, source, dir, plan, first, end, bitrateKbps)
	}
}

// describe gives the plan's segments from first up to end as ranges of the
// source, without files, for a job that keeps the source as it is.
func describe(_ context.Context, _, _ string, plan audiosplit.Plan, first, end, _ int) ([]audiosplit.Segment, error) {
	segments := make([]audiosplit.Segment, 0, end-first)
	for i := first; i < end; i++ {
		segments = append(segments, audiosplit.Segment{Interval: plan.Intervals[i],
			Recognition: audio.Within(plan.Recognition, plan.Intervals[i])})
	}
	return segments, nil
}

// sendPart makes and sends the plan's segments from offset up to end.
func (w Worker) sendPart(ctx context.Context, job Job, dir string, encode encoder, plan audiosplit.Plan, offset, end, bitrateKbps int, last bool) error {
	ctx, cancel := context.WithTimeout(ctx, partTimeout)
	defer cancel()
	segments, err := encode(ctx, job.SourcePath, dir, plan, offset, end, bitrateKbps)
	// Staged files of a part are removed once it is sent (or failed), so the
	// disk holds at most one part.
	defer func() {
		for _, segment := range segments {
			if segment.Path != "" {
				_ = os.Remove(segment.Path)
			}
		}
	}()
	if err != nil {
		return err
	}
	if last {
		return w.Queue.Complete(ctx, job, &offset, segments)
	}
	return w.Queue.Append(ctx, job, offset, segments)
}

func (w Worker) completeAtOnce(ctx context.Context, job Job, dir string, encode encoder, plan audiosplit.Plan, bitrateKbps int) error {
	ctx, cancel := context.WithTimeout(ctx, partTimeout)
	defer cancel()
	segments, err := encode(ctx, job.SourcePath, dir, plan, 0, len(plan.Intervals), bitrateKbps)
	if err != nil {
		return err
	}
	return w.Queue.Complete(ctx, job, nil, segments)
}

// resume returns how many planned intervals an earlier attempt published. The
// plan of the same source and settings is the same, so the published ones
// must be its first intervals; otherwise the split cannot go on.
func resume(intervals []audio.Interval, published Published) (int, error) {
	n := published.Segments
	if n < 0 || n > len(intervals) {
		return 0, fmt.Errorf("published segments do not match the plan")
	}
	if n > 0 && intervals[n-1].End.Milliseconds() != published.UntilMS {
		return 0, fmt.Errorf("published segments do not match the plan")
	}
	return n, nil
}

// partition groups intervals in order into parts of at most partSegments
// segments and about partBytes of MP3 at the given bitrate.
func partition(intervals []audio.Interval, bitrateKbps int) [][]audio.Interval {
	var parts [][]audio.Interval
	var current []audio.Interval
	var bytes int64
	for _, interval := range intervals {
		size := int64(interval.End-interval.Start) * int64(bitrateKbps) * 1000 / 8 / int64(time.Second)
		if len(current) > 0 && (len(current) == partSegments || bytes+size > partBytes) {
			parts = append(parts, current)
			current, bytes = nil, 0
		}
		current = append(current, interval)
		bytes += size
	}
	if len(current) > 0 {
		parts = append(parts, current)
	}
	return parts
}
