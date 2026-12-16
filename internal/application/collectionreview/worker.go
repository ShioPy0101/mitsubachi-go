package collectionreview

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

var ErrApplyRejected = errors.New("collection application rejected")

// ErrSourceUnavailable marks an input that could not be read because the
// application was unreachable or failed, not because the request was refused.
// Reading it again later can succeed.
var ErrSourceUnavailable = errors.New("collection source temporarily unavailable")

type Item struct {
	ID               int64    `json:"id"`
	Position         int      `json:"position"`
	StartMS          int64    `json:"start_ms"`
	EndMS            int64    `json:"end_ms"`
	Filename         string   `json:"filename"`
	Raw              string   `json:"raw"`
	Corrected        *string  `json:"corrected"`
	Formatted        *string  `json:"formatted"`
	ProposedFilename *string  `json:"proposed_filename"`
	Entities         []string `json:"entities"`
}

type Destination struct {
	ID   int64  `json:"id"`
	Path string `json:"path"`
}

type Input struct {
	GroupContext []string      `json:"group_context,omitempty"`
	Stage        string        `json:"stage,omitempty"`
	FolderHint   *string       `json:"folder_hint,omitempty"`
	Destinations []Destination `json:"destinations,omitempty"`
	Snapshot     string        `json:"snapshot,omitempty"`
	Source       string        `json:"source_filename"`
	Folder       string        `json:"folder_name"`
	Items        []Item        `json:"items"`
}

type Change struct {
	Before string `json:"before"`
	After  string `json:"after"`
	Reason string `json:"reason"`
}

type Edit struct {
	Category  *string  `json:"category,omitempty"`
	Entities  []string `json:"entities,omitempty"`
	Keywords  []string `json:"keywords,omitempty"`
	Summary   *string  `json:"summary,omitempty"`
	Formatted *string  `json:"formatted,omitempty"`
	ID        int64    `json:"id"`
	Text      *string  `json:"text"`
	Title     *string  `json:"title"`
	Changes   []Change `json:"changes"`
}

type Result struct {
	ProviderPosts []audioanalysis.ProviderPost `json:"provider_posts,omitempty"`
	RequestID     string                       `json:"request_id,omitempty"`
	DestinationID *int64                       `json:"destination_id,omitempty"`
	Folder        *string                      `json:"folder_title"`
	Items         []Edit                       `json:"items"`
	Context       *GroupContext                `json:"context,omitempty"`
	Usage         *Usage                       `json:"usage,omitempty"`
}

type GroupContext struct {
	Theme        *string        `json:"theme"`
	Observations []ContextPoint `json:"observations"`
	Hypotheses   []ContextPoint `json:"hypotheses"`
}

type ContextPoint struct {
	Description string  `json:"description"`
	ItemIDs     []int64 `json:"item_ids"`
}

type Job struct {
	MayHaveInferred bool
	TwoStage        bool
	Progress        json.RawMessage
	ID              int64
	Token           string
	Input           json.RawMessage
	Plan            json.RawMessage
}

type Store interface {
	Claim(context.Context) (*Job, error)
	ClaimCompanions(context.Context, Job, int) ([]Job, error)
	RenewLease(context.Context, Job) error
	Checkpoint(context.Context, Job, Input, Result) error
	SaveProgress(context.Context, Job, Input, Progress, StageRecord) error
	RecordProviderPosts(context.Context, Job, string, []audioanalysis.ProviderPost) error
	Finish(context.Context, Job, string, error) error
}

type Files interface {
	CollectionInput(context.Context, Job) (Input, error)
	ApplyCollection(context.Context, Job) error
}

type Provider interface {
	ReviewCollection(context.Context, Input) (Result, error)
}

// Document is one source recording in a shared request. Its id is the
// review's job id; its folder, destinations and hint are its own.
type Document struct {
	ID           int64         `json:"document_id,omitempty"`
	Source       string        `json:"source_filename"`
	Folder       string        `json:"folder_name"`
	FolderHint   *string       `json:"folder_hint,omitempty"`
	Destinations []Destination `json:"destinations,omitempty"`
	Items        []Item        `json:"items"`
}

// DocumentResult is one document's part of a shared organization or full
// response.
type DocumentResult struct {
	ID            int64   `json:"document_id"`
	Folder        *string `json:"folder_title"`
	DestinationID *int64  `json:"destination_id"`
	Items         []Edit  `json:"items"`
}

// Usage is what the provider reported for one request.
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// DocumentsResult answers a shared request: Items for the syntax stage,
// Documents for organization and full.
type DocumentsResult struct {
	ProviderPosts []audioanalysis.ProviderPost `json:"provider_posts,omitempty"`
	RequestID     string                       `json:"request_id,omitempty"`
	Items         []Edit                       `json:"items"`
	Documents     []DocumentResult             `json:"documents"`
	Usage         *Usage                       `json:"usage,omitempty"`
}

