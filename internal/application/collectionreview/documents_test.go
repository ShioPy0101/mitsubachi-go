package collectionreview

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

// groupStub serves several reviews of one member and records every request.
type groupStub struct {
	mu        sync.Mutex
	inputs    map[int64]Input
	companion []Job
	finished  map[int64]string
	records   map[int64][]StageRecord
	progress  map[int64]Progress
	shared    []sharedRequest
	requests  []Input
	reply     func(stage string, documents []Document) (DocumentsResult, error)
	expired   map[int64]bool
}

type sharedRequest struct {
	stage     string
	documents []Document
}

func (s *groupStub) Claim(context.Context) (*Job, error) {
	return &Job{ID: 1, Token: "a", TwoStage: true}, nil
}
func (s *groupStub) ClaimCompanions(_ context.Context, lead Job, limit int) ([]Job, error) {
	if lead.ID != 1 || limit != 4 {
		return nil, nil
	}
	return s.companion, nil
}
func (s *groupStub) RenewLease(_ context.Context, job Job) error {
	if s.expired[job.ID] {
		return errors.New("lease expired")
	}
	return nil
}
func (s *groupStub) Checkpoint(context.Context, Job, Input, Result) error { return nil }
func (s *groupStub) SaveProgress(_ context.Context, job Job, _ Input, progress Progress, record StageRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[job.ID] = append(s.records[job.ID], record)
	s.progress[job.ID] = progress
	return nil
}
func (s *groupStub) RecordProviderPosts(context.Context, Job, string, []audioanalysis.ProviderPost) error {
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
func (s *groupStub) ApplyCollection(context.Context, Job) error { return nil }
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
func (s *groupStub) ReviewDocuments(_ context.Context, stage string, documents []Document) (DocumentsResult, error) {
	s.mu.Lock()
	s.shared = append(s.shared, sharedRequest{stage, documents})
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
	}
}

// answer replies to every item of every document correctly.
func answer(stage string, documents []Document) (DocumentsResult, error) {
	result := DocumentsResult{RequestID: "r-" + stage, Usage: &Usage{InputTokens: 100, OutputTokens: 50}}
	for _, document := range documents {
		returned := DocumentResult{ID: document.ID}
		for _, item := range document.Items {
			edit := Edit{ID: item.ID}
			if stage == "full" && item.Raw == "新徳です" {
				edit.Changes = []Change{{Before: "新徳", After: "新得", Reason: "地名"}}
			}
			if stage != "syntax" {
				edit.Title, edit.Summary, edit.Formatted = ptr("題"), ptr("要約"), ptr("本文")
			}
			if stage == "syntax" {
				result.Items = append(result.Items, edit)
			} else {
				returned.Items = append(returned.Items, edit)
			}
		}
		if stage != "syntax" {
			result.Documents = append(result.Documents, returned)
		}
	}
	return result, nil
}

func worker(stub *groupStub, mode Aggregation) Worker {
	return Worker{Store: stub, Files: stub, AI: stub, Aggregation: mode, Documents: 5}
}

