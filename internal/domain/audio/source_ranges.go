package audio

import "slices"

// MergeSourceRanges keeps the union of real source ranges, preserving gaps
// removed from the provider input. Ranges are integer milliseconds.
func MergeSourceRanges(ranges [][2]int64) [][2]int64 {
	if len(ranges) == 0 {
		return nil
	}
	slices.SortFunc(ranges, func(a, b [2]int64) int {
		if a[0] < b[0] {
			return -1
		}
		if a[0] > b[0] {
			return 1
		}
		return 0
	})
	result := make([][2]int64, 0, len(ranges))
	for _, span := range ranges {
		if span[1] <= span[0] {
			continue
		}
		if n := len(result); n > 0 && span[0] <= result[n-1][1] {
			result[n-1][1] = max(result[n-1][1], span[1])
			continue
		}
		result = append(result, span)
	}
	return result
}
