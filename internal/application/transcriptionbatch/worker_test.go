package transcriptionbatch

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// oneSource names the same recording for every part, as in a single batch.
func oneSource(parts []Part) []int64 { return make([]int64, len(parts)) }

func TestDistributeUsesOffsetsAndKeepsPaddingWordsAsEstimatedAndWordsInQuietParts(t *testing.T) {
	parts := []Part{
		{SegmentID: 7, StartMS: 0, EndMS: 1000, SourceStartMS: 500, SourceEndMS: 1500},
		{SegmentID: 3, StartMS: 1250, EndMS: 2000, SourceEndMS: 750},
		{SegmentID: 4, StartMS: 2250, EndMS: 2700, SourceEndMS: 450},
	}
	activity := []Activity{{Audible: true}, {Audible: true}, {}}
	words := []Word{
		{StartMS: 750, EndMS: 1100, Text: "東京"},
		{StartMS: 1120, EndMS: 1200, Text: "雑音"},
		{StartMS: 1210, EndMS: 1420, Text: "品川"},
		{StartMS: 2300, EndMS: 2400, Text: "幻聴"},
	}
	got, ambiguous, err := distribute(parts, oneSource(parts), activity, words, 2700)
	if err != nil {
		t.Fatal(err)
	}
	// The local energy check found part 3 quiet, but the provider heard words
	// there: what the provider answered is kept. Text timed in the padding
	// (nothing was spoken there) stays with the nearer part, its time unknown.
	if got[0].SegmentID != 7 || got[0].Text != "東京" || got[0].SourceStartMS != 500 ||
		!reflect.DeepEqual(got[0].Timestamps, []audioanalysis.SpeechSegment{{Start: .75, End: 1, Text: "東京", SourceRanges: [][2]int64{{1250, 1500}}}}) ||
		got[1].Text != "雑音品川" || !got[1].Timestamps[0].Estimated || got[1].Timestamps[0].Start != 0 ||
		got[1].Timestamps[1].Estimated ||
		got[2].Silence || got[2].Text != "幻聴" || !reflect.DeepEqual(ambiguous, []bool{false, false, false}) {
		t.Fatalf("unexpected mapping: %+v %v", got, ambiguous)
	}
}

func TestDistributePlacesABoundaryWordWithinARecordingButNotBetweenRecordings(t *testing.T) {
	parts := []Part{
		{SegmentID: 1, EndMS: 1000, SourceEndMS: 1000},
		{SegmentID: 2, StartMS: 1250, EndMS: 2250, SourceEndMS: 1000},
	}
	words := []Word{{StartMS: 900, EndMS: 1500, Text: "境界"}}
	activity := []Activity{{Audible: true}, {Audible: true}}
	// Two materials of one recording: a material boundary is not where the
	// speech stops, so the word goes to the part it overlaps most.
	got, ambiguous, err := distribute(parts, []int64{5, 5}, activity, words, 2250)
	if err != nil || !reflect.DeepEqual(ambiguous, []bool{false, false}) || got[0].Text != "" || got[1].Text != "境界" ||
		!reflect.DeepEqual(got[1].Timestamps[0].SourceRanges, [][2]int64{{0, 250}}) {
		t.Fatalf("boundary word within a recording: %+v %v %v", got, ambiguous, err)
	}
	// Two recordings: neither is guessed.
	got, ambiguous, err = distribute(parts, []int64{5, 6}, activity, words, 2250)
	if err != nil || !reflect.DeepEqual(ambiguous, []bool{true, true}) || got[0].Text != "" || got[1].Text != "" {
		t.Fatalf("boundary word between recordings was assigned: %+v %v %v", got, ambiguous, err)
	}
}

