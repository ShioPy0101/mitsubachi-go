package ffmpeg

import (
	"encoding/binary"
	"io"
	"math"
	"os"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// recognitionReader raises the quiet sounds of 16-bit little-endian mono PCM
// as it is read (audio.RecognitionUpward), for the audio sent for
// transcription. One reader is one stream: the compressor's state runs on
// from one read to the next. The peak normalization follows once the stream
// is written (normalizeRecognition).
type recognitionReader struct {
	source     io.Reader
	compressor *audio.UpwardCompressor
	odd        []byte
}

func newRecognitionReader(source io.Reader, sampleRate int) *recognitionReader {
	return &recognitionReader{source: source, compressor: audio.NewUpwardCompressor(audio.RecognitionUpward, sampleRate)}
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
		binary.LittleEndian.PutUint16(p[i:], uint16(pcmSample(r.compressor.Process(sample)*32768)))
	}
	if err == io.EOF && len(r.odd) > 0 {
		r.odd = r.odd[:0]
	}
	return whole, err
}

func pcmSample(value float64) int16 {
	return int16(min(max(math.Round(value), -32768), 32767))
}

// normalizeChunkMS is how much of the file normalizeRecognition holds at a
// time: a whole number of activity windows.
const normalizeChunkMS = 1000

// normalizeRecognition brings the peak of each source's parts in the PCM
// file (the parts' places on the batch's timeline) to
// audio.RecognitionPeakDB, with one gain per source, and measures where each
// part is audible on the result: the level the provider hears. It reads the
// file written, twice, and decodes nothing again.
func normalizeRecognition(pcm *os.File, parts []transcriptionbatch.Part, activity []transcriptionbatch.Activity) error {
	buffer := make([]byte, normalizeChunkMS*pcmBytesPerMS)
	each := func(part transcriptionbatch.Part, visit func(at int64, chunk []byte) error) error {
		for at := int64(0); at < part.EndMS-part.StartMS; at += normalizeChunkMS {
			chunk := buffer[:min(part.EndMS-part.StartMS-at, normalizeChunkMS)*pcmBytesPerMS]
			if _, err := pcm.ReadAt(chunk, (part.StartMS+at)*pcmBytesPerMS); err != nil {
				return err
			}
			if err := visit(at, chunk); err != nil {
				return err
			}
		}
		return nil
	}
	peaks := map[string]float64{}
	for _, part := range parts {
		peak := peaks[part.SourcePath]
		if err := each(part, func(_ int64, chunk []byte) error {
			for i := 0; i < len(chunk); i += 2 {
				peak = max(peak, math.Abs(float64(int16(binary.LittleEndian.Uint16(chunk[i:])))/32768))
			}
			return nil
		}); err != nil {
			return err
		}
		peaks[part.SourcePath] = peak
	}
	for i, part := range parts {
		gain := audio.PeakGain(peaks[part.SourcePath], audio.RecognitionPeakDB, audio.RecognitionPeakMaximumDB)
		activity[i] = transcriptionbatch.Activity{}
		if err := each(part, func(at int64, chunk []byte) error {
			for window := 0; window < len(chunk); window += 20 * pcmBytesPerMS {
				block := chunk[window:min(window+20*pcmBytesPerMS, len(chunk))]
				var energy int64
				for sample := 0; sample < len(block); sample += 2 {
					value := int64(pcmSample(float64(int16(binary.LittleEndian.Uint16(block[sample:]))) * gain))
					binary.LittleEndian.PutUint16(block[sample:], uint16(int16(value)))
					energy += value * value
				}
				// A conservative low-level silence check. Any sustained or
				// transient energy above this floor requires a timestamped
				// provider result.
				if energy > int64(len(block)/2)*130*130 {
					windowAt := at + int64(window/pcmBytesPerMS)
					if !activity[i].Audible {
						activity[i].Audible, activity[i].FirstMS = true, windowAt
					}
					activity[i].LastMS = windowAt + int64(len(block)/pcmBytesPerMS)
				}
			}
			if gain == 1 {
				return nil
			}
			_, err := pcm.WriteAt(chunk, (part.StartMS+at)*pcmBytesPerMS)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}
