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
	rendered, err := media.RenderTranscriptionBatch(context.Background(), []transcriptionbatch.Part{
		{SegmentID: 1, SourcePath: tone, EndMS: 400, SourceEndMS: 400},
		{SegmentID: 2, SourcePath: silence, StartMS: 650, EndMS: 1050, SourceEndMS: 400},
	}, 1)
	activity := rendered.Activity
	if err != nil || len(activity) != 2 || !activity[0].Audible || activity[1].Audible {
		t.Fatalf("bad rendered activity: %+v %v", activity, err)
	}
	out := filepath.Join(dir, "combined.mp3")
	if err := os.WriteFile(out, rendered.Audio, 0600); err != nil {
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

func TestRenderBatchReadsTheRangesOfOneFileInOneDecodeAndLeavesThePauseOut(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	material := filepath.Join(dir, "material.mp3")
	// Tone 0.2-0.6 s and 1.6-2.0 s, with a second of silence between.
	filter := `aevalsrc=if(between(t\,0.2\,0.6)+between(t\,1.6\,2)\,0.3*sin(600*2*PI*t)\,0):s=16000:d=2.2`
	if data, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", filter, material).CombinedOutput(); err != nil {
		t.Fatalf("create fixture: %v %s", err, data)
	}
	media := MediaTools{FFmpeg: ffmpeg, FFprobe: ffprobe}
	rendered, err := media.RenderTranscriptionBatch(context.Background(), []transcriptionbatch.Part{
		{SegmentID: 1, SourcePath: material, StartMS: 0, EndMS: 500, SourceStartMS: 150, SourceEndMS: 650},
		{SegmentID: 1, SourcePath: material, StartMS: 500, EndMS: 1000, SourceStartMS: 1550, SourceEndMS: 2050},
	}, 1)
	activity := rendered.Activity
	if err != nil || len(activity) != 2 {
		t.Fatalf("render: %+v %v", activity, err)
	}
	for i, part := range activity {
		// Each range starts 50 ms before its tone and ends 50 ms after it.
		if !part.Audible || part.FirstMS < 20 || part.FirstMS > 80 || part.LastMS < 420 || part.LastMS > 480 {
			t.Fatalf("range %d activity %+v", i, part)
		}
	}
	out := filepath.Join(dir, "combined.mp3")
	if err := os.WriteFile(out, rendered.Audio, 0600); err != nil {
		t.Fatal(err)
	}
	decoded, err := exec.Command(ffmpeg, "-v", "error", "-i", out, "-f", "s16le", "-").Output()
	if err != nil || len(decoded) != 1000*pcmBytesPerMS {
		t.Fatalf("rendered audio has %d PCM bytes, want %d: %v", len(decoded), 1000*pcmBytesPerMS, err)
	}
}

func TestRenderBatchReadsARangeOfASourceInAnyFormat(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	source := filepath.Join(t.TempDir(), "source.wav")
	// A tone at 5.0-5.4 s of an otherwise silent 8 s recording.
	filter := `aevalsrc=if(between(t\,5\,5.4)\,0.3*sin(600*2*PI*t)\,0):s=44100:d=8`
	if data, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", filter, source).CombinedOutput(); err != nil {
		t.Fatalf("create fixture: %v %s", err, data)
	}
	media := MediaTools{FFmpeg: ffmpeg, FFprobe: ffprobe}
	rendered, err := media.RenderTranscriptionBatch(context.Background(), []transcriptionbatch.Part{
		{SegmentID: 1, SourcePath: source, EndMS: 600, SourceStartMS: 4900, SourceEndMS: 5500},
	}, 1)
	activity := rendered.Activity
	if err != nil || !activity[0].Audible || activity[0].FirstMS < 80 || activity[0].FirstMS > 120 || activity[0].LastMS > 520 {
		t.Fatalf("activity %+v, error %v", activity, err)
	}
}
