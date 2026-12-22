package audio

import (
	"reflect"
	"testing"
)

func TestPlanRecognitionBatchesKeepsRangesWholeAndPausesBetweenUtterances(t *testing.T) {
	ranges := [][2]int64{{1000, 1400}, {1500, 1700}, {2000, 2300}, {9000, 9300}, {12000, 14500}}
	got := PlanRecognitionBatches(ranges, 1500)
	want := []RecognitionBatch{
		// A pause shorter than PauseMS is left out; a longer one becomes PauseMS.
		{DurationMS: 1150, Parts: []RecognitionPart{{0, 400, 1000, 1400}, {400, 600, 1500, 1700}, {850, 1150, 2000, 2300}}},
		{DurationMS: 300, Parts: []RecognitionPart{{0, 300, 9000, 9300}}},
		// Only a range longer than a whole batch is cut, and its pieces join without a pause.
		{DurationMS: 1500, Parts: []RecognitionPart{{0, 1500, 12000, 13500}}},
		{DurationMS: 1000, Parts: []RecognitionPart{{0, 1000, 13500, 14500}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if PlanRecognitionBatches(nil, 1000) != nil {
		t.Fatal("no ranges, no batches")
	}
}
