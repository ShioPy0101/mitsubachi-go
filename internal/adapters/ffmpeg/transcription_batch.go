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
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

const pcmSamplesPerMS = 16
const pcmBytesPerMS = pcmSamplesPerMS * 2

func (t MediaTools) RenderTranscriptionBatch(ctx context.Context, parts []transcriptionbatch.Part, speed audio.PlaybackSpeed) (transcriptionbatch.RenderedBatch, error) {
	if !speed.Valid() {
		return transcriptionbatch.RenderedBatch{}, errors.New("invalid recognition playback speed")
	}
	dir, err := os.MkdirTemp("", "mitsubachi-batch-transcription-")
	if err != nil {
		return transcriptionbatch.RenderedBatch{}, err
	}
	defer os.RemoveAll(dir)
	pcmPath := filepath.Join(dir, "batch.pcm")
	pcm, err := os.OpenFile(pcmPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return transcriptionbatch.RenderedBatch{}, err
	}
	defer pcm.Close()

	var end int64
	activity := make([]transcriptionbatch.Activity, len(parts))
	for first := 0; first < len(parts); {
		if gap := parts[first].StartMS - end; gap > 0 {
			if gap > 1000 {
				return transcriptionbatch.RenderedBatch{}, errors.New("invalid batch audio padding")
			}
			if _, err := pcm.Write(make([]byte, gap*pcmBytesPerMS)); err != nil {
				return transcriptionbatch.RenderedBatch{}, err
			}
		}
		// The ranges of one file sent back to back are read in one decode.
		last := first + 1
		for last < len(parts) && parts[last].SourcePath == parts[first].SourcePath &&
			parts[last].StartMS == parts[last-1].EndMS && parts[last].SourceStartMS >= parts[last-1].SourceEndMS {
			last++
		}
		run := parts[first:last]
		// A source kept as it is (naming only) may be any audio format Ruby
		// accepts; a material file is MP3.
		info, err := t.Probe(ctx, run[0].SourcePath)
		if err != nil || run[len(run)-1].SourceEndMS > info.Duration.Milliseconds()+500 {
			return transcriptionbatch.RenderedBatch{}, errors.New("batch source differs from registered audio")
		}
		if err := t.appendBatchRun(ctx, pcm, run, activity[first:last]); err != nil {
			return transcriptionbatch.RenderedBatch{}, err
		}
		end = run[len(run)-1].EndMS
		first = last
	}
	if err := pcm.Close(); err != nil {
		return transcriptionbatch.RenderedBatch{}, err
	}
	sent := append([]transcriptionbatch.Part(nil), parts...)
	if speed.Value() != 1 {
		scaledPath := filepath.Join(dir, "tempo.pcm")
		sent, err = t.stretchBatch(ctx, pcmPath, scaledPath, parts, speed)
		if err != nil {
			return transcriptionbatch.RenderedBatch{}, err
		}
		pcmPath = scaledPath
	}
	encoded := filepath.Join(dir, "batch.mp3")
	args := []string{"-nostdin", "-v", "error", "-n", "-xerror", "-f", "s16le", "-ar", "16000", "-ac", "1", "-i", pcmPath,
		"-map_metadata", "-1", "-c:a", "libmp3lame", "-b:a", "32k", "-write_xing", "1", "-f", "mp3", encoded}
	cmd := exec.CommandContext(ctx, t.FFmpeg, args...)
	if err := cmd.Run(); err != nil {
		return transcriptionbatch.RenderedBatch{}, errors.New("could not encode batch audio")
	}
	file, err := os.Open(encoded)
	if err != nil {
		return transcriptionbatch.RenderedBatch{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, transcriptionbatch.MaximumAudioBytes+1))
	if err != nil || len(data) == 0 || len(data) > transcriptionbatch.MaximumAudioBytes {
		return transcriptionbatch.RenderedBatch{}, errors.New("encoded batch audio exceeds its byte limit")
	}
	return transcriptionbatch.RenderedBatch{Audio: data, Parts: sent, Activity: activity}, nil
}

