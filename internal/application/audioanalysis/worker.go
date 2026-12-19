package audioanalysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

const (
	chunkMS     = 55000
	maxMP3Bytes = 2 << 20
)

type Job struct {
	ID            int64           `json:"id"`
	Operation     string          `json:"operation"`
	Token         string          `json:"lease_token"`
	SourcePath    string          `json:"source_path"`
	DurationMS    int64           `json:"duration_ms"`
	Transcription string          `json:"transcription"`
	Segments      []SpeechSegment `json:"segments,omitempty"`
	// SourceStartMS is where the segment starts in SourcePath. A segment of a
	// job that keeps its source is a range of that source; a material file
	// starts at 0.
	SourceStartMS int64 `json:"source_start_ms"`
}

type SpeechSegment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

type Transcript struct {
	RequestID     string          `json:"-"`
	RequestIDs    []string        `json:"gateway_request_ids,omitempty"`
	Transcription string          `json:"transcription"`
	Language      *string         `json:"language"`
	Model         string          `json:"model"`
	AudioMS       int64           `json:"audio_ms"`
	RequestCount  int             `json:"request_count"`
	Segments      []SpeechSegment `json:"segments,omitempty"`
}

type Summary struct {
	ProviderPosts          []ProviderPost `json:"provider_posts,omitempty"`
	CorrectedTranscription *string        `json:"corrected_transcription,omitempty"`
	CorrectionStatus       string         `json:"correction_status,omitempty"`
	RailwayDataVersion     string         `json:"railway_data_version,omitempty"`
	EstimatedCostMicroUSD  *int64         `json:"estimated_cost_micro_usd,omitempty"`
	FilenameTitle          *string        `json:"filename_title,omitempty"`
	RequestID              string         `json:"gateway_request_id,omitempty"`
	Summary                string         `json:"summary"`
	Model                  string         `json:"model"`
	Category               string         `json:"category"`
	Keywords               []string       `json:"keywords"`
	Entities               []string       `json:"entities"`
}

type ProviderPost struct {
	Destination       string          `json:"destination"`
	SentAt            time.Time       `json:"sent_at"`
	GatewayRequestID  string          `json:"gateway_request_id"`
	ProviderRequestID string          `json:"provider_request_id,omitempty"`
	Status            *int            `json:"status"`
	Body              json.RawMessage `json:"body"`
}

type Failure struct {
	LimitScope     string         `json:"limit_scope,omitempty"`
	LimitPeriod    string         `json:"limit_period,omitempty"`
	LimitUnit      string         `json:"limit_unit,omitempty"`
	LimitRequested int            `json:"limit_requested,omitempty"`
	LimitMaximum   *int           `json:"limit_maximum,omitempty"`
	LimitUsed      *int           `json:"limit_used,omitempty"`
	ProviderPosts  []ProviderPost `json:"provider_posts,omitempty"`
	Source         string         `json:"failure_source"`
	Code           string         `json:"failure_code"`
	// Class names who stopped the work (see the Class constants), apart from
	// the provider's and the Gateway's HTTP status, the code and whether the
	// work is tried again.
	Class string `json:"failure_class,omitempty"`
	// Model is the model a failed provider request was sent to.
	Model             string `json:"model,omitempty"`
	ProviderStatus    int    `json:"provider_status,omitempty"`
	ProviderRPCStatus string `json:"provider_rpc_status,omitempty"`
	GatewayStatus     int    `json:"gateway_status,omitempty"`
	RequestID         string `json:"gateway_request_id,omitempty"`
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty"`
	// QuotaWait marks a request that was held because a provider quota was
	// used up. It is not a failure: the work resumes at RetryAt.
	QuotaWait bool       `json:"quota_wait,omitempty"`
	RetryAt   *time.Time `json:"retry_at,omitempty"`
}

type GatewayError struct {
	RetryAt                 time.Time
	MaximumAudioMS          int64
	Failure                 Failure
	RejectedBeforeInference bool
}

func (e *GatewayError) Error() string {
	if e.Failure.Code == "gateway_authentication_failed" {
		return "AI Gateway authentication failed"
	}
	return "AI Gateway inference request failed"
}

