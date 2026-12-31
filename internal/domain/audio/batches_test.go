package audio

import (
	"reflect"
	"testing"
)

func TestPlanRecognitionBatchesKeepsRangesWholeAndPausesBetweenUtterances(t *testing.T) {
	ranges := [][2]int64{{1000, 1400}, {1500, 1700}, {2000, 2300}, {9000, 9300}, {12000, 14500}}
	got := PlanRecognitionBatches(ranges, 1500, MaximumPauseMS)
	want := []RecognitionBatch{
		// A pause shorter than PauseMS is left out; a longer one is kept.
		{DurationMS: 1200, Parts: []RecognitionPart{{0, 400, 1000, 1400}, {400, 600, 1500, 1700}, {900, 1200, 2000, 2300}}},
		{DurationMS: 300, Parts: []RecognitionPart{{0, 300, 9000, 9300}}},
		// Only a range longer than a whole batch is cut, and its pieces join without a pause.
		{DurationMS: 1500, Parts: []RecognitionPart{{0, 1500, 12000, 13500}}},
		{DurationMS: 1000, Parts: []RecognitionPart{{0, 1000, 13500, 14500}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if PlanRecognitionBatches(nil, 1000, 0) != nil {
		t.Fatal("no ranges, no batches")
	}
}

func TestPauseFollowsTheSourceUpToTheLimit(t *testing.T) {
	for _, c := range []struct {
		limit     PauseLimit
		gap, want int64
	}{
		{MaximumPauseMS, 0, 0}, {MaximumPauseMS, 249, 0}, {MaximumPauseMS, 250, 250}, {MaximumPauseMS, 999, 999},
		{MaximumPauseMS, 1000, 1000}, {MaximumPauseMS, 1001, 1000}, {MaximumPauseMS, 68_000, 1000},
		{600, 249, 0}, {600, 500, 500}, {600, 68_000, 600},
		// Without a limit, and with the lowest, a pause is PauseMS as it was.
		{0, 249, 0}, {0, 600, 250}, {0, 68_000, 250}, {PauseMS, 600, 250},
	} {
		if got := c.limit.Pause(c.gap); got != c.want {
			t.Errorf("limit %d, a gap of %d ms: %d, want %d", c.limit, c.gap, got, c.want)
		}
		// The planner of one recording and that of several put the same pause.
		ranges := [][2]int64{{0, 500}, {500 + c.gap, 1000 + c.gap}}
		alone := PlanRecognitionBatches(ranges, 10_000, c.limit)
		together := PackRecordings([]Recording{{ID: 1, Ranges: ranges, Pauses: c.limit}}, 10_000, 1, 250)
		if len(alone) != 1 || alone[0].DurationMS != 1000+c.want || alone[0].Parts[1].StartMS != 500+c.want ||
			!reflect.DeepEqual(together, [][]PackedBatch{{{1, alone[0]}}}) {
			t.Errorf("limit %d, a gap of %d ms: alone %+v, together %+v", c.limit, c.gap, alone, together)
		}
	}
	for limit, want := range map[PauseLimit]bool{0: true, 249: false, 250: true, 1000: true, 1001: false, -1: false} {
		if limit.Valid() != want {
			t.Errorf("limit %d: valid %v", limit, !want)
		}
	}
}

func TestThePauseCountsTowardsTheLimitOfARequest(t *testing.T) {
	ranges := [][2]int64{{0, 1000}, {5000, 6000}}
	if got := PlanRecognitionBatches(ranges, 3000, MaximumPauseMS); len(got) != 1 || got[0].DurationMS != 3000 {
		t.Fatalf("they fit with the pause: %+v", got)
	}
	// The pause is dropped with the join: the second request starts at 0.
	if got := PlanRecognitionBatches(ranges, 2999, MaximumPauseMS); len(got) != 2 || got[1].Parts[0].StartMS != 0 || got[1].DurationMS != 1000 {
		t.Fatalf("they do not: %+v", got)
	}
}