// stretchBatch changes the speed of each stream (parts back to back: one
// recording's ranges) on its own and writes the padding between recordings
// unchanged as zeros. A recording's ranges are stretched together, whatever
// materials they fall in, so the joins between them sound as they were sent.
func (t MediaTools) stretchBatch(ctx context.Context, path, destination string, parts []transcriptionbatch.Part, speed audio.PlaybackSpeed) ([]transcriptionbatch.Part, error) {
	input, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	defer output.Close()

	sent := append([]transcriptionbatch.Part(nil), parts...)
	var originalEnd, sentEnd int64
	for first := 0; first < len(parts); {
		start := parts[first].StartMS
		gap := start - originalEnd
		if gap > 0 {
			if _, err := output.Write(make([]byte, gap*pcmBytesPerMS)); err != nil {
				return nil, err
			}
			sentEnd += gap
		}
		last := first + 1
		for last < len(parts) && parts[last].Batch == parts[first].Batch &&
			parts[last].StartMS == parts[last-1].EndMS {
			last++
		}
		originalEnd = parts[last-1].EndMS
		length := originalEnd - start
		reader := io.NewSectionReader(input, start*pcmBytesPerMS, length*pcmBytesPerMS)
		actual, err := t.stretchPCM(ctx, reader, output, length, speed)
		if err != nil {
			return nil, err
		}
		for i := first; i < last; i++ {
			sent[i].StartMS = sentEnd + audio.ScaleMS(parts[i].StartMS-start, actual, length)
			sent[i].EndMS = sentEnd + audio.ScaleMS(parts[i].EndMS-start, actual, length)
		}
		sentEnd += actual
		first = last
	}
	return sent, output.Close()
}

// seekPreroll is decoded and dropped before a range that starts inside a
// file: MP3 frames depend on the ones before them, so the first tens of
// milliseconds decoded right after a seek come out attenuated.
const seekPreroll = 500

// appendBatchRun decodes, once, the stretch of one file from the first part's
// start to the last part's end, and writes only the parts' ranges: what lies
// between them is read past. Activity is measured per part. The stretch is
// the recognition audio: compressed (audio.RecognitionDynamics) as one
// stream from the pre-roll on, so the compressor has settled at the first
// part.
func (t MediaTools) appendBatchRun(ctx context.Context, pcm *os.File, run []transcriptionbatch.Part, activity []transcriptionbatch.Activity) error {
	from := max(run[0].SourceStartMS-seekPreroll, 0)
	duration := run[len(run)-1].SourceEndMS - from
	samples := strconv.FormatInt(duration*pcmSamplesPerMS, 10)
	decode, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(decode, t.FFmpeg, "-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "file",
		"-ss", secondsArg(time.Duration(from)*time.Millisecond), "-i", run[0].SourcePath, "-map", "0:a:0",
		"-af", fmt.Sprintf("aresample=16000,apad=whole_len=%s,atrim=end_sample=%s", samples, samples),
		"-ac", "1", "-f", "s16le", "pipe:1")
	decoded, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	stdout := newRecognitionReader(decoded, audio.FeatureSampleRate)
	cursor := from
	for i, part := range run {
		if skip := part.SourceStartMS - cursor; skip > 0 {
			if _, err = io.CopyN(io.Discard, stdout, skip*pcmBytesPerMS); err != nil {
				break
			}
		}
		if activity[i], err = copyPart(stdout, pcm, part.SourceEndMS-part.SourceStartMS); err != nil {
			break
		}
		cursor = part.SourceEndMS
	}
	if err != nil {
		cancel()
	}
	if waitErr := cmd.Wait(); err != nil || waitErr != nil {
		return errors.New("could not decode batch audio part")
	}
	return nil
}

// fadeSamples is the length of the linear fade at each end of a part: parts
// are cut from the source and joined back to back, and a cut in the middle of
// a waveform is a step that sounds like a click. 3 ms is far shorter than any
// speech sound, and the timing does not change.
const fadeSamples = 3 * pcmSamplesPerMS

// copyPart copies duration ms of PCM, fading its ends, and measures where it
// is audible (before the fade).
func copyPart(stdout io.Reader, pcm io.Writer, duration int64) (transcriptionbatch.Activity, error) {
	var activity transcriptionbatch.Activity
	var buffer [20 * pcmBytesPerMS]byte
	total := duration * pcmSamplesPerMS
	for at := int64(0); at < duration; at += 20 {
		windowMS := min(duration-at, 20)
		block := buffer[:windowMS*pcmBytesPerMS]
		if _, err := io.ReadFull(stdout, block); err != nil {
			return activity, err
		}
		var energy int64
		for sample := 0; sample < len(block); sample += 2 {
			value := int64(int16(binary.LittleEndian.Uint16(block[sample:])))
			energy += value * value
			index := at*pcmSamplesPerMS + int64(sample/2)
			if ramp := min(index, total-1-index); total > 2*fadeSamples && ramp < fadeSamples {
				binary.LittleEndian.PutUint16(block[sample:], uint16(int16(value*ramp/fadeSamples)))
			}
		}
		if _, err := pcm.Write(block); err != nil {
			return activity, err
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
	return activity, nil
}
