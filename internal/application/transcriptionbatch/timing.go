package transcriptionbatch

import (
	"sort"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// Timing tells what is known of a word's time.
const (
	// TimingTimed: the provider gave a start that agrees with the order of
	// its transcript and lies on a recording's audio; StartMS is it on the
	// source timeline.
	TimingTimed = "timed"
	// TimingUnordered: the provider's start contradicts the order of its
	// transcript, or collapsed together with a runaway repetition beside it
	// (the order is kept, the time is not trusted).
	TimingUnordered = "unordered"
	// TimingOutside: the provider's start lies on no recording's audio (the
	// silence between recordings, or past the end).
	TimingOutside = "outside"
	// TimingUntimed: the provider gave no start that could be read.
	TimingUntimed = "untimed"
)

// Word is one piece of the provider's transcript that belongs to a batch.
// What the provider gave is kept as received (Text, Language and the
// Provider* offsets on the request's audio); what Mitsubachi made of it is
// in separate fields and never replaces it:
//   - Timing, StartMS and EndMS: the provider's own times restored to the
//     source through the audio actually sent, only where they can be
//     trusted (EndMS may be missing while StartMS is known, and may equal
//     it: a point in time);
//   - BoundStartMS..BoundEndMS: where on the source the word must lie,
//     between the trusted times around it (for a timed word, its own
//     times). It is an inference, for choosing audio to play or export.
type Word struct {
	Index            int    `json:"index"`
	Text             string `json:"text"`
	Language         string `json:"language,omitempty"`
	ProviderStartMS  *int64 `json:"provider_start_ms,omitempty"`
	ProviderEndMS    *int64 `json:"provider_end_ms,omitempty"`
	TimingUnreadable bool   `json:"timing_unreadable,omitempty"`
	Timing           string `json:"timing"`
	StartMS          *int64 `json:"start_ms,omitempty"`
	EndMS            *int64 `json:"end_ms,omitempty"`
	BoundStartMS     int64  `json:"bound_start_ms"`
	BoundEndMS       int64  `json:"bound_end_ms"`
}

// TimelineSegment is where one part of a batch lay in the request: on the
// audio sent (after any change of speed, as measured) and in the source.
type TimelineSegment struct {
	SentStartMS   int64 `json:"sent_start_ms"`
	SentEndMS     int64 `json:"sent_end_ms"`
	SourceStartMS int64 `json:"source_start_ms"`
	SourceEndMS   int64 `json:"source_end_ms"`
}

// placement is a request's pieces given to the batches (recordings) they
// belong to. A piece that may belong to more than one recording is not given
// to any: it is kept in unplaced with the batches it may belong to (between),
// once for the request.
type placement struct {
	words    [][]Word
	unplaced []Word
	between  [][2]int
	// For each piece given: its trusted time on the audio sent, and the batch
	// it went to (-1: none).
	heard  []heardAt
	owners []int
}

// heardAt is what a piece proves was heard, on the audio sent. end is the
// provider's end only where it was restored to the source too; otherwise it
// is the start: an end past the word's own stream says nothing of the audio
// it runs over, which may be another recording's.
type heardAt struct {
	start, end int64
	ok         bool
}

// place works out, for each piece, its time on the source and its batch.
// sent are the parts on the audio actually sent, original the same parts
// before the change of speed (for their sources and batches).
//
// A piece's own start is trusted when it agrees with the order of the
// transcript: the largest set of starts that never goes backwards is kept
// (so one wrong time does not discredit the others), and a start outside
// that set is unordered. The batch of a piece is that of its trusted time;
// a piece without one goes by the order of the transcript, between the
// trusted pieces around it.
func place(pieces []Piece, sent, original []Part, batches int) placement {
	return placeDoubting(pieces, make([]bool, len(pieces)), sent, original, batches)
}

// placeDoubting is place for pieces some of which have times that are not to
// be trusted. Such a time never becomes a time on the source. It only names
// the batch where the trusted pieces around leave two or more, and only when
// it agrees with the nearest of them on one side.
func placeDoubting(pieces []Piece, doubtful []bool, sent, original []Part, batches int) placement {
	p := placement{words: make([][]Word, batches), heard: make([]heardAt, len(pieces)), owners: make([]int, len(pieces))}
	ordered := inOrder(pieces, doubtful)
	type known struct {
		start, end int64
		// Where the word's audio surely stops: its end, or the end of its
		// part when the provider's end lies past it.
		last  int64
		batch int
		ok    bool
	}
	times := make([]known, len(pieces))
	words := make([]Word, len(pieces))
	for i, piece := range pieces {
		word := Word{Text: piece.Text, Language: piece.Language, ProviderStartMS: piece.StartMS,
			ProviderEndMS: piece.EndMS, TimingUnreadable: piece.TimingUnreadable, Timing: TimingUntimed}
		if piece.StartMS != nil {
			word.Timing = TimingUnordered
			if ordered[i] {
				word.Timing = TimingOutside
				if start, part, ok := mapPoint(sent, original, *piece.StartMS, false); ok {
					batch := original[part].Batch
					word.Timing = TimingTimed
					word.StartMS = &start
					end, last := start, start
					if piece.EndMS != nil && *piece.EndMS >= *piece.StartMS {
						// An end is restored only within the stream of the start:
						// its part and the parts joined to it back to back (their
						// short pauses left out, the audio sent as one). Past a
						// pause, an end is mostly where the provider starts the
						// next piece: restored, it would span the whole pause.
						// The word then has no end, and lies within its stream.
						if mapped, endPart, ok := mapPoint(sent, original, *piece.EndMS, true); ok && endPart >= part && joined(sent, original, part, endPart) && mapped >= start {
							end, last = mapped, mapped
							word.EndMS = &end
						} else if *piece.EndMS > sent[part].EndMS {
							last = original[streamEnd(sent, original, part)].SourceEndMS
						}
					}
					times[i] = known{start: start, end: end, last: last, batch: batch, ok: true}
					p.heard[i] = heardAt{start: *piece.StartMS, end: *piece.StartMS, ok: true}
					if word.EndMS != nil {
						p.heard[i].end = *piece.EndMS
					}
				}
			}
		}
		words[i] = word
	}
	// The trusted pieces before and after each piece, in transcript order.
	previous, next := make([]int, len(pieces)), make([]int, len(pieces))
	last := -1
	for i := range pieces {
		previous[i] = last
		if times[i].ok {
			last = i
		}
	}
	last = -1
	for i := len(pieces) - 1; i >= 0; i-- {
		next[i] = last
		if times[i].ok {
			last = i
		}
	}
	windows := batchWindows(original, batches)
	for i, word := range words {
		batch, from, to := -1, 0, batches-1
		switch {
		case times[i].ok:
			batch = times[i].batch
		case previous[i] >= 0 && next[i] >= 0:
			from, to = times[previous[i]].batch, times[next[i]].batch
		case previous[i] >= 0:
			from, to = times[previous[i]].batch, times[previous[i]].batch
		case next[i] >= 0:
			from, to = times[next[i]].batch, times[next[i]].batch
		}
		if batch < 0 && from == to {
			batch = from
		}
		if batch < 0 && doubtful[i] && pieces[i].StartMS != nil {
			if _, part, ok := mapPoint(sent, original, *pieces[i].StartMS, false); ok &&
				(original[part].Batch == from || original[part].Batch == to) {
				batch = original[part].Batch
			}
		}
		p.owners[i] = batch
		if batch < 0 {
			p.unplaced = append(p.unplaced, word)
			p.between = append(p.between, [2]int{from, to})
			continue
		}
		// Bounds: the trusted times around the piece within its batch, or the
		// batch's own audio where there are none.
		if times[i].ok {
			word.BoundStartMS, word.BoundEndMS = times[i].start, times[i].last
		} else {
			word.BoundStartMS, word.BoundEndMS = windows[batch][0], windows[batch][1]
			if k := previous[i]; k >= 0 && times[k].batch == batch {
				word.BoundStartMS = times[k].end
			}
			if k := next[i]; k >= 0 && times[k].batch == batch {
				word.BoundEndMS = times[k].start
			}
			word.BoundStartMS = min(word.BoundStartMS, word.BoundEndMS)
		}
		word.Index = len(p.words[batch])
		p.words[batch] = append(p.words[batch], word)
	}
	return p
}

// inOrder marks the pieces whose starts form the longest run that never
// goes backwards (ties are in order), among those with a start not in doubt.
func inOrder(pieces []Piece, doubtful []bool) []bool {
	var indices []int
	for i, piece := range pieces {
		if piece.StartMS != nil && !doubtful[i] {
			indices = append(indices, i)
		}
	}
	// tails[k] is the index (into indices) ending the best run of length k+1.
	var tails []int
	parent := make([]int, len(indices))
	for j, i := range indices {
		start := *pieces[i].StartMS
		k := sort.Search(len(tails), func(k int) bool { return *pieces[indices[tails[k]]].StartMS > start })
		parent[j] = -1
		if k > 0 {
			parent[j] = tails[k-1]
		}
		if k == len(tails) {
			tails = append(tails, j)
		} else {
			tails[k] = j
		}
	}
	ordered := make([]bool, len(pieces))
	if len(tails) > 0 {
		for j := tails[len(tails)-1]; j >= 0; j = parent[j] {
			ordered[indices[j]] = true
		}
	}
	return ordered
}

// mapPoint restores a time on the audio sent to the source, through the
// part it lies in (sent and original parts are the same parts), and gives the
// index of that part. Where two parts meet, a start belongs to the later and
// an end to the earlier: what lies between their ranges was not sent. The
// same holds in the silence put between two parts of one recording (the
// pause holds no sound, so a word starting in it starts where the next part
// does). A time in no part otherwise (the silence between recordings, or past
// the end) has no place in a source.
func mapPoint(sent, original []Part, at int64, end bool) (int64, int, bool) {
	for i, part := range sent {
		joined := i+1 < len(sent) && original[i+1].Batch == original[i].Batch
		switch {
		case at < part.StartMS:
			return 0, -1, false
		case at < part.EndMS || (at == part.EndMS && (end || !joined)):
			source := original[i]
			length := source.SourceEndMS - source.SourceStartMS
			return source.SourceStartMS + audio.ScaleMS(at-part.StartMS, length, part.EndMS-part.StartMS), i, true
		case joined && at <= sent[i+1].StartMS:
			if end {
				return original[i].SourceEndMS, i, true
			}
			return original[i+1].SourceStartMS, i + 1, true
		}
	}
	return 0, -1, false
}

// joined reports whether the parts from first to last are one stream: sent
// back to back from one recording, each pause left out between them shorter
// than audio.PauseMS (batches planned before the pause was put in may join
// longer ones).
func joined(sent, original []Part, first, last int) bool {
	for i := first; i < last; i++ {
		if sent[i+1].StartMS != sent[i].EndMS || original[i+1].Batch != original[i].Batch ||
			original[i+1].SourceStartMS-original[i].SourceEndMS >= audio.PauseMS {
			return false
		}
	}
	return true
}

// streamEnd is the last part joined back to back to the given one.
func streamEnd(sent, original []Part, part int) int {
	for part+1 < len(sent) && joined(sent, original, part, part+1) {
		part++
	}
	return part
}

// batchWindows is, for each batch, the stretch of its source it covers.
func batchWindows(parts []Part, batches int) [][2]int64 {
	windows := make([][2]int64, batches)
	seen := make([]bool, batches)
	for _, part := range parts {
		if !seen[part.Batch] {
			windows[part.Batch][0], seen[part.Batch] = part.SourceStartMS, true
		}
		windows[part.Batch][1] = part.SourceEndMS
	}
	return windows
}

// timeline is where the parts of one batch lay in the request.
func timeline(sent, original []Part, batch int) []TimelineSegment {
	var segments []TimelineSegment
	for i, part := range sent {
		if original[i].Batch != batch {
			continue
		}
		segments = append(segments, TimelineSegment{SentStartMS: part.StartMS, SentEndMS: part.EndMS,
			SourceStartMS: original[i].SourceStartMS, SourceEndMS: original[i].SourceEndMS})
	}
	return segments
}

// result is batch's share of a request's answer. sent are the parts on the
// audio sent, original the same parts before the change of speed, and
// requestMS the length of the audio sent.
func (a answer) result(batch int, transcript Transcript, sent, original []Part, requestMS int64) Result {
	words := a.words[batch]
	if words == nil {
		words = []Word{}
	}
	times := "provider"
	if transcript.Corrected {
		times = "gateway"
	}
	return Result{Words: words, Timeline: timeline(sent, original, batch), RequestMS: requestMS,
		NoSpeech: transcript.NoSpeech, ProviderTimes: times, Recovery: a.of(batch), Metrics: transcript.Metrics}
}

// unplacedWords is the text no batch could be given, with the batches (places
// in the request) it may belong to.
func (p placement) unplacedWords() []UnplacedWord {
	words := make([]UnplacedWord, len(p.unplaced))
	for i, word := range p.unplaced {
		words[i] = UnplacedWord{Word: word, Batches: p.between[i]}
	}
	return words
}

// savedParts is how the parts of a request lay, to be saved with its answer.
func savedParts(sent, original []Part) []SavedPart {
	parts := make([]SavedPart, len(sent))
	for i, part := range sent {
		parts[i] = SavedPart{Batch: original[i].Batch, SentStartMS: part.StartMS, SentEndMS: part.EndMS,
			SourceStartMS: original[i].SourceStartMS, SourceEndMS: original[i].SourceEndMS}
	}
	return parts
}

// restoredParts are the parts of a saved request as place reads them: on the
// audio sent, and in their sources with their batches.
func restoredParts(saved []SavedPart) (sent, original []Part) {
	sent, original = make([]Part, len(saved)), make([]Part, len(saved))
	for i, part := range saved {
		sent[i] = Part{StartMS: part.SentStartMS, EndMS: part.SentEndMS, SourceStartMS: part.SourceStartMS,
			SourceEndMS: part.SourceEndMS, Batch: part.Batch}
		original[i] = Part{SourceStartMS: part.SourceStartMS, SourceEndMS: part.SourceEndMS, Batch: part.Batch}
	}
	return sent, original
}
