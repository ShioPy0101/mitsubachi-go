package audio

import (
	"math"
	"slices"
	"testing"
	"time"
)

// timeline builds per-frame features from stretches of (length, level, flux).
type stretch struct {
	length time.Duration
	level  float32
	flux   float32
}

func timeline(stretches ...stretch) Features {
	var features Features
	for _, s := range stretches {
		for range int(s.length / FeatureFrame) {
			features.Level = append(features.Level, s.level)
			features.Flux = append(features.Flux, s.flux)
		}
	}
	return features
}

const (
	quiet  = -60
	speech = -20
	moving = 6 // flux of speech whose sound keeps changing
)

func pausesOnly() Compression {
	settings := DefaultCompression
	settings.Stationary.Enabled = false
	return settings
}

func TestPausesKeepTheirEdgesAndShortClosuresStayWhole(t *testing.T) {
	// Material 1000..4000 ms of the source, sent whole by the first stage.
	features := timeline(
		stretch{1000 * ms, quiet, 0},
		stretch{300 * ms, quiet, 0},  // 1000..1300 quiet edge of the range
		stretch{500 * ms, speech, 6}, // 1300..1800
		stretch{400 * ms, quiet, 0},  // 1800..2200 a pause between words
		stretch{400 * ms, speech, 6}, // 2200..2600
		stretch{150 * ms, quiet, 0},  // 2600..2750 a closure (っ), shorter than the minimum
		stretch{850 * ms, speech, 6}, // 2750..3600
		stretch{400 * ms, quiet, 0},  // 3600..4000 quiet edge
		stretch{2000 * ms, quiet, 0},
	)
	materials := []Interval{{Start: 1000 * ms, End: 4000 * ms}}
	ranges, stats := Compress(materials, [][]Interval{{{End: 3000 * ms}}}, features, pausesOnly())

	// Relative to the material: the edges keep 60 ms next to the speech, the
	// pause keeps 60 ms on each side, the closure stays whole.
	want := []Interval{{Start: 240 * ms, End: 860 * ms}, {Start: 1140 * ms, End: 2660 * ms}}
	if !slices.Equal(ranges[0], want) {
		t.Fatalf("ranges %v, want %v", ranges[0], want)
	}
	if stats != (CompressionStats{InputMS: 3000, PausesRemovedMS: 3000 - 620 - 1520}) {
		t.Fatalf("stats %+v", stats)
	}
}

func TestStationaryStretchesKeepHalfAndTransitionsStay(t *testing.T) {
	features := timeline(
		stretch{1000 * ms, quiet, 0},
		stretch{100 * ms, speech, moving}, // 0..100 a consonant
		stretch{400 * ms, speech, 1},      // 100..500 a held vowel
		stretch{100 * ms, speech, moving}, // 500..600
		stretch{60 * ms, speech, 1},       // 600..660 a short vowel, under the minimum
		stretch{140 * ms, speech, moving}, // 660..800
		stretch{1000 * ms, quiet, 0},
	)
	materials := []Interval{{Start: 1000 * ms, End: 1800 * ms}}
	settings := DefaultCompression
	settings.Pauses.Enabled = false
	ranges, stats := Compress(materials, [][]Interval{{{End: 800 * ms}}}, features, settings)

	// The held vowel keeps half (200 ms), 100 ms at each end; it stays longer
	// than the short vowel, which is not touched.
	want := []Interval{{End: 200 * ms}, {Start: 400 * ms, End: 800 * ms}}
	if !slices.Equal(ranges[0], want) {
		t.Fatalf("ranges %v, want %v", ranges[0], want)
	}
	if stats != (CompressionStats{InputMS: 800, StationaryRemovedMS: 200}) {
		t.Fatalf("stats %+v", stats)
	}
}

func TestStagesAreIndependentAndQuietIsLeftToThePauseStage(t *testing.T) {
	// A long quiet stretch has no flux either; only the pause stage cuts it.
	features := timeline(stretch{1000 * ms, quiet, 0}, stretch{300 * ms, speech, moving},
		stretch{600 * ms, quiet, 0}, stretch{300 * ms, speech, moving}, stretch{1000 * ms, quiet, 0})
	materials := []Interval{{Start: 1000 * ms, End: 2200 * ms}}
	input := [][]Interval{{{End: 1200 * ms}}}

	stationaryOnly := DefaultCompression
	stationaryOnly.Pauses.Enabled = false
	if ranges, stats := Compress(materials, input, features, stationaryOnly); !slices.Equal(ranges[0], input[0]) || stats.StationaryRemovedMS != 0 {
		t.Fatalf("the stationary stage cut quiet audio: %v %+v", ranges, stats)
	}
	ranges, stats := Compress(materials, input, features, DefaultCompression)
	want := []Interval{{End: 360 * ms}, {Start: 840 * ms, End: 1200 * ms}}
	if !slices.Equal(ranges[0], want) || stats.PausesRemovedMS != 480 {
		t.Fatalf("ranges %v %+v, want %v", ranges[0], stats, want)
	}
	if ranges, _ := Compress(materials, input, features, Compression{}); !slices.Equal(ranges[0], input[0]) {
		t.Fatalf("with no stage enabled the ranges must stay: %v", ranges)
	}
}

