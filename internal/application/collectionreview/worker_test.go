package collectionreview

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

func TestValidateRequiresMatchingIDsAndEvidence(t *testing.T) {
	title := "新得到着案内"
	text := "次は新得です。"
	input := Input{Items: []Item{{ID: 41, Raw: "次は新徳です。"}, {ID: 42, Raw: "運賃の案内"}}}
	edit := Edit{ID: 41, Title: &title, Text: &text, Changes: []Change{{Before: "新徳", After: "新得", Reason: "別区間の行先と一致"}}}

	t.Run("keeps unedited items and context evidence", func(t *testing.T) {
		out := Result{Items: []Edit{edit, {ID: 42}}, Context: &GroupContext{
			Hypotheses: []ContextPoint{{Description: "同じ移動区間の案内", ItemIDs: []int64{41, 42}}},
		}}
		if err := Validate(input, out); err != nil {
			t.Fatal(err)
		}
		out.Context.Hypotheses[0].ItemIDs = []int64{999}
		if err := Validate(input, out); err == nil {
			t.Fatal("unrelated evidence was accepted")
		}
	})
	t.Run("rejects duplicate IDs, invented source spellings and paths", func(t *testing.T) {
		invalidTitle := "../新得"
		for _, out := range []Result{
			{Items: []Edit{edit, edit}},
			{Items: []Edit{edit, {ID: 999}}},
			{Items: []Edit{{ID: 41, Title: &invalidTitle}, {ID: 42}}},
			{Items: []Edit{{ID: 41, Text: &text, Changes: []Change{{Before: "架空", After: "新得", Reason: "推定"}}}, {ID: 42}}},
		} {
			if err := Validate(input, out); err == nil {
				t.Fatal("invalid plan was accepted")
			}
		}
	})
}

func TestValidateKeepsEachEditInsideItsCorrectedSegment(t *testing.T) {
	corrected := "次は新徳です。反対方向は帯広行きです。"
	revised := "次は新得です。反対方向は帯広行きです。"
	invented := revised + "乗り換えは不要です。"
	input := Input{Items: []Item{
		{ID: 41, Raw: "次が新徳です。反対方向は帯広行きです。", Corrected: &corrected},
		{ID: 42, Raw: "新得から発車します。乗り換えは不要です。"},
	}}
	edit := Edit{ID: 41, Text: &revised, Changes: []Change{
		{Before: "新徳", After: "新得", Reason: "次の区間の発車駅と一致"},
	}}
	if err := Validate(input, Result{Items: []Edit{edit, {ID: 42}}}); err != nil {
		t.Fatal(err)
	}
	for _, result := range []Result{
		{Items: []Edit{{ID: 42}, edit}},
		{Items: []Edit{{ID: 41, Text: &invented, Changes: edit.Changes}, {ID: 42}}},
		{Items: []Edit{{ID: 41, Text: &revised}, {ID: 42}}},
	} {
		if err := Validate(input, result); err == nil {
			t.Fatalf("accepted an ungrounded or reordered edit: %+v", result)
		}
	}
}

func TestWorkerRetriesStoredPlanWithoutCallingProviderAgain(t *testing.T) {
	input := Input{Items: []Item{{ID: 41, Raw: "案内"}}}
	output := Result{Items: []Edit{{ID: 41}}}
	store := &reviewStub{job: Job{ID: 1}, input: input, result: output, failApply: true}
	worker := Worker{Store: store, Files: store, AI: store}
	if _, err := worker.RunOne(context.Background()); err == nil || store.code != "review_apply_failed" {
		t.Fatalf("expected application error, got %v (%s)", err, store.code)
	}
	store.failApply = false
	if _, err := worker.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.requests != 1 || store.applies != 2 || store.code != "" {
		t.Fatalf("retry executed the wrong steps: %+v", store)
	}
}

type reviewStub struct {
	job       Job
	input     Input
	result    Result
	failApply bool
	requests  int
	applies   int
	code      string
}

func (s *reviewStub) Claim(context.Context) (*Job, error) { return &s.job, nil }

