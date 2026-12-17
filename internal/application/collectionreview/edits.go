package collectionreview

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Progress is what a review has saved so far: the corrections and the
// organization (folder, destination and names) of its items.
type Progress struct {
	Syntax       []Edit `json:"syntax"`
	Organization Result `json:"organization"`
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
	// A very short utterance ("はい") is its own summary and formatted text.
	// The model may leave them empty; the transcript stands in for them,
	// without anything added.
	if text := workingText(item); utf8.RuneCountInString(text) <= shortUtterance {
		if edit.Summary == nil || strings.TrimSpace(*edit.Summary) == "" {
			edit.Summary = &text
		}
		if edit.Formatted == nil || strings.TrimSpace(*edit.Formatted) == "" {
			edit.Formatted = &text
		}
	}
	return edit.Summary != nil && strings.TrimSpace(*edit.Summary) != "" && utf8.RuneCountInString(*edit.Summary) <= 4000 &&
		edit.Formatted != nil && strings.TrimSpace(*edit.Formatted) != "" && utf8.RuneCountInString(*edit.Formatted) <= 18_000
}

// shortUtterance is the length (in characters) up to which a transcript
// may stand in for its own summary and formatted text.
const shortUtterance = 20

// workingText is the text an item is reviewed from.
func workingText(item Item) string {
	if item.Corrected != nil && strings.TrimSpace(*item.Corrected) != "" {
		return strings.TrimSpace(*item.Corrected)
	}
	return strings.TrimSpace(item.Raw)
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
