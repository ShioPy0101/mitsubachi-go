package collectionreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"strings"
	"unicode/utf8"
)

const targetBatchBytes = 32 << 10

type Progress struct {
	Syntax       []Edit `json:"syntax"`
	Organization Result `json:"organization"`
}

func (w Worker) runStages(ctx context.Context, job Job, input Input) (Result, error) {
	var progress Progress
	if len(job.Progress) > 0 {
		var previous Input
		if err := errors.Join(json.Unmarshal(job.Progress, &progress), json.Unmarshal(job.Input, &previous)); err != nil {
			return Result{}, err
		}
		if previous.Snapshot != input.Snapshot {
			progress = Progress{}
		}
	}
	syntax, err := w.runStage(ctx, job, input, &progress, "syntax")
	if err != nil {
		return Result{}, err
	}
	names, err := w.runStage(ctx, job, input, &progress, "organization")
	if err != nil {
		return Result{}, err
	}
	final := progress.Organization
	final.Items = make([]Edit, 0, len(input.Items))
	for _, item := range input.Items {
		edit := names[item.ID]
		edit.Text, edit.Changes = syntax[item.ID].Text, syntax[item.ID].Changes
		final.Items = append(final.Items, edit)
	}
	return final, nil
}

func (w Worker) runStage(ctx context.Context, job Job, input Input, progress *Progress, stage string) (map[int64]Edit, error) {
	request := input
	request.Stage = stage
	request.Items = nil
	completed := progress.Syntax
	if stage == "organization" {
		completed = progress.Organization.Items
	} else {
		request.Destinations = nil
	}
	saved := editsByID(completed)
	syntax := editsByID(progress.Syntax)
	var size int
	for _, item := range input.Items {
		if _, done := saved[item.ID]; done {
			continue
		}
		work := item
		work.Formatted, work.ProposedFilename, work.Entities = nil, nil, nil
		if stage == "organization" {
			if corrected := syntax[item.ID].Text; corrected != nil {
				work.Corrected, work.Raw = corrected, ""
			}
		}
		encoded, err := json.Marshal(work)
		if err != nil {
			return nil, err
		}
		if len(request.Items) > 0 && size+len(encoded) > targetBatchBytes {
			if request.GroupContext == nil {
				request.GroupContext = excerpts(input.Items, syntax)
			}
			if err := w.reviewBatch(ctx, job, input, request, progress, saved); err != nil {
				return nil, err
			}
			size, request.Items = 0, nil
		}
		size += len(encoded)
		request.Items = append(request.Items, work)
	}
	if len(request.Items) > 0 {
		if err := w.reviewBatch(ctx, job, input, request, progress, saved); err != nil {
			return nil, err
		}
	}
	return saved, nil
}

