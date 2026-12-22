package audio

import (
	"math"
	"slices"
)

// Volume normalization brings a whole recording to one loudness with one
// gain, before speech detection, so that every later stage (speech detection,
// the materials, transcription) hears the same audio. The gain is a single
// number per recording: it changes no sample's time and keeps the balance
// between speech and background noise, which a gain that follows the sound
// (a compressor, or FFmpeg's dynamic loudnorm) would raise in every pause.
//
// The browser measures a recording it detects speech in the same way
// (src/aiMaterials/loudness.ts in mitsubachi-front), on the same 16 kHz mono
// audio, so both give the same gain for the same recording.
const (
	// LoudnessSampleRate is the rate the loudness is measured at: the rate
	// speech detection and recognition read.
	LoudnessSampleRate = 16000
	// TargetLUFS is the integrated loudness a recording is brought to.
	TargetLUFS = -20.0
	// MaximumBoostDB bounds how much a quiet recording is raised, and so how
	// much its background noise is raised with it.
	MaximumBoostDB = 20.0
	// MaximumCutDB bounds how much a loud recording is lowered.
	MaximumCutDB = 20.0
	// PeakCeilingDBFS is where the loudest samples may be raised to.
	PeakCeilingDBFS = -1.0
	// PeakShare (0.01%) is the share of samples that may lie above the ceiling: a
	// click or a knock is a few milliseconds, and it should not keep a quiet
	// recording quiet.
	PeakShare = 1e-4
	// FloorCeilingDBFS is where the recording's background may be raised
	// to: its noise floor (FloorShare of the 100 ms steps are quieter) stays
	// at or under it, so that speech detection still hears the pauses of a
	// quiet but noisy recording as pauses.
	FloorCeilingDBFS = -50.0
	FloorShare       = 0.1
	// digitalSilenceDBFS is under any recorded background: steps quieter
	// than it (digital silence, fades) are not the noise floor.
	digitalSilenceDBFS = -90.0
)

// Loudness is a recording's integrated loudness (ITU-R BS.1770-4, gated),
// the level PeakShare of its samples lie above and its noise floor (the RMS
// level FloorShare of its 100 ms steps lie under; -inf when every step is
// digital silence). Measured is false when the recording is too short or too
// quiet to have a loudness.
type Loudness struct {
	Measured       bool
	IntegratedLUFS float64
	PeakDBFS       float64
	FloorDBFS      float64
}

// NormalizationGain is the gain, in dB rounded to 0.1, that brings the
// recording to TargetLUFS within the bounds. A boost stops where the loudest
// samples reach their ceiling or the noise floor reaches its own; a cut is
// never limited.
func NormalizationGain(l Loudness) float64 {
	if !l.Measured || math.IsNaN(l.IntegratedLUFS) || math.IsInf(l.IntegratedLUFS, 0) {
		return 0
	}
	gain := min(max(TargetLUFS-l.IntegratedLUFS, -MaximumCutDB), MaximumBoostDB)
	if gain > 0 {
		gain = min(gain, max(PeakCeilingDBFS-l.PeakDBFS, 0), max(FloorCeilingDBFS-l.FloorDBFS, 0))
	}
	return math.Round(gain*10) / 10
}

// ValidGain reports whether a gain is one NormalizationGain can give.
func ValidGain(gain float64) bool {
	return !math.IsNaN(gain) && gain >= -MaximumCutDB && gain <= MaximumBoostDB
}

// biquad is one second-order section in direct form I.
type biquad struct {
	b0, b1, b2, a1, a2 float64
	x1, x2, y1, y2     float64
}

func (f *biquad) step(x float64) float64 {
	y := f.b0*x + f.b1*f.x1 + f.b2*f.x2 - f.a1*f.y1 - f.a2*f.y2
	f.x2, f.x1, f.y2, f.y1 = f.x1, x, f.y1, y
	return y
}

// kWeighting is BS.1770's two-stage filter for rate, from its analog
// prototypes (as libebur128 derives it), so it holds at 16 kHz too.
func kWeighting(rate float64) (biquad, biquad) {
	const shelfF0, shelfGainDB, shelfQ = 1681.974450955533, 3.999843853973347, 0.7071752369554196
	k := math.Tan(math.Pi * shelfF0 / rate)
	vh := math.Pow(10, shelfGainDB/20)
	vb := math.Pow(vh, 0.4996667741545416)
	a0 := 1 + k/shelfQ + k*k
	shelf := biquad{b0: (vh + vb*k/shelfQ + k*k) / a0, b1: 2 * (k*k - vh) / a0, b2: (vh - vb*k/shelfQ + k*k) / a0,
		a1: 2 * (k*k - 1) / a0, a2: (1 - k/shelfQ + k*k) / a0}
	const highF0, highQ = 38.13547087602444, 0.5003270373238773
	k = math.Tan(math.Pi * highF0 / rate)
	a0 = 1 + k/highQ + k*k
	high := biquad{b0: 1, b1: -2, b2: 1, a1: 2 * (k*k - 1) / a0, a2: (1 - k/highQ + k*k) / a0}
	return shelf, high
}

