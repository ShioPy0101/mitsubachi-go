package rubyapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"time"
)

type Client struct {
	http *http.Client
}

// New opens only the Rails service socket; the client cannot follow redirects
// or leak the request to a remote HTTP proxy.
func New(socket string) (*Client, error) {
	if !filepath.IsAbs(socket) {
		return nil, errors.New("feature flag socket must be an absolute path")
	}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	return &Client{http: &http.Client{
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		}},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

// Snapshot reads current effective flags from Ruby without caching them.
func (c *Client) Snapshot(ctx context.Context, organizationID int64) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	url := fmt.Sprintf("http://ruby/internal/ai/v1/organizations/%d/feature_flags", organizationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("evaluate organization features: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("evaluate organization features: HTTP %d", resp.StatusCode)
	}
	const maxResponse = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("read organization features: %w", err)
	}
	var result struct {
		Data map[string]bool `json:"data"`
	}
	if len(body) > maxResponse || json.Unmarshal(body, &result) != nil || result.Data == nil {
		return nil, errors.New("invalid organization feature response")
	}
	return result.Data, nil
}
