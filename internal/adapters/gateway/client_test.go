package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/collectionreview"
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

func TestQuotaRefusalsCarryTheirRecoveryTimeOnEveryRoute(t *testing.T) {
	client, err := New("http://127.0.0.1:8787", strings.Repeat("ab", 32), "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	retryAt := "2026-12-15T08:00:00Z"
	for _, tc := range []struct {
		name, body string
		status     int
		source     string
		code       string
		rejected   bool
	}{
		{"Gateway ledger", `{"error":"usage_limit","failure_source":"gateway","failure_code":"quota_rpd","retry_at":"` + retryAt + `","request_id":"bc27630b-f0bd-4d81-9294-7840180fb6e6"}`, 429, "gateway", "quota_rpd", true},
		{"Gemini named quota", `{"error":"inference_failed","failure_source":"gemini","failure_code":"provider_quota_exhausted","provider_status":429,"retry_at":"` + retryAt + `","provider_posts":[]}`, 429, "gemini", "provider_quota_exhausted", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer test-secret" || r.Header.Get("X-Devkit-Request-Limit") != "" ||
					r.Header.Get("X-Gateway-Limits") != "" {
					t.Error("expected only the DevKit Bearer token, without limits")
				}
				return response(tc.status, tc.body), nil
			})
			for _, call := range []func() error{
				func() error { _, err := client.Summarize(t.Context(), "test", nil); return err },
				func() error { _, err := client.Transcribe(t.Context(), []byte("test")); return err },
				func() error { _, err := client.TranscribeBatch(t.Context(), nil, nil, nil); return err },
			} {
				var denial *audioanalysis.GatewayError
				if err := call(); !errors.As(err, &denial) {
					t.Fatalf("expected Gateway rejection, got %v", err)
				}
				failure := denial.Failure
				if failure.Source != tc.source || failure.Code != tc.code || failure.GatewayStatus != 429 ||
					denial.RejectedBeforeInference != tc.rejected || denial.RetryAt.Format(time.RFC3339) != retryAt {
					t.Fatalf("quota details were lost: %+v", denial)
				}
				wait, ok := audioanalysis.QuotaWait(denial, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
				if !ok || wait.Format(time.RFC3339) != retryAt {
					t.Fatalf("not a quota wait until %s: %v %t", retryAt, wait, ok)
				}
			}
		})
	}
}

func TestBatchQuotaCheckReportsAdmissionAndToleratesOlderGateways(t *testing.T) {
	client, err := New("http://127.0.0.1:8787", "", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status int
		body   string
		code   string
	}{
		{200, `{"admitted":true}`, ""},
		{404, `{"error":"not_found"}`, ""},
		{429, `{"error":"usage_limit","failure_source":"gateway","failure_code":"quota_rpm","retry_at":"2026-12-15T08:00:00Z"}`, "quota_rpm"},
		{422, `{"error":"batch_above_quota","failure_code":"gateway_batch_above_quota","maximum_audio_ms":120000}`, "gateway_batch_above_quota"},
	} {
		client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			if r.URL.Path != "/v1/quota/checks" || string(body) != `{"audio_ms":600000,"model":"gemini-transcribe-1"}` {
				t.Errorf("unexpected quota check %s %s", r.URL.Path, body)
			}
			return response(tc.status, tc.body), nil
		})
		err := client.CheckBatchQuota(t.Context(), 600_000)
		var denial *audioanalysis.GatewayError
		if tc.code == "" && err != nil || tc.code != "" && (!errors.As(err, &denial) || denial.Failure.Code != tc.code) {
			t.Fatalf("status %d: %v", tc.status, err)
		}
		if tc.status == 422 && denial.MaximumAudioMS != 120_000 {
			t.Fatalf("maximum audio was lost: %+v", denial)
		}
	}
}

