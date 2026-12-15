package ffmpeg

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
)

const pcmSamplesPerMS = 16
const pcmBytesPerMS = pcmSamplesPerMS * 2

func (t MediaTools) RenderTranscriptionBatch(ctx context.Context, parts []transcriptionbatch.Part) ([]byte, []transcriptionbatch.Activity, error) {
	dir, err := os.MkdirTemp("", "mitsubachi-batch-transcription-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(dir)
	pcmPath := filepath.Join(dir, "batch.pcm")
	pcm, err := os.OpenFile(pcmPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return nil, nil, err
	}
	defer pcm.Close()

	var end int64
	activity := make([]transcriptionbatch.Activity, len(parts))
	for i, part := range parts {
		if gap := part.StartMS - end; gap > 0 {
			if gap > 1000 {
				return nil, nil, errors.New("invalid batch audio padding")
			}
			if _, err := pcm.Write(make([]byte, gap*pcmBytesPerMS)); err != nil {
				return nil, nil, err
			}
		}
		info, err := t.Probe(ctx, part.SourcePath)
		if err != nil || info.Codec != "mp3" || part.SourceEndMS > info.Duration.Milliseconds()+500 {
			return nil, nil, errors.New("batch source differs from registered audio")
		}
		activity[i], err = t.appendBatchPart(ctx, pcm, part)
		if err != nil {
			return nil, nil, err
		}
		end = part.EndMS
	}
	if err := pcm.Close(); err != nil {
		return nil, nil, err
	}
	encoded := filepath.Join(dir, "batch.mp3")
	cmd := exec.CommandContext(ctx, t.FFmpeg, "-nostdin", "-v", "error", "-n", "-xerror",
		"-f", "s16le", "-ar", "16000", "-ac", "1", "-i", pcmPath,
		"-map_metadata", "-1", "-c:a", "libmp3lame", "-b:a", "32k", "-write_xing", "1", "-f", "mp3", encoded)
	if err := cmd.Run(); err != nil {
		return nil, nil, errors.New("could not encode batch audio")
	}
	file, err := os.Open(encoded)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, transcriptionbatch.MaximumAudioBytes+1))
	if err != nil || len(data) == 0 || len(data) > transcriptionbatch.MaximumAudioBytes {
		return nil, nil, errors.New("encoded batch audio exceeds its byte limit")
	}
	return data, activity, nil
}

func (t MediaTools) appendBatchPart(ctx context.Context, pcm *os.File, part transcriptionbatch.Part) (transcriptionbatch.Activity, error) {
	var activity transcriptionbatch.Activity
	duration := part.EndMS - part.StartMS
	samples := strconv.FormatInt(duration*pcmSamplesPerMS, 10)
	decode, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(decode, t.FFmpeg, "-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "file",
		"-ss", secondsArg(time.Duration(part.SourceStartMS)*time.Millisecond), "-i", part.SourcePath, "-map", "0:a:0",
		"-af", fmt.Sprintf("aresample=16000,apad=whole_len=%s,atrim=end_sample=%s", samples, samples),
		"-ac", "1", "-f", "s16le", "pipe:1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return activity, err
	}
	if err := cmd.Start(); err != nil {
		return activity, err
	}
	var buffer [20 * pcmBytesPerMS]byte
	for at := int64(0); at < duration; at += 20 {
		windowMS := min(duration-at, 20)
		block := buffer[:windowMS*pcmBytesPerMS]
		if _, err = io.ReadFull(stdout, block); err != nil {
			break
		}
		if _, err = pcm.Write(block); err != nil {
			break
		}
		var energy int64
		for sample := 0; sample < len(block); sample += 2 {
			value := int64(int16(binary.LittleEndian.Uint16(block[sample:])))
			energy += value * value
		}
		// A conservative low-level silence check. Any sustained or transient
		// energy above this floor requires a timestamped provider result.
		if energy > int64(len(block)/2)*130*130 {
			if !activity.Audible {
				activity.Audible, activity.FirstMS = true, at
			}
			activity.LastMS = at + windowMS
		}
	}
	if err != nil {
		cancel()
	}
	if waitErr := cmd.Wait(); err != nil || waitErr != nil {
		return activity, errors.New("could not decode batch audio part")
	}
	return activity, nil
}
