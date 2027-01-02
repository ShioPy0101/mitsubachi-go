package collectionreview

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

// integratedStage names, to the Gateway, a request that corrects and
// organizes in one go.
const integratedStage = "full"

// The stages of a review as recorded in the audit log.
const (
	textStage    = "text"
	stationStage = "station_names"
)

// Capacity bounds one request.
type Capacity struct {
	Documents int
	Items     int
	Bytes     int
}

// requestCapacity bounds one integrated request. The response repeats the
// formatted text, so the input is kept to about a third of the model's
// output limit (65,536 tokens, about 3 bytes each).
var requestCapacity = Capacity{Documents: 20, Items: 100, Bytes: 48 << 10}

// itemOverhead estimates the bytes an item adds beyond its text: its id,
// position, times and field names.
const itemOverhead = 120

// size estimates what a review adds to a request.
func (j Job) size() (items, bytes int) {
	return j.Segments, j.TextBytes + j.Segments*itemOverhead
}

// member is one review taking part in a dispatch.
type member struct {
	job      *Job
	input    Input
	progress Progress
	loaded   bool
	dropped  bool
	// failure is the last request for this review that got no answer from
	// the provider (its own failure, a broken answer, a cut-off output).
	// An answer clears it.
	failure error
	left    Left
	// sent are the items sent in this run, answered or not. An item is
	// sent once a run: one whose request failed without an answer is sent
	// again only by a later attempt.
	sent map[int64]bool
}

// together corrects and organizes the reviews of one member in shared
// requests, each recording as its own document. What a request returns for
// a review is checked against that review's own items, folder and
// destinations, and saved as its own progress. A recording too long for one
// request is sent in parts, one per round. An item is sent once: what an
// HTTP 2xx answer left out or returned unusable is not sent again (it keeps
// its text and name). Only a quota wait is returned, for every review to
// wait.
func (w Worker) together(ctx context.Context, jobs []*Job) ([]*member, error) {
	provider := w.AI.(DocumentProvider)
	members := make([]*member, 0, len(jobs))
	for _, job := range jobs {
		m := &member{job: job, left: Left{}, sent: map[int64]bool{}}
		members = append(members, m)
		input, err := w.Files.CollectionInput(ctx, *job)
		if err != nil || len(input.Items) == 0 {
			// Its own finish reads the input again and reports the outcome.
			continue
		}
		m.input, m.loaded = input, true
		if len(job.Progress) > 0 {
			var previous Input
			if json.Unmarshal(job.Input, &previous) == nil && sameContent(previous, input) {
				_ = json.Unmarshal(job.Progress, &m.progress)
			}
		}
	}
	for {
		// Every round sends items not sent before, so the rounds end.
		packs := pack(members, requestCapacity)
		if len(packs) == 0 {
			break
		}
		for _, p := range packs {
			if _, err := w.share(ctx, provider, p); err != nil {
				return members, err
			}
		}
	}
	return members, nil
}

// sameContent reports that progress made from previous still holds. The files
// of a recording can be made between two attempts (its review waited for a
// quota), which changes the snapshot but nothing the review read. The content
// key decides wherever there is one: the snapshot leaves out some of what the
// model is given, such as the destinations.
func sameContent(previous, input Input) bool {
	if previous.ContentKey != "" || input.ContentKey != "" {
		return previous.ContentKey == input.ContentKey
	}
	return previous.Snapshot == input.Snapshot
}

// pending returns the items of a member still to be named, ready to send.
func (m *member) pending() []Item {
	if !m.loaded || m.dropped {
		return nil
	}
	named := editsByID(m.progress.Text.Items)
	answered := make(map[int64]bool, len(m.progress.Text.Answered))
	for _, id := range m.progress.Text.Answered {
		answered[id] = true
	}
	var items []Item
	for _, item := range m.input.Items {
		if _, done := named[item.ID]; done || answered[item.ID] || m.sent[item.ID] {
			continue
		}
		work := item
		work.Formatted, work.ProposedFilename = nil, nil
		items = append(items, work)
	}
	return items
}

// settle marks the text complete once every item was answered, and with it a
// recording without station names finished: both are saved with the answer
// that brought them.
func (m *member) settle() {
	answered := make(map[int64]bool, len(m.progress.Text.Answered))
	for _, id := range m.progress.Text.Answered {
		answered[id] = true
	}
	for _, item := range m.input.Items {
		if !answered[item.ID] {
			return
		}
	}
	m.progress.Text.Complete = true
	m.skipStations()
}

