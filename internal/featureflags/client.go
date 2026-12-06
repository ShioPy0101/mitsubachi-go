package featureflags

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

const (
	AIMaterialManagement = "ai_material_management"
	AudioMaterialUpload  = "audio_material_upload"
	AudioAutoSplit       = "audio_auto_split"
	AudioTranscription   = "audio_transcription"
	AudioSearch          = "audio_search"
)

var ErrDisabled = errors.New("required organization feature is disabled")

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
		Timeout: 3 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

// Require fetches current flags from Ruby for each admission check. Call it
// at job start and again just before cloud dispatch. A failure denies execution.
func (c *Client) Require(ctx context.Context, organizationID int64, keys ...string) error {
	if organizationID <= 0 || len(keys) == 0 {
		return errors.New("organization and required feature keys must be specified")
	}
	url := fmt.Sprintf("http://ruby/internal/ai/v1/organizations/%d/feature_flags", organizationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("evaluate organization features: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("evaluate organization features: HTTP %d", resp.StatusCode)
	}
	const maxResponse = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return fmt.Errorf("read organization features: %w", err)
	}
	var result struct {
		Data map[string]bool `json:"data"`
	}
	if len(body) > maxResponse || json.Unmarshal(body, &result) != nil || result.Data == nil {
		return errors.New("invalid organization feature response")
	}
	for _, key := range keys {
		if !result.Data[key] {
			return fmt.Errorf("%w: %s", ErrDisabled, strings.TrimSpace(key))
		}
	}
	return nil
}