// Only explicit pre-inference rejections clear the current attempt. A transport
// failure cannot establish whether the provider received the request.
func mayHaveRunInference(err error) bool {
	var gatewayError *GatewayError
	return !errors.As(err, &gatewayError) || !gatewayError.RejectedBeforeInference
}

type Queue interface {
	ClaimAnalysis(ctx context.Context) (*Job, error)
	PermitAnalysis(ctx context.Context, job Job) error
	CompleteAnalysis(ctx context.Context, job Job, result any) error
	FailAnalysis(ctx context.Context, job Job, dispatched bool, failure Failure) error
}

type Media interface {
	Probe(ctx context.Context, path string) (audio.Metadata, error)
	CopyMP3(ctx context.Context, source, destination string, interval audio.Interval) error
	EncodeMP3(ctx context.Context, source, destination string, interval audio.Interval, bitrateKbps int) error
}

// rangeBitrateKbps encodes the chunks read from a range of a source, which may
// be in any format: about 400 KB for a chunk, well inside maxMP3Bytes.
const rangeBitrateKbps = 64

type Gateway interface {
	Transcribe(ctx context.Context, mp3 []byte) (Transcript, error)
	Summarize(ctx context.Context, transcript string, segments []SpeechSegment) (Summary, error)
}

type Worker struct {
	Queue   Queue
	Gateway Gateway
	Media   Media
}

func (w Worker) RunOne(ctx context.Context) (bool, error) {
	if w.Gateway == nil {
		return false, nil
	}
	claim, cancel := context.WithTimeout(ctx, 5*time.Second)
	job, err := w.Queue.ClaimAnalysis(claim)
	cancel()
	if err != nil || job == nil {
		return false, err
	}

	started := time.Now()
	slog.Info("audio analysis started", "analysis_id", job.ID, "operation", job.Operation)
	work, stop := context.WithTimeout(ctx, 10*time.Minute)
	defer stop()
	dispatched := false
	result, runErr := w.process(work, *job, &dispatched)
	failure := Failure{Source: "mitsubachi", Code: "prepare_failed"}
	if runErr == nil {
		runErr = w.Queue.CompleteAnalysis(work, *job, result)
		failure.Code = "save_failed"
		if summary, ok := result.(Summary); ok {
			failure.ProviderPosts = summary.ProviderPosts
		}
	}
	var gatewayError *GatewayError
	var allocation *AllocationWait
	if errors.As(runErr, &gatewayError) {
		// A quota wait carries its recovery time. Ruby keeps the analysis
		// queued until then instead of failing it.
		failure = Classify(gatewayError.Failure, runErr, time.Now())
	} else if errors.As(runErr, &allocation) {
		retryAt, _ := QuotaWait(runErr, time.Now())
		failure = AllocationFailure(retryAt)
	}
	if runErr == nil {
		slog.Info("audio analysis completed", "analysis_id", job.ID, "operation", job.Operation,
			"elapsed_ms", time.Since(started).Milliseconds())
		return true, nil
	}
	slog.Warn("audio analysis failed", "analysis_id", job.ID, "operation", job.Operation,
		"dispatched", dispatched, "elapsed_ms", time.Since(started).Milliseconds())

	fail, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return true, errors.Join(runErr, w.Queue.FailAnalysis(fail, *job, dispatched, failure))
}

func (w Worker) process(ctx context.Context, job Job, dispatched *bool) (any, error) {
	switch job.Operation {
	case "transcription":
		return w.transcribe(ctx, job, dispatched)
	case "summary":
		if err := w.Queue.PermitAnalysis(ctx, job); err != nil {
			return nil, err
		}
		summary, err := w.Gateway.Summarize(ctx, job.Transcription, job.Segments)
		*dispatched = mayHaveRunInference(err)
		if err == nil {
			slog.Info("audio analysis inference completed", "analysis_id", job.ID, "operation", job.Operation,
				"request_id", summary.RequestID, "model", summary.Model)
		}
		return summary, err
	default:
		return nil, errors.New("unsupported analysis operation")
	}
}

