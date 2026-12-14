package audiojobs

import (
	"context"
	"errors"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

type SplitOptions struct {
	BitrateKbps          int     `json:"bitrate_kbps"`
	MinimumSilenceMS     int     `json:"minimum_silence_ms"`
	NoiseDB              float64 `json:"noise_db"`
	PaddingMS            int     `json:"padding_ms"`
	BrowserTranscription bool    `json:"browser_transcription"`
}

type Job struct {
	ID             int64
	OrganizationID int64
	SourcePath     string
	Token          string
	BrowserVAD     *audio.BrowserVAD
	SplitOptions   *SplitOptions
}

type Queue interface {
	Claim(ctx context.Context) (*Job, error)
	Generating(ctx context.Context, job Job) error
	Complete(ctx context.Context, job Job, segments []audiosplit.Segment) error
	Fail(ctx context.Context, job Job) error
}

type Worker struct {
	Queue    Queue
	Splitter audiosplit.Splitter
	Settings audiosplit.Settings
	Stage    func() (path string, cleanup func(), err error)
}

func (w Worker) RunOne(ctx context.Context) (bool, error) {
	claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	job, err := w.Queue.Claim(claimCtx)
	cancel()
	if err != nil || job == nil {
		return false, err
	}

	runErr := w.process(ctx, *job)
	if runErr == nil {
		return true, nil
	}
	// A canceled process still returns its lease so the job can fail promptly.
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return true, errors.Join(runErr, w.Queue.Fail(failCtx, *job))
}

func (w Worker) process(ctx context.Context, job Job) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	dir, cleanup, err := w.Stage()
	if err != nil {
		return err
	}
	defer cleanup()
	settings := w.Settings
	if options := job.SplitOptions; options != nil {
		settings.BitrateKbps = options.BitrateKbps
		settings.MinimumSilence = time.Duration(options.MinimumSilenceMS) * time.Millisecond
		settings.NoiseDB = options.NoiseDB
		settings.Padding = time.Duration(options.PaddingMS) * time.Millisecond
		if options.BrowserTranscription {
			settings.MaximumSegmentDuration = 299 * time.Second
		}
	}
	splitter := w.Splitter
	splitter.BeforeEncode = func(ctx context.Context) error { return w.Queue.Generating(ctx, job) }
	result, err := splitter.Split(ctx, job.SourcePath, dir, settings, job.BrowserVAD)
	if err != nil {
		return err
	}
	return w.Queue.Complete(ctx, job, result.Segments)
}
