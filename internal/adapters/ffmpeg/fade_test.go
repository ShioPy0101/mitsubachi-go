package ffmpeg

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// A part's ends fade in and out over 3 ms, so that the step between two cut
// parts does not click; the rest, its length and its activity are unchanged.
func TestPartsFadeAtTheirEnds(t *testing.T) {
	const samples = 20 * pcmSamplesPerMS
	source := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		binary.LittleEndian.PutUint16(source[i*2:], uint16(int16(10000)))
	}
	var out bytes.Buffer
	activity, err := copyPart(bytes.NewReader(source), &out, 20)
	if err != nil || out.Len() != len(source) || !activity.Audible || activity.FirstMS != 0 || activity.LastMS != 20 {
		t.Fatalf("copy: %d bytes, %+v, %v", out.Len(), activity, err)
	}
	sample := func(i int) int16 { return int16(binary.LittleEndian.Uint16(out.Bytes()[i*2:])) }
	if sample(0) != 0 || sample(samples-1) != 0 {
		t.Fatalf("ends %d %d, want 0", sample(0), sample(samples-1))
	}
	if half := sample(fadeSamples / 2); half < 4000 || half > 6000 {
		t.Fatalf("middle of the fade %d, want about 5000", half)
	}
	if sample(fadeSamples) != 10000 || sample(samples/2) != 10000 || sample(samples-1-fadeSamples) != 10000 {
		t.Fatal("audio outside the fades changed")
	}
}
