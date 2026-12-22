package ffmpeg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// stretchPCM time-stretches one independent material on the 16 kHz PCM
// timeline. atempo's overlap windows do not follow a fixed sample mapping:
// stretching across a material boundary can move sound into the next gap.
// Post-padding flushes the final window. Keep any actual nonzero tail beyond
// the nominal duration rather than cutting it off, then report the number of
// samples written (rounded up to a millisecond for the wire protocol).
func (t MediaTools) stretchPCM(ctx context.Context, input io.Reader, output *os.File, durationMS int64, speed audio.PlaybackSpeed) (int64, error) {
	start, err := output.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	cmd := exec.CommandContext(ctx, t.FFmpeg, "-nostdin", "-v", "error", "-xerror",
		"-f", "s16le", "-ar", "16000", "-ac", "1", "-i", "pipe:0",
		"-filter_threads", "1", "-af", fmt.Sprintf("apad=pad_dur=0.1,atempo=%g", speed.Value()), "-f", "s16le", "pipe:1")
	cmd.Stdin, cmd.Stdout = input, output
	if err := cmd.Run(); err != nil {
		return 0, errors.New("could not change recognition playback speed")
	}
	end, err := output.Seek(0, io.SeekCurrent)
	if err != nil || end <= start || (end-start)%2 != 0 {
		return 0, errors.New("invalid stretched PCM")
	}

	// The generated guard is digital silence. Only remove its zero samples;
	// this is not a speech/energy threshold, and never discards a quiet tail.
	nominal := start + max(speed.SentMS(durationMS), 1)*pcmBytesPerMS
	var block [4096]byte
	for end > nominal {
		size := min(int64(len(block)), end-nominal)
		if _, err := output.ReadAt(block[:size], end-size); err != nil {
			return 0, err
		}
		for size > 0 && block[size-1] == 0 && block[size-2] == 0 {
			size -= 2
			end -= 2
		}
		if size > 0 {
			break
		}
	}
	keptMS := (max(end, nominal) - start + pcmBytesPerMS - 1) / pcmBytesPerMS
	keptEnd := start + keptMS*pcmBytesPerMS
	if err := output.Truncate(keptEnd); err != nil {
		return 0, err
	}
	_, err = output.Seek(keptEnd, io.SeekStart)
	return keptMS, err
}
