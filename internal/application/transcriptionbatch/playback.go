package transcriptionbatch

import (
	"context"
	"math"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// transcribeRendered sends the audio as rendered. The Gateway and the
// provider only see the sent timeline; the pieces come back with the times
// as the provider gave them, and are restored to the sources by place.
func (w Worker) transcribeRendered(ctx context.Context, original []Part, rendered RenderedBatch) (Transcript, error) {
	sentActivity := append([]Activity(nil), rendered.Activity...)
	for i, part := range original {
		sent := rendered.Parts[i]
		sentActivity[i].FirstMS = mapTime(rendered.Activity[i].FirstMS, 0, part.EndMS-part.StartMS, 0, sent.EndMS-sent.StartMS)
		sentActivity[i].LastMS = mapTime(rendered.Activity[i].LastMS, 0, part.EndMS-part.StartMS, 0, sent.EndMS-sent.StartMS)
	}
	return w.Gateway.TranscribeBatch(ctx, rendered.Audio, rendered.Parts, sentActivity)
}

// mapTime maps a time within one part between two timelines of it.
func mapTime(at, from, to, start, end int64) int64 {
	if to <= from {
		return start
	}
	return start + audio.ScaleMS(min(max(at, from), to)-from, end-start, to-from)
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

// A request too large for the provider is planned again here, on the
// original timeline: the provider's maximum sent duration is converted back
// to a conservative original-time bound, and the batch's ranges are packed
// into batches of that size for Ruby to store in its place.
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
		failure.Replacement = job.replan(failure.MaximumAudioMS)
	}
	return failure
}

// replan packs the batch's ranges into batches of at most maximumMS, or
// gives nothing when that would not make it smaller (the batch then fails).
func (job Job) replan(maximumMS int64) []audio.RecognitionBatch {
	if maximumMS < 1000 || maximumMS >= job.DurationMS {
		return nil
	}
	return audio.PlanRecognitionBatches(audio.SourceRanges(job.Parts), maximumMS, job.MaximumPauseMS)
}

// A real MP3 has frame padding beyond its decoded samples. Use the same
// one-second allowance as Ruby's batch planner when a measured request is
// too long, including any tail kept by the tempo filter.
func (job Job) renderedTooLong(sentMS int64) Failure {
	maximum := (MaximumMS - 1000) * job.DurationMS / sentMS
	return Failure{Reason: "gateway_batch_above_quota", Class: audioanalysis.ClassInternal,
		MaximumAudioMS: maximum, Replacement: job.replan(maximum)}
}
