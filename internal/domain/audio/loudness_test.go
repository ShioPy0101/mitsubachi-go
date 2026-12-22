package audio

import (
	"math"
	"testing"
)

// sine writes seconds of a sine of frequency at amplitude (of full scale).
func sine(m *LoudnessMeter, frequency, amplitude, seconds float64) {
	samples := make([]int16, int(seconds*LoudnessSampleRate))
	for i := range samples {
		samples[i] = int16(math.Round(amplitude * 32767 * math.Sin(2*math.Pi*frequency*float64(i)/LoudnessSampleRate)))
	}
	m.Write(samples)
}

func TestLoudnessOfASineMatchesBS1770(t *testing.T) {
	// BS.1770: a 997 Hz sine at full scale in one channel reads -3.01 LUFS.
	for _, c := range []struct{ amplitude, lufs, peak float64 }{
		{1, -3.01, 0}, {0.1, -23.01, -20}, {0.01, -43.01, -40},
	} {
		m := NewLoudnessMeter()
		sine(m, 997, c.amplitude, 10)
		got := m.Loudness()
		if !got.Measured || math.Abs(got.IntegratedLUFS-c.lufs) > 0.1 || math.Abs(got.PeakDBFS-c.peak) > 0.01 {
			t.Fatalf("amplitude %g: %+v, want %g LUFS and %g dBFS", c.amplitude, got, c.lufs, c.peak)
		}
	}
}

func TestLoudnessGatesOutSilenceAndQuietPauses(t *testing.T) {
	m := NewLoudnessMeter()
	sine(m, 997, 0.1, 5)
	m.Write(make([]int16, 30*LoudnessSampleRate))
	sine(m, 997, 0.0001, 5) // -80 dBFS: under the absolute gate
	sine(m, 997, 0.1, 5)
	if got := m.Loudness(); math.Abs(got.IntegratedLUFS+23.01) > 0.2 {
		t.Fatalf("pauses counted in the loudness: %+v", got)
	}
}

func TestLoudnessOfSilenceOrTooShortAudioIsNotMeasured(t *testing.T) {
	m := NewLoudnessMeter()
	m.Write(make([]int16, 10*LoudnessSampleRate))
	if got := m.Loudness(); got.Measured || NormalizationGain(got) != 0 {
		t.Fatalf("silence measured: %+v", got)
	}
	m = NewLoudnessMeter()
	sine(m, 997, 0.5, 0.3) // shorter than one 400 ms block
	if got := m.Loudness(); got.Measured {
		t.Fatalf("too short audio measured: %+v", got)
	}
}

func TestPeakIgnoresAFewClicks(t *testing.T) {
	m := NewLoudnessMeter()
	sine(m, 997, 0.01, 60)
	// Two clicks of 2 ms at full scale in a minute: 64 of 976000 samples.
	clicks := make([]int16, 32)
	for i := range clicks {
		clicks[i] = 32767
	}
	m.Write(clicks)
	sine(m, 997, 0.01, 1)
	m.Write(clicks)
	got := m.Loudness()
	if math.Abs(got.PeakDBFS+40) > 0.5 {
		t.Fatalf("clicks set the peak: %+v", got)
	}
	if gain := NormalizationGain(got); gain != 20 {
		t.Fatalf("a quiet recording with clicks was not raised: %v", gain)
	}
}

func TestNormalizationGain(t *testing.T) {
	for _, c := range []struct {
		name string
		in   Loudness
		want float64
	}{
		{"quiet speech is raised to the target", Loudness{true, -32.04, -12}, 11.0},
		{"the boost stops at the ceiling", Loudness{true, -35, -6}, 5},
		{"a boost is bounded", Loudness{true, -60, -50}, 20},
		{"loud speech is lowered, whatever its peaks", Loudness{true, -11.8, 2.4}, -8.2},
		{"a cut is bounded", Loudness{true, 0, 0}, -20},
		{"peaks over the ceiling never lower a quiet recording", Loudness{true, -34.9, 0}, 0},
		{"no loudness, no gain", Loudness{}, 0},
	} {
		if got := NormalizationGain(c.in); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	if ValidGain(20.1) || ValidGain(-20.1) || ValidGain(math.NaN()) || !ValidGain(-3.5) {
		t.Fatal("gain bounds")
	}
}
