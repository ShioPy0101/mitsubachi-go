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

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// ReadFeatures decodes source once, as a stream, and computes its acoustic
// features (see audio.Features). Nothing is written to disk and only the
// features are kept, so memory grows with the length only by a few bytes per
// 10 ms.
func (t MediaTools) ReadFeatures(ctx context.Context, source string, spectral bool) (audio.Features, error) {
	if !filepath.IsAbs(source) {
		return audio.Features{}, fmt.Errorf("invalid feature source")
	}
	decode, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(decode, t.FFmpeg, "-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "file",
		"-i", source, "-map", "0:a:0", "-ac", "1", "-ar", strconv.Itoa(audio.FeatureSampleRate), "-f", "s16le", "pipe:1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return audio.Features{}, err
	}
	if err := cmd.Start(); err != nil {
		return audio.Features{}, err
	}
	extractor := audio.NewFeatureExtractor(spectral)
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
		extractor.Write(samples[:whole/2])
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
		return audio.Features{}, errors.New("could not decode audio for its features")
	}
	return extractor.Features(), nil
}
