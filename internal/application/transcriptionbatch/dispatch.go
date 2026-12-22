package transcriptionbatch

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

// GroupPaddingMS separates batches in one request. It matches the silence
// Ruby places between segments, so the timeline rules stay the same.
const GroupPaddingMS = 250

// runDispatch sends every batch of a dispatch in one provider request when it
// can, and saves every outcome in one call. Only the request is shared:
// permission, retry decisions and stored results stay per batch.
//
// A failure that belongs to one batch (its sources no longer decode, or the
// request is larger than the quota admits) does not fail the others: the
// group is broken up and each batch runs alone. A failure that would recur
// for any request of the group (quota wait, transient outage) is applied to
// every batch, so they come back at the same time and can be grouped again.
//
// It returns when a provider quota recovers, if a quota wait was reported.
func (w Worker) runDispatch(ctx context.Context, dispatch Dispatch) (time.Time, error) {
	r := &reports{started: time.Now()}
	outcome := w.send(ctx, dispatch, r)
	err := w.save(ctx, r)
	if len(dispatch.Batches) > 1 {
		slog.Info("audio dispatch finished", "dispatch_id", dispatch.ID, "organization_id", dispatch.Batches[0].OrganizationID,
			"batch_count", len(dispatch.Batches), "audio_ms", groupDuration(dispatch.Batches), "provider", "gemini_transcribe",
			"outcome", outcome, "elapsed_ms", time.Since(r.started).Milliseconds())
	}
	return r.quotaUntil, err
}

// Dispatch sends one dispatch and saves its outcomes, as a Scheduler worker
// does; it returns when a provider quota recovers, if one was reported.
func (w Worker) Dispatch(ctx context.Context, dispatch Dispatch) (time.Time, error) {
	return w.runDispatch(ctx, dispatch)
}

func (w Worker) send(ctx context.Context, dispatch Dispatch, r *reports) string {
	jobs := make([]Job, 0, len(dispatch.Batches))
	for _, job := range dispatch.Batches {
		if err := validateJob(job); err != nil {
			r.add(job, Result{}, Failure{Reason: "invalid_batch"}, err)
			continue
		}
		jobs = append(jobs, job)
	}
	switch len(jobs) {
	case 0:
		return "invalid"
	case 1:
		w.runAlone(ctx, jobs[0], r)
		return "alone"
	}

	work, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	alone := func(reason string, group []Job) string {
		for _, job := range group {
			w.runAlone(ctx, job, r)
		}
		return "split:" + reason
	}
	failAll := func(group []Job, failure func(Job) Failure, cause error) string {
		for _, job := range group {
			fail := failure(job)
			fail.DispatchID, fail.DispatchSize = dispatch.ID, len(group)
			r.add(job, Result{}, fail, cause)
		}
		return "failed:" + failure(group[0]).Reason
	}

	for _, job := range jobs[1:] {
		if job.AudioSpeed.Value() != jobs[0].AudioSpeed.Value() {
			return alone("different_audio_speed", jobs)
		}
	}
	if groupDuration(jobs) >= MaximumMS {
		return alone("too_long", jobs)
	}
	if checker, ok := w.Gateway.(QuotaChecker); ok {
		parts, _ := combine(jobs)
		if err := checker.CheckBatchQuota(work, estimatedSentMS(parts, jobs[0].AudioSpeed)); err != nil {
			if splitOnRejection(err) {
				return alone("above_quota", jobs)
			}
			return failAll(jobs, func(job Job) Failure { return job.gatewayFailure(err, 0) }, err)
		}
	}
	// Permit before rendering: audio of a batch whose job was withdrawn or
	// whose owner lost access must never reach the shared request.
	jobs = w.permit(work, jobs, r)
	switch len(jobs) {
	case 0:
		return "not_permitted"
	case 1:
		// Already permitted: send it alone without asking again.
		w.sendPermitted(ctx, dispatch, jobs, r)
		return "alone"
	}
	return w.sendPermitted(ctx, dispatch, jobs, r)
}

