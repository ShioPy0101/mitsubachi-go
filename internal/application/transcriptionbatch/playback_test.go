package transcriptionbatch

import (
	"context"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
	"testing"
)

type tempoGateway struct {
	parts    []Part
	activity []Activity
}

func (g *tempoGateway) TranscribeBatch(_ context.Context, _ []byte, parts []Part, activity []Activity) (Transcript, error) {
	g.parts, g.activity = parts, activity
	return Transcript{Words: []Word{{StartMS: 1700, EndMS: 1800, Text: "後半"}}}, nil
}

func TestFasterGeminiRestoresTimesAcrossCombinedParts(t *testing.T) {
	gateway := &tempoGateway{}
	worker := Worker{Gateway: gateway}
	parts := []Part{
		{SegmentID: 1, EndMS: 2000, SourceStartMS: 1000, SourceEndMS: 3000},
		{SegmentID: 2, StartMS: 2250, EndMS: 4250, SourceStartMS: 4000, SourceEndMS: 6000},
	}
	activity := []Activity{{Audible: true, FirstMS: 300, LastMS: 1800}, {Audible: true, LastMS: 2000}}
	transcript, err := worker.transcribeAtSpeed(t.Context(), nil, parts, activity, 1.5)
	if err != nil {
		t.Fatal(err)
	}
	if gateway.parts[1].StartMS != 1500 || gateway.parts[1].EndMS != 2833 || gateway.activity[0].FirstMS != 200 {
		t.Fatalf("sent timeline: %+v %+v", gateway.parts, gateway.activity)
	}
	results, _, err := distribute(parts, activity, transcript.Words, 4250)
	if err != nil || results[0].Text != "" || results[1].SourceStartMS != 4000 || len(results[1].Timestamps) != 1 ||
		results[1].Timestamps[0].Start != 0.3 || results[1].Timestamps[0].End != 0.45 {
		t.Fatalf("original timeline: %+v %v", results, err)
	}
}

// Parts of a long original recording may be separated by minutes of removed
// silence, while the transmitted batch is only a few seconds long.
func TestLongSourceWordTimesRestoreThroughEveryPiece(t *testing.T) {
	parts := []Part{
		{SegmentID: 1, StartMS: 0, EndMS: 1000, SourceStartMS: 150000, SourceEndMS: 151000},
		{SegmentID: 1, StartMS: 1000, EndMS: 2000, SourceStartMS: 1400000, SourceEndMS: 1401000},
		{SegmentID: 2, StartMS: 2250, EndMS: 3250, SourceStartMS: 2715000, SourceEndMS: 2716000},
	}
	speed := audio.PlaybackSpeed(1.5)
	sent := append([]Part(nil), parts...)
	for i := range sent {
		sent[i].StartMS = speed.SentMS(parts[i].StartMS)
		sent[i].EndMS = speed.SentMS(parts[i].EndMS)
	}
	words := []Word{{StartMS: 100, EndMS: 200, Text: "前"}, {StartMS: 700, EndMS: 800, Text: "中"}, {StartMS: 1600, EndMS: 1700, Text: "後"}}
	for i := range words {
		words[i].StartMS = restoreTime(parts, sent, speed, words[i].StartMS)
		words[i].EndMS = restoreTime(parts, sent, speed, words[i].EndMS)
	}
	results, _, err := distribute(parts, []Activity{{Audible: true}, {Audible: true}, {Audible: true}}, words, 3250)
	if err != nil {
		t.Fatal(err)
	}
	expected := [][2]int64{{150150, 150300}, {1400050, 1400200}, {2715150, 2715300}}
	for i, result := range results {
		if len(result.Timestamps) != 1 || len(result.Timestamps[0].SourceRanges) != 1 || result.Timestamps[0].SourceRanges[0] != expected[i] {
			t.Fatalf("piece %d: %+v", i, result)
		}
	}
}
