package audio

import (
	"sort"
	"time"
)

// ContinuationSilence is the longest silence in the source at which two
// neighbouring candidates may still be one announcement. It only chooses the
// cuts put to the review: whether the speech goes on is judged there. This is
// the one place that holds the value; Ruby and the Gateway get the outcome.
const ContinuationSilence = 3 * time.Second

// Cut is what the source has between a material and the one before it.
type Cut struct {
	// Silence is the time between the two voices in the source. The padding
	// of the materials and the compression of what is sent do not count.
	Silence     time.Duration
	MayContinue bool
}

// Cuts returns, for each material, the cut before it; the first has none. A
// voice too faint or short for a material of its own lies within the silence.
// Where voiced has no span in a material, the material's own edge counts.
func Cuts(materials, voiced []Interval) []*Cut {
	cuts := make([]*Cut, len(materials))
	for i := 1; i < len(materials); i++ {
		before, after := materials[i-1], materials[i]
		end, start := before.End, after.Start
		// The last span that starts within the material before the cut.
		if k := sort.Search(len(voiced), func(k int) bool { return voiced[k].Start >= before.End }) - 1; k >= 0 && voiced[k].End > before.Start {
			end = min(voiced[k].End, before.End)
		}
		// The first span that ends within the material after it.
		if k := sort.Search(len(voiced), func(k int) bool { return voiced[k].End > after.Start }); k < len(voiced) && voiced[k].Start < after.End {
			start = max(voiced[k].Start, after.Start)
		}
		silence := max(start-end, 0)
		cuts[i] = &Cut{Silence: silence, MayContinue: silence <= ContinuationSilence}
	}
	return cuts
}
