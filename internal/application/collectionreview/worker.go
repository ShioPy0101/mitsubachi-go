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

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

var ErrApplyRejected = errors.New("collection application rejected")

// ErrSourceChanged marks a plan made for materials that have changed since:
// the result is stale, not wrong, and is not applied.
var ErrSourceChanged = errors.New("collection materials changed after the review")

// ErrSourceUnavailable marks an input that could not be read because the
// application was unreachable or failed, not because the request was refused.
// Reading it again later can succeed.
var ErrSourceUnavailable = errors.New("collection source temporarily unavailable")

type Item struct {
	ID       int64  `json:"id"`
	Position int    `json:"position"`
	StartMS  int64  `json:"start_ms"`
	EndMS    int64  `json:"end_ms"`
	Filename string `json:"filename"`
	Raw      string `json:"raw"`
	// TranscriptMissing tells that part of the item's audio has no transcript
	// (which is not silence), so that nothing is made up for it.
	TranscriptMissing bool    `json:"transcript_missing,omitempty"`
	Corrected         *string `json:"corrected"`
	Formatted         *string `json:"formatted"`
	ProposedFilename  *string `json:"proposed_filename"`
	// MayContinue marks an item cut off the one before it at a silence short
	// enough to lie inside one announcement (audio.ContinuationSilence): the
	// review says whether it does. SilenceMS is that silence in the source.
	MayContinue bool   `json:"may_continue,omitempty"`
	SilenceMS   *int64 `json:"silence_ms,omitempty"`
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
	// ContentKey names what the review reads of the recording, apart from its
	// files: progress saved before the files were made still holds after.
	ContentKey string `json:"content_key,omitempty"`
	Source     string `json:"source_filename"`
	Folder     string `json:"folder_name"`
	Items      []Item `json:"items"`
	// Tags are the organization's tags. Nil: its policy does not tag
	// automatically. Empty: it does, and there is no tag yet.
	Tags *[]Tag `json:"tags,omitempty"`
	// Placement is nil unless the files are to be placed by their content.
	Placement *Placement `json:"placement,omitempty"`
	// NamingExamples are names, or forms of names, that the organization wants
	// for its files. Only the text model, which names them, is given these.
	NamingExamples []string `json:"naming_examples,omitempty"`
	// NamesRecording tells that the folder's name becomes the name of the
	// recording's own file.
	NamesRecording bool `json:"names_recording,omitempty"`
}

type Change struct {
	Before string `json:"before"`
	After  string `json:"after"`
}

type Edit struct {
	Summary   *string `json:"summary,omitempty"`
	Formatted *string `json:"formatted,omitempty"`
	ID        int64   `json:"id"`
	// Model is the model whose answer named and summarized the item; empty
	// for an item that kept its name and text.
	Model string  `json:"model,omitempty"`
	Text  *string `json:"text"`
	Title *string `json:"title"`
	// TextModelText is the transcript as the text model corrected it, before
	// station names were decided. Rails keeps it for the history shown to
	// system administrators. Only a plan has it, and only for an item the
	// text model answered.
	TextModelText *string  `json:"text_model_text,omitempty"`
	Changes       []Change `json:"changes"`
	// Sentences are the corrected text as the text model divided it. They are
	// only passed on: Rails, which has the words, finds where in them each
	// sentence starts. Station names are not corrected in them (Formatted, made
	// of them by the Gateway, is what is shown).
	Sentences []string `json:"sentences,omitempty"`
	// StartsSentence is false when the item goes on with the sentence of the
	// item before it. Nil: not told.
	StartsSentence *bool `json:"starts_sentence,omitempty"`
	// ContinuesPrevious is the review's answer for an item that MayContinue:
	// true when one announcement was cut in two before it. Nil is no answer,
	// and leaves the two apart like false. It is not about sentences
	// (StartsSentence).
	ContinuesPrevious *bool `json:"continues_previous,omitempty"`
	// JoinedTitle and JoinedSummary are for the whole from the start of that
	// announcement up to this item. Title and Summary stay the item's own.
	JoinedTitle   *string `json:"joined_title,omitempty"`
	JoinedSummary *string `json:"joined_summary,omitempty"`
}

// continues reports that the item was judged to go on from the one before it.
func (e Edit) continues() bool { return e.ContinuesPrevious != nil && *e.ContinuesPrevious }

