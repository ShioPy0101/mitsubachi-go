package audioanalysis

import (
	"errors"
	"testing"
	"time"
)

func TestQuotaWaitsCarryTheReportedRecoveryTime(t *testing.T) {
	now := time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)
	pacificMidnight := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		failure Failure
		retryAt time.Time
		wait    bool
		want    time.Time
	}{
		{"Gateway ledger", Failure{Source: "gateway", Code: "quota_rpd", GatewayStatus: 429}, pacificMidnight, true, pacificMidnight},
		{"Gemini named quota", Failure{Source: "gemini", Code: "provider_quota_exhausted", GatewayStatus: 429, ProviderStatus: 429}, pacificMidnight, true, pacificMidnight},
		{"older Gateway without a time", Failure{Source: "gateway", Code: "gateway_monthly_cost", GatewayStatus: 429}, time.Time{}, true, now.Add(time.Minute)},
		{"a recovery time beyond a provider day is capped", Failure{Source: "gateway", Code: "quota_provider", GatewayStatus: 429}, now.Add(72 * time.Hour), true, now.Add(26 * time.Hour)},
		{"Gemini 429 without quota details", Failure{Source: "gemini", Code: "provider_limit", GatewayStatus: 429, ProviderStatus: 429}, pacificMidnight, false, time.Time{}},
		{"disabled quota", Failure{Source: "gemini", Code: "provider_quota_disabled", GatewayStatus: 422, ProviderStatus: 429}, time.Time{}, false, time.Time{}},
		{"not configured", Failure{Source: "gateway", Code: "quota_not_configured", GatewayStatus: 503}, time.Time{}, false, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &GatewayError{Failure: tc.failure, RetryAt: tc.retryAt}
			got, wait := QuotaWait(err, now)
			if wait != tc.wait || !got.Equal(tc.want) {
				t.Fatalf("QuotaWait = %v %t, want %v %t", got, wait, tc.want, tc.wait)
			}
			classified := Classify(tc.failure, err, now)
			if classified.QuotaWait != tc.wait || (classified.RetryAt != nil) != tc.wait {
				t.Fatalf("failure reported to Ruby: %+v", classified)
			}
		})
	}
	if _, wait := QuotaWait(errors.New("connection reset"), now); wait {
		t.Fatal("a transport failure is not a quota wait")
	}
}

func TestOnlyFailuresWithoutAUsableAnswerAreTransient(t *testing.T) {
	for _, tc := range []struct {
		failure   Failure
		transient bool
	}{
		{Failure{Source: "gateway", Code: "connection_failed"}, true},
		{Failure{Source: "gemini", Code: "provider_error", GatewayStatus: 502, ProviderStatus: 503}, true},
		{Failure{Source: "gemini", Code: "provider_unreachable", GatewayStatus: 502}, true},
		{Failure{Source: "gemini", Code: "provider_limit", GatewayStatus: 429, ProviderStatus: 429}, true},
		{Failure{Source: "workers_ai", Code: "provider_error", GatewayStatus: 502, ProviderStatus: 500}, true},
		{Failure{Source: "gemini", Code: "provider_incomplete_transcription", GatewayStatus: 502, ProviderStatus: 200}, false},
		{Failure{Source: "gemini", Code: "provider_invalid_request", GatewayStatus: 422, ProviderStatus: 400}, false},
		{Failure{Source: "gemini", Code: "provider_quota_disabled", GatewayStatus: 422, ProviderStatus: 429}, false},
		{Failure{Source: "gateway", Code: "quota_not_configured", GatewayStatus: 503}, false},
		{Failure{Source: "gateway", Code: "gateway_http_error", GatewayStatus: 422}, false},
		// The provider answered HTTP 2xx: never a reason to ask again,
		// whatever class or status the Gateway gave the failure.
		{Failure{Source: "gemini", Code: "provider_invalid_json", GatewayStatus: 502, ProviderStatus: 200, Class: ClassProviderContract}, false},
		{Failure{Source: "gemini", Code: "provider_output_truncated", GatewayStatus: 422, ProviderStatus: 200, Class: ClassProviderContract}, false},
		{Failure{Source: "gemini", Code: "provider_error", GatewayStatus: 502, ProviderStatus: 200, Class: ClassProviderError}, false},
		{Failure{Source: "workers_ai", Code: "invalid_provider_response", GatewayStatus: 422, ProviderStatus: 200, Class: ClassNetwork}, false},
		{Failure{Source: "gemini", Code: "provider_response_interrupted", GatewayStatus: 502, Class: ClassNetwork}, true},
	} {
		if got := Transient(&GatewayError{Failure: tc.failure}); got != tc.transient {
			t.Errorf("%s/%s: transient=%t, want %t", tc.failure.Source, tc.failure.Code, got, tc.transient)
		}
	}
}

func TestAllocationWaitWaitsUntilTheAllocationRecovers(t *testing.T) {
	now := time.Now()
	month := now.Add(20 * 24 * time.Hour)
	if got, ok := QuotaWait(&AllocationWait{RetryAt: month}, now); !ok || !got.Equal(month.UTC()) {
		t.Fatalf("a monthly allocation wait must not be cut to a day: %v %t", got, ok)
	}
	if got := AllocationFailure(month); !got.QuotaWait || got.Source != "mitsubachi" || got.Code != "analysis_limit" {
		t.Fatalf("unexpected failure %+v", got)
	}
}
