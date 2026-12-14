package rubyapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

const analysisJobs = "http://ruby/internal/ai/v1/analyses/"

func (c *Client) ClaimAnalysis(ctx context.Context) (*audioanalysis.Job, error) {
	resp, err := c.postJob(ctx, analysisJobs+"claim", "", nil, "", 0)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var reply struct {
		Data *audioanalysis.Job `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&reply); err != nil {
		return nil, fmt.Errorf("decode analysis lease: %w", err)
	}
	return reply.Data, nil
}

func (c *Client) PermitAnalysis(ctx context.Context, job audioanalysis.Job) error {
	return c.updateAnalysis(ctx, job, "permit", nil)
}

func (c *Client) CompleteAnalysis(ctx context.Context, job audioanalysis.Job, result any) error {
	return c.updateAnalysis(ctx, job, "complete", result)
}

func (c *Client) FailAnalysis(ctx context.Context, job audioanalysis.Job, dispatched bool, failure audioanalysis.Failure) error {
	return c.updateAnalysis(ctx, job, "fail", struct {
		Dispatched bool                  `json:"dispatched"`
		Failure    audioanalysis.Failure `json:"failure"`
	}{Dispatched: dispatched, Failure: failure})
}

func (c *Client) updateAnalysis(ctx context.Context, job audioanalysis.Job, operation string, data any) error {
	var body io.Reader
	var length int64
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
		length = int64(len(raw))
	}
	path := fmt.Sprintf("%s%d/%s", analysisJobs, job.ID, operation)
	resp, err := c.postJob(ctx, path, job.Token, body, "application/json", length)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}