func TestDistributeStoresAudiblePartsWithoutWordsAsEmptyResults(t *testing.T) {
	// Energy marks a chime or noise as audible. Gemini answered the whole batch,
	// so a part that received no words has no speech; it is not incomplete.
	parts := []Part{
		{SegmentID: 1, StartMS: 0, EndMS: 21_216, SourceEndMS: 21_216},
		{SegmentID: 2, StartMS: 21_466, EndMS: 23_194, SourceEndMS: 1_728},
		{SegmentID: 3, StartMS: 23_444, EndMS: 32_276, SourceEndMS: 8_832},
	}
	activity := []Activity{
		{Audible: true, FirstMS: 0, LastMS: 21_000},
		{Audible: true, FirstMS: 100, LastMS: 1_600},
		{Audible: true, FirstMS: 200, LastMS: 8_800},
	}
	for name, words := range map[string][]Word{
		"chime between announcements": {
			{StartMS: 80, EndMS: 600, Text: "まもなく"},
			{StartMS: 23_700, EndMS: 24_200, Text: "お出口"},
		},
		// Speech followed by a long chime in the same part, and an audible
		// last part without words: neither is judged by length or position.
		"speech only at the start": {{StartMS: 80, EndMS: 600, Text: "まもなく"}},
		"no words at all":          {},
	} {
		got, _, err := distribute(parts, oneSource(parts), activity, words, 32_276)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) != len(parts) {
			t.Fatalf("%s: every requested part needs a result: %+v", name, got)
		}
		for i, result := range got {
			if result.SegmentID != parts[i].SegmentID || result.Silence != (result.Text == "") ||
				(result.Silence && len(result.Timestamps) != 0) {
				t.Fatalf("%s: inconsistent part result: %+v", name, result)
			}
		}
	}
}

func TestDistributeNormalizesTimingInsteadOfFailing(t *testing.T) {
	parts := []Part{{SegmentID: 1, EndMS: 10_000}}
	for name, words := range map[string][]Word{
		"past the end": {{StartMS: 100, EndMS: 10_300, Text: "範囲外"}},
		"backwards":    {{StartMS: 500, EndMS: 600, Text: "後"}, {StartMS: 100, EndMS: 200, Text: "前"}},
		"zero length":  {{StartMS: 300, EndMS: 300, Text: "長さ0"}},
		"only a blank": {{StartMS: 100, EndMS: 200, Text: " "}, {StartMS: 200, EndMS: 300, Text: "残る"}},
		"long":         {{StartMS: 0, EndMS: 9_000, Text: strings.Repeat("長", 100_000)}},
	} {
		got, ambiguous, err := distribute(parts, oneSource(parts), []Activity{{Audible: true, LastMS: 9500}}, words, 10_000)
		if err != nil || ambiguous[0] || got[0].Silence || got[0].Text == "" {
			t.Fatalf("%s: %v %v %+v", name, err, ambiguous, got)
		}
		for _, span := range got[0].Timestamps {
			if span.Start < 0 || span.End < span.Start || span.End > 10 {
				t.Fatalf("%s: timing not normalized: %+v", name, got[0].Timestamps)
			}
		}
	}
}

func TestDistributeReportsOnlyThePartsTextWithoutTimingMayBelongTo(t *testing.T) {
	parts := []Part{
		{SegmentID: 1, StartMS: 0, EndMS: 1000},
		{SegmentID: 2, StartMS: 1250, EndMS: 2000},
		{SegmentID: 3, StartMS: 2250, EndMS: 3000},
	}
	activity := []Activity{{Audible: true}, {Audible: true}, {Audible: true}}
	words := []Word{
		{StartMS: 100, EndMS: 400, Text: "一"},
		// Estimated within part 1 only: placed there.
		{StartMS: 400, EndMS: 900, Text: "推定", Estimated: true},
		// Estimated over the gap between parts 2 and 3.
		{StartMS: 1500, EndMS: 2600, Text: "不明", Estimated: true},
	}
	// Parts 2 and 3 are different recordings: either may own the text.
	got, ambiguous, err := distribute(parts, []int64{1, 1, 2}, activity, words, 3000)
	if err != nil || got[0].Text != "一推定" || !reflect.DeepEqual(ambiguous, []bool{false, true, true}) {
		t.Fatalf("unexpected: %v %v %+v", err, ambiguous, got)
	}
	// One recording: the text goes to the part its gap overlaps most, still
	// marked as estimated.
	got, ambiguous, err = distribute(parts, oneSource(parts), activity, words, 3000)
	if err != nil || !reflect.DeepEqual(ambiguous, []bool{false, false, false}) || got[1].Text != "不明" ||
		!got[1].Timestamps[0].Estimated || got[2].Text != "" {
		t.Fatalf("unexpected within one recording: %v %v %+v", err, ambiguous, got)
	}
}

