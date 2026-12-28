package ffmpeg_test

import (
	"context"
	"math"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/ffmpeg"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiojobs"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// oneMaterial leases one merged material and listens to its file.
type oneMaterial struct {
	source string
	merged audio.Interval
	listen func(path string)
}

func (q oneMaterial) ClaimMaterials(context.Context) (*audiojobs.MaterialJob, error) {
	return &audiojobs.MaterialJob{ID: 1, SourcePath: q.source, BitrateKbps: 96, Settled: &audiojobs.Settled{Intervals: []audio.Interval{q.merged}}}, nil
}
func (oneMaterial) SettleBoundaries(context.Context, audiojobs.MaterialJob, audiojobs.BoundaryAnswer) (audiojobs.Settled, error) {
	panic("nothing to settle")
}
func (q oneMaterial) PublishMaterials(_ context.Context, _ audiojobs.MaterialJob, _ int, segments []audiosplit.Segment, _ bool, _ int64) error {
	q.listen(segments[0].Path)
	return nil
}
func (oneMaterial) FailMaterials(context.Context, audiojobs.MaterialJob) error { return nil }

// A merged material is one stretch of the source: the pause between its
// candidates, which the transcription never received, is in the file.
func TestAMergedMaterialKeepsThePauseOfTheSource(t *testing.T) {
	encoder, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	source := filepath.Join(dir, "source.wav")
	// Sound at 1-2 s and 5-6 s of 7 s.
	filter := `aevalsrc=if(between(t\,1\,2)+between(t\,5\,6)\,0.2*sin(440*2*PI*t)\,0):s=16000:d=7`
	if log, err := exec.CommandContext(ctx, encoder, "-v", "error", "-f", "lavfi", "-i", filter, source).CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v: %s", err, log)
	}
	tools := ffmpeg.MediaTools{FFmpeg: encoder, FFprobe: ffprobe}
	splitter := audiosplit.Splitter{Media: tools}
	plan, err := splitter.Plan(ctx, source, audiosplit.Settings{NoiseDB: -35, MinimumSilence: 500 * time.Millisecond}, nil)
	if err != nil || len(plan.Intervals) != 2 {
		t.Fatalf("candidates %+v %v", plan.Intervals, err)
	}
	heard := false
	queue := oneMaterial{source: source, merged: audio.Interval{Start: plan.Intervals[0].Start, End: plan.Intervals[1].End}, listen: func(path string) {
		pcm, err := exec.CommandContext(ctx, encoder, "-v", "error", "-i", path, "-ar", "16000", "-ac", "1", "-f", "s16le", "-").Output()
		if err != nil {
			t.Fatal(err)
		}
		level := func(from, to float64) float64 {
			var sum float64
			first, last := int(from*16000), min(int(to*16000), len(pcm)/2)
			for i := first; i < last; i++ {
				sample := float64(int16(uint16(pcm[2*i])|uint16(pcm[2*i+1])<<8)) / 32768
				sum += sample * sample
			}
			return math.Sqrt(sum / float64(last-first))
		}
		if seconds := float64(len(pcm)) / 32000; math.Abs(seconds-5) > 0.15 {
			t.Fatalf("the material lasts %.2f s, want 5", seconds)
		}
		if first, pause, second := level(0.2, 0.8), level(1.3, 3.7), level(4.2, 4.8); first < 0.05 || second < 0.05 || pause > 0.005 {
			t.Fatalf("levels %.3f, pause %.4f, %.3f", first, pause, second)
		}
		heard = true
	}}
	worker := audiojobs.Materials{Queue: queue, Splitter: splitter, Stage: func() (string, func(), error) { return dir, func() {}, nil }}
	if _, err := worker.RunOne(ctx); err != nil || !heard {
		t.Fatalf("heard %t, %v", heard, err)
	}
}
