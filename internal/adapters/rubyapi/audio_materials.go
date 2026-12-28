package rubyapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiojobs"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

const audioMaterials = "http://ruby/internal/ai/v1/audio_materials/"

func (c *Client) ClaimMaterials(ctx context.Context) (*audiojobs.MaterialJob, error) {
	resp, err := c.postJob(ctx, audioMaterials+"claim", "", nil, "", 0)
	var refused jobHTTPError
	if errors.As(err, &refused) && refused.status == http.StatusNotFound {
		// A Ruby from before candidates: it never asks to defer the files.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var reply struct {
		Data *struct {
			ID          int64      `json:"id"`
			SourcePath  string     `json:"source_path"`
			Token       string     `json:"lease_token"`
			BitrateKbps int        `json:"bitrate_kbps"`
			Intervals   [][2]int64 `json:"intervals"`
			Published   int        `json:"published_segments"`
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply); err != nil {
		return nil, fmt.Errorf("read material lease: %w", err)
	}
	data := reply.Data
	if data == nil {
		return nil, nil
	}
	job := audiojobs.MaterialJob{ID: data.ID, SourcePath: data.SourcePath, Token: data.Token, BitrateKbps: data.BitrateKbps,
		Published: data.Published, Intervals: make([]audio.Interval, len(data.Intervals))}
	for i, interval := range data.Intervals {
		job.Intervals[i] = audio.Interval{Start: time.Duration(interval[0]) * time.Millisecond, End: time.Duration(interval[1]) * time.Millisecond}
	}
	return &job, nil
}

func (c *Client) PublishMaterials(ctx context.Context, job audiojobs.MaterialJob, offset int, segments []audiosplit.Segment, last bool, encodeMS int64) error {
	var buffer bytes.Buffer
	form := multipart.NewWriter(&buffer)
	intervals := make([][2]int64, len(segments))
	for i, segment := range segments {
		intervals[i] = [2]int64{segment.Interval.Start.Milliseconds(), segment.Interval.End.Milliseconds()}
	}
	raw, err := json.Marshal(intervals)
	if err != nil {
		return err
	}
	fields := [][2]string{{"offset", strconv.Itoa(offset)}, {"intervals", string(raw)}}
	action := "segments"
	if last {
		action = "complete"
		fields = append(fields, [2]string{"metrics", fmt.Sprintf(`{"encode_ms":%d}`, encodeMS)})
	}
	for _, field := range fields {
		if err := form.WriteField(field[0], field[1]); err != nil {
			return err
		}
	}
	return c.postForm(ctx, fmt.Sprintf("%s%d/%s", audioMaterials, job.ID, action), job.Token, &buffer, form, segments)
}

func (c *Client) FailMaterials(ctx context.Context, job audiojobs.MaterialJob) error {
	resp, err := c.postJob(ctx, fmt.Sprintf("%s%d/fail", audioMaterials, job.ID), job.Token, nil, "", 0)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}