type Result struct {
	Computations    []audioanalysis.Computation  `json:"computations,omitempty"`
	ProviderPosts   []audioanalysis.ProviderPost `json:"provider_posts,omitempty"`
	RequestID       string                       `json:"request_id,omitempty"`
	Model           string                       `json:"model,omitempty"`
	DestinationID   *int64                       `json:"destination_id,omitempty"`
	Folder          *string                      `json:"folder_title"`
	DocumentSummary *string                      `json:"document_summary,omitempty"`
	Items           []Edit                       `json:"items"`
	Context         *GroupContext                `json:"context,omitempty"`
	// ProperNounsDecided tells Rails that the decision model answered, so the
	// text model's result is a step of its own in the history.
	ProperNounsDecided bool `json:"proper_nouns_decided,omitempty"`
	// Tags are those selected for the materials; nil when none were asked about.
	Tags *[]SelectedTag `json:"tags,omitempty"`
	// Placements are the folders selected for the files; nil when none were asked about.
	Placements *[]SelectedFolder `json:"placements,omitempty"`
	Usage      *Usage            `json:"usage,omitempty"`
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
	// ProperNouns is the organization's AI policy when the job was created:
	// whether station names are decided after the text model. Later changes of
	// the policy do not reach a job already created.
	ProperNouns bool
	// Owner and readiness, filled when the pool leases the review.
	OrganizationID int64
	MembershipID   int64
	SubmissionID   string
	ReadyAt        time.Time
	// Segments and TextBytes size the review's request.
	Segments  int
	TextBytes int
	// DecisionID is the pool's decision that sent the review.
	DecisionID string
	Progress   json.RawMessage
	ID         int64
	Token      string
	Input      json.RawMessage
	Plan       json.RawMessage
}

type Store interface {
	RenewLease(context.Context, Job) error
	Checkpoint(context.Context, Job, Input, Result) error
	SaveProgress(context.Context, Job, Input, Progress, StageRecord) error
	RecordProviderPosts(context.Context, Job, string, []audioanalysis.ProviderPost) error
	// RecordComputations keeps what the Gateway worked out itself for a
	// request, apart from the calls to the provider.
	RecordComputations(context.Context, Job, string, string, []audioanalysis.Computation) error
	// RecordProviderResponse keeps an HTTP 2xx answer of the provider that
	// could not be used, as received, once for the request.
	RecordProviderResponse(context.Context, Job, string, audioanalysis.Failure) error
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
	GroupContext []string      `json:"group_context,omitempty"`
	// KnownRoutes lets a later part of a long recording continue the routes
	// of the parts before it.
	KnownRoutes []Route `json:"known_routes,omitempty"`
	// NamingExamples and NamesRecording are the recording's own, like its
	// folder: see Input.
	NamingExamples []string `json:"naming_examples,omitempty"`
	NamesRecording bool     `json:"names_recording,omitempty"`
	Items          []Item   `json:"items"`
}

// DocumentResult is one document's part of an integrated response.
type DocumentResult struct {
	ID              int64   `json:"document_id"`
	Folder          *string `json:"folder_title"`
	DocumentSummary *string `json:"document_summary,omitempty"`
	DestinationID   *int64  `json:"destination_id"`
	Items           []Edit  `json:"items"`
	// Mentions are the station names for the station search, as spoken.
	Mentions []StationMention `json:"station_mentions"`
	// Coreferences are pairs of them that may be one station.
	Coreferences []Coreference `json:"coreference_candidates,omitempty"`
}

// Usage is what the provider reported for one request.
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// DocumentsResult answers an integrated request.
type DocumentsResult struct {
	Computations  []audioanalysis.Computation  `json:"computations,omitempty"`
	ProviderPosts []audioanalysis.ProviderPost `json:"provider_posts,omitempty"`
	RequestID     string                       `json:"request_id,omitempty"`
	Model         string                       `json:"model,omitempty"`
	Documents     []DocumentResult             `json:"documents"`
	Usage         *Usage                       `json:"usage,omitempty"`
}

// DocumentProvider corrects and organizes several independent recordings of
// one member in one request, and then decides the station names of each.
type DocumentProvider interface {
	// properNouns asks for the station names that DecideStations needs.
	ReviewDocuments(ctx context.Context, stage string, documents []Document, properNouns bool) (DocumentsResult, error)
	DecideStations(ctx context.Context, question StationQuestion) (StationAnswer, error)
}

// StageRecord describes the request whose results a progress save holds.
type StageRecord struct {
	Stage     string
	RequestID string
	Model     string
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
}

// integrated reports whether a review is corrected and organized in
// integrated requests, which several reviews of one member can share.
func (w Worker) integrated(job Job) bool {
	_, documents := w.AI.(DocumentProvider)
	return documents && job.TwoStage && len(job.Plan) == 0
}

