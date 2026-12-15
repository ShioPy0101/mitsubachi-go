package transcriptionbatch

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

const MaximumMS = 3_600_000
const MaximumAudioBytes = 15_000_000

// MaximumAttempts bounds automatic retries of transient failures for one
// batch. Ruby enforces the same ceiling only as a backstop for crashed workers.
const MaximumAttempts = 3

type Part struct {
	SegmentID     int64  `json:"segment_id"`
	StartMS       int64  `json:"start_ms"`
	EndMS         int64  `json:"end_ms"`
	SourceStartMS int64  `json:"source_start_ms"`
	SourceEndMS   int64  `json:"source_end_ms"`
	SourcePath    string `json:"source_path"`
}

type Job struct {
	ID             int64  `json:"id"`
	JobID          int64  `json:"job_id"`
	OrganizationID int64  `json:"organization_id"`
	DurationMS     int64  `json:"duration_ms"`
	Token          string `json:"lease_token"`
	Attempt        int    `json:"attempt"`
	Parts          []Part `json:"parts"`
}

type Activity struct {
	// First and last locally detected audible windows, relative to this part.
	Audible bool
	FirstMS int64
	LastMS  int64
}

type Word struct {
	StartMS  int64  `json:"start_ms"`
	EndMS    int64  `json:"end_ms"`
	Text     string `json:"text"`
	Language string `json:"language,omitempty"`
}

type Metrics struct {
	GatewayRequestID string `json:"gateway_request_id,omitempty"`
	// DispatchID names the provider request that carried this batch together
	// with DispatchSize batches. Usage and request counts sit on one of them.
	DispatchID           string `json:"dispatch_id,omitempty"`
	DispatchSize         int    `json:"dispatch_size,omitempty"`
	EstimatedInputTokens *int   `json:"estimated_input_tokens,omitempty"`
	InputTokens          *int   `json:"input_tokens,omitempty"`
	OutputTokens         *int   `json:"output_tokens,omitempty"`
	RequestCount         int    `json:"request_count"`
	ElapsedMS            int64  `json:"elapsed_ms"`
}

type Transcript struct {
	Words []Word `json:"words"`
	// NoSpeech reports that Gemini completed the request and found no speech
	// in the whole batch. The Gateway client sets it from the checked words.
	NoSpeech bool `json:"no_speech"`
	Metrics
}

type PartResult struct {
	SegmentID     int64                         `json:"segment_id"`
	SourceStartMS int64                         `json:"source_start_ms"`
	Text          string                        `json:"text"`
	Language      *string                       `json:"language"`
	Silence       bool                          `json:"silence"`
	Timestamps    []audioanalysis.SpeechSegment `json:"timestamps"`
}

type Result struct {
	Parts []PartResult `json:"parts"`
	Metrics
}

type Failure struct {
	Reason            string     `json:"reason"`
	Retryable         bool       `json:"retryable"`
	Quota             bool       `json:"quota"`
	RetryAt           *time.Time `json:"retry_at,omitempty"`
	MaximumAudioMS    int64      `json:"maximum_audio_ms,omitempty"`
	Source            string     `json:"failure_source,omitempty"`
	GatewayStatus     int        `json:"gateway_status,omitempty"`
	ProviderStatus    int        `json:"provider_status,omitempty"`
	ProviderRPCStatus string     `json:"provider_rpc_status,omitempty"`
	Metrics
}

// Dispatch is a group of batches leased together. Ruby only groups batches
// of one organization member, and each keeps its own lease and outcome.
type Dispatch struct {
	ID      string `json:"dispatch_id"`
	Batches []Job  `json:"batches"`
}

type Queue interface {
	ClaimDispatch(context.Context) (*Dispatch, error)
	PermitBatch(context.Context, Job) error
	CompleteBatch(context.Context, Job, Result) error
	FailBatch(context.Context, Job, Failure) error
}

type Media interface {
	RenderTranscriptionBatch(context.Context, []Part) ([]byte, []Activity, error)
}

type Gateway interface {
	TranscribeBatch(context.Context, []byte, []Part, []Activity) (Transcript, error)
}

