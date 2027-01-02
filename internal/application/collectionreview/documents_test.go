package collectionreview

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

// groupStub serves several reviews of one member and records every request.
type groupStub struct {
	computations []string
	mu           sync.Mutex
	inputs       map[int64]Input
	companion    []Job
	finished     map[int64]string
	records      map[int64][]StageRecord
	progress     map[int64]Progress
	shared       []sharedRequest
	requests     []Input
	reply        func(stage string, documents []Document) (DocumentsResult, error)
	expired      map[int64]bool
	answers      []audioanalysis.Failure
	plans        map[int64]Result
	applied      []int64
	questions    []StationQuestion
	decide       func(StationQuestion) (StationAnswer, error)
}

type sharedRequest struct {
	stage       string
	documents   []Document
	properNouns bool
}

func (s *groupStub) requestsOf(stage string) []sharedRequest {
	var requests []sharedRequest
	for _, request := range s.shared {
		if request.stage == stage {
			requests = append(requests, request)
		}
	}
	return requests
}

// runGroup dispatches the stub's reviews together, as the pool hands them
// over, and lets them wait in the queue on a quota wait.
func runGroup(ctx context.Context, w Worker, s *groupStub) (bool, error) {
	jobs := []*Job{{ID: 1, Token: "a", TwoStage: true}}
	for i := range s.companion {
		jobs = append(jobs, &s.companion[i])
	}
	wait, err := w.Dispatch(ctx, jobs)
	if wait != nil {
		return true, w.Defer(ctx, jobs, wait)
	}
	return true, err
}

func (s *groupStub) RenewLease(_ context.Context, job Job) error {
	if s.expired[job.ID] {
		return errors.New("lease expired")
	}
	return nil
}
func (s *groupStub) Checkpoint(_ context.Context, job Job, _ Input, result Result) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.plans[job.ID] = result
	return nil
}
func (s *groupStub) SaveProgress(_ context.Context, job Job, _ Input, progress Progress, record StageRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[job.ID] = append(s.records[job.ID], record)
	s.progress[job.ID] = progress
	return nil
}
func (s *groupStub) RecordComputations(_ context.Context, _ Job, stage, requestID string, computations []audioanalysis.Computation) error {
	for _, computation := range computations {
		s.computations = append(s.computations, stage+" "+requestID+" "+string(computation))
	}
	return nil
}

func (s *groupStub) RecordProviderPosts(context.Context, Job, string, []audioanalysis.ProviderPost) error {
	return nil
}
func (s *groupStub) RecordProviderResponse(_ context.Context, _ Job, _ string, failure audioanalysis.Failure) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers = append(s.answers, failure)
	return nil
}
func (s *groupStub) Finish(_ context.Context, job Job, code string, _ error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished[job.ID] = code
	return nil
}
func (s *groupStub) CollectionInput(_ context.Context, job Job) (Input, error) {
	return s.inputs[job.ID], nil
}
func (s *groupStub) ApplyCollection(_ context.Context, job Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applied = append(s.applied, job.ID)
	return nil
}
func (s *groupStub) DecideStations(_ context.Context, question StationQuestion) (StationAnswer, error) {
	s.mu.Lock()
	s.questions = append(s.questions, question)
	s.mu.Unlock()
	return s.decide(question)
}
func (s *groupStub) ReviewCollection(_ context.Context, input Input) (Result, error) {
	s.mu.Lock()
	s.requests = append(s.requests, input)
	s.mu.Unlock()
	result := Result{}
	for _, item := range input.Items {
		edit := Edit{ID: item.ID}
		if input.Stage == "organization" {
			edit.Summary, edit.Formatted = ptr("要約"), ptr("本文")
		}
		result.Items = append(result.Items, edit)
	}
	return result, nil
}
func (s *groupStub) ReviewDocuments(_ context.Context, stage string, documents []Document, properNouns bool) (DocumentsResult, error) {
	s.mu.Lock()
	s.shared = append(s.shared, sharedRequest{stage, documents, properNouns})
	s.mu.Unlock()
	return s.reply(stage, documents)
}

func ptr(value string) *string { return &value }

func newGroupStub() *groupStub {
	return &groupStub{
		inputs: map[int64]Input{
			1: {Snapshot: "1", Source: "a.wav", Folder: "a", Items: []Item{{ID: 11, Position: 1, EndMS: 1, Raw: "新徳です"}}},
			2: {Snapshot: "2", Source: "b.wav", Folder: "b", Destinations: []Destination{{ID: 5, Path: "/x"}},
				Items: []Item{{ID: 21, Position: 1, EndMS: 1, Raw: "二"}, {ID: 22, Position: 2, StartMS: 1, EndMS: 2, Raw: "三"}}},
			3: {Snapshot: "3", Source: "c.wav", Folder: "c", Items: []Item{{ID: 31, Position: 1, EndMS: 1, Raw: "四"}}},
		},
		companion: []Job{{ID: 2, Token: "b", TwoStage: true}, {ID: 3, Token: "c", TwoStage: true}},
		finished:  map[int64]string{},
		records:   map[int64][]StageRecord{},
		progress:  map[int64]Progress{},
		expired:   map[int64]bool{},
		plans:     map[int64]Result{},
	}
}

