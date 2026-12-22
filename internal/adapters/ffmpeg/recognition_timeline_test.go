package ffmpeg

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// Detect each marker in the actual decoded samples, independently of the
// timeline sent to the provider. Different frequencies identify each source
// and each compressed piece even if the theoretical time were wrong. The
// recognition audio is compressed, which lowers a loud marker (after an
// onset the compressor's attack lets through louder) and raises the faint
// leakage of the others (MP3, tempo), so a marker spans the windows within
// 12 dB of its strongest one; it is heard at all only over 1800.
func markerCenter(pcm []byte, frequency float64) (int64, bool) {
	const window = 160 // 10 ms at 16 kHz
	var magnitudes []float64
	strongest := 0.0
	for i := 0; i+window*2 <= len(pcm); i += window * 2 {
		var realSum, imaginarySum float64
		for j := 0; j < window; j++ {
			value := float64(int16(binary.LittleEndian.Uint16(pcm[i+2*j:])))
			phase := 2 * math.Pi * frequency * float64(j) / 16000
			realSum += value * math.Cos(phase)
			imaginarySum += value * math.Sin(phase)
		}
		magnitude := 2 * math.Hypot(realSum, imaginarySum) / window
		magnitudes = append(magnitudes, magnitude)
		strongest = max(strongest, magnitude)
	}
	if strongest <= 1800 {
		return 0, false
	}
	first, last := -1, -1
	for i, magnitude := range magnitudes {
		if magnitude >= strongest/4 {
			if first < 0 {
				first = i * 10
			}
			last = i*10 + 10
		}
	}
	return int64(first+last) / 2, true
}

func TestMeasuredRecognitionTimelineAcrossRatesAndCompressedMaterials(t *testing.T) {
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
	first, second := filepath.Join(dir, "first.wav"), filepath.Join(dir, "second.wav")
	fixtures := map[string]string{
		first:  `aevalsrc=if(between(t\,0.2\,0.45)\,0.4*sin(600*2*PI*t)\,if(between(t\,2.2\,2.45)\,0.4*sin(900*2*PI*t)\,0)):s=44100:d=4`,
		second: `aevalsrc=if(between(t\,4.1\,4.35)\,0.4*sin(1200*2*PI*t)\,0):s=48000:d=6`,
	}
	for path, filter := range fixtures {
		if output, err := exec.Command(encoder, "-v", "error", "-f", "lavfi", "-i", filter, path).CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v %s", err, output)
		}
	}
	// Two ranges of the first recording have their intervening pause removed
	// (they are stretched together), while the next recording is separated
	// by the 250 ms padding between recordings.
	parts := []transcriptionbatch.Part{
		{SourcePath: first, StartMS: 0, EndMS: 400, SourceStartMS: 100, SourceEndMS: 500},
		{SourcePath: first, StartMS: 400, EndMS: 800, SourceStartMS: 2100, SourceEndMS: 2500},
		{Batch: 1, SourcePath: second, StartMS: 1050, EndMS: 1500, SourceStartMS: 4000, SourceEndMS: 4450},
	}
	frequencies := []float64{600, 900, 1200}
	centers := []int64{325, 2325, 4225}
	for _, speed := range []audio.PlaybackSpeed{1, 1.2, 1.25, 1.5, 2} {
		t.Run(fmt.Sprint(speed), func(t *testing.T) {
			rendered, err := media.RenderTranscriptionBatch(t.Context(), parts, speed)
			if err != nil {
				t.Fatal(err)
			}
			batch := filepath.Join(dir, fmt.Sprintf("batch-%v.mp3", speed))
			if err := os.WriteFile(batch, rendered.Audio, 0600); err != nil {
				t.Fatal(err)
			}
			pcm, err := exec.Command(encoder, "-v", "error", "-i", batch, "-f", "s16le", "-").Output()
			if err != nil || int64(len(pcm)) != rendered.DurationMS()*pcmBytesPerMS {
				t.Fatalf("decoded duration %dms, timeline %dms: %v", len(pcm)/pcmBytesPerMS, rendered.DurationMS(), err)
			}
			for i, frequency := range frequencies {
				at, ok := markerCenter(pcm, frequency)
				if !ok || at < rendered.Parts[i].StartMS || at >= rendered.Parts[i].EndMS {
					t.Fatalf("marker %v at %d not in own rendered part %+v", frequency, at, rendered.Parts[i])
				}
				sent := rendered.Parts[i]
				source := parts[i].SourceStartMS + audio.ScaleMS(at-sent.StartMS, parts[i].SourceEndMS-parts[i].SourceStartMS, sent.EndMS-sent.StartMS)
				t.Logf("marker %.0fHz: sent=%dms, original=%dms, expected=%dms", frequency, at, source, centers[i])
				if delta := source - centers[i]; delta < -80 || delta > 80 {
					t.Fatalf("restored marker at %d, expected %d", source, centers[i])
				}
			}

			// Whisper consumes one material at a time, including its removed
			// pause. The same physical PCM composition and measured length
			// are used in its independent request.
			whisper := filepath.Join(dir, fmt.Sprintf("whisper-%v.mp3", speed))
			sentMS, err := media.EncodeRangesMP3(t.Context(), first, whisper,
				[]audio.Interval{{Start: 100 * time.Millisecond, End: 500 * time.Millisecond}, {Start: 2100 * time.Millisecond, End: 2500 * time.Millisecond}}, 64, speed)
			if err != nil {
				t.Fatal(err)
			}
			pcm, err = exec.Command(encoder, "-v", "error", "-i", whisper, "-f", "s16le", "-").Output()
			if err != nil || int64(len(pcm)) != sentMS*pcmBytesPerMS {
				t.Fatalf("Whisper decoded duration %d, measured %d: %v", len(pcm)/pcmBytesPerMS, sentMS, err)
			}
			for i, frequency := range frequencies[:2] {
				at, ok := markerCenter(pcm, frequency)
				source := parts[i].SourceStartMS + audio.ScaleMS(at, 800, sentMS) - parts[i].StartMS
				t.Logf("Whisper marker %.0fHz: sent=%dms, original=%dms, expected=%dms", frequency, at, source, centers[i])
				if !ok || source-centers[i] < -80 || source-centers[i] > 80 {
					t.Fatalf("Whisper marker %v original=%d expected=%d", frequency, source, centers[i])
				}
			}
		})
	}
}

