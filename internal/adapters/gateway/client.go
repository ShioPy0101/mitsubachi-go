package gateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

var requestIDPattern = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)

type Client struct {
	origin *url.URL
	token  string
	http   *http.Client
}

func New(rawOrigin, token, certificate, key string) (*Client, error) {
	origin, err := url.Parse(rawOrigin)
	if err != nil || origin.Hostname() == "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" ||
		(origin.Path != "" && origin.Path != "/") {
		return nil, errors.New("invalid AI Gateway origin")
	}
	transport := &http.Transport{}
	switch {
	case origin.Scheme == "http" && origin.Host == "127.0.0.1:8787":
		// The DevKit Gateway listens on loopback and uses its own development token.
	case origin.Scheme == "https" && token == "":
		pair, err := tls.LoadX509KeyPair(certificate, key)
		if err != nil {
			return nil, errors.New("could not load AI Gateway mTLS certificate and key")
		}
		transport.TLSClientConfig = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	default:
		return nil, errors.New("AI Gateway requires mTLS or the DevKit loopback origin")
	}
	return &Client{
		origin: origin, token: token,
		http: &http.Client{Transport: transport, Timeout: 190 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func (c *Client) Transcribe(ctx context.Context, data []byte) (audioanalysis.Transcript, error) {
	var wire struct {
		audioanalysis.Transcript
		DurationMS int64  `json:"duration_ms"`
		ID         string `json:"request_id"`
	}
	err := c.request(ctx, "/v1/transcriptions", "audio/mpeg", data, &wire)
	wire.AudioMS = wire.DurationMS
	if requestIDPattern.MatchString(wire.ID) {
		wire.RequestID = wire.ID
	}
	return wire.Transcript, err
}

func (c *Client) Summarize(ctx context.Context, transcript string, segments []audioanalysis.SpeechSegment) (audioanalysis.Summary, error) {
	var result struct {
		audioanalysis.Summary
		ID string `json:"request_id"`
	}
	body, err := json.Marshal(struct {
		Transcription string                        `json:"transcription"`
		Segments      []audioanalysis.SpeechSegment `json:"segments,omitempty"`
	}{Transcription: transcript, Segments: segments})
	if err != nil {
		return result.Summary, err
	}
	err = c.request(ctx, "/v1/summaries", "application/json", body, &result)
	if requestIDPattern.MatchString(result.ID) {
		result.RequestID = result.ID
	}
	return result.Summary, err
}

func (c *Client) request(ctx context.Context, path, mediaType string, body []byte, result any) error {
	url := *c.origin
	url.Path = path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mediaType)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("AI Gateway returned HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(result)
}