// answer corrects and organizes every item of every document correctly.
func answer(stage string, documents []Document) (DocumentsResult, error) {
	result := DocumentsResult{RequestID: "r-" + stage, Usage: &Usage{InputTokens: 100, OutputTokens: 50}}
	for _, document := range documents {
		returned := DocumentResult{ID: document.ID, DocumentSummary: ptr(document.Source + "の全体要約")}
		for _, item := range document.Items {
			edit := Edit{ID: item.ID, Title: ptr("題"), Summary: ptr("要約"), Formatted: ptr("本文")}
			if item.Raw == "新徳です" {
				edit.Changes = []Change{{Before: "新徳", After: "新得"}}
			}
			returned.Items = append(returned.Items, edit)
		}
		result.Documents = append(result.Documents, returned)
	}
	return result, nil
}

func worker(stub *groupStub) Worker {
	return Worker{Store: stub, Files: stub, AI: stub}
}

func TestOneRequestCorrectsAndOrganizesTheMembersRecordingsAndKeepsTheCorrections(t *testing.T) {
	stub := newGroupStub()
	stub.reply = answer
	if _, err := runGroup(t.Context(), worker(stub), stub); err != nil {
		t.Fatal(err)
	}
	if len(stub.shared) != 1 || stub.shared[0].stage != "full" || len(stub.shared[0].documents) != 3 || len(stub.requests) != 0 {
		t.Fatalf("expected one integrated request for three recordings: %+v own=%d", stub.shared, len(stub.requests))
	}
	documents := stub.shared[0].documents
	if documents[1].ID != 2 || len(documents[1].Destinations) != 1 || documents[0].Destinations != nil || documents[0].GroupContext != nil {
		t.Fatalf("each document must carry only its own folder and destinations: %+v", documents)
	}
	progress := stub.progress[1]
	if progress.Text.DocumentSummary == nil || *progress.Text.DocumentSummary != "a.wavの全体要約" || *stub.progress[2].Text.DocumentSummary != "b.wavの全体要約" {
		t.Fatal("document summaries were not preserved per recording")
	}
	if len(progress.Text.Items) != 1 || progress.Text.Items[0].Text == nil || *progress.Text.Items[0].Text != "新得です" ||
		progress.Text.Items[0].Title == nil || !progress.Text.Complete {
		t.Fatalf("the correction must be kept with the names: %+v", progress)
	}
	for id := int64(1); id <= 3; id++ {
		if code, ok := stub.finished[id]; !ok || code != "" {
			t.Fatalf("review %d did not finish: %v", id, stub.finished)
		}
	}
	// The request is counted once, on the first review.
	primaries := 0
	for _, records := range stub.records {
		for _, record := range records {
			if record.Documents != 3 || record.Stage != "text" {
				t.Fatalf("aggregate not recorded: %+v", record)
			}
			if record.Primary {
				primaries++
				if record.Usage == nil {
					t.Fatal("tokens missing on the primary record")
				}
			} else if record.Usage != nil {
				t.Fatal("tokens recorded twice")
			}
		}
	}
	if primaries != 1 {
		t.Fatalf("expected one primary record, got %d", primaries)
	}
}

func TestForeignItemsAreIgnoredTheFirstCopyIsKeptAndNothingIsSentAgain(t *testing.T) {
	stub := newGroupStub()
	calls := 0
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		calls++
		result, _ := answer(stage, documents)
		if calls == 1 {
			for i := range result.Documents {
				switch result.Documents[i].ID {
				case 1:
					// Document 1 answers with an item of document 2: ignored.
					// Its own item was answered: it keeps its text and name.
					result.Documents[i].Items[0].ID = 21
				case 2:
					// Document 2 is answered twice: the first copy is kept.
					repeat := result.Documents[i]
					repeat.Folder = ptr("二度目")
					result.Documents = append(result.Documents, repeat)
				}
			}
		}
		return result, nil
	}
	if _, err := runGroup(t.Context(), worker(stub), stub); err != nil {
		t.Fatal(err)
	}
	if len(stub.shared) != 1 {
		t.Fatalf("an HTTP 2xx answer must not be followed by another request: %+v", stub.shared)
	}
	if stub.plans[1].Items[0].TextModelText != nil {
		t.Fatal("an item the text model left out has no result of it")
	}
	if got := stub.progress[1].Text.Answered; len(got) != 1 || got[0] != 11 {
		t.Fatalf("the item left out must be kept as answered: %+v", stub.progress[1])
	}
	if folder := stub.progress[2].Text.Folder; folder != nil && *folder == "二度目" {
		t.Fatalf("a repeated document replaced the first: %q", *folder)
	}
	if stub.finished[1] != "" || stub.finished[2] != "" || stub.finished[3] != "" {
		t.Fatalf("unexpected outcome: %v", stub.finished)
	}
}

