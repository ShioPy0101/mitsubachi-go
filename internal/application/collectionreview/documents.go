package collectionreview

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

// Capacity bounds one shared request.
type Capacity struct {
	Documents int
	Items     int
	Bytes     int
}

// capacity is the bound of one shared request of a stage. Organizing
// returns the formatted text again, so its requests hold less input.
func (w Worker) capacity(stage string) Capacity {
	documents := max(w.Documents, 1)
	if stage == "syntax" {
		return Capacity{Documents: documents, Items: 100, Bytes: targetBatchBytes}
	}
	return Capacity{Documents: documents, Items: 100, Bytes: targetBatchBytes * 3 / 2}
}

// member is one review taking part in shared requests.
type member struct {
	job      *Job
	input    Input
	progress Progress
	dropped  bool
}

// together runs the shared rounds of the worker's mode over the reviews of
// one member. Each review keeps its own input, progress and results: what a
// shared request returns for it is validated against its own items and
// saved as its own progress. Anything missing or invalid is left for the
// review's own run. Only a quota wait is returned, for every review to wait.
func (w Worker) together(ctx context.Context, jobs []*Job) error {
	provider := w.AI.(DocumentProvider)
	var members []*member
	for _, job := range jobs {
		input, err := w.Files.CollectionInput(ctx, *job)
		if err != nil || len(input.Items) == 0 {
			// Its own run reads the input again and reports the outcome.
			continue
		}
		m := &member{job: job, input: input}
		if len(job.Progress) > 0 {
			var previous Input
			if json.Unmarshal(job.Input, &previous) == nil && previous.Snapshot == input.Snapshot {
				_ = json.Unmarshal(job.Progress, &m.progress)
			}
		}
		members = append(members, m)
	}
	for _, stage := range w.Aggregation.rounds() {
		// A round retries what it left once, shared again with the others.
		for attempt := 0; attempt < 2; attempt++ {
			packs := w.pack(stage, members)
			if len(packs) == 0 {
				break
			}
			for _, pack := range packs {
				if err := w.share(ctx, provider, stage, pack); err != nil {
					return err
				}
			}
			if stage == "full" {
				// What the full request left goes through the staged rounds.
				break
			}
		}
	}
	return nil
}

// pending returns the items of a member that a round would send, or nil.
func (m *member) pending(stage string) []Item {
	if m.dropped {
		return nil
	}
	syntax := editsByID(m.progress.Syntax)
	organized := editsByID(m.progress.Organization.Items)
	var items []Item
	for _, item := range m.input.Items {
		_, corrected := syntax[item.ID]
		_, named := organized[item.ID]
		switch stage {
		case "syntax":
			if corrected {
				continue
			}
		case "organization":
			if !corrected {
				// Organizing waits until the whole recording is corrected.
				return nil
			}
			if named {
				continue
			}
		case "full":
			if corrected || named {
				// A recording with saved results continues in the staged rounds.
				return nil
			}
		}
		work := item
		work.Formatted, work.ProposedFilename, work.Entities = nil, nil, nil
		if stage == "organization" {
			if text := syntax[item.ID].Text; text != nil {
				work.Corrected, work.Raw = text, ""
			}
		}
		items = append(items, work)
	}
	return items
}

// document is a member's part of a shared request of a stage.
func (m *member) document(stage string, items []Item) Document {
	document := Document{ID: m.job.ID, Source: m.input.Source, Folder: m.input.Folder, Items: items}
	if stage != "syntax" {
		document.Destinations = m.input.Destinations
		if len(m.progress.Organization.Items) > 0 {
			// Names already saved fixed the folder: the rest must follow it.
			document.FolderHint = m.progress.Organization.Folder
			if document.FolderHint == nil {
				document.FolderHint = &m.input.Folder
			}
		}
	}
	return document
}

type packed struct {
	members   []*member
	documents []Document
}

// pack groups the members with work in a stage into requests, in order. A
// recording is never split across requests; one that does not fit a request
// on its own is left to its own run.
func (w Worker) pack(stage string, members []*member) []packed {
	limit := w.capacity(stage)
	var packs []packed
	var current packed
	size, count := 0, 0
	for _, m := range members {
		items := m.pending(stage)
		if len(items) == 0 {
			continue
		}
		bytes := 0
		for _, item := range items {
			encoded, _ := json.Marshal(item)
			bytes += len(encoded)
		}
		if bytes > limit.Bytes || len(items) > limit.Items {
			continue
		}
		if len(current.members) > 0 && (len(current.members) == limit.Documents || size+bytes > limit.Bytes || count+len(items) > limit.Items) {
			packs = append(packs, current)
			current, size, count = packed{}, 0, 0
		}
		current.members = append(current.members, m)
		current.documents = append(current.documents, m.document(stage, items))
		size, count = size+bytes, count+len(items)
	}
	if len(current.members) > 0 {
		packs = append(packs, current)
	}
	return packs
}

