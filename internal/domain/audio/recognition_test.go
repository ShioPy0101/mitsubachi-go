package audio

import (
	"encoding/base64"
	"reflect"
	"testing"
	"time"
)

const ms = time.Millisecond

func spans(pairs ...int64) []Interval {
	out := make([]Interval, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, Interval{Start: time.Duration(pairs[i]) * ms, End: time.Duration(pairs[i+1]) * ms})
	}
	return out
}

func TestRecognitionKeepsSpeechAndCutsPausesDownToTheMargins(t *testing.T) {
	materials := spans(1000, 9000, 20000, 21000)
	// Two words close together, a long pause, one more word; then a material
	// whose detection heard nothing voiced inside it.
	voiced := spans(1500, 2000, 2200, 3000, 6000, 6500)
	got := RecognitionRanges(materials, voiced, Recognition{Enabled: true, Before: 150 * ms, After: 200 * ms})
	// 1350..3200 (the 200 ms gap is inside the margins) and 5850..6700 on the
	// source timeline; the material without voiced spans whole.
	if want := spans(1350, 3200, 5850, 6700, 20000, 21000); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if inside := Within(got, materials[0]); !reflect.DeepEqual(inside, spans(350, 2200, 4850, 5700)) {
		t.Fatalf("material share: %v", inside)
	}
}

func TestRecognitionIsNotCutAtMaterialBoundaries(t *testing.T) {
	// A long utterance cut at the segment length limit: the materials touch,
	// and the range for recognition runs across their boundary in one piece.
	materials := spans(0, 5000, 5000, 8000)
	voiced := spans(4000, 6000)
	got := RecognitionRanges(materials, voiced, Recognition{Enabled: true, Before: 300 * ms, After: 300 * ms})
	if want := spans(3700, 6300); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// The per-material share, for the transcription of material files.
	if a, b := Within(got, materials[0]), Within(got, materials[1]); !reflect.DeepEqual(a, spans(3700, 5000)) || !reflect.DeepEqual(b, spans(0, 1300)) {
		t.Fatalf("shares: %v %v", a, b)
	}
}

func TestRecognitionSendsSpeechRegionsWholeWhenNotCutDown(t *testing.T) {
	materials := spans(1000, 3000)
	for _, tc := range []struct {
		name     string
		voiced   []Interval
		settings Recognition
	}{
		{"disabled", spans(1500, 1600), Recognition{}},
		{"no voiced spans from the method", nil, Recognition{Enabled: true}},
	} {
		if got := RecognitionRanges(materials, tc.voiced, tc.settings); !reflect.DeepEqual(got, materials) {
			t.Fatalf("%s: got %v", tc.name, got)
		}
	}
}

func TestVoicedAndLongSilenceComeFromOneSilenceDetection(t *testing.T) {
	silence := spans(0, 1000, 3000, 3200, 5000, 6000)
	if got := Voiced(7*time.Second, silence); !reflect.DeepEqual(got, spans(1000, 3000, 3200, 5000, 6000, 7000)) {
		t.Fatalf("voiced %v", got)
	}
	if got := LongSilence(silence, 500*ms); !reflect.DeepEqual(got, spans(0, 1000, 5000, 6000)) {
		t.Fatalf("long silence %v", got)
	}
	if got := Voiced(time.Second, spans(0, 1000)); got == nil || len(got) != 0 {
		t.Fatalf("an all-silent source has no voiced spans but still reports them: %#v", got)
	}
}

func TestBrowserVADVersion2ReadsVoicedFrames(t *testing.T) {
	// 10 frames (960 ms): frames 1-3 and 7 are voiced.
	bits := []byte{0b0111_0001, 0b0000_0000}
	vad := BrowserVAD{
		SchemaVersion: 2, Method: "browser", Model: "silero-vad-legacy",
		DurationMS: 960, SpeechMS: 500, SegmentCount: 1, Segments: [][]int64{{96, 596}},
		VoicedFrames: base64.StdEncoding.EncodeToString(bits),
	}
	speech, err := vad.Speech(950*ms, time.Hour, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(speech.Material, spans(96, 596)) || !reflect.DeepEqual(speech.Voiced, spans(96, 384, 672, 768)) {
		t.Fatalf("speech %+v", speech)
	}

	vad.VoicedFrames = base64.StdEncoding.EncodeToString(make([]byte, 5))
	if _, err := vad.Speech(950*ms, time.Hour, 10); err == nil {
		t.Fatal("accepted voiced frames for a different length")
	}
	vad.VoicedFrames = "not base64"
	if _, err := vad.Speech(950*ms, time.Hour, 10); err == nil {
		t.Fatal("accepted unreadable voiced frames")
	}
}

func TestBrowserVADVersion1HasNoVoicedSpans(t *testing.T) {
	vad := BrowserVAD{SchemaVersion: 1, Method: "browser", Model: "silero-vad-legacy",
		DurationMS: 1000, SpeechMS: 500, SegmentCount: 1, Segments: [][]int64{{0, 500}}}
	speech, err := vad.Speech(time.Second, time.Hour, 10)
	if err != nil || speech.Voiced != nil || len(speech.Material) != 1 {
		t.Fatalf("speech %+v, error %v", speech, err)
	}
}
