package audiojobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// Materials makes the material files of recordings whose split sent only
// candidates. Silence alone cuts an announcement that pauses inside a
// sentence, so Ruby checks each boundary against the finished transcription.
// It settles most by rule; what it cannot is asked of the decision model
// here, once for a recording. The files are then encoded from the source, so
// a merged material keeps the pause between its candidates.
//
// Ruby owns every decision and its record. The worker carries the question
// and the answer and encodes what Ruby settled on.
type Materials struct {
	Queue    MaterialQueue
	Decider  BoundaryDecider
	Splitter audiosplit.Splitter
	Stage    func() (path string, cleanup func(), err error)
}

// MaterialJob is a lease on one recording. It has either Boundaries to ask
// about or, when nothing is left to decide, the Settled intervals.
type MaterialJob struct {
	ID          int64
	SourcePath  string
	Token       string
	BitrateKbps int
	Boundaries  []Boundary
	Settled     *Settled
}

// Settled is the final material boundaries on the source timeline, and how
// many of their files an earlier attempt already published.
type Settled struct {
	Intervals []audio.Interval
	Published int
}

// Boundary is one doubtful boundary, as Ruby words it for the decision model.
type Boundary struct {
	ID             int64   `json:"id"`
	Left           string  `json:"left"`
	Right          string  `json:"right"`
	Before         *string `json:"before"`
	After          *string `json:"after"`
	SilenceMS      int64   `json:"silence_ms"`
	UncertainTimes bool    `json:"uncertain_times"`
}

// BoundaryAnswer is what the Gateway answered, passed on to Ruby as it is, or
// the Failure that left the question unanswered.
type BoundaryAnswer struct {
	Decisions     json.RawMessage              `json:"decisions,omitempty"`
	Model         string                       `json:"model,omitempty"`
	RequestID     string                       `json:"gateway_request_id,omitempty"`
	ProviderPosts []audioanalysis.ProviderPost `json:"provider_posts,omitempty"`
	Failure       *audioanalysis.Failure       `json:"failure,omitempty"`
}

type BoundaryDecider interface {
	DecideBoundaries(ctx context.Context, boundaries []Boundary) (BoundaryAnswer, error)
}

type MaterialQueue interface {
	// ClaimMaterials leases a recording whose transcription has ended.
	ClaimMaterials(ctx context.Context) (*MaterialJob, error)
	// SettleBoundaries reports the answer and returns the final intervals.
	SettleBoundaries(ctx context.Context, job MaterialJob, answer BoundaryAnswer) (Settled, error)
	// PublishMaterials sends the next files; last ends the job. offset is the
	// number already published.
	PublishMaterials(ctx context.Context, job MaterialJob, offset int, segments []audiosplit.Segment, last bool, encodeMS int64) error
	FailMaterials(ctx context.Context, job MaterialJob) error
}

// decisionTimeout keeps the question well within Ruby's 15-minute lease.
const decisionTimeout = 3 * time.Minute

func (m Materials) RunOne(ctx context.Context) (bool, error) {
	claimCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	job, err := m.Queue.ClaimMaterials(claimCtx)
	cancel()
	if err != nil || job == nil {
		return false, err
	}
	runErr := m.process(ctx, *job)
	if runErr == nil {
		return true, nil
	}
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return true, errors.Join(runErr, m.Queue.FailMaterials(failCtx, *job))
}

func (m Materials) process(ctx context.Context, job MaterialJob) error {
	settled := job.Settled
	if settled == nil {
		answer := m.ask(ctx, job)
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := m.Queue.SettleBoundaries(ctx, job, answer)
		if err != nil {
			return err
		}
		settled = &result
	}
	if settled.Published < 0 || settled.Published > len(settled.Intervals) {
		return fmt.Errorf("published materials do not match the settled intervals")
	}
	dir, cleanup, err := m.Stage()
	if err != nil {
		return err
	}
	defer cleanup()
	plan := audiosplit.Plan{Intervals: settled.Intervals}
	offset := settled.Published
	parts := partition(plan.Intervals[offset:], job.BitrateKbps)
	if len(parts) == 0 {
		// Every file was published, but the answer to the last part was lost.
		return m.Queue.PublishMaterials(ctx, job, offset, nil, true, 0)
	}
	var encodeMS int64
	for i, part := range parts {
		if err := m.publish(ctx, job, dir, plan, offset, offset+len(part), i == len(parts)-1, &encodeMS); err != nil {
			return err
		}
		offset += len(part)
	}
	return nil
}

func (m Materials) publish(ctx context.Context, job MaterialJob, dir string, plan audiosplit.Plan, offset, end int, last bool, encodeMS *int64) error {
	ctx, cancel := context.WithTimeout(ctx, partTimeout)
	defer cancel()
	segments, err := timed(m.Splitter.Encode, encodeMS)(ctx, job.SourcePath, dir, plan, offset, end, job.BitrateKbps)
	defer discard(segments)
	if err != nil {
		return err
	}
	return m.Queue.PublishMaterials(ctx, job, offset, segments, last, *encodeMS)
}

// ask puts the doubtful boundaries to the decision model, once. No failure
// stops the job: Ruby then keeps the candidates as they are, which is what
// the split alone would have given. A used-up quota is not waited for either.
func (m Materials) ask(ctx context.Context, job MaterialJob) BoundaryAnswer {
	ctx, cancel := context.WithTimeout(ctx, decisionTimeout)
	defer cancel()
	answer, err := m.Decider.DecideBoundaries(ctx, job.Boundaries)
	if err == nil {
		return answer
	}
	failure := audioanalysis.Failure{Source: "mitsubachi", Code: "decision_failed"}
	var rejection *audioanalysis.GatewayError
	if errors.As(err, &rejection) {
		failure = rejection.Failure
	}
	failure.Class = audioanalysis.ClassOf(failure)
	slog.Info("boundary decision failed", "audio_job_id", job.ID, "failure_code", failure.Code, "failure_class", failure.Class)
	posts := failure.ProviderPosts
	failure.ProviderPosts = nil
	return BoundaryAnswer{Failure: &failure, ProviderPosts: posts, RequestID: failure.RequestID, Model: failure.Model}
}
