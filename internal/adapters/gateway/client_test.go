package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestBatchRetainsProviderDiagnosticsFromGateway(t *testing.T) {
	client, err := New("http://127.0.0.1:8787", "", "")
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return response(502, `{"error":"inference_failed","failure_source":"gemini","failure_code":"provider_error","provider_status":500,"provider_rpc_status":"INTERNAL"}`), nil
	})
	var denial *audioanalysis.GatewayError
	_, err = client.TranscribeBatch(t.Context(), nil, nil, nil)
	if !errors.As(err, &denial) || denial.Failure.GatewayStatus != 502 ||
		denial.Failure.ProviderStatus != 500 || denial.Failure.ProviderRPCStatus != "INTERNAL" {
		t.Fatalf("batch provider diagnostics were lost: %+v, err=%v", denial, err)
	}
}

func TestDevelopmentQuotaDetailsReachAnalysisWorker(t *testing.T) {
	client, err := New("http://127.0.0.1:8787", strings.Repeat("ab", 32), "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	client.DevkitRequestLimit = func(context.Context) (int, error) { return 20, nil }
	client.ProductionLimits = func(context.Context) (audioanalysis.GatewayLimits, error) {
		t.Fatal("DevKit must not read production limits")
		return audioanalysis.GatewayLimits{}, nil
	}
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Devkit-Request-Limit") != "20" {
			t.Errorf("expected a signed limit without sending the shared token")
		}
		stamp := r.Header.Get("X-Devkit-Timestamp")
		mac := hmac.New(sha256.New, []byte("test-secret"))
		mac.Write([]byte(strings.Join([]string{"POST", "/v1/transcriptions", stamp, "20"}, "\n")))
		if stamp == "" || r.Header.Get("X-Devkit-Signature") != hex.EncodeToString(mac.Sum(nil)) {
			t.Errorf("invalid signature for configured limit")
		}
		return response(429, `{"error":"development_limit","request_id":"bc27630b-f0bd-4d81-9294-7840180fb6e6","limit_maximum":20,"limit_used":20}`), nil
	})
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

func TestProductionBearerAndLimitsOnHTTPS(t *testing.T) {
	token := strings.Repeat("ab", 32)
	client, err := New("https://gateway.example", token, "devkit")
	if err != nil {
		t.Fatal(err)
	}
	transport := client.http.Transport.(*http.Transport)
	if transport.TLSClientConfig.InsecureSkipVerify || len(transport.TLSClientConfig.Certificates) != 0 {
		t.Fatal("expected default server certificate verification without a client certificate")
	}
	client.DevkitRequestLimit = func(context.Context) (int, error) {
		t.Fatal("production must not read DevKit limits")
		return 0, nil
	}
	daily := int64(2)
	client.ProductionLimits = func(context.Context) (audioanalysis.GatewayLimits, error) {
		return audioanalysis.GatewayLimits{DailyGeminiCallLimit: &daily}, nil
	}
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.Header.Get("Authorization") != "Bearer "+token ||
			req.Header.Get("X-Gateway-Limits") != `{"daily_gemini_call_limit":2}` ||
			req.Header.Get("X-Devkit-Signature") != "" || req.UserAgent() != "Mitsubachi-Audio-Worker/1.0" {
			t.Error("expected production Bearer and usage limits")
		}
		return response(200, `{"transcription":"test"}`), nil
	})
	got, err := client.Transcribe(t.Context(), []byte("test"))
	if err != nil || got.Transcription != "test" {
		t.Fatalf("unexpected production response: %+v %v", got, err)
	}
}

