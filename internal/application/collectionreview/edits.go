package collectionreview

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Progress is what a review has saved so far, by the stage that made it. It is
// a checkpoint to continue from: only the final plan (Checkpoint) is applied
// or shown.
type Progress struct {
	Text TextProgress `json:"text"`
	// Stations is nil until the station names of the finished text are decided.
	Stations *StationProgress `json:"stations,omitempty"`
}

// TextProgress is the text model's result: the corrected transcript, its
// summary and names, and the station names it listed.
type TextProgress struct {
	Folder          *string          `json:"folder_title"`
	DocumentSummary *string          `json:"document_summary,omitempty"`
	DestinationID   *int64           `json:"destination_id,omitempty"`
	Items           []Edit           `json:"items"`
	Mentions        []StationMention `json:"station_mentions,omitempty"`
	Coreferences    []Coreference    `json:"coreference_candidates,omitempty"`
	// Complete is set once nothing is left to send to the text model.
	Complete bool `json:"complete,omitempty"`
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
	base := baseText(item)
	text, applied, skipped := applyChanges(base, changes)
	left.add("change_not_applicable", skipped)
	if len(applied) > 0 {
		edit.Text, edit.Changes = &text, applied
	}
	return edit
}

// baseText is the transcript an item's changes apply to.
func baseText(item Item) string {
	if item.Corrected != nil && strings.TrimSpace(*item.Corrected) != "" {
		return *item.Corrected
	}
	return item.Raw
}

// correctedText is the item's transcript with its correction.
func correctedText(item Item, edit Edit) string {
	if edit.Text != nil {
		return *edit.Text
	}
	return baseText(item)
}

// keepSentences keeps the sentences of an item only when, together, they are
// its transcript (base) with changes the answer declares. A model that left
// out, added, repeated or reordered something wrote another text: its sentences
// cannot be found in the words, not even where they seem to fit (a repeated
// phrase fits in several places). The item then goes without them, and keeps
// all else.
//
// The formatted text, which the Gateway made of the sentences, is kept only when
// it is the corrected text: where the sentences divide the transcript does not
// depend on a change that was not applied, but what is shown does.
func keepSentences(edit Edit, base, corrected string, left Left) Edit {
	if len(edit.Sentences) == 0 {
		// Whether the item starts a sentence is told of its first one.
		edit.StartsSentence = nil
		return edit
	}
	text := strings.Join(edit.Sentences, "")
	if spokenText(text) == spokenText(corrected) {
		// As most answers are: base with the changes that were applied.
		return edit
	}
	edit.Formatted = nil
	if !writes(base, edit.Changes, text) {
		left.add("sentences_differ_from_text", 1)
		edit.Sentences, edit.StartsSentence = nil, nil
	}
	return edit
}

// writes reports whether text is base with each declared change made, or not
// made, at each place its text is in base. Models declare a change that
// applyChanges cannot place (its text is there twice) and make it in the
// sentences, or declare one and leave the sentence as it was. Nothing else may
// differ but the punctuation, and a change whose text is not in base explains
// nothing.
func writes(base string, changes []Change, text string) bool {
	base, text = spokenText(base), spokenText(text)
	type words struct{ before, after string }
	var declared []words
	for _, change := range changes {
		if before := spokenText(change.Before); before != "" && strings.Contains(base, before) {
			declared = append(declared, words{before, spokenText(change.After)})
		}
	}
	// written[i] are the lengths of text that base[:i] can be written as.
	written := make([]map[int]bool, len(base)+1)
	written[0] = map[int]bool{0: true}
	reach := func(i, length int) {
		if written[i] == nil {
			written[i] = map[int]bool{}
		}
		written[i][length] = true
	}
	for i := range len(base) {
		for length := range written[i] {
			if strings.HasPrefix(text[length:], base[i:i+1]) {
				reach(i+1, length+1)
			}
			for _, change := range declared {
				if strings.HasPrefix(base[i:], change.before) && strings.HasPrefix(text[length:], change.after) {
					reach(i+len(change.before), length+len(change.after))
				}
			}
		}
		// Not needed again. A runaway repetition with a change that alters its
		// length can be written in very many ways.
		written[i] = nil
	}
	return written[len(base)][len(text)]
}

// spokenText is a text without its punctuation and spaces, which a model adds
// and leaves out as it divides the text.
func spokenText(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPunct(r) || unicode.IsSpace(r) || unicode.Is(unicode.Z, r) {
			return -1
		}
		return r
	}, text)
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
	edit = continuation(item, edit, left)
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

// continuation keeps the answer about the cut before an item only where it was
// asked, and the joined names only with a yes.
func continuation(item Item, edit Edit, left Left) Edit {
	if edit.ContinuesPrevious != nil && !item.MayContinue {
		left.add("continuation_not_asked", 1)
		edit.ContinuesPrevious = nil
	}
	if !edit.continues() {
		edit.JoinedTitle, edit.JoinedSummary = nil, nil
		return edit
	}
	title, cleaned := cleanName(edit.JoinedTitle)
	if cleaned {
		left.add("title_cleaned", 1)
	}
	edit.JoinedTitle = title
	if edit.JoinedSummary != nil && strings.TrimSpace(*edit.JoinedSummary) == "" {
		edit.JoinedSummary = nil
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
func excerpts(items []Item, edits map[int64]Edit) []string {
	context := make([]string, 0, len(items))
	for _, item := range items {
		runes := []rune(strings.TrimSpace(correctedText(item, edits[item.ID])))
		context = append(context, fmt.Sprintf("%d %s", item.ID, string(runes[:min(len(runes), 70)])))
	}
	return context
}
