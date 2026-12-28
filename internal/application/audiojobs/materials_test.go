package audiojobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

type published struct {
	offset, count int
	last          bool
}

type materialQueue struct {
	job       *MaterialJob
	settled   Settled
	answers   []BoundaryAnswer
	published []published
	segments  []audiosplit.Segment
	refuse    error
	failed    int
}

func (q *materialQueue) ClaimMaterials(context.Context) (*MaterialJob, error) { return q.job, nil }
func (q *materialQueue) SettleBoundaries(_ context.Context, _ MaterialJob, answer BoundaryAnswer) (Settled, error) {
	q.answers = append(q.answers, answer)
	return q.settled, nil
}
func (q *materialQueue) PublishMaterials(_ context.Context, _ MaterialJob, offset int, segments []audiosplit.Segment, last bool, _ int64) error {
	for _, segment := range segments {
		if _, err := os.Stat(segment.Path); err != nil {
			return err
		}
	}
	q.segments = append(q.segments, segments...)
	q.published = append(q.published, published{offset, len(segments), last})
	return q.refuse
}
func (q *materialQueue) FailMaterials(context.Context, MaterialJob) error { q.failed++; return nil }

type decider struct {
	asked  [][]Boundary
	answer BoundaryAnswer
	err    error
}

func (d *decider) DecideBoundaries(_ context.Context, boundaries []Boundary) (BoundaryAnswer, error) {
	d.asked = append(d.asked, boundaries)
	return d.answer, d.err
}

func newMaterials(t *testing.T, queue *materialQueue, decide *decider) Materials {
	dir := t.TempDir()
	return Materials{Queue: queue, Decider: decide, Splitter: audiosplit.Splitter{Media: speechMedia{}},
		Stage: func() (string, func(), error) { return dir, func() {}, nil }}
}

func intervals(count int) []audio.Interval {
	result := make([]audio.Interval, count)
	for i := range result {
		result[i] = audio.Interval{Start: time.Duration(i*3) * time.Second, End: time.Duration(i*3+2) * time.Second}
	}
	return result
}

func TestASplitWithDeferredMaterialsSendsCandidatesAndTheSameTranscription(t *testing.T) {
	run := func(defers bool) *recordingQueue {
		queue := &recordingQueue{}
		worker := newWorker(t, queue, 120)
		worker.DeferMaterials = defers
		settings := options()
		settings.PlanTranscription, settings.DeferMaterials = true, true
		if err := worker.process(t.Context(), Job{SourcePath: "/source.mp3", SplitOptions: settings, Published: &Published{}}); err != nil {
			t.Fatal(err)
		}
		return queue
	}
	deferred, direct := run(true), run(false)
	if !deferred.deferred || direct.deferred {
		t.Fatal("only a worker that transcribes defers the files")
	}
	if len(deferred.segments) != 120 || len(direct.segments) != 120 {
		t.Fatalf("segments %d and %d", len(deferred.segments), len(direct.segments))
	}
	for i, segment := range deferred.segments {
		if segment.Path != "" || direct.segments[i].Path == "" || segment.Interval != direct.segments[i].Interval ||
			!reflect.DeepEqual(segment.Recognition, direct.segments[i].Recognition) {
			t.Fatalf("candidate %d: %+v, direct %+v", i, segment, direct.segments[i])
		}
	}
	// What is sent for transcription does not depend on when the files are made.
	if len(deferred.batches) == 0 || !reflect.DeepEqual(deferred.batches, direct.batches) {
		t.Fatalf("batches %+v, direct %+v", deferred.batches, direct.batches)
	}
}

