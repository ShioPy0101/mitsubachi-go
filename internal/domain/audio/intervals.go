package audio

import (
	"fmt"
	"time"
)

type Interval struct {
	Start time.Duration
	End   time.Duration
}

type Metadata struct {
	Codec         string
	SampleRate    int
	Channels      int
	ChannelLayout string
	Duration      time.Duration
}

// SpeechIntervals takes ordered silence intervals and returns speech windows
// on the original audio timeline.
func SpeechIntervals(duration time.Duration, silence []Interval, padding, minimumSpeech time.Duration) ([]Interval, error) {
	if duration <= 0 || padding < 0 || minimumSpeech < 0 {
		return nil, fmt.Errorf("invalid audio duration or interval settings")
	}

	var speech []Interval
	var cursor time.Duration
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

	for _, interval := range silence {
		if interval.Start < cursor || interval.End < interval.Start || interval.End > duration {
			return nil, fmt.Errorf("invalid silence interval: %v", interval)
		}
		appendSpeech(interval.Start)
		cursor = interval.End
	}
	appendSpeech(duration)
	return speech, nil
}
