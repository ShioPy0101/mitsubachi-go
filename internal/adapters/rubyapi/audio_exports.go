package rubyapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

type AudioExport struct {
	SourcePath       string     `json:"source_path"`
	Ranges           [][2]int64 `json:"ranges"`
	SelectedCount    int        `json:"selected_count"`
	SourceDurationMS int64      `json:"source_duration_ms"`
	Filename         string     `json:"filename"`
	JobID            int64      `json:"job_id"`
	// GainDB is the automatic playback volume of the whole recording (0-30 dB, 0 = unchanged).
	GainDB float64 `json:"gain_db"`
	// ChannelOutput and ChannelUse are ffmpeg.ExportChannels. An older Ruby
	// sends neither, which leaves the channels as they are.
	ChannelOutput string `json:"channel_output"`
	ChannelUse    string `json:"channel_use"`
}

func (c *Client) ClaimAudioExport(ctx context.Context, token string) (AudioExport, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/internal/ai/v1/audio_exports/"+token+"/claim", nil)
	if err != nil {
		return AudioExport{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return AudioExport{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return AudioExport{}, fmt.Errorf("export claim status %d", resp.StatusCode)
	}
	var reply struct {
		Data AudioExport `json:"data"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 512<<10)).Decode(&reply)
	return reply.Data, err
}
