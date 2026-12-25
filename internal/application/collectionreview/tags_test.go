package collectionreview

import (
	"encoding/json"
	"reflect"
	"testing"
)

func taggedStub(tags *[]Tag) *groupStub {
	stub := stationStub()
	input := stub.inputs[1]
	input.Tags = tags
	stub.inputs[1] = input
	return stub
}

func TestTagsAreSelectedInTheStationDecisionAndReachThePlan(t *testing.T) {
	stub := taggedStub(&[]Tag{{ID: 5, Name: "車内放送", Aliases: []string{}}})
	input := stub.inputs[1]
	input.Items = append(input.Items, Item{ID: 13, Position: 3, StartMS: 2, EndMS: 3, Raw: "音楽です"})
	stub.inputs[1] = input
	text := stub.reply
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, err := text(stage, documents)
		mentions := result.Documents[0].Mentions[:0]
		for _, mention := range result.Documents[0].Mentions {
			if mention.ItemID != 13 {
				mentions = append(mentions, mention)
			}
		}
		result.Documents[0].Mentions = mentions
		return result, err
	}
	decide := stub.decide
	stub.decide = func(question StationQuestion) (StationAnswer, error) {
		answer, err := decide(question)
		// 99 was never offered, and 77 is not a material of this recording.
		answer.Tags = &[]SelectedTag{{ItemID: 11, ID: id(5), Name: "車内放送"}, {ItemID: 11, Name: "北陸新幹線"}, {ItemID: 13, ID: id(5), Name: "車内放送"},
			{ItemID: 11, ID: id(99), Name: "他組織"}, {ItemID: 77, ID: id(5), Name: "車内放送"}, {ItemID: 12}}
		return answer, err
	}
	if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
		t.Fatal(err)
	}
	if len(stub.questions) != 1 || len(stub.shared) != 1 {
		t.Fatalf("tags must not add a request: %d decisions, %d texts", len(stub.questions), len(stub.shared))
	}
	question := stub.questions[0]
	if len(question.Items) != 2 || len(question.Tagging.Tags) != 1 || len(question.Tagging.Items) != 1 || question.Tagging.Items[0].ID != 13 ||
		question.Tagging.Items[0].Text != "音楽です" {
		t.Fatalf("question: %+v", question)
	}
	want := []SelectedTag{{ItemID: 11, ID: id(5), Name: "車内放送"}, {ItemID: 11, Name: "北陸新幹線"}, {ItemID: 13, ID: id(5), Name: "車内放送"}}
	if !reflect.DeepEqual(*stub.plans[1].Tags, want) {
		t.Fatalf("plan: %+v", *stub.plans[1].Tags)
	}
}

func TestNoSelectionIsDifferentFromSelectingNothing(t *testing.T) {
	for name, test := range map[string]struct {
		tags   *[]Tag
		answer *[]SelectedTag
		want   string
	}{
		"policy off":     {nil, &[]SelectedTag{{ItemID: 11, Name: "北陸新幹線"}}, "absent"},
		"not asked":      {&[]Tag{}, nil, "absent"},
		"none selected":  {&[]Tag{}, &[]SelectedTag{}, "[]"},
		"first new tags": {&[]Tag{}, &[]SelectedTag{{ItemID: 11, Name: "北陸新幹線"}}, `[{"item_id":11,"tag_id":null,"name":"北陸新幹線"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			stub := taggedStub(test.tags)
			decide := stub.decide
			stub.decide = func(question StationQuestion) (StationAnswer, error) {
				if (question.Tagging == nil) != (test.tags == nil) {
					t.Fatalf("tagging: %+v", question.Tagging)
				}
				answer, err := decide(question)
				answer.Tags = test.answer
				return answer, err
			}
			if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
				t.Fatal(err)
			}
			plan, err := json.Marshal(stub.plans[1])
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(plan, &fields); err != nil {
				t.Fatal(err)
			}
			got := "absent"
			if value, ok := fields["tags"]; ok {
				got = string(value)
			}
			if got != test.want {
				t.Fatalf("tags %s, want %s", got, test.want)
			}
		})
	}
}

func TestTagsAloneNeverAskTheDecisionModel(t *testing.T) {
	stub := taggedStub(&[]Tag{{ID: 5, Name: "車内放送"}})
	text := stub.reply
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, err := text(stage, documents)
		result.Documents[0].Mentions = nil
		return result, err
	}
	if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
		t.Fatal(err)
	}
	if len(stub.questions) != 0 || stub.plans[1].Tags != nil {
		t.Fatalf("questions=%d tags=%v", len(stub.questions), stub.plans[1].Tags)
	}
}
