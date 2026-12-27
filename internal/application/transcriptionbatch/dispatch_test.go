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

// Batches of one request may have been tried a different number of times, so
// their backoffs differ. The request must still come back whole.
func TestDispatchRetriesEveryBatchOfARequestAtTheSameTime(t *testing.T) {
	jobs := groupOf()
	jobs[1].Attempt = 2
	queue := &fakeQueue{groups: [][]Job{jobs}}
	provider := &recordingGateway{err: func([]Part) error {
		return &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gemini", Code: "provider_unavailable", GatewayStatus: 503, ProviderStatus: 503}}
	}}
	w := Worker{Queue: queue, Media: &countingMedia{}, Gateway: provider}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	first, second := queue.failures[1].RetryAt, queue.failures[2].RetryAt
	if first == nil || second == nil || !first.Equal(*second) {
		t.Fatalf("the batches must be due together: %v, %v", first, second)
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

func TestDispatchKeepsTheReadableBatchesInOneRequestWhenOneSourceCannotBeDecoded(t *testing.T) {
	jobs := groupOf()
	third := jobs[0]
	third.ID, third.JobID, third.SourcePath = 3, 30, "/recordings/third.wav"
	queue := &fakeQueue{groups: [][]Job{append(jobs, third)}}
	gateway := &recordingGateway{}
	w := Worker{Queue: queue, Media: &selectiveMedia{broken: "/recordings/other.wav"}, Gateway: gateway}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(queue.finished, []int64{1, 3}) || queue.failures[2].Reason != "prepare_failed" || len(gateway.requests) != 1 {
		t.Fatalf("finished=%v failed=%+v requests=%d", queue.finished, queue.failures, len(gateway.requests))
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
		}, AnswerGzip: "packed", Metrics: Metrics{RequestCount: 1, GatewayRequestID: "shared"}}, nil
	}
	var pieces []Piece
	for _, part := range parts {
		pieces = append(pieces, timedPiece("語", part.StartMS+10, part.StartMS+100))
	}
	return Transcript{Pieces: pieces, Metrics: Metrics{RequestCount: 1}}, nil
}

// countingGateway counts the provider requests a Gateway would make.
type countingGateway struct {
	inner Gateway
	calls []int
}

func (g *countingGateway) TranscribeBatch(ctx context.Context, audio []byte, parts []Part, activity []Activity) (Transcript, error) {
	g.calls = append(g.calls, len(parts))
	return g.inner.TranscribeBatch(ctx, audio, parts, activity)
}

func TestDispatchUsesTheFirstAnswerOfASharedRequestAsItIsAndKeepsUnplacedTextOnce(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	gateway := &untimedGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	// The word may belong to either recording: it is given to neither, and
	// nothing is sent again.
	if !reflect.DeepEqual(gateway.calls, []int{3}) || len(queue.failures) != 0 ||
		!reflect.DeepEqual(queue.finished, []int64{1, 2}) {
		t.Fatalf("calls=%v finished=%v failures=%+v", gateway.calls, queue.finished, queue.failures)
	}
	first, second := queue.results[1], queue.results[2]
	if len(first.Words) != 1 || first.Words[0].Text != "一" || len(second.Words) != 1 || second.Words[0].Text != "三" {
		t.Fatalf("results: %+v / %+v", first, second)
	}
	// The answer is saved once for the request, with the unplaced word and
	// the batches it may belong to; each outcome names it.
	if len(queue.requests) != 1 || queue.requests[0].AnswerGzip != "packed" {
		t.Fatalf("requests saved: %+v", queue.requests)
	}
	saved := queue.requests[0]
	if len(saved.Leases) != 2 || saved.Leases[0].ID != 1 || saved.Leases[1].ID != 2 || saved.Response == nil ||
		len(saved.Response.Pieces) != 3 || len(saved.Unplaced) != 1 || saved.Unplaced[0].Text != "どちら" ||
		saved.Unplaced[0].Batches != [2]int{0, 1} || len(saved.Parts) != 3 || saved.Parts[2].Batch != 1 {
		t.Fatalf("saved request: %+v", saved)
	}
	if first.TranscriptionRequestID != 1 || second.TranscriptionRequestID != 1 || first.Request != nil {
		t.Fatalf("kept: %+v / %+v", first.Kept, second.Kept)
	}
	// The one provider request is counted once.
	if first.RequestCount+second.RequestCount != 1 {
		t.Fatalf("requests counted: %d + %d", first.RequestCount, second.RequestCount)
	}
}