func TestUnusableValuesAreLeftOutWithoutFailingTheReview(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, _ := answer(stage, documents)
		for i := range result.Documents {
			if result.Documents[i].ID == 3 {
				item := &result.Documents[i].Items[0]
				item.Summary, item.Formatted = nil, nil
				item.Title = ptr("../x: 名前?")
				item.Changes = []Change{{Before: "存在しない", After: "x"}}
				unlisted := int64(999)
				result.Documents[i].DestinationID = &unlisted
				result.Documents[i].Folder = ptr(" a/b ")
			}
		}
		return result, nil
	}
	if _, err := runGroup(t.Context(), worker(stub), stub); err != nil {
		t.Fatal(err)
	}
	if stub.finished[3] != "" {
		t.Fatalf("review 3 must finish: %v", stub.finished)
	}
	organization := stub.progress[3].Text
	item := organization.Items[0]
	if *item.Title != "..／x： 名前？" || *organization.Folder != "a／b" || organization.DestinationID != nil ||
		*item.Summary != "四" || *item.Formatted != "四" || item.Text != nil {
		t.Fatalf("unexpected: %+v", organization)
	}
}

func TestAProviderFailureStillFailsTheReviewsItLeftWithoutResults(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		return DocumentsResult{}, &audioanalysis.GatewayError{Failure: audioanalysis.Failure{
			Source: "gemini", Code: "provider_error", ProviderStatus: 500, GatewayStatus: 502}}
	}
	if _, err := runGroup(t.Context(), worker(stub), stub); err == nil {
		t.Fatal("expected the reviews to fail")
	}
	for id := int64(1); id <= 3; id++ {
		if stub.finished[id] != "review_provider_failed" {
			t.Fatalf("review %d: %v", id, stub.finished)
		}
	}
}

func TestAShortUtteranceStandsInForItsOwnSummary(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, _ := answer(stage, documents)
		for i := range result.Documents {
			for j := range result.Documents[i].Items {
				result.Documents[i].Items[j].Summary, result.Documents[i].Items[j].Formatted = ptr(""), nil
			}
		}
		return result, nil
	}
	if _, err := runGroup(t.Context(), worker(stub), stub); err != nil {
		t.Fatal(err)
	}
	names := stub.progress[2].Text.Items
	if len(names) != 2 || names[0].Summary == nil || *names[0].Summary != "二" || *names[1].Formatted != "三" {
		t.Fatalf("expected the transcript as summary and formatted text: %+v", names)
	}
}

func TestALongRecordingIsSentInPartsThatFollowTheFirstFolder(t *testing.T) {
	stub := newGroupStub()
	long := Input{Snapshot: "1", Source: "a.wav", Folder: "a"}
	for i := range 30 {
		text := string(make([]rune, 0)) + strings.Repeat("あ", 900)
		long.Items = append(long.Items, Item{ID: int64(100 + i), Position: i + 1, StartMS: int64(i), EndMS: int64(i + 1), Raw: text})
	}
	stub.inputs[1] = long
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, _ := answer(stage, documents)
		for i := range result.Documents {
			if result.Documents[i].ID == 1 {
				result.Documents[i].Folder = ptr("決めたフォルダ")
			}
		}
		return result, nil
	}
	if _, err := runGroup(t.Context(), worker(stub), stub); err != nil {
		t.Fatal(err)
	}
	var parts []Document
	for _, request := range stub.shared {
		for _, document := range request.documents {
			if document.ID == 1 {
				parts = append(parts, document)
			}
		}
	}
	if len(parts) < 2 || parts[0].FolderHint != nil || parts[1].FolderHint == nil || *parts[1].FolderHint != "決めたフォルダ" ||
		len(parts[0].GroupContext) != 30 {
		t.Fatalf("expected parts with excerpts, the later following the first folder: %d parts", len(parts))
	}
	if stub.finished[1] != "" {
		t.Fatalf("the long recording must finish: %v", stub.finished)
	}
}

func TestAnInterruptedReviewDoesNotStopTheOthers(t *testing.T) {
	stub := newGroupStub()
	stub.reply = answer
	stub.expired[2] = true
	if _, err := runGroup(t.Context(), worker(stub), stub); err == nil {
		t.Log("review 2 reports its lost lease on its own run")
	}
	for _, request := range stub.shared {
		for _, document := range request.documents {
			if document.ID == 2 {
				t.Fatalf("an interrupted review was sent: %+v", request)
			}
		}
	}
	if stub.finished[1] != "" || stub.finished[3] != "" {
		t.Fatalf("other reviews must finish: %v", stub.finished)
	}
}

