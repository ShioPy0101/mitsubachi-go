package ffmpeg_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/ffmpeg"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// One silence detection serves both the materials and recognition: run with
// the shorter minimum, it finds the same materials as the run it replaces.
func TestRecognitionKeepsTheMaterialsOfTheRealSilenceDetection(t *testing.T) {
	encoder, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	source := filepath.Join(t.TempDir(), "speech.wav")
	// Tones as speech: 1-2 s, a 300 ms pause, 2.3-3.5 s, a 2 s pause, 5.5-6 s,
	// a 700 ms pause, 6.7-7.5 s. Three materials: the 300 ms pause is too short
	// to split one.
	voice := `between(t\,1\,2)+between(t\,2.3\,3.5)+between(t\,5.5\,6)+between(t\,6.7\,7.5)`
	filter := `aevalsrc=if(` + voice + `\,0.2*sin(440*2*PI*t)\,0):s=16000:d=9`
	if log, err := exec.CommandContext(ctx, encoder, "-v", "error", "-f", "lavfi", "-i", filter, source).CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v: %s", err, log)
	}
	splitter := audiosplit.Splitter{Media: ffmpeg.MediaTools{FFmpeg: encoder, FFprobe: ffprobe}}
	settings := audiosplit.Settings{NoiseDB: -35, MinimumSilence: 500 * time.Millisecond,
		Padding: 150 * time.Millisecond, MinimumSpeech: 250 * time.Millisecond}
	whole, err := splitter.Plan(ctx, source, settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	settings.Recognition = audio.Recognition{Enabled: true, Before: 100 * time.Millisecond, After: 100 * time.Millisecond}
	cut, err := splitter.Plan(ctx, source, settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(whole.Intervals, cut.Intervals) || len(cut.Intervals) != 3 {
		t.Fatalf("materials %v, without recognition %v", cut.Intervals, whole.Intervals)
	}
	var sent, material time.Duration
	for i, interval := range cut.Intervals {
		material += interval.End - interval.Start
		for _, span := range cut.Recognition[i] {
			sent += span.End - span.Start
		}
	}
	// Each material keeps 100 of its 150 ms padding at either end, and the 300
	// ms pause inside the first is cut down to 200 ms.
	if len(cut.Recognition[0]) != 2 || len(cut.Recognition[1]) != 1 || len(cut.Recognition[2]) != 1 ||
		(material-sent-400*time.Millisecond).Abs() > 20*time.Millisecond {
		t.Fatalf("recognition %v sends %v of %v", cut.Recognition, sent, material)
	}
}

func TestEncodeRangesJoinsOnlyTheRangesInOrder(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.wav")
	// Tones at 2.0-2.4 s and 6.0-6.4 s of an otherwise silent 8 s recording.
	filter := `aevalsrc=if(between(t\,2\,2.4)+between(t\,6\,6.4)\,0.3*sin(600*2*PI*t)\,0):s=44100:d=8`
	if data, err := exec.Command(ffmpegPath, "-v", "error", "-f", "lavfi", "-i", filter, source).CombinedOutput(); err != nil {
		t.Fatalf("create fixture: %v %s", err, data)
	}
	destination := filepath.Join(dir, "ranges.mp3")
	media := ffmpeg.MediaTools{FFmpeg: ffmpegPath}
	ranges := []audio.Interval{{Start: 1900 * time.Millisecond, End: 2500 * time.Millisecond}, {Start: 5900 * time.Millisecond, End: 6500 * time.Millisecond}}
	if err := media.EncodeRangesMP3(t.Context(), source, destination, ranges, 64); err != nil {
		t.Fatal(err)
	}
	pcm, err := exec.Command(ffmpegPath, "-v", "error", "-i", destination, "-f", "s16le", "-ac", "1", "-ar", "8000", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	// 8 kHz samples: loud at 100-500 ms and 700-1100 ms, quiet between.
	level := func(fromMS, toMS int) (peak int) {
		for i := fromMS * 8; i < toMS*8 && 2*i+1 < len(pcm); i++ {
			peak = max(peak, abs(int(int16(uint16(pcm[2*i])|uint16(pcm[2*i+1])<<8))))
		}
		return peak
	}
	if n := len(pcm) / 16; n < 1150 || n > 1300 {
		t.Fatalf("joined length %d ms, want about 1200 ms", n)
	}
	if level(150, 450) < 3000 || level(750, 1050) < 3000 || level(550, 650) > 300 {
		t.Fatalf("levels: first %d, second %d, between %d", level(150, 450), level(750, 1050), level(550, 650))
	}
}

func abs(value int) int {
	if value < 0 {
		return -value
	}
	return value
}