// shortGateway answers a shared request only for the first recording, as a
// provider that stops before the end of a long request.
type shortGateway struct{ calls []int }

func (g *shortGateway) TranscribeBatch(_ context.Context, _ []byte, parts []Part, _ []Activity) (Transcript, error) {
	g.calls = append(g.calls, len(parts))
	return Transcript{Pieces: []Piece{timedPiece("語", parts[0].StartMS+10, parts[0].StartMS+100)}, Metrics: Metrics{RequestCount: 1}}, nil
}

func TestDispatchKeepsARecordingTheSharedAnswerLeftWithoutText(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	gateway := &shortGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	first, second := queue.results[1], queue.results[2]
	if !reflect.DeepEqual(gateway.calls, []int{3}) || len(queue.failures) != 0 ||
		len(first.Words) != 1 || len(second.Words) != 0 || !reflect.DeepEqual(queue.finished, []int64{1, 2}) {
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
	if !reflect.DeepEqual(gateway.calls, []int{3}) || len(queue.failures) != 0 || len(queue.finished) != 2 ||
		len(queue.requests) != 1 || len(queue.requests[0].Unplaced) != 1 {
		t.Fatalf("calls=%v finished=%v failures=%+v requests=%+v", gateway.calls, queue.finished, queue.failures, queue.requests)
	}
}

// answeredGateway answers HTTP 2xx with the given pieces, or a Gateway
// error for an HTTP 2xx answer it could not use.
type answeredGateway struct {
	pieces func(parts []Part) []Piece
	err    error
}

func (g answeredGateway) TranscribeBatch(_ context.Context, _ []byte, parts []Part, _ []Activity) (Transcript, error) {
	if g.err != nil {
		return Transcript{}, g.err
	}
	return Transcript{Pieces: g.pieces(parts), Metrics: Metrics{RequestCount: 1}}, nil
}

func TestDispatchNeverAsksTheProviderAgainAfterAnHTTP2xxAnswer(t *testing.T) {
	unusable := &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gemini", Code: "provider_incomplete_transcription",
		Class: audioanalysis.ClassProviderContract, GatewayStatus: 422, ProviderStatus: 200, ProviderResponse: `{"status":"completed"}`}}
	old := &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gemini", Code: "provider_invalid_json",
		Class: audioanalysis.ClassProviderContract, GatewayStatus: 502, ProviderStatus: 200}}
	answers := map[string]answeredGateway{
		"empty":   {pieces: func([]Part) []Piece { return nil }},
		"untimed": {pieces: func([]Part) []Piece { return []Piece{{Text: "どこか"}} }},
		"backwards": {pieces: func(parts []Part) []Piece {
			return []Piece{timedPiece("後", parts[len(parts)-1].StartMS+10, 0), timedPiece("前", 0, 10)}
		}},
		"outside":  {pieces: func([]Part) []Piece { return []Piece{timedPiece("外", 999_999, 1_000_000)} }},
		"unusable": {err: unusable},
		// An older Gateway reports an unusable HTTP 2xx answer as 502.
		"unusable_as_502": {err: old},
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			for _, jobs := range [][]Job{groupOf(), groupOf()[:1]} {
				for i := range jobs {
					jobs[i].Attempt = 1
				}
				queue := &fakeQueue{groups: [][]Job{jobs}}
				gateway := &countingGateway{inner: answer}
				w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
				if _, err := w.RunOne(context.Background()); err != nil {
					t.Fatal(err)
				}
				if len(gateway.calls) != 1 {
					t.Fatalf("%d batches: provider asked %d times", len(jobs), len(gateway.calls))
				}
				for _, failure := range queue.failures {
					if failure.Retryable || failure.RetryAt != nil {
						t.Fatalf("an HTTP 2xx answer is retried: %+v", failure)
					}
				}
			}
		})
	}
}

