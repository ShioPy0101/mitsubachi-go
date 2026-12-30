package collectionreview

import (
	"regexp"
	"slices"
	"strings"
)

// moveWords applies the model's answers about the words around the start of
// items, to the items sent and to the review's input: the rest of the answer
// is about the transcripts after it, and is read against them. An answer that
// is no division of the words, or leaves an item without any, is left out
// alone: the words stay where they were, and what else the item was given is
// checked against that text as any answer is.
func (m *member) moveWords(sent []Item, edits map[int64]Edit) {
	for i := 1; i < len(sent); i++ {
		edit, ok := edits[sent[i].ID]
		if !ok {
			continue
		}
		to, from := edit.ToPrevious, edit.FromPrevious
		edit.ToPrevious, edit.FromPrevious, edit.MovedWords = nil, nil, 0
		_, both := edits[sent[i-1].ID]
		before, item := m.item(sent[i-1].ID), m.item(sent[i].ID)
		if sent[i].BoundaryUncertain && before != nil && item != nil && (said(to) || said(from)) {
			if moved := movedWords(before.Words, item.Words, to, from); both && moved != 0 && shift(before, item, moved) {
				edit.MovedWords = moved
				sent[i-1].Raw, sent[i].Raw = before.Raw, item.Raw
			} else {
				m.left.add("word_division_not_usable", 1)
			}
		}
		edits[edit.ID] = edit
	}
}

// moveSavedWords makes the moves of saved progress again, on an input read
// again: Rails moves the words only when the plan is applied.
func (m *member) moveSavedWords() {
	edits := editsByID(m.progress.Text.Items)
	for i := 1; i < len(m.input.Items); i++ {
		if moved := edits[m.input.Items[i].ID].MovedWords; moved != 0 {
			shift(&m.input.Items[i-1], &m.input.Items[i], moved)
		}
	}
}

func (m *member) item(id int64) *Item {
	if i := slices.IndexFunc(m.input.Items, func(item Item) bool { return item.ID == id }); i >= 0 {
		return &m.input.Items[i]
	}
	return nil
}

func said(answer *string) bool { return answer != nil && spokenText(*answer) != "" }

// movedWords is how many words an answer moves: above 0 the first ones of
// item, below 0 the last ones of before, 0 when it is not whole words.
// Punctuation stays with the word before it.
func movedWords(before, item []string, to, from *string) int {
	switch {
	case said(to) && said(from):
		return 0
	case said(to):
		for count := len(item) - 1; count > 0; count-- {
			if spokenText(joinWords(item[:count])) == spokenText(*to) {
				return count
			}
		}
	default:
		for count := 1; count < len(before); count++ {
			if spokenText(joinWords(before[len(before)-count:])) == spokenText(*from) {
				return -count
			}
		}
	}
	return 0
}

// shift moves words between two neighbours. It does nothing when the words are
// not the transcript they are to change, or when one is left with none: a
// material that becomes empty, or stops being it, is not what was planned for.
func shift(before, item *Item, moved int) bool {
	if joinWords(before.Words) != before.Raw || joinWords(item.Words) != item.Raw ||
		moved >= len(item.Words) || -moved >= len(before.Words) {
		return false
	}
	at := len(before.Words) + moved
	words := slices.Concat(before.Words, item.Words)
	left, right := words[:at:at], words[at:]
	if spokenText(joinWords(left)) == "" || spokenText(joinWords(right)) == "" {
		return false
	}
	before.Words, item.Words = left, right
	before.Raw, item.Raw = joinWords(left), joinWords(right)
	return true
}

var (
	latinEnd   = regexp.MustCompile(`[A-Za-z0-9][,.;:!?)]?$`)
	latinStart = regexp.MustCompile(`^[A-Za-z0-9(]`)
	decimal    = regexp.MustCompile(`[0-9][.,]$`)
)

// joinWords writes words as Rails does (TranscriptWords.join): a space only
// where two Latin words would touch. Rails makes the transcripts again from the
// words it moves, and the corrections have to fit them.
func joinWords(words []string) string {
	var text strings.Builder
	tail := ""
	for _, word := range words {
		if latinEnd.MatchString(tail) && latinStart.MatchString(word) && !decimal.MatchString(tail) {
			text.WriteByte(' ')
		}
		text.WriteString(word)
		if word != "" {
			// The end of what is written so far: all that decides the next space.
			tail += word
			tail = tail[max(0, len(tail)-2):]
		}
	}
	return strings.TrimSpace(text.String())
}
