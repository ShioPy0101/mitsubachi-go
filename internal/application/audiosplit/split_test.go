package audiosplit

import (
	"context"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

type testMedia struct{}

func (testMedia) Probe(context.Context, string) (audio.Metadata, error) {
	return audio.Metadata{Duration: time.Second}, nil
}
func (testMedia) DetectSilence(context.Context, string, time.Duration, float64, time.Duration) ([]audio.Interval, error) {
	return nil, nil
}
func (testMedia) EncodeMP3(context.Context, string, string, audio.Interval, int) error {
	return nil
}

func TestSplittingUsesTheSettingsOfTheRubyJob(t *testing.T) {
	splitter := Splitter{Media: testMedia{}}
	result, err := splitter.Split(t.Context(), "source", "staging", Settings{MaximumSegmentDuration: 600 * time.Millisecond}, nil)
	if err != nil || len(result.Segments) != 2 {
		t.Fatalf("split result: %+v; error: %v", result, err)
	}
	if got := result.Segments[1].Interval.Start; got != 600*time.Millisecond {
		t.Fatalf("second segment starts at %v", got)
	}
}