func TestDispatchKeepsAnUnusableAnswerOnceForTheRequest(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}}
	err := &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gemini", Code: "provider_incomplete_transcription",
		Class: audioanalysis.ClassProviderContract, GatewayStatus: 422, ProviderStatus: 200, ProviderResponse: "raw answer",
		RequestID: "0b6c7c43-6f0e-4b8e-9c1a-6a8f2d8b1e11",
		Exchange:  &audioanalysis.Exchange{ProviderStatus: 200, ProviderState: "incomplete", GatewayStatus: 422}}}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: answeredGateway{err: err}}
	if _, runErr := w.RunOne(context.Background()); runErr != nil {
		t.Fatal(runErr)
	}
	if len(queue.requests) != 1 || queue.requests[0].Unusable == nil || queue.requests[0].Unusable.Body != "raw answer" ||
		queue.requests[0].Unusable.ProviderStatus != 200 || queue.requests[0].Response != nil {
		t.Fatalf("saved: %+v", queue.requests)
	}
	if exchange := queue.requests[0].Exchange; exchange == nil || exchange.ProviderState != "incomplete" || exchange.GatewayStatus != 422 {
		t.Fatalf("the exchange was not saved with the answer: %+v", exchange)
	}
	if queue.failures[1].TranscriptionRequestID != 1 || queue.failures[2].TranscriptionRequestID != 1 || queue.failures[1].Retryable {
		t.Fatalf("failures: %+v", queue.failures)
	}
}

func TestDispatchCarriesTheAnswerOnTheFirstOutcomeWhenRubyCouldNotSaveIt(t *testing.T) {
	queue := &fakeQueue{groups: [][]Job{groupOf()}, recordErr: errors.New("ruby unavailable")}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: &untimedGateway{}}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	first, second := queue.results[1], queue.results[2]
	if first.Request == nil || len(first.Request.Unplaced) != 1 || len(first.Request.Leases) != 2 || second.Request != nil ||
		first.TranscriptionRequestID != 0 {
		t.Fatalf("kept: %+v / %+v", first.Kept, second.Kept)
	}
}

func TestDispatchGivesABatchLeasedAgainItsShareOfTheSavedAnswerWithoutARequest(t *testing.T) {
	// The answer to the shared request of groupOf, saved before a crash.
	jobs := groupOf()
	parts, _ := combine(jobs)
	saved := &SavedResponse{ID: 7, Position: 1, BatchCount: 2, RequestMS: parts[len(parts)-1].EndMS, Model: "gemini-transcribe-1",
		Parts: savedParts(parts, parts), Response: SavedTranscript{ProviderTimes: "provider", Pieces: []Piece{
			timedPiece("一", parts[0].StartMS+10, parts[0].StartMS+200),
			timedPiece("三", parts[2].StartMS+10, parts[2].StartMS+200),
		}}}
	second := jobs[1]
	second.Saved = saved
	queue := &fakeQueue{groups: [][]Job{{second}}, permitErr: errors.New("must not be asked")}
	gateway := &countingGateway{inner: &recordingGateway{}}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gateway}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	result := queue.results[2]
	if len(gateway.calls) != 0 || len(queue.failures) != 0 || len(result.Words) != 1 || result.Words[0].Text != "三" ||
		*result.Words[0].StartMS != 400+10 || result.TranscriptionRequestID != 7 || result.RequestCount != 0 ||
		result.Model != "gemini-transcribe-1" || len(result.Timeline) != 1 {
		t.Fatalf("calls=%v result=%+v failures=%+v", gateway.calls, result, queue.failures)
	}
}

func TestSchedulerNeverGroupsABatchWithASavedAnswer(t *testing.T) {
	jobs := groupOf()
	jobs[1].Saved = &SavedResponse{ID: 1}
	s := Scheduler{MaxBatches: 10}
	waiting := map[groupKey]*held{{owner: owner{3, 0}}: {jobs: jobs}}
	if first := s.take(waiting, groupKey{owner: owner{3, 0}}); len(first.Batches) != 1 || first.Batches[0].ID != 1 {
		t.Fatalf("first: %+v", first)
	}
	if second := s.take(waiting, groupKey{owner: owner{3, 0}}); len(second.Batches) != 1 || second.Batches[0].ID != 2 {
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
