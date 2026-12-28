package audiojobs

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

type published struct {
	offset, count int
	last          bool
}

type materialQueue struct {
	job       *MaterialJob
	published []published
	segments  []audiosplit.Segment
	refuse    error
	failed    int
}

func (q *materialQueue) ClaimMaterials(context.Context) (*MaterialJob, error) { return q.job, nil }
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

func newMaterials(t *testing.T, queue *materialQueue) Materials {
	dir := t.TempDir()
	return Materials{Queue: queue, Splitter: audiosplit.Splitter{Media: speechMedia{}},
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
		if (segment.Cut == nil) != (i == 0) || direct.segments[i].Cut != nil {
			t.Fatalf("candidate %d: cut %+v, direct %+v", i, segment.Cut, direct.segments[i].Cut)
		}
	}
	// What is sent for transcription does not depend on when the files are made.
	if len(deferred.batches) == 0 || !reflect.DeepEqual(deferred.batches, direct.batches) {
		t.Fatalf("batches %+v, direct %+v", deferred.batches, direct.batches)
	}
}

func TestAMaterialIsDeferredOnlyWithACutToAskAbout(t *testing.T) {
	queue := &recordingQueue{}
	worker := newWorker(t, queue, 1)
	worker.DeferMaterials = true
	settings := options()
	settings.PlanTranscription, settings.DeferMaterials = true, true
	if err := worker.process(t.Context(), Job{SourcePath: "/source.mp3", SplitOptions: settings, Published: &Published{}}); err != nil {
		t.Fatal(err)
	}
	if queue.deferred || len(queue.segments) != 1 || queue.segments[0].Path == "" {
		t.Fatalf("nothing can be joined, so the file comes with the split: %+v", queue.segments)
	}
}

func TestMaterialsEncodeWhatRubySettled(t *testing.T) {
	joined := append([]audio.Interval{{Start: 0, End: 5 * time.Second}}, intervals(60)[2:]...)
	queue := &materialQueue{job: &MaterialJob{ID: 7, BitrateKbps: 96, Intervals: joined}}
	if claimed, err := newMaterials(t, queue).RunOne(t.Context()); !claimed || err != nil {
		t.Fatal(claimed, err)
	}
	if want := []published{{0, 50, false}, {50, 9, true}}; !reflect.DeepEqual(queue.published, want) || queue.failed != 0 {
		t.Fatalf("published %+v", queue.published)
	}
	if queue.segments[0].Interval != joined[0] {
		t.Fatalf("first material %+v", queue.segments[0].Interval)
	}
	for _, segment := range queue.segments {
		if _, err := os.Stat(segment.Path); !os.IsNotExist(err) {
			t.Fatal("a staged file was kept after its part was sent")
		}
	}
}

func TestResumedMaterialsSkipThePublishedOnes(t *testing.T) {
	queue := &materialQueue{job: &MaterialJob{ID: 7, BitrateKbps: 96, Intervals: intervals(3), Published: 2}}
	if _, err := newMaterials(t, queue).RunOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(queue.published, []published{{2, 1, true}}) || queue.segments[0].Interval != intervals(3)[2] {
		t.Fatalf("published %+v", queue.published)
	}
	// Every file was published, but the answer to the last part was lost.
	queue = &materialQueue{job: &MaterialJob{ID: 7, BitrateKbps: 96, Intervals: intervals(3), Published: 3}}
	if _, err := newMaterials(t, queue).RunOne(t.Context()); err != nil || !reflect.DeepEqual(queue.published, []published{{3, 0, true}}) {
		t.Fatalf("published %+v %v", queue.published, err)
	}
}

func TestMaterialsReturnTheLeaseWhenTheyCannotBePublished(t *testing.T) {
	refused := errors.New("refused")
	queue := &materialQueue{job: &MaterialJob{ID: 7, BitrateKbps: 96, Intervals: intervals(1)}, refuse: refused}
	if claimed, err := newMaterials(t, queue).RunOne(t.Context()); !claimed || !errors.Is(err, refused) || queue.failed != 1 {
		t.Fatalf("claimed %t, failed %d, %v", claimed, queue.failed, err)
	}
	queue = &materialQueue{}
	if claimed, err := newMaterials(t, queue).RunOne(t.Context()); claimed || err != nil {
		t.Fatal("nothing was ready")
	}
}