// sendPermitted renders, sends and distributes batches Ruby has permitted.
func (w Worker) sendPermitted(ctx context.Context, dispatch Dispatch, jobs []Job, r *reports) string {
	work, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	failAll := func(failure func(Job) Failure, cause error) string {
		for _, job := range jobs {
			fail := failure(job)
			fail.DispatchID, fail.DispatchSize = dispatch.ID, len(jobs)
			r.add(job, Result{}, fail, cause)
		}
		return "failed:" + failure(jobs[0]).Reason
	}
	parts, owners := combine(jobs)
	rendering := time.Now()
	rendered, err := w.Media.RenderTranscriptionBatch(work, parts, jobs[0].AudioSpeed)
	renderMS := time.Since(rendering).Milliseconds()
	if err != nil {
		if ctx.Err() != nil || work.Err() != nil || len(jobs) == 1 {
			retryable := ctx.Err() != nil || work.Err() != nil
			return failAll(func(job Job) Failure {
				return Failure{Reason: "prepare_failed", Retryable: retryable, RetryAt: backoff(job.Attempt)}
			}, err)
		}
		// Find the batch whose sources fail; the others still run.
		for _, job := range jobs {
			w.runAlone(ctx, job, r)
		}
		return "split:prepare_failed"
	}
	if rendered.DurationMS() > MaximumMS-1000 {
		if len(jobs) > 1 {
			for _, job := range jobs {
				w.runAlone(ctx, job, r)
			}
			return "split:rendered_too_long"
		}
		return failAll(func(job Job) Failure { return job.renderedTooLong(rendered.DurationMS()) }, errors.New("rendered recognition audio exceeds batch limit"))
	}
	var transcript Transcript
	sending := audible(rendered.Activity)
	if sending {
		transcribing := time.Now()
		transcript, err = w.transcribeRendered(work, parts, rendered)
		transcript.TranscribeMS = time.Since(transcribing).Milliseconds()
	}
	// The request's timing and size, on every batch it carried.
	measured := func(job Job) Metrics {
		metrics := Metrics{RenderMS: renderMS, TranscribeMS: transcript.TranscribeMS}
		if sending {
			var first, last int64
			for i, owner := range owners {
				if jobs[owner].ID != job.ID {
					continue
				}
				if last == 0 {
					first = rendered.Parts[i].StartMS
				}
				last = rendered.Parts[i].EndMS
			}
			sentMS := last - first
			metrics.sent(err, sentMS, rendered.DurationMS())
			metrics.PlaybackMetrics.Add(job.AudioSpeed, job.DurationMS, sentMS)
		}
		return metrics
	}
	if err != nil {
		if splitOnRejection(err) && len(jobs) > 1 {
			for _, job := range jobs {
				w.runAlone(ctx, job, r)
			}
			return "split:above_quota"
		}
		return failAll(func(job Job) Failure {
			m := measured(job)
			fail := job.gatewayFailure(err, m.SpeedOutputMS)
			fail.RenderMS, fail.TranscribeMS, fail.SentAudioMS, fail.RequestAudioMS = m.RenderMS, m.TranscribeMS, m.SentAudioMS, m.RequestAudioMS
			fail.PlaybackMetrics = m.PlaybackMetrics
			return fail
		}, err)
	}
	placed := placement{words: make([][]Word, len(jobs)), ambiguous: make([]bool, len(jobs))}
	if sending {
		placed = place(transcript.Pieces, rendered.Parts, parts, len(jobs))
		// A recording with sound but no text in a shared answer may be
		// silent, or the provider's answer may not have reached it (it can
		// stop before the end of a long request). Sent alone, its answer
		// tells which, so it goes again like ambiguous text.
		if len(jobs) > 1 {
			for i := range jobs {
				if len(placed.words[i]) == 0 && audibleBatch(rendered.Activity, owners, i) {
					placed.ambiguous[i] = true
				}
			}
		}
	}
	// One provider request: its usage is counted once, on a batch that keeps
	// this answer, or on the first one if every batch is sent again.
	carrier := 0
	for i := range jobs {
		if !placed.ambiguous[i] {
			carrier = i
			break
		}
	}
	shared := Metrics{EstimatedInputTokens: transcript.EstimatedInputTokens, InputTokens: transcript.InputTokens,
		OutputTokens: transcript.OutputTokens, RequestCount: transcript.RequestCount}
	outcome := "completed"
	for i, job := range jobs {
		if placed.ambiguous[i] {
			continue
		}
		result := placed.result(i, transcript, rendered, parts)
		result.Quiet = !sending
		result.Metrics = measured(job)
		result.GatewayRequestID, result.Model = transcript.GatewayRequestID, transcript.Model
		if len(jobs) > 1 {
			result.DispatchID, result.DispatchSize = dispatch.ID, len(jobs)
		}
		if i == carrier {
			result.Metrics.addUsage(shared)
		}
		r.add(job, result, Failure{}, nil)
	}
	for i, job := range jobs {
		if !placed.ambiguous[i] {
			continue
		}
		// Text that may belong to either of two recordings is given to
		// neither, and a recording the shared answer left without text is not
		// taken as silent. Each batch is one recording, so sent alone its text
		// cannot be ambiguous and its answer is its own: it goes again at
		// once, keeping its attempt, and is never shared again (Exclusive), so
		// this happens at most once. What
		// the shared request answered for it is kept beside the new answer.
		outcome = "partial:sent_alone"
		job.Exclusive = true
		w.runAlone(ctx, job, r)
		r.amend(job.ID, func(metrics *Metrics, exclusive *bool, superseded **Superseded) {
			*exclusive = true
			*superseded = placed.superseded(i, transcript.GatewayRequestID)
			if i == carrier {
				metrics.addUsage(shared)
			}
		})
	}
	return outcome
}

// audibleBatch reports whether any part of batch i had sound.
func audibleBatch(activity []Activity, owners []int, i int) bool {
	for part, owner := range owners {
		if owner == i && activity[part].Audible {
			return true
		}
	}
	return false
}

// combine lays the batches end to end on one request's timeline, with
// GroupPaddingMS of silence between them (each batch is one recording; its
// own ranges keep their places within it). owners maps each part back to its
// batch.
func combine(jobs []Job) ([]Part, []int) {
	var parts []Part
	var owners []int
	var offset int64
	for i, job := range jobs {
		for _, part := range job.Parts {
			parts = append(parts, Part{StartMS: part.StartMS + offset, EndMS: part.EndMS + offset,
				SourceStartMS: part.SourceStartMS, SourceEndMS: part.SourceEndMS, SourcePath: job.SourcePath, Batch: i,
				GainDB: job.VolumeGainDB})
			owners = append(owners, i)
		}
		offset += job.DurationMS + GroupPaddingMS
	}
	return parts, owners
}

func groupDuration(jobs []Job) int64 {
	var total int64
	for i, job := range jobs {
		if i > 0 {
			total += GroupPaddingMS
		}
		total += job.DurationMS
	}
	return total
}

// splitOnRejection reports a refusal of the combined size itself. Each batch
// fit on its own when Ruby planned it, so it is tried alone; Ruby repacks a
// single batch to the reported size if that is still too large.
func splitOnRejection(err error) bool {
	var rejection *audioanalysis.GatewayError
	if !errors.As(err, &rejection) {
		return false
	}
	code := rejection.Failure.Code
	return code == "gateway_batch_above_quota" || code == "quota_request_too_large"
}