// document is a member's part of a request.
func (m *member) document(items []Item, partial bool) Document {
	for i := range items {
		// The model can only judge a cut whose two sides it is sent.
		if i == 0 || items[i-1].Position != items[i].Position-1 {
			items[i].MayContinue, items[i].SilenceMS = false, nil
		}
	}
	document := Document{ID: m.job.ID, Source: m.input.Source, Folder: m.input.Folder,
		Destinations: m.input.Destinations, NamingExamples: m.input.NamingExamples,
		NamesRecording: m.input.NamesRecording, Items: items}
	if len(m.progress.Text.Items) > 0 {
		// Names already saved fixed the folder: the rest must follow it.
		document.FolderHint = m.progress.Text.Folder
		if document.FolderHint == nil {
			document.FolderHint = &m.input.Folder
		}
	}
	if partial || document.FolderHint != nil {
		// A part of a recording keeps sight of the whole through excerpts.
		document.GroupContext = excerpts(m.input.Items, editsByID(m.progress.Text.Items))
		document.KnownRoutes = m.routes()
	}
	return document
}

type packed struct {
	members   []*member
	documents []Document
}

// itemSize is what an item takes of a request's Bytes. What asks about the cut
// before it is left out, so that asking never makes a request fill up sooner.
func itemSize(item Item) int {
	item.MayContinue, item.SilenceMS = false, nil
	encoded, _ := json.Marshal(item)
	return len(encoded)
}

// waiting is what one member still has to send, as far as filling requests
// is concerned.
type waiting struct {
	sizes       []int
	properNouns bool
}

// portion of a request: the first count items of the member at index.
type portion struct{ member, count int }

// fill groups what is waiting into the requests of one round, in order. A
// recording that does not fit a request on its own gets one for its first
// part, and the rest waits for a later round.
func fill(queue []waiting, limit Capacity) [][]portion {
	var requests [][]portion
	var current []portion
	size, count := 0, 0
	flush := func() {
		if len(current) > 0 {
			requests = append(requests, current)
		}
		current, size, count = nil, 0, 0
	}
	for index, w := range queue {
		if len(w.sizes) == 0 {
			continue
		}
		bytes := 0
		for _, item := range w.sizes {
			bytes += item
		}
		if bytes > limit.Bytes || len(w.sizes) > limit.Items {
			end, partSize := 0, 0
			for end < len(w.sizes) && (end == 0 || (partSize+w.sizes[end] <= limit.Bytes && end < limit.Items)) {
				partSize += w.sizes[end]
				end++
			}
			requests = append(requests, []portion{{index, end}})
			continue
		}
		// The request extracts station names for all of its recordings or none.
		mixed := len(current) > 0 && queue[current[0].member].properNouns != w.properNouns
		if mixed || len(current) == limit.Documents || size+bytes > limit.Bytes || count+len(w.sizes) > limit.Items {
			flush()
		}
		current = append(current, portion{index, len(w.sizes)})
		size, count = size+bytes, count+len(w.sizes)
	}
	flush()
	return requests
}

// requestsFor counts the requests that sending the queue takes when it starts
// with the given round and fills every later one up.
func requestsFor(queue []waiting, round [][]portion, limit Capacity) int {
	total := 0
	for queue = slices.Clone(queue); len(round) > 0; round = fill(queue, limit) {
		for _, request := range round {
			for _, p := range request {
				queue[p.member].sizes = queue[p.member].sizes[p.count:]
			}
		}
		total += len(round)
	}
	return total
}

// pack makes the requests of one round for the members with work. A
// recording that does not fit a request on its own is sent in parts, one per
// round: its first part decides the folder that the later parts follow.
//
// A part ends at a cut nobody doubts where it can, so that a cut to be judged
// is not lost between two requests. The end moves back only while all of the
// work, the other recordings' included, still takes no more requests than
// filling them up would. Otherwise that one cut is not judged.
func pack(members []*member, limit Capacity) []packed {
	items := make([][]Item, len(members))
	queue := make([]waiting, len(members))
	for i, m := range members {
		items[i] = m.pending()
		queue[i].properNouns = m.job.ProperNouns
		for _, item := range items[i] {
			queue[i].sizes = append(queue[i].sizes, itemSize(item))
		}
	}
	round := fill(queue, limit)
	fewest := -1
	for _, request := range round {
		p := &request[0]
		full := p.count
		if full == len(items[p.member]) || !items[p.member][full].MayContinue {
			continue
		}
		if fewest < 0 {
			fewest = requestsFor(queue, round, limit)
		}
		at := full - 1
		for at > 0 && items[p.member][at].MayContinue {
			at--
		}
		if p.count = at; at == 0 || requestsFor(queue, round, limit) > fewest {
			p.count = full
		}
	}
	packs := make([]packed, 0, len(round))
	for _, request := range round {
		var made packed
		for _, p := range request {
			m := members[p.member]
			made.members = append(made.members, m)
			made.documents = append(made.documents, m.document(items[p.member][:p.count], p.count < len(items[p.member])))
		}
		packs = append(packs, made)
	}
	return packs
}

