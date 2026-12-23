package rubyapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
)

const transcriptionBatches = "http://ruby/internal/ai/v1/transcription_batches/"

// LeaseBatches leases up to lease.Limit ready batches in one call.
func (c *Client) LeaseBatches(ctx context.Context, lease transcriptionbatch.Lease) ([]transcriptionbatch.Job, error) {
	var jobs []transcriptionbatch.Job
	return jobs, c.bulk(ctx, "lease", lease, &jobs, 8<<20)
}

// PermitBatches asks Ruby, once for all batches, whether they may be sent.
func (c *Client) PermitBatches(ctx context.Context, jobs []transcriptionbatch.Job) ([]transcriptionbatch.Permit, error) {
	type lease struct {
		ID    int64  `json:"id"`
		Token string `json:"lease_token"`
	}
	leases := make([]lease, len(jobs))
	for i, job := range jobs {
		leases[i] = lease{job.ID, job.Token}
	}
	var answers []transcriptionbatch.Permit
	return answers, c.bulk(ctx, "permit", map[string]any{"batches": leases}, &answers, 1<<20)
}

// ReportBatches saves the outcomes of several batches in one call. Each
// outcome commits on its own; one whose lease is gone is skipped by Ruby.
func (c *Client) ReportBatches(ctx context.Context, reports []transcriptionbatch.Report) error {
	var answers []struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	if err := c.bulk(ctx, "report", map[string]any{"reports": reports}, &answers, 1<<20); err != nil {
		return err
	}
	for _, answer := range answers {
		if answer.Status == "invalid" {
			return errors.New("ruby rejected a transcription batch result")
		}
	}
	return nil
}

// RecordRequest saves a provider request and its HTTP 2xx answer before the
// answer is used, once for every batch it carried.
func (c *Client) RecordRequest(ctx context.Context, request transcriptionbatch.ProviderRequest) (int64, error) {
	var saved struct {
		ID int64 `json:"id"`
	}
	if err := c.bulk(ctx, "requests", request, &saved, 4<<10); err != nil {
		return 0, err
	}
	return saved.ID, nil
}

func (c *Client) bulk(ctx context.Context, action string, payload, into any, limit int64) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	response, err := c.postJob(ctx, transcriptionBatches+action, "", bytes.NewReader(data), "application/json", int64(len(data)))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body := struct {
		Data any `json:"data"`
	}{Data: into}
	return json.NewDecoder(io.LimitReader(response.Body, limit)).Decode(&body)
}
