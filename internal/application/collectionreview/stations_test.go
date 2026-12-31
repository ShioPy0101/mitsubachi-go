package collectionreview

import (
	"encoding/json"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

func id(value int64) *int64 { return &value }
func number(value int) *int { return &value }

// stationStub is one recording: 「鶴ガ」 heard for 敦賀, everywhere.
func stationStub() *groupStub {
	stub := newGroupStub()
	stub.companion = nil
	stub.inputs[1] = Input{Snapshot: "1", Source: "a.wav", Folder: "a",
		Items: []Item{{ID: 11, Position: 1, EndMS: 1, Raw: "つぎは鶴ガです"}, {ID: 12, Position: 2, StartMS: 1, EndMS: 2, Raw: "福井行きです"}}}
	stub.reply = func(_ string, documents []Document) (DocumentsResult, error) {
		result := DocumentsResult{RequestID: "text", Model: "gemini-3.5-flash-lite"}
		for _, document := range documents {
			returned := DocumentResult{ID: document.ID, Folder: ptr("鶴ガ駅放送"), DocumentSummary: ptr("鶴ガ到着の放送")}
			for _, item := range document.Items {
				edit := Edit{ID: item.ID, Title: ptr("行先案内"), Summary: ptr("要約"), Formatted: ptr(item.Raw)}
				if strings.Contains(item.Raw, "鶴ガ") {
					edit = Edit{ID: item.ID, Title: ptr("鶴ガ到着"), Summary: ptr("鶴ガに着く"), Formatted: ptr("次は鶴ガです。"),
						Changes: []Change{{Before: "つぎ", After: "次", Reason: "表記"}}}
					returned.Mentions = append(returned.Mentions, StationMention{ItemID: item.ID, Text: "鶴ガ", Reading: ptr("つるが"), Role: "next_stop", Route: number(1)})
				} else {
					returned.Mentions = append(returned.Mentions, StationMention{ItemID: item.ID, Text: "福井", Role: "destination", Route: number(1)})
				}
				returned.Items = append(returned.Items, edit)
			}
			result.Documents = append(result.Documents, returned)
		}
		return result, nil
	}
	stub.decide = func(StationQuestion) (StationAnswer, error) {
		answer := StationAnswer{RequestID: "stations", Model: "gemini-decision-2", Usage: &Usage{InputTokens: 9}}
		answer.Decisions = []StationDecision{{MentionIDs: []int64{1}, Text: "鶴ガ", Outcome: "replaced", StationID: id(7880), StationName: ptr("敦賀")}}
		patch := func(item *int64, field string) {
			answer.Patches = append(answer.Patches, Patch{ItemID: item, Field: field, Before: "鶴ガ", Occurrence: 1, After: "敦賀"})
		}
		for _, field := range []string{"text", "title", "summary", "formatted"} {
			patch(id(11), field)
		}
		patch(nil, "folder_title")
		patch(nil, "document_summary")
		return answer, nil
	}
	return stub
}

func run(t *testing.T, stub *groupStub, job *Job) error {
	t.Helper()
	wait, err := worker(stub).Dispatch(t.Context(), []*Job{job})
	if wait != nil {
		t.Fatalf("a single review never holds back the text model: %v", wait)
	}
	return err
}

func TestDecidedStationNamesReachEveryPartOfThePlan(t *testing.T) {
	stub := stationStub()
	if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
		t.Fatal(err)
	}
	if !stub.shared[0].properNouns || !stub.plans[1].ProperNounsDecided {
		t.Fatal("the job's policy must reach the text model, and the decision the plan")
	}
	plan := stub.plans[1]
	item := plan.Items[0]
	if *item.Text != "次は敦賀です" || *item.Title != "敦賀到着" || *item.Summary != "敦賀に着く" || *item.Formatted != "次は敦賀です。" ||
		*plan.Folder != "敦賀駅放送" || *plan.DocumentSummary != "敦賀到着の放送" {
		t.Fatalf("station name missing somewhere: %+v %+v", plan, item)
	}
	// The text model's own correction is kept beside the final text, also for
	// an item whose stations did not change.
	if *item.TextModelText != "次は鶴ガです" || plan.Items[1].Text != nil || *plan.Items[1].TextModelText != "福井行きです" {
		t.Fatalf("text model's result: %+v", plan.Items)
	}
	// Both stages' corrections are changes of the original transcript.
	if len(item.Changes) != 2 || item.Changes[0].Reason != "表記" || item.Changes[1].Before != "鶴ガ" || item.Changes[1].After != "敦賀" {
		t.Fatalf("changes: %+v", item.Changes)
	}
	// The name is the text model's; the checkpoint keeps its result as it was.
	if item.Model != "gemini-3.5-flash-lite" || *stub.progress[1].Text.Items[0].Title != "鶴ガ到着" {
		t.Fatalf("model=%q checkpoint=%+v", item.Model, stub.progress[1].Text)
	}
	question := stub.questions[0]
	if len(stub.questions) != 1 || question.Items[0].Text != "次は鶴ガです" || question.Mentions[0].ID != 1 || question.Mentions[1].ID != 2 || *question.Folder != "鶴ガ駅放送" {
		t.Fatalf("question: %+v", stub.questions)
	}
	records := stub.records[1]
	if len(records) != 2 || records[0].Stage != "text" || records[1].Stage != "station_names" || records[1].Model != "gemini-decision-2" ||
		records[1].Saved != 1 || !records[1].Primary || records[1].Usage.InputTokens != 9 {
		t.Fatalf("records: %+v", records)
	}
}

