package audio

import (
	"fmt"
	"time"
)

// BrowserVAD timestamps use milliseconds on the source file timeline.
type BrowserVAD struct {
	SchemaVersion int       `json:"schema_version"`
	Method        string    `json:"method"`
	Model         string    `json:"model"`
	DurationMS    int64     `json:"duration_ms"`
	SpeechMS      int64     `json:"speech_ms"`
	SegmentCount  int       `json:"segment_count"`
	Segments      [][]int64 `json:"segments"`
}

func (v BrowserVAD) Intervals(duration time.Duration, limit int) ([]Interval, error) {
	const tolerance = 150 * time.Millisecond
	const maxDurationMS = (2 * time.Hour) / time.Millisecond
	if v.SchemaVersion != 1 || v.Method != "browser" || v.Model != "silero-vad-legacy" ||
		v.DurationMS <= 0 || v.DurationMS > int64(maxDurationMS) || v.Segments == nil ||
		len(v.Segments) != v.SegmentCount || len(v.Segments) > 100 ||
		(limit > 0 && len(v.Segments) > limit) ||
		(duration-time.Duration(v.DurationMS)*time.Millisecond).Abs() > tolerance {
		return nil, fmt.Errorf("browser VAD metadata does not match probed audio")
	}
	var cursor, speechMS int64
	intervals := make([]Interval, 0, len(v.Segments))
	for _, segment := range v.Segments {
		if len(segment) != 2 || segment[0] < cursor || segment[1] <= segment[0] || segment[1] > v.DurationMS {
			return nil, fmt.Errorf("invalid browser VAD segment")
		}
		start := time.Duration(segment[0]) * time.Millisecond
		end := min(time.Duration(segment[1])*time.Millisecond, duration)
		if end <= start {
			return nil, fmt.Errorf("browser VAD segment is outside the source audio")
		}
		speechMS += segment[1] - segment[0]
		cursor = segment[1]
		intervals = append(intervals, Interval{Start: start, End: end})
	}
	if speechMS != v.SpeechMS {
		return nil, fmt.Errorf("incorrect browser VAD speech duration")
	}
	return intervals, nil
}
