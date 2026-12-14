package audioanalysis

import (
	"context"
	"errors"
	"testing"
)

type summaryQueue struct {
	authorized bool
	permitted  bool
	completed  bool
	dispatched bool
}

func (q *summaryQueue) ClaimAnalysis(context.Context) (*Job, error) {
	return &Job{ID: 1, Operation: "summary", Transcription: "Platform one."}, nil
}

func (q *summaryQueue) PermitAnalysis(context.Context, Job) error {
	q.permitted = true
	if !q.authorized {
		return errors.New("permission revoked")
	}
	return nil
}

func (q *summaryQueue) CompleteAnalysis(_ context.Context, _ Job, result any) error {
	q.completed = result.(Summary).Summary == "Platform announcement."
	return nil
}

func (q *summaryQueue) FailAnalysis(_ context.Context, _ Job, dispatched bool, _ Failure) error {
	q.dispatched = dispatched
	return nil
}

type fakeSummaryGateway struct {
	calls int
}

func (g *fakeSummaryGateway) Transcribe(context.Context, []byte) (Transcript, error) {
	return Transcript{}, errors.New("summary must not send any MP3")
}

func (g *fakeSummaryGateway) Summarize(_ context.Context, transcript string, _ []SpeechSegment) (Summary, error) {
	g.calls++
	if transcript != "Platform one." {
		return Summary{}, errors.New("summary must receive the persisted transcript")
	}
	return Summary{Summary: "Platform announcement."}, nil
}

func TestSummaryRequiresPermissionBeforeCallingTheGateway(t *testing.T) {
	queue := &summaryQueue{}
	gateway := &fakeSummaryGateway{}
	worker := Worker{Queue: queue, Gateway: gateway}
	claimed, err := worker.RunOne(t.Context())
	if !claimed || err == nil || !queue.permitted || queue.dispatched || gateway.calls != 0 {
		t.Fatalf("revoked request: claimed=%v, err=%v, calls=%d", claimed, err, gateway.calls)
	}

	queue.authorized = true
	claimed, err = worker.RunOne(t.Context())
	if !claimed || err != nil || gateway.calls != 1 || !queue.completed {
		t.Fatalf("authorized request: claimed=%v, err=%v, calls=%d", claimed, err, gateway.calls)
	}
}
