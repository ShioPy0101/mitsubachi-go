package ffmpeg_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/ffmpeg"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/featureflags"
)

func TestMediaToolsProcessAudio(t *testing.T) {
	encoder, err := exec.LookPath("ffmpeg")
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
	// A one-second tone between two one-second silences exercises both boundaries.
	filter := `aevalsrc=if(between(t\,1\,2)\,0.2*sin(440*2*PI*t)\,0):s=44100:d=3`
	if log, err := exec.CommandContext(ctx, encoder, "-v", "error", "-f", "lavfi", "-i", filter, original).CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v: %s", err, log)
	}
	tools := ffmpeg.MediaTools{FFmpeg: encoder, FFprobe: ffprobe}
	splitter := audiosplit.Splitter{Media: tools, Flags: enabledFlags{}}
	split, err := splitter.Split(ctx, 17, original, dir, audiosplit.Settings{
		NoiseDB: -35, MinimumSilence: 200 * time.Millisecond, BitrateKbps: 96,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	meta := split.Source
	if meta.Duration != 3*time.Second || meta.SampleRate != 44100 || meta.Channels != 1 {
		t.Fatalf("unexpected original metadata: %+v", meta)
	}
	segments := split.Segments
	if len(segments) != 1 || (segments[0].Interval.Start-time.Second).Abs() > 5*time.Millisecond ||
		(segments[0].Interval.End-2*time.Second).Abs() > 5*time.Millisecond ||
		segments[0].Path != filepath.Join(dir, "segment_001.mp3") {
		t.Fatalf("unexpected speech intervals: %v", segments)
	}
	result, err := tools.Probe(ctx, segments[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	if result.Codec != "mp3" || result.SampleRate != meta.SampleRate || result.Channels != meta.Channels ||
		(result.Duration-time.Second).Abs() > 100*time.Millisecond {
		t.Fatalf("unexpected MP3 metadata: %+v", result)
	}
}

type enabledFlags struct{}

func (enabledFlags) Snapshot(context.Context, int64) (map[string]bool, error) {
	return map[string]bool{
		featureflags.AIMaterialManagement: true,
		featureflags.AudioAutoSplit:       true,
	}, nil
}
