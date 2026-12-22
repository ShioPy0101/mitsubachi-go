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

// RecognitionBatch is the audio of one recording sent in one request: its
// ranges back to back, with nothing between them (the pauses left out are
// simply not sent).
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
	for _, r := range ranges {
		start, end := r[0], r[1]
		if end-start > maximumMS-current.DurationMS && len(current.Parts) > 0 {
			flush()
		}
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
