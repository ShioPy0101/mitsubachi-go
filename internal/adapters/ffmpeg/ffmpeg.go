package ffmpeg

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

type MediaTools struct {
	FFmpeg  string
	FFprobe string
}

// Probe accepts a staged local file and rejects containers with real video.
// An attached album cover is permitted for audio formats that support one.
func (t MediaTools) Probe(ctx context.Context, path string) (audio.Metadata, error) {
	if !filepath.IsAbs(path) {
		return audio.Metadata{}, fmt.Errorf("audio input must be an absolute local path")
	}
	out, err := exec.CommandContext(ctx, t.FFprobe, "-v", "error", "-protocol_whitelist", "file",
		"-show_entries", "stream=codec_name,codec_type,sample_rate,channels,channel_layout,duration:stream_disposition=attached_pic:format=duration",
		"-of", "json", path).Output()
	if err != nil {
		return audio.Metadata{}, fmt.Errorf("probe audio: %w", err)
	}
	var info struct {
		Streams []struct {
			Codec       string `json:"codec_name"`
			Type        string `json:"codec_type"`
			Rate        string `json:"sample_rate"`
			Count       int    `json:"channels"`
			Layout      string `json:"channel_layout"`
			Length      string `json:"duration"`
			Disposition struct {
				AttachedPicture int `json:"attached_pic"`
			}
		}
		Format struct {
			Duration string
		}
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return audio.Metadata{}, fmt.Errorf("decode audio metadata: %w", err)
	}
	for _, stream := range info.Streams {
		if stream.Type == "video" && stream.Disposition.AttachedPicture != 1 {
			return audio.Metadata{}, fmt.Errorf("video streams are not accepted")
		}
	}
	for _, stream := range info.Streams {
		if stream.Type != "audio" {
			continue
		}
		rate, _ := strconv.Atoi(stream.Rate)
		seconds, err := strconv.ParseFloat(stream.Length, 64)
		if err != nil {
			seconds, err = strconv.ParseFloat(info.Format.Duration, 64)
		}
		if err != nil || math.IsNaN(seconds) || seconds <= 0 || seconds >= float64(math.MaxInt64)/float64(time.Second) ||
			rate <= 0 || stream.Count <= 0 || stream.Codec == "" {
			return audio.Metadata{}, fmt.Errorf("audio metadata is incomplete or invalid")
		}
		return audio.Metadata{Codec: stream.Codec, SampleRate: rate, Channels: stream.Count, ChannelLayout: stream.Layout,
			Duration: time.Duration(seconds * float64(time.Second))}, nil
	}
	return audio.Metadata{}, fmt.Errorf("no audio stream found")
}

// DetectSilence waits for FFmpeg to finish and discards intervals if decoding failed.
// The caller supplies a context bounded by the job deadline.
func (t MediaTools) DetectSilence(ctx context.Context, path string, duration time.Duration, noiseDB float64,
	minimumSilence time.Duration) ([]audio.Interval, error) {
	if !filepath.IsAbs(path) || duration <= 0 || noiseDB < -120 || noiseDB > 0 || math.IsNaN(noiseDB) || minimumSilence <= 0 {
		return nil, fmt.Errorf("invalid silence detection settings")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	filter := fmt.Sprintf("silencedetect=n=%gdB:d=%s", noiseDB, secondsArg(minimumSilence))
	cmd := exec.CommandContext(ctx, t.FFmpeg, "-nostdin", "-nostats", "-hide_banner", "-loglevel", "info",
		"-xerror", "-protocol_whitelist", "file", "-i", path, "-map", "0:a:0", "-af", filter, "-f", "null", "-")
	log, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start silence detection: %w", err)
	}
	silence, parseErr := parseSilence(log, duration)
	if parseErr != nil {
		cancel()
	}
	runErr := cmd.Wait()
	if parseErr != nil {
		return nil, parseErr
	}
	if runErr != nil {
		return nil, fmt.Errorf("detect silence: %w", runErr)
	}
	return silence, nil
}

