package transcriptionbatch

import (
	"errors"
	"slices"
	"strings"
	"unicode"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/repetition"
)

// stateIncomplete is what the provider calls an answer it stopped writing.
const stateIncomplete = "incomplete"

// What an answer that was not whole left of one batch.
const (
	// RecoveryComplete: the batch is not affected.
	RecoveryComplete = "complete"
	// RecoveryPartial: some of its audio has no transcript; the rest is used.
	RecoveryPartial = "partial"
	// RecoveryMissing: it has no usable text, and that is not silence.
	RecoveryMissing = "missing"
)

// Why audio has no transcript.
const (
	MissingRepetition = "repetition"
	MissingIncomplete = "provider_incomplete"
)

// missingMS is how much of a batch's audio has to be without a transcript to
// matter: a last word seldom ends exactly where its recording does.
const missingMS = 1000

// Recovery is what was made of an answer that held a runaway repetition or
// was not finished. It is saved beside the answer, which stays as received:
// the indexes are places in its pieces. Nil for any other answer.
type Recovery struct {
	ProviderState string               `json:"provider_state,omitempty"`
	PiecesBefore  int                  `json:"pieces_before"`
	PiecesAfter   int                  `json:"pieces_after"`
	Repetitions   []RemovedRepetition  `json:"repetitions"`
	Batches       []BatchRecoveryEntry `json:"batches"`
}

// RemovedRepetition is one part taken out of the answer and why.
type RemovedRepetition struct {
	FirstIndex int      `json:"first_index"`
	LastIndex  int      `json:"last_index"`
	Pattern    []string `json:"pattern"`
	// Repeats counts all of them in a row, those kept as normal included.
	Repeats         int      `json:"repeats"`
	RemovedWords    int      `json:"removed_words"`
	TimedWords      int      `json:"timed_words"`
	ShortWords      int      `json:"short_words"`
	Reasons         []string `json:"reasons"`
	ProviderStartMS *int64   `json:"provider_start_ms,omitempty"`
	ProviderEndMS   *int64   `json:"provider_end_ms,omitempty"`
	// Batches are the batches (places in the request) whose audio lies
	// between the trusted words around the part.
	Batches []int `json:"batches"`
}

// BatchRecovery is a batch's share: the ranges of its source that have no
// transcript, and the words (their index) that do not follow the word before
// them, because text between the two was taken out.
type BatchRecovery struct {
	Status  string        `json:"status"`
	Reasons []string      `json:"reasons,omitempty"`
	Missing []SourceRange `json:"missing,omitempty"`
	Gaps    []int         `json:"gaps,omitempty"`
}

type BatchRecoveryEntry struct {
	Batch int `json:"batch"`
	Words int `json:"words"`
	BatchRecovery
}

type SourceRange struct {
	StartMS int64 `json:"start_ms"`
	EndMS   int64 `json:"end_ms"`
}

// errMissing marks a batch the provider's answer holds no usable text for.
var errMissing = errors.New("the answer has no usable transcript for this batch")

// answer is a provider's answer as it is used: its text given to the batches,
// and what had to be left out or is missing.
type answer struct {
	placement
	recovery *Recovery
}

