package audio

import (
	"time"
)

// Compression cuts the audio sent for recognition down further than the
// speech detection's ranges (the first stage, Recognition). Each stage only
// leaves out stretches of a range, so what is sent is still pieces of the
// source played at their own speed, and every piece maps back to the source
// exactly as the ranges always have. Materials are never touched. The stages
// are enabled independently; the zero value does nothing.
type Compression struct {
	Pauses     PauseCompression
	Stationary StationaryCompression
}

// PauseCompression (the second stage) shortens the quiet inside and at the
// edges of a range, found per FeatureFrame: pauses between words and the
// remains of the detection's hold-over. A frame is quiet when it is below
// both AboveFloorDB over the recording's noise floor and BelowSpeechDB under
// its speech level. A quiet stretch of at least Minimum keeps Keep on each
// side; shorter ones, such as the closure of a stop or of a geminate (っ),
// whose length tells words apart, stay whole. At a range's edge Keep is kept
// next to the sound.
type PauseCompression struct {
	Enabled       bool
	Minimum       time.Duration
	Keep          time.Duration
	AboveFloorDB  float64
	BelowSpeechDB float64
}

// StationaryCompression (the third stage) shortens stretches where the sound
// does not change (log-Mel flux below FluxDB for at least Minimum): the
// middle of a held vowel, a hum. Such a stretch keeps KeepPercent of itself,
// at least KeepMinimum, at both ends, so that a long vowel stays longer than
// a short one (in Japanese that tells words apart). Consonants and
// transitions between sounds change quickly and are never shortened, and
// quiet frames are left to the second stage.
type StationaryCompression struct {
	Enabled     bool
	FluxDB      float64
	Minimum     time.Duration
	KeepPercent int
	KeepMinimum time.Duration
}

// DefaultCompression is a starting point measured on real recordings: it
// takes about a fifth off the first stage's ranges. BelowSpeechDB is 18, not
// more: in a noisier recording (noise floor near -41 dBFS) 25 left the
// threshold about 1 dB over the noise, so almost no pause counted as quiet;
// 18 finds those pauses and changes nothing in a quiet recording. Tune it by evaluating
// recognition on real sources.
var DefaultCompression = Compression{
	Pauses: PauseCompression{Enabled: true, Minimum: 200 * time.Millisecond, Keep: 60 * time.Millisecond,
		AboveFloorDB: 12, BelowSpeechDB: 18},
	Stationary: StationaryCompression{Enabled: true, FluxDB: 2.5, Minimum: 80 * time.Millisecond,
		KeepPercent: 50, KeepMinimum: 40 * time.Millisecond},
}

// Active tells whether any stage runs.
func (c Compression) Active() bool { return c.Pauses.Enabled || c.Stationary.Enabled }

// Stages names the enabled stages, for the logs.
func (c Compression) Stages() []string {
	var stages []string
	if c.Pauses.Enabled {
		stages = append(stages, "pauses")
	}
	if c.Stationary.Enabled {
		stages = append(stages, "stationary")
	}
	return stages
}

// CompressionStats is how long the ranges were before the second stage, and
// what each stage took off.
type CompressionStats struct {
	InputMS             int64
	PausesRemovedMS     int64
	StationaryRemovedMS int64
}

// noiseFloorLimit keeps a recording with digital silence from putting the
// floor where no real pause ever is.
const noiseFloorLimit = -70

// Compress applies the enabled stages to the recognition ranges of each
// material (relative to the material's start, as RecognitionIntervals gives
// them), using the source's features. A material whose ranges would all go
// keeps the ranges it had.
func Compress(materials []Interval, ranges [][]Interval, features Features, settings Compression) ([][]Interval, CompressionStats) {
	var stats CompressionStats
	if !settings.Active() || len(features.Level) == 0 {
		return ranges, stats
	}
	threshold := quietThreshold(materials, ranges, features.Level, settings.Pauses)
	result := make([][]Interval, len(ranges))
	for i, material := range ranges {
		var kept, afterPauses []Interval
		var input, paused int64
		for _, span := range material {
			absolute := Interval{Start: materials[i].Start + span.Start, End: materials[i].Start + span.End}
			input += (span.End - span.Start).Milliseconds()
			frames := newFrameSpan(absolute, len(features.Level))
			keep := frames.all()
			if settings.Pauses.Enabled {
				cutPauses(keep, frames, features.Level, threshold, settings.Pauses)
			}
			afterPauses = append(afterPauses, frames.intervals(keep, absolute)...)
			if settings.Stationary.Enabled && len(features.Flux) == len(features.Level) {
				cutStationary(keep, frames, features, threshold, settings.Stationary)
			}
			kept = append(kept, frames.intervals(keep, absolute)...)
		}
		paused = total(afterPauses)
		if len(kept) == 0 {
			result[i] = material
			continue
		}
		stats.InputMS += input
		stats.PausesRemovedMS += input - paused
		stats.StationaryRemovedMS += paused - total(kept)
		for k := range kept {
			kept[k].Start -= materials[i].Start
			kept[k].End -= materials[i].Start
		}
		result[i] = kept
	}
	return result, stats
}

