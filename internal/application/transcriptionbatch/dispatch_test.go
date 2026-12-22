package transcriptionbatch

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// recordingGateway answers with one word at the start of every audible part
// it receives, and keeps what each request carried.
type recordingGateway struct {
	requests [][]Part
	err      func(parts []Part) error
}

func (g *recordingGateway) TranscribeBatch(_ context.Context, _ []byte, parts []Part, activity []Activity) (Transcript, error) {
	g.requests = append(g.requests, parts)
	if g.err != nil {
		if err := g.err(parts); err != nil {
			return Transcript{}, err
		}
	}
	var pieces []Piece
	for i, part := range parts {
		if activity[i].Audible {
			pieces = append(pieces, timedPiece("語", part.StartMS+10, part.StartMS+200))
		}
	}
	tokens := 1200
	return Transcript{Pieces: pieces, Metrics: Metrics{GatewayRequestID: "0b6c7c43-6f0e-4b8e-9c1a-6a8f2d8b1e11",
		InputTokens: &tokens, RequestCount: 1}}, nil
}

// groupOf is two recordings of one member: the first sent as two ranges,
// the second as one.
func groupOf() []Job {
	first := batch(1, [2]int64{0, 1000}, [2]int64{3000, 4000})
	second := batch(2, [2]int64{400, 1900})
	second.SourcePath = "/recordings/other.wav"
	for _, job := range []*Job{&first, &second} {
		job.OrganizationID, job.Attempt = 3, 1
	}
	return []Job{first, second}
}

