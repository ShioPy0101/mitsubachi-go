package ffmpeg

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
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
	minimumSilence time.Duration, gainDB float64) ([]audio.Interval, error) {
	if !filepath.IsAbs(path) || duration <= 0 || noiseDB < -120 || noiseDB > 0 || math.IsNaN(noiseDB) || minimumSilence <= 0 ||
		!audio.ValidGain(gainDB) {
		return nil, fmt.Errorf("invalid silence detection settings")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The threshold is on the normalized audio.
	filter := gainFilter(gainDB) + fmt.Sprintf("silencedetect=n=%gdB:d=%s", noiseDB, secondsArg(minimumSilence))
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

func (t MediaTools) EncodeMP3(ctx context.Context, source, destination string, interval audio.Interval, bitrateKbps int, gainDB float64) error {
	if !filepath.IsAbs(source) || !filepath.IsAbs(destination) || interval.Start < 0 ||
		interval.End <= interval.Start || bitrateKbps < 8 || bitrateKbps > 320 || !audio.ValidGain(gainDB) {
		return fmt.Errorf("invalid MP3 encoding settings")
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error",
		"-n", "-xerror", "-protocol_whitelist", "file", "-ss", secondsArg(interval.Start), "-i", source,
		"-t", secondsArg(interval.End - interval.Start), "-map", "0:a:0", "-map_metadata", "-1"}
	if gainDB != 0 {
		// The gain is applied in floating point and the encoder takes it as
		// it is, so the few samples allowed over the ceiling are not clipped
		// here. The material keeps its rate and channels.
		args = append(args, "-af", "aformat=sample_fmts=fltp,"+strings.TrimSuffix(gainFilter(gainDB), ","))
	}
	args = append(args, "-c:a", "libmp3lame", "-b:a", strconv.Itoa(bitrateKbps)+"k", "-f", "mp3", destination)
	cmd := exec.CommandContext(ctx, t.FFmpeg, args...)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("encode MP3: %w", err)
	}
	return nil
}

// EncodeRangesMP3 uses the same sample-aligned 16 kHz PCM composition as
// Gemini. Whisper sends only one material at a time, so there is one tempo
// conversion. Return the actual decoded duration for timestamp restoration.
// gainDB is the recording's normalization gain when source is the recording
// itself (a material file already has it).
func (t MediaTools) EncodeRangesMP3(ctx context.Context, source, destination string, ranges []audio.Interval, bitrateKbps int, speed audio.PlaybackSpeed, gainDB float64) (int64, error) {
	if !filepath.IsAbs(source) || !filepath.IsAbs(destination) || len(ranges) == 0 || !speed.Valid() || bitrateKbps < 8 || bitrateKbps > 320 ||
		!audio.ValidGain(gainDB) {
		return 0, fmt.Errorf("invalid MP3 encoding settings")
	}
	var cursor time.Duration
	var length int64
	parts := make([]transcriptionbatch.Part, 0, len(ranges))
	for _, interval := range ranges {
		if interval.Start < cursor || interval.End <= interval.Start || interval.End.Milliseconds() <= interval.Start.Milliseconds() {
			return 0, fmt.Errorf("invalid MP3 encoding ranges")
		}
		start, end := interval.Start.Milliseconds(), interval.End.Milliseconds()
		parts = append(parts, transcriptionbatch.Part{SourcePath: source, StartMS: length,
			EndMS: length + end - start, SourceStartMS: start, SourceEndMS: end, GainDB: gainDB})
		length += end - start
		cursor = interval.End
	}
	dir, err := os.MkdirTemp("", "mitsubachi-recognition-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "source.pcm")
	pcm, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return 0, err
	}
	defer pcm.Close()
	if err := t.appendBatchRun(ctx, pcm, parts, make([]transcriptionbatch.Activity, len(parts))); err != nil {
		return 0, err
	}
	sentMS := length
	if speed.Value() != 1 {
		if _, err := pcm.Seek(0, 0); err != nil {
			return 0, err
		}
		path = filepath.Join(dir, "tempo.pcm")
		scaled, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return 0, err
		}
		sentMS, err = t.stretchPCM(ctx, pcm, scaled, length, speed)
		closeErr := scaled.Close()
		if err != nil {
			return 0, err
		}
		if closeErr != nil {
			return 0, closeErr
		}
	}
	cmd := exec.CommandContext(ctx, t.FFmpeg, "-nostdin", "-v", "error", "-n", "-xerror",
		"-f", "s16le", "-ar", "16000", "-ac", "1", "-i", path, "-map_metadata", "-1",
		"-c:a", "libmp3lame", "-b:a", strconv.Itoa(bitrateKbps)+"k", "-write_xing", "1", "-f", "mp3", destination)
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("encode MP3 ranges: %w", err)
	}
	return sentMS, nil
}

// gainFilter is the filter, followed by a comma, that applies a recording's
// normalization gain; empty when there is none. One gain for the whole
// recording changes no sample's time.
func gainFilter(gainDB float64) string {
	if gainDB == 0 {
		return ""
	}
	return "volume=" + strconv.FormatFloat(gainDB, 'f', 1, 64) + "dB,"
}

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
