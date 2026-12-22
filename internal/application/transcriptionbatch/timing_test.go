package transcriptionbatch

import (
	"reflect"
	"testing"
)

func at(value int64) *int64 { return &value }

func timedPiece(text string, start, end int64) Piece {
	return Piece{Text: text, StartMS: at(start), EndMS: at(end)}
}

// twoRanges is one recording sent as two ranges back to back: the pause
// between 1000 and 5000 of the source was left out.
func twoRanges() []Part {
	return []Part{
		{StartMS: 0, EndMS: 1000, SourceStartMS: 0, SourceEndMS: 1000},
		{StartMS: 1000, EndMS: 2000, SourceStartMS: 5000, SourceEndMS: 6000},
	}
}

func TestPlaceRestoresTheProviderTimesWithoutChangingThem(t *testing.T) {
	original := twoRanges()
	// Sent at 2x: the audio is half as long.
	sent := []Part{{StartMS: 0, EndMS: 500, SourceStartMS: 0, SourceEndMS: 1000}, {StartMS: 500, EndMS: 1000, SourceStartMS: 5000, SourceEndMS: 6000}}
	pieces := []Piece{
		timedPiece("東京", 100, 200),
		// A point in time: kept as a point, not widened.
		timedPiece("、", 300, 300),
		// Starts where the two ranges meet: in the later range.
		timedPiece("品川", 500, 600),
	}
	p := place(pieces, sent, original, 1)
	words := p.words[0]
	if len(words) != 3 || p.ambiguous[0] {
		t.Fatalf("placed: %+v", p)
	}
	want := []struct{ start, end int64 }{{200, 400}, {600, 600}, {5000, 5200}}
	for i, word := range words {
		if word.Timing != TimingTimed || *word.StartMS != want[i].start || *word.EndMS != want[i].end ||
			*word.ProviderStartMS != *pieces[i].StartMS || *word.ProviderEndMS != *pieces[i].EndMS ||
			word.BoundStartMS != want[i].start || word.BoundEndMS != want[i].end || word.Index != i || word.Text != pieces[i].Text {
			t.Fatalf("word %d: %+v", i, word)
		}
	}
}

func TestPlaceKeepsAnEndInThePartOfItsStart(t *testing.T) {
	original := twoRanges()
	pieces := []Piece{
		// Ends where the provider starts the next piece, past the seam: the
		// pause between the ranges was not sent, so the end is not restored
		// and the word lies within its range.
		timedPiece("まもなく", 700, 1100),
		timedPiece("相生", 1100, 1300),
		// Ends past all the audio sent: the same.
		timedPiece("です", 1800, 2500),
	}
	words := place(pieces, original, original, 1).words[0]
	want := [][3]int64{{700, 700, 1000}, {5100, 5100, 5300}, {5800, 5800, 6000}}
	for i, word := range words {
		if *word.StartMS != want[i][0] || word.BoundStartMS != want[i][1] || word.BoundEndMS != want[i][2] ||
			*word.ProviderEndMS != *pieces[i].EndMS || (i == 1) != (word.EndMS != nil) {
			t.Fatalf("word %d: %+v", i, word)
		}
	}
	if *words[1].EndMS != 5300 {
		t.Fatalf("end within the range: %d", *words[1].EndMS)
	}
}

func TestPlaceRestoresAnEndAcrossAShortPauseLeftOut(t *testing.T) {
	// Two ranges 100 ms apart in the source, sent back to back: one stream.
	original := []Part{
		{StartMS: 0, EndMS: 1000, SourceStartMS: 0, SourceEndMS: 1000},
		{StartMS: 1000, EndMS: 2000, SourceStartMS: 1100, SourceEndMS: 2100},
	}
	words := place([]Piece{timedPiece("つづく", 900, 1200)}, original, original, 1).words[0]
	if *words[0].StartMS != 900 || words[0].EndMS == nil || *words[0].EndMS != 1300 || words[0].BoundEndMS != 1300 {
		t.Fatalf("word: %+v", words[0])
	}
}

func TestPlacePutsATimeInAPauseAtTheSeam(t *testing.T) {
	// One recording, its two ranges sent with the pause between them.
	original := []Part{
		{StartMS: 0, EndMS: 1000, SourceStartMS: 0, SourceEndMS: 1000},
		{StartMS: 1250, EndMS: 2250, SourceStartMS: 5000, SourceEndMS: 6000},
	}
	pieces := []Piece{
		// Ends in the pause: where the earlier range stops.
		timedPiece("次は", 800, 1100),
		// Starts in the pause, or where the earlier range stops: there is no
		// sound before the later range, so the word starts with it.
		timedPiece("伊", 1100, 1300),
		timedPiece("川谷", 1300, 1500),
	}
	words := place(pieces, original, original, 1).words[0]
	want := [][2]int64{{800, 1000}, {5000, 5050}, {5050, 5250}}
	for i, word := range words {
		if word.Timing != TimingTimed || *word.StartMS != want[i][0] || *word.EndMS != want[i][1] || *word.ProviderStartMS != *pieces[i].StartMS {
			t.Fatalf("word %d: %+v", i, word)
		}
	}
	if start, part, ok := mapPoint(original, original, 1000, false); !ok || start != 5000 || part != 1 {
		t.Fatalf("a start where the range stops: %d %d %v", start, part, ok)
	}
}

