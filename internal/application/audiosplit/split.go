package audiosplit

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/featureflags"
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
	Media Media
	Flags featureflags.Reader
}

// Split starts by checking both required flags and writes segments into an
// isolated staging directory owned and cleaned up by the caller, even on error.
// A successful result may be used to register DriveItems with Ruby.
func (s Splitter) Split(ctx context.Context, organizationID int64, source, stagingDir string, settings Settings, vad *audio.BrowserVAD) (Result, error) {
	keys := []string{featureflags.AIMaterialManagement, featureflags.AudioAutoSplit}
	if vad != nil {
		keys = append(keys, featureflags.AudioBrowserVAD)
	}
	if err := featureflags.Require(ctx, s.Flags, organizationID, keys...); err != nil {
		return Result{}, err
	}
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
	for i, interval := range intervals {
		destination := filepath.Join(stagingDir, fmt.Sprintf("segment_%03d.mp3", i+1))
		if err := s.Media.EncodeMP3(ctx, source, destination, interval, settings.BitrateKbps); err != nil {
			return Result{}, err
		}
		result.Segments = append(result.Segments, Segment{Interval: interval, Path: destination})
	}
	return result, nil
}