// share sends one request and saves each member's valid results. It reports
// whether anything was saved.
func (w Worker) share(ctx context.Context, provider DocumentProvider, p packed) (bool, error) {
	var live packed
	for i, m := range p.members {
		if err := w.Store.RenewLease(ctx, *m.job); err != nil {
			// Interrupted or expired: the others go on without it.
			m.dropped = true
			continue
		}
		live.members = append(live.members, m)
		live.documents = append(live.documents, p.documents[i])
		for _, item := range p.documents[i].Items {
			m.sent[item.ID] = true
		}
	}
	if len(live.members) == 0 {
		return false, nil
	}
	started := time.Now()
	result, err := provider.ReviewDocuments(ctx, integratedStage, live.documents, live.members[0].job.ProperNouns)
	var denial *audioanalysis.GatewayError
	if err == nil || !errors.As(err, &denial) || !denial.RejectedBeforeInference {
		for _, m := range live.members {
			m.job.MayHaveInferred = true
		}
	}
	posts, computations, requestID := result.ProviderPosts, result.Computations, result.RequestID
	if errors.As(err, &denial) {
		posts, computations, requestID = denial.Failure.ProviderPosts, denial.Failure.Computations, denial.Failure.RequestID
	}
	if len(computations) > 0 {
		audit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		w.recordComputations(audit, *live.members[0].job, textStage, requestID, computations)
		cancel()
	}
	if len(posts) > 0 {
		audit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		// The request is recorded once, on the first review that shared it.
		_ = w.Store.RecordProviderPosts(audit, *live.members[0].job, textStage, posts)
		cancel()
	}
	if err != nil {
		slog.Info("collection review request failed", "document_count", len(live.documents),
			"failure_class", failureClassOf(err), "elapsed_ms", time.Since(started).Milliseconds())
		if _, wait := audioanalysis.QuotaWait(err, time.Now()); wait {
			return false, err
		}
		for _, m := range live.members {
			m.failure = err
		}
		if errors.As(err, &denial) && audioanalysis.ProviderAnswered(denial.Failure) {
			// An HTTP 2xx answer that could not be used, a cut-off output
			// included: kept as received, once for the request, and its items
			// are not sent again.
			audit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = w.Store.RecordProviderResponse(audit, *live.members[0].job, textStage, denial.Failure)
			cancel()
			for i, m := range live.members {
				m.answered(live.documents[i])
				m.saveAnswered(ctx, w.Store, StageRecord{Stage: textStage, RequestID: denial.Failure.RequestID,
					Model: denial.Failure.Model, Documents: len(live.members)})
			}
		}
		return false, nil
	}
	returned := documentsByID(result.Documents)
	saved, unsaved := 0, 0
	for i, m := range live.members {
		m.failure = nil
		document, ok := returned[m.job.ID]
		accepted := 0
		if ok {
			accepted = m.accept(live.documents[i], document, result.Model)
		} else {
			m.left.add("document_not_returned", 1)
		}
		// Items the answer left out keep their text and name: they are
		// answered, not sent again.
		m.answered(live.documents[i])
		m.settle()
		if accepted == 0 {
			unsaved++
			m.saveAnswered(ctx, w.Store, StageRecord{Stage: textStage, RequestID: result.RequestID, Model: result.Model,
				Documents: len(live.members)})
			continue
		}
		record := StageRecord{Stage: textStage, RequestID: result.RequestID, Model: result.Model, Saved: accepted,
			Documents: len(live.members), Primary: saved == 0}
		if record.Primary {
			record.Usage = result.Usage
		}
		if err := w.Store.SaveProgress(ctx, *m.job, m.input, m.progress, record); err != nil {
			m.dropped = true
			unsaved++
			continue
		}
		m.job.Progress, _ = json.Marshal(m.progress)
		m.job.Input, _ = json.Marshal(m.input)
		saved++
	}
	slog.Info("collection review request finished", "document_count", len(live.documents),
		"saved_documents", saved, "unsaved_documents", unsaved, "elapsed_ms", time.Since(started).Milliseconds())
	return saved > 0, nil
}

// answered notes the items of a document as answered by the provider.
func (m *member) answered(document Document) {
	known := make(map[int64]bool, len(m.progress.Text.Answered))
	for _, id := range m.progress.Text.Answered {
		known[id] = true
	}
	for _, item := range document.Items {
		if !known[item.ID] {
			m.progress.Text.Answered = append(m.progress.Text.Answered, item.ID)
		}
	}
}

