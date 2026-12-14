package rubyapi

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"time"
)

type Client struct {
	http *http.Client
}

// New opens only the Ruby service socket; the client cannot follow redirects
// or leak requests to a remote HTTP proxy.
func New(socket string) (*Client, error) {
	if !filepath.IsAbs(socket) {
		return nil, errors.New("Ruby service socket must be an absolute path")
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