func (s *reviewStub) RenewLease(context.Context, Job) error { return nil }

func (s *reviewStub) ClaimCompanions(context.Context, Job, int) ([]Job, error) { return nil, nil }

func (s *reviewStub) Checkpoint(_ context.Context, _ Job, input Input, result Result) error {
	var inputErr, planErr error
	s.job.Input, inputErr = json.Marshal(input)
	s.job.Plan, planErr = json.Marshal(result)
	return errors.Join(inputErr, planErr)
}

func (s *reviewStub) SaveProgress(_ context.Context, _ Job, input Input, progress Progress, _, _ string, _ int) error {
	var err error
	s.job.Progress, err = json.Marshal(progress)
	s.job.Input, _ = json.Marshal(input)
	return err
}

func (s *reviewStub) RecordProviderPosts(_ context.Context, _ Job, _ string, _ []audioanalysis.ProviderPost) error {
	return nil
}

func (s *reviewStub) Finish(_ context.Context, _ Job, code string, _ error) error {
	s.code = code
	return nil
}

func (s *reviewStub) CollectionInput(context.Context, Job) (Input, error) { return s.input, nil }

func (s *reviewStub) ReviewCollection(context.Context, Input) (Result, error) {
	s.requests++
	return s.result, nil
}

func (s *reviewStub) ApplyCollection(context.Context, Job) error {
	s.applies++
	if s.failApply {
		return errors.New("could not apply the plan")
	}
	return nil
}

type stageProvider func(Input) (Result, error)

func (p stageProvider) ReviewCollection(_ context.Context, input Input) (Result, error) {
	return p(input)
}

func TestTwoStageCollectionKeepsSuccessfulFilesAndResumesNaming(t *testing.T) {
	input := Input{Snapshot: "one", Items: []Item{
		{ID: 11, Position: 1, Raw: "新徳"},
		{ID: 12, Position: 2, Raw: "案内"},
	}}
	store := &reviewStub{job: Job{ID: 2, TwoStage: true}, input: input}
	summary := "要約"
	formatted := "本文"
	calls := 0
	worker := Worker{Store: store, Files: store, AI: stageProvider(func(request Input) (Result, error) {
		calls++
		switch calls {
		case 1:
			if request.Stage != "syntax" || len(request.Items) != 2 {
				t.Fatalf("syntax did not receive the complete collection: %+v", request)
			}
			return Result{Items: []Edit{{ID: 11, Changes: []Change{{Before: "新徳", After: "新得", Reason: "時系列の文脈"}}}, {ID: 12}}}, nil
		case 2:
			if request.Stage != "organization" || len(request.Items) != 2 || request.Items[0].Corrected == nil || *request.Items[0].Corrected != "新得" {
				t.Fatalf("organization did not receive the corrected text: %+v", request)
			}
			return Result{Items: []Edit{{ID: 11, Summary: &summary, Formatted: &formatted}}}, nil
		case 3, 4:
			if request.Stage != "organization" || len(request.Items) != 1 || request.Items[0].ID != 12 {
				t.Fatalf("requested an already completed result: %+v", request)
			}
			if calls == 3 {
				return Result{}, errors.New("temporary provider error")
			}
			return Result{Items: []Edit{{ID: 12, Summary: &summary, Formatted: &formatted}}}, nil
		default:
			t.Fatalf("unexpected request: %+v", request)
			return Result{}, nil
		}
	})}
	if _, err := worker.RunOne(t.Context()); err == nil || store.applies != 0 {
		t.Fatalf("expected a failed naming request without applying: %v", err)
	}
	if _, err := worker.RunOne(t.Context()); err != nil || store.applies != 1 || calls != 4 {
		t.Fatalf("resume failed: calls=%d applies=%d err=%v", calls, store.applies, err)
	}
	var result Result
	if err := json.Unmarshal(store.job.Plan, &result); err != nil || len(result.Items) != 2 ||
		result.Items[0].Text == nil || *result.Items[0].Text != "新得" {
		t.Fatalf("invalid merged result: %+v %v", result, err)
	}
}
