package rubyapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiojobs"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

const audioJobs = "http://ruby/internal/ai/v1/audio_jobs/"

func (c *Client) Claim(ctx context.Context) (*audiojobs.Job, error) {
	resp, err := c.postJob(ctx, audioJobs+"claim", "", nil, "", 0)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var reply struct {
		Data *struct {
			ID                int64                   `json:"id"`
			OrganizationID    int64                   `json:"organization_id"`
			SourcePath        string                  `json:"source_path"`
			Token             string                  `json:"lease_token"`
			BrowserVAD        *audio.BrowserVAD       `json:"browser_vad"`
			SplitOptions      *audiojobs.SplitOptions `json:"split_options"`
			PublishedSegments *int                    `json:"published_segments"`
			PublishedUntilMS  int64                   `json:"published_until_ms"`
		}
	}
	// The browser's speech detection of a long recording carries up to a
	// thousand intervals and one bit per 96 ms frame (about 40 KB for 6 hours).
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&reply); err != nil {
		return nil, fmt.Errorf("read job lease: %w", err)
	}
	data := reply.Data
	if data == nil {
		return nil, nil
	}
	job := audiojobs.Job{ID: data.ID, OrganizationID: data.OrganizationID, SourcePath: data.SourcePath,
		Token: data.Token, BrowserVAD: data.BrowserVAD, SplitOptions: data.SplitOptions}
	if data.PublishedSegments != nil {
		job.Published = &audiojobs.Published{Segments: *data.PublishedSegments, UntilMS: data.PublishedUntilMS}
	}
	return &job, nil
}

func (c *Client) Generating(ctx context.Context, job audiojobs.Job) error {
	resp, err := c.postJob(ctx, fmt.Sprintf("%s%d/generating", audioJobs, job.ID), job.Token, nil, "", 0)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

func (c *Client) Fail(ctx context.Context, job audiojobs.Job) error {
	resp, err := c.postJob(ctx, fmt.Sprintf("%s%d/fail", audioJobs, job.ID), job.Token, nil, "", 0)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

func (c *Client) Append(ctx context.Context, job audiojobs.Job, offset int, segments []audiosplit.Segment) error {
	return c.postSegments(ctx, fmt.Sprintf("%s%d/segments", audioJobs, job.ID), job, &offset, segments, false)
}

func (c *Client) Complete(ctx context.Context, job audiojobs.Job, offset *int, segments []audiosplit.Segment) error {
	return c.postSegments(ctx, fmt.Sprintf("%s%d/complete", audioJobs, job.ID), job, offset, segments, true)
}

// postSegments sends the segments of a split.
// The split's metrics go with the completion only.
func (c *Client) postSegments(ctx context.Context, url string, job audiojobs.Job, offset *int, segments []audiosplit.Segment, complete bool) error {
	var buffer bytes.Buffer
	form := multipart.NewWriter(&buffer)
	ranges := make([][2]int64, len(segments))
	// Each material's ranges for recognition, relative to its start.
	recognition := make([][][2]int64, len(segments))
	for i, segment := range segments {
		ranges[i] = [2]int64{segment.Interval.Start.Milliseconds(), segment.Interval.End.Milliseconds()}
		recognition[i] = make([][2]int64, len(segment.Recognition))
		for k, span := range segment.Recognition {
			recognition[i][k] = [2]int64{span.Start.Milliseconds(), span.End.Milliseconds()}
		}
	}
	raw, err := json.Marshal(ranges)
	if err != nil {
		return err
	}
	recognitionRaw, err := json.Marshal(recognition)
	if err != nil {
		return err
	}
	if offset != nil {
		if err := form.WriteField("offset", strconv.Itoa(*offset)); err != nil {
			return err
		}
	}
	if err := form.WriteField("intervals", string(raw)); err != nil {
		return err
	}
	if job.Metrics != nil && complete {
		metrics, err := json.Marshal(job.Metrics)
		if err != nil {
			return err
		}
		if err := form.WriteField("metrics", string(metrics)); err != nil {
			return err
		}
	}
	if err := form.WriteField("recognition", string(recognitionRaw)); err != nil {
		return err
	}
	if job.Deferred {
		if err := form.WriteField("deferred", "true"); err != nil {
			return err
		}
		cuts, err := json.Marshal(cutsOf(segments))
		if err != nil {
			return err
		}
		if err := form.WriteField("cuts", string(cuts)); err != nil {
			return err
		}
	}
	if complete && job.Batches != nil {
		batches, err := json.Marshal(job.Batches)
		if err != nil {
			return err
		}
		if err := form.WriteField("transcription_batches", string(batches)); err != nil {
			return err
		}
	}
	return c.postForm(ctx, url, job.Token, &buffer, form, segments)
}

// cutWire is what separates a candidate from the one before it.
type cutWire struct {
	MayContinue bool  `json:"may_continue"`
	SilenceMS   int64 `json:"silence_ms"`
}

// cutsOf lists the cut before each candidate; null for the recording's first.
func cutsOf(segments []audiosplit.Segment) []*cutWire {
	cuts := make([]*cutWire, len(segments))
	for i, segment := range segments {
		if segment.Cut != nil {
			cuts[i] = &cutWire{MayContinue: segment.Cut.MayContinue, SilenceMS: segment.Cut.Silence.Milliseconds()}
		}
	}
	return cuts
}

// postForm adds the staged files to the form and sends it, without reading
// the files into memory.
func (c *Client) postForm(ctx context.Context, url, token string, buffer *bytes.Buffer, form *multipart.Writer, segments []audiosplit.Segment) error {
	var readers []io.Reader
	var length int64
	flush := func() {
		length += int64(buffer.Len())
		readers = append(readers, bytes.NewReader(bytes.Clone(buffer.Bytes())))
		buffer.Reset()
	}
	for _, segment := range segments {
		// A segment that is a range of the source has no file to send.
		if segment.Path == "" {
			continue
		}
		if _, err := form.CreateFormFile("files[]", filepath.Base(segment.Path)); err != nil {
			return err
		}
		flush()
		file, err := os.Open(segment.Path)
		if err != nil {
			return err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return err
		}
		length += info.Size()
		readers = append(readers, file)
	}
	if err := form.Close(); err != nil {
		return err
	}
	flush()
	resp, err := c.postJob(ctx, url, token, io.MultiReader(readers...), form.FormDataContentType(), length)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

type jobHTTPError struct{ status int }

func (err jobHTTPError) QuotaExceeded() bool { return err.status == http.StatusTooManyRequests }

// Permanent reports a rejection that repeating the same request cannot change.
func (err jobHTTPError) Permanent() bool {
	return err.status == http.StatusNotFound || err.status == http.StatusConflict || err.status == http.StatusUnprocessableEntity
}

func (err jobHTTPError) Error() string { return fmt.Sprintf("audio job API: HTTP %d", err.status) }

func (c *Client) postJob(ctx context.Context, url, token string, body io.Reader, contentType string, length int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("X-AI-Lease", token)
	}
	if body != nil {
		req.Header.Set("Content-Type", contentType)
		req.ContentLength = length
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		// The organization's allocation is used up. With retry_at it recovers
		// then and the work waits; without it, it never will.
		var body struct {
			RetryAt time.Time `json:"retry_at"`
		}
		decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&body)
		resp.Body.Close()
		if decodeErr == nil && !body.RetryAt.IsZero() {
			return nil, &audioanalysis.AllocationWait{RetryAt: body.RetryAt}
		}
		return nil, jobHTTPError{status: resp.StatusCode}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, jobHTTPError{status: resp.StatusCode}
	}
	return resp, nil
}
