package transcriptionbatch

import (
	"context"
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
