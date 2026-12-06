package audio

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestMediaToolsProcessAudio(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	original := filepath.Join(dir, "original.wav")
	output := filepath.Join(dir, "segment_001.mp3")
	// A one-second tone between two one-second silences exercises both boundaries.
	filter := `aevalsrc=if(between(t\,1\,2)\,0.2*sin(440*2*PI*t)\,0):s=44100:d=3`
	if log, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", filter, original).CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v: %s", err, log)
	}
	tools := MediaTools{FFmpeg: ffmpeg, FFprobe: ffprobe}
	meta, err := tools.Probe(ctx, original)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Duration != 3*time.Second || meta.SampleRate != 44100 || meta.Channels != 1 {
		t.Fatalf("unexpected original metadata: %+v", meta)
	}
	segments, err := tools.Detect(ctx, original, meta.Duration, -35, 200*time.Millisecond, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 1 || (segments[0].Start-time.Second).Abs() > 5*time.Millisecond ||
		(segments[0].End-2*time.Second).Abs() > 5*time.Millisecond {
		t.Fatalf("unexpected speech intervals: %v", segments)
	}
	if err := tools.EncodeMP3(ctx, original, output, segments[0], 96); err != nil {
		t.Fatal(err)
	}
	result, err := tools.Probe(ctx, output)
	if err != nil {
		t.Fatal(err)
	}
	if result.Codec != "mp3" || result.SampleRate != meta.SampleRate || result.Channels != meta.Channels ||
		(result.Duration-time.Second).Abs() > 100*time.Millisecond {
		t.Fatalf("unexpected MP3 metadata: %+v", result)
	}
}
