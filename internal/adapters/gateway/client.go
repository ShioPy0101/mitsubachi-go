package gateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiojobs"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/collectionreview"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
)

var requestIDPattern = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)
var productionTokenPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

const collectionPath = "/v1/collection-reviews"
const stationPath = "/v1/station-decisions"
const boundaryPath = "/v1/boundary-decisions"
const batchPath = "/v1/batch-transcriptions"
const quotaCheckPath = "/v1/quota/checks"
const quotaPath = "/v1/quota"

// The model the batch route sends to. Quota checks name it so the Gateway
// applies the same pool as the transcription request.
const batchModel = "gemini-transcribe-1"

type Client struct {
	origin *url.URL
	devkit bool
	token  string
	http   *http.Client
	// captureDir, when set (DevKit only), keeps the audio sent for
	// transcription; see CaptureAudio.
	captureDir string
}

func New(rawOrigin, productionToken, devkitToken string) (*Client, error) {
	origin, err := url.Parse(rawOrigin)
	if err != nil || origin.Hostname() == "" || origin.User != nil || origin.ForceQuery || origin.RawQuery != "" || origin.Fragment != "" ||
		(origin.Path != "" && origin.Path != "/") {
		return nil, errors.New("invalid AI Gateway origin")
	}
	devkit := origin.Scheme == "http" && origin.Host == "127.0.0.1:8787"
	token := productionToken
	switch {
	case devkit:
		token = devkitToken
	case origin.Scheme != "https":
		return nil, errors.New("AI Gateway requires an HTTPS origin or the DevKit loopback origin")
	case !productionTokenPattern.MatchString(productionToken):
		return nil, errors.New("invalid or missing production AI Gateway token")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	return &Client{
		origin: origin, devkit: devkit, token: token,
		http: &http.Client{Transport: transport, Timeout: 190 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func (c *Client) Transcribe(ctx context.Context, data []byte) (audioanalysis.Transcript, error) {
	var wire struct {
		audioanalysis.Transcript
		DurationMS int64  `json:"duration_ms"`
		ID         string `json:"request_id"`
	}
	err := c.request(ctx, "/v1/transcriptions", "audio/mpeg", data, &wire)
	c.capture("whisper", data, nil, nil, wire.ID, err)
	wire.AudioMS = wire.DurationMS
	if requestIDPattern.MatchString(wire.ID) {
		wire.RequestID = wire.ID
	}
	return wire.Transcript, err
}

func (c *Client) Summarize(ctx context.Context, transcript string, segments []audioanalysis.SpeechSegment) (audioanalysis.Summary, error) {
	hints := make([]audioanalysis.SpeechSegment, 0, min(len(segments), 256))
	for _, segment := range segments[:min(len(segments), 256)] {
		hints = append(hints, audioanalysis.SpeechSegment{Start: segment.Start, End: segment.End, Text: segment.Text})
	}
	var result struct {
		audioanalysis.Summary
		ID string `json:"request_id"`
	}
	body, err := json.Marshal(struct {
		Transcription string                        `json:"transcription"`
		Segments      []audioanalysis.SpeechSegment `json:"segments,omitempty"`
	}{Transcription: transcript, Segments: hints})
	if err != nil {
		return result.Summary, err
	}
	err = c.request(ctx, "/v1/summaries", "application/json", body, &result)
	if requestIDPattern.MatchString(result.ID) {
		result.RequestID = result.ID
	}
	return result.Summary, err
}

func (c *Client) ReviewCollection(ctx context.Context, input collectionreview.Input) (collectionreview.Result, error) {
	var result collectionreview.Result
	// Tags are selected with the station names, which this request does not decide.
	input.Snapshot, input.Tags = "", nil
	body, err := json.Marshal(input)
	if err != nil {
		return result, err
	}
	err = c.request(ctx, collectionPath, "application/json", body, &result)
	if !requestIDPattern.MatchString(result.RequestID) {
		result.RequestID = ""
	}
	result.Model = audioanalysis.CleanModel(result.Model)
	return result, err
}

// ReviewDocuments sends one stage of several recordings of one member as
// independent documents in one request.
func (c *Client) ReviewDocuments(ctx context.Context, stage string, documents []collectionreview.Document, properNouns bool) (collectionreview.DocumentsResult, error) {
	var result collectionreview.DocumentsResult
	body, err := json.Marshal(map[string]any{"stage": stage, "documents": documents, "proper_noun_correction": properNouns})
	if err != nil {
		return result, err
	}
	err = c.request(ctx, collectionPath, "application/json", body, &result)
	if !requestIDPattern.MatchString(result.RequestID) {
		result.RequestID = ""
	}
	result.Model = audioanalysis.CleanModel(result.Model)
	return result, err
}

// DecideStations asks for the station names of one recording's finished text.
func (c *Client) DecideStations(ctx context.Context, question collectionreview.StationQuestion) (collectionreview.StationAnswer, error) {
	var answer collectionreview.StationAnswer
	body, err := json.Marshal(question)
	if err != nil {
		return answer, err
	}
	err = c.request(ctx, stationPath, "application/json", body, &answer)
	if !requestIDPattern.MatchString(answer.RequestID) {
		answer.RequestID = ""
	}
	answer.Model = audioanalysis.CleanModel(answer.Model)
	return answer, err
}

// DecideBoundaries asks which doubtful material boundaries of one recording
// cut an utterance in two.
func (c *Client) DecideBoundaries(ctx context.Context, boundaries []audiojobs.Boundary) (audiojobs.BoundaryAnswer, error) {
	var wire struct {
		Decisions     json.RawMessage              `json:"decisions"`
		Model         string                       `json:"model"`
		RequestID     string                       `json:"request_id"`
		ProviderPosts []audioanalysis.ProviderPost `json:"provider_posts"`
	}
	body, err := json.Marshal(map[string]any{"boundaries": boundaries})
	if err != nil {
		return audiojobs.BoundaryAnswer{}, err
	}
	if err := c.request(ctx, boundaryPath, "application/json", body, &wire); err != nil {
		return audiojobs.BoundaryAnswer{}, err
	}
	if !requestIDPattern.MatchString(wire.RequestID) {
		wire.RequestID = ""
	}
	return audiojobs.BoundaryAnswer{Decisions: wire.Decisions, Model: audioanalysis.CleanModel(wire.Model),
		RequestID: wire.RequestID, ProviderPosts: wire.ProviderPosts}, nil
}

func (c *Client) TranscribeBatch(ctx context.Context, data []byte, parts []transcriptionbatch.Part, activity []transcriptionbatch.Activity) (transcriptionbatch.Transcript, error) {
	var result struct {
		transcriptionbatch.Transcript
		// Pointers tell a missing or null field apart from an empty value.
		Pieces *[]transcriptionbatch.Piece `json:"pieces"`
		// Words come from an older Gateway, which corrects the times first.
		Words     *[]legacyWord   `json:"words"`
		NoSpeech  *bool           `json:"no_speech"`
		RequestID string          `json:"request_id"`
		Exchange  json.RawMessage `json:"provider_exchange"`
		// AnswerGzip is missing from an older Gateway.
		AnswerGzip string `json:"provider_answer_gzip"`
	}
	headers := http.Header{}
	headers.Set("X-Transcript-Format", "pieces")
	// An answer the provider did not finish is wanted too: what it lacks is
	// told apart from silence here (see transcriptionbatch.Recovery). A Gateway
	// only gives one to a worker that says so.
	headers.Set("X-Accept-Incomplete", "true")
	if len(parts) > 0 {
		headers.Set("X-Recognition-Duration-Ms", strconv.FormatInt(parts[len(parts)-1].EndMS, 10))
	}
	if c.devkit {
		// Only the loopback mock uses the hints to return synthetic words at
		// the expected locations. Real inference never consumes these hints.
		// The ranges of one file sent back to back share one mark, so the
		// header stays one mark per file however many ranges it is sent as.
		var positions []string
		var marks [][2]int64
		for i, part := range parts {
			if !activity[i].Audible {
				continue
			}
			mark := [2]int64{part.StartMS + activity[i].FirstMS, part.StartMS + activity[i].LastMS}
			if n := len(marks); n > 0 && i > 0 && parts[i-1].Batch == part.Batch && parts[i-1].EndMS == part.StartMS {
				marks[n-1][1] = mark[1]
				continue
			}
			marks = append(marks, mark)
		}
		for _, mark := range marks {
			positions = append(positions, strconv.FormatInt(mark[0], 10)+":"+strconv.FormatInt(mark[1], 10))
		}
		headers.Set("X-Devkit-Batch-Marks", strings.Join(positions, ","))
	}
	err := c.requestWithHeaders(ctx, batchPath, "audio/mpeg", data, headers, &result)
	if requestIDPattern.MatchString(result.RequestID) {
		result.GatewayRequestID = result.RequestID
	}
	result.Transcript.Model = audioanalysis.CleanModel(result.Transcript.Model)
	if err == nil && result.Pieces == nil && result.Words != nil {
		converted := fromLegacyWords(*result.Words)
		result.Pieces, result.Transcript.Corrected = &converted, true
	}
	var pieces []transcriptionbatch.Piece
	if result.Pieces != nil {
		pieces = *result.Pieces
	}
	c.capture("batch", data, parts, pieces, result.RequestID, err)
	if err != nil {
		return result.Transcript, err
	}
	if result.Transcript.Exchange = audioanalysis.ReadExchange(result.Exchange, http.StatusOK); result.Transcript.Exchange != nil {
		result.Transcript.Exchange.InputTokens = result.Transcript.InputTokens
		result.Transcript.Exchange.OutputTokens = result.Transcript.OutputTokens
	}
	// Structure, not content, decides whether the response is complete. An
	// empty list is a valid result (no speech in any part); a missing list,
	// or no_speech contradicting the text, breaks the contract.
	spoken := false
	for _, piece := range pieces {
		spoken = spoken || strings.TrimSpace(piece.Text) != ""
	}
	if result.Pieces == nil || (result.NoSpeech != nil && *result.NoSpeech == spoken) {
		return result.Transcript, &audioanalysis.GatewayError{Failure: audioanalysis.Failure{
			Source: "gateway", Code: "invalid_response", GatewayStatus: http.StatusOK, RequestID: result.GatewayRequestID,
			Class: audioanalysis.ClassInternal,
		}}
	}
	result.Transcript.Pieces = pieces
	result.Transcript.AnswerGzip = result.AnswerGzip
	result.Transcript.NoSpeech = !spoken
	return result.Transcript, nil
}

// legacyWord is a word as an older Gateway sends it: times it corrected,
// and a gap between timed neighbours for text it marked estimated.
type legacyWord struct {
	StartMS   int64  `json:"start_ms"`
	EndMS     int64  `json:"end_ms"`
	Text      string `json:"text"`
	Language  string `json:"language,omitempty"`
	Estimated bool   `json:"estimated,omitempty"`
}

// fromLegacyWords keeps the times an older Gateway gave, and none for text
// it estimated (its gap is not a time the provider gave).
func fromLegacyWords(words []legacyWord) []transcriptionbatch.Piece {
	pieces := make([]transcriptionbatch.Piece, len(words))
	for i, word := range words {
		pieces[i] = transcriptionbatch.Piece{Text: word.Text, Language: word.Language}
		if !word.Estimated {
			start, end := word.StartMS, word.EndMS
			pieces[i].StartMS, pieces[i].EndMS = &start, &end
		}
	}
	return pieces
}

// CheckBatchQuota asks the Gateway whether a batch of this length would be
// admitted now, without using any quota. The transcription request reserves
// again immediately before Gemini is called, so a race only defers the batch.
func (c *Client) CheckBatchQuota(ctx context.Context, durationMS int64) error {
	body, err := json.Marshal(map[string]any{"model": batchModel, "audio_ms": durationMS})
	if err != nil {
		return err
	}
	var admitted struct {
		Admitted bool `json:"admitted"`
	}
	err = c.request(ctx, quotaCheckPath, "application/json", body, &admitted)
	var rejection *audioanalysis.GatewayError
	if errors.As(err, &rejection) && rejection.Failure.GatewayStatus == http.StatusNotFound {
		// A Gateway older than the quota ledger. It still refuses at the request.
		return nil
	}
	return err
}

// QuotaStatus returns the Gateway's provider quota report: limits, usage,
// and waiting reasons per pool. It holds no request content.
func (c *Client) QuotaStatus(ctx context.Context) (json.RawMessage, error) {
	var status json.RawMessage
	err := c.send(ctx, http.MethodGet, quotaPath, "", nil, nil, &status)
	return status, err
}

func (c *Client) request(ctx context.Context, path, mediaType string, body []byte, result any) error {
	return c.requestWithHeaders(ctx, path, mediaType, body, nil, result)
}

func (c *Client) requestWithHeaders(ctx context.Context, path, mediaType string, body []byte, headers http.Header, result any) error {
	return c.send(ctx, http.MethodPost, path, mediaType, body, headers, result)
}

func (c *Client) send(ctx context.Context, method, path, mediaType string, body []byte, headers http.Header, result any) error {
	url := *c.origin
	url.Path = path
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url.String(), reader)
	if err != nil {
		return err
	}
	for name, values := range headers {
		req.Header[name] = values
	}
	if mediaType != "" {
		req.Header.Set("Content-Type", mediaType)
	}
	req.Header.Set("User-Agent", "Mitsubachi-Audio-Worker/1.0")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gateway", Code: "connection_failed",
			Class: audioanalysis.ClassNetwork}}
	}
	defer resp.Body.Close()
	// Only a bound against a runaway body: a result the provider answered is
	// not refused for its size. The batch bound covers the Gateway's 12 MB
	// provider answer re-encoded as words.
	limit := int64(128 << 10)
	canHavePosts := path == collectionPath || path == stationPath || path == boundaryPath || path == "/v1/summaries"
	if canHavePosts || path == batchPath {
		limit = 32 << 20
	}
	if resp.StatusCode != http.StatusOK {
		failure := audioanalysis.Failure{Source: "gateway", Code: "gateway_http_error", GatewayStatus: resp.StatusCode}
		var wire struct {
			Error             string                       `json:"error"`
			RequestID         string                       `json:"request_id"`
			RetryAt           string                       `json:"retry_at"`
			LimitMaximum      *int                         `json:"limit_maximum"`
			LimitUsed         *int                         `json:"limit_used"`
			FailureSource     string                       `json:"failure_source"`
			FailureCode       string                       `json:"failure_code"`
			FailureClass      string                       `json:"failure_class"`
			Model             string                       `json:"model"`
			ProviderStatus    int                          `json:"provider_status"`
			ProviderRPCStatus string                       `json:"provider_rpc_status"`
			MaximumAudioMS    int64                        `json:"maximum_audio_ms"`
			RetryAfterSeconds int                          `json:"retry_after_seconds"`
			ProviderPosts     []audioanalysis.ProviderPost `json:"provider_posts"`
			ProviderResponse  string                       `json:"provider_response"`
			ProviderExchange  json.RawMessage              `json:"provider_exchange"`
			Validation        json.RawMessage              `json:"validation"`
		}
		// An error may carry the provider's answer as received (an HTTP 2xx
		// answer that could not be used): it is read whole, like a result.
		errorLimit := limit
		authStatus := resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden
		if authStatus && !c.devkit {
			errorLimit = 4 << 10
		}
		decoded := json.NewDecoder(io.LimitReader(resp.Body, errorLimit)).Decode(&wire) == nil
		confirmed := !c.devkit && decoded &&
			((resp.StatusCode == http.StatusUnauthorized && wire.Error == "authentication_required") ||
				(resp.StatusCode == http.StatusForbidden && wire.Error == "source_ip_forbidden") ||
				(resp.StatusCode == http.StatusServiceUnavailable && wire.Error == "gateway_auth_unavailable"))
		if confirmed || (!c.devkit && authStatus) {
			failure.Code, failure.Class = "gateway_authentication_failed", audioanalysis.ClassInternal
			return &audioanalysis.GatewayError{Failure: failure, RejectedBeforeInference: confirmed}
		}
		rejected := false
		if decoded {
			failure.Model = audioanalysis.CleanModel(wire.Model)
			failure.ProviderPosts = wire.ProviderPosts
			failure.Exchange = audioanalysis.ReadExchange(wire.ProviderExchange, resp.StatusCode)
			failure.Validation = audioanalysis.CleanValidation(wire.Validation)
			if requestIDPattern.MatchString(wire.RequestID) {
				failure.RequestID = wire.RequestID
			}
			switch {
			case c.devkit && wire.Error == "invalid_development_signature":
				failure.Code = wire.Error
			case c.devkit && resp.StatusCode == http.StatusUnauthorized:
				failure.Code = "gateway_authentication_failed"
			case wire.Error == "batch_above_quota":
				failure.Code = "gateway_batch_above_quota"
				rejected = true
			case wire.Error == "usage_limit" || wire.Error == "development_limit" || wire.Error == "request_above_quota" ||
				wire.Error == "quota_not_configured" || wire.Error == "meter_unavailable" || wire.Error == "inference_paused" ||
				wire.Error == "development_settings_unavailable" || wire.Error == "station_search_unavailable":
				// The Gateway refused before calling any provider.
				failure.Code = wire.Error
				if wire.FailureSource == "gateway" && wire.FailureCode != "" {
					failure.Code = wire.FailureCode
				}
				rejected = len(wire.ProviderPosts) == 0
			case wire.FailureSource == "gemini" || wire.FailureSource == "workers_ai":
				failure.Source, failure.Code, failure.ProviderStatus = wire.FailureSource, wire.FailureCode, wire.ProviderStatus
				failure.ProviderRPCStatus = wire.ProviderRPCStatus
				if audioanalysis.ProviderAnswered(failure) {
					failure.ProviderResponse = wire.ProviderResponse
				}
				if wire.RetryAfterSeconds > 0 && wire.RetryAfterSeconds <= 301 {
					failure.RetryAfterSeconds = wire.RetryAfterSeconds
				}
			}
			if failure.Code == "development_limit" && failure.Source == "gateway" &&
				wire.LimitMaximum != nil && wire.LimitUsed != nil && *wire.LimitMaximum >= 0 &&
				*wire.LimitUsed >= *wire.LimitMaximum {
				failure.LimitMaximum, failure.LimitUsed = wire.LimitMaximum, wire.LimitUsed
				failure.LimitScope, failure.LimitPeriod, failure.LimitUnit = "system", "process", "request_count"
				failure.LimitRequested = 1
			}
		}
		switch {
		case decoded && audioanalysis.ValidGatewayClass(wire.FailureClass):
			failure.Class = wire.FailureClass
		case !decoded && (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable ||
			resp.StatusCode == http.StatusGatewayTimeout):
			// A proxy in front of the Gateway answered: the Gateway was not reached.
			failure.Class = audioanalysis.ClassNetwork
		default:
			failure.Class = audioanalysis.ClassOf(failure)
		}
		// The recovery time of a quota: the body, then the headers.
		retryAt, _ := time.Parse(time.RFC3339Nano, wire.RetryAt)
		if retryAt.IsZero() {
			retryAt, _ = time.Parse(time.RFC3339Nano, resp.Header.Get("X-AI-Retry-At"))
		}
		if retryAt.IsZero() {
			value := resp.Header.Get("Retry-After")
			if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 && seconds <= 31*24*60*60 {
				retryAt = time.Now().UTC().Add(time.Duration(seconds) * time.Second)
			} else if date, err := http.ParseTime(value); err == nil {
				retryAt = date
			}
		}
		return &audioanalysis.GatewayError{Failure: failure, RetryAt: retryAt, MaximumAudioMS: wire.MaximumAudioMS,
			RejectedBeforeInference: rejected}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(result); err != nil {
		// The Gateway answered 2xx with a body that cannot be read: sending the
		// same request again does not repair it.
		return &audioanalysis.GatewayError{Failure: audioanalysis.Failure{Source: "gateway", Code: "invalid_response",
			GatewayStatus: resp.StatusCode, Class: audioanalysis.ClassInternal}}
	}
	return nil
}