const (
	loudnessStep    = LoudnessSampleRate / 10 // 100 ms: blocks overlap by 75%
	loudnessBlock   = 4                       // steps in a 400 ms block
	absoluteGate    = -70.0
	relativeGateLU  = -10.0
	fullScaleSample = 32768
)

// LoudnessMeter measures Loudness from 16 kHz mono samples written in order.
// It keeps the energy of each 100 ms and a histogram of sample amplitudes, so
// memory grows with the length only by a few bytes per 100 ms.
type LoudnessMeter struct {
	shelf, high biquad
	sum, raw    float64
	count       int
	steps       []float64
	// rawSteps is each step's mean square before the K weighting.
	rawSteps   []float64
	amplitudes []uint64
	samples    uint64
}

func NewLoudnessMeter() *LoudnessMeter {
	shelf, high := kWeighting(LoudnessSampleRate)
	return &LoudnessMeter{shelf: shelf, high: high, amplitudes: make([]uint64, fullScaleSample+1)}
}

// Write adds 16-bit samples.
func (m *LoudnessMeter) Write(samples []int16) {
	for _, sample := range samples {
		amplitude := int(sample)
		if amplitude < 0 {
			amplitude = -amplitude
		}
		m.amplitudes[amplitude]++
		m.samples++
		x := float64(sample) / fullScaleSample
		y := m.high.step(m.shelf.step(x))
		m.sum += y * y
		m.raw += x * x
		if m.count++; m.count == loudnessStep {
			m.steps = append(m.steps, m.sum/loudnessStep)
			m.rawSteps = append(m.rawSteps, m.raw/loudnessStep)
			m.sum, m.raw, m.count = 0, 0, 0
		}
	}
}

func blockLoudness(power float64) float64 {
	return -0.691 + 10*math.Log10(power)
}

// Loudness is what was written so far. Samples after the last whole 100 ms
// count for the peak only.
func (m *LoudnessMeter) Loudness() Loudness {
	var blocks []float64
	for i := 0; i+loudnessBlock <= len(m.steps); i++ {
		var power float64
		for _, step := range m.steps[i : i+loudnessBlock] {
			power += step
		}
		blocks = append(blocks, power/loudnessBlock)
	}
	gated := func(threshold float64) (float64, int) {
		var sum float64
		var n int
		for _, power := range blocks {
			if power > 0 && blockLoudness(power) > threshold {
				sum += power
				n++
			}
		}
		return sum, n
	}
	sum, n := gated(absoluteGate)
	if n == 0 {
		return Loudness{}
	}
	sum, n = gated(max(blockLoudness(sum/float64(n))+relativeGateLU, absoluteGate))
	if n == 0 {
		return Loudness{}
	}
	// The smallest amplitude with at most PeakShare of the samples above it.
	allowed := uint64(PeakShare * float64(m.samples))
	var above uint64
	peak := 0
	for amplitude := fullScaleSample; amplitude > 0; amplitude-- {
		if above+m.amplitudes[amplitude] > allowed {
			peak = amplitude
			break
		}
		above += m.amplitudes[amplitude]
	}
	if peak == 0 {
		return Loudness{}
	}
	return Loudness{Measured: true, IntegratedLUFS: blockLoudness(sum / float64(n)),
		PeakDBFS: 20 * math.Log10(float64(peak)/fullScaleSample), FloorDBFS: m.floor()}
}

// floor is the RMS level FloorShare of the recorded steps lie under.
func (m *LoudnessMeter) floor() float64 {
	levels := make([]float64, 0, len(m.rawSteps))
	for _, power := range m.rawSteps {
		if level := 10 * math.Log10(power); power > 0 && level > digitalSilenceDBFS {
			levels = append(levels, level)
		}
	}
	if len(levels) == 0 {
		return math.Inf(-1)
	}
	slices.Sort(levels)
	return levels[int(FloorShare*float64(len(levels)-1))]
}