func TestAFailedDecisionResumesWithoutAskingTheTextModelAgain(t *testing.T) {
	for name, failure := range map[string]*audioanalysis.GatewayError{
		"outage": {Failure: audioanalysis.Failure{Source: "gemini", Code: "provider_error", ProviderStatus: 503, GatewayStatus: 502, Class: audioanalysis.ClassProviderError}},
		"quota": {Failure: audioanalysis.Failure{Source: "gateway", Code: "quota_rpd", GatewayStatus: 429}, RetryAt: time.Now().Add(time.Hour),
			RejectedBeforeInference: true},
		"search": {Failure: audioanalysis.Failure{Source: "gateway", Code: "station_search_failed", GatewayStatus: 503, Class: audioanalysis.ClassNetwork}},
	} {
		t.Run(name, func(t *testing.T) {
			stub := stationStub()
			decide := stub.decide
			stub.decide = func(StationQuestion) (StationAnswer, error) { return StationAnswer{}, failure }
			if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err == nil {
				t.Fatal("expected the decision to fail")
			}
			if stub.finished[1] != "review_provider_failed" || len(stub.plans) != 0 || len(stub.applied) != 0 {
				t.Fatalf("nothing may be applied before the decision: %+v", stub)
			}
			// The queue decides the next attempt from the same error as before.
			if _, wait := audioanalysis.QuotaWait(failure, time.Now()); !wait && !audioanalysis.Transient(failure) {
				t.Fatal("the failure must be tried again")
			}
			saved := stub.progress[1]
			if !saved.Text.Complete || saved.Stations != nil {
				t.Fatalf("checkpoint: %+v", saved)
			}
			progress, _ := json.Marshal(saved)
			input, _ := json.Marshal(stub.inputs[1])
			stub.decide = decide
			if err := run(t, stub, &Job{ID: 1, Token: "b", TwoStage: true, ProperNouns: true, Progress: progress, Input: input}); err != nil {
				t.Fatal(err)
			}
			if len(stub.shared) != 1 || len(stub.questions) != 2 || *stub.plans[1].Items[0].Text != "次は敦賀です" || len(stub.applied) != 1 {
				t.Fatalf("text requests=%d questions=%d", len(stub.shared), len(stub.questions))
			}
			// A decision once saved is not asked for again either.
			progress, _ = json.Marshal(stub.progress[1])
			if err := run(t, stub, &Job{ID: 1, Token: "c", TwoStage: true, ProperNouns: true, Progress: progress, Input: input}); err != nil {
				t.Fatal(err)
			}
			if len(stub.shared) != 1 || len(stub.questions) != 2 || *stub.plans[1].Folder != "敦賀駅放送" {
				t.Fatalf("a finished stage was run again: %d %d", len(stub.shared), len(stub.questions))
			}
		})
	}
}

