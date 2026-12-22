package ffmpeg

import (
	"encoding/binary"
	"io"
	"math"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// recognitionReader compresses 16-bit little-endian mono PCM as it is read
// (audio.RecognitionDynamics), for the audio sent for transcription. One reader is one stream: the compressor's state runs
// on from one read to the next.
type recognitionReader struct {
	source     io.Reader
	compressor *audio.Compressor
	odd        []byte
}

func newRecognitionReader(source io.Reader, sampleRate int) *recognitionReader {
	return &recognitionReader{source: source, compressor: audio.NewCompressor(audio.RecognitionDynamics, sampleRate)}
}

func (r *recognitionReader) Read(p []byte) (int, error) {
	n := copy(p, r.odd)
	r.odd = r.odd[:0]
	read, err := r.source.Read(p[n:])
	n += read
	whole := n &^ 1
	if whole < n {
		r.odd = append(r.odd, p[whole])
	}
	for i := 0; i < whole; i += 2 {
		sample := float64(int16(binary.LittleEndian.Uint16(p[i:]))) / 32768
		compressed := math.Round(r.compressor.Process(sample) * 32768)
		binary.LittleEndian.PutUint16(p[i:], uint16(int16(min(max(compressed, -32768), 32767))))
	}
	if err == io.EOF && len(r.odd) > 0 {
		r.odd = r.odd[:0]
	}
	return whole, err
}
