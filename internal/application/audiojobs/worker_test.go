package audiojobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// speechMedia reports a recording with count speech intervals of a second,
// each followed by two seconds of silence.
type speechMedia struct{ count int }

func (m speechMedia) Probe(context.Context, string) (audio.Metadata, error) {
	return audio.Metadata{Codec: "mp3", Duration: time.Duration(m.count*3) * time.Second}, nil
}

func (m speechMedia) DetectSilence(context.Context, string, time.Duration, float64, time.Duration, float64) ([]audio.Interval, error) {
	silence := make([]audio.Interval, m.count)
	for i := range silence {
		start := time.Duration(i*3+1) * time.Second
		silence[i] = audio.Interval{Start: start, End: start + 2*time.Second}
	}
	return silence, nil
}

func (speechMedia) EncodeMP3(_ context.Context, _, destination string, _ audio.Interval, _ int, _ float64) error {
	return os.WriteFile(destination, []byte("mp3"), 0o600)
}

type sent struct {
	action string
	offset *int
	count  int
	first  time.Duration
}

type recordingQueue struct {
	metrics    *SplitMetrics
	gains      []*float64
	batches    []audio.RecognitionBatch
	segments   []audiosplit.Segment
	sent       []sent
	generating int
	staged     []string
}

func (q *recordingQueue) Claim(context.Context) (*Job, error) { return nil, nil }
func (q *recordingQueue) Generating(context.Context, Job) error {
	q.generating++
	return nil
}
func (q *recordingQueue) record(action string, offset *int, segments []audiosplit.Segment) {
	entry := sent{action: action, offset: offset, count: len(segments)}
	if len(segments) > 0 {
		entry.first = segments[0].Interval.Start
	}
	for _, segment := range segments {
		q.staged = append(q.staged, segment.Path)
	}
	q.segments = append(q.segments, segments...)
	q.sent = append(q.sent, entry)
}
func (q *recordingQueue) Append(_ context.Context, job Job, offset int, segments []audiosplit.Segment) error {
	q.gains = append(q.gains, job.GainDB)
	q.record("append", &offset, segments)
	return nil
}
func (q *recordingQueue) Complete(_ context.Context, job Job, offset *int, segments []audiosplit.Segment) error {
	q.metrics, q.batches = job.Metrics, job.Batches
	q.gains = append(q.gains, job.GainDB)
	q.record("complete", offset, segments)
	return nil
}
func (q *recordingQueue) Fail(context.Context, Job) error { return nil }

func newWorker(t *testing.T, queue *recordingQueue, count int) Worker {
	dir := t.TempDir()
	return Worker{
		Queue:    queue,
		Splitter: audiosplit.Splitter{Media: speechMedia{count: count}},
		Settings: audiosplit.Settings{NoiseDB: -35, MinimumSilence: 500 * time.Millisecond, BitrateKbps: 96,
			MaximumDuration: 2 * time.Hour, MaximumSegments: 100},
		Stage: func() (string, func(), error) { return dir, func() {}, nil },
	}
}

func options() *SplitOptions {
	return &SplitOptions{BitrateKbps: 96, MinimumSilenceMS: 500, NoiseDB: -35,
		MaximumDurationMS: (6 * time.Hour).Milliseconds(), MaximumSegments: 1000}
}

func TestALongRecordingIsSentInPartsWithoutMovingBoundaries(t *testing.T) {
	queue := &recordingQueue{}
	worker := newWorker(t, queue, 120)
	job := Job{SourcePath: "/source.mp3", SplitOptions: options(), Published: &Published{}}
	if err := worker.process(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	want := []sent{{"append", nil, 50, 0}, {"append", nil, 50, 150 * time.Second}, {"complete", nil, 20, 300 * time.Second}}
	if len(queue.sent) != len(want) || queue.generating != 1 {
		t.Fatalf("sent %+v, generating %d", queue.sent, queue.generating)
	}
	for i, part := range want {
		got := queue.sent[i]
		if got.action != part.action || got.offset == nil || *got.offset != i*50 || got.count != part.count || got.first != part.first {
			t.Fatalf("part %d: %+v", i, got)
		}
	}
	for _, path := range queue.staged {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("staged file %s was kept after its part was sent", filepath.Base(path))
		}
	}
	if filepath.Base(queue.staged[119]) != "segment_0120.mp3" {
		t.Fatalf("staged names follow the material positions, got %s", filepath.Base(queue.staged[119]))
	}
}

