package transcriptionbatch

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

const MaximumMS = 3_600_000
const MaximumAudioBytes = 15_000_000

// MaximumAttempts bounds automatic retries of transient failures for one
// batch. Ruby enforces the same ceiling only as a backstop for crashed workers.
const MaximumAttempts = 3

// Job is one batch: ranges of one recording (its job's source), sent back
// to back in one request unless the Scheduler groups it with others. Ruby
// stores what Go planned; Go decides how it is rendered and sent.
type Job struct {
	ID             int64                   `json:"id"`
	JobID          int64                   `json:"job_id"`
	OrganizationID int64                   `json:"organization_id"`
	MembershipID   int64                   `json:"membership_id"`
	DurationMS     int64                   `json:"duration_ms"`
	AudioSpeed     audio.PlaybackSpeed     `json:"audio_speed"`
	MaximumPauseMS audio.PauseLimit        `json:"maximum_pause_ms"`
	Token          string                  `json:"lease_token"`
	Attempt        int                     `json:"attempt"`
	SourcePath     string                  `json:"source_path"`
	Parts          []audio.RecognitionPart `json:"parts"`
	// SubmissionID and DispatchGroup name the planned request of a batch
	// submission this batch belongs to (0 for a batch grouped by time).
	SubmissionID  int64 `json:"submission_id,omitempty"`
	DispatchGroup int64 `json:"dispatch_group,omitempty"`
	// Saved is the provider's answer to a request that already carried this
	// batch, saved before it was used. A batch leased again with it takes its
	// share of that answer: the provider is not asked again.
	Saved *SavedResponse `json:"saved_response,omitempty"`
}

// Part is a range of a source on a request's timeline: StartMS..EndMS in
// the request (before or after the change of speed, as the context says),
// SourceStartMS..SourceEndMS in the source. Batch is the batch it belongs to
// within the request. Parts back to back (no silence) are one stream.
type Part struct {
	StartMS       int64
	EndMS         int64
	SourceStartMS int64
	SourceEndMS   int64
	SourcePath    string
	Batch         int
}

type Activity struct {
	// First and last locally detected audible windows, relative to this part.
	Audible bool
	FirstMS int64
	LastMS  int64
}

// Piece is a piece of the provider's transcript as received, in the
// provider's order, with the offsets it gave on the request's audio.
type Piece struct {
	Text             string `json:"text"`
	StartMS          *int64 `json:"start_ms,omitempty"`
	EndMS            *int64 `json:"end_ms,omitempty"`
	Language         string `json:"language,omitempty"`
	TimingUnreadable bool   `json:"timing_unreadable,omitempty"`
}

type Metrics struct {
	audio.PlaybackMetrics
	GatewayRequestID string `json:"gateway_request_id,omitempty"`
	// Model is the model the Gateway sent the audio to.
	Model string `json:"model,omitempty"`
	// DispatchID names the provider request that carried this batch together
	// with DispatchSize batches. Usage and request counts sit on one of them.
	DispatchID           string `json:"dispatch_id,omitempty"`
	DispatchSize         int    `json:"dispatch_size,omitempty"`
	EstimatedInputTokens *int   `json:"estimated_input_tokens,omitempty"`
	InputTokens          *int   `json:"input_tokens,omitempty"`
	OutputTokens         *int   `json:"output_tokens,omitempty"`
	RequestCount         int    `json:"request_count"`
	ElapsedMS            int64  `json:"elapsed_ms"`
	// RenderMS is the time spent making the request's audio, TranscribeMS
	// the Gateway call. A request shared by several batches reports both on
	// each of them.
	RenderMS     int64 `json:"render_ms,omitempty"`
	TranscribeMS int64 `json:"transcribe_ms,omitempty"`
	// SentAudioMS is this batch's audio in a request that reached (or may
	// have reached) the provider: its own timeline, gaps included.
	// RequestAudioMS is the whole request, other batches and the padding
	// between them included. Both are 0 when nothing was sent.
	SentAudioMS    int64 `json:"sent_audio_ms,omitempty"`
	RequestAudioMS int64 `json:"request_audio_ms,omitempty"`
}

