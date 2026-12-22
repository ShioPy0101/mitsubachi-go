package ffmpeg

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// ReadFeatures decodes source once, as a stream, and computes its acoustic
// features (see audio.Features). Nothing is written to disk and only the
// features are kept, so memory grows with the length only by a few bytes per
// 10 ms.
func (t MediaTools) ReadFeatures(ctx context.Context, source string, spectral bool, gainDB float64) (audio.Features, error) {
	if !filepath.IsAbs(source) || !audio.ValidGain(gainDB) {
		return audio.Features{}, fmt.Errorf("invalid feature source")
	}
	extractor := audio.NewFeatureExtractor(spectral)
	if err := t.decodeMono(ctx, source, audio.FeatureSampleRate, gainDB, extractor.Write); err != nil {
		return audio.Features{}, errors.New("could not decode audio for its features")
	}
	return extractor.Features(), nil
}

// MeasureLoudness decodes source once, as a stream, at the rate speech
// detection reads, and measures its loudness (see audio.LoudnessMeter).
func (t MediaTools) MeasureLoudness(ctx context.Context, source string) (audio.Loudness, error) {
	if !filepath.IsAbs(source) {
		return audio.Loudness{}, fmt.Errorf("invalid loudness source")
	}
	meter := audio.NewLoudnessMeter()
	if err := t.decodeMono(ctx, source, audio.LoudnessSampleRate, 0, meter.Write); err != nil {
		return audio.Loudness{}, errors.New("could not decode audio for its loudness")
	}
	return meter.Loudness(), nil
}

// decodeMono streams source as 16-bit mono samples at rate, with the gain
// applied, to write. Nothing is written to disk.
func (t MediaTools) decodeMono(ctx context.Context, source string, rate int, gainDB float64, write func([]int16)) error {
	decode, cancel := context.WithCancel(ctx)
	defer cancel()
	args := []string{"-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "file", "-i", source, "-map", "0:a:0"}
	if filter := gainFilter(gainDB); filter != "" {
		args = append(args, "-af", strings.TrimSuffix(filter, ","))
	}
	args = append(args, "-ac", "1", "-ar", strconv.Itoa(rate), "-f", "s16le", "pipe:1")
	cmd := exec.CommandContext(decode, t.FFmpeg, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	reader := bufio.NewReaderSize(stdout, 64<<10)
	raw := make([]byte, 32<<10)
	samples := make([]int16, len(raw)/2)
	var carry []byte
	for {
		n, readErr := reader.Read(raw[len(carry):])
		copy(raw, carry)
		data := raw[:len(carry)+n]
		whole := len(data) &^ 1
		for i := 0; i < whole; i += 2 {
			samples[i/2] = int16(binary.LittleEndian.Uint16(data[i:]))
		}
		write(samples[:whole/2])
		carry = append(carry[:0], data[whole:]...)
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			err = readErr
			break
		}
	}
	if err != nil {
		cancel()
	}
	if waitErr := cmd.Wait(); err != nil || waitErr != nil {
		return errors.Join(err, waitErr)
	}
	return nil
}
