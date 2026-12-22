package audio

import (
	"reflect"
	"testing"
)

func TestPlanRecognitionBatchesKeepsRangesWholeAndBackToBack(t *testing.T) {
	ranges := [][2]int64{{1000, 1400}, {2000, 2500}, {9000, 9300}, {12000, 14500}}
	got := PlanRecognitionBatches(ranges, 1000)
	want := []RecognitionBatch{
		{DurationMS: 900, Parts: []RecognitionPart{{0, 400, 1000, 1400}, {400, 900, 2000, 2500}}},
		{DurationMS: 300, Parts: []RecognitionPart{{0, 300, 9000, 9300}}},
		// Only a range longer than a whole batch is cut.
		{DurationMS: 1000, Parts: []RecognitionPart{{0, 1000, 12000, 13000}}},
		{DurationMS: 1000, Parts: []RecognitionPart{{0, 1000, 13000, 14000}}},
		{DurationMS: 500, Parts: []RecognitionPart{{0, 500, 14000, 14500}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if PlanRecognitionBatches(nil, 1000) != nil {
		t.Fatal("no ranges, no batches")
	}
}