func TestDistributeSpreadsARunOfTextWithoutTimingOverItsGap(t *testing.T) {
	// The provider's timing was lost for the whole answer: every word has the
	// same gap, the whole request. Each material keeps about its own text.
	parts := []Part{
		{SegmentID: 1, StartMS: 0, EndMS: 1000, SourceEndMS: 1000},
		{SegmentID: 2, StartMS: 1250, EndMS: 3250, SourceEndMS: 2000},
	}
	words := []Word{
		{EndMS: 3250, Text: "あいう", Estimated: true},
		{EndMS: 3250, Text: "かきくけこさしすせ", Estimated: true},
	}
	got, ambiguous, err := distribute(parts, oneSource(parts), []Activity{{Audible: true}, {Audible: true}}, words, 3250)
	if err != nil || ambiguous[0] || ambiguous[1] || got[0].Text != "あいう" || got[1].Text != "かきくけこさしすせ" ||
		!got[0].Timestamps[0].Estimated || !got[1].Timestamps[0].Estimated {
		t.Fatalf("unexpected: %v %v %+v", err, ambiguous, got)
	}
}

func TestDistributeKeepsTextWithoutTimingInTheFileWhoseRangesItSpans(t *testing.T) {
	// File 1 sent as two ranges for recognition (its pause left out), then
	// file 2 after the padding between files.
	parts := []Part{
		{SegmentID: 1, StartMS: 0, EndMS: 1000, SourceStartMS: 200, SourceEndMS: 1200},
		{SegmentID: 1, StartMS: 1000, EndMS: 1800, SourceStartMS: 3000, SourceEndMS: 3800},
		{SegmentID: 2, StartMS: 2050, EndMS: 3000, SourceStartMS: 0, SourceEndMS: 950},
	}
	activity := []Activity{{Audible: true}, {Audible: true}, {Audible: true}}
	got, ambiguous, err := distribute(parts, oneSource(parts), activity, []Word{
		{StartMS: 100, EndMS: 700, Text: "次は"},
		{StartMS: 700, EndMS: 1500, Text: "品川", Estimated: true},
		{StartMS: 2100, EndMS: 2500, Text: "です"},
	}, 3000)
	if err != nil || !reflect.DeepEqual(ambiguous, []bool{false, false, false}) {
		t.Fatalf("text within one file was reported as ambiguous: %v %v", ambiguous, err)
	}
	if got[0].Text+got[1].Text != "次は品川" || got[2].Text != "です" {
		t.Fatalf("unexpected mapping: %+v", got)
	}
}

type fakeQueue struct {
	jobs     []Job
	groups   [][]Job
	failed   []Failure
	finished []int64
	released []int64
	result   Result
	// Per batch, for dispatches of several batches.
	results    map[int64]Result
	failures   map[int64]Failure
	permits    map[int64]string
	permitErr  error
	retryAt    *time.Time
	leaseCalls int
	leases     []Lease
}

func (q *fakeQueue) LeaseBatches(_ context.Context, lease Lease) ([]Job, error) {
	q.leaseCalls++
	q.leases = append(q.leases, lease)
	if len(q.groups) > 0 {
		group := q.groups[0]
		q.groups = q.groups[1:]
		return group, nil
	}
	if len(q.jobs) == 0 {
		return nil, nil
	}
	job := q.jobs[0]
	q.jobs = q.jobs[1:]
	return []Job{job}, nil
}

func (q *fakeQueue) PermitBatches(_ context.Context, jobs []Job) ([]Permit, error) {
	if q.permitErr != nil {
		return nil, q.permitErr
	}
	answers := make([]Permit, len(jobs))
	for i, job := range jobs {
		status := q.permits[job.ID]
		if status == "" {
			status = "permitted"
		}
		answers[i] = Permit{ID: job.ID, Status: status}
		if status == "deferred" {
			answers[i].RetryAt = q.retryAt
		}
	}
	return answers, nil
}

