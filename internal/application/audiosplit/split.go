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

type Splitter struct {
	Media        Media
	BeforeEncode func(context.Context) error
}

// Split writes an authorized job into the caller's isolated staging directory.
// Ruby authorizes the job at claim and checks access again before publication.
func (s Splitter) Split(ctx context.Context, source, stagingDir string, settings Settings, vad *audio.BrowserVAD) (Result, error) {
	metadata, err := s.Media.Probe(ctx, source)
	if err != nil {
		return Result{}, err
	}
	if settings.MaximumDuration > 0 && metadata.Duration > settings.MaximumDuration {
		return Result{}, fmt.Errorf("source exceeds maximum audio duration")
	}
	var intervals []audio.Interval
	if vad == nil {
		silence, detectErr := s.Media.DetectSilence(ctx, source, metadata.Duration, settings.NoiseDB, settings.MinimumSilence)
		if detectErr != nil {
			return Result{}, detectErr
		}
		intervals, err = audio.SpeechIntervals(metadata.Duration, silence, settings.Padding, settings.MinimumSpeech)
	} else {
		intervals, err = vad.Intervals(metadata.Duration, settings.MaximumSegments)
	}
	if err != nil {
		return Result{}, err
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
	result := Result{Source: metadata}
	if settings.MaximumSegments > 0 && len(intervals) > settings.MaximumSegments {
		return Result{}, fmt.Errorf("source exceeds maximum segment count")
	}
	if len(intervals) > 0 && s.BeforeEncode != nil {
		if err := s.BeforeEncode(ctx); err != nil {
			return Result{}, err
		}
	}
	for i, interval := range intervals {
		destination := filepath.Join(stagingDir, fmt.Sprintf("segment_%03d.mp3", i+1))
		if err := s.Media.EncodeMP3(ctx, source, destination, interval, settings.BitrateKbps); err != nil {
			return Result{}, err
		}
		result.Segments = append(result.Segments, Segment{Interval: interval, Path: destination})
	}
	return result, nil
}