func TestAnAnswerThatCannotBeUsedKeepsTheTextModelsResult(t *testing.T) {
	for name, failure := range map[string]audioanalysis.Failure{
		skippedUnusable: {Source: "gemini", Code: "provider_invalid_decisions", ProviderStatus: 200, GatewayStatus: 422, ProviderResponse: "{}"},
		skippedRefused:  {Source: "gemini", Code: "provider_invalid_request", ProviderStatus: 400, GatewayStatus: 502},
	} {
		stub := stationStub()
		stub.decide = func(StationQuestion) (StationAnswer, error) {
			return StationAnswer{}, &audioanalysis.GatewayError{Failure: failure}
		}
		if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
			t.Fatal(err)
		}
		if stub.plans[1].ProperNounsDecided || *stub.plans[1].Items[0].Title != "鶴ガ到着" || stub.progress[1].Stations.Skipped != name || (len(stub.answers) == 1) != (name == skippedUnusable) {
			t.Fatalf("%s: %+v %+v", name, stub.plans[1], stub.progress[1].Stations)
		}
	}
	// Settings an operator has to repair stop the review instead.
	if stationsGivenUp(&audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gateway", Code: "quota_not_configured", GatewayStatus: 503}}) != "" {
		t.Fatal("a missing setting must not pass as finished")
	}
}

func TestARecordingWithoutStationNamesFinishesWithoutADecision(t *testing.T) {
	stub := newGroupStub()
	stub.companion, stub.reply = nil, answer
	stub.decide = func(StationQuestion) (StationAnswer, error) {
		t.Fatal("no decision expected")
		return StationAnswer{}, nil
	}
	if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
		t.Fatal(err)
	}
	progress := stub.progress[1]
	if got := stub.plans[1].Items[0].TextModelText; got == nil || *got != "新得です" {
		t.Fatalf("a skipped decision keeps the text model's result: %v", got)
	}
	if !progress.Text.Complete || progress.Stations == nil || progress.Stations.Skipped != "no_station_names" || stub.finished[1] != "" || len(stub.records[1]) != 1 {
		t.Fatalf("progress %+v", progress)
	}
}

func TestAPolicyWithoutProperNounCorrectionTakesTheTextModelsResultAsFinal(t *testing.T) {
	stub := stationStub()
	stub.decide = func(StationQuestion) (StationAnswer, error) {
		t.Fatal("no station search or decision expected")
		return StationAnswer{}, nil
	}
	// The answer lists names although none were asked for: they are not used.
	if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true}); err != nil {
		t.Fatal(err)
	}
	progress, plan := stub.progress[1], stub.plans[1]
	if stub.shared[0].properNouns || len(progress.Text.Mentions) != 0 || !progress.Text.Complete || progress.Stations.Skipped != "disabled" || len(stub.records[1]) != 1 {
		t.Fatalf("progress %+v", progress)
	}
	if plan.ProperNounsDecided || *plan.Items[0].Text != "次は鶴ガです" || *plan.Folder != "鶴ガ駅放送" || *plan.Items[0].TextModelText != "次は鶴ガです" || len(stub.applied) != 1 {
		t.Fatalf("plan %+v", plan)
	}
}

func TestRecordingsOfDifferentPoliciesDoNotShareARequest(t *testing.T) {
	stub := newGroupStub()
	stub.reply = answer
	stub.companion[1].ProperNouns = true
	if _, err := runGroup(t.Context(), worker(stub), stub); err != nil {
		t.Fatal(err)
	}
	if len(stub.shared) != 2 || stub.shared[0].properNouns || len(stub.shared[0].documents) != 2 || !stub.shared[1].properNouns || stub.shared[1].documents[0].ID != 3 {
		t.Fatalf("requests %+v", stub.shared)
	}
}

