package audio

import (
	"math"
	"testing"
)

func run(samples []float64) []float64 {
	c := NewUpwardCompressor(RecognitionUpward, 16000)
	out := make([]float64, len(samples))
	for i, sample := range samples {
		out[i] = c.Process(sample)
	}
	return out
}

// square is a constant magnitude at level dBFS, alternating in sign.
func square(level float64, n int) []float64 {
	amplitude := math.Pow(10, level/20)
	samples := make([]float64, n)
	for i := range samples {
		samples[i] = amplitude
		if i%2 == 1 {
			samples[i] = -amplitude
		}
	}
	return samples
}

func levelOf(value float64) float64 { return 20 * math.Log10(math.Abs(value)) }

// The same inputs and expectations as the browser's recognitionAudio.test.ts.
func TestUpwardCurveHalvesTheLevelAndNeverLowers(t *testing.T) {
	for _, c := range []struct{ in, want float64 }{
		{-100, -55}, // under the floor: the gain stops at 45 dB
		{-80, -40},
		{-60, -30},
		{-20, -10},
		{0, 0}, // full scale is left as it is
	} {
		out := run(square(c.in, 16000))
		if got := levelOf(out[len(out)-1]); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%v dBFS: %.6f, want %v", c.in, got, c.want)
		}
	}
}

func TestUpwardAttackAndRelease(t *testing.T) {
	// A step to 0.1 after silence: the level rises with it at once, so the onset is raised no more than the sound.
	onset := make([]float64, 180)
	for i := 100; i < 180; i++ {
		onset[i] = 0.1
	}
	step := run(onset)
	if got := step[len(step)-1]; math.Abs(got-0.31622776601683794) > 1e-12 {
		t.Fatalf("after the attack %v", got)
	}
	// Then silence for 150 ms: the level falls over the release, so the gain rises again.
	samples := append(append(make([]float64, 0, 18400), make([]float64, 16000)...), make([]float64, 2399)...)
	for i := range 16000 {
		samples[i] = 0.1
	}
	release := run(append(samples, 0.001))
	if got := release[len(release)-1]; math.Abs(got-0.005213684922861578) > 1e-12 {
		t.Fatalf("after the release %v", got)
	}
}

func TestUpwardScalesEachSampleInPlace(t *testing.T) {
	out := run([]float64{0, 0, -0.001, 0, 0.5})
	if out[0] != 0 || out[1] != 0 || math.Abs(out[2]+0.03162277660168379) > 1e-15 || out[3] != 0 || out[4] < 0.5 {
		t.Fatalf("%v", out)
	}
}

func TestPeakGain(t *testing.T) {
	for _, c := range []struct{ peak, want float64 }{
		{0, 1},
		{0.01, math.Pow(10, -1.0/20) / 0.01},
		{1, math.Pow(10, -1.0/20)}, // a peak over the target is lowered to it
		{1e-7, 1000},               // at most 60 dB
	} {
		if got := PeakGain(c.peak, RecognitionPeakDB, RecognitionPeakMaximumDB); math.Abs(got-c.want) > 1e-9*c.want {
			t.Errorf("peak %v: %v, want %v", c.peak, got, c.want)
		}
	}
}