// saveAnswered saves the progress of a member an answer brought nothing to
// keep, so a later attempt does not send its answered items again.
func (m *member) saveAnswered(ctx context.Context, store Store, record StageRecord) {
	if err := store.SaveProgress(ctx, *m.job, m.input, m.progress, record); err != nil {
		m.dropped = true
		return
	}
	m.job.Progress, _ = json.Marshal(m.progress)
	m.job.Input, _ = json.Marshal(m.input)
}

// documentsByID keeps the first document returned for each id: a repeated
// one does not replace it.
func documentsByID(documents []DocumentResult) map[int64]DocumentResult {
	result := make(map[int64]DocumentResult, len(documents))
	for _, document := range documents {
		if _, seen := result[document.ID]; !seen {
			result[document.ID] = document
		}
	}
	return result
}

// accept keeps everything the provider returned for the member's own items
// and reports how many items it kept. A change that cannot be applied, a
// folder that disagrees with the one already fixed, or a destination that
// is not a candidate is left out on its own; the rest of the item is kept.
func (m *member) accept(sent Document, returned DocumentResult, model string) int {
	edits := editsByID(returned.Items)
	var accepted []Edit
	for _, item := range sent.Items {
		edit, ok := edits[item.ID]
		if !ok {
			m.left.add("item_not_returned", 1)
			continue
		}
		correction := correct(item, edit.Changes, m.left)
		edit = keepSentences(edit, baseText(item), correctedText(item, correction), m.left)
		named := item
		if correction.Text != nil {
			named.Corrected, named.Raw = correction.Text, ""
		}
		result := organize(named, edit, m.left)
		result.Text, result.Changes, result.Model = correction.Text, correction.Changes, model
		accepted = append(accepted, result)
	}
	if len(accepted) == 0 {
		return 0
	}
	text := &m.progress.Text
	if len(text.Items) == 0 {
		// The folder and destination come with the first names saved.
		folder, cleaned := cleanName(returned.Folder)
		if cleaned {
			m.left.add("folder_cleaned", 1)
		}
		text.Folder = folder
		// The first request has the whole recording or excerpts of every material.
		if returned.DocumentSummary != nil && len([]rune(*returned.DocumentSummary)) <= 4000 {
			text.DocumentSummary = returned.DocumentSummary
		}
		if returned.DestinationID != nil && m.allows(*returned.DestinationID) {
			text.DestinationID = returned.DestinationID
		} else if returned.DestinationID != nil {
			m.left.add("destination_not_a_candidate", 1)
		}
	} else if sent.FolderHint != nil && returned.Folder != nil && *returned.Folder != *sent.FolderHint {
		// The folder was fixed by the names saved first; the names are kept.
		m.left.add("folder_differs", 1)
	}
	text.Items = append(text.Items, accepted...)
	if m.job.ProperNouns {
		m.noteMentions(accepted, sent.Items, returned.Mentions)
		m.noteCoreferences(returned.Coreferences)
	}
	return len(accepted)
}

func (m *member) allows(destination int64) bool {
	for _, candidate := range m.input.Destinations {
		if candidate.ID == destination {
			return true
		}
	}
	return false
}

// unanswered returns the provider's failure when its last answer for the
// review was a failure (not an answer) that left items without a result.
func (m *member) unanswered() error {
	edits := editsByID(m.progress.Text.Items)
	for _, item := range m.input.Items {
		if _, ok := edits[item.ID]; !ok {
			return m.failure
		}
	}
	return nil
}

// result assembles the member's final plan: the text model's result with the
// decided station names. An item the provider never returned a result for
// keeps its name and text, with the transcript as its summary.
func (m *member) result() Result {
	text := m.progress.Text
	edits := editsByID(text.Items)
	final := Result{Folder: text.Folder, DocumentSummary: text.DocumentSummary, DestinationID: text.DestinationID,
		Items: make([]Edit, 0, len(m.input.Items))}
	missing := 0
	for _, item := range m.input.Items {
		edit, ok := edits[item.ID]
		if !ok {
			missing++
			edit = organize(item, Edit{ID: item.ID}, Left{})
		} else if corrected := correctedText(item, edit); corrected != "" {
			edit.TextModelText = &corrected
		}
		final.Items = append(final.Items, edit)
	}
	final.ProperNounsDecided = m.progress.Stations.decided()
	final = m.progress.Stations.patched(m.input, final, m.left)
	final.Tags = m.selectedTags()
	final.Placements = m.selectedFolders()
	m.left.add("item_kept_unchanged", missing)
	if len(m.left) > 0 {
		args := []any{"collection_review_id", m.job.ID}
		for reason, count := range m.left {
			args = append(args, reason, count)
		}
		slog.Info("collection review values left out", args...)
	}
	return final
}

func failureClassOf(err error) string {
	var rejection *audioanalysis.GatewayError
	if errors.As(err, &rejection) {
		return audioanalysis.ClassOf(rejection.Failure)
	}
	return audioanalysis.ClassInternal
}
