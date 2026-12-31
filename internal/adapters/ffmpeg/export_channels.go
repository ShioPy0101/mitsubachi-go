package ffmpeg

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

// ExportChannels is how the channels of an export are made of the source's.
// The person who downloads chooses: a silent channel is not looked for.
type ExportChannels struct {
	// Output is "source" (the channels as they are, also when empty), "mono" or "stereo".
	Output string
	// Use is the channel an Output of mono or stereo is made of: "both" (also
	// when empty), "left" or "right".
	Use string
}

// Valid refuses what cannot be told apart from a mistake: one side alone has
// no meaning while the channels are kept.
func (c ExportChannels) Valid() bool {
	switch c.Output {
	case "", "source":
		return c.Use == "" || c.Use == "both"
	case "mono", "stereo":
		return c.Use == "" || c.Use == "both" || c.Use == "left" || c.Use == "right"
	default:
		return false
	}
}

// Metadata describes the exported audio, which decides its format.
func (c ExportChannels) Metadata(source audio.Metadata) audio.Metadata {
	switch c.Output {
	case "mono":
		source.Channels, source.ChannelLayout = 1, "mono"
	case "stereo":
		source.Channels, source.ChannelLayout = 2, "stereo"
	}
	return source
}

// filter is empty when the source already has the channels wanted.
func (c ExportChannels) filter(source audio.Metadata) string {
	if c.Output != "mono" && c.Output != "stereo" {
		return ""
	}
	if source.Channels == 1 {
		// A mono source has no sides: whichever is chosen is its one channel.
		if c.Output == "mono" {
			return ""
		}
		return "pan=stereo|c0=c0|c1=c0"
	}
	if c.Use == "left" || c.Use == "right" {
		side := "c0"
		if c.Use == "right" {
			side = "c1"
		}
		if c.Output == "mono" {
			return "pan=mono|c0=" + side
		}
		return fmt.Sprintf("pan=stereo|c0=%s|c1=%s", side, side)
	}
	if c.Output == "stereo" {
		if source.Channels == 2 {
			return ""
		}
		// FFmpeg only keeps the mix of several channels within full scale while it
		// works on integers. A gain after it makes it work on floats, where the
		// same mix comes out up to 7.7 dB louder (5.1) than the channels the gain
		// was measured on. rematrix_maxval holds the limit for either.
		return "aresample=rematrix_maxval=1,aformat=channel_layouts=stereo"
	}
	// The average of every channel, as the waveform and the automatic volume
	// of the playback screen measure it. A sum would clip.
	share := strconv.FormatFloat(1/float64(source.Channels), 'f', 9, 64)
	parts := make([]string, source.Channels)
	for i := range parts {
		parts[i] = fmt.Sprintf("%s*c%d", share, i)
	}
	return "pan=mono|c0=" + strings.Join(parts, "+")
}