// DocumentProvider reviews several independent recordings in one request.
type DocumentProvider interface {
	ReviewDocuments(ctx context.Context, stage string, documents []Document) (DocumentsResult, error)
}

// Aggregation is how reviews of one member share provider requests.
type Aggregation string

const (
	// AggregateNone sends each review on its own requests.
	AggregateNone Aggregation = "file"
	// AggregateSyntax shares only the syntax stage.
	AggregateSyntax Aggregation = "syntax"
	// AggregateStaged shares the syntax stage, then the organization stage.
	AggregateStaged Aggregation = "staged"
	// AggregateFull corrects and organizes in one shared request; what it
	// leaves undone goes through the staged rounds.
	AggregateFull Aggregation = "full"
)

// rounds lists the shared stages of a mode, in order.
func (a Aggregation) rounds() []string {
	switch a {
	case AggregateSyntax:
		return []string{"syntax"}
	case AggregateStaged:
		return []string{"syntax", "organization"}
	case AggregateFull:
		return []string{"full", "syntax", "organization"}
	}
	return nil
}

// ParseAggregation reads a mode name; unknown names mean AggregateNone.
func ParseAggregation(name string) Aggregation {
	switch mode := Aggregation(name); mode {
	case AggregateSyntax, AggregateStaged, AggregateFull:
		return mode
	}
	return AggregateNone
}

// StageRecord describes the request whose results a progress save holds.
type StageRecord struct {
	Stage     string
	RequestID string
	Saved     int
	// Documents is how many recordings shared the request (0 for a review's
	// own request). Only the primary review carries the request's count and
	// tokens, so a shared request is counted once.
	Documents int
	Primary   bool
	Usage     *Usage
}

type Worker struct {
	Store Store
	Files Files
	AI    Provider
	// Aggregation and Documents decide how reviews of one member share
	// requests, and at most how many recordings one request holds.
	Aggregation Aggregation
	Documents   int
}

func (w Worker) RunOne(ctx context.Context) (bool, error) {
	job, err := w.Store.Claim(ctx)
	if err != nil || job == nil {
		return false, err
	}
	jobs := []*Job{job}
	_, shares := w.AI.(DocumentProvider)
	shares = shares && w.Aggregation != AggregateNone && job.TwoStage && len(job.Plan) == 0
	if shares && w.Documents > 1 && len(job.Progress) == 0 {
		more, err := w.Store.ClaimCompanions(ctx, *job, w.Documents-1)
		if err != nil {
			slog.Warn("collection review companions could not be claimed", "audio_job_id", job.ID)
		}
		for i := range more {
			jobs = append(jobs, &more[i])
		}
	}
	// One recording gains nothing from sharing only its syntax request.
	if !shares || (len(jobs) == 1 && w.Aggregation == AggregateSyntax) {
		return true, w.run(ctx, job)
	}
	if waitErr := w.together(ctx, jobs); waitErr != nil {
		// A shared request waits for a quota: every review waits with it.
		var errs []error
		for _, job := range jobs {
			finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			errs = append(errs, w.Store.Finish(finish, *job, "review_provider_failed", waitErr))
			cancel()
		}
		return true, errors.Join(errs...)
	}
	// Each review finishes on its own: what the shared requests saved is
	// skipped, anything missing is requested for that review alone, and the
	// result is applied. The reviews run side by side.
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, job := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = w.run(ctx, job)
		}()
	}
	wg.Wait()
	return true, errors.Join(errs...)
}

// run reviews one claimed job to the end.
func (w Worker) run(ctx context.Context, job *Job) error {
	var err error
	tracked := &trackedProvider{provider: w.AI, store: w.Store, job: job}
	w.AI = tracked
	fail := func(code string, cause error) error {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return errors.Join(cause, w.Store.Finish(finish, *job, code, cause))
	}
	var input Input
	var result Result
	if len(job.Plan) > 0 {
		if err := errors.Join(json.Unmarshal(job.Input, &input), json.Unmarshal(job.Plan, &result)); err != nil {
			return fail("review_apply_rejected", err)
		}
		if err := Validate(input, result); err != nil {
			return fail("review_apply_rejected", err)
		}
	} else {
		input, err = w.Files.CollectionInput(ctx, *job)
		if err != nil {
			return fail("review_source_unavailable", err)
		}
		if job.TwoStage {
			result, err = w.runStages(ctx, *job, input)
		} else {
			result, err = w.reviewAndAudit(ctx, *job, input)
		}
		if err != nil {
			return fail("review_provider_failed", err)
		}
		if err := Validate(input, result); err != nil {
			return fail("review_invalid", err)
		}
		if err := w.Store.Checkpoint(ctx, *job, input, result); err != nil {
			return fail("review_checkpoint_failed", err)
		}
	}
	if err := w.Files.ApplyCollection(ctx, *job); err != nil {
		if errors.Is(err, ErrApplyRejected) {
			return fail("review_apply_rejected", err)
		}
		return fail("review_apply_failed", err)
	}
	return w.Store.Finish(ctx, *job, "", nil)
}