func (q *fakeQueue) ReportBatches(_ context.Context, reports []Report) error {
	for _, report := range reports {
		switch report.Outcome {
		case "completed":
			result := report.Payload.(Result)
			q.result = result
			q.finished = append(q.finished, report.ID)
			if q.results == nil {
				q.results = map[int64]Result{}
			}
			q.results[report.ID] = result
		case "failed":
			failure := report.Payload.(Failure)
			q.failed = append(q.failed, failure)
			if q.failures == nil {
				q.failures = map[int64]Failure{}
			}
			q.failures[report.ID] = failure
		case "released":
			q.released = append(q.released, report.ID)
		}
	}
	return nil
}

// RunOne leases the next ready group and sends it, as one scheduler turn
// with an elapsed window would.
func (w Worker) RunOne(ctx context.Context) (bool, error) {
	jobs, err := w.Queue.LeaseBatches(ctx, Lease{Limit: maxLease, PerOwner: maxLease, Order: "fair"})
	if err != nil || len(jobs) == 0 {
		return false, err
	}
	id := ""
	if len(jobs) > 1 {
		id = "6f1c2b0e-8a3d-4c55-9a8e-2b7f3d1e0c4a"
	}
	_, err = w.runDispatch(ctx, Dispatch{ID: id, Batches: jobs})
	return true, err
}

type fakeMedia struct{}

func (fakeMedia) RenderTranscriptionBatch(_ context.Context, parts []Part, speed audio.PlaybackSpeed) (RenderedBatch, error) {
	activity := make([]Activity, len(parts))
	for i := range activity {
		activity[i].Audible = true
	}
	return RenderedBatch{Audio: []byte("mp3"), Activity: activity, Parts: idealParts(parts, speed)}, nil
}

type fakeProvider struct {
	results []error
	calls   int
}

func (p *fakeProvider) TranscribeBatch(context.Context, []byte, []Part, []Activity) (Transcript, error) {
	err := p.results[p.calls]
	p.calls++
	return Transcript{Words: []Word{{StartMS: 10, EndMS: 500, Text: "案内"}}}, err
}

func TestWorkerYieldsAfterQuotaAndKeepsTheSameProviderForRetries(t *testing.T) {
	next := time.Now().Add(47 * time.Minute).Truncate(time.Second)
	quota := &audioanalysis.GatewayError{
		Failure: audioanalysis.Failure{GatewayStatus: 429, Code: "gateway_transcribe_rpd"},
		RetryAt: next,
	}
	temporary := &audioanalysis.GatewayError{Failure: audioanalysis.Failure{
		Source: "gemini", Code: "provider_error", GatewayStatus: 502, ProviderStatus: 500, ProviderRPCStatus: "INTERNAL",
	}}
	first := Job{ID: 1, DurationMS: 1000, Parts: []Part{{SegmentID: 11, EndMS: 1000, SourceEndMS: 1000}}, Attempt: 1}
	second := first
	second.ID = 2
	queue := &fakeQueue{jobs: []Job{first, second}}
	provider := &fakeProvider{results: []error{quota, temporary, nil}}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: provider}
	for range 2 {
		if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
			t.Fatalf("worker did not return its lease: claimed=%t err=%v", claimed, err)
		}
	}
	if len(queue.failed) != 2 || !queue.failed[0].Quota || !queue.failed[0].RetryAt.Equal(next) ||
		queue.failed[1].Quota || !queue.failed[1].Retryable || provider.calls != 2 {
		t.Fatalf("unexpected deferrals %+v, calls=%d", queue.failed, provider.calls)
	}
	if got := queue.failed[1]; got.Source != "gemini" || got.GatewayStatus != 502 ||
		got.ProviderStatus != 500 || got.ProviderRPCStatus != "INTERNAL" {
		t.Fatalf("batch provider diagnostics were lost: %+v", got)
	}
	queue.jobs = append(queue.jobs, second)
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("retry failed: claimed=%t err=%v", claimed, err)
	}
	if !reflect.DeepEqual(queue.finished, []int64{2}) || provider.calls != 3 {
		t.Fatalf("unexpected completion: %+v, calls=%d", queue.finished, provider.calls)
	}
	if claimed, err := w.RunOne(context.Background()); claimed || err != nil || provider.calls != 3 {
		t.Fatalf("completed work was dispatched again: claimed=%t err=%v", claimed, err)
	}
}