func TestMaterialsAskOnceAndEncodeWhatRubySettled(t *testing.T) {
	asked := []Boundary{{ID: 1, Left: "次は鶴橋。", Right: "鶴橋です。", SilenceMS: 1200}}
	queue := &materialQueue{job: &MaterialJob{ID: 7, BitrateKbps: 96, Boundaries: asked},
		settled: Settled{Intervals: append([]audio.Interval{{Start: 0, End: 5 * time.Second}}, intervals(60)[2:]...)}}
	decide := &decider{answer: BoundaryAnswer{Decisions: json.RawMessage(`[{"id":1}]`), Model: "gemini-decision-2"}}
	if claimed, err := newMaterials(t, queue, decide).RunOne(t.Context()); !claimed || err != nil {
		t.Fatal(claimed, err)
	}
	if len(decide.asked) != 1 || !reflect.DeepEqual(decide.asked[0], asked) || len(queue.answers) != 1 || queue.answers[0].Model != "gemini-decision-2" {
		t.Fatalf("asked %+v, reported %+v", decide.asked, queue.answers)
	}
	if want := []published{{0, 50, false}, {50, 9, true}}; !reflect.DeepEqual(queue.published, want) || queue.failed != 0 {
		t.Fatalf("published %+v", queue.published)
	}
	if queue.segments[0].Interval != queue.settled.Intervals[0] {
		t.Fatalf("first material %+v", queue.segments[0].Interval)
	}
	for _, segment := range queue.segments {
		if _, err := os.Stat(segment.Path); !os.IsNotExist(err) {
			t.Fatal("a staged file was kept after its part was sent")
		}
	}
}

func TestAFailedDecisionIsReportedAndTheMaterialsAreStillMade(t *testing.T) {
	refusal := &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gateway", Code: "quota_rpd", GatewayStatus: 429,
		RequestID: "bc27630b-f0bd-4d81-9294-7840180fb6e6", ProviderPosts: []audioanalysis.ProviderPost{{Destination: "d"}}}, RetryAt: time.Now().Add(time.Hour)}
	for code, cause := range map[string]error{"quota_rpd": refusal, "decision_failed": context.DeadlineExceeded} {
		queue := &materialQueue{job: &MaterialJob{ID: 7, BitrateKbps: 96, Boundaries: []Boundary{{ID: 1}}}, settled: Settled{Intervals: intervals(2)}}
		if _, err := newMaterials(t, queue, &decider{err: cause}).RunOne(t.Context()); err != nil {
			t.Fatal(err)
		}
		answer := queue.answers[0]
		if answer.Failure == nil || answer.Failure.Code != code || answer.Failure.Class == "" || answer.Failure.ProviderPosts != nil || answer.Decisions != nil {
			t.Fatalf("reported %+v", answer)
		}
		if code == "quota_rpd" && (len(answer.ProviderPosts) != 1 || answer.RequestID == "") {
			t.Fatalf("the provider call was not passed on: %+v", answer)
		}
		if len(queue.published) != 1 || !queue.published[0].last || queue.published[0].count != 2 {
			t.Fatalf("published %+v", queue.published)
		}
	}
}

func TestResumedMaterialsSkipThePublishedOnesWithoutAskingAgain(t *testing.T) {
	queue := &materialQueue{job: &MaterialJob{ID: 7, BitrateKbps: 96, Settled: &Settled{Intervals: intervals(3), Published: 2}}}
	decide := &decider{}
	if _, err := newMaterials(t, queue, decide).RunOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(decide.asked) != 0 || !reflect.DeepEqual(queue.published, []published{{2, 1, true}}) || queue.segments[0].Interval != intervals(3)[2] {
		t.Fatalf("asked %+v, published %+v", decide.asked, queue.published)
	}
}

func TestMaterialsReturnTheLeaseWhenTheyCannotBePublished(t *testing.T) {
	refused := errors.New("refused")
	queue := &materialQueue{job: &MaterialJob{ID: 7, BitrateKbps: 96, Settled: &Settled{Intervals: intervals(1)}}, refuse: refused}
	if claimed, err := newMaterials(t, queue, &decider{}).RunOne(t.Context()); !claimed || !errors.Is(err, refused) || queue.failed != 1 {
		t.Fatalf("claimed %t, failed %d, %v", claimed, queue.failed, err)
	}
	queue = &materialQueue{}
	if claimed, err := newMaterials(t, queue, &decider{}).RunOne(t.Context()); claimed || err != nil {
		t.Fatal("nothing was ready")
	}
}