// share sends one shared request and saves each member's valid results.
func (w Worker) share(ctx context.Context, provider DocumentProvider, stage string, pack packed) error {
	var live packed
	for i, m := range pack.members {
		if err := w.Store.RenewLease(ctx, *m.job); err != nil {
			// Interrupted or expired: the others go on without it.
			m.dropped = true
			continue
		}
		live.members = append(live.members, m)
		live.documents = append(live.documents, pack.documents[i])
	}
	if len(live.members) == 0 {
		return nil
	}
	started := time.Now()
	result, err := provider.ReviewDocuments(ctx, stage, live.documents)
	var denial *audioanalysis.GatewayError
	if err == nil || !errors.As(err, &denial) || !denial.RejectedBeforeInference {
		for _, m := range live.members {
			m.job.MayHaveInferred = true
		}
	}
	posts := result.ProviderPosts
	if errors.As(err, &denial) {
		posts = denial.Failure.ProviderPosts
	}
	if len(posts) > 0 {
		audit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		// The request is recorded once, on the first review that shared it.
		_ = w.Store.RecordProviderPosts(audit, *live.members[0].job, stage, posts)
		cancel()
	}
	if err != nil {
		slog.Info("collection documents request failed", "stage", stage, "document_count", len(live.documents),
			"elapsed_ms", time.Since(started).Milliseconds())
		if _, wait := audioanalysis.QuotaWait(err, time.Now()); wait {
			return err
		}
		if errors.As(err, &denial) && denial.Failure.Code == "provider_output_truncated" && len(live.members) > 1 {
			middle := len(live.members) / 2
			left := packed{members: live.members[:middle], documents: live.documents[:middle]}
			right := packed{members: live.members[middle:], documents: live.documents[middle:]}
			if err := w.share(ctx, provider, stage, left); err != nil {
				return err
			}
			return w.share(ctx, provider, stage, right)
		}
		return nil
	}
	saved, failed := 0, 0
	byDocument := documentsByID(result.Documents)
	syntax := editsByID(result.Items)
	for i, m := range live.members {
		var accepted int
		switch stage {
		case "syntax":
			accepted = m.acceptSyntax(live.documents[i].Items, syntax)
		default:
			returned, ok := byDocument[m.job.ID]
			if !ok {
				break
			}
			accepted = m.acceptDocument(stage, live.documents[i], returned)
		}
		if accepted == 0 {
			failed++
			continue
		}
		record := StageRecord{Stage: stage, RequestID: result.RequestID, Saved: accepted, Documents: len(live.members), Primary: saved == 0}
		if record.Primary {
			record.Usage = result.Usage
		}
		if err := w.Store.SaveProgress(ctx, *m.job, m.input, m.progress, record); err != nil {
			m.dropped = true
			failed++
			continue
		}
		m.job.Progress, _ = json.Marshal(m.progress)
		m.job.Input, _ = json.Marshal(m.input)
		saved++
	}
	slog.Info("collection documents request finished", "stage", stage, "document_count", len(live.documents),
		"saved_documents", saved, "unsaved_documents", failed, "elapsed_ms", time.Since(started).Milliseconds())
	return nil
}

// documentsByID keeps each returned document id once; a repeated id is
// dropped entirely, since neither copy can be trusted.
func documentsByID(documents []DocumentResult) map[int64]DocumentResult {
	result := make(map[int64]DocumentResult, len(documents))
	seen := make(map[int64]bool, len(documents))
	for _, document := range documents {
		if seen[document.ID] {
			delete(result, document.ID)
			continue
		}
		seen[document.ID] = true
		result[document.ID] = document
	}
	return result
}

// acceptSyntax keeps the valid corrections of the member's own items.
func (m *member) acceptSyntax(items []Item, returned map[int64]Edit) int {
	var accepted []Edit
	for _, item := range items {
		edit, ok := returned[item.ID]
		if ok && validateStageEdit("syntax", item, &edit) {
			accepted = append(accepted, edit)
		}
	}
	m.progress.Syntax = append(m.progress.Syntax, accepted...)
	return len(accepted)
}

// acceptDocument keeps the valid organization (and, for full, corrections)
// of the member's own items from its document of the response.
func (m *member) acceptDocument(stage string, sent Document, returned DocumentResult) int {
	if len(m.progress.Organization.Items) == 0 {
		// The folder and destination come with the first names saved.
		if !validName(returned.Folder) || (returned.DestinationID != nil && !m.allows(*returned.DestinationID)) {
			return 0
		}
	} else if sent.FolderHint != nil && returned.Folder != nil && *returned.Folder != *sent.FolderHint {
		return 0
	}
	edits := editsByID(returned.Items)
	var corrections, names []Edit
	for _, item := range sent.Items {
		edit, ok := edits[item.ID]
		if !ok {
			continue
		}
		named := item
		if stage == "full" {
			correction := Edit{ID: item.ID, Changes: edit.Changes}
			if !validateStageEdit("syntax", item, &correction) {
				// Names made from rejected corrections are not kept either.
				continue
			}
			corrections = append(corrections, correction)
			if correction.Text != nil {
				named.Corrected, named.Raw = correction.Text, ""
			}
		}
		name := edit
		name.Changes = nil
		if validateStageEdit("organization", named, &name) {
			names = append(names, name)
		}
	}
	m.progress.Syntax = append(m.progress.Syntax, corrections...)
	if len(names) > 0 {
		if len(m.progress.Organization.Items) == 0 {
			m.progress.Organization.Folder = returned.Folder
			m.progress.Organization.DestinationID = returned.DestinationID
		}
		m.progress.Organization.Items = append(m.progress.Organization.Items, names...)
	}
	return len(corrections) + len(names)
}

func (m *member) allows(destination int64) bool {
	for _, candidate := range m.input.Destinations {
		if candidate.ID == destination {
			return true
		}
	}
	return false
}
