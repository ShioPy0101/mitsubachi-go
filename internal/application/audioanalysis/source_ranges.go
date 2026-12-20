package audioanalysis

import (
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
	"time"
)

// Intersect the restored request time with each original piece individually.
// In particular, crossing a join does not claim the removed gap as speech.
func requestSourceRanges(pieces []audio.Interval, offset time.Duration, start, end float64) [][2]int64 {
	from, to := time.Duration(max(0, start)*float64(time.Second)), time.Duration(max(start, end)*float64(time.Second))
	var cursor time.Duration
	var ranges [][2]int64
	for _, piece := range pieces {
		length := piece.End - piece.Start
		left, right := max(from, cursor), min(to, cursor+length)
		if right > left {
			absoluteStart, absoluteEnd := offset+piece.Start+left-cursor, offset+piece.Start+right-cursor
			if absoluteEnd.Milliseconds() > absoluteStart.Milliseconds() {
				ranges = append(ranges, [2]int64{absoluteStart.Milliseconds(), absoluteEnd.Milliseconds()})
			}
		}
		cursor += length
	}
	return audio.MergeSourceRanges(ranges)
}
