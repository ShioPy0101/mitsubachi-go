package audio

import (
	"math"
	"time"
)

// FeatureFrame is the step of the acoustic features: finer than any speech
// detection's frame, so that pauses between words can be found.
const FeatureFrame = 10 * time.Millisecond

// FeatureSampleRate is the rate the source is decoded at for the features.
const FeatureSampleRate = 16_000

const (
	frameSamples  = FeatureSampleRate / 100 // 10 ms
	windowSamples = 400                     // 25 ms
	fftSize       = 512
	melBands      = 24
	silentDB      = -100
)

// Features describe a source per FeatureFrame: Level is the frame's energy
// in dBFS; Flux, when computed, is how much the frame's log-Mel spectrum
// changed from the previous frame's (the mean over the bands, in dB). A low
// flux is a stretch where the sound stays the same (the middle of a vowel or
// a hum); consonants and transitions between sounds have a high one.
type Features struct {
	Level []float32
	Flux  []float32
}

// FeatureExtractor computes Features from 16 kHz mono PCM as it streams in,
// keeping only the last spectral window: memory grows with the number of
// frames (8 bytes each), not with the audio.
type FeatureExtractor struct {
	spectral bool
	features Features
	frame    []float64
	window   []float64 // last windowSamples samples, oldest first
	previous []float64
	current  []float64
	spectrum []complex128
	filters  melFilters
	hann     []float64
}

// NewFeatureExtractor makes an extractor; spectral adds Flux, which costs one
// 512-point FFT per frame.
func NewFeatureExtractor(spectral bool) *FeatureExtractor {
	e := &FeatureExtractor{spectral: spectral, frame: make([]float64, 0, frameSamples)}
	if spectral {
		e.window = make([]float64, windowSamples)
		e.previous = make([]float64, melBands)
		e.current = make([]float64, melBands)
		e.spectrum = make([]complex128, fftSize)
		e.filters = newMelFilters()
		e.hann = make([]float64, windowSamples)
		for i := range e.hann {
			e.hann[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(windowSamples-1))
		}
	}
	return e
}

// Write takes the next samples.
func (e *FeatureExtractor) Write(samples []int16) {
	for _, sample := range samples {
		e.frame = append(e.frame, float64(sample)/32768)
		if len(e.frame) == frameSamples {
			e.addFrame()
			e.frame = e.frame[:0]
		}
	}
}

// Features returns what was computed. A last partial frame is left out.
func (e *FeatureExtractor) Features() Features { return e.features }

func (e *FeatureExtractor) addFrame() {
	var energy float64
	for _, value := range e.frame {
		energy += value * value
	}
	e.features.Level = append(e.features.Level, float32(decibels(energy/frameSamples)))
	if !e.spectral {
		return
	}
	// The window ends with this frame.
	copy(e.window, e.window[frameSamples:])
	copy(e.window[windowSamples-frameSamples:], e.frame)
	for i := range e.spectrum {
		e.spectrum[i] = 0
	}
	for i, value := range e.window {
		e.spectrum[i] = complex(value*e.hann[i], 0)
	}
	fft(e.spectrum)
	e.filters.apply(e.spectrum, e.current)
	flux := 0.0
	if len(e.features.Flux) > 0 {
		for band := range e.current {
			flux += math.Abs(e.current[band] - e.previous[band])
		}
		flux /= melBands
	}
	e.features.Flux = append(e.features.Flux, float32(flux))
	e.previous, e.current = e.current, e.previous
}

func decibels(power float64) float64 {
	if power <= 0 {
		return silentDB
	}
	return max(10*math.Log10(power), silentDB)
}

// melFilters are triangular filters, equally spaced on the Mel scale from
// 100 Hz to 7 kHz, over the FFT bins.
type melFilters struct{ edges [melBands + 2]int }

func newMelFilters() melFilters {
	var filters melFilters
	toMel := func(hz float64) float64 { return 2595 * math.Log10(1+hz/700) }
	low, high := toMel(100), toMel(7000)
	for i := range filters.edges {
		mel := low + (high-low)*float64(i)/float64(melBands+1)
		hz := 700 * (math.Pow(10, mel/2595) - 1)
		filters.edges[i] = int(hz / FeatureSampleRate * fftSize)
	}
	return filters
}

func (f melFilters) apply(spectrum []complex128, bands []float64) {
	for band := range bands {
		low, center, high := f.edges[band], f.edges[band+1], f.edges[band+2]
		var sum float64
		for bin := low; bin < high; bin++ {
			power := real(spectrum[bin])*real(spectrum[bin]) + imag(spectrum[bin])*imag(spectrum[bin])
			weight := 1.0
			if bin < center {
				weight = float64(bin-low+1) / float64(center-low+1)
			} else if high > center {
				weight = float64(high-bin) / float64(high-center)
			}
			sum += power * weight
		}
		bands[band] = decibels(sum)
	}
}

// fft is an in-place radix-2 FFT; len(a) is a power of two.
func fft(a []complex128) {
	n := len(a)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	for size := 2; size <= n; size <<= 1 {
		angle := -2 * math.Pi / float64(size)
		step := complex(math.Cos(angle), math.Sin(angle))
		for start := 0; start < n; start += size {
			twiddle := complex(1, 0)
			for k := 0; k < size/2; k++ {
				even, odd := a[start+k], a[start+k+size/2]*twiddle
				a[start+k], a[start+k+size/2] = even+odd, even-odd
				twiddle *= step
			}
		}
	}
}
