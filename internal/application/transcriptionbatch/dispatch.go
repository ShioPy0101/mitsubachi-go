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
// can, and reports each batch on its own. Only the request is shared:
// permission, retry decisions and stored results stay per batch.
//
// A failure that belongs to one batch (its sources no longer decode, or the
// request is larger than the quota admits) does not fail the others: the
// group is broken up and each batch runs alone. A failure that would recur
// for any request of the group (quota wait, transient outage) is applied to
// every batch, so they come back at the same time and can be grouped again.
func (w Worker) runDispatch(ctx context.Context, dispatch Dispatch) error {
	started := time.Now()
	var errs []error
	jobs := make([]Job, 0, len(dispatch.Batches))
	for _, job := range dispatch.Batches {
		if err := validateJob(job); err != nil {
			errs = append(errs, w.report(ctx, job, Result{}, Failure{Reason: "invalid_batch"}, err, started))
			continue
		}
		jobs = append(jobs, job)
	}
	switch len(jobs) {
	case 0:
		return errors.Join(errs...)
	case 1:
		return errors.Join(append(errs, w.runAlone(ctx, jobs[0]))...)
	}

	work, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	outcome := "completed"
	defer func() {
		slog.Info("audio dispatch finished", "dispatch_id", dispatch.ID, "organization_id", jobs[0].OrganizationID,
			"batch_count", len(jobs), "audio_ms", groupDuration(jobs), "provider", "gemini_transcribe",
			"outcome", outcome, "elapsed_ms", time.Since(started).Milliseconds())
	}()
	alone := func(reason string, group []Job) error {
		outcome = "split:" + reason
		for _, job := range group {
			errs = append(errs, w.runAlone(ctx, job))
		}
		return errors.Join(errs...)
	}
	failAll := func(group []Job, failure func(Job) Failure, cause error) error {
		outcome = "failed:" + failure(group[0]).Reason
		for _, job := range group {
			fail := failure(job)
			fail.DispatchID, fail.DispatchSize = dispatch.ID, len(group)
			errs = append(errs, w.report(ctx, job, Result{}, fail, cause, started))
		}
		return errors.Join(errs...)
	}

	if groupDuration(jobs) >= MaximumMS {
		return alone("too_long", jobs)
	}
	if checker, ok := w.Gateway.(QuotaChecker); ok {
		if err := checker.CheckBatchQuota(work, groupDuration(jobs)); err != nil {
			if splitOnRejection(err) {
				return alone("above_quota", jobs)
			}
			return failAll(jobs, func(job Job) Failure { return gatewayFailure(err, job.Attempt) }, err)
		}
	}
	// Permit before rendering: audio of a batch whose job was withdrawn or
	// whose owner lost access must never reach the shared request.
	permitted := jobs[:0:0]
	for _, job := range jobs {
		if err := w.Queue.PermitBatch(work, job); err != nil {
			errs = append(errs, w.report(ctx, job, Result{}, permitFailure(err, job.Attempt), err, started))
			continue
		}
		permitted = append(permitted, job)
	}
	switch len(permitted) {
	case 0:
		outcome = "not_permitted"
		return errors.Join(errs...)
	case 1:
		return errors.Join(append(errs, w.runAlone(ctx, permitted[0]))...)
	}
	jobs = permitted

	parts, owners := combine(jobs)
	duration := groupDuration(jobs)
	audio, activity, err := w.Media.RenderTranscriptionBatch(work, parts)
	if err != nil {
		if ctx.Err() != nil || work.Err() != nil {
			return failAll(jobs, func(job Job) Failure {
				return Failure{Reason: "prepare_failed", Retryable: true, RetryAt: backoff(job.Attempt)}
			}, err)
		}
		// Find the batch whose sources fail; the others still run.
		return alone("prepare_failed", jobs)
	}
	var transcript Transcript
	for _, part := range activity {
		if part.Audible {
			transcript, err = w.Gateway.TranscribeBatch(work, audio, parts, activity)
			break
		}
	}
	if err != nil {
		if splitOnRejection(err) {
			return alone("above_quota", jobs)
		}
		return failAll(jobs, func(job Job) Failure { return gatewayFailure(err, job.Attempt) }, err)
	}
	results, err := distribute(parts, activity, transcript.Words, duration)
	if err != nil {
		// Gemini completed the request. As for a single batch, the same audio
		// is not sent again, whole or split.
		return failAll(jobs, func(Job) Failure {
			return Failure{Reason: "incomplete_transcription", Metrics: transcript.Metrics}
		}, err)
	}
	byJob := make([][]PartResult, len(jobs))
	for i, result := range results {
		byJob[owners[i]] = append(byJob[owners[i]], result)
	}
	for i, job := range jobs {
		metrics := Metrics{GatewayRequestID: transcript.GatewayRequestID, DispatchID: dispatch.ID, DispatchSize: len(jobs)}
		if i == 0 {
			// One provider request: count it, and its token usage, once.
			metrics.EstimatedInputTokens = transcript.EstimatedInputTokens
			metrics.InputTokens, metrics.OutputTokens = transcript.InputTokens, transcript.OutputTokens
			metrics.RequestCount = transcript.RequestCount
		}
		errs = append(errs, w.report(ctx, job, Result{Parts: byJob[i], Metrics: metrics}, Failure{}, nil, started))
	}
	return errors.Join(errs...)
}

// combine lays the batches end to end on one timeline. owners maps each
// combined part back to the batch it came from.
func combine(jobs []Job) ([]Part, []int) {
	var parts []Part
	var owners []int
	var offset int64
	for i, job := range jobs {
		for _, part := range job.Parts {
			part.StartMS += offset
			part.EndMS += offset
			parts = append(parts, part)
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