func TestATruncatedAnswerIsKeptAndNothingIsSentAgain(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		return DocumentsResult{}, &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gemini", Code: "provider_output_truncated",
			Class: audioanalysis.ClassProviderContract, GatewayStatus: 422, ProviderStatus: 200, ProviderResponse: `{"candidates":[]}`,
			RequestID: "0b6c7c43-6f0e-4b8e-9c1a-6a8f2d8b1e11"}}
	}
	if _, err := runGroup(t.Context(), worker(stub), stub); err == nil {
		t.Fatal("expected the reviews to fail")
	}
	// One request: not split, not sent again. Its answer is kept once.
	if len(stub.shared) != 1 || len(stub.answers) != 1 || stub.answers[0].ProviderResponse != `{"candidates":[]}` {
		t.Fatalf("shared=%+v answers=%+v", stub.shared, stub.answers)
	}
	for id := int64(1); id <= 3; id++ {
		if stub.finished[id] != "review_provider_failed" || len(stub.progress[id].Text.Answered) == 0 {
			t.Fatalf("review %d: %v %+v", id, stub.finished, stub.progress[id])
		}
	}
}

func TestADocumentLeftOutOfAnAnswerIsNotSentAgain(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, _ := answer(stage, documents)
		result.Documents = result.Documents[:1]
		return result, nil
	}
	if _, err := runGroup(t.Context(), worker(stub), stub); err != nil {
		t.Fatal(err)
	}
	if len(stub.shared) != 1 {
		t.Fatalf("documents left out were sent again: %+v", stub.shared)
	}
	if got := stub.progress[2].Text.Answered; len(got) != 2 || stub.finished[2] != "" || stub.finished[3] != "" {
		t.Fatalf("progress=%+v finished=%v", stub.progress[2], stub.finished)
	}
}

func TestAReviewResumedAfterAFailureDoesNotSendAnsweredItemsAgain(t *testing.T) {
	stub := newGroupStub()
	answered, _ := json.Marshal(Progress{Text: TextProgress{Answered: []int64{21}}})
	input, _ := json.Marshal(stub.inputs[2])
	stub.companion[0].Progress, stub.companion[0].Input = answered, input
	stub.reply = answer
	if _, err := runGroup(t.Context(), worker(stub), stub); err != nil {
		t.Fatal(err)
	}
	for _, request := range stub.shared {
		for _, document := range request.documents {
			for _, item := range document.Items {
				if item.ID == 21 {
					t.Fatalf("an answered item was sent again: %+v", request)
				}
			}
		}
	}
}

func TestAQuotaWaitOfASharedRequestDefersEveryReview(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(string, []Document) (DocumentsResult, error) {
		return DocumentsResult{}, &audioanalysis.GatewayError{RetryAt: time.Now().Add(time.Minute), RejectedBeforeInference: true,
			Failure: audioanalysis.Failure{GatewayStatus: 429, Code: "quota_rpm"}}
	}
	if _, err := runGroup(t.Context(), worker(stub), stub); err != nil {
		t.Fatal(err)
	}
	if len(stub.requests) != 0 || len(stub.finished) != 3 || stub.finished[2] != "review_provider_failed" {
		t.Fatalf("reviews must wait together: requests=%d finished=%v", len(stub.requests), stub.finished)
	}
	encoded, _ := json.Marshal(stub.shared)
	if len(stub.shared) != 1 || len(encoded) == 0 {
		t.Fatal("the shared request was not sent once")
	}
}

func TestTheModelThatAnsweredIsKeptOnEachItemAndItsRecord(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, err := answer(stage, documents)
		result.Model = "gemini-3.5-flash-lite"
		return result, err
	}
	if _, err := runGroup(t.Context(), worker(stub), stub); err != nil {
		t.Fatal(err)
	}
	for id := int64(1); id <= 3; id++ {
		for _, item := range stub.progress[id].Text.Items {
			if item.Model != "gemini-3.5-flash-lite" {
				t.Fatalf("review %d item %d: model %q", id, item.ID, item.Model)
			}
		}
		for _, record := range stub.records[id] {
			if record.Model != "gemini-3.5-flash-lite" {
				t.Fatalf("review %d: record without the model: %+v", id, record)
			}
		}
	}
}

func TestAnItemWithoutPartOfItsTranscriptSaysSoToTheModel(t *testing.T) {
	var items []Item
	if err := json.Unmarshal([]byte(`[{"id":1,"raw":"a","transcript_missing":true},{"id":2,"raw":"b"}]`), &items); err != nil {
		t.Fatal(err)
	}
	sent, _ := json.Marshal((&member{job: &Job{}, input: Input{Items: items}, loaded: true}).pending())
	if text := string(sent); strings.Count(text, `"transcript_missing"`) != 1 || !strings.Contains(text, `"transcript_missing":true`) {
		t.Fatalf("sent: %s", text)
	}
}