func TestProductionBearerOnHTTPSWithoutLimitHeaders(t *testing.T) {
	token := strings.Repeat("ab", 32)
	client, err := New("https://gateway.example", token, "devkit")
	if err != nil {
		t.Fatal(err)
	}
	transport := client.http.Transport.(*http.Transport)
	if transport.TLSClientConfig.InsecureSkipVerify || len(transport.TLSClientConfig.Certificates) != 0 {
		t.Fatal("expected default server certificate verification without a client certificate")
	}
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.Header.Get("Authorization") != "Bearer "+token ||
			req.Header.Get("X-Gateway-Limits") != "" ||
			req.Header.Get("X-Devkit-Signature") != "" || req.UserAgent() != "Mitsubachi-Audio-Worker/1.0" {
			t.Error("expected only the production Bearer token")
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
		pieces     int
		noSpeech   bool
		corrected  bool
		valid      bool
	}{
		{"empty pieces with no speech", `{"pieces":[],"no_speech":true,"request_id":"r"}`, 0, true, false, true},
		{"pieces as received", `{"pieces":[{"text":"a","start_ms":10,"end_ms":10},{"text":"b"}],"no_speech":false}`, 2, false, false, true},
		{"blank piece only", `{"pieces":[{"text":" "}],"no_speech":true}`, 1, true, false, true},
		// An older Gateway answers with words whose times it corrected.
		{"empty words from an older Gateway", `{"words":[]}`, 0, true, true, true},
		{"words", `{"words":[{"start_ms":0,"end_ms":10,"text":"a"}],"no_speech":false}`, 1, false, true, true},
		{"missing pieces", `{"no_speech":true}`, 0, false, false, false},
		{"null pieces", `{"pieces":null,"no_speech":true}`, 0, false, false, false},
		{"pieces is not an array", `{"pieces":{},"no_speech":false}`, 0, false, false, false},
		{"no speech with text", `{"pieces":[{"text":"a"}],"no_speech":true}`, 0, false, false, false},
		{"broken JSON", `{"pieces":[`, 0, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := New("http://127.0.0.1:8787", "", "")
			if err != nil {
				t.Fatal(err)
			}
			client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("X-Transcript-Format") != "pieces" {
					t.Fatal("the worker must ask for the provider's pieces")
				}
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
			if err != nil || len(transcript.Pieces) != tc.pieces || transcript.NoSpeech != tc.noSpeech || transcript.Corrected != tc.corrected {
				t.Fatalf("valid response was rejected or changed: %+v, err=%v", transcript, err)
			}
		})
	}
}

func TestOlderGatewayWordsKeepTheirTimesButNotTheirEstimates(t *testing.T) {
	client, err := New("http://127.0.0.1:8787", "", "")
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return response(200, `{"words":[{"start_ms":5,"end_ms":9,"text":"a"},{"start_ms":9,"end_ms":900,"text":"b","estimated":true}]}`), nil
	})
	transcript, err := client.TranscribeBatch(t.Context(), nil, nil, nil)
	if err != nil || *transcript.Pieces[0].StartMS != 5 || transcript.Pieces[1].StartMS != nil || transcript.Pieces[1].EndMS != nil {
		t.Fatalf("%+v %v", transcript, err)
	}
}

func TestTheProviderExchangeIsCarriedOnSuccessAndFailureAndNeverDecidesTheOutcome(t *testing.T) {
	client, err := New("http://127.0.0.1:8787", "", "")
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return response(200, `{"pieces":[],"no_speech":true,"input_tokens":5,"provider_answer_gzip":"cGFja2Vk","provider_exchange":{"provider_status":200,"provider_state":"completed"}}`), nil
	})
	transcript, err := client.TranscribeBatch(t.Context(), nil, nil, nil)
	if err != nil || transcript.AnswerGzip != "cGFja2Vk" || transcript.Exchange == nil || transcript.Exchange.ProviderState != "completed" ||
		transcript.Exchange.GatewayStatus != 200 || *transcript.Exchange.InputTokens != 5 {
		t.Fatalf("%+v %v", transcript.Exchange, err)
	}
	// A report that cannot be read leaves the answer usable.
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return response(200, `{"pieces":[],"no_speech":true,"provider_exchange":{"sent_at":12}}`), nil
	})
	if transcript, err = client.TranscribeBatch(t.Context(), nil, nil, nil); err != nil || transcript.Exchange != nil {
		t.Fatalf("%+v %v", transcript.Exchange, err)
	}
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return response(422, `{"error":"provider_output_unusable","failure_source":"gemini","failure_code":"provider_incomplete_transcription","provider_status":200,
			"provider_exchange":{"provider_status":200,"provider_state":"incomplete","validation":{"stage":"schema"}}}`), nil
	})
	var denial *audioanalysis.GatewayError
	_, err = client.TranscribeBatch(t.Context(), nil, nil, nil)
	if !errors.As(err, &denial) || denial.Failure.Exchange == nil || denial.Failure.Exchange.GatewayStatus != 422 ||
		string(denial.Failure.Exchange.Validation) != `{"stage":"schema"}` || audioanalysis.Transient(err) {
		t.Fatalf("%+v %v", denial, err)
	}
}

