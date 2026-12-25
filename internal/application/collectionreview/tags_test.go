package collectionreview

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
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

// unnamed takes the station names out of the text model's answer.
func unnamed(stub *groupStub) *groupStub {
	text := stub.reply
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, err := text(stage, documents)
		result.Documents[0].Mentions = nil
		return result, err
	}
	return stub
}

// Whether names that were found need a decision is the Gateway's to say, so a
// recording with names is always sent. One without is sent for its tags only.
func TestTheDecisionStageRunsForNamesOrTags(t *testing.T) {
	offered := &[]Tag{{ID: 5, Name: "車内放送"}}
	for name, test := range map[string]struct {
		names, asked, tagging bool
		tags                  *[]Tag
	}{
		"names and tags":     {names: true, tags: offered, asked: true, tagging: true},
		"names only":         {names: true, asked: true},
		"tags only":          {tags: offered, asked: true, tagging: true},
		"neither":            {},
		"no tag to offer":    {tags: &[]Tag{}},
		"names, no tags yet": {names: true, tags: &[]Tag{}, asked: true, tagging: true},
	} {
		t.Run(name, func(t *testing.T) {
			stub := taggedStub(test.tags)
			if !test.names {
				unnamed(stub)
			}
			if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
				t.Fatal(err)
			}
			if (len(stub.questions) == 1) != test.asked || len(stub.questions) > 1 || len(stub.applied) != 1 {
				t.Fatalf("questions=%d applied=%d", len(stub.questions), len(stub.applied))
			}
			if test.asked && (stub.questions[0].Tagging != nil) != test.tagging {
				t.Fatalf("tagging: %+v", stub.questions[0].Tagging)
			}
		})
	}
}

func TestTagsSelectedAloneReachThePlanWithoutADecisionOnNames(t *testing.T) {
	stub := unnamed(taggedStub(&[]Tag{{ID: 5, Name: "車内放送"}}))
	stub.decide = func(question StationQuestion) (StationAnswer, error) {
		// The Gateway refuses null where a list belongs.
		if body, _ := json.Marshal(question); !strings.Contains(string(body), `"items":[],"mentions":[]`) {
			t.Fatalf("body %s", body)
		}
		if len(question.Tagging.Items) != 2 || question.Tagging.Items[0].Text != "次は鶴ガです" {
			t.Fatalf("every material can be tagged: %+v", question.Tagging.Items)
		}
		return StationAnswer{RequestID: "tags", Model: "gemini-decision-2", Usage: &Usage{InputTokens: 9},
			StationProgress: StationProgress{Skipped: skippedNoNames, Tags: &[]SelectedTag{{ItemID: 12, ID: id(5), Name: "車内放送"}}}}, nil
	}
	job := Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}
	if err := run(t, stub, &job); err != nil {
		t.Fatal(err)
	}
	plan, saved := stub.plans[1], stub.progress[1]
	if !reflect.DeepEqual(*plan.Tags, []SelectedTag{{ItemID: 12, ID: id(5), Name: "車内放送"}}) || plan.ProperNounsDecided || saved.Stations.Skipped != skippedNoNames {
		t.Fatalf("plan %+v progress %+v", plan, saved.Stations)
	}
	if records := stub.records[1]; len(records) != 2 || records[1].Usage.InputTokens != 9 || !records[1].Primary {
		t.Fatalf("the request is counted like any other: %+v", records)
	}
	// The saved selection is not asked for again.
	job.Progress, _ = json.Marshal(saved)
	job.Input, _ = json.Marshal(stub.inputs[1])
	if err := run(t, stub, &job); err != nil || len(stub.questions) != 1 || len(*stub.plans[1].Tags) != 1 {
		t.Fatalf("questions=%d %v", len(stub.questions), err)
	}
}

func TestTagsThatCannotBeSelectedDoNotStopTheRecording(t *testing.T) {
	for name, failure := range map[string]error{
		"outage":     &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gemini", Code: "provider_error", ProviderStatus: 503, GatewayStatus: 502}},
		"not set up": &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gateway", Code: "station_index_not_configured", GatewayStatus: 503}},
		"unusable":   &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gemini", Code: "provider_invalid_decisions", ProviderStatus: 200, GatewayStatus: 422}},
		"no answer":  errors.New("cannot encode the request"),
	} {
		t.Run(name, func(t *testing.T) {
			stub := unnamed(taggedStub(&[]Tag{{ID: 5, Name: "車内放送"}}))
			stub.decide = func(StationQuestion) (StationAnswer, error) { return StationAnswer{}, failure }
			if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
				t.Fatal(err)
			}
			if stub.plans[1].Tags != nil || *stub.plans[1].Items[0].Text != "次は鶴ガです" || len(stub.applied) != 1 || stub.finished[1] != "" {
				t.Fatalf("plan %+v finished %q", stub.plans[1], stub.finished[1])
			}
		})
	}
	// A quota that recovers is waited for, as the text and names are saved.
	stub := unnamed(taggedStub(&[]Tag{{ID: 5, Name: "車内放送"}}))
	stub.decide = func(StationQuestion) (StationAnswer, error) {
		return StationAnswer{}, &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gateway", Code: "quota_tpm", GatewayStatus: 429}, RetryAt: time.Now().Add(time.Minute)}
	}
	if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err == nil || !stub.progress[1].Text.Complete || stub.progress[1].Stations != nil {
		t.Fatalf("err=%v progress=%+v", err, stub.progress[1])
	}
}