func TestProductionRejectsMissingTokenAndPlainHTTP(t *testing.T) {
	token := strings.Repeat("ab", 32)
	for _, input := range []struct{ origin, token string }{
		{"https://gateway.example", ""},
		{"https://gateway.example", "invalid-token"},
		{"http://gateway.example", token},
	} {
		client, err := New(input.origin, input.token, token)
		if client != nil || err == nil || (input.token != "" && strings.Contains(err.Error(), input.token)) {
			t.Fatal("expected a redacted configuration failure")
		}
	}

	client, err := New("http://127.0.0.1:8787", token, "")
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "" {
			t.Fatal("production credential was sent to DevKit Mock")
		}
		return response(200, `{}`), nil
	})
	if _, err := client.Transcribe(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestProductionAuthenticationFailuresAreRedactedAndDoNotRetry(t *testing.T) {
	token := strings.Repeat("ab", 32)
	for _, test := range []struct {
		status    int
		code      string
		confirmed bool
	}{
		{401, "authentication_required", true},
		{403, "source_ip_forbidden", true},
		{503, "gateway_auth_unavailable", true},
		{401, "unknown", false},
		{403, "authentication_required", false},
	} {
		status := test.status
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			client, err := New("https://gateway.example", token, "")
			if err != nil {
				t.Fatal(err)
			}
			requests := 0
			client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				requests++
				return response(status, `{"error":"`+test.code+`","failure_source":"gemini","failure_code":"`+token+`","retry_after_seconds":60}`), nil
			})
			_, err = client.Transcribe(t.Context(), []byte("test"))
			var denial *audioanalysis.GatewayError
			if !errors.As(err, &denial) || denial.Failure.Source != "gateway" ||
				denial.Failure.Code != "gateway_authentication_failed" ||
				denial.Failure.GatewayStatus != status || denial.Failure.RetryAfterSeconds != 0 ||
				denial.RejectedBeforeInference != test.confirmed ||
				strings.Contains(err.Error(), token) || requests != 1 {
				t.Fatal("expected one redacted Gateway authentication failure")
			}
		})
	}
}

func TestProductionNeverFollowsRedirects(t *testing.T) {
	client, err := New("https://gateway.example", strings.Repeat("ab", 32), "")
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Host != "gateway.example" {
			t.Fatal("authenticated request followed a redirect to another origin")
		}
		res := response(http.StatusTemporaryRedirect, "")
		res.Header.Set("Location", "https://gateway.example:8443/other")
		return res, nil
	})
	_, err = client.Transcribe(t.Context(), []byte("test"))
	var denial *audioanalysis.GatewayError
	if !errors.As(err, &denial) || denial.Failure.GatewayStatus != 307 || requests != 1 {
		t.Fatal("expected a single Gateway redirect response")
	}
}

func TestBatchResponseSeparatesAnEmptyTranscriptFromAStructuralError(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		words      int
		noSpeech   bool
		valid      bool
	}{
		{"empty words with no speech", `{"words":[],"no_speech":true,"request_id":"r"}`, 0, true, true},
		// The Gateway confirms speech by words; an empty array is a result.
		{"empty words from an older Gateway", `{"words":[]}`, 0, true, true},
		{"words", `{"words":[{"start_ms":0,"end_ms":10,"text":"a"}],"no_speech":false}`, 1, false, true},
		{"missing words", `{"no_speech":true}`, 0, false, false},
		{"null words", `{"words":null,"no_speech":true}`, 0, false, false},
		{"words is not an array", `{"words":{},"no_speech":false}`, 0, false, false},
		{"no speech with words", `{"words":[{"start_ms":0,"end_ms":10,"text":"a"}],"no_speech":true}`, 0, false, false},
		{"broken JSON", `{"words":[`, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := New("http://127.0.0.1:8787", "", "")
			if err != nil {
				t.Fatal(err)
			}
			client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return response(200, tc.body), nil
			})
			transcript, err := client.TranscribeBatch(t.Context(), nil, nil, nil)
			if !tc.valid {
				var rejection *audioanalysis.GatewayError
				if !errors.As(err, &rejection) || rejection.Failure.Code != "invalid_response" ||
					rejection.Failure.GatewayStatus != 200 {
					t.Fatalf("structural error was accepted or misclassified: %+v, err=%v", transcript, err)
				}
				return
			}
			if err != nil || len(transcript.Words) != tc.words || transcript.Words == nil || transcript.NoSpeech != tc.noSpeech {
				t.Fatalf("valid response was rejected or changed: %+v, err=%v", transcript, err)
			}
		})
	}
}
