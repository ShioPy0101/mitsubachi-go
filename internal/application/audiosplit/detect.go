package audiosplit

import (
	"context"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// Detector is a way of finding speech in a source (FFmpeg's silence
// detection, or the browser's speech detection). Each reads the source, or its
// result, once. What is made of the result is not its concern: the material
// boundaries are bounded in length by Plan, and the recognition intervals are
// cut from the voiced spans by audio.RecognitionIntervals, whatever the method.
type Detector interface {
	// gainDB is the recording's normalization gain: detection hears the
	// normalized audio.
	Detect(ctx context.Context, source string, metadata audio.Metadata, gainDB float64) (audio.Speech, error)
}

// SilenceDetector runs FFmpeg's silence detection once. Its materials are
// what they have always been: the speech between silences of at least
// MinimumSilence, padded. When recognition is cut down, the run uses a shorter
// minimum so that shorter pauses are known too; the longer silences it reports
// are the same, so the materials do not change.
type SilenceDetector struct {
	Media    Media
	Settings Settings
}

// shortestPause is the shortest silence looked for in recognition. A pause
// shorter than the speech kept around it would be kept whole anyway.
const shortestPause = 100 * time.Millisecond

func (d SilenceDetector) Detect(ctx context.Context, source string, metadata audio.Metadata, gainDB float64) (audio.Speech, error) {
	settings := d.Settings
	minimum := settings.MinimumSilence
	if recognition := settings.Recognition; recognition.Enabled {
		minimum = min(minimum, max(recognition.Before+recognition.After, shortestPause))
	}
	silence, err := d.Media.DetectSilence(ctx, source, metadata.Duration, settings.NoiseDB, minimum, gainDB)
	if err != nil {
		return audio.Speech{}, err
	}
	material, err := audio.SpeechIntervals(metadata.Duration, audio.LongSilence(silence, settings.MinimumSilence),
		settings.Padding, settings.MinimumSpeech)
	if err != nil {
		return audio.Speech{}, err
	}
	return audio.Speech{Material: material, Voiced: audio.Voiced(metadata.Duration, silence)}, nil
}

// BrowserDetector takes the browser's speech detection of the source, checked
// against the probed audio and the job's bounds. The browser detected speech
// in the audio normalized with the gain it measured, which is the job's gain.
type BrowserDetector struct {
	Result   audio.BrowserVAD
	Settings Settings
}

func (d BrowserDetector) Detect(_ context.Context, _ string, metadata audio.Metadata, _ float64) (audio.Speech, error) {
	return d.Result.Speech(metadata.Duration, d.Settings.MaximumDuration, d.Settings.MaximumSegments)
}

// detector chooses the method: the browser's result when the job has one.
func (s Splitter) detector(settings Settings, vad *audio.BrowserVAD) Detector {
	if vad != nil {
		return BrowserDetector{Result: *vad, Settings: settings}
	}
	return SilenceDetector{Media: s.Media, Settings: settings}
}
