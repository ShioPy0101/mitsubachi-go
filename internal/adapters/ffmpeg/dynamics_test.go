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

// The audio sent for transcription is compressed: a quiet voice is raised by
// the makeup gain, a loud one lowered; the materials keep the source's level,
// and neither changes the timeline.
func TestTranscriptionAudioIsCompressedAndMaterialsAreNot(t *testing.T) {
	encoder, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	probe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	media := MediaTools{FFmpeg: encoder, FFprobe: probe}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.wav")
	// A quiet tone (-40 dBFS peak) for 2 s, then a loud one (-6 dBFS) for 2 s, in stereo at 44.1 kHz.
	fixture := `aevalsrc=if(lt(t\,2)\,0.01\,0.5)*sin(440*2*PI*t)|if(lt(t\,2)\,0.01\,0.5)*sin(440*2*PI*t):s=44100:d=4`
	if output, err := exec.Command(encoder, "-v", "error", "-f", "lavfi", "-i", fixture, source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, output)
	}
	decode := func(path string, args ...string) []byte {
		pcm, err := exec.Command(encoder, append(append([]string{"-v", "error", "-i", path}, args...), "-ac", "1", "-ar", "16000", "-f", "s16le", "-")...).Output()
		if err != nil {
			t.Fatal(err)
		}
		return pcm
	}
	original := decode(source)
	quietIn, loudIn := pcmLevel(original[600*pcmBytesPerMS:1900*pcmBytesPerMS]), pcmLevel(original[2600*pcmBytesPerMS:3900*pcmBytesPerMS])

	parts := []transcriptionbatch.Part{{SourcePath: source, StartMS: 0, EndMS: 4000, SourceStartMS: 0, SourceEndMS: 4000}}
	rendered, err := media.RenderTranscriptionBatch(t.Context(), parts, 1)
	if err != nil {
		t.Fatal(err)
	}
	batch := filepath.Join(dir, "batch.mp3")
	if err := os.WriteFile(batch, rendered.Audio, 0600); err != nil {
		t.Fatal(err)
	}
	sent := decode(batch)
	if int64(len(sent)) != rendered.DurationMS()*pcmBytesPerMS || rendered.DurationMS() != 4000 {
		t.Fatalf("timeline %dms, decoded %dms", rendered.DurationMS(), len(sent)/pcmBytesPerMS)
	}
	quietOut, loudOut := pcmLevel(sent[600*pcmBytesPerMS:1900*pcmBytesPerMS]), pcmLevel(sent[2600*pcmBytesPerMS:3900*pcmBytesPerMS])
	t.Logf("quiet %.1f -> %.1f dB, loud %.1f -> %.1f dB", quietIn, quietOut, loudIn, loudOut)
	if math.Abs(quietOut-quietIn-audio.RecognitionDynamics.MakeupDB) > 0.5 {
		t.Fatalf("quiet voice %.1f -> %.1f dB", quietIn, quietOut)
	}
	if loudOut >= loudIn {
		t.Fatalf("loud voice %.1f -> %.1f dB", loudIn, loudOut)
	}

	// Whisper's request is recognition audio too.
	whisper := filepath.Join(dir, "whisper.mp3")
	sentMS, err := media.EncodeRangesMP3(t.Context(), source, whisper, []audio.Interval{{End: 2 * time.Second}}, 48, 1)
	if err != nil || sentMS != 2000 {
		t.Fatalf("Whisper request %dms: %v", sentMS, err)
	}
	if level := pcmLevel(decode(whisper)[600*pcmBytesPerMS : 1900*pcmBytesPerMS]); math.Abs(level-quietIn-audio.RecognitionDynamics.MakeupDB) > 0.5 {
		t.Fatalf("Whisper request at %.1f dB", level)
	}

	material := filepath.Join(dir, "material.mp3")
	if err := media.EncodeMP3(t.Context(), source, material, audio.Interval{End: 4 * time.Second}, 96); err != nil {
		t.Fatal(err)
	}
	kept := decode(material)
	// Within the MP3 encoding's own loss: far from the makeup gain.
	if level := pcmLevel(kept[600*pcmBytesPerMS : 1900*pcmBytesPerMS]); math.Abs(level-quietIn) > 1 {
		t.Fatalf("material's quiet voice at %.1f dB, source %.1f dB", level, quietIn)
	}
	if level := pcmLevel(kept[2600*pcmBytesPerMS : 3900*pcmBytesPerMS]); math.Abs(level-loudIn) > 1 {
		t.Fatalf("material's loud voice at %.1f dB, source %.1f dB", level, loudIn)
	}
}