func TestEveryRangeStaysInsideItsMaterialAndAQuietMaterialKeepsItsRanges(t *testing.T) {
	features := timeline(stretch{500 * ms, quiet, 0}, stretch{1000 * ms, speech, moving}, stretch{2000 * ms, quiet, 0},
		stretch{1000 * ms, speech, moving}, stretch{500 * ms, quiet, 0})
	materials := []Interval{{Start: 400 * ms, End: 1700 * ms}, {Start: 2000 * ms, End: 3000 * ms}, {Start: 3400 * ms, End: 4600 * ms}}
	input := [][]Interval{
		{{Start: 50 * ms, End: 600 * ms}, {Start: 700 * ms, End: 1300 * ms}},
		{{End: 1000 * ms}}, // nothing audible
		{{Start: 5 * ms, End: 1195 * ms}},
	}
	ranges, _ := Compress(materials, input, features, DefaultCompression)
	if !slices.Equal(ranges[1], input[1]) {
		t.Fatalf("a material with nothing audible keeps its ranges: %v", ranges[1])
	}
	// Ranges that do not fall on frame edges are clipped to themselves.
	if want := []Interval{{Start: 50 * ms, End: 600 * ms}, {Start: 700 * ms, End: 1160 * ms}}; !slices.Equal(ranges[0], want) {
		t.Fatalf("ranges %v, want %v", ranges[0], want)
	}
	if want := []Interval{{Start: 40 * ms, End: 1160 * ms}}; !slices.Equal(ranges[2], want) {
		t.Fatalf("ranges %v, want %v", ranges[2], want)
	}
	for i, material := range ranges {
		var cursor time.Duration
		for _, span := range material {
			if span.Start < cursor || span.End <= span.Start || span.End > materials[i].End-materials[i].Start {
				t.Fatalf("material %d: invalid ranges %v", i, material)
			}
			cursor = span.End
		}
	}
}

func TestSoftSpeechInARecordingWithoutPausesIsNotTakenForQuiet(t *testing.T) {
	// Speech fills the recording: its 10th percentile is soft speech, not
	// noise. The threshold stays BelowSpeechDB under the speech level.
	features := timeline(stretch{300 * ms, -32, moving}, stretch{2700 * ms, speech, moving})
	materials := []Interval{{End: 3000 * ms}}
	ranges, stats := Compress(materials, [][]Interval{{{End: 3000 * ms}}}, features, pausesOnly())
	if stats.PausesRemovedMS != 0 || !slices.Equal(ranges[0], []Interval{{End: 3000 * ms}}) {
		t.Fatalf("soft speech was cut: %v %+v", ranges, stats)
	}
}

func TestFeaturesFollowTheLevelAndTheChangeOfTheSound(t *testing.T) {
	extractor := NewFeatureExtractor(true)
	tone := func(hz float64, d time.Duration, amplitude float64) {
		samples := make([]int16, int(d.Seconds()*FeatureSampleRate))
		for i := range samples {
			samples[i] = int16(amplitude * 32767 * math.Sin(2*math.Pi*hz*float64(i)/FeatureSampleRate))
		}
		// Written in uneven pieces, as a pipe delivers them.
		for len(samples) > 0 {
			n := min(len(samples), 997)
			extractor.Write(samples[:n])
			samples = samples[n:]
		}
	}
	tone(440, 500*ms, 0.5)
	tone(2000, 500*ms, 0.5)
	tone(0, 300*ms, 0)
	features := extractor.Features()
	if len(features.Level) != 130 || len(features.Flux) != 130 {
		t.Fatalf("frames: %d levels, %d fluxes", len(features.Level), len(features.Flux))
	}
	// A sine at half scale is about -9 dBFS; digital silence is the floor.
	if level := features.Level[20]; level < -10 || level > -8 {
		t.Fatalf("tone level %v", level)
	}
	if features.Level[120] != silentDB {
		t.Fatalf("silence level %v", features.Level[120])
	}
	// A held tone does not change; the switch to another one does.
	if steady := features.Flux[30]; steady > 0.5 {
		t.Fatalf("steady flux %v", steady)
	}
	if change := max(features.Flux[50], features.Flux[51], features.Flux[52]); change < 5 {
		t.Fatalf("change flux %v", change)
	}
	if levels := NewFeatureExtractor(false); func() bool { levels.Write(make([]int16, 1600)); return levels.Features().Flux != nil }() {
		t.Fatal("flux is computed only when asked for")
	}
}

func TestPausesAreFoundInANoisyRecording(t *testing.T) {
	// Noise near -41 dBFS, pauses a little above it, speech near -15 dBFS:
	// the pause between the words is still taken for quiet.
	features := timeline(stretch{2000 * ms, -41, 0}, stretch{500 * ms, -15, moving}, stretch{400 * ms, -38, 0},
		stretch{500 * ms, -15, moving}, stretch{2000 * ms, -41, 0})
	materials := []Interval{{Start: 2000 * ms, End: 3400 * ms}}
	ranges, stats := Compress(materials, [][]Interval{{{End: 1400 * ms}}}, features, pausesOnly())
	want := []Interval{{End: 560 * ms}, {Start: 840 * ms, End: 1400 * ms}}
	if !slices.Equal(ranges[0], want) || stats.PausesRemovedMS != 280 {
		t.Fatalf("ranges %v %+v, want %v", ranges[0], stats, want)
	}
}
