package rubyapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/featureflags"
)

func TestRequireReadsFreshStateAndRejectsUnknownKeys(t *testing.T) {
	var response string
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/internal/ai/v1/organizations/17/feature_flags" {
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}}
	ctx := context.Background()
	response = `{"data":{"ai_material_management":true,"audio_transcription":true}}`
	if err := featureflags.Require(ctx, client, 17, featureflags.AIMaterialManagement, featureflags.AudioTranscription); err != nil {
		t.Fatal(err)
	}
	if err := featureflags.Require(ctx, client, 17, "unknown"); !errors.Is(err, featureflags.ErrDisabled) {
		t.Fatalf("unknown feature: %v", err)
	}
	response = `{"data":{"ai_material_management":true,"audio_transcription":false}}`
	if err := featureflags.Require(ctx, client, 17, featureflags.AIMaterialManagement, featureflags.AudioTranscription); !errors.Is(err, featureflags.ErrDisabled) {
		t.Fatalf("stopped transcription: %v", err)
	}
	response = `{"data":null}`
	if err := featureflags.Require(ctx, client, 17, featureflags.AudioTranscription); err == nil {
		t.Fatal("invalid response unexpectedly allowed the feature")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
