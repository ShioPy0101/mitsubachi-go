package audiosplit

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// Media operates on local files staged for the current job.
type Media interface {
	Probe(ctx context.Context, source string) (audio.Metadata, error)
	DetectSilence(ctx context.Context, source string, duration time.Duration, noiseDB float64, minimumSilence time.Duration) ([]audio.Interval, error)
	EncodeMP3(ctx context.Context, source, destination string, interval audio.Interval, bitrateKbps int) error
}

type Settings struct {
	NoiseDB                float64
	MinimumSilence         time.Duration
	Padding                time.Duration
	MinimumSpeech          time.Duration
	BitrateKbps            int
	MaximumDuration        time.Duration
	MaximumSegments        int
	MaximumSegmentDuration time.Duration
	// Recognition is how the audio for recognition is cut down from the
	// source. It never changes the materials, and they never cut it.
	Recognition audio.Recognition
	// Compression cuts the recognition ranges down further from the source's
	// acoustic features. It runs only when Recognition is enabled.
	Compression audio.Compression
}

// FeatureReader decodes a source once and computes its acoustic features.
type FeatureReader interface {
	ReadFeatures(ctx context.Context, source string, spectral bool) (audio.Features, error)
}

// Segment is a material. Recognition holds its share of the recognition
// ranges, relative to its start, for transcription that reads the material's
// own file.
type Segment struct {
	Interval    audio.Interval
	Recognition []audio.Interval
	Path        string
	// Cut is what separates a candidate from the one before it; nil for the
	// first, and for a segment that is not a candidate.
	Cut *audio.Cut
}

type Result struct {
	Source   audio.Metadata
	Segments []Segment
}

// Plan is the material boundaries of a whole recording, and the ranges of
// the source to send for recognition. Both come from one pass of speech
// detection over the source, so how the work is later sent in parts cannot
// move them; neither is cut by the other.
type Plan struct {
	Source    audio.Metadata
	Intervals []audio.Interval
	// Recognition is on the source timeline.
	Recognition []audio.Interval
	// Cuts is, for each interval, what lies between it and the one before.
	Cuts []*audio.Cut
	// Compressed tells what the compression of the recognition ranges did;
	// nil when it did not run.
	Compressed *Compressed
}

// Compressed is what the compression stages took off the speech detection's
// recognition ranges, and how long reading the features took.
type Compressed struct {
	Stages []string
	audio.CompressionStats
	AnalysisMS int64
}

type Splitter struct {
	Media Media
	// Features reads the source's acoustic features for Compression. Without
	// it the recognition ranges are the speech detection's.
	Features     FeatureReader
	BeforeEncode func(context.Context) error
}

// Plan probes the source and finds its speech intervals. Detection streams the
// source through FFmpeg (or reads the browser's result), so memory does not
// grow with the length of the recording.
func (s Splitter) Plan(ctx context.Context, source string, settings Settings, vad *audio.BrowserVAD) (Plan, error) {
	metadata, err := s.Media.Probe(ctx, source)
	if err != nil {
		return Plan{}, err
	}
	if settings.MaximumDuration > 0 && metadata.Duration > settings.MaximumDuration {
		return Plan{}, fmt.Errorf("source exceeds maximum audio duration")
	}
	speech, err := s.detector(settings, vad).Detect(ctx, source, metadata)
	if err != nil {
		return Plan{}, err
	}
	intervals := speech.Material
	if limit := settings.MaximumSegmentDuration; limit > 0 {
		var bounded []audio.Interval
		for _, interval := range intervals {
			for interval.End-interval.Start > limit {
				cut := interval.Start + limit
				bounded = append(bounded, audio.Interval{Start: interval.Start, End: cut})
				interval.Start = cut
			}
			bounded = append(bounded, interval)
		}
		intervals = bounded
	}
	if settings.MaximumSegments > 0 && len(intervals) > settings.MaximumSegments {
		return Plan{}, fmt.Errorf("source exceeds maximum segment count")
	}
	plan := Plan{Source: metadata, Intervals: intervals, Cuts: audio.Cuts(intervals, speech.Voiced),
		Recognition: audio.RecognitionRanges(intervals, speech.Voiced, settings.Recognition)}
	if err := s.compress(ctx, source, settings, &plan); err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// compress cuts the recognition ranges down with the enabled compression
// stages. It is an optimisation of what is sent: if the features cannot be
// read, the speech detection's ranges are sent as they are.
func (s Splitter) compress(ctx context.Context, source string, settings Settings, plan *Plan) error {
	compression := settings.Compression
	if !settings.Recognition.Enabled || !compression.Active() || s.Features == nil || len(plan.Intervals) == 0 {
		return nil
	}
	started := time.Now()
	features, err := s.Features.ReadFeatures(ctx, source, compression.Stationary.Enabled)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Warn("recognition ranges not compressed", "error", err)
		return nil
	}
	// The whole source is one window: compression follows the sound, not the
	// materials.
	whole := []audio.Interval{{End: plan.Source.Duration}}
	ranges, stats := audio.Compress(whole, [][]audio.Interval{plan.Recognition}, features, compression)
	plan.Recognition = ranges[0]
	plan.Compressed = &Compressed{Stages: compression.Stages(), CompressionStats: stats,
		AnalysisMS: time.Since(started).Milliseconds()}
	return nil
}

// Encode writes the plan's intervals from first up to end as MP3 files into
// the staging directory. File names follow the material positions of the
// whole recording.
func (s Splitter) Encode(ctx context.Context, source, stagingDir string, plan Plan, first, end, bitrateKbps int) ([]Segment, error) {
	segments := make([]Segment, 0, end-first)
	for i := first; i < end; i++ {
		destination := filepath.Join(stagingDir, fmt.Sprintf("segment_%04d.mp3", i+1))
		if err := s.Media.EncodeMP3(ctx, source, destination, plan.Intervals[i], bitrateKbps); err != nil {
			return nil, err
		}
		segments = append(segments, Segment{Interval: plan.Intervals[i], Path: destination,
			Recognition: audio.Within(plan.Recognition, plan.Intervals[i])})
	}
	return segments, nil
}

// Split writes an authorized job into the caller's isolated staging directory
// in one go. Ruby authorizes the job at claim and checks access again before
// publication.
func (s Splitter) Split(ctx context.Context, source, stagingDir string, settings Settings, vad *audio.BrowserVAD) (Result, error) {
	plan, err := s.Plan(ctx, source, settings, vad)
	if err != nil {
		return Result{}, err
	}
	if len(plan.Intervals) > 0 && s.BeforeEncode != nil {
		if err := s.BeforeEncode(ctx); err != nil {
			return Result{}, err
		}
	}
	segments, err := s.Encode(ctx, source, stagingDir, plan, 0, len(plan.Intervals), settings.BitrateKbps)
	if err != nil {
		return Result{}, err
	}
	return Result{Source: plan.Source, Segments: segments}, nil
}
