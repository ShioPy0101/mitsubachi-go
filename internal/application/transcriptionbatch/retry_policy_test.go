package transcriptionbatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

func gatewayRejection(source, code string, gatewayStatus, providerStatus int, retryAt time.Time) error {
	return &audioanalysis.GatewayError{
		Failure: audioanalysis.Failure{Source: source, Code: code, GatewayStatus: gatewayStatus, ProviderStatus: providerStatus},
		RetryAt: retryAt,
	}
}

func TestGatewayFailureSeparatesQuotaTransientAndPermanentErrors(t *testing.T) {
	later := time.Now().Add(10 * time.Minute).Truncate(time.Second)
	for _, tc := range []struct {
		name             string
		err              error
		retryable, quota bool
		retryAt          time.Time
	}{
		{"transport failure", errors.New("dial tcp: connection refused"), true, false, time.Time{}},
		{"Gemini HTTP 200 without usable timeline", gatewayRejection("gemini", "provider_incomplete_transcription", 502, 200, time.Time{}), false, false, time.Time{}},
		{"Gemini HTTP 200 with invalid timestamps", gatewayRejection("gemini", "provider_invalid_timestamps", 502, 200, time.Time{}), false, false, time.Time{}},
		{"Gemini rejected the request", gatewayRejection("gemini", "provider_invalid_request", 422, 400, time.Time{}), false, false, time.Time{}},
		{"Gemini redirect", gatewayRejection("gemini", "provider_redirect_rejected", 502, 307, time.Time{}), false, false, time.Time{}},
		{"Gemini server error", gatewayRejection("gemini", "provider_error", 502, 503, time.Time{}), true, false, time.Time{}},
		{"Gemini did not answer", gatewayRejection("gemini", "provider_unreachable", 502, 0, time.Time{}), true, false, time.Time{}},
		{"Gemini rate limit uses an attempt", gatewayRejection("gemini", "provider_limit", 429, 429, later), true, false, later},
		{"Gateway quota waits without an attempt", gatewayRejection("gateway", "quota_tpm", 429, 0, later), true, true, later},
		{"older Gateway quota codes still wait", gatewayRejection("gateway", "gateway_transcribe_rpm", 429, 0, later), true, true, later},
		{"Gemini named an exhausted quota", gatewayRejection("gemini", "provider_quota_exhausted", 429, 429, later), true, true, later},
		{"Gemini quota is disabled", gatewayRejection("gemini", "provider_quota_disabled", 422, 429, time.Time{}), false, false, time.Time{}},
		{"Gateway has no limits for the model", gatewayRejection("gateway", "quota_not_configured", 503, 0, time.Time{}), false, false, time.Time{}},
		{"Gateway paused before inference", gatewayRejection("gateway", "inference_paused", 503, 0, time.Time{}), true, false, time.Time{}},
		{"Gateway authentication", gatewayRejection("gateway", "gateway_authentication_failed", 401, 0, time.Time{}), false, false, time.Time{}},
		{"invalid audio", gatewayRejection("gateway", "gateway_http_error", 422, 0, time.Time{}), false, false, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := schedule(gatewayFailure(tc.err, 1), 1)
			if got.Retryable != tc.retryable || got.Quota != tc.quota {
				t.Fatalf("retryable=%t quota=%t, want %t %t", got.Retryable, got.Quota, tc.retryable, tc.quota)
			}
			if (got.RetryAt != nil) != (tc.retryable || tc.quota) {
				t.Fatalf("retry time %v for retryable=%t", got.RetryAt, tc.retryable)
			}
			if !tc.retryAt.IsZero() && !got.RetryAt.Equal(tc.retryAt) {
				t.Fatalf("retry at %v, want the Retry-After time %v", got.RetryAt, tc.retryAt)
			}
		})
	}
}

func TestAboveQuotaIsHandedToRubyOnceWithTheReportedSize(t *testing.T) {
	err := &audioanalysis.GatewayError{
		Failure:        audioanalysis.Failure{Source: "gateway", Code: "gateway_batch_above_quota", GatewayStatus: 422},
		MaximumAudioMS: 120_000,
	}
	got := schedule(gatewayFailure(err, 1), 1)
	if got.Retryable || got.Quota || got.RetryAt != nil || got.MaximumAudioMS != 120_000 {
		t.Fatalf("unexpected above-quota failure: %+v", got)
	}
}

func TestTransientFailuresStopBeingScheduledAtTheAttemptLimit(t *testing.T) {
	transient := gatewayRejection("gemini", "provider_error", 502, 500, time.Time{})
	if got := schedule(gatewayFailure(transient, MaximumAttempts-1), MaximumAttempts-1); got.RetryAt == nil {
		t.Fatal("transient failure before the limit was not scheduled")
	}
	got := schedule(gatewayFailure(transient, MaximumAttempts), MaximumAttempts)
	if got.RetryAt != nil || !got.Retryable {
		t.Fatalf("last attempt should stop automatic retries but stay manually retryable: %+v", got)
	}
	quota := gatewayRejection("gateway", "gateway_transcribe_rpd", 429, 0, time.Now().Add(time.Hour))
	if got := schedule(gatewayFailure(quota, MaximumAttempts), MaximumAttempts); got.RetryAt == nil || !got.Quota {
		t.Fatalf("quota waits do not use attempts: %+v", got)
	}
}

