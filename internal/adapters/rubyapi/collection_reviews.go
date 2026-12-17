package rubyapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/collectionreview"
)

func (c *Client) CollectionInput(ctx context.Context, job collectionreview.Job) (collectionreview.Input, error) {
	var reply struct {
		Data collectionreview.Input `json:"data"`
	}
	path := fmt.Sprintf("http://ruby/internal/ai/v1/collections/%d/input", job.ID)
	response, err := c.postJob(ctx, path, job.Token, nil, "", 0)
	if err != nil {
		var responseError jobHTTPError
		if !errors.As(err, &responseError) || responseError.status >= http.StatusInternalServerError {
			err = fmt.Errorf("%w: %w", collectionreview.ErrSourceUnavailable, err)
		}
		return reply.Data, err
	}
	defer response.Body.Close()
	err = json.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(&reply)
	return reply.Data, err
}

func (c *Client) ApplyCollection(ctx context.Context, job collectionreview.Job) error {
	path := fmt.Sprintf("http://ruby/internal/ai/v1/collections/%d/apply", job.ID)
	response, err := c.postJob(ctx, path, job.Token, nil, "", 0)
	if err != nil {
		var responseError jobHTTPError
		if errors.As(err, &responseError) && responseError.status == http.StatusGone {
			return collectionreview.ErrSourceChanged
		}
		if errors.As(err, &responseError) && (responseError.status == http.StatusConflict || responseError.status == http.StatusUnprocessableEntity) {
			return collectionreview.ErrApplyRejected
		}
		return err
	}
	return response.Body.Close()
}
