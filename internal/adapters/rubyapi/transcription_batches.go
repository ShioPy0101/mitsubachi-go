package rubyapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strconv"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
)

const transcriptionBatches = "http://ruby/internal/ai/v1/transcription_batches/"

// ClaimDispatch leases the next batch together with the ready batches of the
// same organization member that fit in one provider request.
func (c *Client) ClaimDispatch(ctx context.Context) (*transcriptionbatch.Dispatch, error) {
	response, err := c.postJob(ctx, transcriptionBatches+"claim_group", "", nil, "", 0)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var body struct {
		Data *transcriptionbatch.Dispatch `json:"data"`
	}
	err = json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(&body)
	return body.Data, err
}

func (c *Client) PermitBatch(ctx context.Context, job transcriptionbatch.Job) error {
	return c.batchAction(ctx, job, "permit", nil)
}

func (c *Client) CompleteBatch(ctx context.Context, job transcriptionbatch.Job, result transcriptionbatch.Result) error {
	return c.batchAction(ctx, job, "complete", result)
}

func (c *Client) FailBatch(ctx context.Context, job transcriptionbatch.Job, failure transcriptionbatch.Failure) error {
	return c.batchAction(ctx, job, "fail", failure)
}

func (c *Client) batchAction(ctx context.Context, job transcriptionbatch.Job, action string, payload any) error {
	var body io.Reader
	var length int64
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body, length = bytes.NewReader(data), int64(len(data))
	}
	endpoint := transcriptionBatches + strconv.FormatInt(job.ID, 10) + "/" + action
	response, err := c.postJob(ctx, endpoint, job.Token, body, "application/json", length)
	if err != nil {
		return err
	}
	return response.Body.Close()
}