type twoPartGateway struct{ calls int }

func (g *twoPartGateway) TranscribeBatch(_ context.Context, _ []byte, parts []Part, _ []Activity) (Transcript, error) {
	g.calls++
	if len(parts) != 2 {
		return Transcript{}, errors.New("parts were not sent together")
	}
	return Transcript{Words: []Word{
		{StartMS: 5, EndMS: 300, Text: "東京"},
		{StartMS: 1255, EndMS: 1500, Text: "品川"},
	}}, nil
}

func TestWorkerSendsTwoMaterialsInOneRequest(t *testing.T) {
	queue := &fakeQueue{jobs: []Job{{ID: 5, DurationMS: 2000, Parts: []Part{
		{SegmentID: 7, EndMS: 1000, SourceEndMS: 1000},
		{SegmentID: 3, StartMS: 1250, EndMS: 2000, SourceEndMS: 750},
	}}}}
	provider := &twoPartGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: provider}
	claimed, err := w.RunOne(context.Background())
	if !claimed || err != nil || len(queue.failed) > 0 || provider.calls != 1 {
		t.Fatalf("batch not completed in one call: %t %v %+v %d", claimed, err, queue.failed, provider.calls)
	}
	if len(queue.result.Parts) != 2 || queue.result.Parts[0].Text != "東京" || queue.result.Parts[1].Text != "品川" {
		t.Fatalf("unexpected transcription: %+v", queue.result.Parts)
	}
}

type noSpeechGateway struct {
	calls int
	words []Word
}

func (g *noSpeechGateway) TranscribeBatch(context.Context, []byte, []Part, []Activity) (Transcript, error) {
	g.calls++
	return Transcript{Words: g.words, NoSpeech: len(g.words) == 0, Metrics: Metrics{RequestCount: 1}}, nil
}

func TestWorkerStoresConfirmedNoSpeechAsSilenceWithoutRetrying(t *testing.T) {
	job := Job{ID: 9, DurationMS: 2000, Parts: []Part{
		{SegmentID: 7, EndMS: 1000, SourceEndMS: 1000},
		{SegmentID: 3, StartMS: 1250, EndMS: 2000, SourceEndMS: 750},
	}}
	queue := &fakeQueue{jobs: []Job{job}}
	provider := &noSpeechGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: provider}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("worker failed: claimed=%t err=%v", claimed, err)
	}
	if len(queue.failed) != 0 || provider.calls != 1 || len(queue.result.Parts) != 2 {
		t.Fatalf("no-speech batch was not completed once: failed=%+v calls=%d", queue.failed, provider.calls)
	}
	for _, part := range queue.result.Parts {
		if !part.Silence || part.Text != "" || part.Timestamps != nil {
			t.Fatalf("no-speech part was not stored as silence: %+v", part)
		}
	}
}

func TestWorkerCompletesAnEmptyTranscriptOnceWithoutRetrying(t *testing.T) {
	// The Gateway client has already checked the structure of the response,
	// so an empty word list is a valid result for every requested part.
	queue := &fakeQueue{jobs: []Job{{ID: 10, DurationMS: 1000, Parts: []Part{{SegmentID: 1, EndMS: 1000, SourceEndMS: 1000}}}}}
	calls := 0
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gatewayFunc(func() (Transcript, error) {
		calls++
		return Transcript{Words: []Word{}}, nil
	})}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("worker failed: claimed=%t err=%v", claimed, err)
	}
	if len(queue.failed) != 0 || len(queue.finished) != 1 || calls != 1 ||
		len(queue.result.Parts) != 1 || !queue.result.Parts[0].Silence {
		t.Fatalf("empty transcript was not completed once: failed=%+v result=%+v calls=%d", queue.failed, queue.result, calls)
	}
}

type gatewayFunc func() (Transcript, error)