func (w Worker) transcribe(ctx context.Context, job Job, dispatched *bool) (Transcript, error) {
	var result Transcript
	metadata, err := w.Media.Probe(ctx, job.SourcePath)
	duration := time.Duration(job.DurationMS) * time.Millisecond
	offset := time.Duration(job.SourceStartMS) * time.Millisecond
	// A range of a source is cut and encoded chunk by chunk; a material file
	// is the whole MP3.
	ranged := job.SourceStartMS != 0
	if ranged {
		if err != nil || offset < 0 || duration <= 0 || duration > 2*time.Hour || offset+duration > metadata.Duration+500*time.Millisecond {
			return result, errors.New("the range is outside the registered Drive source")
		}
		// Chunks are cut from the source timeline; the range's end is where
		// the source would otherwise end.
		metadata.Duration = duration
	} else if err != nil || metadata.Codec != "mp3" || duration <= 0 || duration > 2*time.Hour ||
		(metadata.Duration-duration).Abs() > 500*time.Millisecond {
		return result, errors.New("MP3 duration does not match the registered Drive segment")
	}

	const window = chunkMS * time.Millisecond
	parts := (duration + window - 1) / window
	var texts []string
	var timestampBytes int
	encodedUntil := time.Duration(0)
	path := job.SourcePath
	if parts > 1 || ranged {
		staging, err := os.MkdirTemp("", "mitsubachi-inference-")
		if err != nil {
			return result, err
		}
		defer os.RemoveAll(staging)
		path = filepath.Join(staging, "chunk.mp3")
	}
	for i := time.Duration(0); i < parts; i++ {
		start := encodedUntil
		if parts > 1 || ranged {
			end := min((i+1)*window, metadata.Duration)
			if i == parts-1 || metadata.Duration-end < 500*time.Millisecond {
				end = metadata.Duration
			}
			if start >= end {
				break
			}
			chunk := audio.Interval{Start: start, End: end}
			if ranged {
				err = w.Media.EncodeMP3(ctx, job.SourcePath, path, audio.Interval{Start: offset + start, End: offset + end}, rangeBitrateKbps)
			} else {
				err = w.Media.CopyMP3(ctx, job.SourcePath, path, chunk)
			}
			if err != nil {
				return result, err
			}
			encodedUntil = end
		}
		mp3, err := readMP3(path)
		if err != nil {
			return result, err
		}
		if err := w.Queue.PermitAnalysis(ctx, job); err != nil {
			return result, err
		}
		chunk, err := w.Gateway.Transcribe(ctx, mp3)
		*dispatched = *dispatched || mayHaveRunInference(err)
		if err != nil {
			return result, err
		}
		if parts > 1 || ranged {
			if err := os.Remove(path); err != nil {
				return result, err
			}
		}
		slog.Info("audio analysis inference completed", "analysis_id", job.ID, "operation", job.Operation,
			"request_id", chunk.RequestID, "model", chunk.Model, "chunk", i+1, "audio_ms", chunk.AudioMS)
		if chunk.RequestID != "" {
			result.RequestIDs = append(result.RequestIDs, chunk.RequestID)
		}
		result.AudioMS += chunk.AudioMS
		result.RequestCount++
		result.Model = chunk.Model
		if result.Language == nil {
			result.Language = chunk.Language
		}
		if text := strings.TrimSpace(chunk.Transcription); text != "" {
			texts = append(texts, text)
		}
		for _, segment := range chunk.Segments {
			startSeconds := segment.Start + start.Seconds()
			endSeconds := min(segment.End+start.Seconds(), duration.Seconds())
			if startSeconds >= 0 && startSeconds < endSeconds && strings.TrimSpace(segment.Text) != "" {
				entry := SpeechSegment{Start: startSeconds, End: endSeconds, Text: segment.Text}
				body, err := json.Marshal(entry)
				if err != nil || len(result.Segments) == 256 || timestampBytes+len(body)+3 > 32<<10 {
					break
				}
				result.Segments = append(result.Segments, entry)
				timestampBytes += len(body) + 1
			}
		}
	}
	result.Transcription = strings.Join(texts, "\n")
	return result, nil
}

func readMP3(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxMP3Bytes {
		return nil, fmt.Errorf("MP3 chunk exceeds the supported size")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxMP3Bytes+1))
	if err != nil || len(data) > maxMP3Bytes {
		return nil, errors.New("could not read a bounded MP3 chunk")
	}
	return data, nil
}
