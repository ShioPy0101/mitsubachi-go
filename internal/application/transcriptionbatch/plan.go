package transcriptionbatch

import (
	"context"
	"errors"
	"log/slog"
	"math"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// Submission is a batch submission whose recordings are ready (Ruby decides
// when: all of them, or those that did not stall) and not planned yet. The
// limits are those of the organization's policy when it was started.
type Submission struct {
	ID                   int64                 `json:"id"`
	OrganizationID       int64                 `json:"organization_id"`
	RequestMaxAudioMS    int64                 `json:"request_max_audio_ms"`
	RequestMaxRecordings int                   `json:"request_max_recordings"`
	Recordings           []SubmissionRecording `json:"recordings"`
}

type SubmissionRecording struct {
	JobID          int64               `json:"job_id"`
	AudioSpeed     audio.PlaybackSpeed `json:"audio_speed"`
	MaximumPauseMS audio.PauseLimit    `json:"maximum_pause_ms"`
	Batches        []SubmissionBatch   `json:"batches"`
}

type SubmissionBatch struct {
	ID int64 `json:"id"`
	audio.RecognitionBatch
}

// SubmissionPlan says how the batches it was made from (BatchIDs) are sent
// instead: one group a provider request.
type SubmissionPlan struct {
	BatchIDs []int64          `json:"batch_ids"`
	Groups   [][]PlannedBatch `json:"groups"`
}

type PlannedBatch struct {
	JobID int64 `json:"job_id"`
	audio.RecognitionBatch
}

// SubmissionQueue is implemented by a Queue that serves batch submissions.
// The plan is stored by Ruby before anything is leased from it, so a worker
// that stops leaves either no plan (it is made again) or a whole one.
type SubmissionQueue interface {
	// ClaimSubmission returns a submission to plan, or nil.
	ClaimSubmission(context.Context) (*Submission, error)
	SaveSubmissionPlan(context.Context, int64, SubmissionPlan) error
	// LeaseRequests leases the batches of up to limit planned requests. The
	// batches of one request share SubmissionID and DispatchGroup.
	LeaseRequests(ctx context.Context, limit int) ([]Job, error)
}

// maximumPlanMS is the audio one request may carry on the original
// timeline, with a second kept for MP3 framing.
const maximumPlanMS = MaximumMS - 1000

// plan decides the fewest requests that carry a submission. Recordings of
// different speeds cannot share a request, so each speed is planned alone.
func (w Worker) plan(ctx context.Context, submission Submission) SubmissionPlan {
	var plan SubmissionPlan
	var speeds []audio.PlaybackSpeed
	bySpeed := map[float64][]audio.Recording{}
	for _, recording := range submission.Recordings {
		speed := recording.AudioSpeed
		if _, ok := bySpeed[speed.Value()]; !ok {
			speeds = append(speeds, speed)
		}
		var ranges [][2]int64
		for _, batch := range recording.Batches {
			plan.BatchIDs = append(plan.BatchIDs, batch.ID)
			ranges = append(ranges, audio.SourceRanges(batch.Parts)...)
		}
		bySpeed[speed.Value()] = append(bySpeed[speed.Value()], audio.Recording{ID: recording.JobID, Ranges: joinTouching(ranges), Pauses: recording.MaximumPauseMS})
	}
	maximum := min(submission.RequestMaxAudioMS, maximumPlanMS)
	for _, speed := range speeds {
		for _, request := range audio.PackRecordings(bySpeed[speed.Value()], w.admissible(ctx, maximum, speed), submission.RequestMaxRecordings, GroupPaddingMS) {
			group := make([]PlannedBatch, len(request))
			for i, batch := range request {
				group[i] = PlannedBatch{JobID: batch.Recording, RecognitionBatch: batch.RecognitionBatch}
			}
			plan.Groups = append(plan.Groups, group)
		}
	}
	return plan
}

// admissible lowers the length of a request to what the provider quota can
// ever admit. A request above it would be refused and its recordings sent
// one by one, which costs the most requests. A quota that is only used up
// now does not matter: the plan is made for when it recovers.
func (w Worker) admissible(ctx context.Context, maximumMS int64, speed audio.PlaybackSpeed) int64 {
	checker, ok := w.Gateway.(QuotaChecker)
	if !ok {
		return maximumMS
	}
	var rejection *audioanalysis.GatewayError
	err := checker.CheckBatchQuota(ctx, speed.SentMS(maximumMS))
	if !errors.As(err, &rejection) || !splitOnRejection(err) || rejection.MaximumAudioMS <= 0 {
		return maximumMS
	}
	// The padding between recordings keeps its length at every speed, so the
	// bound on the original timeline is conservative.
	return min(maximumMS, max(int64(math.Floor(float64(rejection.MaximumAudioMS)*speed.Value())), 1000))
}

// joinTouching joins ranges cut only because a request was full.
func joinTouching(ranges [][2]int64) [][2]int64 {
	var joined [][2]int64
	for _, r := range ranges {
		if n := len(joined); n > 0 && joined[n-1][1] == r[0] {
			joined[n-1][1] = r[1]
			continue
		}
		joined = append(joined, r)
	}
	return joined
}

// planSubmissions plans every submission that is ready. It stops at the
// first failure: the submission stays as it was and is asked for again.
func (w Worker) planSubmissions(ctx context.Context, queue SubmissionQueue) {
	for range maximumPlansPerTurn {
		submission, err := queue.ClaimSubmission(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("batch submission could not be read for planning")
			}
			return
		}
		if submission == nil {
			return
		}
		plan := w.plan(ctx, *submission)
		if err := queue.SaveSubmissionPlan(ctx, submission.ID, plan); err != nil {
			slog.Warn("batch submission plan was not saved", "organization_id", submission.OrganizationID, "submission_id", submission.ID)
			return
		}
		slog.Info("batch submission planned", "organization_id", submission.OrganizationID, "submission_id", submission.ID,
			"recording_count", len(submission.Recordings), "batch_count", len(plan.BatchIDs), "request_count", len(plan.Groups))
	}
}

// maximumPlansPerTurn keeps a burst of submissions from delaying the
// requests that are ready to go. The rest are planned in the next turn.
const maximumPlansPerTurn = 10
