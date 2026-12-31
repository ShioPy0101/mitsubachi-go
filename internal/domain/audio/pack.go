package audio

import "sort"

// Recording is what one recording of a submission still has to send: the
// ranges of its source, in order, and the pauses put between them.
type Recording struct {
	ID     int64
	Ranges [][2]int64
	Pauses PauseLimit
}

// PackedBatch is the part of one recording that goes in one request.
type PackedBatch struct {
	Recording int64
	RecognitionBatch
}

// PackRecordings plans the requests of several recordings known in full:
// as few as it can find, each of at most maximumMS of audio (gapMS between
// recordings included) and maximumRecordings recordings. No request holds a
// recording twice, and a recording's batches keep their order.
//
// It first keeps recordings whole and fits them together (best fit, longest
// first). Whole recordings can leave every request partly empty, so it also
// lays all recordings end to end and cuts at the pauses between ranges, as a
// long recording is cut anyway. The second plan is used only when it saves a
// request: a recording sent in one piece is easier to retry.
func PackRecordings(recordings []Recording, maximumMS int64, maximumRecordings int, gapMS int64) [][]PackedBatch {
	if maximumMS <= 0 || maximumRecordings <= 0 {
		return nil
	}
	whole := packWhole(recordings, maximumMS, maximumRecordings, gapMS)
	if filled := packFilled(recordings, maximumMS, maximumRecordings, gapMS); len(filled) < len(whole) {
		return filled
	}
	return whole
}

func packWhole(recordings []Recording, maximumMS int64, maximumRecordings int, gapMS int64) [][]PackedBatch {
	type entry struct {
		PackedBatch
		recording, position int
	}
	var entries []entry
	for i, recording := range recordings {
		for position, batch := range PlanRecognitionBatches(recording.Ranges, maximumMS, recording.Pauses) {
			entries = append(entries, entry{PackedBatch{recording.ID, batch}, i, position})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].DurationMS > entries[j].DurationMS })
	type bin struct {
		entries []entry
		used    int64
	}
	var bins []*bin
	for _, e := range entries {
		var best *bin
		for _, b := range bins {
			if b.used+gapMS+e.DurationMS > maximumMS || len(b.entries) >= maximumRecordings || best != nil && b.used <= best.used {
				continue
			}
			held := false
			for _, other := range b.entries {
				held = held || other.recording == e.recording
			}
			if !held {
				best = b
			}
		}
		if best == nil {
			bins = append(bins, &bin{entries: []entry{e}, used: e.DurationMS})
			continue
		}
		best.entries, best.used = append(best.entries, e), best.used+gapMS+e.DurationMS
	}
	// Requests, and the recordings within one, follow the order given. A
	// recording's own batches must stay in order across requests.
	before := func(a, b entry) bool {
		if a.recording != b.recording {
			return a.recording < b.recording
		}
		return a.position < b.position
	}
	for _, b := range bins {
		sort.Slice(b.entries, func(i, j int) bool { return before(b.entries[i], b.entries[j]) })
	}
	sort.SliceStable(bins, func(i, j int) bool { return before(bins[i].entries[0], bins[j].entries[0]) })
	requests := make([][]PackedBatch, len(bins))
	last := map[int]int{}
	for i, b := range bins {
		for _, e := range b.entries {
			if position, ok := last[e.recording]; ok && e.position < position {
				// Two batches of one recording ended up in reversed requests.
				return packFilled(recordings, maximumMS, maximumRecordings, gapMS)
			}
			last[e.recording] = e.position
			requests[i] = append(requests[i], e.PackedBatch)
		}
	}
	return requests
}

func packFilled(recordings []Recording, maximumMS int64, maximumRecordings int, gapMS int64) [][]PackedBatch {
	var requests [][]PackedBatch
	var request []PackedBatch
	var used int64
	next := func() {
		if len(request) > 0 {
			requests = append(requests, request)
		}
		request, used = nil, 0
	}
	for _, recording := range recordings {
		rest := recording.Ranges
		for len(rest) > 0 {
			if len(request) >= maximumRecordings {
				next()
			}
			room := maximumMS
			if len(request) > 0 {
				room -= used + gapMS
			}
			taken, batch := fillBatch(rest, room, len(request) == 0, recording.Pauses)
			if taken == nil {
				next()
				continue
			}
			if len(request) > 0 {
				used += gapMS
			}
			request, used = append(request, PackedBatch{recording.ID, batch}), used+batch.DurationMS
			rest = taken.rest
			if len(rest) > 0 {
				next()
			}
		}
	}
	next()
	return requests
}

type filled struct{ rest [][2]int64 }

// fillBatch takes the ranges that fit in room, whole. Only a range that is
// longer than an empty request is cut. It returns nil when nothing fits.
func fillBatch(ranges [][2]int64, room int64, empty bool, pauses PauseLimit) (*filled, RecognitionBatch) {
	var batch RecognitionBatch
	var previous int64
	for i, r := range ranges {
		var pause int64
		if i > 0 {
			pause = pauses.Pause(r[0] - previous)
		}
		length := r[1] - r[0]
		if batch.DurationMS+pause+length > room {
			if i > 0 || !empty {
				if i == 0 {
					return nil, RecognitionBatch{}
				}
				return &filled{ranges[i:]}, batch
			}
			batch.Parts = []RecognitionPart{{EndMS: room, SourceStartMS: r[0], SourceEndMS: r[0] + room}}
			batch.DurationMS = room
			rest := append([][2]int64{{r[0] + room, r[1]}}, ranges[1:]...)
			return &filled{rest}, batch
		}
		batch.DurationMS += pause
		batch.Parts = append(batch.Parts, RecognitionPart{StartMS: batch.DurationMS, EndMS: batch.DurationMS + length,
			SourceStartMS: r[0], SourceEndMS: r[1]})
		batch.DurationMS += length
		previous = r[1]
	}
	return &filled{}, batch
}