// continuing is a recording of n items, each cut off the one before it at a
// silence the review is asked about, except where apart says otherwise.
func continuing(n int, apart ...int) Input {
	input := Input{Snapshot: "before", ContentKey: "content", Source: "a.wav", Folder: "a"}
	for i := 1; i <= n; i++ {
		silence := int64(800)
		item := Item{ID: int64(i), Position: i, StartMS: int64(i * 2000), EndMS: int64(i*2000 + 1000), Raw: "本文", MayContinue: i > 1, SilenceMS: &silence}
		if i == 1 || slices.Contains(apart, i) {
			item.MayContinue, item.SilenceMS = false, nil
		}
		input.Items = append(input.Items, item)
	}
	return input
}

func TestTheReviewAnswersWhichCutsLieInsideAnAnnouncement(t *testing.T) {
	stub := newGroupStub()
	stub.companion = nil
	stub.inputs[1] = continuing(4, 4)
	yes, no := true, false
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, err := answer(stage, documents)
		items := result.Documents[0].Items
		items[0].ContinuesPrevious = &yes // not asked: nothing is before it
		items[1].ContinuesPrevious, items[1].JoinedTitle, items[1].JoinedSummary = &yes, ptr("到着/案内"), ptr(" ")
		items[2].ContinuesPrevious, items[2].JoinedTitle = &no, ptr("使わない題")
		items[3].ContinuesPrevious, items[3].JoinedTitle = &yes, ptr("尋ねていない")
		return result, err
	}
	if _, err := runGroup(t.Context(), Worker{Store: stub, Files: stub, AI: stub}, stub); err != nil || stub.finished[1] != "" {
		t.Fatal(err, stub.finished)
	}
	if len(stub.shared) != 1 {
		t.Fatalf("%d requests for one recording", len(stub.shared))
	}
	items := stub.plans[1].Items
	if items[0].ContinuesPrevious != nil || !items[1].continues() || *items[1].JoinedTitle != "到着／案内" || items[1].JoinedSummary != nil || *items[1].Title != "題" {
		t.Fatalf("plan %+v %+v", items[0], items[1])
	}
	if items[2].ContinuesPrevious == nil || items[2].continues() || items[2].JoinedTitle != nil || items[3].ContinuesPrevious != nil || items[3].JoinedTitle != nil {
		t.Fatalf("plan %+v %+v", items[2], items[3])
	}
}

func TestALongRecordingIsNotDividedAtACutToBeJudged(t *testing.T) {
	stub := newGroupStub()
	stub.companion = nil
	stub.inputs[1] = continuing(150, 97)
	stub.reply = answer
	if _, err := runGroup(t.Context(), Worker{Store: stub, Files: stub, AI: stub}, stub); err != nil {
		t.Fatal(err)
	}
	if len(stub.shared) != 2 || len(stub.shared[0].documents[0].Items) != 96 {
		t.Fatalf("%d requests, the first of %d items", len(stub.shared), len(stub.shared[0].documents[0].Items))
	}
}

func TestKeepingAnnouncementsWholeTakesNoMoreRequests(t *testing.T) {
	// 200 items fill two requests exactly: moving the end back would make three.
	stub := newGroupStub()
	stub.companion = nil
	stub.inputs[1] = continuing(200, 91, 181)
	stub.reply = answer
	if _, err := runGroup(t.Context(), Worker{Store: stub, Files: stub, AI: stub}, stub); err != nil {
		t.Fatal(err)
	}
	if len(stub.shared) != 2 {
		t.Fatalf("%d requests", len(stub.shared))
	}
	// The cut between them has only one side in the request, so it is not asked about.
	if first := stub.shared[1].documents[0].Items[0]; first.ID != 101 || first.MayContinue || first.SilenceMS != nil {
		t.Fatalf("the second request starts with %+v", first)
	}

	// The rests of two recordings share a request, which leaves room for 5 more items.
	members := func() []*member {
		var result []*member
		for id, count := range []int{150, 145} {
			input := continuing(count, 96, 93)
			result = append(result, &member{job: &Job{ID: int64(id + 1)}, input: input, loaded: true, left: Left{}, sent: map[int64]bool{}})
		}
		return result
	}
	if sizes := rounds(t, members(), requestCapacity); !reflect.DeepEqual(sizes, [][]int{{95}, {100}, {55, 45}}) {
		t.Fatalf("requests %v", sizes)
	}
}

// rounds sends everything and returns how many items of each recording every
// request carried.
func rounds(t *testing.T, members []*member, limit Capacity) [][]int {
	t.Helper()
	var requests [][]int
	for {
		packs := pack(members, limit)
		if len(packs) == 0 {
			return requests
		}
		for _, p := range packs {
			var sizes []int
			for i, document := range p.documents {
				sizes = append(sizes, len(document.Items))
				for _, item := range document.Items {
					if p.members[i].sent[item.ID] {
						t.Fatalf("item %d was sent twice", item.ID)
					}
					p.members[i].sent[item.ID] = true
				}
			}
			requests = append(requests, sizes)
		}
	}
}

