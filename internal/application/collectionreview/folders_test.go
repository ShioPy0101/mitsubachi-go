package collectionreview

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

func placedStub(placement *Placement) *groupStub {
	stub := stationStub()
	input := stub.inputs[1]
	input.Placement = placement
	stub.inputs[1] = input
	return stub
}

func offered(whole bool) *Placement {
	return &Placement{Folders: []Folder{{ID: 5, Path: []string{"仕事", "会議"}}, {ID: 6, Path: []string{"私用"}}}, Whole: whole}
}

func TestFoldersAreSelectedWithoutAnotherRequestAndReachThePlan(t *testing.T) {
	stub := placedStub(offered(false))
	decide := stub.decide
	stub.decide = func(question StationQuestion) (StationAnswer, error) {
		answer, err := decide(question)
		// 99 was never offered, 77 is no material of this recording, a file has one folder
		// and only a recording that stays whole has an answer without a material.
		answer.Placements = &[]SelectedFolder{{ItemID: id(11), ID: id(5)}, {ItemID: id(11), ID: id(6)}, {ItemID: id(12)},
			{ItemID: id(77), ID: id(5)}, {ItemID: id(12), ID: id(99)}, {ID: id(5)}}
		return answer, err
	}
	if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
		t.Fatal(err)
	}
	if len(stub.questions) != 1 || len(stub.shared) != 1 {
		t.Fatalf("folders must not add a request: %d decisions, %d texts", len(stub.questions), len(stub.shared))
	}
	if question := stub.questions[0].Placement; question == nil || len(question.Folders) != 2 || question.Items == nil {
		t.Fatalf("placement: %+v", question)
	}
	if want := []SelectedFolder{{ItemID: id(11), ID: id(5)}, {ItemID: id(12)}}; !reflect.DeepEqual(*stub.plans[1].Placements, want) {
		t.Fatalf("plan: %+v", *stub.plans[1].Placements)
	}
}

func TestARecordingWithoutNamesOrTagsIsAskedAboutItsFolder(t *testing.T) {
	stub := unnamed(placedStub(offered(true)))
	stub.decide = func(question StationQuestion) (StationAnswer, error) {
		if question.Tagging != nil || !question.Placement.Whole || len(question.Placement.Items) != 2 {
			t.Fatalf("question: %+v", question)
		}
		return StationAnswer{Model: "gemini-decision-2", StationProgress: StationProgress{Skipped: skippedNoNames,
			Placements: &[]SelectedFolder{{ItemID: id(11), ID: id(6)}, {ID: id(5)}}}}, nil
	}
	if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
		t.Fatal(err)
	}
	if plan := stub.plans[1]; !reflect.DeepEqual(*plan.Placements, []SelectedFolder{{ID: id(5)}}) || plan.ProperNounsDecided {
		t.Fatalf("plan: %+v", plan)
	}
}

func TestNothingIsAskedWithoutFoldersAndNoAnswerIsNotNone(t *testing.T) {
	for name, test := range map[string]struct {
		placement *Placement
		asked     int
	}{"not chosen": {nil, 0}, "no folder yet": {&Placement{Folders: []Folder{}}, 0}, "an older Gateway": {offered(false), 1}} {
		t.Run(name, func(t *testing.T) {
			stub := unnamed(placedStub(test.placement))
			stub.decide = func(StationQuestion) (StationAnswer, error) {
				return StationAnswer{StationProgress: StationProgress{Skipped: skippedNoNames}}, nil
			}
			if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
				t.Fatal(err)
			}
			plan, _ := json.Marshal(stub.plans[1])
			var fields map[string]json.RawMessage
			_ = json.Unmarshal(plan, &fields)
			if _, found := fields["placements"]; found || len(stub.questions) != test.asked {
				t.Fatalf("questions=%d plan=%s", len(stub.questions), plan)
			}
		})
	}
}

// Unlike tags, which are left out when they alone cannot be selected.
func TestAFailureToSelectFoldersIsTriedAgain(t *testing.T) {
	stub := unnamed(placedStub(offered(false)))
	stub.decide = func(StationQuestion) (StationAnswer, error) {
		return StationAnswer{}, &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gemini", Code: "provider_error", ProviderStatus: 503, GatewayStatus: 502}}
	}
	if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err == nil || !stub.progress[1].Text.Complete || stub.progress[1].Stations != nil {
		t.Fatalf("err=%v progress=%+v", err, stub.progress[1])
	}
}
