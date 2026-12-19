package ffmpeg

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// ExportFormat preserves channels and sample rate. FLAC also covers sample
// rates outside the MP3 encoder's supported set.
func ExportFormat(meta audio.Metadata) string {
	if meta.Channels <= 2 {
		switch meta.SampleRate {
		case 8000, 11025, 12000, 16000, 22050, 24000, 32000, 44100, 48000:
			return "mp3"
		}
	}
	return "flac"
}

// Export streams disjoint source intervals through a single final encoder.
// Each decoder seeks directly to its interval; no generated files are needed.
func (t MediaTools) Export(ctx context.Context, source string, meta audio.Metadata, ranges []audio.Interval, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rate, channels := strconv.Itoa(meta.SampleRate), strconv.Itoa(meta.Channels)
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-xerror", "-threads", "1", "-f", "s32le", "-ar", rate, "-ac", channels}
	if meta.ChannelLayout != "" {
		args = append(args, "-channel_layout", meta.ChannelLayout)
	}
	args = append(args, "-i", "pipe:0", "-map", "0:a:0", "-threads", "1")
	if ExportFormat(meta) == "mp3" {
		args = append(args, "-c:a", "libmp3lame", "-q:a", "2", "-write_xing", "0", "-f", "mp3")
	} else {
		args = append(args, "-c:a", "flac", "-f", "flac")
	}
	encoder := exec.CommandContext(ctx, t.FFmpeg, append(args, "pipe:1")...)
	in, err := encoder.StdinPipe()
	if err != nil {
		return err
	}
	encoder.Stdout = out
	if err = encoder.Start(); err != nil {
		in.Close()
		return err
	}
	feed := make(chan error, 1)
	go func() {
		defer in.Close()
		for _, interval := range ranges {
			preroll := min(interval.Start, 500*time.Millisecond)
			// Accurate input seek discards keyframe preroll. The additional trim
			// avoids cutting MP3 decoder priming at the requested boundary.
			filter := fmt.Sprintf("atrim=start=%s:duration=%s,asetpts=PTS-STARTPTS", secondsArg(preroll), secondsArg(interval.End-interval.Start))
			decoder := exec.CommandContext(ctx, t.FFmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-xerror", "-threads", "1", "-protocol_whitelist", "file", "-ss", secondsArg(interval.Start-preroll), "-i", source, "-map", "0:a:0", "-t", secondsArg(interval.End-interval.Start), "-af", filter, "-threads", "1", "-ar", rate, "-ac", channels, "-c:a", "pcm_s32le", "-f", "s32le", "pipe:1")
			decoder.Stdout = in
			if err := decoder.Run(); err != nil {
				feed <- fmt.Errorf("decode selected interval: %w", err)
				cancel()
				return
			}
		}
		feed <- nil
	}()
	err = encoder.Wait()
	cancel()
	if feedErr := <-feed; feedErr != nil {
		return feedErr
	}
	if err != nil {
		return fmt.Errorf("encode audio export: %w", err)
	}
	return nil
}
