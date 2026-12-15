package audioanalysis

import (
	"errors"
	"time"
)

// Gateway failures fall into three classes. Each worker stores the decision
// with the existing schedule of its queue (Ruby available_at, review
// next_attempt_at); none of them retries in memory.
//
//   - Quota wait: a provider quota is used up. The Gateway refused before
//     sending, or the provider answered 429 and named the quota. Nothing is
//     wrong with the request: wait until the reported time without spending
//     an attempt.
//   - Transient: no usable answer arrived (transport, timeout, 5xx, or a 429
//     without quota details). Retry after a capped exponential backoff,
//     bounded by each queue's attempt limit.
//   - Permanent: anything else, including a disabled quota, an invalid
//     request, and every case in which the provider answered HTTP 2xx.

// maximumQuotaWait bounds a reported recovery time. A Gemini day lasts at
// most 25 hours (the end of daylight saving time).
const maximumQuotaWait = 26 * time.Hour

// fallbackQuotaWait applies when a Gateway older than the provider quota
// ledger refused without a recovery time.
const fallbackQuotaWait = time.Minute

// maximumAllocationWait bounds the wait for the organization's own
// allocation, which recovers at the next day or month (UTC).
const maximumAllocationWait = 32 * 24 * time.Hour

// AllocationWait reports that the organization's AI allocation in Ruby is
// used up until RetryAt. Ruby owns the allocation; the work waits like a
// provider quota wait, without using an attempt.
type AllocationWait struct{ RetryAt time.Time }

func (e *AllocationWait) Error() string { return "organization AI allocation used up" }

// AllocationFailure is the failure reported for an allocation wait.
func AllocationFailure(retryAt time.Time) Failure {
	return Failure{Source: "mitsubachi", Code: "analysis_limit", QuotaWait: true, RetryAt: &retryAt}
}

// QuotaWait reports whether err is a quota wait and when to try again.
func QuotaWait(err error, now time.Time) (time.Time, bool) {
	var allocation *AllocationWait
	if errors.As(err, &allocation) {
		retryAt := allocation.RetryAt
		if !retryAt.After(now) {
			retryAt = now.Add(fallbackQuotaWait)
		}
		if limit := now.Add(maximumAllocationWait); retryAt.After(limit) {
			retryAt = limit
		}
		return retryAt.UTC(), true
	}
	var rejection *GatewayError
	if !errors.As(err, &rejection) {
		return time.Time{}, false
	}
	failure := rejection.Failure
	switch {
	case failure.Source == "gemini" && failure.Code == "provider_quota_exhausted":
	case failure.Source != "gemini" && failure.Source != "workers_ai" && failure.GatewayStatus == 429:
		// quota_rpm, quota_tpm, quota_rpd, quota_tpd, quota_neurons_per_day,
		// quota_concurrency, quota_provider, and the codes of older Gateways.
	default:
		return time.Time{}, false
	}
	retryAt := rejection.RetryAt
	if retryAt.IsZero() || !retryAt.After(now) {
		retryAt = now.Add(fallbackQuotaWait)
	}
	if limit := now.Add(maximumQuotaWait); retryAt.After(limit) {
		retryAt = limit
	}
	return retryAt.UTC(), true
}

// Transient reports whether another attempt of the same request may succeed.
func Transient(err error) bool {
	var rejection *GatewayError
	if !errors.As(err, &rejection) {
		return true
	}
	failure := rejection.Failure
	switch {
	case failure.Code == "connection_failed":
		return true
	case failure.Code == "provider_quota_disabled" || failure.Code == "provider_quota_exhausted":
		return false
	case failure.Source == "gemini" || failure.Source == "workers_ai":
		// Provider status 0 means the provider never answered (timeout, network).
		status := failure.ProviderStatus
		return status == 0 || status == 408 || status == 429 || status >= 500
	case failure.Code == "quota_not_configured":
		// The Gateway has no limits for this model; only an operator can fix it.
		return false
	default:
		status := failure.GatewayStatus
		return status == 0 || status == 408 || status >= 500
	}
}

// Backoff is the delay before transient attempt n+1 (n counted from 1):
// 15s, 30s, 60s, 120s, capped at five minutes.
func Backoff(attempt int) time.Duration {
	attempt = max(1, min(attempt, 6))
	return min(15*time.Second<<(attempt-1), 5*time.Minute)
}

// Classify fills the quota wait fields of a failure reported to Ruby.
func Classify(failure Failure, err error, now time.Time) Failure {
	if retryAt, ok := QuotaWait(err, now); ok {
		failure.QuotaWait, failure.RetryAt = true, &retryAt
	}
	return failure
}