func TestStagedSharesSyntaxThenOrganizationAcrossTheMembersReviews(t *testing.T) {
	stub := newGroupStub()
	stub.reply = answer
	if _, err := worker(stub, AggregateStaged).RunOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(stub.shared) != 2 || stub.shared[0].stage != "syntax" || stub.shared[1].stage != "organization" ||
		len(stub.shared[1].documents) != 3 {
		t.Fatalf("expected one shared syntax and one shared organization request: %+v", stub.shared)
	}
	organization := stub.shared[1].documents
	if organization[1].ID != 2 || len(organization[1].Destinations) != 1 || organization[0].Destinations != nil {
		t.Fatalf("each document must carry only its own folder and destinations: %+v", organization)
	}
	if len(stub.requests) != 0 {
		t.Fatalf("no review should need its own request: %+v", stub.requests)
	}
	for id := int64(1); id <= 3; id++ {
		if code, ok := stub.finished[id]; !ok || code != "" {
			t.Fatalf("review %d did not finish: %v", id, stub.finished)
		}
	}
	// Each shared request is counted once, on the first review.
	primaries := 0
	for _, records := range stub.records {
		for _, record := range records {
			if record.Documents != 3 {
				t.Fatalf("aggregate size not recorded: %+v", record)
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
	if primaries != 2 {
		t.Fatalf("expected one primary record per request, got %d", primaries)
	}
}

func TestFullCorrectsAndOrganizesInOneRequestKeepingTheCorrections(t *testing.T) {
	stub := newGroupStub()
	stub.reply = answer
	if _, err := worker(stub, AggregateFull).RunOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(stub.shared) != 1 || stub.shared[0].stage != "full" || len(stub.requests) != 0 {
		t.Fatalf("expected a single full request: shared=%+v own=%d", stub.shared, len(stub.requests))
	}
	progress := stub.progress[1]
	if len(progress.Syntax) != 1 || progress.Syntax[0].Text == nil || *progress.Syntax[0].Text != "新得です" ||
		len(progress.Organization.Items) != 1 {
		t.Fatalf("corrections and names were not both kept: %+v", progress)
	}
}

func TestInvalidOrForeignResultsAreRetriedOnlyForThatReview(t *testing.T) {
	stub := newGroupStub()
	calls := 0
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		calls++
		result, _ := answer(stage, documents)
		if stage == "organization" && calls == 2 {
			for i := range result.Documents {
				switch result.Documents[i].ID {
				case 1:
					// Document 1 answers with an item of document 2.
					result.Documents[i].Items[0].ID = 21
				case 2:
					// Document 2 is answered twice: neither copy is kept.
					result.Documents = append(result.Documents, result.Documents[i])
				}
			}
		}
		return result, nil
	}
	if _, err := worker(stub, AggregateStaged).RunOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The round shares its retry: reviews 1 and 2 are sent again together.
	if len(stub.shared) != 3 || len(stub.shared[2].documents) != 2 || stub.shared[2].documents[0].ID != 1 {
		t.Fatalf("unexpected requests: %+v", stub.shared)
	}
	if len(stub.records[3]) != 2 || len(stub.requests) != 0 {
		t.Fatalf("review 3 kept its results; nothing should go alone: %+v %d", stub.records[3], len(stub.requests))
	}
}

func TestAnInterruptedReviewDoesNotStopTheOthers(t *testing.T) {
	stub := newGroupStub()
	stub.reply = answer
	stub.expired[2] = true
	if _, err := worker(stub, AggregateStaged).RunOne(t.Context()); err == nil {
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

func TestATruncatedSharedRequestIsSplit(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(stage string, documents []Document) (DocumentsResult, error) {
		if len(documents) > 1 {
			return DocumentsResult{}, &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Code: "provider_output_truncated"}}
		}
		return answer(stage, documents)
	}
	if _, err := worker(stub, AggregateFull).RunOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	singles := 0
	for _, request := range stub.shared {
		if len(request.documents) == 1 {
			singles++
		}
	}
	if singles != 3 || len(stub.requests) != 0 {
		t.Fatalf("expected the request to be split down to each recording: %+v", stub.shared)
	}
}

func TestAQuotaWaitOfASharedRequestDefersEveryReview(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(string, []Document) (DocumentsResult, error) {
		return DocumentsResult{}, &audioanalysis.GatewayError{RetryAt: time.Now().Add(time.Minute), RejectedBeforeInference: true,
			Failure: audioanalysis.Failure{GatewayStatus: 429, Code: "quota_rpm"}}
	}
	if _, err := worker(stub, AggregateFull).RunOne(t.Context()); err != nil {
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

func TestFileModeKeepsEachReviewOnItsOwnRequests(t *testing.T) {
	stub := newGroupStub()
	stub.reply = answer
	if _, err := worker(stub, AggregateNone).RunOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(stub.shared) != 0 || len(stub.requests) != 2 {
		t.Fatalf("file mode must not share: shared=%d own=%d", len(stub.shared), len(stub.requests))
	}
}