func (f gatewayFunc) TranscribeBatch(context.Context, []byte, []Part, []Activity) (Transcript, error) {
	return f()
}

type checkedProvider struct {
	fakeProvider
	checks  []int64
	refusal error
}

func (p *checkedProvider) CheckBatchQuota(_ context.Context, durationMS int64) error {
	p.checks = append(p.checks, durationMS)
	return p.refusal
}

type countingMedia struct {
	fakeMedia
	renders int
}

func (m *countingMedia) RenderTranscriptionBatch(ctx context.Context, parts []Part, speed audio.PlaybackSpeed) (RenderedBatch, error) {
	m.renders++
	return m.fakeMedia.RenderTranscriptionBatch(ctx, parts, speed)
}

func TestQuotaWaitIsDecidedBeforeRenderingAndLetsOtherBatchesRun(t *testing.T) {
	recovers := time.Now().Add(20 * time.Minute).Truncate(time.Second)
	job := Job{ID: 1, DurationMS: 1000, Parts: []Part{{SegmentID: 11, EndMS: 1000, SourceEndMS: 1000}}, Attempt: 2}
	other := job
	other.ID = 2
	queue := &fakeQueue{jobs: []Job{job, other}}
	media := &countingMedia{}
	provider := &checkedProvider{fakeProvider: fakeProvider{results: []error{nil}}, refusal: &audioanalysis.GatewayError{
		Failure: audioanalysis.Failure{Source: "gateway", Code: "quota_tpm", GatewayStatus: 429}, RetryAt: recovers,
	}}
	w := Worker{Queue: queue, Media: media, Gateway: provider}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	got := queue.failed[0]
	if !got.Quota || !got.RetryAt.Equal(recovers) || media.renders != 0 || provider.calls != 0 ||
		!reflect.DeepEqual(provider.checks, []int64{1000}) {
		t.Fatalf("expected a quota wait before rendering: %+v renders=%d calls=%d", got, media.renders, provider.calls)
	}
	// The quota recovered; the next batch is checked again and sent.
	provider.refusal = nil
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	if !reflect.DeepEqual(queue.finished, []int64{2}) || provider.calls != 1 || media.renders != 1 {
		t.Fatalf("the next batch did not run: finished=%v calls=%d", queue.finished, provider.calls)
	}
}

func TestQuotaWaitsDoNotRunOutOfAttempts(t *testing.T) {
	recovers := time.Now().Add(time.Hour)
	refusal := &audioanalysis.GatewayError{
		Failure: audioanalysis.Failure{Source: "gemini", Code: "provider_quota_exhausted", GatewayStatus: 429, ProviderStatus: 429},
		RetryAt: recovers,
	}
	got := schedule(gatewayFailure(refusal, MaximumAttempts), MaximumAttempts)
	if !got.Quota || got.RetryAt == nil {
		t.Fatalf("a quota wait on the last attempt must stay scheduled: %+v", got)
	}
}

func TestBackoffGrowsExponentiallyAndIsCapped(t *testing.T) {
	var previous time.Duration
	for attempt := 1; attempt <= 10; attempt++ {
		delay := audioanalysis.Backoff(attempt)
		if delay < previous || delay > 5*time.Minute {
			t.Fatalf("attempt %d: %v after %v", attempt, delay, previous)
		}
		previous = delay
	}
	if audioanalysis.Backoff(1) != 15*time.Second || audioanalysis.Backoff(3) != time.Minute || previous != 5*time.Minute {
		t.Fatalf("unexpected backoff schedule")
	}
}

func TestGroupedSourceRangesKeepPausesAndRemovedGaps(t *testing.T) {
	parts := []Part{{SegmentID: 7, StartMS: 0, EndMS: 1000, SourceStartMS: 1000}, {SegmentID: 7, StartMS: 1250, EndMS: 2250, SourceStartMS: 9000}, {SegmentID: 8, StartMS: 2500, EndMS: 3000, SourceStartMS: 0}}
	got := groupedSourceRanges(parts, 7, [][2]int64{{1100, 1200}, {1400, 1500}, {9100, 9500}})
	want := [][2]int64{{1100, 1500}, {9100, 9500}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}
