package ffmpeg

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// parseSilence translates 4.4 silencedetect stderr to intervals on the input timeline.
func parseSilence(log io.Reader, duration time.Duration) ([]audio.Interval, error) {
	var silence []audio.Interval
	var start, previousEnd time.Duration
	inSilence := false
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
		if err != nil || math.IsNaN(seconds) || seconds < -1 || seconds > duration.Seconds()+1 {
			return nil, fmt.Errorf("invalid timestamp in %s: %q", key, fields[0])
		}
		// Container and encoder padding can extend the reported end past the input.
		at := duration
		if seconds < duration.Seconds() {
			at = time.Duration(max(0, seconds) * float64(time.Second))
		}
		if key == "silence_start" {
			if inSilence || at < previousEnd {
				return nil, fmt.Errorf("unexpected silence_start")
			}
			start, inSilence = at, true
			continue
		}
		if !inSilence || at < start {
			return nil, fmt.Errorf("unexpected silence_end")
		}
		silence = append(silence, audio.Interval{Start: start, End: at})
		previousEnd, inSilence = at, false
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read silencedetect output: %w", err)
	}
	if inSilence {
		silence = append(silence, audio.Interval{Start: start, End: duration})
	}
	return silence, nil
}