func TestAnUnusableHTTP2xxAnswerIsKeptWholeAndNotRetried(t *testing.T) {
	client, err := New("http://127.0.0.1:8787", "", "")
	if err != nil {
		t.Fatal(err)
	}
	raw := `{"status":"completed","steps":[` + strings.Repeat(`{"type":"thought"},`, 2000) + `{}]}`
	for _, status := range []int{422, 502} {
		client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := fmt.Sprintf(`{"error":"provider_output_unusable","failure_source":"gemini","failure_code":"provider_incomplete_transcription",`+
				`"failure_class":"provider_contract","provider_status":200,"provider_response":%q}`, raw)
			return response(status, body), nil
		})
		var denial *audioanalysis.GatewayError
		_, err = client.TranscribeBatch(t.Context(), nil, nil, nil)
		if !errors.As(err, &denial) || denial.Failure.ProviderResponse != raw || denial.Failure.ProviderStatus != 200 ||
			audioanalysis.Transient(err) {
			t.Fatalf("status %d: %+v, err=%v", status, denial, err)
		}
	}
	// A provider that did not answer 2xx carries no answer to keep.
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return response(502, `{"error":"inference_failed","failure_source":"gemini","failure_code":"provider_error","provider_status":503,"provider_response":"x"}`), nil
	})
	var denial *audioanalysis.GatewayError
	_, err = client.TranscribeBatch(t.Context(), nil, nil, nil)
	if !errors.As(err, &denial) || denial.Failure.ProviderResponse != "" || !audioanalysis.Transient(err) {
		t.Fatalf("%+v, err=%v", denial, err)
	}
}

func TestDecideStationsSendsTheWholeResultAndKeepsSearchFailuresRetryable(t *testing.T) {
	status, reply := http.StatusOK, `{"request_id":"00000000-0000-4000-8000-000000000001","model":"gemini-decision-2","skipped":null,
		"decisions":[{"mention_ids":[1],"text":"鶴ガ","outcome":"replaced","station_id":7880,"station_name":"敦賀","probability":0.9}],
		"patches":[{"item_id":null,"field":"folder_title","before":"鶴ガ","occurrence":1,"after":"敦賀","mention_id":1,"station_id":7880}],
		"usage":{"input_tokens":5,"output_tokens":0}}`
	var path, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ := io.ReadAll(r.Body)
		path, body = r.URL.Path, string(sent)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	defer server.Close()
	origin, _ := url.Parse(server.URL)
	client := &Client{origin: origin, http: server.Client()}
	question := collectionreview.StationQuestion{ID: 7, Items: []collectionreview.StationItem{{ID: 1, Text: "鶴ガです"}},
		Mentions: []collectionreview.StationMention{{ID: 1, ItemID: 1, Text: "鶴ガ", Role: "next_stop"}}}
	answer, err := client.DecideStations(t.Context(), question)
	if err != nil || path != "/v1/station-decisions" || answer.Model != "gemini-decision-2" || answer.Usage.InputTokens != 5 || answer.Skipped != "" ||
		len(answer.Patches) != 1 || answer.Patches[0].ItemID != nil || answer.Patches[0].After != "敦賀" || *answer.Decisions[0].StationName != "敦賀" {
		t.Fatalf("%s %+v %v", path, answer, err)
	}
	// The Gateway requires every field, null when there is no value.
	want := `{"document_id":7,"folder_title":null,"document_summary":null,"items":[{"id":1,"text":"鶴ガです","title":null,"summary":null,"formatted":null}],` +
		`"mentions":[{"id":1,"item_id":1,"text":"鶴ガ","original":null,"reading":null,"role":"next_stop","route":null}]}`
	if body != want || answer.Tags != nil {
		t.Fatalf("body %s", body)
	}

	question.Coreferences = []collectionreview.Coreference{{A: "鶴ガ", B: "敦賀"}}
	if _, err = client.DecideStations(t.Context(), question); err != nil || body != strings.TrimSuffix(want, "}")+`,"coreference_candidates":[{"a":"鶴ガ","b":"敦賀"}]}` {
		t.Fatalf("body %s %v", body, err)
	}
	question.Coreferences = nil

	question.Tagging = &collectionreview.Tagging{Tags: []collectionreview.Tag{{ID: 5, Name: "車内放送", Aliases: []string{}}}, Items: []collectionreview.TagItem{}}
	reply = `{"skipped":null,"decisions":[],"patches":[],"tags":[]}`
	answer, err = client.DecideStations(t.Context(), question)
	if err != nil || answer.Tags == nil || len(*answer.Tags) != 0 ||
		body != strings.TrimSuffix(want, "}")+`,"tagging":{"tags":[{"id":5,"name":"車内放送"}],"items":[]}}` {
		t.Fatalf("body %s answer %+v %v", body, answer, err)
	}
	question.Tagging = nil

	question.Placement = &collectionreview.Placement{Folders: []collectionreview.Folder{{ID: 5, Path: []string{"仕事", "会議"}}}, Items: []collectionreview.TagItem{}}
	reply = `{"skipped":null,"decisions":[],"patches":[],"placements":[{"item_id":1,"folder_id":null}]}`
	answer, err = client.DecideStations(t.Context(), question)
	if err != nil || answer.Placements == nil || *(*answer.Placements)[0].ItemID != 1 || (*answer.Placements)[0].ID != nil ||
		body != strings.TrimSuffix(want, "}")+`,"placement":{"folders":[{"id":5,"path":["仕事","会議"]}],"whole":false,"items":[]}}` {
		t.Fatalf("body %s answer %+v %v", body, answer, err)
	}

	for code, transient := range map[string]bool{"station_search_failed": true, "station_index_not_configured": false} {
		class := map[bool]string{true: "network", false: "internal"}[transient]
		status, reply = http.StatusServiceUnavailable, `{"error":"station_search_unavailable","failure_source":"gateway","failure_code":"`+code+`","failure_class":"`+class+`"}`
		_, err = client.DecideStations(t.Context(), question)
		var rejection *audioanalysis.GatewayError
		if !errors.As(err, &rejection) || rejection.Failure.Code != code || !rejection.RejectedBeforeInference || audioanalysis.Transient(err) != transient {
			t.Fatalf("%s: %+v", code, err)
		}
	}
}

