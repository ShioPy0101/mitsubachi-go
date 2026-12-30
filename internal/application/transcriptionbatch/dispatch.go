package transcriptionbatch

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

// GroupPaddingMS separates batches (recordings) in one request. Ruby counts
// the same when it checks a plan. The pauses inside a recording are
// audio.PauseLimit's.
const GroupPaddingMS = 250

// runDispatch sends every batch of a dispatch in one provider request when it
// can, and saves every outcome in one call. Only the request is shared:
// permission, retry decisions and stored results stay per batch.
//
// A failure that belongs to one batch does not fail the others: one whose
// sources no longer decode is left out, and a request larger than the quota
// admits is broken up and each batch runs alone. A failure that would recur
// for any request of the group (quota wait, transient outage) is applied to
// every batch, so they come back at the same time and can be grouped again.
//
// A batch is never sent again because of what an answer held: the first
// HTTP 2xx answer of the provider is used as it is, and saved before it is
// used (see keep). A batch leased again with a saved answer takes its share
// of it without a request.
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
		if job.Saved != nil {
			result, failure, err := fromSaved(job)
			r.add(job, result, failure, err)
			continue
		}
		if err := validateJob(job); err != nil {
			r.add(job, Result{}, Failure{Reason: "invalid_batch"}, err)
			continue
		}
		jobs = append(jobs, job)
	}
	switch len(jobs) {
	case 0:
		if len(dispatch.Batches) > 0 && dispatch.Batches[0].Saved != nil {
			return "saved"
		}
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
		return failTogether(dispatch, group, failure, cause, r)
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

// failTogether reports one failure on every batch of the request. They share
// the latest retry time: each computes its own a moment apart, and a request
// asked for in between would carry only the batches already due.
func failTogether(dispatch Dispatch, jobs []Job, failure func(Job) Failure, cause error, r *reports) string {
	failures := make([]Failure, len(jobs))
	var latest *time.Time
	for i, job := range jobs {
		failures[i] = schedule(failure(job), job.Attempt)
		failures[i].DispatchID, failures[i].DispatchSize = dispatch.ID, len(jobs)
		if at := failures[i].RetryAt; at != nil && (latest == nil || at.After(*latest)) {
			latest = at
		}
	}
	for i, job := range jobs {
		if failures[i].RetryAt != nil {
			failures[i].RetryAt = latest
		}
		r.add(job, Result{}, failures[i], cause)
	}
	return "failed:" + failures[0].Reason
}

// sendPermitted renders, sends and distributes batches Ruby has permitted.
func (w Worker) sendPermitted(ctx context.Context, dispatch Dispatch, jobs []Job, r *reports) string {
	work, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	failAll := func(failure func(Job) Failure, cause error) string {
		return failTogether(dispatch, jobs, failure, cause, r)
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
		// Find the batches whose sources fail. Rendering is local, so the
		// others still go in one request instead of one each.
		readable := make([]Job, 0, len(jobs))
		for _, job := range jobs {
			own, _ := combine([]Job{job})
			if _, err := w.Media.RenderTranscriptionBatch(work, own, job.AudioSpeed); err != nil {
				retryable := work.Err() != nil
				r.add(job, Result{}, Failure{Reason: "prepare_failed", Class: audioanalysis.ClassInternal, Retryable: retryable,
					RetryAt: backoff(job.Attempt)}, err)
				continue
			}
			readable = append(readable, job)
		}
		switch len(readable) {
		case 0:
		case len(jobs):
			// Each is fine alone: only their combination failed.
			for _, job := range jobs {
				w.runAlone(ctx, job, r)
			}
		default:
			w.sendPermitted(ctx, dispatch, readable, r)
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
		kept := w.keepUnusable(ctx, dispatch.ID, jobs, rendered.Parts, parts, rendered.DurationMS(), err)
		return failAll(func(job Job) Failure {
			m := measured(job)
			fail := job.gatewayFailure(err, m.SpeedOutputMS)
			fail.RenderMS, fail.TranscribeMS, fail.SentAudioMS, fail.RequestAudioMS = m.RenderMS, m.TranscribeMS, m.SentAudioMS, m.RequestAudioMS
			fail.PlaybackMetrics = m.PlaybackMetrics
			fail.Kept = kept.of(job, jobs)
			return fail
		}, err)
	}
	placed := answer{placement: placement{words: make([][]Word, len(jobs))}}
	var kept keptRequest
	if sending {
		// Each piece goes to the recording it was spoken in. Text that may
		// belong to more than one is given to none: it is kept once, with the
		// request. A recording left without text keeps the answer as it is.
		// One the answer broke off before, or lost to a runaway repetition, is
		// not left as silence: it fails, and the others are used.
		placed = interpret(transcript, rendered.Parts, parts, len(jobs), rendered.DurationMS())
		kept = w.keep(ctx, dispatch.ID, jobs, rendered.Parts, parts, rendered.DurationMS(), transcript, placed)
	}
	// One provider request: its usage is counted once, on the first batch.
	shared := Metrics{EstimatedInputTokens: transcript.EstimatedInputTokens, InputTokens: transcript.InputTokens,
		OutputTokens: transcript.OutputTokens, RequestCount: transcript.RequestCount}
	for i, job := range jobs {
		metrics := measured(job)
		metrics.GatewayRequestID, metrics.Model = transcript.GatewayRequestID, transcript.Model
		if len(jobs) > 1 {
			metrics.DispatchID, metrics.DispatchSize = dispatch.ID, len(jobs)
		}
		if i == 0 {
			metrics.addUsage(shared)
		}
		if fail, ok := placed.missing(i, transcript); ok {
			fail.Metrics, fail.Kept = metrics, kept.of(job, jobs)
			r.add(job, Result{}, fail, errMissing)
			continue
		}
		result := placed.result(i, transcript, rendered.Parts, parts, rendered.DurationMS())
		result.Quiet = !sending
		result.Metrics = metrics
		result.Kept = kept.of(job, jobs)
		r.add(job, result, Failure{}, nil)
	}
	return "completed"
}

// keptRequest is a provider request saved with Ruby (id), or, when Ruby
// could not save it, the request to carry on the first outcome.
type keptRequest struct {
	id      int64
	request *ProviderRequest
}

// of is what job's outcome says of the saved request.
func (k keptRequest) of(job Job, jobs []Job) Kept {
	if k.id != 0 {
		return Kept{TranscriptionRequestID: k.id}
	}
	if k.request != nil && job.ID == jobs[0].ID {
		return Kept{Request: k.request}
	}
	return Kept{}
}

// keep saves the provider's HTTP 2xx answer with Ruby, once for the whole
// request, before the outcomes are reported: whatever fails after it, the
// answer is not lost, and a batch leased again takes its share of it
// instead of asking the provider again.
func (w Worker) keep(ctx context.Context, dispatchID string, jobs []Job, sent, original []Part, requestMS int64,
	transcript Transcript, placed answer) keptRequest {
	times := "provider"
	if transcript.Corrected {
		times = "gateway"
	}
	pieces := transcript.Pieces
	if pieces == nil {
		pieces = []Piece{}
	}
	return w.record(ctx, ProviderRequest{DispatchID: dispatchID, GatewayRequestID: transcript.GatewayRequestID,
		Model: transcript.Model, RequestMS: requestMS, Parts: savedParts(sent, original),
		Response: &SavedTranscript{Pieces: pieces, NoSpeech: transcript.NoSpeech, ProviderTimes: times, ProviderState: transcript.ProviderState},
		Recovery: placed.recovery,
		Unplaced: placed.unplacedWords(), Exchange: transcript.Exchange, AnswerGzip: transcript.AnswerGzip}, jobs)
}

// keepUnusable saves an HTTP 2xx answer that could not be used, as received,
// once for the request. Nothing else is kept for another kind of failure.
func (w Worker) keepUnusable(ctx context.Context, dispatchID string, jobs []Job, sent, original []Part, requestMS int64, err error) keptRequest {
	var rejection *audioanalysis.GatewayError
	if !errors.As(err, &rejection) || !audioanalysis.ProviderAnswered(rejection.Failure) {
		return keptRequest{}
	}
	failure := rejection.Failure
	return w.record(ctx, ProviderRequest{DispatchID: dispatchID, GatewayRequestID: failure.RequestID, Model: failure.Model,
		RequestMS: requestMS, Parts: savedParts(sent, original), Exchange: failure.Exchange,
		Unusable: &UnusableAnswer{ProviderStatus: failure.ProviderStatus, FailureCode: failure.Code, Body: failure.ProviderResponse}}, jobs)
}

func (w Worker) record(ctx context.Context, request ProviderRequest, jobs []Job) keptRequest {
	for _, job := range jobs {
		request.Leases = append(request.Leases, RequestLease{ID: job.ID, Token: job.Token})
	}
	saving, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	id, err := w.Queue.RecordRequest(saving, request)
	if err != nil || id <= 0 {
		slog.Warn("provider answer not saved before use; it goes with the outcome", "dispatch_id", request.DispatchID,
			"batch_count", len(jobs), "error", err)
		return keptRequest{request: &request}
	}
	return keptRequest{id: id}
}

// fromSaved gives a batch leased again its share of the saved answer to the
// request that carried it. Nothing is sent.
func fromSaved(job Job) (Result, Failure, error) {
	saved := job.Saved
	if err := validateSaved(saved); err != nil {
		return Result{}, Failure{Reason: "invalid_saved_response", Class: audioanalysis.ClassInternal}, err
	}
	sent, original := restoredParts(saved.Parts)
	transcript := Transcript{Pieces: saved.Response.Pieces, NoSpeech: saved.Response.NoSpeech,
		Corrected: saved.Response.ProviderTimes == "gateway", ProviderState: saved.Response.ProviderState}
	placed := interpret(transcript, sent, original, saved.BatchCount, saved.RequestMS)
	if fail, ok := placed.missing(saved.Position, transcript); ok {
		fail.GatewayRequestID, fail.Model, fail.TranscriptionRequestID = saved.GatewayRequestID, saved.Model, saved.ID
		return Result{}, fail, errMissing
	}
	result := placed.result(saved.Position, transcript, sent, original, saved.RequestMS)
	result.GatewayRequestID, result.Model = saved.GatewayRequestID, saved.Model
	result.TranscriptionRequestID = saved.ID
	return result, Failure{}, nil
}

// validateSaved checks a saved request as Ruby gave it back: parts in order
// on the audio sent, each of a batch of the request.
func validateSaved(saved *SavedResponse) error {
	if saved.ID <= 0 || saved.BatchCount <= 0 || saved.Position < 0 || saved.Position >= saved.BatchCount || len(saved.Parts) == 0 {
		return errors.New("invalid saved transcription request")
	}
	var end int64
	for _, part := range saved.Parts {
		if part.Batch < 0 || part.Batch >= saved.BatchCount || part.SentStartMS < end || part.SentEndMS <= part.SentStartMS ||
			part.SourceEndMS <= part.SourceStartMS {
			return errors.New("invalid saved transcription part")
		}
		end = part.SentEndMS
	}
	if end > saved.RequestMS {
		return errors.New("invalid saved transcription request length")
	}
	return nil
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
				SourceStartMS: part.SourceStartMS, SourceEndMS: part.SourceEndMS, SourcePath: job.SourcePath, Batch: i})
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
