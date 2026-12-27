package transcriptionbatch

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/repetition"
)

// All text here is made up.
var (
	loop   = strings.Fields("Please stand behind the yellow line while the green train arrives at platform nine today.")
	speech = strings.Fields("The museum service calls at Harbour Street and Old Quay.")
)

// threeRecordings are a minute each, sent in one request: they start at 0,
// 60,250 and 120,500 ms of it, and at 0 of their own source.
func threeRecordings() []Job {
	jobs := make([]Job, 3)
	for i := range jobs {
		jobs[i] = batch(int64(i+1), [2]int64{0, 60_000})
		jobs[i].OrganizationID, jobs[i].Attempt = 3, 1
		jobs[i].SourcePath = "/recordings/" + string(rune('a'+i)) + ".wav"
	}
	return jobs
}

const (
	secondStart = 60_000 + GroupPaddingMS
	thirdStart  = 2 * secondStart
	requestEnd  = thirdStart + 60_000
)

// spokenAt says words one after another from start, each lasting ms.
func spokenAt(start, ms int64, words ...string) []Piece {
	pieces := make([]Piece, len(words))
	for i, word := range words {
		pieces[i] = timedPiece(word, start+int64(i)*ms, start+int64(i+1)*ms)
	}
	return pieces
}

func looped(start int64, times int) []Piece {
	return spokenAt(start, 1, slices.Repeat(loop, times)...)
}

// answerOf runs one request of the three recordings against a fixed answer.
func answerOf(t *testing.T, state string, pieces ...[]Piece) *fakeQueue {
	t.Helper()
	queue := &fakeQueue{groups: [][]Job{threeRecordings()}}
	gateway := &countingGateway{inner: stateGateway{state: state, pieces: slices.Concat(pieces...)}}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(gateway.calls) != 1 || len(queue.requests) != 1 {
		t.Fatalf("one provider request and one saved answer expected: %v, %d", gateway.calls, len(queue.requests))
	}
	assertReplay(t, queue)
	return queue
}

type stateGateway struct {
	state  string
	pieces []Piece
}

func (g stateGateway) TranscribeBatch(context.Context, []byte, []Part, []Activity) (Transcript, error) {
	return Transcript{Pieces: g.pieces, ProviderState: g.state, AnswerGzip: "packed",
		Exchange: &audioanalysis.Exchange{ProviderState: g.state, ProviderStatus: 200}, Metrics: Metrics{RequestCount: 1}}, nil
}

// assertReplay leases every batch again with the saved answer, as Ruby gives
// it back (through JSON), and expects what the first run reported.
func assertReplay(t *testing.T, first *fakeQueue) {
	t.Helper()
	saved := first.requests[0]
	for i, job := range threeRecordings() {
		wire, _ := json.Marshal(SavedResponse{ID: 1, Position: i, BatchCount: 3, RequestMS: saved.RequestMS, Parts: saved.Parts, Response: *saved.Response})
		job.Saved = &SavedResponse{}
		if err := json.Unmarshal(wire, job.Saved); err != nil {
			t.Fatal(err)
		}
		queue := &fakeQueue{groups: [][]Job{{job}}, permitErr: errors.New("nothing may be sent")}
		if _, err := (Worker{Queue: queue, Media: fakeMedia{}, Gateway: answeredGateway{err: errors.New("not asked")}}).RunOne(context.Background()); err != nil {
			t.Fatal(err)
		}
		was, wasDone := first.results[job.ID]
		is, isDone := queue.results[job.ID]
		if wasDone != isDone || !reflect.DeepEqual(was.Words, is.Words) || !reflect.DeepEqual(was.Recovery, is.Recovery) ||
			!reflect.DeepEqual(was.Timeline, is.Timeline) || was.NoSpeech != is.NoSpeech {
			t.Fatalf("batch %d differs when resumed:\n%+v\n%+v", job.ID, was, is)
		}
		failed, again := first.failures[job.ID], queue.failures[job.ID]
		if failed.Reason != again.Reason || !reflect.DeepEqual(failed.Recovery, again.Recovery) || again.Retryable || again.RetryAt != nil {
			t.Fatalf("batch %d fails differently when resumed:\n%+v\n%+v", job.ID, failed, again)
		}
	}
}

func textOf(result Result) string {
	var words []string
	for _, word := range result.Words {
		words = append(words, word.Text)
	}
	return strings.Join(words, " ")
}

func TestAnswerWithoutFaultsIsUsedAsBefore(t *testing.T) {
	queue := answerOf(t, "completed", spokenAt(100, 300, speech...), spokenAt(secondStart, 300, speech...), spokenAt(thirdStart, 300, speech...))
	if len(queue.finished) != 3 || queue.requests[0].Recovery != nil {
		t.Fatalf("finished=%v recovery=%+v", queue.finished, queue.requests[0].Recovery)
	}
	for id, result := range queue.results {
		if textOf(result) != strings.Join(speech, " ") || result.Recovery != nil {
			t.Fatalf("batch %d: %+v", id, result)
		}
	}
}

