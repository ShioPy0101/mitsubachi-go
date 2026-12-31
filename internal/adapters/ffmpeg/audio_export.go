package ffmpeg

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// ExportFormat chooses a format that holds the channels and sample rate as they are. FLAC also covers sample
// rates outside the MP3 encoder's supported set.
func ExportFormat(meta audio.Metadata) string {
	if meta.Channels <= 2 {
		switch meta.SampleRate {
		case 8000, 11025, 12000, 16000, 22050, 24000, 32000, 44100, 48000:
			return "mp3"
		}
	}
	// FLAC encodes at most 24 bits per sample in the supported FFmpeg.
	// Keep full-width integer and floating-point PCM in a lossless WAV.
	switch meta.Codec {
	case "pcm_s32le", "pcm_s32be", "pcm_f32le", "pcm_f32be", "pcm_f64le", "pcm_f64be":
		return "wav"
	default:
		return "flac"
	}
}

// Export streams disjoint source intervals through a single final encoder.
// Each decoder seeks directly to its interval; no generated files are needed.
// gainDB (0 = unchanged) is one gain for the whole recording, applied alike to
// every interval: the playback screen's automatic volume, measured on the
// whole file, not on each interval. The channels are made before the gain, so
// that a gain measured on the channels exported does not clip on the way.
func (t MediaTools) Export(ctx context.Context, source string, meta audio.Metadata, ranges []audio.Interval, gainDB float64, mix ExportChannels, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rate, channels := strconv.Itoa(meta.SampleRate), strconv.Itoa(meta.Channels)
	pcmFormat := "s32le"
	format := ExportFormat(mix.Metadata(meta))
	if format == "wav" {
		switch meta.Codec {
		case "pcm_f32le", "pcm_f32be":
			pcmFormat = "f32le"
		case "pcm_f64le", "pcm_f64be":
			pcmFormat = "f64le"
		}
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-xerror", "-threads", "1", "-f", pcmFormat, "-ar", rate, "-ac", channels}
	if meta.ChannelLayout != "" {
		args = append(args, "-channel_layout", meta.ChannelLayout)
	}
	args = append(args, "-i", "pipe:0", "-map", "0:a:0", "-threads", "1")
	var filters []string
	if filter := mix.filter(meta); filter != "" {
		filters = append(filters, filter)
	}
	if gainDB != 0 {
		filters = append(filters, "volume="+strconv.FormatFloat(gainDB, 'f', 3, 64)+"dB")
	}
	if len(filters) > 0 {
		args = append(args, "-af", strings.Join(filters, ","))
	}
	if format == "mp3" {
		args = append(args, "-c:a", "libmp3lame", "-q:a", "2", "-write_xing", "0", "-f", "mp3")
	} else if format == "wav" {
		args = append(args, "-c:a", "pcm_"+pcmFormat, "-rf64", "auto", "-f", "wav")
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
			decoder := exec.CommandContext(ctx, t.FFmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-xerror", "-threads", "1", "-protocol_whitelist", "file", "-ss", secondsArg(interval.Start-preroll), "-i", source, "-map", "0:a:0", "-t", secondsArg(interval.End-interval.Start), "-af", filter, "-threads", "1", "-ar", rate, "-ac", channels, "-c:a", "pcm_"+pcmFormat, "-f", pcmFormat, "pipe:1")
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