func TestDispatchAcceleratesCombinedRequestsAndSeparatesDifferentSpeeds(t *testing.T) {
	jobs := groupOf()
	jobs[0].AudioSpeed, jobs[1].AudioSpeed = 2, 2
	queue := &fakeQueue{groups: [][]Job{jobs}}
	gateway := &recordingGateway{}
	worker := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if claimed, err := worker.RunOne(t.Context()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	if len(gateway.requests) != 1 || gateway.requests[0][2].StartMS != 1250 {
		t.Fatalf("sent timeline: %+v", gateway.requests)
	}
	first, second := queue.results[1], queue.results[2]
	if first.SpeedInputMS != 2000 || first.SpeedOutputMS != 1000 || second.SpeedInputMS != 1500 || second.SpeedOutputMS != 750 ||
		second.RequestAudioMS != 2000 || *second.Words[0].StartMS != 420 || *second.Words[0].ProviderStartMS != 1260 {
		t.Fatalf("restored results: %+v %+v", first, second)
	}
	jobs[1].AudioSpeed = 1.25
	queue = &fakeQueue{groups: [][]Job{jobs}}
	gateway = &recordingGateway{}
	worker = Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if claimed, err := worker.RunOne(t.Context()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	if len(gateway.requests) != 2 || queue.results[2].SpeedOutputMS != 1200 {
		t.Fatalf("mixed speeds: %+v %+v", gateway.requests, queue.results)
	}
}

func TestDispatchSendsSeveralMaterialsInOneRequestAndStoresEachBatchApart(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	gateway := &recordingGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	if len(gateway.requests) != 1 {
		t.Fatalf("expected one provider request, got %d", len(gateway.requests))
	}
	// A recording's ranges are back to back; the second recording follows
	// after the padding between recordings.
	starts := []int64{}
	for _, part := range gateway.requests[0] {
		starts = append(starts, part.StartMS)
	}
	if !reflect.DeepEqual(starts, []int64{0, 1000, 2250}) {
		t.Fatalf("unexpected shared timeline: %v", starts)
	}
	if len(queue.failures) != 0 || !reflect.DeepEqual(queue.finished, []int64{1, 2}) {
		t.Fatalf("each batch must be completed on its own: finished=%v failed=%v", queue.finished, queue.failures)
	}
	first, second := queue.results[1], queue.results[2]
	// Times are on each recording's source again, not on the shared request.
	if len(first.Words) != 2 || *first.Words[0].StartMS != 10 || *first.Words[1].StartMS != 3010 ||
		len(second.Words) != 1 || *second.Words[0].StartMS != 410 || second.Words[0].Index != 0 ||
		len(second.Timeline) != 1 || second.Timeline[0].SentStartMS != 2250 {
		t.Fatalf("results were not returned to their recordings: %+v %+v", first, second)
	}
	if first.RequestCount != 1 || second.RequestCount != 0 || first.InputTokens == nil || second.InputTokens != nil ||
		first.DispatchID == "" || first.DispatchID != second.DispatchID || first.DispatchSize != 2 || second.DispatchSize != 2 {
		t.Fatalf("usage must be counted once per request: %+v / %+v", first.Metrics, second.Metrics)
	}
}

func TestDispatchQuotaWaitDefersEveryBatchToTheSameTimeWithoutRendering(t *testing.T) {
	recovers := time.Now().Add(3 * time.Minute).Truncate(time.Second)
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	media := &countingMedia{}
	provider := &checkedProvider{refusal: &audioanalysis.GatewayError{
		Failure: audioanalysis.Failure{Source: "gateway", Code: "quota_rpm", GatewayStatus: 429}, RetryAt: recovers,
	}}
	w := Worker{Queue: queue, Media: media, Gateway: provider}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	if !reflect.DeepEqual(provider.checks, []int64{3750}) || media.renders != 0 || provider.calls != 0 {
		t.Fatalf("the whole request is checked once before rendering: checks=%v renders=%d calls=%d",
			provider.checks, media.renders, provider.calls)
	}
	for _, id := range []int64{1, 2} {
		got := queue.failures[id]
		if !got.Quota || !got.RetryAt.Equal(recovers) || got.DispatchSize != 2 {
			t.Fatalf("batch %d must wait for the same recovery: %+v", id, got)
		}
	}
}

type selectiveMedia struct {
	broken string
	calls  [][]Part
}

func (m *selectiveMedia) RenderTranscriptionBatch(ctx context.Context, parts []Part, speed audio.PlaybackSpeed) (RenderedBatch, error) {
	m.calls = append(m.calls, parts)
	for _, part := range parts {
		if m.broken != "" && part.SourcePath == m.broken {
			return RenderedBatch{}, errors.New("decode failed")
		}
	}
	return fakeMedia{}.RenderTranscriptionBatch(ctx, parts, speed)
}

func TestDispatchSendsTheOtherBatchesAloneWhenOneSourceCannotBeDecoded(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	media := &selectiveMedia{broken: "/recordings/other.wav"}
	gateway := &recordingGateway{}
	w := Worker{Queue: queue, Media: media, Gateway: gateway}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	if !reflect.DeepEqual(queue.finished, []int64{1}) || queue.failures[2].Reason != "prepare_failed" ||
		queue.failures[2].Retryable || len(gateway.requests) != 1 || len(gateway.requests[0]) != 2 {
		t.Fatalf("only the broken batch may fail: finished=%v failed=%+v requests=%d",
			queue.finished, queue.failures, len(gateway.requests))
	}
}

func TestDispatchNeverSendsAudioOfABatchThatIsNoLongerPermitted(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}, permits: map[int64]string{2: "rejected"}}
	media := &selectiveMedia{}
	gateway := &recordingGateway{}
	w := Worker{Queue: queue, Media: media, Gateway: gateway}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	for _, request := range append(media.calls, gateway.requests...) {
		for _, part := range request {
			if part.SourcePath == "/recordings/other.wav" {
				t.Fatalf("withdrawn audio was rendered or sent: %+v", request)
			}
		}
	}
	// Ruby finished the refused batch while answering; nothing is reported for it.
	if !reflect.DeepEqual(queue.finished, []int64{1}) || len(queue.failures) != 0 {
		t.Fatalf("unexpected outcome: finished=%v failed=%+v", queue.finished, queue.failures)
	}
}

func TestDispatchTriesEachBatchAloneWhenTheCombinedSizeIsRefused(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	gateway := &recordingGateway{err: func(parts []Part) error {
		if len(parts) > 2 {
			return &audioanalysis.GatewayError{Failure: audioanalysis.Failure{
				Source: "gateway", Code: "gateway_batch_above_quota", GatewayStatus: 413,
			}}
		}
		return nil
	}}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	if len(gateway.requests) != 3 || !reflect.DeepEqual(queue.finished, []int64{1, 2}) || len(queue.failures) != 0 {
		t.Fatalf("expected the shared request and then one per batch: requests=%d finished=%v failed=%+v",
			len(gateway.requests), queue.finished, queue.failures)
	}
}

func TestDispatchStoresSilentMaterialsAsSilenceWithoutCallingTheProvider(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	gateway := &recordingGateway{}
	w := Worker{Queue: queue, Media: silentMedia{}, Gateway: gateway}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	if len(gateway.requests) != 0 || !reflect.DeepEqual(queue.finished, []int64{1, 2}) {
		t.Fatalf("silent audio needs no request: requests=%d finished=%v", len(gateway.requests), queue.finished)
	}
	for _, id := range []int64{1, 2} {
		if result := queue.results[id]; !result.Quiet || len(result.Words) != 0 || result.NoSpeech {
			t.Fatalf("expected a quiet result: %+v", result)
		}
	}
}

type silentMedia struct{}

