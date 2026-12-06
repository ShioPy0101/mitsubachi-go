package audio

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSpeechIntervals(t *testing.T) {
	const s = time.Second
	const prefix = "[silencedetect @ 0x1234] "
	tests := []struct {
		name string
		log  string
		want []Interval
	}{
		{"no silence", "", []Interval{{0, 10 * s}}},
		{"all silent", prefix + "silence_start: 0\n" + prefix + "silence_end: 10 | silence_duration: 10\n", nil},
		{"leading and trailing silence",
			prefix + "silence_start: 0\n" + prefix + "silence_end: 2 | silence_duration: 2\n" +
				prefix + "silence_start: 8\n",
			[]Interval{{1750 * time.Millisecond, 8250 * time.Millisecond}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SpeechIntervals(strings.NewReader(tt.log), 10*s, 250*time.Millisecond, 500*time.Millisecond)
			if err != nil || !slices.Equal(got, tt.want) {
				t.Fatalf("SpeechIntervals = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}
