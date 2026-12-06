package audio

import (
	"testing"
	"time"
)

func TestBrowserVADValidatesAgainstProbe(t *testing.T) {
	vad := BrowserVAD{
		SchemaVersion: 1, Method: "browser", Model: "silero-vad-legacy",
		DurationMS: 1000, SpeechMS: 800, SegmentCount: 2,
		Segments: [][]int64{{100, 400}, {500, 1000}},
	}
	intervals, err := vad.Intervals(980*time.Millisecond, 100)
	if err != nil || len(intervals) != 2 || intervals[1].End != 980*time.Millisecond {
		t.Fatalf("intervals=%v, err=%v", intervals, err)
	}
	if _, err := vad.Intervals(800*time.Millisecond, 100); err == nil {
		t.Fatal("accepted metadata for a different recording duration")
	}
	vad.Segments[1][0] = 399
	if _, err := vad.Intervals(time.Second, 100); err == nil {
		t.Fatal("accepted overlapping windows")
	}
}