func TestAskingAboutCutsNeverTakesMoreRequests(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	limit := Capacity{Documents: 3, Items: 12, Bytes: 4_000}
	moved := 0
	for run := range 500 {
		asking, plain := []*member{}, []*member{}
		for id := range 1 + random.IntN(5) {
			input := continuing(1 + random.IntN(45))
			for i := range input.Items {
				input.Items[i].Raw = strings.Repeat("あ", random.IntN(120))
				if random.IntN(4) == 0 {
					input.Items[i].MayContinue, input.Items[i].SilenceMS = false, nil
				}
			}
			without := Input{Items: slices.Clone(input.Items)}
			for i := range without.Items {
				without.Items[i].MayContinue, without.Items[i].SilenceMS = false, nil
			}
			job := Job{ID: int64(id + 1), ProperNouns: random.IntN(2) == 0}
			asking = append(asking, &member{job: &job, input: input, loaded: true, left: Left{}, sent: map[int64]bool{}})
			plain = append(plain, &member{job: &job, input: without, loaded: true, left: Left{}, sent: map[int64]bool{}})
		}
		with, before := rounds(t, asking, limit), rounds(t, plain, limit)
		if len(with) > len(before) {
			t.Fatalf("run %d: %d requests, %d without asking", run, len(with), len(before))
		}
		if !reflect.DeepEqual(with, before) {
			moved++
		}
	}
	if moved == 0 {
		t.Fatal("no end was ever moved: nothing was tested")
	}
}

func TestProgressSurvivesTheFilesBeingMadeInBetween(t *testing.T) {
	run := func(snapshot, contentKey string) int {
		stub := newGroupStub()
		stub.reply = answer
		before := continuing(2)
		title := "題"
		input, _ := json.Marshal(before)
		progress, _ := json.Marshal(Progress{Text: TextProgress{Items: []Edit{{ID: 1, Title: &title}, {ID: 2, Title: &title}}, Answered: []int64{1, 2}}})
		// The materials were made while the review waited for a quota.
		after := continuing(2, 2)
		after.Snapshot, after.ContentKey = snapshot, contentKey
		stub.inputs[1] = after
		if _, err := (Worker{Store: stub, Files: stub, AI: stub}).Dispatch(t.Context(), []*Job{{ID: 1, Token: "a", TwoStage: true, Input: input, Progress: progress}}); err != nil || stub.finished[1] != "" {
			t.Fatal(err, stub.finished)
		}
		return len(stub.shared)
	}
	if n := run("after", "content"); n != 0 {
		t.Fatalf("the text model was asked again %d times", n)
	}
	// The snapshot leaves out some of what the model reads, such as the
	// destinations: the same snapshot does not make up for a changed key.
	for _, snapshot := range []string{"after", "before"} {
		for _, key := range []string{"changed", ""} {
			if n := run(snapshot, key); n != 1 {
				t.Fatalf("snapshot %q, key %q: asked %d times", snapshot, key, n)
			}
		}
	}
}

func TestProgressWithoutAContentKeyFollowsTheSnapshot(t *testing.T) {
	if !sameContent(Input{Snapshot: "a"}, Input{Snapshot: "a"}) || sameContent(Input{Snapshot: "a"}, Input{Snapshot: "b"}) {
		t.Fatal("a recording without candidates is compared by its snapshot, as before")
	}
}

func TestTheSentencesReachThePlanAsTheModelWroteThem(t *testing.T) {
	// An older Rails still sends units: they do not go on to the model.
	var item Item
	if err := json.Unmarshal([]byte(`{"id":1,"position":1,"start_ms":0,"end_ms":1000,"raw":"次は鶴ガです出口は右です","units":["次は","鶴ガ"]}`), &item); err != nil {
		t.Fatal(err)
	}
	if sent, _ := json.Marshal(item); strings.Contains(string(sent), "units") {
		t.Fatalf("sent %s", sent)
	}
	second := Item{ID: 2, Position: 2, StartMS: 1500, EndMS: 2000, Raw: "続きです"}
	var returned DocumentResult
	if err := json.Unmarshal([]byte(`{"document_id":1,"items":[
		{"id":1,"formatted":"次は鶴ガです\n出口は右です","sentences":["次は鶴ガです","出口は右です"],"starts_sentence":true,
		 "changes":[{"before":"どこにもない","after":"語"}]},
		{"id":2,"formatted":"続きです","sentences":["続きです"],"starts_sentence":false,"changes":[]}]}`), &returned); err != nil {
		t.Fatal(err)
	}
	m := &member{job: &Job{ID: 1}, input: Input{Items: []Item{item, second}}, left: Left{}}
	m.accept(Document{ID: 1, Items: m.input.Items}, returned, "model")
	// A checkpoint in between keeps them.
	saved, _ := json.Marshal(m.progress)
	m.progress = Progress{}
	if err := json.Unmarshal(saved, &m.progress); err != nil {
		t.Fatal(err)
	}
	first := int64(1)
	m.progress.Stations = &StationProgress{Patches: []Patch{{ItemID: &first, Field: "text", Before: "鶴ガ", Occurrence: 1, After: "敦賀"},
		{ItemID: &first, Field: "formatted", Before: "鶴ガ", Occurrence: 1, After: "敦賀"}}}
	plan := m.result()
	if err := Validate(m.input, plan); err != nil {
		t.Fatal(err)
	}
	// The change that does not fit is left out alone. Station names are
	// corrected in the text and the formatted text; the sentences only tell
	// where the text is divided and stay as written.
	edit := plan.Items[0]
	if edit.Text == nil || *edit.Text != "次は敦賀です出口は右です" || *edit.Formatted != "次は敦賀です\n出口は右です" ||
		!slices.Equal(edit.Sentences, []string{"次は鶴ガです", "出口は右です"}) || edit.StartsSentence == nil || !*edit.StartsSentence {
		t.Fatalf("first: %+v", edit)
	}
	if edit := plan.Items[1]; !slices.Equal(edit.Sentences, []string{"続きです"}) || edit.StartsSentence == nil || *edit.StartsSentence {
		t.Fatalf("second: %+v", edit)
	}
}