func TestWhatTheGatewayWorkedOutIsKeptApartFromTheCallsToTheProvider(t *testing.T) {
	client, err := New("http://127.0.0.1:8787", "", "")
	if err != nil {
		t.Fatal(err)
	}
	status, reply := 200, `{"skipped":null,"decisions":[],"patches":[],"provider_posts":[],"computations":[{"name":"station_correction","outcome":"succeeded"}]}`
	client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return response(status, reply), nil })
	answer, err := client.DecideStations(t.Context(), collectionreview.StationQuestion{})
	if err != nil || len(answer.ProviderPosts) != 0 || len(answer.Computations) != 1 || string(answer.Computations[0]) != `{"name":"station_correction","outcome":"succeeded"}` {
		t.Fatalf("%+v %v", answer, err)
	}
	for posts, again := range map[string]bool{``: true, `,"provider_posts":[{"destination":"x","sent_at":"2027-01-02T00:00:00Z","gateway_request_id":"g","status":200,"body":{}}]`: false} {
		class := map[bool]string{true: "network", false: "internal"}[again]
		status, reply = http.StatusServiceUnavailable, `{"error":"station_search_unavailable","failure_source":"gateway","failure_code":"object_reset","failure_class":"`+class+`","computations":[{"outcome":"failed"}]`+posts+`}`
		_, err = client.DecideStations(t.Context(), collectionreview.StationQuestion{})
		var failed *audioanalysis.GatewayError
		if !errors.As(err, &failed) || failed.Failure.Code != "object_reset" || len(failed.Failure.Computations) != 1 ||
			audioanalysis.Transient(err) != again || failed.RejectedBeforeInference != again || audioanalysis.ComputationFailed(failed.Failure) == again {
			t.Fatalf("%s: %+v", class, err)
		}
	}
}

func TestTranscribeBatchAsksForUnfinishedAnswersAndKeepsTheProvidersState(t *testing.T) {
	client, err := New("http://127.0.0.1:8787", "", "")
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Accept-Incomplete") != "true" {
			t.Error("an unfinished answer was not asked for")
		}
		return response(200, `{"provider_state":"incomplete","pieces":[{"text":"a","start_ms":1,"end_ms":2}],"no_speech":false}`), nil
	})
	transcript, err := client.TranscribeBatch(t.Context(), nil, nil, nil)
	if err != nil || transcript.ProviderState != "incomplete" || len(transcript.Pieces) != 1 {
		t.Fatalf("%+v %v", transcript, err)
	}
}
