package transcriptionbatch

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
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
	ID             int64               `json:"id"`
	JobID          int64               `json:"job_id"`
	OrganizationID int64               `json:"organization_id"`
	MembershipID   int64               `json:"membership_id"`
	DurationMS     int64               `json:"duration_ms"`
	AudioSpeed     audio.PlaybackSpeed `json:"audio_speed"`
	Token          string              `json:"lease_token"`
	Attempt        int                 `json:"attempt"`
	Parts          []Part              `json:"parts"`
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
	// Estimated marks text the provider gave no usable timing: StartMS..EndMS
	// is the gap between its timed neighbours, not where it was spoken.
	Estimated    bool       `json:"estimated,omitempty"`
	SourceRanges [][2]int64 `json:"-"`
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
	Words []Word `json:"words"`
	// NoSpeech reports that Gemini completed the request and found no speech
	// in the whole batch. The Gateway client sets it from the checked words.
	NoSpeech bool `json:"no_speech"`
	Metrics
}

type PartResult struct {
	TimedSpansComplete bool                          `json:"timed_spans_complete,omitempty"`
	SegmentID          int64                         `json:"segment_id"`
	SourceStartMS      int64                         `json:"source_start_ms"`
	Text               string                        `json:"text"`
	Language           *string                       `json:"language"`
	Silence            bool                          `json:"silence"`
	Timestamps         []audioanalysis.SpeechSegment `json:"timestamps"`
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
	Class             string     `json:"failure_class,omitempty"`
	GatewayStatus     int        `json:"gateway_status,omitempty"`
	ProviderStatus    int        `json:"provider_status,omitempty"`
	ProviderRPCStatus string     `json:"provider_rpc_status,omitempty"`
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
}

// RenderedBatch carries the physical sent timeline alongside the PCM activity
// measured on the original timeline. Parts keep their source coordinates.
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

// addUsage adds the usage of an earlier provider request to the outcome
// reported last for a batch, so that a request is never left uncounted.
func (r *reports) addUsage(id int64, usage Metrics) {
	for i := len(r.list) - 1; i >= 0; i-- {
		if r.list[i].ID != id {
			continue
		}
		switch payload := r.list[i].Payload.(type) {
		case Result:
			payload.Metrics.addUsage(usage)
			r.list[i].Payload = payload
		case Failure:
			payload.Metrics.addUsage(usage)
			r.list[i].Payload = payload
		}
		return
	}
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
	// Ask before rendering and uploading the audio. A batch that has to wait
	// goes back to the queue with its recovery time, and other jobs run.
	if checker, ok := w.Gateway.(QuotaChecker); ok {
		if err := checker.CheckBatchQuota(ctx, estimatedSentMS(job.Parts, job.AudioSpeed)); err != nil {
			return Result{}, job.gatewayFailure(err, 0), err
		}
	}
	rendering := time.Now()
	rendered, err := w.Media.RenderTranscriptionBatch(ctx, job.Parts, job.AudioSpeed)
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
	var transcript Transcript
	hasAudio := false
	for _, part := range rendered.Activity {
		hasAudio = hasAudio || part.Audible
	}
	if hasAudio {
		transcribing := time.Now()
		transcript, err = w.transcribeRendered(ctx, job.Parts, rendered)
		transcript.TranscribeMS = time.Since(transcribing).Milliseconds()
		sentMS := rendered.DurationMS()
		transcript.sent(err, sentMS, sentMS)
		transcript.PlaybackMetrics.Add(job.AudioSpeed, job.DurationMS, sentMS)
		if err != nil {
			fail := job.gatewayFailure(err, sentMS)
			fail.RenderMS, fail.TranscribeMS = renderMS, transcript.TranscribeMS
			fail.SentAudioMS, fail.RequestAudioMS = transcript.SentAudioMS, transcript.RequestAudioMS
			fail.PlaybackMetrics = transcript.PlaybackMetrics
			return Result{}, fail, err
		}
	}
	transcript.RenderMS = renderMS
	// Every part of a batch comes from the job's one recording, so no word
	// can be ambiguous between recordings here.
	parts, _, err := distribute(job.Parts, oneRecording(job), rendered.Activity, transcript.Words, job.DurationMS)
	if err != nil {
		return Result{}, Failure{Reason: "distribute_failed", Class: audioanalysis.ClassInternal, Metrics: transcript.Metrics}, err
	}
	return Result{Parts: parts, Metrics: transcript.Metrics}, Failure{}, nil
}

