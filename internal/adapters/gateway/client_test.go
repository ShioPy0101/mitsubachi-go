package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

func TestDevelopmentQuotaDetailsReachAnalysisWorker(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Devkit-Request-Limit") != "20" {
			t.Errorf("expected a signed limit without sending the shared token")
		}
		stamp := r.Header.Get("X-Devkit-Timestamp")
		mac := hmac.New(sha256.New, []byte("test-secret"))
		mac.Write([]byte(strings.Join([]string{"POST", "/v1/transcriptions", stamp, "20"}, "\n")))
		if stamp == "" || r.Header.Get("X-Devkit-Signature") != hex.EncodeToString(mac.Sum(nil)) {
			t.Errorf("invalid signature for configured limit")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"development_limit","request_id":"bc27630b-f0bd-4d81-9294-7840180fb6e6","limit_maximum":20,"limit_used":20}`))
	}))
	defer server.Close()
	origin, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := Client{origin: origin, http: server.Client(), token: "test-secret", DevkitRequestLimit: func(context.Context) (int, error) { return 20, nil }}
	var denial *audioanalysis.GatewayError
	_, err = client.Transcribe(t.Context(), []byte("test"))
	if !errors.As(err, &denial) {
		t.Fatalf("expected Gateway rejection, got %v", err)
	}
	failure := denial.Failure
	if failure.Source != "gateway" || failure.Code != "development_limit" || failure.GatewayStatus != 429 ||
		failure.LimitMaximum == nil || *failure.LimitMaximum != 20 || failure.LimitUsed == nil || *failure.LimitUsed != 20 ||
		failure.LimitScope != "system" || failure.LimitPeriod != "process" || failure.LimitRequested != 1 {
		t.Fatalf("quota details were lost: %+v", failure)
	}
}
