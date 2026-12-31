package audio

import (
	"math/rand"
	"reflect"
	"testing"
)

func recording(id int64, lengths ...int64) Recording {
	r := Recording{ID: id, Pauses: MaximumPauseMS}
	var at int64
	for _, length := range lengths {
		r.Ranges = append(r.Ranges, [2]int64{at, at + length})
		at += length + 1000
	}
	return r
}

func ids(requests [][]PackedBatch) [][]int64 {
	out := make([][]int64, len(requests))
	for i, request := range requests {
		for _, batch := range request {
			out[i] = append(out[i], batch.Recording)
		}
	}
	return out
}

func TestPackRecordingsSendsShortRecordingsTogether(t *testing.T) {
	got := PackRecordings([]Recording{recording(1, 1000), recording(2, 2000), recording(3, 3000)}, 10_000, 20, 250)
	if want := [][]int64{{1, 2, 3}}; !reflect.DeepEqual(ids(got), want) {
		t.Fatalf("requests %v, want %v", ids(got), want)
	}
}

func TestPackRecordingsFitsWholeRecordingsWhateverTheirOrder(t *testing.T) {
	// In the order given, a window would send 6+3, 7, 4+... : three requests.
	got := PackRecordings([]Recording{recording(1, 6000), recording(2, 3000), recording(3, 6500), recording(4, 3500)}, 10_000, 20, 250)
	if want := [][]int64{{1, 4}, {2, 3}}; !reflect.DeepEqual(ids(got), want) {
		t.Fatalf("requests %v, want %v", ids(got), want)
	}
	for _, request := range got {
		for _, batch := range request {
			if len(batch.Parts) != 1 {
				t.Fatalf("a recording was cut without need: %+v", batch)
			}
		}
	}
}

func TestPackRecordingsCutsAtAPauseOnlyWhenItSavesARequest(t *testing.T) {
	// Three recordings of 6 s, pauses included, fit no two together; end to end
	// they need two.
	six := []int64{750, 750, 750, 750}
	got := PackRecordings([]Recording{recording(1, six...), recording(2, six...), recording(3, six...)}, 10_000, 20, 250)
	if want := [][]int64{{1, 2}, {2, 3}}; !reflect.DeepEqual(ids(got), want) {
		t.Fatalf("requests %v, want %v", ids(got), want)
	}
}

func TestPackRecordingsHonoursTheRecordingLimit(t *testing.T) {
	got := PackRecordings([]Recording{recording(1, 100), recording(2, 100), recording(3, 100)}, 10_000, 2, 250)
	if want := [][]int64{{1, 2}, {3}}; !reflect.DeepEqual(ids(got), want) {
		t.Fatalf("requests %v, want %v", ids(got), want)
	}
}

// Whatever the plan, it sends exactly the ranges given, in order, within the
// limits, and never more requests than sending each recording on its own.
func TestPackRecordingsKeepsEveryRangeWithinTheLimits(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	for round := range 2000 {
		maximum := int64(2000 + random.Intn(20_000))
		limit := 1 + random.Intn(6)
		recordings := make([]Recording, 1+random.Intn(8))
		separate := 0
		for i := range recordings {
			recordings[i].ID, recordings[i].Pauses = int64(i+1), []PauseLimit{0, PauseMS, 600, MaximumPauseMS}[random.Intn(4)]
			var at int64
			for range 1 + random.Intn(12) {
				at += int64(random.Intn(1500))
				if n := len(recordings[i].Ranges); n > 0 && at == recordings[i].Ranges[n-1][1] {
					at++
				}
				length := int64(1 + random.Intn(6000))
				recordings[i].Ranges = append(recordings[i].Ranges, [2]int64{at, at + length})
				at += length
			}
			separate += len(PlanRecognitionBatches(recordings[i].Ranges, maximum, recordings[i].Pauses))
		}
		requests := PackRecordings(recordings, maximum, limit, 250)
		if len(requests) > separate {
			t.Fatalf("round %d: %d requests, %d when sent alone", round, len(requests), separate)
		}
		sent := map[int64][][2]int64{}
		for _, request := range requests {
			var used int64
			seen := map[int64]bool{}
			for i, batch := range request {
				if seen[batch.Recording] {
					t.Fatalf("round %d: recording %d twice in a request", round, batch.Recording)
				}
				seen[batch.Recording] = true
				if i > 0 {
					used += 250
				}
				used += batch.DurationMS
				var end, source int64
				for _, part := range batch.Parts {
					gap := part.StartMS - end
					if (end == 0 && gap != 0) || (end > 0 && gap != recordings[batch.Recording-1].Pauses.Pause(part.SourceStartMS-source)) ||
						part.EndMS-part.StartMS != part.SourceEndMS-part.SourceStartMS || part.EndMS <= part.StartMS {
						t.Fatalf("round %d: invalid part %+v", round, part)
					}
					end, source = part.EndMS, part.SourceEndMS
					ranges := sent[batch.Recording]
					if n := len(ranges); n > 0 && ranges[n-1][1] == part.SourceStartMS {
						ranges[n-1][1] = part.SourceEndMS
					} else {
						ranges = append(ranges, [2]int64{part.SourceStartMS, part.SourceEndMS})
					}
					sent[batch.Recording] = ranges
				}
				if end != batch.DurationMS {
					t.Fatalf("round %d: duration %d, parts end at %d", round, batch.DurationMS, end)
				}
			}
			if used > maximum || len(request) > limit || len(request) == 0 {
				t.Fatalf("round %d: request of %d ms and %d recordings (limits %d, %d)", round, used, len(request), maximum, limit)
			}
		}
		for _, r := range recordings {
			if !reflect.DeepEqual(sent[r.ID], r.Ranges) {
				t.Fatalf("round %d: recording %d sent %v, want %v", round, r.ID, sent[r.ID], r.Ranges)
			}
		}
	}
}
