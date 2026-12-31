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

// batch is a batch of one recording: its ranges back to back from 0.
func batch(id int64, sources ...[2]int64) Job {
	job := Job{ID: id, JobID: id * 10, SourcePath: "/recordings/source.wav"}
	for _, source := range sources {
		length := source[1] - source[0]
		job.Parts = append(job.Parts, audio.RecognitionPart{StartMS: job.DurationMS, EndMS: job.DurationMS + length,
			SourceStartMS: source[0], SourceEndMS: source[1]})
		job.DurationMS += length
	}
	return job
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
	requests   []ProviderRequest
	recordErr  error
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

func (q *fakeQueue) RecordRequest(_ context.Context, request ProviderRequest) (int64, error) {
	if q.recordErr != nil {
		return 0, q.recordErr
	}
	q.requests = append(q.requests, request)
	return int64(len(q.requests)), nil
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
	return Transcript{Pieces: []Piece{timedPiece("案内", 10, 500)}}, err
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
	first := batch(1, [2]int64{0, 1000})
	first.Attempt = 1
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
	if len(parts) != 2 || parts[1].StartMS != parts[0].EndMS {
		return Transcript{}, errors.New("ranges of one recording were not sent back to back")
	}
	return Transcript{Pieces: []Piece{timedPiece("東京", 5, 300), timedPiece("品川", 1005, 1500)}}, nil
}

func TestWorkerSendsARecordingsRangesInOneRequestAndRestoresThemToTheSource(t *testing.T) {
	// Two ranges of one recording, which may lie in two materials: the
	// worker neither knows nor cares.
	queue := &fakeQueue{jobs: []Job{batch(5, [2]int64{3000, 4000}, [2]int64{9000, 10_000})}}
	provider := &twoPartGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: provider}
	claimed, err := w.RunOne(context.Background())
	if !claimed || err != nil || len(queue.failed) > 0 || provider.calls != 1 {
		t.Fatalf("batch not completed in one call: %t %v %+v %d", claimed, err, queue.failed, provider.calls)
	}
	words := queue.result.Words
	if len(words) != 2 || *words[0].StartMS != 3005 || *words[1].StartMS != 9005 || *words[1].EndMS != 9500 ||
		queue.result.ProviderTimes != "provider" || len(queue.result.Timeline) != 2 || queue.result.Timeline[1].SourceStartMS != 9000 {
		t.Fatalf("unexpected result: %+v", queue.result)
	}
}

type noSpeechGateway struct {
	calls  int
	pieces []Piece
}

func (g *noSpeechGateway) TranscribeBatch(context.Context, []byte, []Part, []Activity) (Transcript, error) {
	g.calls++
	return Transcript{Pieces: g.pieces, NoSpeech: len(g.pieces) == 0, Metrics: Metrics{RequestCount: 1}}, nil
}

func TestWorkerStoresConfirmedNoSpeechWithoutRetrying(t *testing.T) {
	queue := &fakeQueue{jobs: []Job{batch(9, [2]int64{0, 1000}, [2]int64{2000, 2750})}}
	provider := &noSpeechGateway{}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: provider}
	if claimed, err := w.RunOne(context.Background()); !claimed || err != nil {
		t.Fatalf("worker failed: claimed=%t err=%v", claimed, err)
	}
	if len(queue.failed) != 0 || provider.calls != 1 || !queue.result.NoSpeech || queue.result.Quiet ||
		queue.result.Words == nil || len(queue.result.Words) != 0 {
		t.Fatalf("no-speech batch was not completed once: failed=%+v calls=%d result=%+v", queue.failed, provider.calls, queue.result)
	}
}

type quietMedia struct{}

func (quietMedia) RenderTranscriptionBatch(_ context.Context, parts []Part, speed audio.PlaybackSpeed) (RenderedBatch, error) {
	return RenderedBatch{Audio: []byte("mp3"), Activity: make([]Activity, len(parts)), Parts: idealParts(parts, speed)}, nil
}

func TestWorkerDoesNotSendAudioWithNothingAudibleAndSaysSo(t *testing.T) {
	queue := &fakeQueue{jobs: []Job{batch(4, [2]int64{0, 1000})}}
	provider := &noSpeechGateway{}
	w := Worker{Queue: queue, Media: quietMedia{}, Gateway: provider}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Quiet is a local measurement, not the provider's answer.
	if provider.calls != 0 || !queue.result.Quiet || queue.result.NoSpeech || len(queue.finished) != 1 {
		t.Fatalf("calls=%d result=%+v", provider.calls, queue.result)
	}
}

func TestWorkerKeepsTimesAnOlderGatewayCorrectedApartFromTheProvidersOwn(t *testing.T) {
	queue := &fakeQueue{jobs: []Job{batch(10, [2]int64{0, 1000})}}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gatewayFunc(func() (Transcript, error) {
		return Transcript{Pieces: []Piece{timedPiece("案内", 10, 20)}, Corrected: true}, nil
	})}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if queue.result.ProviderTimes != "gateway" {
		t.Fatalf("result: %+v", queue.result)
	}
}

