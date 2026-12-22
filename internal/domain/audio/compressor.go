package audio

import (
	"math"
	"time"
)

// DynamicRange is the dynamic range compressor applied to the audio sent for
// transcription and to the audio of the browser's speech detection (Silero),
// never to the source or to the materials people download. The server's own
// speech detection (silencedetect at a fixed level, and the features) reads
// the source as it is: the makeup gain would lift a background of -45 to -50
// dBFS over that level and its pauses would be lost. It is the feed-forward compressor of
// Giannoulis, Massberg and Reiss, "Digital Dynamic Range Compressor
// Design—A Tutorial and Analysis" (JAES 60(6), 2012): a soft-knee gain
// computer on the sample's level in dB, a smooth branching peak detector on
// the gain reduction (attack and release), then a makeup gain. It has no
// look-ahead, so it delays nothing and keeps the length.
//
// Quiet speech under the threshold gains the full makeup gain; loud speech
// over it is reduced by the ratio first, so the level difference between
// speakers, and between a recording and another, shrinks. The background is
// raised by the makeup gain too: that is accepted, for speech is missed less.
//
// The browser (mitsubachi-front, recognitionCompressor.ts) applies the same
// compressor with the same values; change both together. The values are
// those of a speech compressor (threshold -30 dBFS, 4:1, 10 dB soft knee,
// 5 ms attack, 150 ms release); the makeup gain of 12 dB brought every small
// utterance of the test recordings into the browser's speech detection.
type DynamicRange struct {
	ThresholdDB float64
	Ratio       float64
	KneeDB      float64
	Attack      time.Duration
	Release     time.Duration
	MakeupDB    float64
}

// RecognitionDynamics are the values used.
var RecognitionDynamics = DynamicRange{
	ThresholdDB: -30, Ratio: 4, KneeDB: 10,
	Attack: 5 * time.Millisecond, Release: 150 * time.Millisecond, MakeupDB: 12,
}

// minimumLevelDB is the level of a zero sample: far under any knee, where
// the gain is the makeup gain.
const minimumLevelDB = -120.0

// Compressor applies a DynamicRange to one stream of samples at a time.
type Compressor struct {
	settings         DynamicRange
	attack, release  float64
	reduction        float64
	makeupDB, slope  float64
	kneeLow, kneeTop float64
}

// NewCompressor returns a compressor for one stream at sampleRate; its state
// starts at no gain reduction.
func NewCompressor(settings DynamicRange, sampleRate int) *Compressor {
	coefficient := func(d time.Duration) float64 {
		return math.Exp(-1 / (d.Seconds() * float64(sampleRate)))
	}
	return &Compressor{
		settings: settings, attack: coefficient(settings.Attack), release: coefficient(settings.Release),
		makeupDB: settings.MakeupDB, slope: 1/settings.Ratio - 1,
		kneeLow: settings.ThresholdDB - settings.KneeDB/2, kneeTop: settings.ThresholdDB + settings.KneeDB/2,
	}
}

// staticReduction is how many dB the gain computer takes off a level
// (equation 4 of the paper, as a reduction).
func (c *Compressor) staticReduction(level float64) float64 {
	switch {
	case level <= c.kneeLow:
		return 0
	case level < c.kneeTop:
		over := level - c.kneeLow
		return -c.slope * over * over / (2 * c.settings.KneeDB)
	default:
		return -c.slope * (level - c.settings.ThresholdDB)
	}
}

// Process returns the compressed sample. Samples are full scale at ±1; the
// result is clipped to that range.
func (c *Compressor) Process(sample float64) float64 {
	level := minimumLevelDB
	if magnitude := math.Abs(sample); magnitude > 0 {
		level = max(20*math.Log10(magnitude), minimumLevelDB)
	}
	target := c.staticReduction(level)
	if target > c.reduction {
		c.reduction = c.attack*c.reduction + (1-c.attack)*target
	} else {
		c.reduction = c.release*c.reduction + (1-c.release)*target
	}
	return min(max(sample*math.Pow(10, (c.makeupDB-c.reduction)/20), -1), 1)
}