// Dispatch runs leased reviews of one member to the end. When a request
// has to wait for a quota, nothing is finished and the wait is returned:
// the caller holds the reviews or lets them wait in the queue.
func (w Worker) Dispatch(ctx context.Context, jobs []*Job) (wait error, err error) {
	if len(jobs) == 1 && !w.integrated(*jobs[0]) {
		return nil, w.run(ctx, jobs[0])
	}
	members, wait := w.together(ctx, jobs)
	if wait != nil {
		return wait, nil
	}
	// Each review is checked, saved and applied on its own, side by side.
	errs := make([]error, len(members))
	var wg sync.WaitGroup
	for i, m := range members {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = w.complete(ctx, m)
		}()
	}
	wg.Wait()
	return nil, errors.Join(errs...)
}

// Defer lets reviews wait in the queue until a quota recovers.
func (w Worker) Defer(ctx context.Context, jobs []*Job, wait error) error {
	var errs []error
	for _, job := range jobs {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		errs = append(errs, w.Store.Finish(finish, *job, "review_provider_failed", wait))
		cancel()
	}
	return errors.Join(errs...)
}

func (w Worker) fail(ctx context.Context, job *Job, code string, cause error) error {
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(cause, w.Store.Finish(finish, *job, code, cause))
}

// complete decides the station names of an integrated review, then checks,
// saves and applies its plan. A decision that has to wait puts back this
// review alone: the text model's quota and the other reviews go on.
func (w Worker) complete(ctx context.Context, m *member) error {
	if !m.loaded {
		_, err := w.Files.CollectionInput(ctx, *m.job)
		if err == nil {
			err = errors.New("collection input has no materials")
		}
		return w.fail(ctx, m.job, "review_source_unavailable", err)
	}
	if err := m.unanswered(); err != nil {
		return w.fail(ctx, m.job, "review_provider_failed", err)
	}
	if err := w.decideStations(ctx, m); err != nil {
		return w.fail(ctx, m.job, "review_provider_failed", err)
	}
	result := m.result()
	if err := Validate(m.input, result); err != nil {
		return w.fail(ctx, m.job, "review_invalid", err)
	}
	if err := w.Store.Checkpoint(ctx, *m.job, m.input, result); err != nil {
		return w.fail(ctx, m.job, "review_checkpoint_failed", err)
	}
	return w.apply(ctx, m.job)
}

// run reviews one claimed job that is not integrated: a stored plan to
// apply, or a review of the older single-request kind.
func (w Worker) run(ctx context.Context, job *Job) error {
	tracked := &trackedProvider{provider: w.AI, store: w.Store, job: job}
	w.AI = tracked
	var input Input
	var result Result
	if len(job.Plan) > 0 {
		if err := errors.Join(json.Unmarshal(job.Input, &input), json.Unmarshal(job.Plan, &result)); err != nil {
			return w.fail(ctx, job, "review_apply_rejected", err)
		}
		if err := Validate(input, result); err != nil {
			return w.fail(ctx, job, "review_apply_rejected", err)
		}
		return w.apply(ctx, job)
	}
	input, err := w.Files.CollectionInput(ctx, *job)
	if err != nil {
		return w.fail(ctx, job, "review_source_unavailable", err)
	}
	if result, err = w.reviewAndAudit(ctx, *job, input); err != nil {
		return w.fail(ctx, job, "review_provider_failed", err)
	}
	result = normalize(input, result, job.ID)
	if err := Validate(input, result); err != nil {
		return w.fail(ctx, job, "review_invalid", err)
	}
	if err := w.Store.Checkpoint(ctx, *job, input, result); err != nil {
		return w.fail(ctx, job, "review_checkpoint_failed", err)
	}
	return w.apply(ctx, job)
}

