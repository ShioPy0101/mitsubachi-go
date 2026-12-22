package audioanalysis

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

type summaryQueue struct {
	authorized bool
	permitted  bool
	completed  bool
	dispatched bool
}

func (q *summaryQueue) ClaimAnalysis(context.Context) (*Job, error) {
	return &Job{ID: 1, Operation: "summary", Transcription: "Platform one."}, nil
}

func (q *summaryQueue) PermitAnalysis(context.Context, Job) error {
	q.permitted = true
	if !q.authorized {
		return errors.New("permission revoked")
	}
	return nil
}

func (q *summaryQueue) CompleteAnalysis(_ context.Context, _ Job, result any) error {
	q.completed = result.(Summary).Summary == "Platform announcement."
	return nil
}

func (q *summaryQueue) FailAnalysis(_ context.Context, _ Job, dispatched bool, _ Failure) error {
	q.dispatched = dispatched
	return nil
}

type fakeSummaryGateway struct {
	calls int
}

func (g *fakeSummaryGateway) Transcribe(context.Context, []byte) (Transcript, error) {
	return Transcript{}, errors.New("summary must not send any MP3")
}

func (g *fakeSummaryGateway) Summarize(_ context.Context, transcript string, _ []SpeechSegment) (Summary, error) {
	g.calls++
	if transcript != "Platform one." {
		return Summary{}, errors.New("summary must receive the persisted transcript")
	}
	return Summary{Summary: "Platform announcement."}, nil
}

func TestSummaryRequiresPermissionBeforeCallingTheGateway(t *testing.T) {
	queue := &summaryQueue{}
	gateway := &fakeSummaryGateway{}
	worker := Worker{Queue: queue, Gateway: gateway}
	claimed, err := worker.RunOne(t.Context())
	if !claimed || err == nil || !queue.permitted || queue.dispatched || gateway.calls != 0 {
		t.Fatalf("revoked request: claimed=%v, err=%v, calls=%d", claimed, err, gateway.calls)
	}

	queue.authorized = true
	claimed, err = worker.RunOne(t.Context())
	if !claimed || err != nil || gateway.calls != 1 || !queue.completed {
		t.Fatalf("authorized request: claimed=%v, err=%v, calls=%d", claimed, err, gateway.calls)
	}
}

// rangeMedia is a two-minute WAV source; it records the ranges it encoded.
type rangeMedia struct{ encoded *[]audio.Interval }

func (rangeMedia) Probe(context.Context, string) (audio.Metadata, error) {
	return audio.Metadata{Codec: "pcm_s16le", Duration: 2 * time.Minute}, nil
}
func (rangeMedia) CopyMP3(context.Context, string, string, audio.Interval) error {
	return errors.New("a range of a source is encoded, not copied")
}
func (m rangeMedia) EncodeRangesMP3(_ context.Context, _, destination string, ranges []audio.Interval, _ int, speed audio.PlaybackSpeed, _ float64) (int64, error) {
	*m.encoded = append(*m.encoded, ranges...)
	var duration int64
	for _, span := range ranges {
		duration += (span.End - span.Start).Milliseconds()
	}
	return speed.SentMS(duration), os.WriteFile(destination, []byte("mp3"), 0o600)
}

type chunkGateway struct{ fakeSummaryGateway }

func (*chunkGateway) Transcribe(context.Context, []byte) (Transcript, error) {
	return Transcript{Transcription: "次は新得", Model: "whisper", Segments: []SpeechSegment{{Start: 1, End: 2, Text: "次は新得"}}}, nil
}

func TestTranscriptionReadsOnlyTheRangeOfASourceKeptAsItIs(t *testing.T) {
	var encoded []audio.Interval
	worker := Worker{Media: rangeMedia{encoded: &encoded}, Gateway: &chunkGateway{}, Queue: &summaryQueue{authorized: true}}
	job := Job{ID: 1, Operation: "transcription", SourcePath: "/source.wav", SourceStartMS: 30_000, DurationMS: 70_000}
	dispatched := false
	result, err := worker.transcribe(t.Context(), job, &dispatched)
	if err != nil {
		t.Fatal(err)
	}
	want := []audio.Interval{{Start: 30 * time.Second, End: 85 * time.Second}, {Start: 85 * time.Second, End: 100 * time.Second}}
	if !slices.Equal(encoded, want) {
		t.Fatalf("encoded %v, want %v", encoded, want)
	}
	// Timestamps are on the segment's own timeline.
	if result.RequestCount != 2 || result.Segments[1].Start != 56 {
		t.Fatalf("result %+v", result)
	}

	job.SourceStartMS, job.DurationMS = 100_000, 30_000
	if _, err := worker.transcribe(t.Context(), job, &dispatched); err == nil {
		t.Fatal("a range past the end of the source was read")
	}
}

// timedGateway answers every request with one segment at 1-2 s.
type timedGateway struct{ fakeSummaryGateway }

func (*timedGateway) Transcribe(context.Context, []byte) (Transcript, error) {
	return Transcript{Transcription: "発車します", Model: "whisper", Segments: []SpeechSegment{{Start: 1, End: 2, Text: "発車します"}}}, nil
}

