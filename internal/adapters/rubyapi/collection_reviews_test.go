package rubyapi

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/collectionreview"
)

func TestCollectionInputMarksOnlyAnUnreachableApplicationAsTemporary(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reply     func() (*http.Response, error)
		temporary bool
	}{
		{"connection refused", func() (*http.Response, error) { return nil, errors.New("dial unix: connection refused") }, true},
		{"server error", func() (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(""))}, nil
		}, true},
		{"lease lost", func() (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(""))}, nil
		}, false},
		{"not found", func() (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &Client{http: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return tc.reply() })}}
			_, err := client.CollectionInput(t.Context(), collectionreview.Job{ID: 3, Token: "lease"})
			if err == nil || errors.Is(err, collectionreview.ErrSourceUnavailable) != tc.temporary {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