func (silentMedia) RenderTranscriptionBatch(_ context.Context, parts []Part, speed audio.PlaybackSpeed) (RenderedBatch, error) {
	return RenderedBatch{Audio: []byte("mp3"), Activity: make([]Activity, len(parts)), Parts: idealParts(parts, speed)}, nil
}

func TestCombineKeepsEveryBatchInsideTheProviderLimit(t *testing.T) {
	jobs := groupOf()
	parts, owners := combine(jobs)
	if !reflect.DeepEqual(owners, []int{0, 0, 1}) || parts[2].EndMS != groupDuration(jobs) ||
		groupDuration(jobs) != 2000+GroupPaddingMS+1500 {
		t.Fatalf("unexpected combination: %+v %v", parts, owners)
	}
	long := []Job{batch(1, [2]int64{0, MaximumMS - 1}), batch(2, [2]int64{0, 1000})}
	queue := &fakeQueue{groups: [][]Job{long}}
	gateway := &recordingGateway{}
	if _, err := (Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}).RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, request := range gateway.requests {
		if len(request) != 1 {
			t.Fatalf("a request longer than the provider accepts was sent: %+v", request)
		}
	}
}

func TestDispatchReportsAnAllocationWaitWithoutStoppingOtherOrganizations(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}, permits: map[int64]string{2: "deferred"}}
	retryAt := time.Now().Add(5 * time.Hour).UTC().Truncate(time.Second)
	queue.retryAt = &retryAt
	gateway := &recordingGateway{}
	w := Worker{Queue: queue, Media: &selectiveMedia{}, Gateway: gateway}
	r := &reports{started: time.Now()}
	w.send(context.Background(), Dispatch{ID: "d", Batches: groupOf()}, r)
	if err := w.save(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	got := queue.failures[2]
	if !got.Quota || got.Reason != "analysis_limit" || got.RetryAt == nil || !got.RetryAt.Equal(retryAt) {
		t.Fatalf("allocation wait not reported as a wait: %+v", got)
	}
	if !reflect.DeepEqual(queue.finished, []int64{1}) || !r.quotaUntil.IsZero() {
		t.Fatalf("permitted batch must run and the scheduler must not stop: finished=%v gate=%v", queue.finished, r.quotaUntil)
	}
}

// untimedGateway answers the shared request with a word on each recording
// and one word without time between them, and a request of one batch with
// one timed word per part.
type untimedGateway struct{ calls []int }

func (g *untimedGateway) TranscribeBatch(_ context.Context, _ []byte, parts []Part, _ []Activity) (Transcript, error) {
	g.calls = append(g.calls, len(parts))
	if len(parts) == 3 {
		return Transcript{Pieces: []Piece{
			timedPiece("一", parts[0].StartMS+10, parts[0].StartMS+200),
			{Text: "どちら"},
			timedPiece("三", parts[2].StartMS+10, parts[2].StartMS+200),
		}, Metrics: Metrics{RequestCount: 1, GatewayRequestID: "shared"}}, nil
	}
	var pieces []Piece
	for _, part := range parts {
		pieces = append(pieces, timedPiece("語", part.StartMS+10, part.StartMS+100))
	}
	return Transcript{Pieces: pieces, Metrics: Metrics{RequestCount: 1}}, nil
}

func TestDispatchSendsAloneAtOnceOnlyTheBatchesWhoseTextMayBelongToAnotherRecording(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	gateway := &untimedGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	// The word may belong to either recording: it is given to neither, and
	// each batch is sent again alone at once, without a failure.
	if !reflect.DeepEqual(gateway.calls, []int{3, 2, 1}) || len(queue.failures) != 0 ||
		!reflect.DeepEqual(queue.finished, []int64{1, 2}) {
		t.Fatalf("calls=%v finished=%v failures=%+v", gateway.calls, queue.finished, queue.failures)
	}
	first, second := queue.results[1], queue.results[2]
	// Never shared again, and the shared answer is kept beside the new one.
	if !first.Exclusive || !second.Exclusive || first.Superseded == nil || first.Superseded.RequestID != "shared" ||
		len(first.Superseded.Words) != 1 || len(first.Superseded.Unplaced) != 1 || first.Superseded.Unplaced[0].Text != "どちら" {
		t.Fatalf("results: %+v / %+v", first, second)
	}
	// Every provider request is counted once.
	if first.RequestCount+second.RequestCount != 3 {
		t.Fatalf("requests counted: %d + %d", first.RequestCount, second.RequestCount)
	}
}

// shortGateway answers a shared request only for the first recording, as a
// provider that stops before the end of a long request, and a request of one
// batch with one word per part.
type shortGateway struct{ calls []int }