// interpret makes the batches' transcripts from an answer. An answer just
// received and one read back from Ruby both go through it with the same
// values, so a batch leased again gets what it would have got the first time.
//
// A runaway repetition is taken out before the pieces are given to the
// recordings: its times would decide which other times are trusted. Nothing
// is put in its place, and no time is moved or filled in.
func interpret(transcript Transcript, sent, original []Part, batches int, requestMS int64) answer {
	pieces := transcript.Pieces
	sections := findRepetitions(pieces, sent, original, requestMS)
	incomplete := transcript.ProviderState == stateIncomplete
	if len(sections) == 0 && !incomplete {
		return answer{placement: place(pieces, sent, original, batches)}
	}
	var kept []Piece
	var doubtful []bool
	// cuts are the places in kept where a section was taken out.
	var cuts []int
	next := 0
	keep := func(to int) {
		kept = append(kept, pieces[next:to]...)
		doubtful = append(doubtful, make([]bool, to-next)...)
	}
	for _, section := range sections {
		keep(section.First)
		for i := range section.DoubtfulBefore {
			doubtful[len(doubtful)-1-i] = true
		}
		cuts = append(cuts, len(kept))
		next = section.Last + 1
	}
	keep(len(pieces))
	for k, section := range sections {
		for i := range section.DoubtfulAfter {
			doubtful[cuts[k]+i] = true
		}
	}
	a := answer{placement: placeDoubting(kept, doubtful, sent, original, batches),
		recovery: &Recovery{ProviderState: transcript.ProviderState, PiecesBefore: len(pieces), PiecesAfter: len(kept),
			Repetitions: []RemovedRepetition{}}}

	// The audio between the trusted words around a section, and after the
	// last trusted word of an unfinished answer, has no transcript.
	var lost []lostAudio
	for k, section := range sections {
		gap := lostAudio{reason: MissingRepetition}
		gap.from, gap.to = a.around(cuts[k], requestMS)
		lost = append(lost, gap)
		a.recovery.Repetitions = append(a.recovery.Repetitions, describeRemoved(section, pieces, gap.batches(sent, original, batches)))
	}
	if incomplete {
		gap := lostAudio{reason: MissingIncomplete}
		gap.from, gap.to = a.around(len(kept), requestMS)
		lost = append(lost, gap)
	}
	for batch := range batches {
		a.recovery.Batches = append(a.recovery.Batches, BatchRecoveryEntry{Batch: batch, Words: len(a.words[batch]),
			BatchRecovery: a.batchRecovery(batch, lost, cuts, sent, original)})
	}
	return a
}

func findRepetitions(pieces []Piece, sent, original []Part, requestMS int64) []repetition.Section {
	words := make([]repetition.Word, len(pieces))
	for i, piece := range pieces {
		words[i] = repetition.Word{Text: piece.Text, StartMS: piece.StartMS, EndMS: piece.EndMS}
	}
	var sentMS, sourceMS int64
	for i, part := range sent {
		sentMS += part.EndMS - part.StartMS
		sourceMS += original[i].SourceEndMS - original[i].SourceStartMS
	}
	heard := repetition.Audio{LengthMS: requestMS, Rate: 1}
	if sentMS > 0 {
		heard.Rate = float64(sourceMS) / float64(sentMS)
	}
	return repetition.Find(words, heard)
}

func describeRemoved(section repetition.Section, pieces []Piece, batches []int) RemovedRepetition {
	removed := RemovedRepetition{FirstIndex: section.First, LastIndex: section.Last, Pattern: section.Pattern,
		Repeats: section.Repeats, RemovedWords: section.Words, TimedWords: section.Timed, ShortWords: section.Short,
		Reasons: section.Reasons, Batches: batches}
	for _, piece := range pieces[section.First : section.Last+1] {
		if removed.ProviderStartMS == nil {
			removed.ProviderStartMS = piece.StartMS
		}
		if piece.EndMS != nil {
			removed.ProviderEndMS = piece.EndMS
		}
	}
	return removed
}

// lostAudio is a stretch of the audio sent that has no transcript.
type lostAudio struct {
	from, to int64
	reason   string
}

// in is the stretch of a part that was lost, on the audio sent.
func (l lostAudio) in(part Part) (int64, int64, bool) {
	from, to := max(l.from, part.StartMS), min(l.to, part.EndMS)
	return from, to, from < to
}

func (l lostAudio) batches(sent, original []Part, batches int) []int {
	found := []int{}
	for batch := range batches {
		if slices.ContainsFunc(partsOf(original, batch), func(i int) bool { _, _, ok := l.in(sent[i]); return ok }) {
			found = append(found, batch)
		}
	}
	return found
}

