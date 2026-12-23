package ffmpeg

import (
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

func pcmLevel(pcm []byte) float64 {
	var sum float64
	for i := 0; i+1 < len(pcm); i += 2 {
		value := float64(int16(binary.LittleEndian.Uint16(pcm[i:]))) / 32768
		sum += value * value
	}
	return 10 * math.Log10(sum/float64(len(pcm)/2))
}

func pcmPeak(pcm []byte) float64 {
	var peak float64
	for i := 0; i+1 < len(pcm); i += 2 {
		peak = max(peak, math.Abs(float64(int16(binary.LittleEndian.Uint16(pcm[i:])))/32768))
	}
	return 20 * math.Log10(peak)
}

type recognitionFixture struct {
	t       *testing.T
	media   MediaTools
	dir     string
	encoder string
}

func newRecognitionFixture(t *testing.T) recognitionFixture {
	encoder, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	probe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	return recognitionFixture{t: t, media: MediaTools{FFmpeg: encoder, FFprobe: probe}, dir: t.TempDir(), encoder: encoder}
}

func (f recognitionFixture) source(name, expression string, seconds int) string {
	path := filepath.Join(f.dir, name)
	fixture := expression + "|" + expression + ":s=44100:d=" + string(rune('0'+seconds))
	if output, err := exec.Command(f.encoder, "-v", "error", "-f", "lavfi", "-i", "aevalsrc="+fixture, path).CombinedOutput(); err != nil {
		f.t.Fatalf("fixture: %v %s", err, output)
	}
	return path
}

func (f recognitionFixture) decode(path string) []byte {
	pcm, err := exec.Command(f.encoder, "-v", "error", "-i", path, "-ac", "1", "-ar", "16000", "-f", "s16le", "-").Output()
	if err != nil {
		f.t.Fatal(err)
	}
	return pcm
}

func (f recognitionFixture) sent(rendered transcriptionbatch.RenderedBatch) []byte {
	batch := filepath.Join(f.dir, "batch.mp3")
	if err := os.WriteFile(batch, rendered.Audio, 0600); err != nil {
		f.t.Fatal(err)
	}
	return f.decode(batch)
}

func ms(pcm []byte, from, to int64) []byte { return pcm[from*pcmBytesPerMS : to*pcmBytesPerMS] }

// The audio sent for transcription has its quiet sounds raised and its peak
// brought to RecognitionPeakDB; a loud voice is not lowered under its own
// level. The materials keep the source's level, and nothing changes the
// timeline.
func TestTranscriptionAudioIsRaisedAndNormalizedAndMaterialsAreNot(t *testing.T) {
	f := newRecognitionFixture(t)
	// A quiet tone (-40 dBFS peak) for 2 s, then a loud one (-6 dBFS) for 2 s, in stereo at 44.1 kHz.
	source := f.source("source.wav", `if(lt(t\,2)\,0.01\,0.5)*sin(440*2*PI*t)`, 4)
	original := f.decode(source)
	quietIn, loudIn := pcmLevel(ms(original, 600, 1900)), pcmLevel(ms(original, 2600, 3900))

	parts := []transcriptionbatch.Part{{SourcePath: source, StartMS: 0, EndMS: 4000, SourceStartMS: 0, SourceEndMS: 4000}}
	rendered, err := f.media.RenderTranscriptionBatch(t.Context(), parts, 1)
	if err != nil {
		t.Fatal(err)
	}
	sent := f.sent(rendered)
	if int64(len(sent)) != rendered.DurationMS()*pcmBytesPerMS || rendered.DurationMS() != 4000 {
		t.Fatalf("timeline %dms, decoded %dms", rendered.DurationMS(), len(sent)/pcmBytesPerMS)
	}
	quietOut, loudOut := pcmLevel(ms(sent, 600, 1900)), pcmLevel(ms(sent, 2600, 3900))
	t.Logf("quiet %.1f -> %.1f dB, loud %.1f -> %.1f dB, peak %.2f dBFS", quietIn, quietOut, loudIn, loudOut, pcmPeak(sent))
	// 2:1 takes the quiet tone half way up to full scale (-43 -> -21.5 dB), and the peak normalization by about 1 dB more or less.
	if quietOut-quietIn < 18 {
		t.Fatalf("quiet voice %.1f -> %.1f dB", quietIn, quietOut)
	}
	if loudOut < loudIn {
		t.Fatalf("loud voice lowered %.1f -> %.1f dB", loudIn, loudOut)
	}
	if peak := pcmPeak(sent); math.Abs(peak-audio.RecognitionPeakDB) > 0.5 {
		t.Fatalf("peak %.2f dBFS", peak)
	}

	// Whisper's request is recognition audio too: its own quiet range brought to the peak level.
	whisper := filepath.Join(f.dir, "whisper.mp3")
	sentMS, err := f.media.EncodeRangesMP3(t.Context(), source, whisper, []audio.Interval{{End: 2 * time.Second}}, 48, 1)
	if err != nil || sentMS != 2000 {
		t.Fatalf("Whisper request %dms: %v", sentMS, err)
	}
	if peak := pcmPeak(ms(f.decode(whisper), 100, 1900)); math.Abs(peak-audio.RecognitionPeakDB) > 0.5 {
		t.Fatalf("Whisper request peak %.2f dBFS", peak)
	}

	material := filepath.Join(f.dir, "material.mp3")
	if err := f.media.EncodeMP3(t.Context(), source, material, audio.Interval{End: 4 * time.Second}, 96); err != nil {
		t.Fatal(err)
	}
	kept := f.decode(material)
	// Within the MP3 encoding's own loss.
	if level := pcmLevel(ms(kept, 600, 1900)); math.Abs(level-quietIn) > 1 {
		t.Fatalf("material's quiet voice at %.1f dB, source %.1f dB", level, quietIn)
	}
	if level := pcmLevel(ms(kept, 2600, 3900)); math.Abs(level-loudIn) > 1 {
		t.Fatalf("material's loud voice at %.1f dB, source %.1f dB", level, loudIn)
	}
}

// A recording whose whole level is far too low (a -60 dBFS peak, under the
// silence check's floor) is raised over it and sent; each source of a batch
// is brought to the peak level with its own gain.
func TestEachSourceIsNormalizedOnItsOwnAndAQuietRecordingIsAudible(t *testing.T) {
	f := newRecognitionFixture(t)
	quiet := f.source("quiet.wav", `0.001*sin(440*2*PI*t)`, 1)
	loud := f.source("loud.wav", `0.3*sin(440*2*PI*t)`, 1)
	rendered, err := f.media.RenderTranscriptionBatch(t.Context(), []transcriptionbatch.Part{
		{SourcePath: quiet, StartMS: 0, EndMS: 1000, SourceEndMS: 1000},
		{Batch: 1, SourcePath: loud, StartMS: 1250, EndMS: 2250, SourceEndMS: 1000},
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pcmLevel(ms(f.decode(quiet), 100, 900)) > -60 {
		t.Fatal("fixture is not under the silence check")
	}
	for i, part := range rendered.Activity {
		if !part.Audible || part.FirstMS > 20 || part.LastMS < 980 {
			t.Fatalf("part %d activity %+v", i, part)
		}
	}
	sent := f.sent(rendered)
	for i, part := range [][2]int64{{100, 900}, {1350, 2150}} {
		if peak := pcmPeak(ms(sent, part[0], part[1])); math.Abs(peak-audio.RecognitionPeakDB) > 0.5 {
			t.Fatalf("source %d peak %.2f dBFS", i, peak)
		}
	}
}