// QuotaChecker is implemented by Gateways that report whether a batch of a
// given length would be admitted now, without using quota.
type QuotaChecker interface {
	CheckBatchQuota(context.Context, int64) error
}

type Worker struct {
	Queue   Queue
	Media   Media
	Gateway Gateway
}

func (w Worker) RunOne(ctx context.Context) (bool, error) {
	if w.Gateway == nil {
		return false, nil
	}
	claim, stop := context.WithTimeout(ctx, 5*time.Second)
	dispatch, err := w.Queue.ClaimDispatch(claim)
	stop()
	if dispatch == nil || len(dispatch.Batches) == 0 || err != nil {
		return false, err
	}
	return true, w.runDispatch(ctx, *dispatch)
}

// runAlone sends one batch in its own provider request and reports it.
func (w Worker) runAlone(ctx context.Context, job Job) error {
	started := time.Now()
	work, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	result, failure, runErr := w.process(work, job)
	return w.report(ctx, job, result, failure, runErr, started)
}

// report stores the outcome of one batch. Ruby owns the next execution time.
func (w Worker) report(ctx context.Context, job Job, result Result, failure Failure, runErr error, started time.Time) error {
	if runErr == nil {
		result.ElapsedMS = time.Since(started).Milliseconds()
		save, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err := w.Queue.CompleteBatch(save, job, result)
		cancelSave()
		if err != nil {
			// A transport timeout does not tell us whether the database
			// committed. Retrying the same completion does not rerun inference.
			retry, stopRetry := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stopRetry()
			return w.Queue.CompleteBatch(retry, job, result)
		}
		return nil
	}
	failure = schedule(failure, job.Attempt)
	failure.ElapsedMS = time.Since(started).Milliseconds()
	finish, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelFinish()
	if err := w.Queue.FailBatch(finish, job, failure); err != nil {
		return errors.Join(runErr, err)
	}
	slog.Info("audio batch deferred or failed", "organization_id", job.OrganizationID,
		"audio_job_id", job.JobID, "batch_id", job.ID, "provider", "gemini_transcribe",
		"dispatch_id", failure.DispatchID, "reason", failure.Reason, "quota_wait", failure.Quota,
		"retry_scheduled", failure.RetryAt != nil)
	// The database owns the next execution time. Yield the worker to other jobs.
	return nil
}

func (w Worker) process(ctx context.Context, job Job) (Result, Failure, error) {
	if err := validateJob(job); err != nil {
		return Result{}, Failure{Reason: "invalid_batch"}, err
	}
	// Ask before rendering and uploading the audio. A batch that has to wait
	// goes back to the queue with its recovery time, and other jobs run.
	if checker, ok := w.Gateway.(QuotaChecker); ok {
		if err := checker.CheckBatchQuota(ctx, job.DurationMS); err != nil {
			return Result{}, gatewayFailure(err, job.Attempt), err
		}
	}
	audio, activity, err := w.Media.RenderTranscriptionBatch(ctx, job.Parts)
	if err != nil {
		// Decoding the same stored sources fails the same way again. Only an
		// interrupted worker (shutdown or timeout) is worth another attempt.
		return Result{}, Failure{Reason: "prepare_failed", Retryable: ctx.Err() != nil, RetryAt: backoff(job.Attempt)}, err
	}
	if err := w.Queue.PermitBatch(ctx, job); err != nil {
		return Result{}, permitFailure(err, job.Attempt), err
	}
	var transcript Transcript
	hasAudio := false
	for _, part := range activity {
		hasAudio = hasAudio || part.Audible
	}
	if hasAudio {
		transcript, err = w.Gateway.TranscribeBatch(ctx, audio, job.Parts, activity)
		if err != nil {
			return Result{}, gatewayFailure(err, job.Attempt), err
		}
	}
	parts, err := distribute(job.Parts, activity, transcript.Words, job.DurationMS)
	// Gemini completed this request. Sending the same audio again, whole or
	// split, does not make a missing or inconsistent timeline reliable.
	return Result{Parts: parts, Metrics: transcript.Metrics},
		Failure{Reason: "incomplete_transcription", Metrics: transcript.Metrics}, err
}

