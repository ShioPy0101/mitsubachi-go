package ffmpeg

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
		layout, format, codec string
		channels              int
	}{{"stereo", "mp3", "pcm_s16le", 2}, {"5.1", "flac", "pcm_s16le", 6}, {"5.1", "wav", "pcm_f32le", 6}} {
		t.Run(caseInfo.layout+"/"+caseInfo.format, func(t *testing.T) {
			root := t.TempDir()
			src := filepath.Join(root, "source.wav")
			if data, err := exec.CommandContext(ctx, ff, "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=48000:cl="+caseInfo.layout, "-t", "8", "-c:a", caseInfo.codec, src).CombinedOutput(); err != nil {
				t.Fatalf("fixture: %v %s", err, data)
			}
			meta, err := media.Probe(ctx, src)
			if err != nil {
				t.Fatal(err)
			}
			var target bytes.Buffer
			ranges := []audio.Interval{{Start: time.Second, End: 2 * time.Second}, {Start: 6 * time.Second, End: 7500 * time.Millisecond}}
			if err = media.Export(ctx, src, meta, ranges, 0, ExportChannels{}, &target); err != nil {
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

func TestExportStopsOnCancellationAndDecodeFailure(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	media := MediaTools{FFmpeg: ff}
	dir := t.TempDir()
	source := filepath.Join(dir, "missing.wav")
	meta := audio.Metadata{SampleRate: 48000, Channels: 2, Duration: time.Second}
	ranges := []audio.Interval{{End: time.Second}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var output bytes.Buffer
	if err := media.Export(ctx, source, meta, ranges, 0, ExportChannels{}, &output); err == nil {
		t.Fatal("missing source was accepted")
	}
	cancelled, stop := context.WithCancel(ctx)
	stop()
	if err := media.Export(cancelled, source, meta, ranges, 0, ExportChannels{}, &output); err == nil {
		t.Fatal("cancelled export succeeded")
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("unexpected temporary files: %v %v", files, err)
	}
}

func TestExportSeeksNearEndOfSixHourSource(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	probe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	path := filepath.Join(t.TempDir(), "long.wav")
	const rate = 8000
	const size = 6 * 60 * 60 * rate * 2
	header := make([]byte, 44)
	copy(header, "RIFF")
	binary.LittleEndian.PutUint32(header[4:], size+36)
	copy(header[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(header[16:], 16)
	binary.LittleEndian.PutUint16(header[20:], 1)
	binary.LittleEndian.PutUint16(header[22:], 1)
	binary.LittleEndian.PutUint32(header[24:], rate)
	binary.LittleEndian.PutUint32(header[28:], rate*2)
	binary.LittleEndian.PutUint16(header[32:], 2)
	binary.LittleEndian.PutUint16(header[34:], 16)
	copy(header[36:], "data")
	binary.LittleEndian.PutUint32(header[40:], size)
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.Write(header); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err = file.Truncate(size + 44); err != nil {
		file.Close()
		t.Fatal(err)
	}
	file.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	media := MediaTools{FFmpeg: ff, FFprobe: probe}
	meta, err := media.Probe(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err = media.Export(ctx, path, meta, []audio.Interval{{Start: 6*time.Hour - time.Second, End: 6 * time.Hour}}, 0, ExportChannels{}, &output); err != nil {
		t.Fatal(err)
	}
	if output.Len() == 0 || output.Len() > 100000 {
		t.Fatalf("unexpected output size %d", output.Len())
	}
}

// The gain of the automatic playback volume is one value for the recording,
// applied alike to every interval exported.
func TestExportAppliesOneGainToEveryInterval(t *testing.T) {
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
	root := t.TempDir()
	src := filepath.Join(root, "source.wav")
	// A quiet tone (peak 0.2) from 0 to 2 s, a louder one (peak 0.4) from 2 to 4 s (lavfi sine peaks at 1/8).
	if data, err := exec.CommandContext(ctx, ff, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2", "-filter_complex",
		"[0]volume=1.6[a];[1]volume=3.2[b];[a][b]concat=n=2:v=0:a=1", "-c:a", "pcm_s16le", src).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, data)
	}
	meta, err := media.Probe(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	peak := func(gain float64, ranges []audio.Interval) float64 {
		var target bytes.Buffer
		if err := media.Export(ctx, src, meta, ranges, gain, ExportChannels{}, &target); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, ff, "-v", "error", "-i", "pipe:0", "-f", "s16le", "-ac", "1", "pipe:1")
		cmd.Stdin = &target
		decoded, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		maximum := 0
		for i := 0; i+1 < len(decoded); i += 2 {
			v := int(int16(binary.LittleEndian.Uint16(decoded[i:])))
			if v < 0 {
				v = -v
			}
			maximum = max(maximum, v)
		}
		return float64(maximum) / 32768
	}
	first := []audio.Interval{{Start: 500 * time.Millisecond, End: 1500 * time.Millisecond}}
	both := append(first, audio.Interval{Start: 2500 * time.Millisecond, End: 3500 * time.Millisecond})
	if p := peak(0, first); p < 0.19 || p > 0.21 {
		t.Fatalf("unchanged peak %.3f", p)
	}
	// +6 dB doubles the amplitude of each interval: the quiet one is not raised
	// more than the loud one (no per-interval normalization).
	if p := peak(6, first); p < 0.38 || p > 0.42 {
		t.Fatalf("quiet interval with gain %.3f", p)
	}
	if p := peak(6, both); p < 0.76 || p > 0.84 {
		t.Fatalf("both intervals with gain %.3f", p)
	}
}

// Each channel of the source has its own level, so the level of every output
// channel tells what it was made of.
func TestExportMakesTheChosenChannels(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	probe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	media := MediaTools{FFmpeg: ff, FFprobe: probe}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// lavfi sine peaks at 1/8: the channels peak at 0.2, 0.4, 0.1, 0.1, 0.1, 0.1.
	levels := []string{"1.6", "3.2", "0.8", "0.8", "0.8", "0.8"}
	fixture := func(t *testing.T, layout string, levels []string) (string, audio.Metadata) {
		src := filepath.Join(t.TempDir(), "source.wav")
		filter := "pan=" + layout
		for i, level := range levels {
			filter += fmt.Sprintf("|c%d=%s*c0", i, level)
		}
		if data, err := exec.CommandContext(ctx, ff, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
			"-af", filter, "-c:a", "pcm_s16le", src).CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v %s", err, data)
		}
		meta, err := media.Probe(ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		return src, meta
	}
	export := func(t *testing.T, src string, meta audio.Metadata, gain float64, mix ExportChannels) []float64 {
		var target bytes.Buffer
		if err := media.Export(ctx, src, meta, []audio.Interval{{Start: 500 * time.Millisecond, End: 1500 * time.Millisecond}}, gain, mix, &target); err != nil {
			t.Fatal(err)
		}
		output := filepath.Join(t.TempDir(), "output."+ExportFormat(mix.Metadata(meta)))
		if err := os.WriteFile(output, target.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		written, err := media.Probe(ctx, output)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := exec.CommandContext(ctx, ff, "-v", "error", "-i", output, "-f", "s16le", "pipe:1").Output()
		if err != nil {
			t.Fatal(err)
		}
		peaks := make([]float64, written.Channels)
		for i := 0; i+1 < len(decoded); i += 2 {
			v := math.Abs(float64(int16(binary.LittleEndian.Uint16(decoded[i:])))) / 32768
			peaks[i/2%written.Channels] = max(peaks[i/2%written.Channels], v)
		}
		return peaks
	}
	for _, c := range []struct {
		name, layout string
		channels     int
		gain         float64
		mix          ExportChannels
		want         []float64
	}{
		{"unchanged", "stereo", 2, 0, ExportChannels{}, []float64{0.2, 0.4}},
		{"source", "stereo", 2, 0, ExportChannels{"source", "both"}, []float64{0.2, 0.4}},
		{"both to mono", "stereo", 2, 0, ExportChannels{"mono", "both"}, []float64{0.3}},
		{"left to mono", "stereo", 2, 0, ExportChannels{"mono", "left"}, []float64{0.2}},
		{"right to mono", "stereo", 2, 0, ExportChannels{"mono", "right"}, []float64{0.4}},
		{"both to stereo", "stereo", 2, 0, ExportChannels{"stereo", "both"}, []float64{0.2, 0.4}},
		{"left to stereo", "stereo", 2, 0, ExportChannels{"stereo", "left"}, []float64{0.2, 0.2}},
		{"right to stereo", "stereo", 2, 0, ExportChannels{"stereo", "right"}, []float64{0.4, 0.4}},
		{"left with gain", "stereo", 2, 12.04, ExportChannels{"mono", "left"}, []float64{0.8}},
		{"mono source to stereo", "mono", 1, 0, ExportChannels{"stereo", "both"}, []float64{0.2, 0.2}},
		{"mono source has no right", "mono", 1, 0, ExportChannels{"stereo", "right"}, []float64{0.2, 0.2}},
		{"mono source to mono", "mono", 1, 0, ExportChannels{"mono", "left"}, []float64{0.2}},
		{"surround to mono", "5.1", 6, 0, ExportChannels{"mono", "both"}, []float64{1.0 / 6}},
		{"surround right", "5.1", 6, 0, ExportChannels{"mono", "right"}, []float64{0.4}},
	} {
		t.Run(c.name, func(t *testing.T) {
			src, meta := fixture(t, c.layout, levels[:c.channels])
			peaks := export(t, src, meta, c.gain, c.mix)
			if len(peaks) != len(c.want) {
				t.Fatalf("channels %v, want %v", peaks, c.want)
			}
			for i := range peaks {
				if math.Abs(peaks[i]-c.want[i]) > 0.02 {
					t.Fatalf("peaks %.3f, want %.3f", peaks, c.want)
				}
			}
		})
	}
	t.Run("surround to stereo does not clip", func(t *testing.T) {
		src, meta := fixture(t, "5.1", levels)
		peaks := export(t, src, meta, 0, ExportChannels{"stereo", "both"})
		if len(peaks) != 2 || peaks[0] <= 0 || peaks[1] <= peaks[0] || peaks[1] > 0.42 {
			t.Fatalf("peaks %.3f", peaks)
		}
	})
	// The loudest case: every channel plays the same sound. Each peaks at 0.5,
	// and the gain is the one that brings that to -1 dBFS (0.891), which the
	// frontend asks for with the automatic volume.
	for layout, channels := range map[string]int{"5.1": 6, "5.1(side)": 6, "7.1": 8} {
		t.Run(layout+" to stereo with automatic volume does not clip", func(t *testing.T) {
			src, meta := fixture(t, layout, slices.Repeat([]string{"4"}, channels))
			for gain, limit := range map[float64]float64{0: 0.5, 5.02: 0.891} {
				peaks := export(t, src, meta, gain, ExportChannels{"stereo", "both"})
				if len(peaks) != 2 {
					t.Fatalf("channels %v", peaks)
				}
				for _, peak := range peaks {
					if math.Abs(peak-limit) > 0.02 {
						t.Fatalf("gain %.2f: peaks %.3f, want %.3f", gain, peaks, limit)
					}
				}
			}
		})
	}
}

func TestExportChannelsRefuseWhatHasNoMeaning(t *testing.T) {
	for _, bad := range []ExportChannels{{"source", "left"}, {"", "right"}, {"mono", "center"}, {"5.1", "both"}} {
		if bad.Valid() {
			t.Fatalf("accepted %+v", bad)
		}
	}
	for _, good := range []ExportChannels{{}, {"source", "both"}, {"mono", ""}, {"stereo", "right"}} {
		if !good.Valid() {
			t.Fatalf("refused %+v", good)
		}
	}
}