func total(intervals []Interval) int64 {
	var ms int64
	for _, interval := range intervals {
		ms += (interval.End - interval.Start).Milliseconds()
	}
	return ms
}

// quietThreshold is the level under which a frame counts as quiet: above the
// recording's noise floor (its 10th percentile) by AboveFloorDB, but never
// closer than BelowSpeechDB to its speech (the 90th percentile inside the
// ranges), so that a recording with few pauses does not lose soft speech.
func quietThreshold(materials []Interval, ranges [][]Interval, level []float32, settings PauseCompression) float64 {
	var whole, speech levelHistogram
	for _, value := range level {
		whole.add(value)
	}
	for i, material := range ranges {
		for _, span := range material {
			frames := newFrameSpan(Interval{Start: materials[i].Start + span.Start, End: materials[i].Start + span.End}, len(level))
			for frame := frames.first; frame < frames.end; frame++ {
				speech.add(level[frame])
			}
		}
	}
	floor := max(whole.percentile(10), noiseFloorLimit)
	return min(floor+settings.AboveFloorDB, speech.percentile(90)-settings.BelowSpeechDB)
}

// levelHistogram counts levels in half-decibel bins from silentDB to 0 dBFS.
type levelHistogram struct {
	bins  [-silentDB*2 + 1]int
	count int
}

func (h *levelHistogram) add(value float32) {
	bin := int((float64(value) - silentDB) * 2)
	h.bins[min(max(bin, 0), len(h.bins)-1)]++
	h.count++
}

func (h *levelHistogram) percentile(p int) float64 {
	if h.count == 0 {
		return silentDB
	}
	rank := (h.count*p + 99) / 100
	seen := 0
	for bin, count := range h.bins {
		seen += count
		if seen >= max(rank, 1) {
			return float64(bin)/2 + silentDB
		}
	}
	return 0
}

// frameSpan is the frames a range covers: those it overlaps.
type frameSpan struct{ first, end int }

func newFrameSpan(interval Interval, frames int) frameSpan {
	first := int(interval.Start / FeatureFrame)
	end := int((interval.End + FeatureFrame - 1) / FeatureFrame)
	return frameSpan{first: min(first, frames), end: min(max(end, first), frames)}
}

func (s frameSpan) all() []bool {
	keep := make([]bool, s.end-s.first)
	for i := range keep {
		keep[i] = true
	}
	return keep
}

// intervals turns the kept frames back into intervals, clipped to the range
// (its first and last frame may be partly outside it). Frames past the end of
// the features (the last partial frame) are kept with the range's end.
func (s frameSpan) intervals(keep []bool, within Interval) []Interval {
	var result []Interval
	for i := 0; i < len(keep); {
		if !keep[i] {
			i++
			continue
		}
		j := i
		for j < len(keep) && keep[j] {
			j++
		}
		start := max(time.Duration(s.first+i)*FeatureFrame, within.Start)
		end := min(time.Duration(s.first+j)*FeatureFrame, within.End)
		if j == len(keep) {
			end = within.End
		}
		if end > start {
			result = append(result, Interval{Start: start, End: end})
		}
		i = j
	}
	if len(keep) == 0 && within.End > within.Start {
		// The range lies past the features: nothing is known about it.
		result = append(result, within)
	}
	return result
}

func frames(d time.Duration) int { return int((d + FeatureFrame - 1) / FeatureFrame) }

func cutPauses(keep []bool, span frameSpan, level []float32, threshold float64, settings PauseCompression) {
	minimum, edge := frames(settings.Minimum), frames(settings.Keep)
	for i := 0; i < len(keep); {
		if float64(level[span.first+i]) >= threshold {
			i++
			continue
		}
		j := i
		for j < len(keep) && float64(level[span.first+j]) < threshold {
			j++
		}
		atStart, atEnd := i == 0, j == len(keep)
		switch {
		case atStart && atEnd:
			// Nothing audible in the whole range.
			clear(keep)
		case atStart:
			for k := i; k < j-edge; k++ {
				keep[k] = false
			}
		case atEnd:
			for k := i + edge; k < j; k++ {
				keep[k] = false
			}
		case j-i >= minimum:
			for k := i + edge; k < j-edge; k++ {
				keep[k] = false
			}
		}
		i = j
	}
}

func cutStationary(keep []bool, span frameSpan, features Features, threshold float64, settings StationaryCompression) {
	minimum, keepMinimum := frames(settings.Minimum), frames(settings.KeepMinimum)
	steady := func(i int) bool {
		frame := span.first + i
		return keep[i] && float64(features.Level[frame]) >= threshold && float64(features.Flux[frame]) < settings.FluxDB
	}
	for i := 0; i < len(keep); {
		if !steady(i) {
			i++
			continue
		}
		j := i
		for j < len(keep) && steady(j) {
			j++
		}
		if length := j - i; length >= minimum {
			kept := min(max(keepMinimum, (length*settings.KeepPercent+50)/100), length)
			drop := length - kept
			from := i + (length-drop)/2
			for k := from; k < from+drop; k++ {
				keep[k] = false
			}
		}
		i = j
	}
}
