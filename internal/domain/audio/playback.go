package audio

import "math"

// PlaybackSpeed is a pitch-preserving tempo multiplier. Zero is the omitted
// value from an older Ruby API and means the original speed.
type PlaybackSpeed float64

func (speed PlaybackSpeed) Value() float64 {
	if speed == 0 {
		return 1
	}
	return float64(speed)
}

func (speed PlaybackSpeed) Valid() bool {
	return speed.Value() >= 1 && speed.Value() <= 2
}

func (speed PlaybackSpeed) SentMS(original int64) int64 {
	rate := int64(math.Round(speed.Value() * 100))
	if float64(rate)/100 != speed.Value() {
		return int64(math.Round(float64(original) / speed.Value()))
	}
	return ScaleMS(original, 100, rate)
}

func (speed PlaybackSpeed) OriginalMS(sent int64) int64 {
	rate := int64(math.Round(speed.Value() * 100))
	if float64(rate)/100 != speed.Value() {
		return int64(math.Round(float64(sent) * speed.Value()))
	}
	return ScaleMS(sent, rate, 100)
}

// ScaleMS maps a nonnegative offset using an integer ratio. Audio durations
// are bounded to hours, so their products fit in int64. Round once, at the
// wire boundary, rather than accumulating per-piece rounding errors.
func ScaleMS(value, numerator, denominator int64) int64 {
	return (value*numerator + denominator/2) / denominator
}

// PlaybackMetrics records the logical audio timeline before and after tempo
// processing, including any request padding but excluding MP3 encoder padding.
type PlaybackMetrics struct {
	AudioSpeed    float64 `json:"audio_speed,omitempty"`
	SpeedInputMS  int64   `json:"speed_input_ms,omitempty"`
	SpeedOutputMS int64   `json:"speed_output_ms,omitempty"`
}

func (metrics *PlaybackMetrics) Add(speed PlaybackSpeed, before, after int64) {
	metrics.AudioSpeed = speed.Value()
	metrics.SpeedInputMS += before
	metrics.SpeedOutputMS += after
}
