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
	var words []Word
	for i, part := range parts {
		if activity[i].Audible {
			words = append(words, Word{StartMS: part.StartMS + 10, EndMS: part.StartMS + 200, Text: "語"})
		}
	}
	tokens := 1200
	return Transcript{Words: words, Metrics: Metrics{GatewayRequestID: "0b6c7c43-6f0e-4b8e-9c1a-6a8f2d8b1e11",
		InputTokens: &tokens, RequestCount: 1}}, nil
}

func groupOf() []Job {
	return []Job{
		{ID: 1, JobID: 10, OrganizationID: 3, DurationMS: 2000, Attempt: 1, Parts: []Part{
			{SegmentID: 101, EndMS: 1000, SourceEndMS: 1000},
			{SegmentID: 102, StartMS: 1250, EndMS: 2000, SourceEndMS: 750},
		}},
		{ID: 2, JobID: 20, OrganizationID: 3, DurationMS: 1500, Attempt: 1, Parts: []Part{
			{SegmentID: 201, EndMS: 1500, SourceStartMS: 400, SourceEndMS: 1900},
		}},
	}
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
	if len(gateway.requests) != 1 || gateway.requests[0][2].StartMS != 1375 {
		t.Fatalf("sent timeline: %+v", gateway.requests)
	}
	first, second := queue.results[1], queue.results[2]
	if first.SpeedInputMS != 2000 || first.SpeedOutputMS != 1125 || second.SpeedInputMS != 1500 || second.SpeedOutputMS != 750 || second.RequestAudioMS != 2125 || second.Parts[0].Timestamps[0].Start != 0.02 {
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
	// The second material follows the first after the usual padding.
	starts := []int64{}
	for _, part := range gateway.requests[0] {
		starts = append(starts, part.StartMS)
	}
	if !reflect.DeepEqual(starts, []int64{0, 1250, 2250}) {
		t.Fatalf("unexpected shared timeline: %v", starts)
	}
	if len(queue.failures) != 0 || !reflect.DeepEqual(queue.finished, []int64{1, 2}) {
		t.Fatalf("each batch must be completed on its own: finished=%v failed=%v", queue.finished, queue.failures)
	}
	first, second := queue.results[1], queue.results[2]
	if len(first.Parts) != 2 || first.Parts[0].SegmentID != 101 || first.Parts[1].SegmentID != 102 ||
		len(second.Parts) != 1 || second.Parts[0].SegmentID != 201 || second.Parts[0].SourceStartMS != 400 {
		t.Fatalf("results were not returned to their batches: %+v %+v", first.Parts, second.Parts)
	}
	// Times are relative to each part again, not to the shared request.
	if second.Parts[0].Text != "語" || second.Parts[0].Timestamps[0].Start != 0.01 {
		t.Fatalf("unexpected part result: %+v", second.Parts[0])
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
	broken int64
	calls  [][]Part
}

func (m *selectiveMedia) RenderTranscriptionBatch(ctx context.Context, parts []Part, speed audio.PlaybackSpeed) (RenderedBatch, error) {
	m.calls = append(m.calls, parts)
	for _, part := range parts {
		if part.SegmentID == m.broken {
			return RenderedBatch{}, errors.New("decode failed")
		}
	}
	return fakeMedia{}.RenderTranscriptionBatch(ctx, parts, speed)
}

func TestDispatchSendsTheOtherBatchesAloneWhenOneSourceCannotBeDecoded(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	media := &selectiveMedia{broken: 201}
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
			if part.SegmentID == 201 {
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
		for _, part := range queue.results[id].Parts {
			if !part.Silence || part.Text != "" {
				t.Fatalf("expected silence: %+v", part)
			}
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
	long := []Job{{ID: 1, DurationMS: MaximumMS - 1, Parts: []Part{{SegmentID: 1, EndMS: MaximumMS - 1, SourceEndMS: MaximumMS - 1}}},
		{ID: 2, DurationMS: 1000, Parts: []Part{{SegmentID: 2, EndMS: 1000, SourceEndMS: 1000}}}}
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

// untimedGateway answers the combined request with timed words and one word
// without timing spread over the padding between the two recordings, and a
// request of one batch with one timed word per part.
type untimedGateway struct{ calls []int }

func (g *untimedGateway) TranscribeBatch(_ context.Context, _ []byte, parts []Part, _ []Activity) (Transcript, error) {
	g.calls = append(g.calls, len(parts))
	if len(parts) == 3 {
		return Transcript{Words: []Word{
			{StartMS: parts[0].StartMS + 10, EndMS: parts[0].StartMS + 200, Text: "一"},
			{StartMS: parts[1].EndMS - 100, EndMS: parts[2].StartMS + 100, Text: "どちら", Estimated: true},
		}, Metrics: Metrics{RequestCount: 1}}, nil
	}
	var words []Word
	for _, part := range parts {
		words = append(words, Word{StartMS: part.StartMS + 10, EndMS: part.StartMS + 100, Text: "語"})
	}
	return Transcript{Words: words, Metrics: Metrics{RequestCount: 1}}, nil
}

func TestDispatchSendsAloneAtOnceOnlyTheBatchesWhoseTextMayBelongToAnotherRecording(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	gateway := &untimedGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	// The word may belong to the last part of batch 1 or to batch 2: nothing
	// is put in a recording it may not belong to. Each batch is sent again
	// on its own at once, without a retry or a failure.
	if !reflect.DeepEqual(gateway.calls, []int{3, 2, 1}) || len(queue.failures) != 0 ||
		!reflect.DeepEqual(queue.finished, []int64{1, 2}) {
		t.Fatalf("calls=%v finished=%v failures=%+v", gateway.calls, queue.finished, queue.failures)
	}
	// Every provider request is counted once.
	if queue.results[1].RequestCount+queue.results[2].RequestCount != 3 {
		t.Fatalf("requests counted: %d + %d", queue.results[1].RequestCount, queue.results[2].RequestCount)
	}
}

func TestDispatchKeepsTheAnswerWhenTwoBatchesOfOneRecordingShareARequest(t *testing.T) {
	jobs := groupOf()
	jobs[1].JobID = jobs[0].JobID
	queue := &fakeQueue{groups: [][]Job{jobs}}
	gateway := &untimedGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gateway.calls, []int{3}) || len(queue.failures) != 0 || len(queue.finished) != 2 {
		t.Fatalf("calls=%v finished=%v failures=%+v", gateway.calls, queue.finished, queue.failures)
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
