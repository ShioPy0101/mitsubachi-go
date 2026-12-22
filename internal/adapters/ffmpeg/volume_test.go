package ffmpeg_test

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/ffmpeg"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

func mediaTools(t *testing.T) ffmpeg.MediaTools {
	t.Helper()
	encoder, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is unavailable")
	}
	return ffmpeg.MediaTools{FFmpeg: encoder, FFprobe: ffprobe}
}

// quietRecording is a 44.1 kHz stereo recording whose "speech" (tones) is at
// -40 dBFS over a -75 dBFS hiss: the levels of a recorder far from the voice.
// Tones 1-2 s, 2.3-3.5 s, 5.5-6 s and 6.7-7.5 s, as in the recognition test.
func quietRecording(t *testing.T, ctx context.Context, media ffmpeg.MediaTools) string {
	t.Helper()
	source := filepath.Join(t.TempDir(), "quiet.wav")
	voice := `between(t\,1\,2)+between(t\,2.3\,3.5)+between(t\,5.5\,6)+between(t\,6.7\,7.5)`
	filter := `aevalsrc=if(` + voice + `\,0.01*sin(440*2*PI*t)\,0)+0.0002*(random(0)-0.5)|if(` + voice +
		`\,0.01*sin(440*2*PI*t)\,0)+0.0002*(random(1)-0.5):s=44100:d=9`
	if log, err := exec.CommandContext(ctx, media.FFmpeg, "-v", "error", "-f", "lavfi", "-i", filter, source).CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v: %s", err, log)
	}
	return source
}

// Speech too quiet for the silence threshold is found once the recording is
// normalized, the hiss between it stays under the threshold, and the
// materials come out at the target loudness with their lengths unchanged.
func TestNormalizedVolumeIsWhatDetectionAndTheMaterialsUse(t *testing.T) {
	media := mediaTools(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	source := quietRecording(t, ctx, media)
	splitter := audiosplit.Splitter{Media: media, Features: media, Loudness: media}
	settings := audiosplit.Settings{NoiseDB: -35, MinimumSilence: 500 * time.Millisecond,
		Padding: 150 * time.Millisecond, MinimumSpeech: 250 * time.Millisecond}

	plain, err := splitter.Plan(ctx, source, settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain.Intervals) != 0 || plain.GainDB != nil {
		t.Fatalf("speech at -40 dBFS was found without normalization: %v", plain.Intervals)
	}

	settings.Volume.Normalize = true
	plan, err := splitter.Plan(ctx, source, settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan.GainDB == nil || *plan.GainDB < 15 || plan.Loudness == nil || !plan.Loudness.Measured {
		t.Fatalf("gain %v from %+v", plan.GainDB, plan.Loudness)
	}
	if len(plan.Intervals) != 3 {
		t.Fatalf("normalized materials %v", plan.Intervals)
	}

	// A gain given (by the browser, or kept from an earlier attempt) is used
	// as it is, and gives the same plan.
	settings.Volume.GainDB = plan.GainDB
	given, err := splitter.Plan(ctx, source, settings, nil)
	if err != nil || given.Loudness != nil || !slices.Equal(given.Intervals, plan.Intervals) {
		t.Fatalf("plan with the given gain: %v %+v %v", err, given.Loudness, given.Intervals)
	}

	dir := t.TempDir()
	segments, err := splitter.Encode(ctx, source, dir, plan, 0, len(plan.Intervals), 96)
	if err != nil {
		t.Fatal(err)
	}
	plainDir := t.TempDir()
	unchanged, err := splitter.Encode(ctx, source, plainDir, audiosplit.Plan{Source: plan.Source, Intervals: plan.Intervals}, 0, len(plan.Intervals), 96)
	if err != nil {
		t.Fatal(err)
	}
	for i, segment := range segments {
		normalized, err := media.Probe(ctx, segment.Path)
		if err != nil {
			t.Fatal(err)
		}
		original, err := media.Probe(ctx, unchanged[i].Path)
		if err != nil {
			t.Fatal(err)
		}
		if normalized.Duration != original.Duration || normalized.Channels != 2 || normalized.SampleRate != 44100 {
			t.Fatalf("material %d changed shape: %+v, without the gain %+v", i, normalized, original)
		}
		loudness, err := media.MeasureLoudness(ctx, segment.Path)
		if err != nil {
			t.Fatal(err)
		}
		before, err := media.MeasureLoudness(ctx, unchanged[i].Path)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(loudness.IntegratedLUFS-before.IntegratedLUFS-*plan.GainDB) > 0.3 {
			t.Fatalf("material %d: %.2f LUFS, %.2f without the gain of %.1f dB", i, loudness.IntegratedLUFS, before.IntegratedLUFS, *plan.GainDB)
		}
	}
}

// The audio sent for transcription is read with the recording's gain; its
// timeline is the same as without it.
func TestTranscriptionAudioIsReadWithTheRecordingsGain(t *testing.T) {
	media := mediaTools(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	source := quietRecording(t, ctx, media)
	parts := func(gain float64) []transcriptionbatch.Part {
		return []transcriptionbatch.Part{
			{StartMS: 0, EndMS: 1000, SourceStartMS: 1000, SourceEndMS: 2000, SourcePath: source, GainDB: gain},
			{StartMS: 1000, EndMS: 2200, SourceStartMS: 2300, SourceEndMS: 3500, SourcePath: source, GainDB: gain},
		}
	}
	measure := func(gain float64) (audio.Loudness, transcriptionbatch.RenderedBatch) {
		rendered, err := media.RenderTranscriptionBatch(ctx, parts(gain), 1)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "batch.mp3")
		if err := os.WriteFile(path, rendered.Audio, 0600); err != nil {
			t.Fatal(err)
		}
		loudness, err := media.MeasureLoudness(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return loudness, rendered
	}
	before, plain := measure(0)
	after, gained := measure(18.5)
	if math.Abs(after.IntegratedLUFS-before.IntegratedLUFS-18.5) > 0.5 {
		t.Fatalf("batch at %.2f LUFS, %.2f without the gain", after.IntegratedLUFS, before.IntegratedLUFS)
	}
	for i, part := range gained.Parts {
		if p := plain.Parts[i]; part.StartMS != p.StartMS || part.EndMS != p.EndMS || part.SourceStartMS != p.SourceStartMS || part.SourceEndMS != p.SourceEndMS {
			t.Fatalf("the gain moved the timeline: %+v, without %+v", gained.Parts, plain.Parts)
		}
	}
	for i := range plain.Activity {
		if !gained.Activity[i].Audible {
			t.Fatalf("normalized part %d is not audible", i)
		}
	}
}