// sent records that a request carrying own of this batch's audio, request
// in all, was sent. A refusal by the Gateway never reached the provider.
func (m *Metrics) sent(err error, own, request int64) {
	var rejection *audioanalysis.GatewayError
	if err != nil && errors.As(err, &rejection) && rejection.Failure.Source != "gemini" {
		return
	}
	m.SentAudioMS, m.RequestAudioMS = own, request
}

type Transcript struct {
	Pieces []Piece
	// NoSpeech reports that the provider completed the request and found no
	// speech in it.
	NoSpeech bool
	// Corrected tells that the Gateway answered with times it had corrected
	// (an older Gateway): they are not the provider's own.
	Corrected bool
	// ProviderState is the state the provider gave its answer, as it named
	// it ("incomplete": it stopped before the end). Empty when the Gateway
	// did not say, which an older one does only for a finished answer.
	ProviderState string `json:"provider_state"`
	// Exchange is what the Gateway reported of the provider request, to be
	// saved with its answer.
	Exchange *audioanalysis.Exchange `json:"-"`
	// AnswerGzip is the provider's answer as received, packed by the Gateway
	// (gzip in base64). It is only passed on to be kept, never opened here.
	AnswerGzip string `json:"-"`
	Metrics
}

// Result is what one batch got from the provider. Words are the provider's
// pieces that belong to this batch's recording, in the provider's order,
// each with the times as received and what Mitsubachi made of them (see
// Word). Timeline is how the batch's audio lay in the request, so that the
// times can be worked out again from the stored values.
type Result struct {
	Words    []Word            `json:"words"`
	Timeline []TimelineSegment `json:"timeline"`
	// RequestMS is the length of the whole request's audio.
	RequestMS int64 `json:"request_ms"`
	// Quiet tells that nothing audible was found locally, so nothing was
	// sent; NoSpeech that the provider heard no speech.
	Quiet    bool `json:"quiet,omitempty"`
	NoSpeech bool `json:"no_speech,omitempty"`
	// ProviderTimes is "provider" when the times are the provider's own,
	// "gateway" when an older Gateway corrected them first.
	ProviderTimes string `json:"provider_times,omitempty"`
	// Recovery tells what is missing from Words (see Recovery).
	Recovery *BatchRecovery `json:"recovery,omitempty"`
	Kept
	Metrics
}

// Kept names the saved provider request whose answer an outcome comes from
// (see ProviderRequest). When Ruby could not save it beforehand, Request
// carries it on one outcome of the request, to be saved with it.
type Kept struct {
	TranscriptionRequestID int64            `json:"transcription_request_id,omitempty"`
	Request                *ProviderRequest `json:"provider_request,omitempty"`
}

// ProviderRequest is one provider request and its HTTP 2xx answer, saved
// with Ruby before the answer is used, once for every batch it carried.
// Leases are those batches in the order of the request. An answer that
// could be read keeps its pieces (Response) and the text that could not be
// given to one recording (Unplaced); one that could not be read is kept as
// received (Unusable).
type ProviderRequest struct {
	Leases           []RequestLease   `json:"leases"`
	DispatchID       string           `json:"dispatch_id,omitempty"`
	GatewayRequestID string           `json:"gateway_request_id,omitempty"`
	Model            string           `json:"model,omitempty"`
	RequestMS        int64            `json:"request_ms"`
	Parts            []SavedPart      `json:"parts"`
	Response         *SavedTranscript `json:"response,omitempty"`
	Unplaced         []UnplacedWord   `json:"unplaced,omitempty"`
	Unusable         *UnusableAnswer  `json:"unusable,omitempty"`
	// Recovery is what was made of an answer that was not whole. Response
	// stays as received.
	Recovery *Recovery `json:"recovery,omitempty"`
	// Exchange is recorded beside the answer: times, statuses and the check
	// that refused it.
	Exchange *audioanalysis.Exchange `json:"exchange,omitempty"`
	// AnswerGzip is the answer behind Response, as received (see Transcript).
	AnswerGzip string `json:"answer_gzip,omitempty"`
}

type RequestLease struct {
	ID    int64  `json:"id"`
	Token string `json:"lease_token"`
}