func TestRepetitionInTheMiddleRecordingLeavesTheOthersWhole(t *testing.T) {
	for _, state := range []string{"completed", "incomplete"} {
		t.Run(state, func(t *testing.T) {
			tail := spokenAt(thirdStart+100, 300, speech...)
			raw := slices.Concat(spokenAt(100, 300, slices.Repeat(speech, 19)...), spokenAt(secondStart, 300, speech...),
				looped(secondStart+3_000, 1020), spokenAt(secondStart+40_000, 300, speech...), tail,
				spokenAt(requestEnd-3_000, 300, speech...))
			queue := answerOf(t, state, raw)
			if !reflect.DeepEqual(queue.finished, []int64{1, 2, 3}) {
				t.Fatalf("finished=%v failures=%+v", queue.finished, queue.failures)
			}
			if got := queue.results[1]; got.Recovery.Status != RecoveryComplete || len(got.Words) != 190 {
				t.Fatalf("first: %d words, %+v", len(got.Words), got.Recovery)
			}
			second := queue.results[2]
			if textOf(second) != strings.Join(slices.Concat(speech, speech), " ") {
				t.Fatalf("second: %q", textOf(second))
			}
			// The times after what was taken out stay the provider's: nothing
			// is moved together.
			if *second.Words[10].StartMS != 40_000 || *second.Words[9].EndMS != 3_000 {
				t.Fatalf("times: %+v %+v", second.Words[9], second.Words[10])
			}
			if want := (&BatchRecovery{Status: RecoveryPartial, Reasons: []string{MissingRepetition},
				Missing: []SourceRange{{StartMS: 3_000, EndMS: 40_000}}, Gaps: []int{10}}); !reflect.DeepEqual(second.Recovery, want) {
				t.Fatalf("recovery: %+v", second.Recovery)
			}
			if got := queue.results[3]; got.Recovery.Status != RecoveryComplete || len(got.Words) != 20 {
				t.Fatalf("third: %+v", got.Recovery)
			}
			// The answer is saved as received, and what was made of it beside it.
			saved := queue.requests[0]
			if !reflect.DeepEqual(saved.Response.Pieces, raw) || saved.Response.ProviderState != state || saved.AnswerGzip != "packed" ||
				saved.Exchange.ProviderState != state {
				t.Fatal("the saved answer was changed")
			}
			removed := saved.Recovery.Repetitions
			if len(removed) != 1 || removed[0].FirstIndex != 200 || removed[0].LastIndex != 200+1020*len(loop)-1 || removed[0].Repeats != 1020 ||
				removed[0].RemovedWords != 1020*len(loop) || !reflect.DeepEqual(removed[0].Pattern, loop) || !reflect.DeepEqual(removed[0].Batches, []int{1}) ||
				*removed[0].ProviderStartMS != secondStart+3_000 || *removed[0].ProviderEndMS != secondStart+3_000+int64(1020*len(loop)) ||
				!slices.Contains(removed[0].Reasons, repetition.ReasonShort) {
				t.Fatalf("removed: %+v", removed)
			}
			if saved.Recovery.ProviderState != state || saved.Recovery.PiecesBefore != len(raw) || saved.Recovery.PiecesAfter != len(raw)-1020*len(loop) {
				t.Fatalf("recovery: %+v", saved.Recovery)
			}
		})
	}
}

func TestRepetitionAcrossRecordings(t *testing.T) {
	// It starts in the first recording, takes up the second and ends in the third.
	queue := answerOf(t, "completed", spokenAt(100, 300, speech...), looped(50_000, 1020), spokenAt(thirdStart+20_000, 300, speech...))
	if !reflect.DeepEqual(queue.finished, []int64{1, 3}) {
		t.Fatalf("finished=%v failures=%+v", queue.finished, queue.failures)
	}
	first, third, second := queue.results[1], queue.results[3], queue.failures[2]
	if textOf(first) != strings.Join(speech, " ") || textOf(third) != textOf(first) ||
		!reflect.DeepEqual(first.Recovery.Missing, []SourceRange{{StartMS: 3_100, EndMS: 60_000}}) ||
		!reflect.DeepEqual(third.Recovery.Missing, []SourceRange{{StartMS: 0, EndMS: 20_000}}) {
		t.Fatalf("around: %+v / %+v", first.Recovery, third.Recovery)
	}
	// The second has no text left, and that is not silence.
	if second.Reason != "transcription_missing" || second.Retryable || second.RetryAt != nil || second.Quota ||
		second.Class != audioanalysis.ClassProviderContract || second.TranscriptionRequestID != 1 ||
		second.Recovery.Status != RecoveryMissing || !reflect.DeepEqual(second.Recovery.Reasons, []string{MissingRepetition}) ||
		!reflect.DeepEqual(second.Recovery.Missing, []SourceRange{{StartMS: 0, EndMS: 60_000}}) {
		t.Fatalf("second: %+v", second)
	}
	if got := queue.requests[0].Recovery.Repetitions[0].Batches; !reflect.DeepEqual(got, []int{0, 1, 2}) {
		t.Fatalf("affected: %v", got)
	}
}

