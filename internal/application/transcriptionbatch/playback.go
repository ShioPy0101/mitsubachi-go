package transcriptionbatch

import (
	"context"
	"math"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// The Gateway sees the timeline actually rendered by FFmpeg. Restore results
// through the material boundaries before distributing words to sources.
func (w Worker) transcribeRendered(ctx context.Context, original []Part, rendered RenderedBatch) (Transcript, error) {
	sentActivity := append([]Activity(nil), rendered.Activity...)
	for i, part := range original {
		sent := rendered.Parts[i]
		sentActivity[i].FirstMS = mapTime(rendered.Activity[i].FirstMS, 0, part.EndMS-part.StartMS, 0, sent.EndMS-sent.StartMS)
		sentActivity[i].LastMS = mapTime(rendered.Activity[i].LastMS, 0, part.EndMS-part.StartMS, 0, sent.EndMS-sent.StartMS)
	}
	result, err := w.Gateway.TranscribeBatch(ctx, rendered.Audio, rendered.Parts, sentActivity)
	for i := range result.Words {
		result.Words[i].StartMS = rendered.RestoreTime(original, result.Words[i].StartMS)
		result.Words[i].EndMS = rendered.RestoreTime(original, result.Words[i].EndMS)
	}
	return result, err
}

// mapTime uses the actual rendered boundaries, rather than a global speed
// multiplier. Every material boundary and the padding between them stays fixed.
func mapTime(at, from, to, start, end int64) int64 {
	if to <= from {
		return start
	}
	return start + audio.ScaleMS(min(max(at, from), to)-from, end-start, to-from)
}

// RestoreTime maps one timestamp from the measured request timeline to the original batch.
func (b RenderedBatch) RestoreTime(parts []Part, at int64) int64 {
	sent := b.Parts
	var previous, previousSent int64
	for i, part := range sent {
		if at < part.StartMS {
			return mapTime(at, previousSent, part.StartMS, previous, parts[i].StartMS)
		}
		if at <= part.EndMS {
			return mapTime(at, part.StartMS, part.EndMS, parts[i].StartMS, parts[i].EndMS)
		}
		previous, previousSent = parts[i].EndMS, part.EndMS
	}
	// Do not collapse padding or out-of-range words onto the last source.
	return previous + max(at-previousSent, 0)
}

// Estimate the request before rendering; artificial padding is not speech
// and remains the same duration at every playback speed.
func estimatedSentMS(parts []Part, speed audio.PlaybackSpeed) int64 {
	var total, previous, speech int64
	for _, part := range parts {
		if part.StartMS > previous {
			total += speed.SentMS(speech) + part.StartMS - previous
			speech = 0
		}
		speech += part.EndMS - part.StartMS
		previous = part.EndMS
	}
	return total + speed.SentMS(speech)
}

// Ruby repacks on the original timeline. Convert the provider's maximum
// sent duration back to a conservative original-time bound.
func (job Job) gatewayFailure(err error, measuredMS int64) Failure {
	failure := gatewayFailure(err, job.Attempt)
	if failure.MaximumAudioMS > 0 {
		maximum := failure.MaximumAudioMS
		rate := int64(math.Round(job.AudioSpeed.Value() * 100))
		failure.MaximumAudioMS = maximum * rate / 100
		if float64(rate)/100 != job.AudioSpeed.Value() {
			failure.MaximumAudioMS = int64(math.Floor(float64(maximum) * job.AudioSpeed.Value()))
		}
		if measuredMS > 0 {
			failure.MaximumAudioMS = min(failure.MaximumAudioMS, maximum*job.DurationMS/measuredMS)
		}
	}
	return failure
}

// A real MP3 has frame padding beyond its decoded samples. Use the same
// one-second allowance as Ruby's batch planner when a measured request is
// too long, including any tail kept by the tempo filter.
func (job Job) renderedTooLong(sentMS int64) Failure {
	return Failure{Reason: "gateway_batch_above_quota", Class: audioanalysis.ClassInternal,
		MaximumAudioMS: (MaximumMS - 1000) * job.DurationMS / sentMS}
}
