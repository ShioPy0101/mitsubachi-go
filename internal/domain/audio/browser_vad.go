package audio

import (
	"encoding/base64"
	"fmt"
	"time"
)

// BrowserFrame is the length of one frame of the browser's speech detection
// (Silero Legacy at 16 kHz, 1536 samples).
const BrowserFrame = 96 * time.Millisecond

// BrowserVAD timestamps use milliseconds on the source file timeline.
// Segments are the material boundaries the browser made. From schema version
// 2, VoicedFrames carries, from the same inference, one bit per frame (the
// first frame in the high bit of the first byte) set where the frame was not
// quiet: the voiced spans that recognition intervals are cut from.
type BrowserVAD struct {
	SchemaVersion int       `json:"schema_version"`
	Method        string    `json:"method"`
	Model         string    `json:"model"`
	DurationMS    int64     `json:"duration_ms"`
	SpeechMS      int64     `json:"speech_ms"`
	SegmentCount  int       `json:"segment_count"`
	Segments      [][]int64 `json:"segments"`
	VoicedFrames  string    `json:"voiced_frames,omitempty"`
}

// Speech checks the browser's result like Intervals and also reads its voiced
// frames. A version 1 result reports no voiced spans.
func (v BrowserVAD) Speech(duration, maximum time.Duration, limit int) (Speech, error) {
	material, err := v.Intervals(duration, maximum, limit)
	if err != nil {
		return Speech{}, err
	}
	if v.SchemaVersion == 1 {
		return Speech{Material: material}, nil
	}
	bits, err := base64.StdEncoding.DecodeString(v.VoicedFrames)
	frames := (v.DurationMS + BrowserFrame.Milliseconds() - 1) / BrowserFrame.Milliseconds()
	// The browser counts frames from the resampled audio, which may be a frame
	// longer than the rounded duration.
	if difference := int64(len(bits)) - (frames+7)/8; err != nil || difference < -1 || difference > 1 {
		return Speech{}, fmt.Errorf("browser VAD voiced frames do not match its duration")
	}
	voiced := []Interval{}
	for frame := int64(0); frame < int64(len(bits))*8; frame++ {
		if bits[frame/8]&(0x80>>(frame%8)) == 0 {
			continue
		}
		start := time.Duration(frame) * BrowserFrame
		if start >= duration {
			break
		}
		end := min(start+BrowserFrame, duration)
		if n := len(voiced); n > 0 && voiced[n-1].End == start {
			voiced[n-1].End = end
			continue
		}
		voiced = append(voiced, Interval{Start: start, End: end})
	}
	return Speech{Material: material, Voiced: voiced}, nil
}

// Intervals checks the browser's result against the probed source. maximum
// and limit are the job's bounds on the length and the segment count; Ruby
// sends them, and the worker never allows more than its own safety bounds.
func (v BrowserVAD) Intervals(duration, maximum time.Duration, limit int) ([]Interval, error) {
	const tolerance = 150 * time.Millisecond
	if maximum <= 0 || limit <= 0 {
		return nil, fmt.Errorf("browser VAD bounds are not set")
	}
	if (v.SchemaVersion != 1 && v.SchemaVersion != 2) || v.Method != "browser" || v.Model != "silero-vad-legacy" ||
		v.DurationMS <= 0 || v.DurationMS > maximum.Milliseconds() || v.Segments == nil ||
		len(v.Segments) != v.SegmentCount || len(v.Segments) > limit ||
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
