package audiosplit

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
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

// pausedMedia is a 10 second recording: speech 1-4 s with a 300 ms pause at
// 2.0 s, then speech 6-7 s. It records the silence minimum it was asked for.
type pausedMedia struct{ asked *time.Duration }

func (pausedMedia) Probe(context.Context, string) (audio.Metadata, error) {
	return audio.Metadata{Duration: 10 * time.Second}, nil
}
func (m pausedMedia) DetectSilence(_ context.Context, _ string, _ time.Duration, _ float64, minimum time.Duration) ([]audio.Interval, error) {
	*m.asked = minimum
	all := []audio.Interval{{Start: 0, End: time.Second}, {Start: 2 * time.Second, End: 2300 * time.Millisecond},
		{Start: 4 * time.Second, End: 6 * time.Second}, {Start: 7 * time.Second, End: 10 * time.Second}}
	var found []audio.Interval
	for _, quiet := range all {
		if quiet.End-quiet.Start >= minimum {
			found = append(found, quiet)
		}
	}
	return found, nil
}
func (pausedMedia) EncodeMP3(context.Context, string, string, audio.Interval, int) error { return nil }

func TestSilenceDetectionKeepsTheMaterialsAndCutsPausesForRecognition(t *testing.T) {
	var asked time.Duration
	settings := Settings{MinimumSilence: 500 * time.Millisecond, Padding: 150 * time.Millisecond}
	splitter := Splitter{Media: pausedMedia{asked: &asked}}
	before, err := splitter.Plan(t.Context(), "source", settings, nil)
	if err != nil || asked != 500*time.Millisecond {
		t.Fatalf("without recognition the detection is unchanged: asked %v, error %v", asked, err)
	}
	if len(before.Recognition) != 2 || before.Recognition[0][0] != (audio.Interval{End: 3300 * time.Millisecond}) {
		t.Fatalf("without recognition each material is sent whole: %v", before.Recognition)
	}

	settings.Recognition = audio.Recognition{Enabled: true, Before: 50 * time.Millisecond, After: 50 * time.Millisecond}
	after, err := splitter.Plan(t.Context(), "source", settings, nil)
	if err != nil || asked != 100*time.Millisecond {
		t.Fatalf("recognition looks for shorter pauses in the same pass: asked %v, error %v", asked, err)
	}
	if !slices.Equal(after.Intervals, before.Intervals) {
		t.Fatalf("materials changed: %v, was %v", after.Intervals, before.Intervals)
	}
	// Material 850..4150: speech 1000..2000 and 2300..4000, 50 ms around each.
	want := []audio.Interval{{Start: 100 * time.Millisecond, End: 1200 * time.Millisecond},
		{Start: 1400 * time.Millisecond, End: 3200 * time.Millisecond}}
	if !slices.Equal(after.Recognition[0], want) {
		t.Fatalf("recognition %v, want %v", after.Recognition[0], want)
	}
}

func TestBrowserDetectionUsesTheBrowsersMaterialsAndVoicedFrames(t *testing.T) {
	vad := &audio.BrowserVAD{SchemaVersion: 2, Method: "browser", Model: "silero-vad-legacy",
		DurationMS: 1000, SpeechMS: 768, SegmentCount: 1, Segments: [][]int64{{0, 768}},
		// Frames 0 and 1 voiced, of 11.
		VoicedFrames: base64.StdEncoding.EncodeToString([]byte{0b1100_0000, 0})}
	settings := Settings{MaximumDuration: time.Hour, MaximumSegments: 10,
		Recognition: audio.Recognition{Enabled: true, After: 100 * time.Millisecond}}
	plan, err := Splitter{Media: testMedia{}}.Plan(t.Context(), "source", settings, vad)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(plan.Intervals, []audio.Interval{{End: 768 * time.Millisecond}}) ||
		!slices.Equal(plan.Recognition[0], []audio.Interval{{End: 292 * time.Millisecond}}) {
		t.Fatalf("plan %+v", plan)
	}
}

type featureReader struct {
	calls *int
	err   error
}

func (r featureReader) ReadFeatures(context.Context, string, bool) (audio.Features, error) {
	*r.calls++
	// 10 s: quiet but for speech at 1-4 s and 6-7 s.
	features := audio.Features{Level: make([]float32, 1000), Flux: make([]float32, 1000)}
	for i := range features.Level {
		features.Level[i], features.Flux[i] = -60, 6
		if (i >= 100 && i < 400) || (i >= 600 && i < 700) {
			features.Level[i] = -20
		}
	}
	return features, r.err
}

func TestCompressionRunsOnlyForRecognitionAndFallsBackToTheDetectionsRanges(t *testing.T) {
	var asked time.Duration
	calls := 0
	settings := Settings{MinimumSilence: 500 * time.Millisecond, Padding: 150 * time.Millisecond,
		Compression: audio.DefaultCompression}
	splitter := Splitter{Media: pausedMedia{asked: &asked}, Features: featureReader{calls: &calls}}
	if plan, err := splitter.Plan(t.Context(), "source", settings, nil); err != nil || calls != 0 || plan.Compressed != nil {
		t.Fatalf("without recognition ranges nothing is compressed: calls %d, %+v, %v", calls, plan.Compressed, err)
	}

	settings.Recognition = audio.Recognition{Enabled: true, Before: 150 * time.Millisecond, After: 250 * time.Millisecond}
	compressed, err := splitter.Plan(t.Context(), "source", settings, nil)
	if err != nil || calls != 1 || compressed.Compressed == nil || compressed.Compressed.PausesRemovedMS == 0 {
		t.Fatalf("compression: calls %d, %+v, %v", calls, compressed.Compressed, err)
	}

	splitter.Features = featureReader{calls: &calls, err: errors.New("broken source")}
	fallback, err := splitter.Plan(t.Context(), "source", settings, nil)
	if err != nil || fallback.Compressed != nil || !slices.Equal(fallback.Intervals, compressed.Intervals) {
		t.Fatalf("a failed feature read keeps the detection's ranges: %+v, %v", fallback.Compressed, err)
	}
	plain, _ := Splitter{Media: pausedMedia{asked: &asked}}.Plan(t.Context(), "source", settings, nil)
	for i := range plain.Recognition {
		if !slices.Equal(fallback.Recognition[i], plain.Recognition[i]) {
			t.Fatalf("fallback ranges %v, want %v", fallback.Recognition, plain.Recognition)
		}
	}
}