func TestPlaceDoesNotLetOneWrongTimeDiscreditTheOthers(t *testing.T) {
	original := []Part{{StartMS: 0, EndMS: 10_000, SourceStartMS: 20_000, SourceEndMS: 30_000}}
	pieces := []Piece{
		timedPiece("一", 1000, 1200),
		timedPiece("二", 2000, 2200),
		// Jumps back: the order of the transcript says it is wrong.
		timedPiece("三", 500, 700),
		timedPiece("四", 3000, 3200),
		{Text: "五"},
		timedPiece("六", 4000, 4100),
	}
	words := place(pieces, original, original, 1).words[0]
	timing := make([]string, len(words))
	for i, word := range words {
		timing[i] = word.Timing
	}
	if !reflect.DeepEqual(timing, []string{"timed", "timed", "unordered", "timed", "untimed", "timed"}) {
		t.Fatalf("timing %v", timing)
	}
	// The provider's time stays as received; the word is only placed
	// between its trusted neighbours.
	three := words[2]
	if *three.ProviderStartMS != 500 || three.StartMS != nil || three.BoundStartMS != 22_200 || three.BoundEndMS != 23_000 {
		t.Fatalf("unordered word: %+v", three)
	}
	if five := words[4]; five.StartMS != nil || five.BoundStartMS != 23_200 || five.BoundEndMS != 24_000 {
		t.Fatalf("untimed word: %+v", five)
	}
}

func TestPlaceBoundsTextWithoutAnyTimeByTheBatchsAudio(t *testing.T) {
	original := twoRanges()
	words := place([]Piece{{Text: "時刻のない文"}}, original, original, 1).words[0]
	if len(words) != 1 || words[0].Timing != TimingUntimed || words[0].BoundStartMS != 0 || words[0].BoundEndMS != 6000 {
		t.Fatalf("words: %+v", words)
	}
}

func TestPlaceGivesTextBetweenRecordingsToNeitherUnlessTheOrderTells(t *testing.T) {
	// Two recordings in one request, 250 ms of padding between them.
	original := []Part{
		{StartMS: 0, EndMS: 1000, SourceStartMS: 0, SourceEndMS: 1000, Batch: 0},
		{StartMS: 1250, EndMS: 2250, SourceStartMS: 7000, SourceEndMS: 8000, Batch: 1},
	}
	pieces := []Piece{
		timedPiece("前", 100, 300),
		// In the padding, and out of order: the transcript puts it between
		// two words of recording 0, so it is recording 0's.
		timedPiece("間", 1100, 1150),
		timedPiece("続き", 900, 990),
		// Without time, between the recordings: either may own it.
		{Text: "不明"},
		timedPiece("後", 1300, 1500),
	}
	p := place(pieces, original, original, 2)
	texts := func(words []Word) (out []string) {
		for _, word := range words {
			out = append(out, word.Text)
		}
		return out
	}
	if !reflect.DeepEqual(texts(p.words[0]), []string{"前", "間", "続き"}) || !reflect.DeepEqual(texts(p.words[1]), []string{"後"}) ||
		p.words[0][1].Timing != TimingUnordered || *p.words[0][1].ProviderStartMS != 1100 ||
		!reflect.DeepEqual(p.ambiguous, []bool{true, true}) || !reflect.DeepEqual(texts(p.unplaced), []string{"不明"}) {
		t.Fatalf("placement: %+v", p)
	}
	if got := p.superseded(1, "r"); len(got.Words) != 1 || len(got.Unplaced) != 1 || got.RequestID != "r" {
		t.Fatalf("superseded: %+v", got)
	}
}

func TestPlaceKeepsAWordsEndOnlyWithinItsOwnRecording(t *testing.T) {
	original := []Part{
		{StartMS: 0, EndMS: 1000, SourceStartMS: 0, SourceEndMS: 1000, Batch: 0},
		{StartMS: 1250, EndMS: 2250, SourceStartMS: 7000, SourceEndMS: 8000, Batch: 1},
	}
	words := place([]Piece{timedPiece("長い", 900, 1400), {Text: "後", StartMS: at(1500)}}, original, original, 2).words
	if *words[0][0].StartMS != 900 || words[0][0].EndMS != nil || *words[0][0].ProviderEndMS != 1400 || words[0][0].BoundEndMS != 1000 {
		t.Fatalf("word across recordings: %+v", words[0][0])
	}
	if *words[1][0].StartMS != 7250 || words[1][0].EndMS != nil {
		t.Fatalf("word without end: %+v", words[1][0])
	}
}
