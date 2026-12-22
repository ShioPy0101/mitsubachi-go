package transcriptionbatch

import (
	"context"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

type tempoGateway struct {
	parts    []Part
	activity []Activity
}

func (g *tempoGateway) TranscribeBatch(_ context.Context, _ []byte, parts []Part, activity []Activity) (Transcript, error) {
	g.parts, g.activity = parts, activity
	return Transcript{Pieces: []Piece{timedPiece("後半", 1700, 1800)}}, nil
}

func TestFasterRequestsRestoreTimesThroughTheMeasuredTimeline(t *testing.T) {
	gateway := &tempoGateway{}
	worker := Worker{Gateway: gateway}
	jobs := []Job{batch(1, [2]int64{1000, 3000}), batch(2, [2]int64{4000, 6000})}
	parts, _ := combine(jobs)
	activity := []Activity{{Audible: true, FirstMS: 300, LastMS: 1800}, {Audible: true, LastMS: 2000}}
	rendered := RenderedBatch{Parts: idealParts(parts, 1.5), Activity: activity}
	transcript, err := worker.transcribeRendered(t.Context(), parts, rendered)
	if err != nil {
		t.Fatal(err)
	}
	if gateway.parts[1].StartMS != 1583 || gateway.parts[1].EndMS != 2916 || gateway.activity[0].FirstMS != 200 {
		t.Fatalf("sent timeline: %+v %+v", gateway.parts, gateway.activity)
	}
	p := place(transcript.Pieces, rendered.Parts, parts, 2)
	if len(p.words[0]) != 0 || len(p.words[1]) != 1 || *p.words[1][0].StartMS != 4176 || *p.words[1][0].EndMS != 4326 {
		t.Fatalf("source timeline: %+v", p.words)
	}
}

// Ranges of a long recording may be separated by minutes of removed
// silence, while the audio sent is only a few seconds long.
func TestLongRecordingTimesRestoreThroughEveryRange(t *testing.T) {
	job := batch(1, [2]int64{150000, 151000}, [2]int64{1400000, 1401000}, [2]int64{2715000, 2716000})
	parts, _ := combine([]Job{job})
	sent := idealParts(parts, 1.5)
	pieces := []Piece{timedPiece("前", 100, 200), timedPiece("中", 700, 800), timedPiece("後", 1400, 1500)}
	words := place(pieces, sent, parts, 1).words[0]
	expected := [][2]int64{{150150, 150300}, {1400050, 1400200}, {2715100, 2715250}}
	for i, word := range words {
		if *word.StartMS != expected[i][0] || *word.EndMS != expected[i][1] {
			t.Fatalf("word %d: %d..%d", i, *word.StartMS, *word.EndMS)
		}
	}
}

// idealParts gives test doubles an estimated timeline with unscaled padding.
func idealParts(parts []Part, speed audio.PlaybackSpeed) []Part {
	sent := append([]Part(nil), parts...)
	var previous, cursor int64
	for first := 0; first < len(parts); {
		start := parts[first].StartMS
		cursor += start - previous
		last := first + 1
		for last < len(parts) && parts[last].Batch == parts[first].Batch && parts[last].StartMS == parts[last-1].EndMS {
			last++
		}
		for i := first; i < last; i++ {
			sent[i].StartMS = cursor + speed.SentMS(parts[i].StartMS-start)
			sent[i].EndMS = cursor + speed.SentMS(parts[i].EndMS-start)
		}
		previous, cursor = parts[last-1].EndMS, sent[last-1].EndMS
		first = last
	}
	return sent
}