func partsOf(parts []Part, batch int) []int {
	var own []int
	for i, part := range parts {
		if part.Batch == batch {
			own = append(own, i)
		}
	}
	return own
}

// around is the audio sent between the last trusted word before place k of
// the kept pieces and the first trusted one from there on.
func (p placement) around(k int, requestMS int64) (int64, int64) {
	from, to := int64(0), requestMS
	for i := k - 1; i >= 0; i-- {
		if p.heard[i].ok {
			from = p.heard[i].end
			break
		}
	}
	for i := k; i < len(p.heard); i++ {
		if p.heard[i].ok {
			to = p.heard[i].start
			break
		}
	}
	return from, to
}

func (a answer) batchRecovery(batch int, lost []lostAudio, cuts []int, sent, original []Part) BatchRecovery {
	recovery := BatchRecovery{Status: RecoveryComplete}
	own := partsOf(original, batch)
	var length int64
	for _, i := range own {
		length += sent[i].EndMS - sent[i].StartMS
	}
	var ranges []SourceRange
	for _, gap := range lost {
		var total int64
		var within []SourceRange
		for _, i := range own {
			from, to, ok := gap.in(sent[i])
			if !ok {
				continue
			}
			total += to - from
			source := func(at int64) int64 {
				return mapTime(at, sent[i].StartMS, sent[i].EndMS, original[i].SourceStartMS, original[i].SourceEndMS)
			}
			within = append(within, SourceRange{StartMS: source(from), EndMS: source(to)})
		}
		if total == 0 || total < min(missingMS, length/2) {
			continue
		}
		recovery.Status = RecoveryPartial
		if !slices.Contains(recovery.Reasons, gap.reason) {
			recovery.Reasons = append(recovery.Reasons, gap.reason)
		}
		ranges = append(ranges, within...)
	}
	recovery.Missing = mergeRanges(ranges)
	if recovery.Status == RecoveryPartial && !spoken(a.words[batch]) {
		recovery.Status = RecoveryMissing
	}
	for _, cut := range cuts {
		// Words of this batch before the cut.
		index := 0
		for _, owner := range a.owners[:cut] {
			if owner == batch {
				index++
			}
		}
		if index > 0 && index < len(a.words[batch]) && !slices.Contains(recovery.Gaps, index) {
			recovery.Gaps = append(recovery.Gaps, index)
		}
	}
	return recovery
}

func mergeRanges(ranges []SourceRange) []SourceRange {
	slices.SortFunc(ranges, func(a, b SourceRange) int { return int(a.StartMS - b.StartMS) })
	var merged []SourceRange
	for _, r := range ranges {
		if n := len(merged); n > 0 && r.StartMS <= merged[n-1].EndMS {
			merged[n-1].EndMS = max(merged[n-1].EndMS, r.EndMS)
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

func spoken(words []Word) bool {
	return slices.ContainsFunc(words, func(word Word) bool {
		return strings.ContainsFunc(word.Text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
	})
}

// of is a batch's share of the recovery, or nil for an answer that needed none.
func (a answer) of(batch int) *BatchRecovery {
	if a.recovery == nil {
		return nil
	}
	return &a.recovery.Batches[batch].BatchRecovery
}

// missing gives the failure of a batch the answer holds no usable text for,
// though its audio was sent. Saved as completed it would read as silence.
// The answer is kept and would be the same if used again, so it is final, as
// for any HTTP 2xx answer that cannot be used.
func (a answer) missing(batch int, transcript Transcript) (Failure, bool) {
	share := a.of(batch)
	if share == nil || share.Status != RecoveryMissing {
		return Failure{}, false
	}
	return Failure{Reason: "transcription_missing", Source: "gemini", Class: audioanalysis.ClassProviderContract,
		GatewayStatus: 200, ProviderStatus: 200, Exchange: transcript.Exchange, Recovery: share}, true
}
