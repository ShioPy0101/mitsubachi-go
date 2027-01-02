package collectionreview

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

func TestValidateRequiresMatchingIDsAndEvidence(t *testing.T) {
	title := "新得到着案内"
	text := "次は新得です。"
	input := Input{Items: []Item{{ID: 41, Raw: "次は新徳です。"}, {ID: 42, Raw: "運賃の案内"}}}
	edit := Edit{ID: 41, Title: &title, Text: &text, Changes: []Change{{Before: "新徳", After: "新得"}}}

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
			{Items: []Edit{{ID: 41, Text: &text, Changes: []Change{{Before: "架空", After: "新得"}}}, {ID: 42}}},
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
		{Before: "新徳", After: "新得"},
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
	if _, err := worker.Dispatch(context.Background(), []*Job{{ID: store.job.ID, Plan: store.job.Plan, Input: store.job.Input}}); err == nil || store.code != "review_apply_failed" {
		t.Fatalf("expected application error, got %v (%s)", err, store.code)
	}
	store.failApply = false
	if _, err := worker.Dispatch(context.Background(), []*Job{{ID: store.job.ID, Plan: store.job.Plan, Input: store.job.Input}}); err != nil {
		t.Fatal(err)
	}
	if store.requests != 1 || store.applies != 2 || store.code != "" {
		t.Fatalf("retry executed the wrong steps: %+v", store)
	}
}

func TestASingleRequestReviewKeepsAnUnusableAnswerAndDoesNotAskAgain(t *testing.T) {
	store := &reviewStub{job: Job{ID: 1}, input: Input{Items: []Item{{ID: 41, Raw: "案内"}}},
		err: &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gemini", Code: "provider_invalid_json",
			Class: audioanalysis.ClassProviderContract, GatewayStatus: 422, ProviderStatus: 200, ProviderResponse: "not json"}}}
	worker := Worker{Store: store, Files: store, AI: store}
	if _, err := worker.Dispatch(context.Background(), []*Job{{ID: 1}}); err == nil {
		t.Fatal("expected the provider failure")
	}
	if store.requests != 1 || store.code != "review_provider_failed" || len(store.answers) != 1 || store.answers[0].ProviderResponse != "not json" ||
		audioanalysis.Transient(store.err) {
		t.Fatalf("requests=%d code=%s answers=%+v", store.requests, store.code, store.answers)
	}
}

type reviewStub struct {
	computations []string
	job          Job
	input        Input
	result       Result
	failApply    bool
	requests     int
	applies      int
	code         string
	answers      []audioanalysis.Failure
	err          error
}

func (s *reviewStub) RenewLease(context.Context, Job) error { return nil }

func (s *reviewStub) Checkpoint(_ context.Context, _ Job, input Input, result Result) error {
	var inputErr, planErr error
	s.job.Input, inputErr = json.Marshal(input)
	s.job.Plan, planErr = json.Marshal(result)
	return errors.Join(inputErr, planErr)
}

func (s *reviewStub) SaveProgress(_ context.Context, _ Job, input Input, progress Progress, _ StageRecord) error {
	var err error
	s.job.Progress, err = json.Marshal(progress)
	s.job.Input, _ = json.Marshal(input)
	return err
}

func (s *reviewStub) RecordProviderResponse(_ context.Context, _ Job, _ string, failure audioanalysis.Failure) error {
	s.answers = append(s.answers, failure)
	return nil
}

func (s *reviewStub) RecordComputations(_ context.Context, _ Job, stage, requestID string, computations []audioanalysis.Computation) error {
	for _, computation := range computations {
		s.computations = append(s.computations, stage+" "+requestID+" "+string(computation))
	}
	return nil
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
	return s.result, s.err
}

func (s *reviewStub) ApplyCollection(context.Context, Job) error {
	s.applies++
	if s.failApply {
		return errors.New("could not apply the plan")
	}
	return nil
}

func TestNormalizeKeepsASingleRequestReviewInsteadOfRejectingIt(t *testing.T) {
	input := Input{Items: []Item{{ID: 1, Raw: "あい あい"}, {ID: 2, Raw: "うえお"}}, Destinations: []Destination{{ID: 5}}}
	unlisted := int64(9)
	long := strings.Repeat("長", 100)
	result := normalize(input, Result{
		Folder: ptr("."), DestinationID: &unlisted,
		Context: &GroupContext{Observations: []ContextPoint{{Description: "x", ItemIDs: []int64{1, 77}}, {Description: "y", ItemIDs: []int64{77}}}},
		Items: []Edit{
			// The first result of item 2 is kept; "あい" is ambiguous, "うえ" applies.
			{ID: 2, Title: &long, Changes: []Change{{Before: "うえ", After: "上"}}},
			{ID: 2, Title: ptr("二度目")},
			{ID: 1, Changes: []Change{{Before: "あい", After: "愛"}}},
		},
	}, 1)
	if err := Validate(input, result); err != nil {
		t.Fatal(err)
	}
	if result.Folder != nil || result.DestinationID != nil || len(result.Context.Observations) != 1 ||
		result.Items[0].Text != nil || *result.Items[1].Text != "上お" || len(*result.Items[1].Title) != maxNameBytes {
		t.Fatalf("unexpected: %+v", result)
	}
}