func validateJob(job Job) error {
	if !job.AudioSpeed.Valid() || job.DurationMS <= 0 || job.DurationMS >= MaximumMS || len(job.Parts) == 0 {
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

// oneRecording gives every part of a single batch the same recording: Ruby
// plans each batch from one job, and a job transcribes one source.
func oneRecording(job Job) []int64 {
	recordings := make([]int64, len(job.Parts))
	for i := range recordings {
		recordings[i] = job.JobID
	}
	return recordings
}

// gatewayFailure applies the shared classes (audioanalysis.QuotaWait,
// Transient) to a batch. Ruby follows the decision and only stores the
// schedule. A quota wait does not use an attempt; a transient failure retries
// after a capped exponential backoff, bounded by MaximumAttempts: no answer,
// a provider failure, or an HTTP 2xx answer that could not be read. Anything
// else stops at once.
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

// neighbours are the parts on either side of a time in the padding.
func neighbours(parts []Part, at int64) []int {
	var found []int
	for i, part := range parts {
		if part.EndMS <= at && (i+1 == len(parts) || parts[i+1].StartMS > at) {
			found = append(found, i)
			if i+1 < len(parts) {
				found = append(found, i+1)
			}
		}
	}
	if len(found) == 0 && len(parts) > 0 {
		found = append(found, 0)
	}
	return found
}

// spreadEstimated lays a run of words without timing, which the Gateway
// gives the same gap between their timed neighbours, over that gap in text
// order, each by the length of its text. They stay estimated: this only
// keeps a long run (a response whose timing was lost) from all going to the
// one material that overlaps the gap most.
func spreadEstimated(words []Word) []Word {
	spread := append([]Word(nil), words...)
	for i := 0; i < len(spread); {
		if !spread[i].Estimated {
			i++
			continue
		}
		j := i + 1
		for j < len(spread) && spread[j].Estimated &&
			spread[j].StartMS == spread[i].StartMS && spread[j].EndMS == spread[i].EndMS {
			j++
		}
		var total int64
		for _, word := range spread[i:j] {
			total += int64(utf8.RuneCountInString(word.Text))
		}
		start, length := spread[i].StartMS, spread[i].EndMS-spread[i].StartMS
		if total > 0 && length > 0 && j-i > 1 {
			var seen int64
			for k := i; k < j; k++ {
				from := start + length*seen/total
				seen += int64(utf8.RuneCountInString(spread[k].Text))
				spread[k].StartMS, spread[k].EndMS = from, start+length*seen/total
			}
		}
		i = j
	}
	return spread
}

// nearest is the part of candidates closest to a word that overlaps none of
// them (ties go to the earlier part).
func nearest(parts []Part, candidates []int, word Word) int {
	best, distance := candidates[0], int64(-1)
	for _, i := range candidates {
		d := max(parts[i].StartMS-word.EndMS, word.StartMS-parts[i].EndMS, 0)
		if distance < 0 || d < distance {
			best, distance = i, d
		}
	}
	return best
}

// sameRecording reports whether the given parts all come from one recording.
func sameRecording(recordings []int64, indices []int) bool {
	for _, i := range indices {
		if recordings[i] != recordings[indices[0]] {
			return false
		}
	}
	return len(indices) > 0
}

// Keep natural pauses between words in a recognition piece while retaining
// the discontinuities between separately encoded pieces.
func groupedSourceRanges(parts []Part, segmentID int64, ranges [][2]int64) [][2]int64 {
	var grouped [][2]int64
	for _, part := range parts {
		if part.SegmentID != segmentID {
			continue
		}
		var bounds [2]int64
		for _, r := range ranges {
			left, right := max(r[0], part.SourceStartMS), min(r[1], part.SourceStartMS+part.EndMS-part.StartMS)
			if right <= left {
				continue
			}
			if bounds[1] == 0 {
				bounds = [2]int64{left, right}
			} else {
				bounds[0] = min(bounds[0], left)
				bounds[1] = max(bounds[1], right)
			}
		}
		if bounds[1] > bounds[0] {
			grouped = append(grouped, bounds)
		}
	}
	return audio.MergeSourceRanges(grouped)
}

// distribute gives each word to the material (file) it was spoken in. A
// material may be sent as several parts, its ranges for recognition, and
// recordings[i] names the recording part i comes from. The Gateway has
// already corrected the provider's timing; this only places words.
//
// Material boundaries are where a recording is stored, not where its speech
// stops, so a word that touches several materials of one recording is not a
// reason to ask the provider again: a timed word goes to the part it overlaps
// most (a zero-length one to the part it falls in), and a word without timing
// to the part its gap overlaps most, keeping its estimated mark so that its
// time and material are never taken as known. Only a word that may belong to
// more than one recording is not placed: the parts it touches are reported
// as ambiguous, and nothing of the provider's text is dropped silently.
func distribute(parts []Part, recordings []int64, activity []Activity, words []Word, duration int64) ([]PartResult, []bool, error) {
	if len(parts) != len(activity) || len(parts) != len(recordings) {
		return nil, nil, errors.New("missing audio activity")
	}
	words = spreadEstimated(words)
	perPart := make([][]Word, len(parts))
	ambiguous := make([]bool, len(parts))
	var previous int64
	blank, padded, quiet := 0, 0, 0
	for _, word := range words {
		if strings.TrimSpace(word.Text) == "" {
			blank++
			continue
		}
		word.StartMS = min(max(word.StartMS, previous, 0), duration)
		word.EndMS = min(max(word.EndMS, word.StartMS), duration)
		previous = word.StartMS
		var touched []int
		owner, overlap := -1, int64(-1)
		for i, part := range parts {
			start, end := max(word.StartMS, part.StartMS), min(word.EndMS, part.EndMS)
			inside := end > start || (word.StartMS == word.EndMS && word.StartMS >= part.StartMS &&
				(word.StartMS < part.EndMS || (i == len(parts)-1 && word.StartMS == part.EndMS)))
			if !inside {
				continue
			}
			touched = append(touched, i)
			// A boundary word belongs to the part with the greatest overlap.
			// Exact ties stay with the earlier part.
			if end-start > overlap {
				owner, overlap = i, end-start
			}
		}
		if len(touched) == 0 {
			// Only the padding between parts, where nothing was spoken: the
			// text is kept with a neighbour, but its time is not known.
			touched = neighbours(parts, word.StartMS)
			word.Estimated = true
			padded++
		}
		// Different recordings are separated in the rendered audio. A word
		// that may belong to either is not placed by whichever part happens
		// to overlap it most: a wrong recording would be a wrong transcript.
		if len(touched) > 1 && !sameRecording(recordings, touched) {
			for _, i := range touched {
				ambiguous[i] = true
			}
			continue
		}
		if owner < 0 {
			owner = nearest(parts, touched, word)
		}
		if !activity[owner].Audible {
			// The local energy check only skips sending all-quiet audio; it
			// does not overrule words the provider heard.
			quiet++
		}
		for _, i := range touched {
			part := parts[i]
			if part.SegmentID != parts[owner].SegmentID {
				continue
			}
			start, end := max(word.StartMS, part.StartMS), min(word.EndMS, part.EndMS)
			if end > start {
				word.SourceRanges = append(word.SourceRanges, [2]int64{part.SourceStartMS + start - part.StartMS, part.SourceStartMS + end - part.StartMS})
			}
		}
		word.StartMS = min(max(word.StartMS, parts[owner].StartMS), parts[owner].EndMS) - parts[owner].StartMS
		word.EndMS = max(min(word.EndMS, parts[owner].EndMS)-parts[owner].StartMS, word.StartMS)
		perPart[owner] = append(perPart[owner], word)
	}
	if blank > 0 || padded > 0 || quiet > 0 {
		slog.Info("transcription words normalized", "blank_words", blank, "padding_words", padded, "words_in_quiet_parts", quiet)
	}
	results := make([]PartResult, len(parts))
	for i, part := range parts {
		result := PartResult{SegmentID: part.SegmentID, SourceStartMS: part.SourceStartMS, TimedSpansComplete: true}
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
			// Preserve provider word times and piece mappings. Sentence grouping is
			// a presentation operation and must not erase individual timestamps.
			for _, word := range selected {
				result.Timestamps = append(result.Timestamps, audioanalysis.SpeechSegment{
					Start: float64(word.StartMS) / 1000, End: float64(word.EndMS) / 1000, Text: word.Text,
					SourceRanges: groupedSourceRanges(parts, part.SegmentID, word.SourceRanges), Estimated: word.Estimated,
				})
			}

		}
		results[i] = result
	}
	return results, ambiguous, nil
}
