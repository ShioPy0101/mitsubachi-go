package collectionreview

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Progress is what a review has saved so far: the corrections and the
// organization (folder, destination and names) of its items.
type Progress struct {
	Syntax       []Edit `json:"syntax"`
	Organization Result `json:"organization"`
	// Answered are the items sent in a request the provider answered with
	// HTTP 2xx, whether or not the answer held a usable result for them.
	// They are never sent again.
	Answered []int64 `json:"answered,omitempty"`
}

// Left counts the values of a provider's answer that were not used, by
// reason, for the structured log. It never holds the text.
type Left map[string]int

func (l Left) add(reason string, n int) {
	if n > 0 {
		l[reason] += n
	}
}

// applyChanges applies each change of a correction on its own, in order. A
// change whose text is not in the rest of the working text, or appears there
// more than once, is not applied; the others still are.
func applyChanges(base string, changes []Change) (string, []Change, int) {
	var revised strings.Builder
	remaining := base
	applied := make([]Change, 0, len(changes))
	skipped := 0
	for _, change := range changes {
		before, after, found := strings.Cut(remaining, change.Before)
		if !found || change.Before == "" || change.Before == change.After || strings.Contains(after, change.Before) {
			skipped++
			continue
		}
		revised.WriteString(before)
		revised.WriteString(change.After)
		remaining = after
		applied = append(applied, change)
	}
	revised.WriteString(remaining)
	return revised.String(), applied, skipped
}

// correct turns the changes the provider returned for an item into the
// item's correction. Text is set only when a change was applied.
func correct(item Item, changes []Change, left Left) Edit {
	edit := Edit{ID: item.ID}
	if len(changes) == 0 {
		return edit
	}
	base := item.Raw
	if item.Corrected != nil && strings.TrimSpace(*item.Corrected) != "" {
		base = *item.Corrected
	}
	text, applied, skipped := applyChanges(base, changes)
	left.add("change_not_applicable", skipped)
	if len(applied) > 0 {
		edit.Text, edit.Changes = &text, applied
	}
	return edit
}

// organize keeps everything the provider returned for an item's names and
// text. A name is cleaned to what a file name can hold; an empty summary or
// formatted text keeps the transcript.
func organize(item Item, edit Edit, left Left) Edit {
	edit.Text, edit.Changes = nil, nil
	edit.ID = item.ID
	title, cleaned := cleanName(edit.Title)
	if cleaned {
		left.add("title_cleaned", 1)
	}
	edit.Title = title
	if text := workingText(item); text != "" {
		if edit.Summary == nil || strings.TrimSpace(*edit.Summary) == "" {
			edit.Summary = &text
		}
		if edit.Formatted == nil || strings.TrimSpace(*edit.Formatted) == "" {
			edit.Formatted = &text
		}
	}
	return edit
}

// fileNameReplacements turn characters a file name cannot hold into their
// full-width forms, which keep what the name says.
var fileNameReplacements = strings.NewReplacer(
	"<", "＜", ">", "＞", ":", "：", "\"", "”", "/", "／", "\\", "＼", "|", "｜", "?", "？", "*", "＊")

// maxNameBytes is what a name may hold once its number and extension are added.
const maxNameBytes = 180

// cleanName makes a name the provider proposed usable as a file or folder
// name. It reports whether anything had to change; a name with nothing
// usable left becomes nil (the current name is kept).
func cleanName(name *string) (*string, bool) {
	if name == nil {
		return nil, false
	}
	value := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, fileNameReplacements.Replace(*name))
	value = strings.TrimSpace(value)
	for len(value) > maxNameBytes {
		_, size := utf8.DecodeLastRuneInString(value)
		value = strings.TrimSpace(value[:len(value)-size])
	}
	if value == "" || value == "." || value == ".." {
		return nil, true
	}
	return &value, value != *name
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

// editsByID keeps the first edit of each item: a repeated one does not
// replace a result already taken.
func editsByID(edits []Edit) map[int64]Edit {
	result := make(map[int64]Edit, len(edits))
	for _, edit := range edits {
		if _, seen := result[edit.ID]; !seen {
			result[edit.ID] = edit
		}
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