func TestTranscriptionSendsOnlyTheRecognitionRangesAndMapsTimesBack(t *testing.T) {
	var encoded []audio.Interval
	media := rangeMedia{encoded: &encoded}
	worker := Worker{Media: media, Gateway: &timedGateway{}, Queue: &summaryQueue{authorized: true}}
	// 30 s + 40 s of speech in a 90 s segment: 55 s, then the remaining 15 s.
	job := Job{ID: 1, Operation: "transcription", SourcePath: "/source.wav", SourceStartMS: 10_000, DurationMS: 90_000,
		RecognitionRanges: [][2]int64{{0, 30_000}, {40_000, 80_000}}}
	dispatched := false
	result, err := worker.transcribe(t.Context(), job, &dispatched)
	if err != nil {
		t.Fatal(err)
	}
	want := []audio.Interval{
		{Start: 10 * time.Second, End: 40 * time.Second}, {Start: 50 * time.Second, End: 75 * time.Second},
		{Start: 75 * time.Second, End: 90 * time.Second},
	}
	if !slices.Equal(encoded, want) {
		t.Fatalf("encoded %v, want %v", encoded, want)
	}
	// 1-2 s of each request is 1-2 s of the segment, then 65-66 s.
	// 70 s of the 90 s segment were sent.
	if result.SentAudioMS != 70_000 {
		t.Fatalf("sent %d ms", result.SentAudioMS)
	}
	if result.RequestCount != 2 || len(result.Segments) != 2 ||
		result.Segments[0].Start != 1 || result.Segments[0].End != 2 || result.Segments[1].Start != 66 || result.Segments[1].End != 67 {
		t.Fatalf("result %+v", result)
	}

	job.RecognitionRanges = [][2]int64{{0, 30_000}, {20_000, 95_000}}
	if _, err := worker.transcribe(t.Context(), job, &dispatched); err == nil {
		t.Fatal("overlapping ranges were sent")
	}
}

func TestFasterWhisperRestoresTimesAcrossRangesAndChunks(t *testing.T) {
	var encoded []audio.Interval
	worker := Worker{Media: rangeMedia{encoded: &encoded}, Gateway: &timedGateway{}, Queue: &summaryQueue{authorized: true}}
	job := Job{ID: 1, Operation: "transcription", SourcePath: "/source.wav", SourceIsOriginal: true,
		DurationMS: 90_000, AudioSpeed: 1.5, RecognitionRanges: [][2]int64{{0, 30_000}, {40_000, 80_000}}}
	dispatched := false
	result, err := worker.transcribe(t.Context(), job, &dispatched)
	if err != nil {
		t.Fatal(err)
	}
	if result.RequestCount != 2 || len(result.Segments) != 2 || result.Segments[0].Start != 1.5 ||
		result.Segments[0].End != 3 || result.Segments[1].Start != 66.5 || result.Segments[1].End != 68 {
		t.Fatalf("incorrect timestamp mapping: %+v", result)
	}
	if result.SpeedInputMS != 70_000 || result.SpeedOutputMS != 46_667 || result.SentAudioMS != 46_667 {
		t.Fatalf("incorrect playback metrics: %+v", result)
	}
}

func TestRequestsMadeOfSeveralRangesMapTimesAcrossThem(t *testing.T) {
	pieces := []audio.Interval{{Start: time.Second, End: 2 * time.Second}, {Start: 40 * time.Second, End: 70 * time.Second}}
	for seconds, want := range map[float64]time.Duration{0: time.Second, 0.5: 1500 * time.Millisecond, 1: 2 * time.Second,
		1.5: 40500 * time.Millisecond, 31: 70 * time.Second, 40: 70 * time.Second} {
		if got := segmentTime(pieces, seconds); got != want {
			t.Errorf("segmentTime(%v) = %v, want %v", seconds, got, want)
		}
	}
	whole := planChunks(nil, 110300*time.Millisecond, 55*time.Second)
	if len(whole) != 2 || whole[1][0] != (audio.Interval{Start: 55 * time.Second, End: 110300 * time.Millisecond}) {
		t.Fatalf("whole segment chunks %v", whole)
	}
}

// gainMedia is a two-minute source that records the gain it was read with.
type gainMedia struct {
	rangeMedia
	gains *[]float64
}

func (m gainMedia) EncodeRangesMP3(ctx context.Context, source, destination string, ranges []audio.Interval, bitrate int, speed audio.PlaybackSpeed, gain float64) (int64, error) {
	*m.gains = append(*m.gains, gain)
	return m.rangeMedia.EncodeRangesMP3(ctx, source, destination, ranges, bitrate, speed, gain)
}

func TestARangeOfTheRecordingItselfIsReadWithItsGain(t *testing.T) {
	var encoded []audio.Interval
	var gains []float64
	worker := Worker{Media: gainMedia{rangeMedia{encoded: &encoded}, &gains}, Gateway: &chunkGateway{}, Queue: &summaryQueue{authorized: true}}
	job := Job{ID: 1, Operation: "transcription", SourcePath: "/source.wav", SourceIsOriginal: true, SourceStartMS: 0,
		DurationMS: 30_000, VolumeGainDB: 6.5}
	dispatched := false
	if _, err := worker.transcribe(t.Context(), job, &dispatched); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gains, []float64{6.5}) {
		t.Fatalf("read with %v", gains)
	}
	job.VolumeGainDB = 40
	if _, err := worker.transcribe(t.Context(), job, &dispatched); err == nil {
		t.Fatal("a gain of 40 dB was used")
	}
}