func validateJob(job Job) error {
	if job.DurationMS <= 0 || job.DurationMS >= MaximumMS || len(job.Parts) == 0 {
		return errors.New("invalid transcription batch duration")
	}
	var end int64
	for _, part := range job.Parts {
		if part.SegmentID <= 0 || part.StartMS < end || part.EndMS <= part.StartMS || part.EndMS > job.DurationMS ||
			part.SourceStartMS < 0 || part.SourceEndMS-part.SourceStartMS != part.EndMS-part.StartMS {
			return errors.New("invalid transcription batch part")
		}
		end = part.EndMS
	}
	if end != job.DurationMS {
		return errors.New("invalid transcription batch end")
	}
	return nil
}

// gatewayFailure applies the shared classes (audioanalysis.QuotaWait,
// Transient) to a batch. Ruby follows the decision and only stores the
// schedule. A quota wait does not use an attempt; a transient failure retries
// after a capped exponential backoff, bounded by MaximumAttempts; anything
// else, including every case in which Gemini answered HTTP 2xx, stops at once.
func gatewayFailure(err error, attempt int) Failure {
	fail := Failure{Reason: "connection_failed", Retryable: true, RetryAt: backoff(attempt)}
	var rejection *audioanalysis.GatewayError
	if !errors.As(err, &rejection) {
		return fail
	}
	status := rejection.Failure.GatewayStatus
	provider := rejection.Failure.ProviderStatus
	fromGemini := rejection.Failure.Source == "gemini"
	fail.Reason = rejection.Failure.Code
	fail.Source = rejection.Failure.Source
	fail.GatewayStatus = status
	fail.ProviderStatus = provider
	fail.ProviderRPCStatus = rejection.Failure.ProviderRPCStatus
	fail.GatewayRequestID = rejection.Failure.RequestID
	if fromGemini {
		fail.RequestCount = 1
	}
	if retryAt, ok := audioanalysis.QuotaWait(err, time.Now()); ok {
		fail.Quota, fail.RetryAt = true, &retryAt
		return fail
	}
	switch {
	case fail.Reason == "gateway_batch_above_quota" || fail.Reason == "quota_request_too_large":
		// Rejected before inference. Ruby repacks once to the reported size;
		// without a size that fits, the batch fails instead of waiting forever.
		fail.Retryable = false
		fail.MaximumAudioMS = rejection.MaximumAudioMS
	case fromGemini && provider >= 200 && provider < 300:
		fail.Retryable = false
	default:
		fail.Retryable = audioanalysis.Transient(err)
	}
	// A provider 429 without quota details may still say when to come back.
	if fail.Retryable && rejection.RetryAt.After(*fail.RetryAt) {
		next := rejection.RetryAt.UTC()
		fail.RetryAt = &next
	}
	return fail
}

// permitFailure classifies a rejected usage reservation from Ruby.
func permitFailure(err error, attempt int) Failure {
	fail := Failure{Reason: "analysis_permit_failed", Retryable: true, RetryAt: backoff(attempt)}
	var limited interface{ QuotaExceeded() bool }
	var gone interface{ Permanent() bool }
	switch {
	case errors.As(err, &limited) && limited.QuotaExceeded():
		next := time.Now().UTC().Add(time.Minute)
		fail.Quota, fail.RetryAt = true, &next
	case errors.As(err, &gone) && gone.Permanent():
		// The job was withdrawn, its sources changed, or AI is no longer allowed.
		fail.Retryable = false
	}
	return fail
}

func backoff(attempt int) *time.Time {
	next := time.Now().UTC().Add(audioanalysis.Backoff(attempt))
	return &next
}

// schedule keeps a retry time only for failures that will run again. A
// transient failure on the last attempt stays retryable, so a person may
// request it again, but it is not scheduled automatically.
func schedule(fail Failure, attempt int) Failure {
	if !fail.Quota && (!fail.Retryable || attempt >= MaximumAttempts) {
		fail.RetryAt = nil
	}
	return fail
}