func TestAnswerThatStopsBeforeTheEnd(t *testing.T) {
	pieces := slices.Concat(spokenAt(100, 300, slices.Repeat(speech, 19)...), spokenAt(secondStart, 300, speech...))
	queue := answerOf(t, "incomplete", pieces)
	if !reflect.DeepEqual(queue.finished, []int64{1, 2}) || queue.failures[3].Reason != "transcription_missing" ||
		!reflect.DeepEqual(queue.failures[3].Recovery.Reasons, []string{MissingIncomplete}) {
		t.Fatalf("finished=%v failures=%+v", queue.finished, queue.failures)
	}
	if first, second := queue.results[1].Recovery, queue.results[2].Recovery; first.Status != RecoveryComplete ||
		second.Status != RecoveryPartial || !reflect.DeepEqual(second.Missing, []SourceRange{{StartMS: 3_000, EndMS: 60_000}}) {
		t.Fatalf("recovery: %+v / %+v", first, second)
	}
	// A finished answer that says nothing of the third found no speech there.
	queue = answerOf(t, "completed", pieces)
	if !reflect.DeepEqual(queue.finished, []int64{1, 2, 3}) || len(queue.results[3].Words) != 0 || queue.results[3].Recovery != nil {
		t.Fatalf("silence: finished=%v %+v", queue.finished, queue.results[3])
	}
}

func TestAnswerWithNothingUsable(t *testing.T) {
	for _, state := range []string{"completed", "incomplete"} {
		queue := answerOf(t, state, looped(500, 1020))
		if len(queue.finished) != 0 || len(queue.failures) != 3 {
			t.Fatalf("%s: finished=%v", state, queue.finished)
		}
		requests := 0
		for id, failure := range queue.failures {
			if failure.Reason != "transcription_missing" || failure.Recovery.Reasons[0] != MissingRepetition || failure.Retryable {
				t.Fatalf("%s: batch %d: %+v", state, id, failure)
			}
			requests += failure.RequestCount
		}
		// The provider request is counted once though no batch was completed.
		if requests != 1 {
			t.Fatalf("%s: %d requests counted", state, requests)
		}
	}
}

func TestAnnouncementsRepeatedForRealAreKept(t *testing.T) {
	// Every four seconds, across all three recordings.
	var pieces []Piece
	for at := int64(200); at+4_000 < requestEnd; at += 4_000 {
		if boundary := at % secondStart; boundary > 55_000 {
			continue
		}
		pieces = append(pieces, spokenAt(at, 220, loop...)...)
	}
	queue := answerOf(t, "completed", pieces)
	total := 0
	for _, result := range queue.results {
		total += len(result.Words)
	}
	if len(queue.finished) != 3 || queue.requests[0].Recovery != nil || total != len(pieces) {
		t.Fatalf("%d of %d words kept: %+v", total, len(pieces), queue.requests[0].Recovery)
	}
}

func TestWordsWithCollapsedTimesBesideARepetitionKeepTheirTextButNoTime(t *testing.T) {
	queue := answerOf(t, "completed", spokenAt(100, 300, speech...), looped(5_000, 500),
		spokenAt(secondStart, 0, speech[:4]...), spokenAt(secondStart, 300, speech[4:]...), spokenAt(thirdStart, 300, speech...))
	second := queue.results[2]
	if textOf(second) != strings.Join(speech, " ") {
		t.Fatalf("second: %q unplaced=%+v", textOf(second), queue.requests[0].Unplaced)
	}
	for i, word := range second.Words {
		if doubted := i < 4; doubted != (word.StartMS == nil) || doubted && (word.Timing != TimingUnordered || word.ProviderStartMS == nil) {
			t.Fatalf("word %d: %+v", i, word)
		}
	}
}

