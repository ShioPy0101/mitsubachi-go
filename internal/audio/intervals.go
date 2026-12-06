package audio

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

type Interval struct {
	Start time.Duration
	End   time.Duration
}

// SpeechIntervals takes the log from FFmpeg 4.4 silencedetect in its default
// all-channel mode. The returned intervals use the original audio timeline.
func SpeechIntervals(log io.Reader, duration, padding, minimumSpeech time.Duration) ([]Interval, error) {
	if duration <= 0 || padding < 0 || minimumSpeech < 0 {
		return nil, fmt.Errorf("invalid audio duration or interval settings")
	}

	var speech []Interval
	var cursor, silenceStart time.Duration
	inSilence := false
	appendSpeech := func(end time.Duration) {
		if end <= cursor || end-cursor < minimumSpeech {
			return
		}
		start := cursor - min(cursor, padding)
		end += min(duration-end, padding)
		if len(speech) > 0 && start <= speech[len(speech)-1].End {
			speech[len(speech)-1].End = end
			return
		}
		speech = append(speech, Interval{Start: start, End: end})
	}

	scanner := bufio.NewScanner(log)
	for scanner.Scan() {
		prefix, event, ok := strings.Cut(scanner.Text(), "] ")
		if !ok || !strings.HasPrefix(prefix, "[silencedetect @ ") {
			continue
		}
		key, value, ok := strings.Cut(event, ": ")
		if !ok || (key != "silence_start" && key != "silence_end") {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			return nil, fmt.Errorf("missing timestamp in %s", key)
		}
		seconds, err := strconv.ParseFloat(fields[0], 64)
		// Ignore encoder/container padding at the end of the original duration.
		if err != nil || seconds != seconds || seconds < -1 || seconds > duration.Seconds()+1 {
			return nil, fmt.Errorf("invalid timestamp in %s: %q", key, fields[0])
		}
		at := min(duration, max(0, time.Duration(seconds*float64(time.Second))))
		if key == "silence_start" {
			if inSilence || at < cursor {
				return nil, fmt.Errorf("unexpected silence_start")
			}
			inSilence = true
			silenceStart = at
			appendSpeech(at)
		} else {
			if !inSilence || at < silenceStart {
				return nil, fmt.Errorf("unexpected silence_end")
			}
			inSilence = false
			cursor = at
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read silencedetect output: %w", err)
	}
	if !inSilence {
		appendSpeech(duration)
	}
	return speech, nil
}