func distribute(parts []Part, activity []Activity, words []Word, duration int64) ([]PartResult, error) {
	if len(parts) != len(activity) {
		return nil, errors.New("missing audio activity")
	}
	perPart := make([][]Word, len(parts))
	var previous int64
	firstPart := 0
	for _, word := range words {
		if word.StartMS < previous || word.EndMS <= word.StartMS || word.EndMS > duration+150 || strings.TrimSpace(word.Text) == "" {
			return nil, errors.New("invalid word timestamps")
		}
		previous = word.StartMS
		for firstPart < len(parts) && parts[firstPart].EndMS <= word.StartMS {
			firstPart++
		}
		owner, overlap := -1, int64(0)
		for i := firstPart; i < len(parts) && parts[i].StartMS < word.EndMS; i++ {
			start, end := max(word.StartMS, parts[i].StartMS), min(word.EndMS, parts[i].EndMS)
			// A boundary word belongs to the part with the greatest overlap.
			// Exact ties stay with the earlier part. Padding has no owner.
			if end-start > overlap {
				owner, overlap = i, end-start
			}
		}
		if owner >= 0 && activity[owner].Audible {
			word.StartMS = max(word.StartMS, parts[owner].StartMS) - parts[owner].StartMS
			word.EndMS = min(word.EndMS, parts[owner].EndMS) - parts[owner].StartMS
			perPart[owner] = append(perPart[owner], word)
		}
	}
	results := make([]PartResult, len(parts))
	for i, part := range parts {
		result := PartResult{SegmentID: part.SegmentID, SourceStartMS: part.SourceStartMS, Silence: !activity[i].Audible}
		selected := perPart[i]
		// The Gateway client has checked that the response is structurally
		// complete. Local activity only measures energy, so an audible part
		// without words (a chime, noise, music) is a valid empty result, not an
		// incomplete one. Neither the number of words nor where they fall
		// within the part decides completeness.
		result.Silence = result.Silence || len(selected) == 0
		if !result.Silence {
			var text strings.Builder
			for _, word := range selected {
				text.WriteString(word.Text)
				if result.Language == nil && word.Language != "" {
					language := word.Language
					result.Language = &language
				}
			}
			result.Text = strings.TrimSpace(text.String())
			if utf8.RuneCountInString(result.Text) > 96_000 {
				return nil, errors.New("part transcription is too long")
			}
			// Store grouped spans using the existing segment timestamp contract.
			for start := 0; start < len(selected); {
				end := start + 1
				var timed strings.Builder
				timed.WriteString(selected[start].Text)
				for end < len(selected) && selected[end].EndMS-selected[start].StartMS <= 5000 {
					timed.WriteString(selected[end].Text)
					end++
				}
				result.Timestamps = append(result.Timestamps, audioanalysis.SpeechSegment{
					Start: float64(selected[start].StartMS) / 1000, End: float64(selected[end-1].EndMS) / 1000, Text: strings.TrimSpace(timed.String()),
				})
				start = end
			}
			if len(result.Timestamps) > 256 {
				// Merge adjacent groups so long parts retain their full timeline.
				all := result.Timestamps
				result.Timestamps = nil
				step := (len(all) + 255) / 256
				for start := 0; start < len(all); start += step {
					end := min(start+step, len(all))
					pieces := make([]string, 0, end-start)
					for _, span := range all[start:end] {
						pieces = append(pieces, span.Text)
					}
					result.Timestamps = append(result.Timestamps, audioanalysis.SpeechSegment{
						Start: all[start].Start, End: all[end-1].End, Text: strings.Join(pieces, " "),
					})
				}
			}
			// The existing result API bounds timestamp previews independently
			// of the full transcript. Keep every time range when shrinking them.
			encoded, _ := json.Marshal(result.Timestamps)
			for limit := 24; len(encoded) > 32<<10 && limit > 0; limit /= 2 {
				for i := range result.Timestamps {
					runes := []rune(result.Timestamps[i].Text)
					if len(runes) > limit {
						result.Timestamps[i].Text = string(runes[:limit])
					}
				}
				encoded, _ = json.Marshal(result.Timestamps)
			}
		}
		results[i] = result
	}
	return results, nil
}