func TestADeclaredChangeThatCouldNotBePlacedDoesNotCostTheSentences(t *testing.T) {
	// As the model answers: the same mishearing twice, one change for both.
	item := Item{ID: 1, Position: 1, EndMS: 1000, Raw: "お降りなさい、車内にご注意願います。お知らせ願います。お降りなさい、車内にご注意願います。"}
	sentences := []string{"お降りの際、車内にご注意願います。", "お知らせ願います。", "お降りの際、車内にご注意願います。"}
	m := &member{job: &Job{ID: 1}, input: Input{Items: []Item{item}}, left: Left{}}
	formatted := strings.Join(sentences, "\n")
	m.accept(Document{ID: 1, Items: m.input.Items}, DocumentResult{ID: 1, Items: []Edit{{ID: 1, Sentences: sentences, Formatted: &formatted,
		Changes: []Change{{Before: "お降りなさい", After: "お降りの際"}}}}}, "model")
	edit := m.progress.Text.Items[0]
	// The change was not applied, so it is not in the formatted text either.
	if edit.Text != nil || *edit.Formatted != item.Raw || !slices.Equal(edit.Sentences, sentences) || m.left["change_not_applicable"] != 1 || m.left["sentences_differ_from_text"] != 0 {
		t.Fatalf("%+v left %v", edit, m.left)
	}
}

func TestSentencesThatAreNotTheTextAreLeftOutAlone(t *testing.T) {
	starts := false
	item := Item{ID: 1, Position: 1, EndMS: 1000, Raw: "次は新徳です。出口は右です。次は終点です。"}
	changes := []Change{{Before: "新徳", After: "新得"}}
	text := "次は新得です。出口は右です。次は終点です。"
	for name, c := range map[string]struct {
		sentences []string
		kept      bool
	}{
		"whole":                   {[]string{"次は新得です。", "出口は右です。", "次は終点です。"}, true},
		"divided elsewhere":       {[]string{"次は", "新得です、出口は右です", "次は終点です"}, true},
		"one left out":            {[]string{"次は新得です。", "次は終点です。"}, false},
		"one repeated":            {[]string{"次は新得です。", "出口は右です。", "出口は右です。", "次は終点です。"}, false},
		"reordered":               {[]string{"次は新得です。", "次は終点です。", "出口は右です。"}, false},
		"reworded":                {[]string{"次は新得です。", "出口は右側です。", "次は終点です。"}, false},
		"without the correction":  {[]string{"次は新徳です。", "出口は右です。", "次は終点です。"}, true},
		"only whether it follows": {nil, false},
	} {
		formatted := strings.Join(c.sentences, "\n")
		m := &member{job: &Job{ID: 1}, input: Input{Items: []Item{item}}, left: Left{}}
		m.accept(Document{ID: 1, Items: m.input.Items}, DocumentResult{ID: 1, Items: []Edit{{ID: 1, Title: ptr("題"), Summary: ptr("要約"),
			Formatted: &formatted, Changes: changes, Sentences: c.sentences, StartsSentence: &starts}}}, "model")
		edit := m.progress.Text.Items[0]
		// Names, summary and correction do not depend on the sentences.
		if *edit.Title != "題" || *edit.Summary != "要約" || edit.Text == nil || *edit.Text != text {
			t.Errorf("%s: %+v", name, edit)
		}
		if c.kept != (len(edit.Sentences) > 0) || c.kept != (edit.StartsSentence != nil) {
			t.Errorf("%s: sentences %v %v", name, edit.Sentences, edit.StartsSentence)
		}
		// What is shown has the corrections that were applied, and no others.
		want := text
		if c.kept && name != "without the correction" {
			want = formatted
		}
		if *edit.Formatted != want {
			t.Errorf("%s: formatted %q", name, *edit.Formatted)
		}
	}
}

