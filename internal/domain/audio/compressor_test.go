package audio

import (
	"math"
	"testing"
)

func levelOf(value float64) float64 { return 20 * math.Log10(math.Abs(value)) }

// steady runs a constant magnitude (a square wave) for a second and returns
// the output level in dBFS.
func steady(level float64) float64 {
	c := NewCompressor(RecognitionDynamics, 16000)
	amplitude := math.Pow(10, level/20)
	var out float64
	for i := range 16000 {
		sample := amplitude
		if i%2 == 1 {
			sample = -amplitude
		}
		out = c.Process(sample)
	}
	return levelOf(out)
}

// The same inputs and expectations as the browser's recognitionCompressor.test.ts.
func TestStaticCurve(t *testing.T) {
	for _, c := range []struct{ in, want float64 }{
		{-80, -68},    // under the knee: the makeup gain alone
		{-50, -38},    // still under it
		{-30, -18.94}, // the threshold, in the middle of the knee: 0.94 dB off
		{-10, -13},    // over it: 4:1
		{0, -10.5},    // full scale
	} {
		if got := steady(c.in); math.Abs(got-c.want) > 0.01 {
			t.Errorf("%v dBFS: %.3f, want %v", c.in, got, c.want)
		}
	}
}

func TestEachSampleIsScaledInPlaceWithoutDelay(t *testing.T) {
	c := NewCompressor(RecognitionDynamics, 16000)
	for i := range 100 {
		in := 0.0
		if i == 50 {
			in = -0.001
		}
		out := c.Process(in)
		if (i == 50) != (out != 0) || (i == 50 && out >= 0) {
			t.Fatalf("sample %d: %v -> %v", i, in, out)
		}
	}
}

func TestAttackAndRelease(t *testing.T) {
	c := NewCompressor(RecognitionDynamics, 16000)
	loud := math.Pow(10, -10.0/20)
	// A step to -10 dBFS (15 dB to take off): 63% of it after the 5 ms attack.
	for range 80 {
		c.Process(loud)
	}
	if got := c.reduction; math.Abs(got-15*(1-math.Exp(-1))) > 0.05 {
		t.Fatalf("after the attack %.3f dB off", got)
	}
	for range 16000 {
		c.Process(loud)
	}
	// Then silence: 37% of it left after the 150 ms release.
	for range 2400 {
		c.Process(0)
	}
	if got := c.reduction; math.Abs(got-15*math.Exp(-1)) > 0.05 {
		t.Fatalf("after the release %.3f dB off", got)
	}
}

func TestAnOnsetIsClippedToFullScale(t *testing.T) {
	c := NewCompressor(RecognitionDynamics, 16000)
	if got := c.Process(0.9); got != 1 {
		t.Fatalf("onset %v", got)
	}
	if got := c.Process(-0.9); got != -1 {
		t.Fatalf("onset %v", got)
	}
}
