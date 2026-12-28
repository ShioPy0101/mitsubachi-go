package audiojobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// Materials makes the material files of recordings whose split sent only
// candidates. Silence alone cuts an announcement that pauses inside a
// sentence, so the collection review first judges the cuts the split marked
// (audio.Cut), in the request it makes anyway, and Ruby settles the final
// intervals from its answer; without an answer they are the candidates. The
// files are then encoded from the source, so a joined material keeps the
// pause between its candidates.
type Materials struct {
	Queue    MaterialQueue
	Splitter audiosplit.Splitter
	Stage    func() (path string, cleanup func(), err error)
}

// MaterialJob is a lease on one recording with settled intervals.
type MaterialJob struct {
	ID          int64
	SourcePath  string
	Token       string
	BitrateKbps int
	// Intervals are the final materials on the source timeline. Published is
	// how many of their files an earlier attempt already published.
	Intervals []audio.Interval
	Published int
}

type MaterialQueue interface {
	// ClaimMaterials leases a recording whose material intervals are settled.
	ClaimMaterials(ctx context.Context) (*MaterialJob, error)
	// PublishMaterials sends the next files; last ends the job. offset is the
	// number already published.
	PublishMaterials(ctx context.Context, job MaterialJob, offset int, segments []audiosplit.Segment, last bool, encodeMS int64) error
	FailMaterials(ctx context.Context, job MaterialJob) error
}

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
	if job.Published < 0 || job.Published > len(job.Intervals) {
		return fmt.Errorf("published materials do not match the settled intervals")
	}
	dir, cleanup, err := m.Stage()
	if err != nil {
		return err
	}
	defer cleanup()
	plan := audiosplit.Plan{Intervals: job.Intervals}
	offset := job.Published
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