type gatewayFunc func() (Transcript, error)

func (f gatewayFunc) TranscribeBatch(context.Context, []byte, []Part, []Activity) (Transcript, error) {
	return f()
}

func TestValidateJobRequiresGosOwnPlan(t *testing.T) {
	good := batch(1, [2]int64{0, 1000}, [2]int64{5000, 5500})
	if err := validateJob(good); err != nil {
		t.Fatal(err)
	}
	pause := func(j *Job, limit audio.PauseLimit, sourceGap, ms int64) {
		j.MaximumPauseMS = limit
		j.Parts[1].SourceStartMS, j.Parts[1].SourceEndMS = 1000+sourceGap, 1500+sourceGap
		j.Parts[1].StartMS += ms
		j.Parts[1].EndMS += ms
		j.DurationMS += ms
	}
	for _, c := range []struct {
		limit   audio.PauseLimit
		gap, ms int64
	}{
		// The pause of the job's limit.
		{1000, 250, 250}, {1000, 600, 600}, {1000, 4000, 1000}, {600, 4000, 600},
		// A job without one, and a plan by a worker that does not know it.
		{0, 4000, audio.PauseMS}, {1000, 600, audio.PauseMS}, {1000, 4000, audio.PauseMS},
	} {
		paused := batch(1, [2]int64{0, 1000}, [2]int64{5000, 5500})
		pause(&paused, c.limit, c.gap, c.ms)
		if err := validateJob(paused); err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	for name, change := range map[string]func(*Job){
		"other padding inside a recording":  func(j *Job) { pause(j, 1000, 4000, 100) },
		"a pause above the maximum":         func(j *Job) { pause(j, 1000, 4000, 1001) },
		"a pause longer than the source's":  func(j *Job) { pause(j, 1000, 600, 1000) },
		"a pause shorter than the source's": func(j *Job) { pause(j, 1000, 600, 500) },
		"a pause where the source has none": func(j *Job) { pause(j, 1000, 100, audio.PauseMS) },
		"a pause above the job's limit":     func(j *Job) { pause(j, 600, 4000, 1000) },
		"a pause without a limit":           func(j *Job) { pause(j, 0, 4000, 1000) },
		"a limit out of range":              func(j *Job) { j.MaximumPauseMS = 1001 },
		"the source's own gap, too short":   func(j *Job) { pause(j, 1000, 249, 249) },
		"ranges out of order":               func(j *Job) { j.Parts[1].SourceStartMS, j.Parts[1].SourceEndMS = 500, 1000 },
		"no source":                         func(j *Job) { j.SourcePath = "" },
		"wrong length":                      func(j *Job) { j.DurationMS++ },
	} {
		job := batch(1, [2]int64{0, 1000}, [2]int64{5000, 5500})
		change(&job)
		if validateJob(job) == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
}

func TestATooLargeBatchIsPlannedAgainFromItsRanges(t *testing.T) {
	job := batch(1, [2]int64{0, 1500}, [2]int64{4000, 5000})
	failure := job.renderedTooLong(job.DurationMS * 2)
	if failure.MaximumAudioMS != (MaximumMS-1000)/2 || len(failure.Replacement) != 0 {
		// The batch is far below the provider's limit; halving it is still
		// larger than the batch, so nothing smaller is proposed.
		t.Fatalf("failure: %+v", failure)
	}
	replacement := job.replan(1200)
	want := []audio.RecognitionBatch{
		{DurationMS: 1200, Parts: []audio.RecognitionPart{{StartMS: 0, EndMS: 1200, SourceStartMS: 0, SourceEndMS: 1200}}},
		{DurationMS: 300, Parts: []audio.RecognitionPart{{StartMS: 0, EndMS: 300, SourceStartMS: 1200, SourceEndMS: 1500}}},
		{DurationMS: 1000, Parts: []audio.RecognitionPart{{StartMS: 0, EndMS: 1000, SourceStartMS: 4000, SourceEndMS: 5000}}},
	}
	if !reflect.DeepEqual(replacement, want) {
		t.Fatalf("replacement: %+v", replacement)
	}
	// The pauses stay those of the job.
	job.MaximumPauseMS = 600
	if replacement = job.replan(3000); len(replacement) != 0 {
		t.Fatalf("not smaller than the batch: %+v", replacement)
	}
	job = batch(1, [2]int64{0, 500}, [2]int64{4000, 4500}, [2]int64{9000, 9500})
	job.MaximumPauseMS = 600
	job.DurationMS = 2700
	if replacement = job.replan(1600); len(replacement) != 2 || replacement[0].DurationMS != 1600 {
		t.Fatalf("replacement: %+v", replacement)
	}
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
	job := batch(1, [2]int64{0, 1000})
	job.Attempt = 2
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