func TestAResumedSplitSkipsThePublishedSegments(t *testing.T) {
	queue := &recordingQueue{}
	worker := newWorker(t, queue, 120)
	// The 60th interval ends at 178 seconds (3 seconds apart, a second long).
	job := Job{SourcePath: "/source.mp3", SplitOptions: options(), Published: &Published{Segments: 60, UntilMS: 178_000}}
	if err := worker.process(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if len(queue.sent) != 2 || *queue.sent[0].offset != 60 || queue.sent[0].count != 50 || queue.sent[0].first != 180*time.Second ||
		queue.sent[1].action != "complete" || *queue.sent[1].offset != 110 || queue.sent[1].count != 10 {
		t.Fatalf("sent %+v", queue.sent)
	}

	queue = &recordingQueue{}
	worker = newWorker(t, queue, 120)
	job.Published = &Published{Segments: 60, UntilMS: 179_000}
	if err := worker.process(t.Context(), job); err == nil || len(queue.sent) != 0 {
		t.Fatalf("a published part that is not the plan's must stop the split, sent %+v", queue.sent)
	}

	queue = &recordingQueue{}
	worker = newWorker(t, queue, 120)
	job.Published = &Published{Segments: 120, UntilMS: 358_000}
	if err := worker.process(t.Context(), job); err != nil || len(queue.sent) != 1 || queue.sent[0].count != 0 || *queue.sent[0].offset != 120 {
		t.Fatalf("a split that published everything only completes, sent %+v, error %v", queue.sent, err)
	}
}

func TestARubyWithoutPartsGetsEverySegmentAtOnce(t *testing.T) {
	queue := &recordingQueue{}
	worker := newWorker(t, queue, 80)
	if err := worker.process(t.Context(), Job{SourcePath: "/source.mp3", SplitOptions: &SplitOptions{BitrateKbps: 96, MinimumSilenceMS: 500, NoiseDB: -35}}); err != nil {
		t.Fatal(err)
	}
	if len(queue.sent) != 1 || queue.sent[0].action != "complete" || queue.sent[0].offset != nil || queue.sent[0].count != 80 {
		t.Fatalf("sent %+v", queue.sent)
	}
}

func TestRubyBoundsApplyWithinTheWorkerSafetyBounds(t *testing.T) {
	worker := newWorker(t, &recordingQueue{}, 1)
	settings := worker.settings(Job{SplitOptions: options()})
	if settings.MaximumDuration != 6*time.Hour || settings.MaximumSegments != 1000 || settings.MaximumSegmentDuration != 0 {
		t.Fatalf("Ruby's bounds were not applied: %+v", settings)
	}
	large := options()
	large.MaximumDurationMS, large.MaximumSegments, large.MaximumSegmentMS = (48 * time.Hour).Milliseconds(), 100_000, 299_000
	settings = worker.settings(Job{SplitOptions: large})
	if settings.MaximumDuration != safetyDuration || settings.MaximumSegments != safetySegments || settings.MaximumSegmentDuration != 299*time.Second {
		t.Fatalf("the worker's safety bounds must hold: %+v", settings)
	}
	settings = worker.settings(Job{SplitOptions: &SplitOptions{BitrateKbps: 96, BrowserTranscription: true}})
	if settings.MaximumDuration != 2*time.Hour || settings.MaximumSegments != 100 || settings.MaximumSegmentDuration != 299*time.Second {
		t.Fatalf("an older Ruby keeps the worker defaults: %+v", settings)
	}
}

func TestRubyControlsCompressionForEachJob(t *testing.T) {
	worker := newWorker(t, &recordingQueue{}, 1)
	worker.Settings.Compression = audio.DefaultCompression
	enabled := false
	threshold := 25
	job := Job{SplitOptions: &SplitOptions{CompressionEnabled: &enabled, CompressionThresholdDB: &threshold}}
	settings := worker.settings(job)
	if settings.Compression.Active() || settings.Compression.Pauses.BelowSpeechDB != 25 {
		t.Fatalf("disabled job: %+v", settings.Compression)
	}
	enabled, threshold = true, 12
	settings = worker.settings(job)
	if !settings.Compression.Pauses.Enabled || !settings.Compression.Stationary.Enabled || settings.Compression.Pauses.BelowSpeechDB != 12 {
		t.Fatalf("enabled job: %+v", settings.Compression)
	}
	settings = worker.settings(Job{SplitOptions: options()})
	if !settings.Compression.Active() || settings.Compression.Pauses.BelowSpeechDB != 18 {
		t.Fatalf("defaults changed: %+v", settings.Compression)
	}
}

func TestPartsAreBoundedBySizeAsWellAsCount(t *testing.T) {
	long := make([]audio.Interval, 40)
	for i := range long {
		start := time.Duration(i) * 300 * time.Second
		long[i] = audio.Interval{Start: start, End: start + 299*time.Second}
	}
	parts := partition(long, 96)
	// 299 seconds at 96 kbps is about 3.6 MB: 14 fit in 48 MiB.
	if len(parts) != 3 || len(parts[0]) != 14 || len(parts[1]) != 14 || len(parts[2]) != 12 {
		sizes := make([]int, len(parts))
		for i, part := range parts {
			sizes[i] = len(part)
		}
		t.Fatalf("part sizes %v", sizes)
	}
}

func TestRubysRecognitionMarginsReachEverySegment(t *testing.T) {
	queue := &recordingQueue{}
	worker := newWorker(t, queue, 60)
	job := Job{SourcePath: "/source.mp3", SplitOptions: options(), Published: &Published{}}
	before, after := 100, 200
	job.SplitOptions.RecognitionBeforeMS, job.SplitOptions.RecognitionAfterMS = &before, &after
	if err := worker.process(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	// The fake detection pads nothing, so each one-second material is its
	// voiced span: it is sent whole, in parts or not.
	if len(queue.segments) != 60 {
		t.Fatalf("sent %d segments", len(queue.segments))
	}
	for i, segment := range queue.segments {
		if len(segment.Recognition) != 1 || segment.Recognition[0] != (audio.Interval{End: time.Second}) {
			t.Fatalf("segment %d recognition %v", i, segment.Recognition)
		}
	}
	settings := worker.settings(job)
	if !settings.Recognition.Enabled || settings.Recognition.Before != 100*time.Millisecond || settings.Recognition.After != 200*time.Millisecond {
		t.Fatalf("recognition %+v", settings.Recognition)
	}
	if worker.settings(Job{SplitOptions: options()}).Recognition.Enabled {
		t.Fatal("a Ruby that sends no margins has materials sent whole")
	}
}

func TestNamingOnlySendsRangesOfTheSourceWithoutEncoding(t *testing.T) {
	queue := &recordingQueue{}
	worker := newWorker(t, queue, 60)
	worker.Splitter.Media = noEncoding{speechMedia{count: 60}}
	job := Job{SourcePath: "/source.wav", SplitOptions: options(), Published: &Published{}}
	job.SplitOptions.NamingOnly = true
	if err := worker.process(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if len(queue.segments) != 60 || len(queue.sent) != 2 {
		t.Fatalf("sent %+v", queue.sent)
	}
	for _, segment := range queue.segments {
		if segment.Path != "" || len(segment.Recognition) == 0 {
			t.Fatalf("segment %+v", segment)
		}
	}
}

type noEncoding struct{ speechMedia }

func (noEncoding) EncodeMP3(context.Context, string, string, audio.Interval, int, float64) error {
	return errors.New("a source kept as it is must not be encoded")
}

func TestCompletionCarriesTheSourceLengthAndTheDetection(t *testing.T) {
	queue := &recordingQueue{}
	worker := newWorker(t, queue, 3)
	if err := worker.process(t.Context(), Job{SourcePath: "/source.wav", SplitOptions: options(), Published: &Published{}}); err != nil {
		t.Fatal(err)
	}
	if queue.metrics == nil || queue.metrics.SourceDurationMS <= 0 || queue.metrics.Detection != "silence" {
		t.Fatalf("metrics %+v", queue.metrics)
	}
}

// flatFeatures is speech everywhere: the compression stages run but find
// nothing to take off.
type flatFeatures struct{}

func (flatFeatures) ReadFeatures(context.Context, string, bool, float64) (audio.Features, error) {
	features := audio.Features{Level: make([]float32, 360_000), Flux: make([]float32, 360_000)}
	for i := range features.Level {
		features.Level[i], features.Flux[i] = -20, 6
	}
	return features, nil
}

func TestCompletionReportsTheCompressionOnlyWhenItRan(t *testing.T) {
	queue := &recordingQueue{}
	worker := newWorker(t, queue, 3)
	worker.Splitter.Features = flatFeatures{}
	worker.Settings.Compression = audio.DefaultCompression
	if err := worker.process(t.Context(), Job{SourcePath: "/source.wav", SplitOptions: options(), Published: &Published{}}); err != nil {
		t.Fatal(err)
	}
	if queue.metrics.Compression != nil {
		t.Fatalf("compression without recognition ranges: %+v", queue.metrics.Compression)
	}

	withRanges := options()
	before, after := 150, 250
	withRanges.RecognitionBeforeMS, withRanges.RecognitionAfterMS = &before, &after
	if err := worker.process(t.Context(), Job{SourcePath: "/source.wav", SplitOptions: withRanges, Published: &Published{}}); err != nil {
		t.Fatal(err)
	}
	compression := queue.metrics.Compression
	if compression == nil || compression.InputMS <= 0 || compression.PausesRemovedMS != 0 || compression.StationaryRemovedMS != 0 {
		t.Fatalf("compression %+v", compression)
	}
	data, _ := json.Marshal(compression)
	want := fmt.Sprintf(`{"stages":["pauses","stationary"],"input_ms":%d,"pauses_removed_ms":0,"stationary_removed_ms":0,"analysis_ms":%d}`,
		compression.InputMS, compression.AnalysisMS)
	if string(data) != want {
		t.Fatalf("json %s, want %s", data, want)
	}
}

func TestTheSplitPlansTheTranscriptionRequestsOnTheSourceWhenAsked(t *testing.T) {
	queue := &recordingQueue{}
	worker := newWorker(t, queue, 60)
	worker.BatchMS = 25_000
	job := Job{SourcePath: "/source.wav", SplitOptions: options(), Published: &Published{}}
	if err := worker.process(t.Context(), job); err != nil || queue.batches != nil {
		t.Fatalf("not asked: %+v %v", queue.batches, err)
	}
	job.SplitOptions.PlanTranscription = true
	if err := worker.process(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	// 60 one-second ranges at 3 s intervals, 20 to a request (with a pause
	// between them): no range is cut, each request starts at 0, and its parts
	// point at the source where the ranges are.
	if len(queue.batches) != 3 || queue.batches[0].DurationMS != 24_750 || queue.batches[2].DurationMS != 24_750 {
		t.Fatalf("batches %+v", queue.batches)
	}
	var next int64
	for i, part := range queue.batches[1].Parts {
		if i > 0 {
			next += audio.PauseMS
		}
		if part.StartMS != next || part.EndMS-part.StartMS != 1000 || part.SourceStartMS != int64(20+i)*3000 {
			t.Fatalf("part %d %+v", i, part)
		}
		next = part.EndMS
	}

	// A recording without speech plans no request at all, but says so.
	if batches := planBatches(nil, 0); batches == nil || len(batches) != 0 {
		t.Fatalf("silent recording: %+v", batches)
	}
}