func TestRepetitionWithoutTimesIsRemovedOnlyWhenItCannotFit(t *testing.T) {
	bare := func(times int) []Piece {
		pieces := looped(0, times)
		for i := range pieces {
			pieces[i].StartMS, pieces[i].EndMS = nil, nil
		}
		return pieces
	}
	before, after := spokenAt(secondStart, 300, speech...), spokenAt(secondStart+50_000, 300, speech...)
	if queue := answerOf(t, "completed", before, bare(400), after); textOf(queue.results[2]) != strings.Join(slices.Concat(speech, speech), " ") {
		t.Fatalf("too many: %q", textOf(queue.results[2]))
	}
	if queue := answerOf(t, "completed", before, bare(4), after); len(queue.results[2].Words) != 20+4*len(loop) || queue.requests[0].Recovery != nil {
		t.Fatalf("fits: %+v", queue.requests[0].Recovery)
	}
}

func TestOneRecordingAloneIsRecoveredTheSameWay(t *testing.T) {
	run := func(pieces []Piece) *fakeQueue {
		queue := &fakeQueue{groups: [][]Job{threeRecordings()[:1]}}
		w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: stateGateway{state: "incomplete", pieces: pieces}}
		if _, err := w.RunOne(context.Background()); err != nil {
			t.Fatal(err)
		}
		return queue
	}
	queue := run(slices.Concat(spokenAt(100, 300, speech...), looped(4_000, 1020)))
	if got := queue.results[1]; textOf(got) != strings.Join(speech, " ") || got.Recovery.Status != RecoveryPartial ||
		!reflect.DeepEqual(got.Recovery.Reasons, []string{MissingRepetition, MissingIncomplete}) ||
		!reflect.DeepEqual(got.Recovery.Missing, []SourceRange{{StartMS: 3_100, EndMS: 60_000}}) || got.RequestCount != 1 {
		t.Fatalf("partial: %+v", got)
	}
	queue = run(looped(0, 1020))
	if got := queue.failures[1]; got.Reason != "transcription_missing" || got.RequestCount != 1 || got.TranscriptionRequestID != 1 {
		t.Fatalf("missing: %+v", got)
	}
}

// The provider's end of the last word is no evidence of what it heard after
// that word: an end the timeline rules refuse must not hide the recordings
// that have no transcript.
func TestAnEndThatCannotBeTrustedDoesNotHideMissingRecordings(t *testing.T) {
	const start = 57_100
	for name, c := range map[string]struct {
		end *int64
		// from is where the transcript of the first recording surely stops.
		from int64
	}{
		"at the end of the third recording": {at(requestEnd), start},
		"in the second recording":           {at(secondStart + 30_000), start},
		"in the silence between recordings": {at(60_100), start},
		"past all the audio":                {at(requestEnd + 50_000), start},
		"before its start":                  {at(start - 5_000), start},
		"missing":                           {nil, start},
		"as it should be":                   {at(start + 300), start + 300},
	} {
		t.Run(name, func(t *testing.T) {
			raw := append(spokenAt(100, 300, slices.Repeat(speech, 19)...), Piece{Text: "Goodbye.", StartMS: at(start), EndMS: c.end})
			queue := answerOf(t, "incomplete", raw)
			if !reflect.DeepEqual(queue.finished, []int64{1}) {
				t.Fatalf("recordings without a transcript were completed: finished=%v", queue.finished)
			}
			for _, id := range []int64{2, 3} {
				if got := queue.failures[id]; got.Reason != "transcription_missing" ||
					!reflect.DeepEqual(got.Recovery.Missing, []SourceRange{{StartMS: 0, EndMS: 60_000}}) {
					t.Fatalf("batch %d: %+v", id, got)
				}
			}
			first := queue.results[1]
			if len(first.Words) != 191 || first.Recovery.Status != RecoveryPartial ||
				!reflect.DeepEqual(first.Recovery.Missing, []SourceRange{{StartMS: c.from, EndMS: 60_000}}) {
				t.Fatalf("first: %d words, %+v", len(first.Words), first.Recovery)
			}
			// What the provider gave stays as it gave it.
			if last := first.Words[190]; *last.ProviderStartMS != start || !reflect.DeepEqual(last.ProviderEndMS, c.end) ||
				!reflect.DeepEqual(queue.requests[0].Response.Pieces, raw) {
				t.Fatalf("the provider's times were changed: %+v", last)
			}
		})
	}
}

func TestAnEndThatCannotBeTrustedDoesNotHideWhatARepetitionReplaced(t *testing.T) {
	last := timedPiece("Goodbye.", 50_000, thirdStart+19_000)
	queue := answerOf(t, "completed", spokenAt(100, 300, speech...), []Piece{last}, looped(50_300, 1020), spokenAt(thirdStart+20_000, 300, speech...))
	if !reflect.DeepEqual(queue.finished, []int64{1, 3}) || queue.failures[2].Reason != "transcription_missing" {
		t.Fatalf("finished=%v failures=%+v", queue.finished, queue.failures)
	}
	if got := queue.requests[0].Recovery.Repetitions[0].Batches; !reflect.DeepEqual(got, []int{0, 1, 2}) {
		t.Fatalf("affected: %v", got)
	}
}