func TestOneRecordingWaitingForItsDecisionDoesNotHoldTheOthers(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, err := answer(stage, documents)
		for i := range result.Documents {
			if result.Documents[i].ID == 2 {
				result.Documents[i].Mentions = []StationMention{{ItemID: 21, Text: "二"}}
			}
		}
		return result, err
	}
	stub.decide = func(StationQuestion) (StationAnswer, error) {
		return StationAnswer{}, &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gateway", Code: "quota_rpm", GatewayStatus: 429}}
	}
	stub.companion[0].ProperNouns = true
	if _, err := runGroup(t.Context(), worker(stub), stub); err == nil {
		t.Fatal("expected review 2 to wait")
	}
	if stub.finished[1] != "" || stub.finished[3] != "" || stub.finished[2] != "review_provider_failed" || len(stub.applied) != 2 {
		t.Fatalf("finished %v applied %v", stub.finished, stub.applied)
	}
}

func TestALongRecordingIsDecidedOnceWithTheRoutesOfEveryPart(t *testing.T) {
	stub := newGroupStub()
	stub.companion = nil
	long := Input{Snapshot: "1", Source: "a.wav", Folder: "a"}
	for i := range 40 {
		long.Items = append(long.Items, Item{ID: int64(100 + i), Position: i + 1, StartMS: int64(i), EndMS: int64(i + 1), Raw: "駅" + string(rune('A'+i)) + strings.Repeat("あ", 900)})
	}
	stub.inputs[1] = long
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, err := answer(stage, documents)
		for _, item := range documents[0].Items {
			result.Documents[0].Mentions = append(result.Documents[0].Mentions, StationMention{ItemID: item.ID, Text: string([]rune(item.Raw)[:2]), Role: "stop", Route: number(1)})
		}
		return result, err
	}
	stub.decide = func(StationQuestion) (StationAnswer, error) { return StationAnswer{}, nil }
	if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}); err != nil {
		t.Fatal(err)
	}
	if len(stub.shared) < 2 || stub.shared[0].documents[0].KnownRoutes != nil && len(stub.shared[0].documents[0].KnownRoutes) != 0 {
		t.Fatalf("parts: %d", len(stub.shared))
	}
	known := stub.shared[1].documents[0].KnownRoutes
	if len(known) != 1 || known[0].Route != 1 || known[0].Stations[len(known[0].Stations)-1] == "駅A" {
		t.Fatalf("a later part must see the routes before it: %+v", known)
	}
	if len(stub.questions) != 1 || len(stub.questions[0].Mentions) != 40 || len(stub.questions[0].Items) != 40 {
		t.Fatalf("one decision for the whole recording: %d", len(stub.questions))
	}
	for i, mention := range stub.questions[0].Mentions {
		if mention.ID != int64(i+1) || mention.ItemID != int64(100+i) {
			t.Fatalf("mentions out of order at %d: %+v", i, mention)
		}
	}
}

func TestANameThatIsNotInItsTextIsNotAsked(t *testing.T) {
	m := &member{left: Left{}}
	item := Item{ID: 1, Raw: "鶴ガ、鶴ガです"}
	// The correction was ambiguous and not applied: the spelling before it counts.
	m.noteMentions([]Edit{{ID: 1}}, []Item{item}, []StationMention{{ItemID: 1, Text: "敦賀", Original: ptr("鶴ガ")}, {ItemID: 1, Text: "福井"}, {ItemID: 2, Text: "鶴ガ"}})
	if got := m.progress.Text.Mentions; len(got) != 1 || got[0].Text != "鶴ガ" || got[0].Original != nil || m.left["station_mention_not_in_text"] != 1 {
		t.Fatalf("%+v %+v", got, m.left)
	}
}

func TestPairsOfEveryPartReachTheDecisionAsTheyAre(t *testing.T) {
	m := &member{job: &Job{ID: 7}, left: Left{}}
	m.noteCoreferences([]Coreference{{"豊丘駅", "豊岡駅"}, {"鶴ガ", "鶴ガ"}, {"", "敦賀"}})
	m.noteCoreferences([]Coreference{{"豊丘駅", "豊岡駅"}, {"鶴ガ", "敦賀"}})
	question := m.stationQuestion()
	if !slices.Equal(question.Coreferences, []Coreference{{"豊丘駅", "豊岡駅"}, {"鶴ガ", "敦賀"}}) || len(question.Mentions) != 0 || m.left["coreference_not_usable"] != 2 {
		t.Fatalf("%+v %+v", question, m.left)
	}
}

