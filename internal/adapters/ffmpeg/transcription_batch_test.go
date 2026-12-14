package ffmpeg

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
)

func TestRenderBatchEncodesOneFileWithPaddingAndKeepsSources(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	tone, silence := filepath.Join(dir, "tone.mp3"), filepath.Join(dir, "silence.mp3")
	for path, input := range map[string]string{tone: "sine=frequency=600:sample_rate=16000", silence: "anullsrc=r=16000:cl=mono"} {
		if data, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", input, "-t", "0.4", path).CombinedOutput(); err != nil {
			t.Fatalf("create fixture: %v %s", err, data)
		}
	}
	original, err := os.ReadFile(tone)
	if err != nil {
		t.Fatal(err)
	}
	media := MediaTools{FFmpeg: ffmpeg, FFprobe: ffprobe}
	combined, activity, err := media.RenderTranscriptionBatch(context.Background(), []transcriptionbatch.Part{
		{SegmentID: 1, SourcePath: tone, EndMS: 400, SourceEndMS: 400},
		{SegmentID: 2, SourcePath: silence, StartMS: 650, EndMS: 1050, SourceEndMS: 400},
	})
	if err != nil || len(activity) != 2 || !activity[0].Audible || activity[1].Audible {
		t.Fatalf("bad rendered activity: %+v %v", activity, err)
	}
	out := filepath.Join(dir, "combined.mp3")
	if err := os.WriteFile(out, combined, 0600); err != nil {
		t.Fatal(err)
	}
	// The Xing header carries the encoder delay and end padding. Decode the
	// same file to verify the exact timeline used for mapping word offsets.
	decoded, err := exec.Command(ffmpeg, "-v", "error", "-i", out, "-f", "s16le", "-").Output()
	if err != nil || len(decoded) != 1050*pcmBytesPerMS {
		t.Fatalf("rendered audio has %d PCM bytes, want %d: %v", len(decoded), 1050*pcmBytesPerMS, err)
	}
	after, err := os.ReadFile(tone)
	if err != nil || string(original) != string(after) {
		t.Fatalf("original audio was modified: %v", err)
	}
}