type trackedProvider struct {
	provider Provider
	store    Store
	job      *Job
}

func (p *trackedProvider) ReviewCollection(ctx context.Context, input Input) (Result, error) {
	// Refresh only a live lease before each provider call. Returned results still
	// have to pass the lease check when checkpointed or applied.
	if err := p.store.RenewLease(ctx, *p.job); err != nil {
		return Result{}, err
	}
	result, err := p.provider.ReviewCollection(ctx, input)
	var denial *audioanalysis.GatewayError
	if !errors.As(err, &denial) || !denial.RejectedBeforeInference {
		p.job.MayHaveInferred = true
	}
	return result, err
}

func (w Worker) reviewAndAudit(ctx context.Context, job Job, input Input) (Result, error) {
	result, err := w.AI.ReviewCollection(ctx, input)
	posts := result.ProviderPosts
	result.ProviderPosts = nil
	var upstream *audioanalysis.GatewayError
	if errors.As(err, &upstream) {
		posts = upstream.Failure.ProviderPosts
	}
	if len(posts) == 0 {
		return result, err
	}

	audit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return result, errors.Join(err, w.Store.RecordProviderPosts(audit, job, input.Stage, posts))
}

func Validate(input Input, result Result) error {
	if len(input.Items) == 0 || len(input.Items) != len(result.Items) || !validName(result.Folder) {
		return errors.New("invalid collection result")
	}
	if result.DestinationID != nil {
		allowed := false
		for _, destination := range input.Destinations {
			if destination.ID == *result.DestinationID {
				allowed = true
				break
			}
		}
		if !allowed {
			return errors.New("collection references an unlisted destination")
		}
	}
	expected := make(map[int64]string, len(input.Items))
	for _, item := range input.Items {
		transcript := item.Raw
		if item.Corrected != nil && strings.TrimSpace(*item.Corrected) != "" {
			transcript = *item.Corrected
		}
		expected[item.ID] = transcript
	}
	if result.Context != nil {
		for _, points := range [][]ContextPoint{result.Context.Observations, result.Context.Hypotheses} {
			if len(points) > 20 {
				return errors.New("too many context points")
			}
			for _, point := range points {
				if strings.TrimSpace(point.Description) == "" || len(point.ItemIDs) == 0 {
					return errors.New("context point has no evidence")
				}
				for _, id := range point.ItemIDs {
					if _, ok := expected[id]; !ok {
						return errors.New("context references an unrelated item")
					}
				}
			}
		}
	}
	for index, edit := range result.Items {
		transcript, exists := expected[edit.ID]
		if !exists || edit.ID != input.Items[index].ID || !validName(edit.Title) || len(edit.Changes) > 50 {
			return errors.New("invalid collection edit")
		}
		if edit.Text == nil {
			if len(edit.Changes) != 0 {
				return errors.New("missing text for a collection correction")
			}
		} else if strings.TrimSpace(*edit.Text) == "" || utf8.RuneCountInString(*edit.Text) > 18_000 ||
			!matchesTextEdits(transcript, *edit.Text, edit.Changes) {
			return errors.New("collection text contains an undeclared correction")
		}
		delete(expected, edit.ID)
	}
	return nil
}

// matchesTextEdits preserves the text between the declared replacements, including
// later occurrences of the same phrase that the review decided to leave alone.
func matchesTextEdits(original, revised string, changes []Change) bool {
	for _, change := range changes {
		if change.Before == "" || change.After == "" || change.Before == change.After ||
			strings.TrimSpace(change.Reason) == "" || utf8.RuneCountInString(change.Reason) > 300 {
			return false
		}
		prefix := 0
		for prefix < min(len(original), len(revised)) && original[prefix] == revised[prefix] {
			prefix++
		}
		for offset := 0; ; {
			match := strings.Index(original[offset:], change.Before)
			if match < 0 || offset+match > prefix {
				return false
			}
			start := offset + match
			if strings.HasPrefix(revised[start:], change.After) {
				original = original[start+len(change.Before):]
				revised = revised[start+len(change.After):]
				break
			}
			offset = start + len(change.Before)
		}
	}
	return original == revised
}

func validName(name *string) bool {
	if name == nil {
		return true
	}
	return *name == strings.TrimSpace(*name) && *name != "." && *name != ".." &&
		len(*name) > 0 && len(*name) <= 180 &&
		strings.IndexFunc(*name, func(value rune) bool {
			return unicode.IsControl(value) || unicode.Is(unicode.Cf, value) || strings.ContainsRune(`<>:"/\|?*`, value)
		}) < 0
}
