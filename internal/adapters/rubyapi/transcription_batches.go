package rubyapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
)

const (
	transcriptionBatches     = "http://ruby/internal/ai/v1/transcription_batches/"
	transcriptionSubmissions = "http://ruby/internal/ai/v1/transcription_submissions/"
)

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

// ClaimSubmission asks for a batch submission that is ready to be planned.
// A Ruby without batch submissions has none.
func (c *Client) ClaimSubmission(ctx context.Context) (*transcriptionbatch.Submission, error) {
	var submission *transcriptionbatch.Submission
	err := c.post(ctx, transcriptionSubmissions+"claim", struct{}{}, &submission, 64<<20)
	return submission, ignoreNotFound(err)
}

// SaveSubmissionPlan stores the requests planned for a submission. Ruby
// refuses a plan whose batches changed since they were read.
func (c *Client) SaveSubmissionPlan(ctx context.Context, id int64, plan transcriptionbatch.SubmissionPlan) error {
	return c.post(ctx, transcriptionSubmissions+strconv.FormatInt(id, 10)+"/plan", plan, nil, 4<<10)
}

// LeaseRequests leases the batches of up to limit planned requests.
func (c *Client) LeaseRequests(ctx context.Context, limit int) ([]transcriptionbatch.Job, error) {
	var jobs []transcriptionbatch.Job
	return jobs, ignoreNotFound(c.bulk(ctx, "lease_groups", map[string]int{"limit": limit}, &jobs, 64<<20))
}

// ignoreNotFound lets the worker run with a Ruby that does not have the
// route yet: it then has no batch submissions either.
func ignoreNotFound(err error) error {
	var failure jobHTTPError
	if errors.As(err, &failure) && failure.status == http.StatusNotFound {
		return nil
	}
	return err
}

func (c *Client) bulk(ctx context.Context, action string, payload, into any, limit int64) error {
	return c.post(ctx, transcriptionBatches+action, payload, into, limit)
}

func (c *Client) post(ctx context.Context, url string, payload, into any, limit int64) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	response, err := c.postJob(ctx, url, "", bytes.NewReader(data), "application/json", int64(len(data)))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body := struct {
		Data any `json:"data"`
	}{Data: into}
	return json.NewDecoder(io.LimitReader(response.Body, limit)).Decode(&body)
}