// Refusals come back per batch and Ruby finishes those batches itself.
// Only a permit Ruby could not answer is reported, as a transient failure.
func TestPermitFailureIsTransient(t *testing.T) {
	if got := schedule(permitFailure(errors.New("connection reset"), 1), 1); !got.Retryable || got.RetryAt == nil || got.Quota {
		t.Fatalf("transport failure should retry: %+v", got)
	}
}

type failingMedia struct{}

func (failingMedia) RenderTranscriptionBatch(context.Context, []Part, audio.PlaybackSpeed) (RenderedBatch, error) {
	return RenderedBatch{}, errors.New("could not decode batch audio part")
}

func TestUndecodableSourcesFailWithoutCallingGemini(t *testing.T) {
	queue := &fakeQueue{jobs: []Job{{ID: 1, DurationMS: 1000, Attempt: 1, SourcePath: "/s", Parts: []audio.RecognitionPart{{EndMS: 1000, SourceEndMS: 1000}}}}}
	provider := &noSpeechGateway{}
	w := Worker{Queue: queue, Media: failingMedia{}, Gateway: provider}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(queue.failed) != 1 || queue.failed[0].Retryable || queue.failed[0].RetryAt != nil || provider.calls != 0 {
		t.Fatalf("decode failure should stop without inference: %+v calls=%d", queue.failed, provider.calls)
	}
}

func TestTimingFaultsInAnHTTP200AnswerAreKeptNotFailed(t *testing.T) {
	queue := &fakeQueue{jobs: []Job{{ID: 2, DurationMS: 10_000, Attempt: 1, SourcePath: "/s", Parts: []audio.RecognitionPart{{EndMS: 10_000, SourceEndMS: 10_000}}}}}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gatewayFunc(func() (Transcript, error) {
		return Transcript{Pieces: []Piece{timedPiece("後", 500, 600), timedPiece("前", 100, 200)},
			Metrics: Metrics{RequestCount: 1}}, nil
	})}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	words := queue.result.Words
	// Two times that contradict each other: one of them is trusted, the text
	// and order of both are kept, and so are both times as received.
	if len(queue.failed) != 0 || len(queue.finished) != 1 || len(words) != 2 || words[0].Text != "後" ||
		words[0].Timing == words[1].Timing || *words[0].ProviderStartMS != 500 || *words[1].ProviderStartMS != 100 {
		t.Fatalf("the answer should be kept: %+v %+v", queue.failed, queue.result)
	}
}

func TestAProviderAnswerThatCannotBeReadIsKeptAndNeverSentAgain(t *testing.T) {
	queue := &fakeQueue{jobs: []Job{{ID: 2, DurationMS: 10_000, Attempt: 1, SourcePath: "/s", Parts: []audio.RecognitionPart{{EndMS: 10_000, SourceEndMS: 10_000}}}}}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gatewayFunc(func() (Transcript, error) {
		return Transcript{}, &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gemini",
			Code: "provider_incomplete_transcription", ProviderStatus: 200, GatewayStatus: 502, Class: audioanalysis.ClassProviderContract}}
	})}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The provider answered HTTP 200: what it answered is not a reason to ask
	// again, whatever status the Gateway gave the failure.
	if len(queue.failed) != 1 || queue.failed[0].Retryable || queue.failed[0].RetryAt != nil ||
		queue.failed[0].Class != audioanalysis.ClassProviderContract || queue.failed[0].TranscriptionRequestID != 1 {
		t.Fatalf("an unreadable answer must be kept, not tried again: %+v", queue.failed)
	}
}

func TestAnUnreadableSuccessfulGatewayResponseIsNotSentAgain(t *testing.T) {
	queue := &fakeQueue{jobs: []Job{{ID: 3, DurationMS: 10_000, Attempt: 1, SourcePath: "/s", Parts: []audio.RecognitionPart{{EndMS: 10_000, SourceEndMS: 10_000}}}}}
	w := Worker{Queue: queue, Media: fakeMedia{}, Gateway: gatewayFunc(func() (Transcript, error) {
		return Transcript{}, &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gateway", Code: "invalid_response", GatewayStatus: 200}}
	})}
	if _, err := w.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(queue.failed) != 1 || queue.failed[0].Reason != "invalid_response" || queue.failed[0].Retryable ||
		queue.failed[0].Class != audioanalysis.ClassInternal {
		t.Fatalf("a Gateway answer Mitsubachi cannot read should end the batch as its own fault: %+v", queue.failed)
	}
}
