package audioanalysis

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// keptQueue hands out one job and keeps how it ended.
type keptQueue struct {
	job       Job
	saveErr   error
	completed any
	failure   *Failure
}

func (q *keptQueue) ClaimAnalysis(context.Context) (*Job, error) { job := q.job; return &job, nil }
func (q *keptQueue) PermitAnalysis(context.Context, Job) error   { return nil }
func (q *keptQueue) CompleteAnalysis(_ context.Context, _ Job, result any) error {
	if q.saveErr != nil {
		return q.saveErr
	}
	q.completed = result
	return nil
}
func (q *keptQueue) FailAnalysis(_ context.Context, _ Job, _ bool, failure Failure) error {
	q.failure = &failure
	return nil
}

// secondFailsGateway answers its first request and fails every later one.
type secondFailsGateway struct {
	fakeSummaryGateway
	err   error
	calls int
}

func (g *secondFailsGateway) Transcribe(context.Context, []byte) (Transcript, error) {
	g.calls++
	if g.calls > 1 {
		return Transcript{}, g.err
	}
	return Transcript{Transcription: "前半", Model: "whisper", Segments: []SpeechSegment{{Start: 1, End: 2, Text: "前半"}}}, nil
}

func TestAnAnswerRubyCouldNotSaveIsKeptWithTheFailure(t *testing.T) {
	queue := &keptQueue{job: Job{ID: 1, Operation: "summary", Transcription: "Platform one."}, saveErr: errors.New("invalid result")}
	worker := Worker{Queue: queue, Gateway: &fakeSummaryGateway{}}
	if _, err := worker.RunOne(t.Context()); err == nil {
		t.Fatal("expected the save error")
	}
	if queue.failure == nil || queue.failure.Code != "save_failed" {
		t.Fatalf("failure: %+v", queue.failure)
	}
	if summary, ok := queue.failure.Result.(Summary); !ok || summary.Summary != "Platform announcement." {
		t.Fatalf("the answer is lost: %+v", queue.failure.Result)
	}
}

func TestAnUnusableAnswerIsKeptAsReceived(t *testing.T) {
	err := &GatewayError{Failure: Failure{Source: "workers_ai", Code: "invalid_provider_response", Class: ClassProviderContract,
		GatewayStatus: 422, ProviderStatus: 200, ProviderResponse: `{"text":42}`}}
	var encoded []audio.Interval
	queue := &keptQueue{job: Job{ID: 1, Operation: "transcription", SourcePath: "/m.mp3", DurationMS: 40_000}}
	worker := Worker{Queue: queue, Media: materialMedia{rangeMedia{encoded: &encoded}}, Gateway: &secondFailsGateway{err: err, calls: 1}}
	if _, runErr := worker.RunOne(t.Context()); runErr == nil {
		t.Fatal("expected the provider error")
	}
	if queue.failure == nil || queue.failure.ProviderResponse != `{"text":42}` || queue.failure.QuotaWait || Transient(err) {
		t.Fatalf("failure: %+v", queue.failure)
	}
}

func TestAnsweredRequestsAreKeptThroughAQuotaWaitAndNotSentAgain(t *testing.T) {
	quota := &GatewayError{Failure: Failure{Source: "gateway", Code: "quota_neurons_per_day", GatewayStatus: 429, Class: ClassProviderQuota},
		RetryAt: time.Now().Add(time.Hour)}
	var encoded []audio.Interval
	// 70 s of a source: two requests, 55 s then 15 s.
	job := Job{ID: 1, Operation: "transcription", SourcePath: "/source.wav", SourceStartMS: 30_000, DurationMS: 70_000}
	queue := &keptQueue{job: job}
	worker := Worker{Queue: queue, Media: rangeMedia{encoded: &encoded}, Gateway: &secondFailsGateway{err: quota}}
	if _, err := worker.RunOne(t.Context()); err == nil {
		t.Fatal("expected the quota wait")
	}
	partial, ok := queue.failure.Result.(Transcript)
	if !queue.failure.QuotaWait || !ok || partial.Chunks != 2 || partial.ChunksDone != 1 || partial.Transcription != "前半" ||
		partial.RequestCount != 1 {
		t.Fatalf("failure: %+v", queue.failure)
	}

	// After the wait, only the request not yet answered is sent.
	encoded = nil
	job.Partial = &partial
	resumed := &keptQueue{job: job}
	worker = Worker{Queue: resumed, Media: rangeMedia{encoded: &encoded}, Gateway: &chunkGateway{}}
	if _, err := worker.RunOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []audio.Interval{{Start: 85 * time.Second, End: 100 * time.Second}}; !slices.Equal(encoded, want) {
		t.Fatalf("encoded %v, want %v", encoded, want)
	}
	result := resumed.completed.(Transcript)
	if result.Transcription != "前半\n次は新得" || result.RequestCount != 2 || result.ChunksDone != 2 || len(result.Segments) != 2 ||
		result.Segments[1].Start != 56 {
		t.Fatalf("result: %+v", result)
	}

	// A partial result of another plan is not trusted: everything is sent.
	encoded = nil
	stale := partial
	stale.Chunks = 3
	job.Partial = &stale
	worker = Worker{Queue: &keptQueue{job: job}, Media: rangeMedia{encoded: &encoded}, Gateway: &chunkGateway{}}
	if _, err := worker.RunOne(t.Context()); err != nil || len(encoded) != 2 {
		t.Fatalf("encoded %v err %v", encoded, err)
	}
}