// flite provides actual synthesized speech without a paid inference call.
// Mark both edges so that the test detects a shifted onset or a clipped tail.
func TestSpeechEdgesAndRealPaddingAtEveryPlaybackSpeed(t *testing.T) {
	encoder, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	filters, err := exec.Command(encoder, "-hide_banner", "-filters").CombinedOutput()
	if err != nil || !strings.Contains(string(filters), " flite ") {
		t.Skip("FFmpeg flite speech synthesizer not installed")
	}
	dir := t.TempDir()
	raw := filepath.Join(dir, "speech.pcm")
	var input []byte
	var parts []transcriptionbatch.Part
	for i, phrase := range []string{"This is the first recording", "Please mind the gap"} {
		speech, err := exec.Command(encoder, "-v", "error", "-f", "lavfi", "-i", "flite=text='"+phrase+"':voice=slt",
			"-ar", "16000", "-ac", "1", "-f", "s16le", "-").Output()
		if err != nil {
			t.Fatal(err)
		}
		start := int64(len(input) / pcmBytesPerMS)
		marker := func(frequency float64) {
			for j := 0; j < 60*16; j++ {
				value := int16(12000 * math.Sin(2*math.Pi*frequency*float64(j)/16000))
				input = binary.LittleEndian.AppendUint16(input, uint16(value))
			}
		}
		marker(2200)
		input = append(input, speech[:len(speech)/pcmBytesPerMS*pcmBytesPerMS]...)
		marker(2800)
		end := int64(len(input) / pcmBytesPerMS)
		parts = append(parts, transcriptionbatch.Part{Batch: i, StartMS: start, EndMS: end, SourceEndMS: end - start})
		if i == 0 {
			input = append(input, make([]byte, 250*pcmBytesPerMS)...)
		}
	}
	if err := os.WriteFile(raw, input, 0600); err != nil {
		t.Fatal(err)
	}
	media := MediaTools{FFmpeg: encoder}
	for _, speed := range []audio.PlaybackSpeed{1, 1.2, 1.25, 1.5, 2} {
		t.Run(fmt.Sprint(speed), func(t *testing.T) {
			sent, pcm := parts, input
			if speed.Value() != 1 {
				path := filepath.Join(t.TempDir(), "stretched.pcm")
				var err error
				sent, err = media.stretchBatch(t.Context(), raw, path, parts, speed)
				if err != nil {
					t.Fatal(err)
				}
				pcm, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
			}
			if gap := sent[1].StartMS - sent[0].EndMS; gap != 250 {
				t.Fatalf("physical gap is %dms", gap)
			}
			for _, value := range pcm[sent[0].EndMS*pcmBytesPerMS : sent[1].StartMS*pcmBytesPerMS] {
				if value != 0 {
					t.Fatal("speech leaked into the material padding")
				}
			}
			for i, part := range sent {
				samples := pcm[part.StartMS*pcmBytesPerMS : part.EndMS*pcmBytesPerMS]
				head, headOK := markerCenter(samples, 2200)
				tail, tailOK := markerCenter(samples, 2800)
				if !headOK || !tailOK || tail <= head {
					t.Fatalf("material %d lost an edge: head=%d tail=%d", i, head, tail)
				}
				mappedHead := audio.ScaleMS(head, parts[i].EndMS-parts[i].StartMS, part.EndMS-part.StartMS)
				mappedTail := audio.ScaleMS(tail, parts[i].EndMS-parts[i].StartMS, part.EndMS-part.StartMS)
				wantTail := parts[i].EndMS - parts[i].StartMS - 30
				t.Logf("speech material %d: head=%dms (expected 30), tail=%dms (expected %d), sent=%dms",
					i, mappedHead, mappedTail, wantTail, part.EndMS-part.StartMS)
				if abs64(mappedHead-30) > 80 || abs64(mappedTail-wantTail) > 80 {
					t.Fatal("marker timing moved outside the tempo window")
				}
			}
		})
	}
}

func abs64(value int64) int64 {
	return max(value, -value)
}
