package audio

// RecognitionPart is one range of the source in a request for recognition:
// StartMS..EndMS on the request's own timeline (before any change of speed),
// SourceStartMS..SourceEndMS on the source's. Both have the same length.
type RecognitionPart struct {
	StartMS       int64 `json:"start_ms"`
	EndMS         int64 `json:"end_ms"`
	SourceStartMS int64 `json:"source_start_ms"`
	SourceEndMS   int64 `json:"source_end_ms"`
}

// PauseMS is the silence put between two ranges of a batch where the source
// pauses between them for at least as long. Ranges sent back to back would
// sound as one utterance: the provider then hears words across the join and
// times the start of a range's first word at the end of the range before.
// The pause is not the source's audio, so a time in it is in no range.
const PauseMS = 250

// RecognitionBatch is the audio of one recording sent in one request: its
// ranges in order, back to back where the source pauses for less than
// PauseMS between them and PauseMS apart elsewhere.
type RecognitionBatch struct {
	DurationMS int64             `json:"duration_ms"`
	Parts      []RecognitionPart `json:"parts"`
}

// PlanRecognitionBatches packs the ranges of one recording (source
// milliseconds, in order) into batches of at most maximumMS. A range goes
// whole into one batch; only a range longer than a whole batch is cut. The
// plan depends on the ranges and the request's limit only, never on where
// the recording's materials begin and end.
func PlanRecognitionBatches(ranges [][2]int64, maximumMS int64) []RecognitionBatch {
	var batches []RecognitionBatch
	var current RecognitionBatch
	flush := func() {
		if len(current.Parts) > 0 {
			batches = append(batches, current)
		}
		current = RecognitionBatch{}
	}
	var previous int64
	for _, r := range ranges {
		start, end := r[0], r[1]
		var pause int64
		if len(current.Parts) > 0 && start-previous >= PauseMS {
			pause = PauseMS
		}
		if end-start > maximumMS-current.DurationMS-pause && len(current.Parts) > 0 {
			flush()
			pause = 0
		}
		current.DurationMS += pause
		previous = end
		for start < end {
			length := min(end-start, maximumMS-current.DurationMS)
			current.Parts = append(current.Parts, RecognitionPart{StartMS: current.DurationMS, EndMS: current.DurationMS + length,
				SourceStartMS: start, SourceEndMS: start + length})
			current.DurationMS += length
			start += length
			if current.DurationMS == maximumMS {
				flush()
			}
		}
	}
	flush()
	return batches
}

// SourceRanges are the ranges of the source a batch's parts cover, in order.
func SourceRanges(parts []RecognitionPart) [][2]int64 {
	ranges := make([][2]int64, len(parts))
	for i, part := range parts {
		ranges[i] = [2]int64{part.SourceStartMS, part.SourceEndMS}
	}
	return ranges
}
