package audio

import (
	"slices"
	"testing"
	"time"
)

func TestSpeechIntervals(t *testing.T) {
	const s = time.Second
	tests := []struct {
		name    string
		silence []Interval
		want    []Interval
	}{
		{"no silence", nil, []Interval{{0, 10 * s}}},
		{"all silent", []Interval{{0, 10 * s}}, nil},
		{"leading and trailing silence",
			[]Interval{{0, 2 * s}, {8 * s, 10 * s}},
			[]Interval{{1750 * time.Millisecond, 8250 * time.Millisecond}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SpeechIntervals(10*s, tt.silence, 250*time.Millisecond, 500*time.Millisecond)
			if err != nil || !slices.Equal(got, tt.want) {
				t.Fatalf("SpeechIntervals = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}
