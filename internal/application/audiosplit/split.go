package audiosplit

import (
	"context"
	"fmt"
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
}

type Segment struct {
	Interval audio.Interval
	Path     string
}

type Result struct {
	Source   audio.Metadata
	Segments []Segment
}

// Plan is the material boundaries of a whole recording. They come from one
// pass of speech detection over the source, so how the work is later sent in
// parts cannot move them.
type Plan struct {
	Source    audio.Metadata
	Intervals []audio.Interval
}

type Splitter struct {
	Media        Media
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
	var intervals []audio.Interval
	if vad == nil {
		silence, detectErr := s.Media.DetectSilence(ctx, source, metadata.Duration, settings.NoiseDB, settings.MinimumSilence)
		if detectErr != nil {
			return Plan{}, detectErr
		}
		intervals, err = audio.SpeechIntervals(metadata.Duration, silence, settings.Padding, settings.MinimumSpeech)
	} else {
		intervals, err = vad.Intervals(metadata.Duration, settings.MaximumDuration, settings.MaximumSegments)
	}
	if err != nil {
		return Plan{}, err
	}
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
	return Plan{Source: metadata, Intervals: intervals}, nil
}

// Encode writes the given intervals as MP3 files into the staging directory.
// first is the number of segments before them, so file names follow the
// material positions of the whole recording.
func (s Splitter) Encode(ctx context.Context, source, stagingDir string, intervals []audio.Interval, first, bitrateKbps int) ([]Segment, error) {
	segments := make([]Segment, 0, len(intervals))
	for i, interval := range intervals {
		destination := filepath.Join(stagingDir, fmt.Sprintf("segment_%04d.mp3", first+i+1))
		if err := s.Media.EncodeMP3(ctx, source, destination, interval, bitrateKbps); err != nil {
			return nil, err
		}
		segments = append(segments, Segment{Interval: interval, Path: destination})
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
	segments, err := s.Encode(ctx, source, stagingDir, plan.Intervals, 0, settings.BitrateKbps)
	if err != nil {
		return Result{}, err
	}
	return Result{Source: plan.Source, Segments: segments}, nil
}