func TestDeclaredChangesExplainOnlyWhatTheyCanMakeOfTheText(t *testing.T) {
	const next, exit = "次は鶴橋です。", "出口は右です。"
	for name, c := range map[string]struct {
		base, sentences string
		changes         []Change
		want            bool
	}{
		"added, from a text that is not there":    {next, next + exit, []Change{{Before: next + exit, After: next}}, false},
		"added, to a text that is not there":      {next, next + exit, []Change{{Before: "終点です。", After: exit}}, false},
		"left out, by a change that adds it":      {next + exit, next, []Change{{Before: next, After: next + exit}}, false},
		"left out, from a text that is not there": {next + exit, next, []Change{{Before: next + exit + "終点です。", After: next}}, false},
		"left out, beside a change":               {next + exit, "次は敦賀です。", []Change{{Before: "鶴橋", After: "敦賀"}}, false},
		"reordered":                               {next + exit, exit + next, []Change{{Before: "鶴橋", After: "敦賀"}}, false},
		"made":                                    {next + exit, "次は敦賀です。" + exit, []Change{{Before: "鶴橋", After: "敦賀"}}, true},
		"not made":                                {next + exit, next + exit, []Change{{Before: "鶴橋", After: "敦賀"}}, true},
		"made in one of two places":               {"鶴橋、鶴橋です。", "敦賀、鶴橋です。", []Change{{Before: "鶴橋", After: "敦賀"}}, true},
		"longer by a change":                      {"電車まいります。", "電車がまいります。", []Change{{Before: "電車", After: "電車が"}}, true},
		"two changes where the first could begin": {"鶴橋です。", "鶴見です。", []Change{{Before: "鶴", After: "敦"}, {Before: "鶴橋", After: "鶴見"}}, true},
		"a change of a change":                    {"鶴橋です。", "福井です。", []Change{{Before: "鶴橋", After: "敦賀"}, {Before: "敦賀", After: "福井"}}, false},
		"in a repetition":                         {strings.Repeat("はい", 200), strings.Repeat("はい", 150), []Change{{Before: "はいはい", After: "はい"}}, true},
		"too short for a repetition":              {strings.Repeat("はい", 200), strings.Repeat("はい", 99), []Change{{Before: "はいはい", After: "はい"}}, false},
		"only punctuation":                        {"次は鶴橋です出口は右です", next + exit, []Change{{Before: "です", After: "です。"}}, true},
	} {
		if got := writes(c.base, c.changes, c.sentences); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestTheNamingExamplesOfARecordingReachOnlyTheTextModel(t *testing.T) {
	stub := newGroupStub()
	examples := []string{"駅名_放送種別", "東京駅_発車放送"}
	first := stub.inputs[1]
	first.NamingExamples, first.NamesRecording = examples, true
	stub.inputs[1] = first
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		result, err := answer(stage, documents)
		for i := range result.Documents {
			item := result.Documents[i].Items[0].ID
			result.Documents[i].Mentions = []StationMention{{ItemID: item, Text: "新得", Role: "stop"}}
		}
		return result, err
	}
	stub.decide = func(StationQuestion) (StationAnswer, error) { return StationAnswer{}, nil }
	jobs := []*Job{{ID: 1, Token: "a", TwoStage: true, ProperNouns: true}, {ID: 2, Token: "b", TwoStage: true, ProperNouns: true}}
	if wait, err := worker(stub).Dispatch(context.Background(), jobs); wait != nil || err != nil {
		t.Fatal(wait, err)
	}
	// One request as before, and the other recording is not given them.
	if len(stub.shared) != 1 || len(stub.shared[0].documents) != 2 {
		t.Fatalf("requests: %+v", stub.shared)
	}
	for _, document := range stub.shared[0].documents {
		wanted := document.ID == 1
		if (len(document.NamingExamples) > 0) != wanted || document.NamesRecording != wanted {
			t.Fatalf("document %d: %v %v", document.ID, document.NamingExamples, document.NamesRecording)
		}
	}
	if len(stub.questions) == 0 {
		t.Fatal("the decision model was not asked")
	}
	for _, question := range stub.questions {
		body, err := json.Marshal(question)
		if err != nil {
			t.Fatal(err)
		}
		for _, example := range examples {
			if strings.Contains(string(body), example) {
				t.Fatalf("the decision model was given %q", example)
			}
		}
	}
	// A name that does not follow the form is a name like any other.
	if plan := stub.plans[1]; len(plan.Items) != 1 || plan.Items[0].Title == nil || *plan.Items[0].Title != "題" || stub.finished[1] != "" {
		t.Fatalf("plan %+v, finished %q", plan, stub.finished[1])
	}
}
