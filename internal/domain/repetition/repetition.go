// Package repetition finds the runaway repetitions of a speech recognition
// model in its transcript: a sequence of words given again and again, far
// faster than anyone could say it.
//
// It knows words and their times only: nothing of recordings, requests or
// providers. A repetition alone is never enough. Announcements are repeated
// for real, and those keep their words, however many times they were spoken:
// only the repeated words whose times no speech could have are reported.
package repetition

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The thresholds. They were set on one real answer (28,616 words, a 24-word
// announcement 1,020 times, 99.5% of its words at most 10 ms long) and on
// synthetic ones; they are not a specification.
const (
	// MaximumPattern is the longest repeated sequence looked for, in words.
	MaximumPattern = 128
	// MinimumRepeats is how many times in a row a sequence has to be there.
	MinimumRepeats = 3
	// ShortMS is a duration no spoken word has.
	ShortMS = 10
	// abnormalShare is the share of a section's timed words that have to be
	// abnormal. It is the ratio of the scores in sections.
	abnormalShare = 0.8
	// minimumAbnormal is how many words a section needs whose times are
	// impossible. The provider now and then gives a few words in a row a few
	// milliseconds each; a short word repeated there ("no, no, no") is real.
	minimumAbnormal = 10
	// maximumRate and maximumLetters are more words and more letters per
	// second than anyone speaks, on the original audio. A word may be a
	// single Japanese character or a long English one, so either can tell.
	maximumRate    = 15
	maximumLetters = 40
	// rateWindow is the number of words a rate is measured over, and
	// denseWordMS the longest a word of too dense a passage lasts.
	rateWindow  = 8
	denseWordMS = 150
	// stretchedMS is longer than a spoken word lasts. At both ends of a
	// runaway repetition the provider spreads one pattern over minutes. It is
	// never evidence on its own: a slow or held word is speech.
	stretchedMS = 2000
	// stretchedEdge is how many stretched words in a row an end of a section
	// needs; fewer may be the last, held word of real speech.
	stretchedEdge = 3
	// normalWords is how many normal words in a row end a section (fewer for
	// a shorter pattern), so that a normal repetition between abnormal ones
	// is kept.
	normalWords = 8
)

// Word is a word of a transcript, with its times where the provider gave any.
type Word struct {
	Text    string
	StartMS *int64
	EndMS   *int64
}

// Audio is what the words were heard in. Rate is how many milliseconds of the
// original audio one millisecond of the words' timeline holds (above 1 for
// audio sent faster than recorded).
type Audio struct {
	LengthMS int64
	Rate     float64
}

// Reasons a section is abnormal.
const (
	// ReasonShort: most words are at most ShortMS long.
	ReasonShort = "short_words"
	// ReasonDense: words follow each other faster than speech.
	ReasonDense = "too_many_words_per_second"
	// ReasonExceedsAudio: words without times, too many for the audio there
	// is between the timed words around them.
	ReasonExceedsAudio = "more_words_than_audio"
)

// Section is an abnormal part of a repetition: words First..Last (inclusive,
// indexes into the words given) are to be left out.
type Section struct {
	First, Last int
	// Pattern is the repeated sequence as the provider wrote it, and Repeats
	// how many times in a row it is there in all, the normal ones included.
	Pattern []string
	Repeats int
	// What the section's words are: Timed have both times, and of those Short
	// are at most ShortMS long.
	Words, Timed, Short int
	Reasons             []string
	// DoubtfulBefore and DoubtfulAfter count the words right beside the
	// section that are not part of it but carry the same collapsed times:
	// their text is kept, their times are not to be trusted.
	DoubtfulBefore, DoubtfulAfter int
}

// Find returns the abnormal sections in order, none overlapping. It takes
// time and memory in proportion to the number of words.
func Find(words []Word, audio Audio) []Section {
	if audio.Rate <= 0 {
		audio.Rate = 1
	}
	s := scan{words: words, audio: audio}
	for i, word := range words {
		// Punctuation on its own is not a word and does not break a repetition.
		if text := normalize(word.Text); text != "" {
			s.texts = append(s.texts, text)
			s.index = append(s.index, i)
		}
	}
	taken := make([]bool, len(words))
	for _, r := range runs(s.texts) {
		for _, part := range s.sections(r) {
			first, last := s.index[part.first], s.index[part.last]
			// Neighbouring repetitions may share the words where they meet.
			for first <= last && taken[first] {
				first++
			}
			for last >= first && taken[last] {
				last--
			}
			if first > last {
				continue
			}
			for i := first; i <= last; i++ {
				taken[i] = true
			}
			s.found = append(s.found, s.describe(r, part, first, last))
		}
	}
	slices.SortFunc(s.found, func(a, b Section) int { return cmp.Compare(a.First, b.First) })
	for i := range s.found {
		s.doubtful(&s.found[i], taken)
	}
	return s.found
}

// normalize is the form words are compared in: letters and digits only, in
// one case and one width. The words themselves are never changed.
func normalize(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= '！' && r <= '～' {
			r -= '！' - '!'
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, text)
}

type scan struct {
	words []Word
	audio Audio
	// texts are the compared words, and index where each is in words.
	texts []string
	index []int
	found []Section
}

type part struct {
	first, last int
	reasons     []string
}

// The state of one word of a repetition.
const (
	untimed = iota
	normal
	short
	dense
	stretched
)

// states tells what the time of each word of a run says.
func (s scan) states(r run) []int {
	states := make([]int, r.end-r.start)
	at := func(k int) Word { return s.words[s.index[r.start+k]] }
	// tooDense reports whether words from..to take less time than speech.
	tooDense := func(from, to int) bool {
		if from < 0 || to >= len(states) {
			return false
		}
		first, last := at(from), at(to)
		if first.StartMS == nil || last.EndMS == nil {
			return false
		}
		span := *last.EndMS - *first.StartMS
		return span >= 0 && s.tooFast(r.start+from, r.start+to, span)
	}
	for k := range states {
		word := at(k)
		if word.StartMS == nil || word.EndMS == nil {
			continue
		}
		length := *word.EndMS - *word.StartMS
		switch original := s.original(length); {
		case length <= ShortMS:
			states[k] = short
		case (original <= denseWordMS || s.tooFast(r.start+k, r.start+k, length)) && (tooDense(k, k+rateWindow-1) || tooDense(k-rateWindow+1, k)):
			states[k] = dense
		case original >= stretchedMS:
			states[k] = stretched
		default:
			states[k] = normal
		}
	}
	return states
}

func (s scan) original(ms int64) float64 { return float64(ms) * s.audio.Rate }

// tooFast reports whether nobody could say the compared words from..to in ms.
func (s scan) tooFast(from, to int, ms int64) bool {
	letters := 0
	for _, text := range s.texts[from : to+1] {
		letters += utf8.RuneCountInString(text)
	}
	return float64(to-from+1)*1000 > maximumRate*s.original(ms) || float64(letters)*1000 > maximumLetters*s.original(ms)
}

// sections finds the abnormal parts of a repetition. Every abnormal word
// adds to a score and every normal one takes away so much that the score
// stays positive only while abnormalShare of the words are abnormal. A part
// runs from where the score starts to rise to where it was highest, so its
// ends are found by the times alone, wherever the repetition was entered.
func (s scan) sections(r run) []part {
	states := s.states(r)
	const penalty = abnormalShare / (1 - abnormalShare)
	drop := penalty * float64(min(normalWords, r.period))
	var parts []part
	for from := 0; from < len(states); {
		if states[from] == untimed || states[from] == normal {
			from++
			continue
		}
		var score, best float64
		last := from
		for k := from; k < len(states); k++ {
			switch states[k] {
			case untimed:
			case normal:
				score -= penalty
			default:
				score++
			}
			if score > best {
				best, last = score, k
			}
			if score <= 0 || score <= best-drop {
				break
			}
		}
		if found, ok := s.judge(r, states, from, last); ok {
			parts = append(parts, found)
			last = found.last - r.start
		}
		from = last + 1
	}
	return append(parts, s.untimedParts(r, states, parts)...)
}

// judge decides whether words first..last of a run are abnormal, once the
// few stretched words at its ends that may be speech are left out.
func (s scan) judge(r run, states []int, first, last int) (part, bool) {
	lead, trail := 0, 0
	for first+lead <= last && states[first+lead] == stretched {
		lead++
	}
	if lead < stretchedEdge {
		first += lead
	}
	for last-trail >= first && states[last-trail] == stretched {
		trail++
	}
	if trail < stretchedEdge {
		last -= trail
	}
	counts := map[int]int{}
	for k := first; k <= last; k++ {
		counts[states[k]]++
	}
	impossible := counts[short] + counts[dense]
	if impossible < minimumAbnormal || impossible < counts[stretched] {
		return part{}, false
	}
	// The repetition went on without times: nothing says those are normal.
	for last+1 < len(states) && states[last+1] == untimed {
		last++
	}
	found := part{first: r.start + first, last: r.start + last}
	if counts[short] > 0 {
		found.reasons = append(found.reasons, ReasonShort)
	}
	if counts[dense] > 0 || s.dense(found) {
		found.reasons = append(found.reasons, ReasonDense)
	}
	return found, true
}

// dense reports whether a part as a whole is faster than speech, by its first
// and last time.
func (s scan) dense(p part) bool {
	var start, end *int64
	for k := p.first; k <= p.last; k++ {
		word := s.words[s.index[k]]
		if start == nil {
			start = word.StartMS
		}
		if word.EndMS != nil {
			end = word.EndMS
		}
	}
	return start != nil && end != nil && *end >= *start && s.tooFast(p.first, p.last, *end-*start)
}

// untimedParts finds repeated words that have no times at all and are too
// many for the audio they can have been spoken in. Without times that is all
// that can be known: a repetition that fits is kept.
func (s scan) untimedParts(r run, states []int, known []part) []part {
	var parts []part
	for from := 0; from < len(states); from++ {
		if states[from] != untimed {
			continue
		}
		to := from
		for to+1 < len(states) && states[to+1] == untimed {
			to++
		}
		p := part{first: r.start + from, last: r.start + to, reasons: []string{ReasonExceedsAudio}}
		count := to - from + 1
		from = to
		inside := false
		for _, other := range known {
			inside = inside || (p.first >= other.first && p.first <= other.last)
		}
		if inside || count < max(minimumAbnormal, MinimumRepeats*r.period) {
			continue
		}
		if s.tooFast(p.first, p.last, s.room(p)) {
			parts = append(parts, p)
		}
	}
	return parts
}

// room is the audio between the timed words around a part, or all of it when
// those times contradict each other. It is measured from the start of the
// word before: its end may be wrong, and too little room would take out words
// that were spoken.
func (s scan) room(p part) int64 {
	var from int64
	to := s.audio.LengthMS
	for i := s.index[p.first] - 1; i >= 0; i-- {
		if s.words[i].StartMS != nil {
			from = *s.words[i].StartMS
			break
		}
	}
	for i := s.index[p.last] + 1; i < len(s.words); i++ {
		if s.words[i].StartMS != nil {
			to = *s.words[i].StartMS
			break
		}
	}
	if to <= from {
		return s.audio.LengthMS
	}
	return to - from
}

func (s scan) describe(r run, p part, first, last int) Section {
	section := Section{First: first, Last: last, Repeats: (r.end - r.start) / r.period, Words: last - first + 1, Reasons: p.reasons}
	// The pattern starts where the repetition does.
	for k := r.start; k < r.start+r.period; k++ {
		section.Pattern = append(section.Pattern, s.words[s.index[k]].Text)
	}
	for _, word := range s.words[first : last+1] {
		if word.StartMS != nil && word.EndMS != nil {
			section.Timed++
			if *word.EndMS-*word.StartMS <= ShortMS {
				section.Short++
			}
		}
	}
	return section
}

// doubtful counts the words beside a section with the same collapsed times.
func (s scan) doubtful(section *Section, taken []bool) {
	collapsed := func(i int) bool {
		word := s.words[i]
		return !taken[i] && word.StartMS != nil && word.EndMS != nil && *word.EndMS-*word.StartMS <= ShortMS
	}
	if section.Timed == 0 {
		return
	}
	for i := section.First - 1; i >= 0 && collapsed(i); i-- {
		section.DoubtfulBefore++
	}
	for i := section.Last + 1; i < len(s.words) && collapsed(i); i++ {
		section.DoubtfulAfter++
	}
}