func (g *shortGateway) TranscribeBatch(_ context.Context, _ []byte, parts []Part, _ []Activity) (Transcript, error) {
	g.calls = append(g.calls, len(parts))
	pieces := []Piece{timedPiece("語", parts[0].StartMS+10, parts[0].StartMS+100)}
	if len(parts) != 3 {
		for _, part := range parts[1:] {
			pieces = append(pieces, timedPiece("語", part.StartMS+10, part.StartMS+100))
		}
	}
	return Transcript{Pieces: pieces, Metrics: Metrics{RequestCount: 1}}, nil
}

func TestDispatchSendsAloneARecordingWithSoundTheSharedAnswerLeftWithoutText(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	gateway := &shortGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The second recording is not taken as silent: sent alone, it is answered.
	first, second := queue.results[1], queue.results[2]
	if !reflect.DeepEqual(gateway.calls, []int{3, 1}) || len(queue.failures) != 0 || first.Exclusive || !second.Exclusive ||
		len(first.Words) != 1 || len(second.Words) != 1 || first.RequestCount+second.RequestCount != 2 {
		t.Fatalf("calls=%v results=%+v / %+v failures=%+v", gateway.calls, first, second, queue.failures)
	}
}

func TestDispatchKeepsTheAnswerWhenTwoBatchesOfOneRecordingShareARequest(t *testing.T) {
	// Two batches of one long recording: text between them is still that
	// recording's, but it is not known which batch's; it is not guessed.
	jobs := groupOf()
	jobs[1].JobID, jobs[1].SourcePath = jobs[0].JobID, jobs[0].SourcePath
	queue := &fakeQueue{groups: [][]Job{jobs}}
	gateway := &untimedGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gateway.calls, []int{3, 2, 1}) || len(queue.failures) != 0 || len(queue.finished) != 2 {
		t.Fatalf("calls=%v finished=%v failures=%+v", gateway.calls, queue.finished, queue.failures)
	}
}

func TestSchedulerNeverGroupsAnExclusiveBatch(t *testing.T) {
	jobs := groupOf()
	jobs[1].Exclusive = true
	s := Scheduler{MaxBatches: 10}
	waiting := map[owner]*held{{3, 0}: {jobs: jobs}}
	if first := s.take(waiting, owner{3, 0}); len(first.Batches) != 1 || first.Batches[0].ID != 1 {
		t.Fatalf("first: %+v", first)
	}
	if second := s.take(waiting, owner{3, 0}); len(second.Batches) != 1 || second.Batches[0].ID != 2 {
		t.Fatalf("second: %+v", second)
	}
}

type modelGateway struct{ recordingGateway }

func (g *modelGateway) TranscribeBatch(ctx context.Context, audio []byte, parts []Part, activity []Activity) (Transcript, error) {
	transcript, err := g.recordingGateway.TranscribeBatch(ctx, audio, parts, activity)
	transcript.Model = "gemini-transcribe-1"
	return transcript, err
}

func TestDispatchReportsTheModelOnEveryBatchItCarried(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: &modelGateway{}}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if queue.results[1].Model != "gemini-transcribe-1" || queue.results[2].Model != "gemini-transcribe-1" {
		t.Fatalf("model missing: %+v / %+v", queue.results[1].Metrics, queue.results[2].Metrics)
	}
}

func TestDispatchReportsTheAudioEachBatchSentAndTheWholeRequest(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: &recordingGateway{}}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	request := int64(2000 + GroupPaddingMS + 1500)
	first, second := queue.results[1], queue.results[2]
	if first.SentAudioMS != 2000 || second.SentAudioMS != 1500 || first.RequestAudioMS != request || second.RequestAudioMS != request {
		t.Fatalf("sent audio: %+v / %+v", first.Metrics, second.Metrics)
	}

	// A size refused by the Gateway never reached the provider: each batch
	// then reports only its own request.
	queue = &fakeQueue{groups: [][]Job{groupOf()}}
	w.Queue, w.Gateway = queue, &recordingGateway{err: func(parts []Part) error {
		if len(parts) > 2 {
			return &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gateway", Code: "gateway_batch_above_quota", GatewayStatus: 413}}
		}
		return nil
	}}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if queue.results[1].RequestAudioMS != 2000 || queue.results[2].RequestAudioMS != 1500 {
		t.Fatalf("alone: %+v / %+v", queue.results[1].Metrics, queue.results[2].Metrics)
	}

	// Silence is not sent.
	queue = &fakeQueue{groups: [][]Job{groupOf()}}
	w.Queue, w.Media = queue, silentMedia{}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if queue.results[1].SentAudioMS != 0 || queue.results[1].RequestAudioMS != 0 {
		t.Fatalf("silence: %+v", queue.results[1].Metrics)
	}
}
