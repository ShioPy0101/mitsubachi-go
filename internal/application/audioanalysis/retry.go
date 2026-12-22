package audioanalysis

import (
	"errors"
	"regexp"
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

// Who stopped a piece of work. The class is kept apart from the HTTP status
// of the provider and of the Gateway, from the failure code, from whether the
// work is tried again and from the final state of the job.
const (
	ClassProviderError    = "provider_error"    // the provider failed (5xx, 408)
	ClassProviderQuota    = "provider_quota"    // the provider's quota is used up
	ClassNetwork          = "network"           // no answer arrived
	ClassProviderContract = "provider_contract" // HTTP 200 that cannot be read as the API defines
	ClassProviderRejected = "provider_rejected" // the provider explicitly declined the content
	ClassRejected         = "rejected"          // Mitsubachi declined a readable answer
	ClassApplyFailed      = "apply_failed"      // the result could not be applied
	ClassStale            = "stale"             // the source changed: the result no longer fits it
	ClassStalled          = "stalled"           // nothing moved for too long without a reason to wait
	ClassTimeout          = "timeout"           // a running attempt outlived its lease
	ClassPrerequisite     = "prerequisite"      // an earlier step (transcription, summary) failed
	ClassInternal         = "internal"          // Mitsubachi itself
)

var gatewayClasses = map[string]bool{ClassProviderError: true, ClassProviderQuota: true, ClassNetwork: true,
	ClassProviderContract: true, ClassProviderRejected: true, ClassInternal: true}

var modelPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

// CleanModel keeps a model name the Gateway reported, or nothing.
func CleanModel(model string) string {
	if modelPattern.MatchString(model) {
		return model
	}
	return ""
}

// ValidGatewayClass reports a class the Gateway may report.
func ValidGatewayClass(class string) bool { return gatewayClasses[class] }

// ClassOf returns the class of a failure, deriving it for a Gateway that
// does not report one.
func ClassOf(failure Failure) string {
	if failure.Class != "" {
		return failure.Class
	}
	switch {
	case failure.Code == "connection_failed":
		return ClassNetwork
	case failure.Code == "provider_quota_exhausted" || failure.Code == "provider_quota_disabled" ||
		failure.Code == "provider_limit" || failure.ProviderStatus == 429:
		return ClassProviderQuota
	case failure.Code == "provider_safety_block":
		return ClassProviderRejected
	case failure.Code == "provider_timeout" || failure.Code == "provider_unreachable" || failure.Code == "transport_error":
		return ClassNetwork
	case failure.Source == "gemini" || failure.Source == "workers_ai":
		switch status := failure.ProviderStatus; {
		case status == 0 || status == 408 || status >= 500:
			return ClassProviderError
		case status >= 200 && status < 300:
			return ClassProviderContract
		}
		return ClassInternal
	case failure.Source != "mitsubachi" && failure.GatewayStatus == 429:
		return ClassProviderQuota
	}
	return ClassInternal
}

// Transient reports whether another attempt of the same request may succeed:
// only when the answer did not arrive, the provider failed, or a limit of the
// provider stopped it for now. A provider that answered HTTP 2xx answered:
// whatever its answer holds, and whatever failed after it (reading, checking
// or saving it), is never a reason to ask again.
func Transient(err error) bool {
	var rejection *GatewayError
	if !errors.As(err, &rejection) {
		return true
	}
	failure := rejection.Failure
	if ProviderAnswered(failure) {
		return false
	}
	if failure.Class != "" {
		switch failure.Class {
		case ClassNetwork, ClassProviderError:
			return true
		case ClassProviderQuota:
			return failure.Code != "provider_quota_disabled" && failure.Code != "provider_quota_exhausted"
		}
		return false
	}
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

// ProviderAnswered reports that the provider answered the request with HTTP
// 2xx: its status is kept apart from whether Mitsubachi could use the answer.
func ProviderAnswered(failure Failure) bool {
	return failure.ProviderStatus >= 200 && failure.ProviderStatus < 300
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
