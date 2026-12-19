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
func (m rangeMedia) EncodeMP3(_ context.Context, _, destination string, interval audio.Interval, _ int) error {
	*m.encoded = append(*m.encoded, interval)
	return os.WriteFile(destination, []byte("mp3"), 0o600)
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