func TestTheDestinationIsToldToEveryLaterPart(t *testing.T) {
	m := &member{left: Left{}}
	note := func(id int64, name, role string) {
		m.noteMentions([]Edit{{ID: id}}, []Item{{ID: id, Raw: name}}, []StationMention{{ItemID: id, Text: name, Role: role, Route: number(1)}})
	}
	note(1, "豊丘駅", "destination")
	for i := range 40 {
		note(int64(2+i), "停"+string(rune('一'+i)), "next_stop")
	}
	stations := m.routes()[0].Stations
	if len(stations) != maximumRouteStations || stations[0] != "豊丘駅" || stations[len(stations)-1] != "停"+string(rune('一'+39)) {
		t.Fatalf("%v", stations)
	}
}

func TestPatchesNameOneOccurrenceAndNeverChainOnEachOther(t *testing.T) {
	left := Left{}
	patches := []Patch{{Before: "中山", Occurrence: 2, After: "永山"}, {Before: "永山", Occurrence: 1, After: "長山"}, {Before: "無い", Occurrence: 1, After: "x"}}
	value := "中山と中山と永山"
	if got := replaceSpans(value, patchSpans(value, patches, left)); got != "中山と永山と長山" || left["station_patch_not_applicable"] != 1 {
		t.Fatalf("%q %v", got, left)
	}
}

