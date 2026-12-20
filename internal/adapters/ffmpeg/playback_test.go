package ffmpeg

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

func TestRecognitionPlaybackPreservesPitchAndDuration(t *testing.T) {
	encoder, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	probe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.wav")
	if data, err := exec.Command(encoder, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=600:sample_rate=16000:duration=2", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, data)
	}
	original, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	media := MediaTools{FFmpeg: encoder, FFprobe: probe}
	for _, speed := range []audio.PlaybackSpeed{1, 1.25, 2} {
		batch, err := media.RenderTranscriptionBatch(t.Context(), []transcriptionbatch.Part{{SegmentID: 1, SourcePath: source, EndMS: 2000, SourceEndMS: 2000}}, speed)
		if err != nil {
			t.Fatal(err)
		}
		batchPath := filepath.Join(t.TempDir(), "batch.mp3")
		if err := os.WriteFile(batchPath, batch.Audio, 0600); err != nil {
			t.Fatal(err)
		}
		whisperPath := filepath.Join(t.TempDir(), "whisper.mp3")
		whisperDuration, err := media.EncodeRangesMP3(t.Context(), source, whisperPath, []audio.Interval{{End: 2 * time.Second}}, 64, speed)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{batchPath, whisperPath} {
			pcm, err := exec.Command(encoder, "-v", "error", "-i", path, "-ar", "16000", "-ac", "1", "-f", "s16le", "-").Output()
			if err != nil {
				t.Fatal(err)
			}
			duration := whisperDuration
			if path == batchPath {
				duration = batch.DurationMS()
			}
			if delta := duration - speed.SentMS(2000); delta < 0 || delta > 150 {
				t.Fatalf("speed %v actual duration %dms", speed, duration)
			}
			want := duration * pcmBytesPerMS
			if delta := int64(len(pcm)) - want; delta < -32 || delta > 32 {
				t.Fatalf("speed %v duration %d samples, want %d", speed, len(pcm)/2, want/2)
			}
			// Count period starts in the middle 0.25 s, away from fades.
			crossings := 0
			for i := 4001; i < 8000; i++ {
				prev := int16(binary.LittleEndian.Uint16(pcm[(i-1)*2:]))
				next := int16(binary.LittleEndian.Uint16(pcm[i*2:]))
				if prev <= 0 && next > 0 {
					crossings++
				}
			}
			if crossings < 145 || crossings > 155 {
				t.Fatalf("speed %v: frequency changed, %d cycles", speed, crossings)
			}
		}
	}
	after, err := os.ReadFile(source)
	if err != nil || string(after) != string(original) {
		t.Fatal("source changed")
	}
}
