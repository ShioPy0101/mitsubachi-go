package transcriptionbatch

import (
	"context"
	"math"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// The Gateway (including its mock hints and capture metadata) sees the sent
// timeline. Results are restored before the existing distribution logic sees
// them, so each part still has its original source-time duration.
func (w Worker) transcribeAtSpeed(ctx context.Context, data []byte, parts []Part, activity []Activity, speed audio.PlaybackSpeed) (Transcript, error) {
	if speed.Value() == 1 {
		return w.Gateway.TranscribeBatch(ctx, data, parts, activity)
	}
	sentParts := append([]Part(nil), parts...)
	sentActivity := append([]Activity(nil), activity...)
	for i, part := range parts {
		start, end := speed.SentMS(part.StartMS), speed.SentMS(part.EndMS)
		sentParts[i].StartMS, sentParts[i].EndMS = start, end
		sentActivity[i].FirstMS = speed.SentMS(part.StartMS+activity[i].FirstMS) - start
		sentActivity[i].LastMS = speed.SentMS(part.StartMS+activity[i].LastMS) - start
	}
	result, err := w.Gateway.TranscribeBatch(ctx, data, sentParts, sentActivity)
	for i := range result.Words {
		result.Words[i].StartMS = restoreTime(parts, sentParts, speed, result.Words[i].StartMS)
		result.Words[i].EndMS = restoreTime(parts, sentParts, speed, result.Words[i].EndMS)
	}
	return result, err
}

// Clamp each restored time to its original span. Rounding a scaled boundary
// to a millisecond must not move a word into a neighbouring source or gap.
func restoreTime(parts, sent []Part, speed audio.PlaybackSpeed, at int64) int64 {
	original := speed.OriginalMS(at)
	var previous int64
	for i, part := range sent {
		if at < part.StartMS {
			return min(max(original, previous), parts[i].StartMS)
		}
		if at == part.StartMS {
			return parts[i].StartMS
		}
		if at < part.EndMS {
			return min(max(original, parts[i].StartMS), parts[i].EndMS)
		}
		if at == part.EndMS {
			return parts[i].EndMS
		}
		previous = parts[i].EndMS
	}
	return previous
}

// Ruby repacks on the original timeline. Convert the provider's maximum
// sent duration back to a conservative original-time bound.
func (job Job) gatewayFailure(err error) Failure {
	failure := gatewayFailure(err, job.Attempt)
	if failure.MaximumAudioMS > 0 {
		failure.MaximumAudioMS = int64(math.Floor(float64(failure.MaximumAudioMS) * job.AudioSpeed.Value()))
	}
	return failure
}
