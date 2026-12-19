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

// Recognition is how the audio sent for recognition is cut down from a
// material: speech keeps Before and After of its surroundings, and the rest of
// a pause is left out. Speech itself is never sped up or cut. The zero value
// sends every material whole.
type Recognition struct {
	Enabled bool
	Before  time.Duration
	After   time.Duration
}

// RecognitionIntervals returns, for each material, the ranges of it to send for
// recognition, relative to the material's start. They come from the same
// detection as the materials and never leave the material they belong to, so
// every result maps back to exactly one material. A material gets itself whole
// when recognition is not cut down, when the detection reported no voiced
// spans, or when none falls inside it.
func RecognitionIntervals(materials, voiced []Interval, settings Recognition) [][]Interval {
	ranges := make([][]Interval, len(materials))
	for i, material := range materials {
		var kept []Interval
		if settings.Enabled && voiced != nil {
			// The first voiced span that ends after the material starts.
			first := sort.Search(len(voiced), func(k int) bool { return voiced[k].End > material.Start })
			for _, span := range voiced[first:] {
				if span.Start >= material.End {
					break
				}
				start := max(span.Start-settings.Before, material.Start)
				end := min(span.End+settings.After, material.End)
				if n := len(kept); n > 0 && start <= kept[n-1].End {
					kept[n-1].End = max(kept[n-1].End, end)
					continue
				}
				kept = append(kept, Interval{Start: start, End: end})
			}
		}
		if len(kept) == 0 {
			kept = []Interval{material}
		}
		for k := range kept {
			kept[k].Start -= material.Start
			kept[k].End -= material.Start
		}
		ranges[i] = kept
	}
	return ranges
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
