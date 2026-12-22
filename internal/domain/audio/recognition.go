package audio

import (
	"sort"
	"time"
)

// Speech is what one pass of speech detection found in a source, on the
// source timeline. The detection method decides both: Material are the
// boundaries of the material files, made the way that method always has;
// Voiced is where it heard speech, without any hold-over or padding. A method
// that reports no Voiced leaves it nil.
type Speech struct {
	Material []Interval
	Voiced   []Interval
}

// Recognition is how the audio sent for recognition is cut down from the
// source: speech keeps Before and After of its surroundings, and the rest of
// a pause is left out. Speech itself is never sped up or cut. The zero value
// sends the speech regions (the materials) whole.
type Recognition struct {
	Enabled bool
	Before  time.Duration
	After   time.Duration
}

// RecognitionRanges returns the ranges of the source to send for
// recognition, on the source timeline. They depend on the speech alone: the
// voiced spans with their margins, merged where they meet, within the speech
// regions the materials were made from (so a blip too short to be a material
// is not sent either; a region with no voiced span is sent whole). Material boundaries are where the recording is
// stored, not where speech stops: two materials that touch are one region,
// and no range is cut at their boundary. Without voiced spans (or when
// recognition is not cut down) the speech regions are sent whole.
func RecognitionRanges(materials, voiced []Interval, settings Recognition) []Interval {
	regions := union(materials)
	if !settings.Enabled || voiced == nil {
		return regions
	}
	var ranges []Interval
	for _, region := range regions {
		first := sort.Search(len(voiced), func(k int) bool { return voiced[k].End > region.Start })
		if first == len(voiced) || voiced[first].Start >= region.End {
			// The detection heard speech here but no voiced span: sent whole
			// rather than dropped.
			ranges = append(ranges, region)
			continue
		}
		for _, span := range voiced[first:] {
			if span.Start >= region.End {
				break
			}
			start := max(span.Start-settings.Before, region.Start)
			end := min(span.End+settings.After, region.End)
			if n := len(ranges); n > 0 && start <= ranges[n-1].End {
				ranges[n-1].End = max(ranges[n-1].End, end)
				continue
			}
			ranges = append(ranges, Interval{Start: start, End: end})
		}
	}
	return ranges
}

// union merges ordered intervals that overlap or touch.
func union(intervals []Interval) []Interval {
	var merged []Interval
	for _, interval := range intervals {
		if n := len(merged); n > 0 && interval.Start <= merged[n-1].End {
			merged[n-1].End = max(merged[n-1].End, interval.End)
			continue
		}
		merged = append(merged, interval)
	}
	return merged
}

// Within returns the parts of ranges inside window, relative to its start:
// a material's share of the recognition ranges, for the per-material
// transcription that reads the material's own file.
func Within(ranges []Interval, window Interval) []Interval {
	var inside []Interval
	for _, r := range ranges {
		start, end := max(r.Start, window.Start), min(r.End, window.End)
		if end > start {
			inside = append(inside, Interval{Start: start - window.Start, End: end - window.Start})
		}
	}
	return inside
}

// Voiced returns the spans between the silences on a timeline of the given
// duration: where a silence detection heard sound.
func Voiced(duration time.Duration, silence []Interval) []Interval {
	voiced := []Interval{}
	var cursor time.Duration
	for _, quiet := range silence {
		if quiet.Start > cursor {
			voiced = append(voiced, Interval{Start: cursor, End: quiet.Start})
		}
		cursor = max(cursor, quiet.End)
	}
	if cursor < duration {
		voiced = append(voiced, Interval{Start: cursor, End: duration})
	}
	return voiced
}

// LongSilence keeps the silences of at least the given length. A silence
// detection run with a shorter minimum reports every longer silence with the
// same bounds, so this gives what a run with the longer minimum would have.
func LongSilence(silence []Interval, minimum time.Duration) []Interval {
	long := make([]Interval, 0, len(silence))
	for _, quiet := range silence {
		if quiet.End-quiet.Start >= minimum {
			long = append(long, quiet)
		}
	}
	return long
}