// SavedPart is a part of a saved request: where it lay on the audio sent and
// in its source, and the batch it belongs to (its place in the request).
type SavedPart struct {
	Batch         int   `json:"batch"`
	SentStartMS   int64 `json:"sent_start_ms"`
	SentEndMS     int64 `json:"sent_end_ms"`
	SourceStartMS int64 `json:"source_start_ms"`
	SourceEndMS   int64 `json:"source_end_ms"`
}

// SavedTranscript is the provider's answer as the Gateway passed it on.
type SavedTranscript struct {
	Pieces        []Piece `json:"pieces"`
	NoSpeech      bool    `json:"no_speech"`
	ProviderTimes string  `json:"provider_times"`
	ProviderState string  `json:"provider_state,omitempty"`
}

// UnplacedWord is text of a shared request that may belong to any batch
// from Batches[0] to Batches[1] (places in the request). It is kept once,
// with the request, and given to none of them.
type UnplacedWord struct {
	Word
	Batches [2]int `json:"batches"`
}

// UnusableAnswer is an HTTP 2xx answer that could not be used, as received.
type UnusableAnswer struct {
	ProviderStatus int    `json:"provider_status"`
	FailureCode    string `json:"failure_code"`
	Body           string `json:"body"`
}

// SavedResponse is a saved answer given back with a batch leased again.
// Position is the batch's place in the request of BatchCount batches.
type SavedResponse struct {
	ID               int64           `json:"id"`
	Position         int             `json:"position"`
	BatchCount       int             `json:"batch_count"`
	GatewayRequestID string          `json:"gateway_request_id,omitempty"`
	Model            string          `json:"model,omitempty"`
	RequestMS        int64           `json:"request_ms"`
	Parts            []SavedPart     `json:"parts"`
	Response         SavedTranscript `json:"response"`
}

type Failure struct {
	Reason            string     `json:"reason"`
	Retryable         bool       `json:"retryable"`
	Quota             bool       `json:"quota"`
	RetryAt           *time.Time `json:"retry_at,omitempty"`
	MaximumAudioMS    int64      `json:"maximum_audio_ms,omitempty"`
	Source            string     `json:"failure_source,omitempty"`
	Class             string     `json:"failure_class,omitempty"`
	GatewayStatus     int        `json:"gateway_status,omitempty"`
	ProviderStatus    int        `json:"provider_status,omitempty"`
	ProviderRPCStatus string     `json:"provider_rpc_status,omitempty"`
	// Exchange is set for a request the provider refused or left without a
	// usable answer: nothing else records when it was sent.
	Exchange *audioanalysis.Exchange `json:"exchange,omitempty"`
	// Replacement is set when the request was too large: the batch's ranges
	// planned again into batches of the size that fits.
	Replacement []audio.RecognitionBatch `json:"replacement,omitempty"`
	// Recovery is set when the answer had no usable text for the batch.
	Recovery *BatchRecovery `json:"recovery,omitempty"`
	Kept
	Metrics
}

// Dispatch is a group of batches sent in one provider request. The
// Scheduler only groups batches of one organization member, and each keeps
// its own lease and outcome.
type Dispatch struct {
	ID      string
	Batches []Job
}

// Lease asks Ruby for ready batches. Ruby only locks and returns them;
// grouping, order and timing are decided here.
type Lease struct {
	Limit    int    `json:"limit"`
	PerOwner int    `json:"per_owner"`
	Order    string `json:"order"`
}

// Permit is Ruby's answer for one batch: permitted; unavailable when the
// lease or source is gone; rejected when the organization's allocation
// refuses it. Ruby has already finished an unavailable or rejected batch,
// so nothing is reported for it.
type Permit struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	// RetryAt comes with status deferred: the organization's allocation
	// recovers then. The batch is reported as a wait, keeping its attempt.
	RetryAt *time.Time `json:"retry_at,omitempty"`
}

// allocationWait is the report for a batch deferred by the allocation.
func allocationWait(retryAt time.Time) Failure {
	at := retryAt.UTC()
	return Failure{Reason: "analysis_limit", Source: "mitsubachi", Quota: true, Retryable: true, RetryAt: &at}
}

// Report is the outcome of one batch: completed with a Result, failed with
// a Failure, or released unused (it goes back without using an attempt).
type Report struct {
	ID      int64  `json:"id"`
	Token   string `json:"lease_token"`
	Outcome string `json:"outcome"`
	Payload any    `json:"payload,omitempty"`
}