func TestAWrongStationOfTheTextModelBecomesOneChangeOfTheTranscript(t *testing.T) {
	base := "次は鶴ガ、鶴ガです。"
	first := []Change{{Before: "次は鶴ガ", After: "次は鶴見"}}
	spans := composeSpans(base, changeSpans(base, first), []span{{len("次は"), len("次は鶴見"), "敦賀"}})
	changes := spanChanges(base, spans, func(span) string { return "r" })
	if len(changes) != 1 || changes[0].Before != "次は鶴ガ" || changes[0].After != "次は敦賀" {
		t.Fatalf("%+v", changes)
	}
	// Changing a name back leaves no change at all.
	back := composeSpans("鶴見です", []span{{0, len("鶴見"), "敦賀"}}, []span{{0, len("敦賀"), "鶴見"}})
	if got := spanChanges("鶴見です", back, func(span) string { return "" }); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

// Whatever both stages change, the plan's text must follow from its changes by
// the rules of Validate and of Rails, which lays them over the timed words.
func TestComposedChangesAlwaysDescribeTheFinalText(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	letters := []rune("あい駅鶴")
	word := func(n int) string {
		runes := make([]rune, n)
		for i := range runes {
			runes[i] = letters[random.IntN(len(letters))]
		}
		return string(runes)
	}
	pick := func(value string) (int, int) {
		runes := []rune(value)
		from := random.IntN(len(runes))
		to := from + 1 + random.IntN(min(3, len(runes)-from))
		return len(string(runes[:from])), len(string(runes[:to]))
	}
	for round := range 20000 {
		base := word(1 + random.IntN(14))
		var proposed []Change
		for range random.IntN(4) {
			from, to := pick(base)
			proposed = append(proposed, Change{Before: base[from:to], After: word(random.IntN(4))})
		}
		first, applied, _ := applyChanges(base, proposed)
		var second []span
		if first != "" {
			for range random.IntN(4) {
				from, to := pick(first)
				if len(second) == 0 || from >= second[len(second)-1].to {
					second = append(second, span{from, to, word(1 + random.IntN(3))})
				}
			}
		}
		final := replaceSpans(first, second)
		spans := composeSpans(base, changeSpans(base, applied), second)
		if got := replaceSpans(base, spans); got != final {
			t.Fatalf("round %d: %q -> %q -> %q, composed %q %+v", round, base, first, final, got, spans)
		}
		changes := spanChanges(base, spans, func(span) string { return "" })
		var rails strings.Builder
		cursor := 0
		for _, change := range changes {
			found := strings.Index(base[cursor:], change.Before)
			if found < 0 || strings.Contains(base[cursor+found+len(change.Before):], change.Before) {
				t.Fatalf("round %d: Rails cannot place %+v in %q", round, changes, base)
			}
			rails.WriteString(base[cursor:cursor+found] + change.After)
			cursor += found + len(change.Before)
		}
		if rails.String()+base[cursor:] != final {
			t.Fatalf("round %d: %q %+v gives %q, want %q", round, base, changes, rails.String()+base[cursor:], final)
		}
		if len(changes) > 0 && !matchesTextEdits(base, final, changes) {
			t.Fatalf("round %d: Validate refuses %q -> %q %+v", round, base, final, changes)
		}
	}
}

func TestJoinedNamesFollowTheStationsOfEveryItemTheyCover(t *testing.T) {
	yes := true
	stub := newGroupStub()
	m := &member{job: &Job{ID: 1, ProperNouns: true}, input: continuing(4), left: Left{}}
	m.progress.Text.Items = []Edit{{ID: 1}, {ID: 2, ContinuesPrevious: &yes, JoinedTitle: ptr("鶴ガ到着"), JoinedSummary: ptr("鶴ガへの到着案内")},
		{ID: 3}, {ID: 4, ContinuesPrevious: &yes, JoinedTitle: ptr("お忘れ物")}}
	m.progress.Text.Mentions = []StationMention{{ID: 1, ItemID: 1, Text: "鶴ガ", Role: "stop"}}
	stub.decide = func(question StationQuestion) (StationAnswer, error) {
		// The second item names no station itself; the last two name none at all.
		if len(question.Items) != 1 || len(question.Joined) != 1 || question.Joined[0].ItemID != 2 || !slices.Equal(question.Joined[0].ItemIDs, []int64{1, 2}) {
			t.Errorf("question %+v", question)
		}
		two := int64(2)
		return StationAnswer{Model: "gemini-decision-2", StationProgress: StationProgress{Patches: []Patch{
			{ItemID: &two, Field: "joined_title", Before: "鶴ガ", Occurrence: 1, After: "敦賀"},
			{ItemID: &two, Field: "joined_summary", Before: "鶴ガ", Occurrence: 1, After: "敦賀"}}}}, nil
	}
	if err := (Worker{Store: stub, AI: stub}).decideStations(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if edit := m.result().Items[1]; *edit.JoinedTitle != "敦賀到着" || *edit.JoinedSummary != "敦賀への到着案内" {
		t.Fatalf("%+v", edit)
	}
}

// A review saved before keywords, entities and categories were dropped goes on
// from what it has: neither model is asked again, and the rest of the plan is
// the same.
func TestSavedProgressWithDroppedFieldsIsNotReviewedAgain(t *testing.T) {
	stub := stationStub()
	stub.decide = func(StationQuestion) (StationAnswer, error) {
		t.Error("the saved decision must be used")
		return StationAnswer{}, nil
	}
	input := json.RawMessage(`{"snapshot":"1","source_filename":"a.wav","folder_name":"a","items":[{"id":11,"entities":[]},{"id":12,"entities":[]}]}`)
	progress := json.RawMessage(`{"text":{"folder_title":null,"complete":true,"answered":[11,12],"items":[
		{"id":11,"title":"鶴ガ到着","summary":"鶴ガに着く","formatted":"鶴ガです","category":"案内","entities":["鶴ガ"],"keywords":["鶴ガ"],"text":null,"changes":[]},
		{"id":12,"title":"行先","summary":"要約","formatted":"福井行きです","category":"案内","entities":[],"keywords":[],"text":null,"changes":[]}]},
		"stations":{"patches":[
		{"item_id":11,"field":"entities","index":0,"before":"鶴ガ","occurrence":1,"after":"敦賀","mention_id":1,"station_id":7880},
		{"item_id":11,"field":"title","before":"鶴ガ","occurrence":1,"after":"敦賀","mention_id":1,"station_id":7880}]}}`)
	if err := run(t, stub, &Job{ID: 1, Token: "a", TwoStage: true, ProperNouns: true, Input: input, Progress: progress}); err != nil {
		t.Fatal(err)
	}
	if len(stub.shared) != 0 || *stub.plans[1].Items[0].Title != "敦賀到着" || *stub.plans[1].Items[0].Summary != "鶴ガに着く" {
		t.Fatalf("asked %d times, plan %+v", len(stub.shared), stub.plans[1])
	}
}
