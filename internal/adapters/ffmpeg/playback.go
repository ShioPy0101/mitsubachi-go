package ffmpeg

import (
	"fmt"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// atempo preserves pitch. Its overlap window can alter the final sample count
// slightly, so keep the output on the exact timeline used to restore times.
// Padding before the filter lets even very short inputs flush its window.
func tempoFilter(speed audio.PlaybackSpeed, originalMS int64) string {
	length := secondsArg(time.Duration(speed.SentMS(originalMS)) * time.Millisecond)
	return fmt.Sprintf("apad=pad_dur=0.1,atempo=%g,apad=whole_dur=%s,atrim=duration=%s", speed.Value(), length, length)
}
