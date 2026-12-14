package rubyapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

func Test認証拒否の利用枠判定とステータスをRubyに送る(t *testing.T) {
	for _, dispatched := range []bool{false, true} {
		client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/internal/ai/v1/analyses/12/fail" || req.Header.Get("X-AI-Lease") != "lease" ||
				req.Header.Get("Authorization") != "" {
				t.Fatal("unexpected failure request")
			}
			var body struct {
				Dispatched *bool                 `json:"dispatched"`
				Failure    audioanalysis.Failure `json:"failure"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.Dispatched == nil || *body.Dispatched != dispatched || body.Failure.Source != "gateway" ||
				body.Failure.Code != "gateway_authentication_failed" || body.Failure.GatewayStatus != 401 {
				t.Fatalf("unexpected failure payload: %+v", body)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})}}
		err := client.FailAnalysis(t.Context(), audioanalysis.Job{ID: 12, Token: "lease"}, dispatched,
			audioanalysis.Failure{Source: "gateway", Code: "gateway_authentication_failed", GatewayStatus: 401})
		if err != nil {
			t.Fatal(err)
		}
	}
}
