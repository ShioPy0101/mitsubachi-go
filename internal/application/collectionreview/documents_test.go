package collectionreview

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

// groupStub serves several reviews of one member.
type groupStub struct {
	mu        sync.Mutex
	inputs    map[int64]Input
	companion []Job
	finished  map[int64]string
	saved     map[int64]int
	documents [][]SyntaxDocument
	requests  []Input
	reply     func([]SyntaxDocument) (Result, error)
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
func (s *groupStub) RenewLease(context.Context, Job) error { return nil }
func (s *groupStub) Checkpoint(context.Context, Job, Input, Result) error {
	return nil
}
func (s *groupStub) SaveProgress(_ context.Context, job Job, _ Input, progress Progress, stage, _ string, count int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stage == "syntax" {
		s.saved[job.ID] += count
	}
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
	summary, formatted := "要約", "本文"
	result := Result{}
	for _, item := range input.Items {
		edit := Edit{ID: item.ID}
		if input.Stage == "organization" {
			edit.Summary, edit.Formatted = &summary, &formatted
		}
		result.Items = append(result.Items, edit)
	}
	return result, nil
}
func (s *groupStub) ReviewSyntaxDocuments(_ context.Context, documents []SyntaxDocument) (Result, error) {
	s.mu.Lock()
	s.documents = append(s.documents, documents)
	s.mu.Unlock()
	return s.reply(documents)
}

func newGroupStub() *groupStub {
	return &groupStub{
		inputs: map[int64]Input{
			1: {Snapshot: "1", Source: "a.wav", Items: []Item{{ID: 11, Position: 1, EndMS: 1, Raw: "一"}}},
			2: {Snapshot: "2", Source: "b.wav", Items: []Item{{ID: 21, Position: 1, EndMS: 1, Raw: "二"}, {ID: 22, Position: 2, StartMS: 1, EndMS: 2, Raw: "三"}}},
			3: {Snapshot: "3", Source: "c.wav", Items: []Item{{ID: 31, Position: 1, EndMS: 1, Raw: "四"}}},
		},
		companion: []Job{{ID: 2, Token: "b", TwoStage: true}, {ID: 3, Token: "c", TwoStage: true}},
		finished:  map[int64]string{},
		saved:     map[int64]int{},
	}
}

func everyItem(documents []SyntaxDocument) Result {
	var result Result
	for _, document := range documents {
		for _, item := range document.Items {
			result.Items = append(result.Items, Edit{ID: item.ID})
		}
	}
	return result
}

func TestSyntaxOfAMembersReviewsSharesOneRequestAndNamingStaysPerReview(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(documents []SyntaxDocument) (Result, error) { return everyItem(documents), nil }
	worker := Worker{Store: stub, Files: stub, AI: stub, SyntaxDocuments: 5}
	if _, err := worker.RunOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(stub.documents) != 1 || len(stub.documents[0]) != 3 || stub.documents[0][1].Source != "b.wav" {
		t.Fatalf("syntax was not sent as one request of three documents: %+v", stub.documents)
	}
	for _, request := range stub.requests {
		if request.Stage != "organization" || len(request.Items) != len(stub.inputs[request.Items[0].ID/10].Items) {
			t.Fatalf("a review sent more than its own naming request: %+v", request)
		}
	}
	if len(stub.requests) != 3 || stub.saved[1] != 1 || stub.saved[2] != 2 || stub.saved[3] != 1 {
		t.Fatalf("requests=%d saved=%v", len(stub.requests), stub.saved)
	}
	for id := int64(1); id <= 3; id++ {
		if code, ok := stub.finished[id]; !ok || code != "" {
			t.Fatalf("review %d did not finish: %v", id, stub.finished)
		}
	}
}

func TestMissingDocumentItemsAreCorrectedByTheirOwnReview(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func(documents []SyntaxDocument) (Result, error) {
		result := everyItem(documents)
		result.Items = result.Items[:1] // only item 11 came back
		return result, nil
	}
	worker := Worker{Store: stub, Files: stub, AI: stub, SyntaxDocuments: 5}
	if _, err := worker.RunOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	own := map[int64]bool{}
	for _, request := range stub.requests {
		if request.Stage == "syntax" {
			own[request.Items[0].ID/10] = true
		}
	}
	if own[1] || !own[2] || !own[3] {
		t.Fatalf("only the reviews with missing items should send their own syntax: %v", own)
	}
}

func TestAQuotaWaitOfTheSharedSyntaxRequestDefersEveryReview(t *testing.T) {
	stub := newGroupStub()
	stub.reply = func([]SyntaxDocument) (Result, error) {
		return Result{}, &audioanalysis.GatewayError{RetryAt: time.Now().Add(time.Minute), RejectedBeforeInference: true,
			Failure: audioanalysis.Failure{GatewayStatus: 429, Code: "quota_rpm"}}
	}
	worker := Worker{Store: stub, Files: stub, AI: stub, SyntaxDocuments: 5}
	if _, err := worker.RunOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(stub.requests) != 0 || len(stub.finished) != 3 || stub.finished[2] != "review_provider_failed" {
		t.Fatalf("reviews must wait together: requests=%d finished=%v", len(stub.requests), stub.finished)
	}
	encoded, _ := json.Marshal(stub.documents)
	if len(stub.documents) != 1 || len(encoded) == 0 {
		t.Fatal("the shared request was not sent once")
	}
}
