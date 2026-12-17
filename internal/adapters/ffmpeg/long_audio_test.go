package ffmpeg_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/ffmpeg"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiojobs"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
)

// longQueue hands out one job and records what the worker sends.
type longQueue struct {
	t       *testing.T
	job     *audiojobs.Job
	parts   []int
	offsets []int
	staged  int64
	peak    int64
	started time.Time
}

func (q *longQueue) Claim(context.Context) (*audiojobs.Job, error) {
	job := q.job
	q.job = nil
	return job, nil
}
func (q *longQueue) Generating(context.Context, audiojobs.Job) error {
	q.t.Logf("detection finished after %s", time.Since(q.started).Round(time.Second))
	return nil
}
func (q *longQueue) receive(offset int, segments []audiosplit.Segment) {
	var bytes int64
	for _, segment := range segments {
		info, err := os.Stat(segment.Path)
		if err != nil {
			q.t.Fatal(err)
		}
		bytes += info.Size()
	}
	q.parts = append(q.parts, len(segments))
	q.offsets = append(q.offsets, offset)
	q.staged += bytes
	q.peak = max(q.peak, bytes)
}
func (q *longQueue) Append(_ context.Context, _ audiojobs.Job, offset int, segments []audiosplit.Segment) error {
	q.receive(offset, segments)
	return nil
}
func (q *longQueue) Complete(_ context.Context, _ audiojobs.Job, offset *int, segments []audiosplit.Segment) error {
	q.receive(*offset, segments)
	return nil
}
func (q *longQueue) Fail(context.Context, audiojobs.Job) error { return nil }

// TestALongRecordingSplitsInParts measures a real split of a long recording.
// Set MITSUBACHI_LONG_AUDIO to an absolute path (for example a 5-hour, 150 MB
// MP3) to run it.
func TestALongRecordingSplitsInParts(t *testing.T) {
	source := os.Getenv("MITSUBACHI_LONG_AUDIO")
	if source == "" {
		t.Skip("MITSUBACHI_LONG_AUDIO is not set")
	}
	queue := &longQueue{t: t, started: time.Now(), job: &audiojobs.Job{ID: 1, SourcePath: source, Token: "lease",
		SplitOptions: &audiojobs.SplitOptions{BitrateKbps: 96, MinimumSilenceMS: 500, NoiseDB: -35, PaddingMS: 150,
			MaximumDurationMS: (6 * time.Hour).Milliseconds(), MaximumSegments: 1000},
		Published: &audiojobs.Published{}}}
	tools := ffmpeg.MediaTools{FFmpeg: "ffmpeg", FFprobe: "ffprobe"}
	stage := t.TempDir()
	worker := audiojobs.Worker{Queue: queue, Splitter: audiosplit.Splitter{Media: tools},
		Settings: audiosplit.Settings{MinimumSpeech: 250 * time.Millisecond, BitrateKbps: 96, MaximumDuration: 2 * time.Hour, MaximumSegments: 100},
		Stage:    func() (string, func(), error) { return stage, func() {}, nil }}
	claimed, err := worker.RunOne(t.Context())
	if err != nil || !claimed {
		t.Fatalf("claimed=%t error=%v", claimed, err)
	}
	total := 0
	for _, count := range queue.parts {
		total += count
	}
	left, _ := os.ReadDir(stage)
	t.Logf("segments=%d parts=%v offsets=%v sent=%d MB largest part=%d MB staged files left=%d elapsed=%s",
		total, queue.parts, queue.offsets, queue.staged>>20, queue.peak>>20, len(left), time.Since(queue.started).Round(time.Second))
	if len(left) != 0 {
		t.Fatalf("staged files were left: %d", len(left))
	}
}