func (w Worker) reviewBatch(ctx context.Context, job Job, original, request Input, progress *Progress, saved map[int64]Edit) error {
	for attempt := 0; attempt < 2; attempt++ {
		if request.Stage == "organization" && len(progress.Organization.Items) > 0 {
			request.FolderHint = progress.Organization.Folder
			if request.FolderHint == nil {
				request.FolderHint = &original.Folder
			}
		}
		current, err := w.Files.CollectionInput(ctx, job)
		if err != nil {
			return err
		}
		if current.Snapshot != original.Snapshot {
			return errors.New("collection input changed")
		}
		result, err := w.reviewAndAudit(ctx, job, request)
		if err != nil {
			var gatewayError *audioanalysis.GatewayError
			if len(request.Items) > 1 && errors.As(err, &gatewayError) && gatewayError.Failure.Code == "provider_output_truncated" {
				if request.GroupContext == nil {
					request.GroupContext = excerpts(original.Items, editsByID(progress.Syntax))
				}
				right := request
				middle := len(request.Items) / 2
				request.Items, right.Items = request.Items[:middle], request.Items[middle:]
				if err := w.reviewBatch(ctx, job, original, request, progress, saved); err != nil {
					return err
				}
				return w.reviewBatch(ctx, job, original, right, progress, saved)
			}
			return err
		}
		if request.FolderHint != nil && result.Folder != nil && *result.Folder != *request.FolderHint {
			return errors.New("collection batch changed the shared folder name")
		}
		returned := editsByID(result.Items)
		var missing []Item
		var accepted []Edit
		for _, item := range request.Items {
			edit, ok := returned[item.ID]
			if !ok || !validateStageEdit(request.Stage, item, &edit) {
				missing = append(missing, item)
				continue
			}
			accepted = append(accepted, edit)
			saved[item.ID] = edit
		}
		if len(accepted) > 0 {
			if request.Stage == "syntax" {
				progress.Syntax = append(progress.Syntax, accepted...)
			} else {
				if len(progress.Organization.Items) == 0 {
					header := result
					header.Items = []Edit{{ID: request.Items[0].ID}}
					// Folder and routing must be valid before any short names are retained.
					check := request
					check.Items = request.Items[:1]
					if !validName(header.Folder) {
						return errors.New("invalid folder name")
					}
					header.Context = nil
					if err := Validate(check, header); err != nil {
						return err
					}
					progress.Organization.Folder = header.Folder
					progress.Organization.DestinationID = header.DestinationID
				}
				progress.Organization.Items = append(progress.Organization.Items, accepted...)
			}
			record := StageRecord{Stage: request.Stage, RequestID: result.RequestID, Saved: len(accepted), Primary: true, Usage: result.Usage}
			if err := w.Store.SaveProgress(ctx, job, original, *progress, record); err != nil {
				return err
			}
		}
		if len(missing) == 0 {
			return nil
		}
		request.Items = missing
	}
	return errors.New("some materials have no valid correction result")
}

func validateStageEdit(stage string, item Item, edit *Edit) bool {
	if stage == "syntax" {
		if len(edit.Changes) == 0 {
			edit.Text = nil
			return true
		}
		base := item.Raw
		if item.Corrected != nil && strings.TrimSpace(*item.Corrected) != "" {
			base = *item.Corrected
		}
		var revised strings.Builder
		remaining := base
		for _, change := range edit.Changes {
			before, after, found := strings.Cut(remaining, change.Before)
			if !found || change.Before == "" || strings.Contains(after, change.Before) {
				return false
			}
			revised.WriteString(before)
			revised.WriteString(change.After)
			remaining = after
		}
		revised.WriteString(remaining)
		text := revised.String()
		edit.Text = &text
		return Validate(Input{Items: []Item{item}}, Result{Items: []Edit{*edit}}) == nil
	}
	edit.Text, edit.Changes = nil, nil
	if !validName(edit.Title) {
		return false
	}
	hasTranscript := strings.TrimSpace(item.Raw) != "" || (item.Corrected != nil && strings.TrimSpace(*item.Corrected) != "")
	if !hasTranscript {
		return true
	}
	return edit.Summary != nil && strings.TrimSpace(*edit.Summary) != "" && utf8.RuneCountInString(*edit.Summary) <= 4000 &&
		edit.Formatted != nil && strings.TrimSpace(*edit.Formatted) != "" && utf8.RuneCountInString(*edit.Formatted) <= 18_000
}

func editsByID(edits []Edit) map[int64]Edit {
	result := make(map[int64]Edit, len(edits))
	seen := make(map[int64]bool, len(edits))
	for _, edit := range edits {
		if seen[edit.ID] {
			delete(result, edit.ID)
			continue
		}
		seen[edit.ID] = true
		result[edit.ID] = edit
	}
	return result
}

// A bounded excerpt of every segment keeps split requests grounded in the
// source collection without duplicating full transcripts in every request.
func excerpts(items []Item, syntax map[int64]Edit) []string {
	context := make([]string, 0, len(items))
	for _, item := range items {
		text := item.Raw
		if item.Corrected != nil {
			text = *item.Corrected
		}
		if edit := syntax[item.ID]; edit.Text != nil {
			text = *edit.Text
		}
		runes := []rune(strings.TrimSpace(text))
		context = append(context, fmt.Sprintf("%d %s", item.ID, string(runes[:min(len(runes), 70)])))
	}
	return context
}
