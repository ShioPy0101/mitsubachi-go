package audio

import (
	"math"
	"time"
)

// The audio of recognition (the audio sent for transcription, and the
// browser's speech detection with Silero) is prepared in two steps, never the
// source or the materials people download and play: an upward compressor
// (RecognitionUpward) raises the quiet sounds and leaves the loud ones, then
// a peak normalization (RecognitionPeakDB) brings the recording's peak to one
// level, whatever level it was recorded at. The server's own speech
// detection (silencedetect at a fixed level, and the features) reads the
// source as it is: raising the background over that level would lose its
// pauses.
//
// The browser (mitsubachi-front, recognitionAudio.ts) applies the same two
// steps with the same formulas and values; change both together. The values
// were chosen on recordings whose whole level is far too low (station
// announcements peaking at -50 to -31 dBFS) and on recordings of a normal
// level brought down 44 to 49 dB: Silero then found 89% of the original's
// speech instead of 27%, and every recording reached the transcription,
// where without it the quietest were too quiet to be sent at all. Gemini's
// text and timing on recordings that were sent either way did not change.

// Upward is an upward compressor with a continuous gain curve: no threshold
// and no knee, so the gain never switches at a level. The level is a peak
// detector that rises at once with the signal and falls over Release (the
// attack-free form of the smooth peak detector of Giannoulis, Massberg and
// Reiss, "Digital Dynamic Range Compressor Design—A Tutorial and Analysis",
// JAES 60(6), 2012, eq. 17), and the gain is
//
//	gain_dB = (1 - 1/Ratio) × (−level_dB)
//
// so the output level is level/Ratio in dB: full scale is left as it is, and
// the quieter a sound, the more it is raised. Nothing is lowered. As the
// level is never under the sample's own magnitude, the result never
// overshoots: an onset after silence is not raised more than the sound
// itself, so the peak the normalization reads is the sound's own, and
// nothing within full scale is clipped. The level never counts under FloorDB
// (digital silence), which bounds the gain at (1 - 1/Ratio) × (−FloorDB). It
// has no look-ahead: it delays nothing and keeps the length.
type Upward struct {
	Ratio   float64
	Release time.Duration
	FloorDB float64
}

// RecognitionUpward are the values used: 2:1 (half the level in dB, so a
// -60 dBFS sound comes out at -30), the release of a speech compressor, and
// a floor under 16-bit audio's smallest sample.
var RecognitionUpward = Upward{Ratio: 2, Release: 150 * time.Millisecond, FloorDB: -90}

// RecognitionPeakDB is the level the peak of the compressed recognition audio
// is brought to: 1 dB under full scale leaves room for the MP3 encoding, which
// clipped no sample at it in the test recordings. RecognitionPeakMaximumDB
// bounds the gain, so a recording of digital silence with a trace of noise is
// not raised to full scale.
const (
	RecognitionPeakDB        = -1.0
	RecognitionPeakMaximumDB = 60.0
)

// UpwardCompressor applies an Upward to one stream at a time.
type UpwardCompressor struct {
	release, level  float64
	floor, exponent float64
}

// NewUpwardCompressor returns a compressor for one stream at sampleRate; its
// level starts at silence.
func NewUpwardCompressor(settings Upward, sampleRate int) *UpwardCompressor {
	return &UpwardCompressor{
		release: math.Exp(-1 / (settings.Release.Seconds() * float64(sampleRate))),
		floor:   math.Pow(10, settings.FloorDB/20), exponent: 1/settings.Ratio - 1,
	}
}

// Process returns the sample raised by the gain at the current level.
// Samples are full scale at ±1; the result is kept in that range.
func (c *UpwardCompressor) Process(sample float64) float64 {
	magnitude := math.Abs(sample)
	c.level = max(magnitude, c.release*c.level+(1-c.release)*magnitude)
	// 10^(gain_dB/20) = level^(1/Ratio - 1) for a linear level under 1.
	gain := math.Pow(min(max(c.level, c.floor), 1), c.exponent)
	return min(max(sample*gain, -1), 1)
}

// PeakGain is the linear gain that brings a peak (the largest absolute
// sample, full scale 1) to targetDB, at most maximumDB. A silent signal is
// left as it is.
func PeakGain(peak, targetDB, maximumDB float64) float64 {
	if peak <= 0 {
		return 1
	}
	return min(math.Pow(10, targetDB/20)/peak, math.Pow(10, maximumDB/20))
}