func (w Worker) apply(ctx context.Context, job *Job) error {
	if err := w.Files.ApplyCollection(ctx, *job); err != nil {
		if errors.Is(err, ErrSourceChanged) {
			return w.fail(ctx, job, "review_stale", err)
		}
		if errors.Is(err, ErrApplyRejected) {
			return w.fail(ctx, job, "review_apply_rejected", err)
		}
		return w.fail(ctx, job, "review_apply_failed", err)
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
	computations, requestID := result.Computations, result.RequestID
	result.ProviderPosts, result.Computations = nil, nil
	var upstream *audioanalysis.GatewayError
	if errors.As(err, &upstream) {
		posts = upstream.Failure.ProviderPosts
		computations, requestID = upstream.Failure.Computations, upstream.Failure.RequestID
	}
	audit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	kept := keepAnswer(audit, w.Store, job, input.Stage, err)
	w.recordComputations(audit, job, input.Stage, requestID, computations)
	if len(posts) == 0 {
		return result, errors.Join(err, kept)
	}
	return result, errors.Join(err, kept, w.Store.RecordProviderPosts(audit, job, input.Stage, posts))
}

// recordComputations is for the audit log only: a review does not fail
// because its record could not be written.
func (w Worker) recordComputations(ctx context.Context, job Job, stage, requestID string, computations []audioanalysis.Computation) {
	if len(computations) == 0 {
		return
	}
	if err := w.Store.RecordComputations(ctx, job, stage, requestID, computations); err != nil {
		slog.Warn("gateway computations not recorded", "collection_review_id", job.ID, "error", err)
	}
}

// keepAnswer records the provider's HTTP 2xx answer that a failure carries
// (an answer that could not be used): it is kept, never asked for again.
func keepAnswer(ctx context.Context, store Store, job Job, stage string, err error) error {
	var upstream *audioanalysis.GatewayError
	if !errors.As(err, &upstream) || !audioanalysis.ProviderAnswered(upstream.Failure) {
		return nil
	}
	return store.RecordProviderResponse(ctx, job, stage, upstream.Failure)
}

// normalize keeps what a single-request review returned, in the input's
// order: the first result of each item, its applicable changes, cleaned
// names, a destination only among the candidates and context points that
// name items of the review. An item without a result keeps its text and name.
func normalize(input Input, result Result, reviewID int64) Result {
	left := Left{}
	folder, cleaned := cleanName(result.Folder)
	if cleaned {
		left.add("folder_cleaned", 1)
	}
	result.Folder = folder
	if result.DestinationID != nil && !(&member{input: input}).allows(*result.DestinationID) {
		left.add("destination_not_a_candidate", 1)
		result.DestinationID = nil
	}
	known := make(map[int64]bool, len(input.Items))
	for _, item := range input.Items {
		known[item.ID] = true
	}
	if result.Context != nil {
		for _, points := range []*[]ContextPoint{&result.Context.Observations, &result.Context.Hypotheses} {
			kept := (*points)[:0]
			for _, point := range *points {
				ids := point.ItemIDs[:0]
				for _, id := range point.ItemIDs {
					if known[id] {
						ids = append(ids, id)
					}
				}
				if strings.TrimSpace(point.Description) == "" || len(ids) == 0 {
					left.add("context_point_without_evidence", 1)
					continue
				}
				point.ItemIDs = ids
				kept = append(kept, point)
			}
			*points = kept
		}
	}
	edits := editsByID(result.Items)
	items := make([]Edit, 0, len(input.Items))
	for _, item := range input.Items {
		edit, ok := edits[item.ID]
		if !ok {
			left.add("item_not_returned", 1)
		}
		title, cleaned := cleanName(edit.Title)
		if cleaned {
			left.add("title_cleaned", 1)
		}
		corrected := correct(item, edit.Changes, left)
		corrected.Title = title
		if ok {
			corrected.Model = result.Model
		}
		items = append(items, corrected)
	}
	result.Items = items
	if len(left) > 0 {
		args := []any{"collection_review_id", reviewID}
		for reason, count := range left {
			args = append(args, reason, count)
		}
		slog.Info("collection review values left out", args...)
	}
	return result
}

// Validate checks a plan before it is saved or applied: Mitsubachi's own
// guard that every item is there once, in order, with names a file can hold
// and text that differs from the transcript only by its declared changes.
// Results are normalized before this, so a provider's answer does not fail
// here; a stored plan that does is refused.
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
			for _, point := range points {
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
		if !exists || edit.ID != input.Items[index].ID || !validName(edit.Title) || !validName(edit.JoinedTitle) ||
			(edit.continues() && index == 0) {
			return errors.New("invalid collection edit")
		}
		if edit.Text == nil {
			if len(edit.Changes) != 0 {
				return errors.New("missing text for a collection correction")
			}
		} else if !matchesTextEdits(transcript, *edit.Text, edit.Changes) {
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
		if change.Before == "" || change.Before == change.After {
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
		len(*name) > 0 && len(*name) <= maxNameBytes &&
		strings.IndexFunc(*name, func(value rune) bool {
			return unicode.IsControl(value) || unicode.Is(unicode.Cf, value) || strings.ContainsRune(`<>:"/\|?*`, value)
		}) < 0
}