func (t MediaTools) EncodeMP3(ctx context.Context, source, destination string, interval audio.Interval, bitrateKbps int) error {
	if !filepath.IsAbs(source) || !filepath.IsAbs(destination) || interval.Start < 0 ||
		interval.End <= interval.Start || bitrateKbps < 8 || bitrateKbps > 320 {
		return fmt.Errorf("invalid MP3 encoding settings")
	}
	cmd := exec.CommandContext(ctx, t.FFmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
		"-n", "-xerror", "-protocol_whitelist", "file", "-ss", secondsArg(interval.Start), "-i", source,
		"-t", secondsArg(interval.End-interval.Start), "-map", "0:a:0", "-map_metadata", "-1",
		"-c:a", "libmp3lame", "-b:a", strconv.Itoa(bitrateKbps)+"k", "-f", "mp3", destination)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("encode MP3: %w", err)
	}
	return nil
}

// EncodeRangesMP3 decodes source once from shortly before the first range and
// joins the ranges, in order and without gaps, into one mono MP3. The preroll
// keeps the decoder's start-up out of the first range (see seekPreroll).
func (t MediaTools) EncodeRangesMP3(ctx context.Context, source, destination string, ranges []audio.Interval, bitrateKbps int, speed audio.PlaybackSpeed) error {
	if !filepath.IsAbs(source) || !filepath.IsAbs(destination) || len(ranges) == 0 || !speed.Valid() || bitrateKbps < 8 || bitrateKbps > 320 {
		return fmt.Errorf("invalid MP3 encoding settings")
	}
	cursor := time.Duration(0)
	var length time.Duration
	for _, interval := range ranges {
		if interval.Start < cursor || interval.End <= interval.Start {
			return fmt.Errorf("invalid MP3 encoding ranges")
		}
		length += interval.End - interval.Start
		cursor = interval.End
	}
	from := max(ranges[0].Start-seekPreroll*time.Millisecond, 0)
	var filter strings.Builder
	for i, interval := range ranges {
		fmt.Fprintf(&filter, "[0:a:0]atrim=start=%s:end=%s,asetpts=PTS-STARTPTS", secondsArg(interval.Start-from), secondsArg(interval.End-from))
		// A short fade at each end keeps the joins from clicking (see fadeSamples).
		if length := interval.End - interval.Start; length > 2*rangeFade {
			fmt.Fprintf(&filter, ",afade=t=in:d=%s,afade=t=out:st=%s:d=%s", secondsArg(rangeFade), secondsArg(length-rangeFade), secondsArg(rangeFade))
		}
		fmt.Fprintf(&filter, "[a%d];", i)
	}
	for i := range ranges {
		fmt.Fprintf(&filter, "[a%d]", i)
	}
	fmt.Fprintf(&filter, "concat=n=%d:v=0:a=1", len(ranges))
	if speed.Value() != 1 {
		fmt.Fprintf(&filter, ",%s", tempoFilter(speed, length.Milliseconds()))
	}
	filter.WriteString("[out]")
	cmd := exec.CommandContext(ctx, t.FFmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
		"-n", "-xerror", "-protocol_whitelist", "file", "-ss", secondsArg(from), "-t", secondsArg(cursor-from), "-i", source,
		"-filter_complex", filter.String(), "-map", "[out]", "-map_metadata", "-1", "-ac", "1",
		"-c:a", "libmp3lame", "-b:a", strconv.Itoa(bitrateKbps)+"k", "-f", "mp3", destination)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("encode MP3 ranges: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

const rangeFade = 3 * time.Millisecond

func secondsArg(duration time.Duration) string {
	return strconv.FormatFloat(duration.Seconds(), 'f', 6, 64)
}

// CopyMP3 creates a temporary inference window without re-encoding the Drive asset.
func (t MediaTools) CopyMP3(ctx context.Context, source, destination string, interval audio.Interval) error {
	if !filepath.IsAbs(source) || !filepath.IsAbs(destination) || interval.Start < 0 || interval.End <= interval.Start {
		return fmt.Errorf("invalid MP3 chunk")
	}
	return exec.CommandContext(ctx, t.FFmpeg, "-nostdin", "-loglevel", "error", "-n",
		"-protocol_whitelist", "file", "-ss", secondsArg(interval.Start), "-i", source,
		"-t", secondsArg(interval.End-interval.Start), "-map", "0:a:0", "-map_metadata", "-1",
		"-c:a", "copy", "-f", "mp3", destination).Run()
}
