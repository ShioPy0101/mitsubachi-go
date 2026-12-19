package ffmpeg

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

func TestExportDisjointSourceRanges(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	probe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	media := MediaTools{FFmpeg: ff, FFprobe: probe}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, caseInfo := range []struct {
		layout, format string
		channels       int
	}{{"stereo", "mp3", 2}, {"5.1", "flac", 6}} {
		t.Run(caseInfo.layout, func(t *testing.T) {
			root := t.TempDir()
			src := filepath.Join(root, "source.wav")
			if data, err := exec.CommandContext(ctx, ff, "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=48000:cl="+caseInfo.layout, "-t", "8", "-c:a", "pcm_s16le", src).CombinedOutput(); err != nil {
				t.Fatalf("fixture: %v %s", err, data)
			}
			meta, err := media.Probe(ctx, src)
			if err != nil {
				t.Fatal(err)
			}
			var target bytes.Buffer
			ranges := []audio.Interval{{Start: time.Second, End: 2 * time.Second}, {Start: 6 * time.Second, End: 7500 * time.Millisecond}}
			if err = media.Export(ctx, src, meta, ranges, &target); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(root, "output."+caseInfo.format)
			if err = os.WriteFile(output, target.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			metadata, err := exec.CommandContext(ctx, probe, "-v", "error", "-show_entries", "stream=sample_rate,channels", "-of", "csv=p=0", output).Output()
			if err != nil {
				t.Fatal(err)
			}
			// VBR MP3 without a seekable header has an estimated probe duration;
			// measuring decoded PCM verifies the actual length below.
			if string(metadata) != fmt.Sprintf("48000,%d\n", caseInfo.channels) {
				t.Fatalf("unexpected metadata: %s", metadata)
			}
			decoded, err := exec.CommandContext(ctx, ff, "-v", "error", "-i", output, "-f", "s16le", "pipe:1").Output()
			if err != nil {
				t.Fatal(err)
			}
			ms := len(decoded) * 1000 / (48000 * caseInfo.channels * 2)
			if ms < 2500 || ms > 2550 {
				t.Fatalf("decoded duration %dms", ms)
			}
		})
	}
}
