package ffmpeg

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// pipelineQueue permits every batch and keeps what is reported.
type pipelineQueue struct{ reports []transcriptionbatch.Report }

func (*pipelineQueue) LeaseBatches(context.Context, transcriptionbatch.Lease) ([]transcriptionbatch.Job, error) {
	return nil, nil
}

func (*pipelineQueue) PermitBatches(_ context.Context, jobs []transcriptionbatch.Job) ([]transcriptionbatch.Permit, error) {
	permits := make([]transcriptionbatch.Permit, len(jobs))
	for i, job := range jobs {
		permits[i] = transcriptionbatch.Permit{ID: job.ID, Status: "permitted"}
	}
	return permits, nil
}

func (*pipelineQueue) RecordRequest(context.Context, transcriptionbatch.ProviderRequest) (int64, error) {
	return 1, nil
}

func (q *pipelineQueue) ReportBatches(_ context.Context, reports []transcriptionbatch.Report) error {
	q.reports = append(q.reports, reports...)
	return nil
}

// listeningGateway plays the provider: it decodes the audio it receives and
// answers, for every marker tone it hears, a word timed where it heard it
// (on the audio as sent, as a provider would).
type listeningGateway struct {
	ffmpeg string
	tones  map[float64]string
}

func (g listeningGateway) TranscribeBatch(ctx context.Context, data []byte, _ []transcriptionbatch.Part, _ []transcriptionbatch.Activity) (transcriptionbatch.Transcript, error) {
	path := filepath.Join(os.TempDir(), fmt.Sprintf("pipeline-%d.mp3", os.Getpid()))
	defer os.Remove(path)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return transcriptionbatch.Transcript{}, err
	}
	pcm, err := exec.CommandContext(ctx, g.ffmpeg, "-v", "error", "-i", path, "-f", "s16le", "-").Output()
	if err != nil {
		return transcriptionbatch.Transcript{}, err
	}
	type heard struct {
		at   int64
		text string
	}
	var words []heard
	for frequency, text := range g.tones {
		if at, ok := markerCenter(pcm, frequency); ok {
			words = append(words, heard{at, text})
		}
	}
	// In the order heard.
	for i := range words {
		for j := i + 1; j < len(words); j++ {
			if words[j].at < words[i].at {
				words[i], words[j] = words[j], words[i]
			}
		}
	}
	var pieces []transcriptionbatch.Piece
	for _, word := range words {
		start, end := word.at, word.at
		pieces = append(pieces, transcriptionbatch.Piece{Text: word.text, StartMS: &start, EndMS: &end})
	}
	return transcriptionbatch.Transcript{Pieces: pieces, Metrics: transcriptionbatch.Metrics{RequestCount: 1}}, nil
}

// TestRecordingsThroughThePipelineAtEverySpeed runs real audio through the
// worker: two recordings, the first sent as compressed ranges with long
// pauses left out (one range crossing where a material boundary would be,
// and two ranges back to back), both in one shared request, at several
// speeds. The provider's times, taken from the audio actually sent, must come
// back on each recording's own source, at the marker tones.
func TestRecordingsThroughThePipelineAtEverySpeed(t *testing.T) {
	encoder, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	probe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.wav"), filepath.Join(dir, "second.flac")
	tone := func(frequency float64, from, to float64) string {
		return fmt.Sprintf(`if(between(t\,%g\,%g)\,0.4*sin(%g*2*PI*t)\,0)`, from, to, frequency)
	}
	fixtures := map[string]string{
		first: "aevalsrc=" + tone(600, 1.0, 1.25) + "+" + tone(900, 4.9, 5.15) + "+" + tone(1200, 7.6, 7.85) +
			":s=44100:d=12",
		second: "aevalsrc=" + tone(1500, 2.0, 2.25) + ":s=48000:d=6",
	}
	for path, filter := range fixtures {
		if output, err := exec.Command(encoder, "-v", "error", "-f", "lavfi", "-i", filter, path).CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v %s", err, output)
		}
	}
	// Source centres of the markers.
	want := map[string]struct {
		recording int64
		at        int64
	}{"一": {1, 1125}, "二": {1, 5025}, "三": {1, 7725}, "四": {2, 2125}}
	plan := func(id int64, source string, ranges ...[2]int64) transcriptionbatch.Job {
		batches := audio.PlanRecognitionBatches(ranges, 3_599_000, audio.MaximumPauseMS)
		if len(batches) != 1 {
			t.Fatalf("plan: %+v", batches)
		}
		return transcriptionbatch.Job{ID: id, JobID: id, OrganizationID: 1, MembershipID: 1, Attempt: 1, SourcePath: source,
			DurationMS: batches[0].DurationMS, Parts: batches[0].Parts, MaximumPauseMS: audio.MaximumPauseMS}
	}
	media := MediaTools{FFmpeg: encoder, FFprobe: probe}
	gateway := listeningGateway{ffmpeg: encoder, tones: map[float64]string{600: "一", 900: "二", 1200: "三", 1500: "四"}}
	for _, speed := range []audio.PlaybackSpeed{1, 1.25, 1.5, 2} {
		t.Run(fmt.Sprint(speed), func(t *testing.T) {
			jobs := []transcriptionbatch.Job{
				// 4.7..5.4 would straddle a material boundary at 5.0; it is one
				// range all the same. 7.4..7.7 and 7.7..8.1 are back to back.
				// The pauses between the others are a second (cut) and 600 ms.
				plan(1, first, [2]int64{800, 1500}, [2]int64{4700, 6800}, [2]int64{7400, 7700}, [2]int64{7700, 8100}),
				plan(2, second, [2]int64{1800, 2500}),
			}
			for i := range jobs {
				jobs[i].AudioSpeed = speed
			}
			queue := &pipelineQueue{}
			worker := transcriptionbatch.Worker{Queue: queue, Media: media, Gateway: gateway}
			if _, err := worker.Dispatch(t.Context(), transcriptionbatch.Dispatch{ID: "d", Batches: jobs}); err != nil {
				t.Fatal(err)
			}
			found := 0
			for _, report := range queue.reports {
				result, ok := report.Payload.(transcriptionbatch.Result)
				if report.Outcome != "completed" || !ok {
					t.Fatalf("report %+v", report)
				}
				for _, word := range result.Words {
					expected := want[word.Text]
					if word.Timing != transcriptionbatch.TimingTimed || expected.recording != report.ID {
						t.Fatalf("word %q in recording %d: %+v", word.Text, report.ID, word)
					}
					delta := *word.StartMS - expected.at
					t.Logf("speed %v: %s sent=%dms source=%dms expected=%dms", speed, word.Text, *word.ProviderStartMS, *word.StartMS, expected.at)
					if delta < -40 || delta > 40 {
						t.Fatalf("%s restored to %d, expected %d", word.Text, *word.StartMS, expected.at)
					}
					found++
				}
			}
			if found != len(want) {
				t.Fatalf("found %d of %d markers: %+v", found, len(want), queue.reports)
			}
		})
	}
}