type Queue interface {
	LeaseBatches(context.Context, Lease) ([]Job, error)
	PermitBatches(context.Context, []Job) ([]Permit, error)
	ReportBatches(context.Context, []Report) error
	// RecordRequest saves a provider request and its answer (see
	// ProviderRequest) and returns its id.
	RecordRequest(context.Context, ProviderRequest) (int64, error)
}

// RenderedBatch carries the sent timeline as measured alongside the PCM
// activity measured on the original timeline. Parts keep their sources.
type RenderedBatch struct {
	Audio    []byte
	Parts    []Part
	Activity []Activity
}

func (b RenderedBatch) DurationMS() int64 {
	return b.Parts[len(b.Parts)-1].EndMS
}

type Media interface {
	RenderTranscriptionBatch(context.Context, []Part, audio.PlaybackSpeed) (RenderedBatch, error)
}

type Gateway interface {
	// TranscribeBatch sends the rendered audio; parts are on its timeline.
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

// errFinished marks a batch Ruby already finished or took back while
// permitting it. There is nothing left to report for it.
var errFinished = errors.New("transcription batch is no longer leased")

// errAllocation marks a batch waiting for its organization's allocation.
var errAllocation = errors.New("organization AI allocation used up")

// reports collects the outcomes of one dispatch, which are saved in one call.
type reports struct {
	started    time.Time
	list       []Report
	quotaUntil time.Time
}

// add records the outcome of one batch. Ruby owns the next execution time.
func (r *reports) add(job Job, result Result, failure Failure, runErr error) {
	if errors.Is(runErr, errFinished) {
		return
	}
	if runErr == nil {
		result.ElapsedMS = time.Since(r.started).Milliseconds()
		r.list = append(r.list, Report{ID: job.ID, Token: job.Token, Outcome: "completed", Payload: result})
		return
	}
	failure = schedule(failure, job.Attempt)
	failure.ElapsedMS = time.Since(r.started).Milliseconds()
	// Only a provider quota stops the scheduler; an organization's allocation
	// concerns that organization alone.
	if failure.Quota && failure.Reason != "analysis_limit" && failure.RetryAt != nil && failure.RetryAt.After(r.quotaUntil) {
		r.quotaUntil = *failure.RetryAt
	}
	r.list = append(r.list, Report{ID: job.ID, Token: job.Token, Outcome: "failed", Payload: failure})
	slog.Info("audio batch deferred or failed", "organization_id", job.OrganizationID,
		"audio_job_id", job.JobID, "batch_id", job.ID, "provider", "gemini_transcribe",
		"dispatch_id", failure.DispatchID, "reason", failure.Reason, "quota_wait", failure.Quota,
		"retry_scheduled", failure.RetryAt != nil)
}

func (m *Metrics) addUsage(usage Metrics) {
	m.RequestCount += usage.RequestCount
	m.EstimatedInputTokens = sumTokens(m.EstimatedInputTokens, usage.EstimatedInputTokens)
	m.InputTokens = sumTokens(m.InputTokens, usage.InputTokens)
	m.OutputTokens = sumTokens(m.OutputTokens, usage.OutputTokens)
}

func sumTokens(a, b *int) *int {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	total := *a + *b
	return &total
}

// save stores every outcome of a dispatch in one call. A transport timeout
// does not tell whether Ruby committed; saving the same outcomes again does
// not rerun inference, and a lease already finished is simply skipped.
func (w Worker) save(ctx context.Context, r *reports) error {
	if len(r.list) == 0 {
		return nil
	}
	var err error
	for range 2 {
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		err = w.Queue.ReportBatches(save, r.list)
		cancel()
		if err == nil {
			return nil
		}
	}
	return err
}

// runAlone sends one batch in its own provider request.
func (w Worker) runAlone(ctx context.Context, job Job, r *reports) {
	work, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	result, failure, runErr := w.process(work, job)
	r.add(job, result, failure, runErr)
}

// permit asks Ruby whether the batches may still be sent. It returns the
// permitted ones; the others were finished by Ruby. When Ruby cannot be
// asked, every batch gets the same retryable failure.
func (w Worker) permit(ctx context.Context, jobs []Job, r *reports) []Job {
	answers, err := w.Queue.PermitBatches(ctx, jobs)
	if err == nil && len(answers) != len(jobs) {
		err = errors.New("permit answers do not match the batches")
	}
	if err != nil {
		for _, job := range jobs {
			r.add(job, Result{}, permitFailure(err, job.Attempt), err)
		}
		return nil
	}
	permitted := jobs[:0:0]
	for i, job := range jobs {
		if answers[i].ID == job.ID && answers[i].Status == "permitted" {
			permitted = append(permitted, job)
			continue
		}
		if answers[i].ID == job.ID && answers[i].Status == "deferred" && answers[i].RetryAt != nil {
			r.add(job, Result{}, allocationWait(*answers[i].RetryAt), errAllocation)
			continue
		}
		slog.Info("audio batch not permitted", "organization_id", job.OrganizationID, "audio_job_id", job.JobID,
			"batch_id", job.ID, "status", answers[i].Status, "reason", answers[i].Reason)
	}
	return permitted
}

func (w Worker) process(ctx context.Context, job Job) (Result, Failure, error) {
	if err := validateJob(job); err != nil {
		return Result{}, Failure{Reason: "invalid_batch"}, err
	}
	parts, _ := combine([]Job{job})
	// Ask before rendering and uploading the audio. A batch that has to wait
	// goes back to the queue with its recovery time, and other jobs run.
	if checker, ok := w.Gateway.(QuotaChecker); ok {
		if err := checker.CheckBatchQuota(ctx, estimatedSentMS(parts, job.AudioSpeed)); err != nil {
			return Result{}, job.gatewayFailure(err, 0), err
		}
	}
	rendering := time.Now()
	rendered, err := w.Media.RenderTranscriptionBatch(ctx, parts, job.AudioSpeed)
	renderMS := time.Since(rendering).Milliseconds()
	if err != nil {
		// Decoding the same stored sources fails the same way again. Only an
		// interrupted worker (shutdown or timeout) is worth another attempt.
		return Result{}, Failure{Reason: "prepare_failed", Class: audioanalysis.ClassInternal, Retryable: ctx.Err() != nil, RetryAt: backoff(job.Attempt), Metrics: Metrics{RenderMS: renderMS}}, err
	}
	if rendered.DurationMS() > MaximumMS-1000 {
		return Result{}, job.renderedTooLong(rendered.DurationMS()), errors.New("rendered recognition audio exceeds batch limit")
	}
	answers, err := w.Queue.PermitBatches(ctx, []Job{job})
	if err == nil && (len(answers) != 1 || answers[0].ID != job.ID) {
		err = errors.New("permit answer does not match the batch")
	}
	if err != nil {
		return Result{}, permitFailure(err, job.Attempt), err
	}
	if answers[0].Status == "deferred" && answers[0].RetryAt != nil {
		return Result{}, allocationWait(*answers[0].RetryAt), errAllocation
	}
	if answers[0].Status != "permitted" {
		return Result{}, Failure{}, errFinished
	}
	if !audible(rendered.Activity) {
		return Result{Quiet: true, Timeline: timeline(rendered.Parts, parts, 0), RequestMS: rendered.DurationMS(),
			Metrics: Metrics{RenderMS: renderMS}}, Failure{}, nil
	}
	transcribing := time.Now()
	transcript, err := w.transcribeRendered(ctx, parts, rendered)
	transcript.TranscribeMS = time.Since(transcribing).Milliseconds()
	sentMS := rendered.DurationMS()
	transcript.sent(err, sentMS, sentMS)
	transcript.PlaybackMetrics.Add(job.AudioSpeed, job.DurationMS, sentMS)
	transcript.RenderMS = renderMS
	jobs := []Job{job}
	if err != nil {
		fail := job.gatewayFailure(err, sentMS)
		fail.RenderMS, fail.TranscribeMS = renderMS, transcript.TranscribeMS
		fail.SentAudioMS, fail.RequestAudioMS = transcript.SentAudioMS, transcript.RequestAudioMS
		fail.PlaybackMetrics = transcript.PlaybackMetrics
		fail.Kept = w.keepUnusable(ctx, "", jobs, rendered.Parts, parts, sentMS, err).of(job, jobs)
		return Result{}, fail, err
	}
	// One batch is one recording: every piece is its own.
	placed := interpret(transcript, rendered.Parts, parts, 1, sentMS)
	kept := w.keep(ctx, "", jobs, rendered.Parts, parts, sentMS, transcript, placed)
	if fail, ok := placed.missing(0, transcript); ok {
		fail.Metrics, fail.Kept = transcript.Metrics, kept.of(job, jobs)
		return Result{}, fail, errMissing
	}
	result := placed.result(0, transcript, rendered.Parts, parts, sentMS)
	result.Kept = kept.of(job, jobs)
	return result, Failure{}, nil
}

func audible(activity []Activity) bool {
	for _, part := range activity {
		if part.Audible {
			return true
		}
	}
	return false
}

// validateJob checks Go's own plan as Ruby stored it: ranges of one source,
// in order on the batch's timeline from 0, back to back or with a pause that
// job.plannedPause knows.
func validateJob(job Job) error {
	if !job.AudioSpeed.Valid() || !job.MaximumPauseMS.Valid() || job.DurationMS <= 0 || job.DurationMS >= MaximumMS || len(job.Parts) == 0 || job.SourcePath == "" {
		return errors.New("invalid transcription batch duration")
	}
	var end, source int64
	for _, part := range job.Parts {
		if gap := part.StartMS - end; (gap != 0 && (end == 0 || !job.plannedPause(gap, part.SourceStartMS-source))) || part.EndMS <= part.StartMS || part.SourceStartMS < source ||
			part.SourceEndMS-part.SourceStartMS != part.EndMS-part.StartMS {
			return errors.New("invalid transcription batch part")
		}
		end, source = part.EndMS, part.SourceEndMS
	}
	if end != job.DurationMS {
		return errors.New("invalid transcription batch end")
	}
	return nil
}

// plannedPause reports whether a plan puts pause between two ranges that are
// gap apart in the source. A worker that does not know the job's limit puts
// audio.PauseMS wherever there is one; its plans may still be waiting.
func (job Job) plannedPause(pause, gap int64) bool {
	return gap >= audio.PauseMS && (pause == job.MaximumPauseMS.Pause(gap) || pause == audio.PauseMS)
}

// gatewayFailure applies the shared classes (audioanalysis.QuotaWait,
// Transient) to a batch. Ruby follows the decision and only stores the
// schedule. A quota wait does not use an attempt; a transient failure retries
// after a capped exponential backoff, bounded by MaximumAttempts: no answer,
// or a provider failure. Anything else stops at once, an HTTP 2xx answer that
// could not be used included (it is kept, see keepUnusable).
func gatewayFailure(err error, attempt int) Failure {
	fail := Failure{Reason: "connection_failed", Class: audioanalysis.ClassNetwork, Retryable: true, RetryAt: backoff(attempt)}
	var rejection *audioanalysis.GatewayError
	if !errors.As(err, &rejection) {
		return fail
	}
	status := rejection.Failure.GatewayStatus
	provider := rejection.Failure.ProviderStatus
	fromGemini := rejection.Failure.Source == "gemini"
	fail.Reason = rejection.Failure.Code
	fail.Source = rejection.Failure.Source
	fail.Class = audioanalysis.ClassOf(rejection.Failure)
	fail.GatewayStatus = status
	fail.ProviderStatus = provider
	fail.ProviderRPCStatus = rejection.Failure.ProviderRPCStatus
	fail.GatewayRequestID = rejection.Failure.RequestID
	fail.Model = rejection.Failure.Model
	fail.Exchange = rejection.Failure.Exchange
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

// permitFailure covers a permit Ruby could not answer. Refusals are
// answered per batch and finished by Ruby, so this is always transient.
func permitFailure(_ error, attempt int) Failure {
	return Failure{Reason: "analysis_permit_failed", Class: audioanalysis.ClassInternal, Retryable: true, RetryAt: backoff(attempt)}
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

// distribute gives each word to the file (part) it was spoken in. A file may
// be sent as several parts, its ranges for recognition. The Gateway has
// already corrected the provider's timing; this only places words. A timed
// word belongs to the part it overlaps most (a zero-length one to the part it
// falls in). An estimated word is placed only when its gap lies within parts
// of one file: otherwise the parts it may belong to are reported as
// ambiguous, and nothing of the provider's text is dropped silently.
