package collectionreview

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

// maxDocumentItems matches the Gateway's bound on one documents request.
const maxDocumentItems = 100

// syntaxTogether corrects the syntax of several reviews of one member in one
// request, each recording as its own document. Accepted edits are saved as
// each review's own progress, so its run skips them; anything missing or
// invalid is corrected later by that review alone, and naming always runs
// per review. Only a quota wait is returned: any other failure leaves every
// review to run on its own, as without grouping.
func (w Worker) syntaxTogether(ctx context.Context, jobs []*Job) error {
	provider := w.AI.(DocumentProvider)
	type entry struct {
		job   *Job
		input Input
		items []Item
	}
	var entries []entry
	var documents []SyntaxDocument
	size, count := 0, 0
	for _, job := range jobs {
		input, err := w.Files.CollectionInput(ctx, *job)
		if err != nil || len(input.Items) == 0 {
			// Its own run reads the input again and reports the outcome.
			continue
		}
		document := SyntaxDocument{Source: input.Source, Folder: input.Folder}
		bytes := 0
		for _, item := range input.Items {
			work := item
			work.Formatted, work.ProposedFilename, work.Entities = nil, nil, nil
			encoded, err := json.Marshal(work)
			if err != nil {
				return nil
			}
			bytes += len(encoded)
			document.Items = append(document.Items, work)
		}
		// A recording that does not fit whole stays on its own requests.
		if size+bytes > targetBatchBytes || count+len(document.Items) > maxDocumentItems {
			continue
		}
		size, count = size+bytes, count+len(document.Items)
		entries = append(entries, entry{job, input, document.Items})
		documents = append(documents, document)
	}
	if len(documents) < 2 {
		return nil
	}
	for _, entry := range entries {
		if err := w.Store.RenewLease(ctx, *entry.job); err != nil {
			return nil
		}
	}
	started := time.Now()
	result, err := provider.ReviewSyntaxDocuments(ctx, documents)
	var denial *audioanalysis.GatewayError
	if err == nil || !errors.As(err, &denial) || !denial.RejectedBeforeInference {
		for _, entry := range entries {
			entry.job.MayHaveInferred = true
		}
	}
	posts := result.ProviderPosts
	if errors.As(err, &denial) {
		posts = denial.Failure.ProviderPosts
	}
	if len(posts) > 0 {
		audit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		// The request is recorded once, on the first review that shared it.
		_ = w.Store.RecordProviderPosts(audit, *entries[0].job, "syntax", posts)
		cancel()
	}
	if err != nil {
		slog.Info("collection syntax documents failed", "document_count", len(documents),
			"elapsed_ms", time.Since(started).Milliseconds())
		if _, wait := audioanalysis.QuotaWait(err, time.Now()); wait {
			return err
		}
		return nil
	}
	returned := editsByID(result.Items)
	saved := 0
	for _, entry := range entries {
		var accepted []Edit
		for _, item := range entry.items {
			edit, ok := returned[item.ID]
			if ok && validateStageEdit("syntax", item, &edit) {
				accepted = append(accepted, edit)
			}
		}
		if len(accepted) == 0 {
			continue
		}
		progress := Progress{Syntax: accepted}
		if err := w.Store.SaveProgress(ctx, *entry.job, entry.input, progress, "syntax", result.RequestID, len(accepted)); err != nil {
			continue
		}
		entry.job.Progress, _ = json.Marshal(progress)
		entry.job.Input, _ = json.Marshal(entry.input)
		saved += len(accepted)
	}
	slog.Info("collection syntax documents finished", "document_count", len(documents), "item_count", count,
		"saved_count", saved, "elapsed_ms", time.Since(started).Milliseconds())
	return nil
}
