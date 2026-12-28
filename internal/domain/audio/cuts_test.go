package audio

import (
	"testing"
	"time"
)

func at(from, to int) Interval {
	return Interval{Start: time.Duration(from) * time.Millisecond, End: time.Duration(to) * time.Millisecond}
}

func TestCutsMeasureTheSilenceOfTheSourceWithoutThePadding(t *testing.T) {
	duration := 20 * time.Second
	silence := []Interval{at(1_000, 4_000), at(5_000, 8_001), at(9_000, 9_600), at(11_000, 20_000)}
	materials, err := SpeechIntervals(duration, silence, 150*time.Millisecond, 0)
	if err != nil || len(materials) != 4 {
		t.Fatalf("%v %v", materials, err)
	}
	cuts := Cuts(materials, Voiced(duration, silence))
	if cuts[0] != nil {
		t.Fatalf("nothing is before the first material: %+v", cuts[0])
	}
	// Exactly three seconds is asked about, a millisecond more is not.
	want := []Cut{{3 * time.Second, true}, {3_001 * time.Millisecond, false}, {600 * time.Millisecond, true}}
	for i, cut := range cuts[1:] {
		if *cut != want[i] {
			t.Errorf("cut %d: %+v, want %+v", i+1, *cut, want[i])
		}
	}
}

func TestCutsWithoutVoicedSpansAndInsideSpeech(t *testing.T) {
	// A detection without voiced spans leaves the materials' own edges.
	if cut := Cuts([]Interval{at(0, 1_000), at(3_500, 5_000)}, nil)[1]; *cut != (Cut{2_500 * time.Millisecond, true}) {
		t.Fatalf("%+v", *cut)
	}
	// A material cut at its greatest length has no silence before the next.
	if cut := Cuts([]Interval{at(0, 1_000), at(1_000, 1_500)}, []Interval{at(0, 1_500)})[1]; *cut != (Cut{0, true}) {
		t.Fatalf("%+v", *cut)
	}
	// Spans outside the two materials do not shorten the silence.
	if cut := Cuts([]Interval{at(0, 1_000), at(5_000, 6_000)}, []Interval{at(200, 900), at(2_000, 2_100), at(5_100, 5_900)})[1]; *cut != (Cut{4_200 * time.Millisecond, false}) {
		t.Fatalf("%+v", *cut)
	}
}
