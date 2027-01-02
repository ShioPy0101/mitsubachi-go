package audioanalysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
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
	ID            int64               `json:"id"`
	Operation     string              `json:"operation"`
	Token         string              `json:"lease_token"`
	SourcePath    string              `json:"source_path"`
	DurationMS    int64               `json:"duration_ms"`
	AudioSpeed    audio.PlaybackSpeed `json:"audio_speed"`
	Transcription string              `json:"transcription"`
	Segments      []SpeechSegment     `json:"segments,omitempty"`
	// SourceStartMS is where the segment starts in SourcePath. A segment of a
	// job that keeps its source is a range of that source; a material file
	// starts at 0.
	SourceStartMS    int64 `json:"source_start_ms"`
	SourceIsOriginal bool  `json:"source_is_original,omitempty"`
	// RecognitionRanges are the parts of the segment sent for recognition,
	// in ms from the segment's start. Without them the whole segment is sent.
	RecognitionRanges [][2]int64 `json:"recognition_ranges,omitempty"`
	// Partial is what an earlier run of this transcription obtained before
	// it had to wait for a quota: the requests it lists as done were
	// answered and are not sent again.
	Partial *Transcript `json:"partial_result,omitempty"`
}

type SpeechSegment struct {
	Start        float64    `json:"start"`
	End          float64    `json:"end"`
	Text         string     `json:"text"`
	SourceRanges [][2]int64 `json:"source_ranges,omitempty"`
	Estimated    bool       `json:"estimated,omitempty"`
}

type Transcript struct {
	audio.PlaybackMetrics
	TimedSpansComplete bool            `json:"timed_spans_complete,omitempty"`
	RequestID          string          `json:"-"`
	RequestIDs         []string        `json:"gateway_request_ids,omitempty"`
	Transcription      string          `json:"transcription"`
	Language           *string         `json:"language"`
	Model              string          `json:"model"`
	AudioMS            int64           `json:"audio_ms"`
	RequestCount       int             `json:"request_count"`
	Segments           []SpeechSegment `json:"segments,omitempty"`
	// Chunks is the number of requests the transcription is sent in;
	// ChunksDone how many of them, in order, were answered.
	Chunks     int `json:"chunks,omitempty"`
	ChunksDone int `json:"chunks_done,omitempty"`
	// SentAudioMS is the audio of the requests that reached (or may have
	// reached) the provider, as cut here; PrepareMS the time spent cutting
	// it and TranscribeMS the Gateway calls.
	SentAudioMS  int64 `json:"sent_audio_ms"`
	PrepareMS    int64 `json:"prepare_ms"`
	TranscribeMS int64 `json:"transcribe_ms"`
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
}

type ProviderPost struct {
	Destination       string          `json:"destination"`
	SentAt            time.Time       `json:"sent_at"`
	GatewayRequestID  string          `json:"gateway_request_id"`
	ProviderRequestID string          `json:"provider_request_id,omitempty"`
	Status            *int            `json:"status"`
	Body              json.RawMessage `json:"body"`
	// RespondedAt and Response are only passed on to be recorded: when the
	// answer arrived, and an HTTP 2xx answer not kept elsewhere, as received.
	// ResponseOmitted says why such an answer is not here.
	RespondedAt     string `json:"responded_at,omitempty"`
	Response        string `json:"response,omitempty"`
	ResponseOmitted string `json:"response_omitted,omitempty"`
	// What became of this one call. A Gateway request may make several, and
	// may succeed although a call did not, so it is not the request's result.
	Verdict             string          `json:"verdict,omitempty"`
	FailureCode         string          `json:"failure_code,omitempty"`
	Validation          json.RawMessage `json:"validation,omitempty"`
	ProviderState       string          `json:"provider_state,omitempty"`
	ProviderStateAbsent bool            `json:"provider_state_absent,omitempty"`
	InputTokens         *int            `json:"input_tokens,omitempty"`
	OutputTokens        *int            `json:"output_tokens,omitempty"`
}

type Failure struct {
	audio.PlaybackMetrics
	LimitScope     string         `json:"limit_scope,omitempty"`
	LimitPeriod    string         `json:"limit_period,omitempty"`
	LimitUnit      string         `json:"limit_unit,omitempty"`
	LimitRequested int            `json:"limit_requested,omitempty"`
	LimitMaximum   *int           `json:"limit_maximum,omitempty"`
	LimitUsed      *int           `json:"limit_used,omitempty"`
	ProviderPosts  []ProviderPost `json:"provider_posts,omitempty"`
	// Computations is what the Gateway worked out itself, for the audit log.
	// It is recorded apart from the failure, and is not part of it.
	Computations []Computation `json:"-"`
	Source       string        `json:"failure_source"`
	Code         string        `json:"failure_code"`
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
	// SentAudioMS is the audio a failed transcription had already sent.
	SentAudioMS int64 `json:"sent_audio_ms,omitempty"`
	// ProviderResponse is the provider's HTTP 2xx answer as received, when it
	// could not be used. It is kept, never asked for again.
	ProviderResponse string `json:"provider_response,omitempty"`
	// Validation says which check of the Gateway refused that answer.
	Validation json.RawMessage `json:"validation,omitempty"`
	// Exchange is what is known of the provider request (see Exchange). It is
	// recorded with a transcription request, not with the failure.
	Exchange *Exchange `json:"-"`
	// Result is what the worker had obtained when the work failed after the
	// provider answered: a result Ruby refused to save, or the answers to the
	// requests before the one that failed. It is kept, never asked for again.
	Result any `json:"result,omitempty"`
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
	// EncodeRangesMP3 joins the ranges of source, in order and without gaps,
	// into one MP3 of recognition audio (16 kHz mono, compressed).
	EncodeRangesMP3(ctx context.Context, source, destination string, ranges []audio.Interval, bitrateKbps int, speed audio.PlaybackSpeed) (int64, error)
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
		// The provider answered: what it answered is kept with the failure,
		// never asked for again.
		failure.Result = result
	} else if transcript, ok := result.(Transcript); ok && transcript.RequestCount > 0 {
		// The requests before the one that failed were answered: keep them.
		failure.Result = transcript
	}
	var gatewayError *GatewayError
	var allocation *AllocationWait
	if errors.As(runErr, &gatewayError) {
		// A quota wait carries its recovery time. Ruby keeps the analysis
		// queued until then instead of failing it.
		kept := failure.Result
		failure = Classify(gatewayError.Failure, runErr, time.Now())
		failure.Result = kept
	} else if errors.As(runErr, &allocation) {
		retryAt, _ := QuotaWait(runErr, time.Now())
		failure = AllocationFailure(retryAt)
	}
	if runErr == nil {
		slog.Info("audio analysis completed", "analysis_id", job.ID, "operation", job.Operation,
			"elapsed_ms", time.Since(started).Milliseconds())
		return true, nil
	}
	if transcript, ok := result.(Transcript); ok {
		failure.SentAudioMS = transcript.SentAudioMS
		failure.PlaybackMetrics = transcript.PlaybackMetrics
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
	speed := job.AudioSpeed
	if !speed.Valid() {
		return result, errors.New("invalid recognition playback speed")
	}
	metadata, err := w.Media.Probe(ctx, job.SourcePath)
	duration := time.Duration(job.DurationMS) * time.Millisecond
	offset := time.Duration(job.SourceStartMS) * time.Millisecond
	// A range of a source is cut and encoded chunk by chunk; a material file
	// is the whole MP3.
	ranged := job.SourceIsOriginal || job.SourceStartMS != 0
	if ranged {
		if err != nil || offset < 0 || duration <= 0 || duration > 2*time.Hour || offset+duration > metadata.Duration+500*time.Millisecond {
			return result, errors.New("the range is outside the registered Drive source")
		}
	} else if err != nil || metadata.Codec != "mp3" || duration <= 0 || duration > 2*time.Hour ||
		(metadata.Duration-duration).Abs() > 500*time.Millisecond {
		return result, errors.New("MP3 duration does not match the registered Drive segment")
	}

	const window = chunkMS * time.Millisecond
	recognition, err := job.recognition(duration)
	if err != nil {
		return result, err
	}
	chunks := planChunks(recognition, duration, window)
	// Every request is recognition audio: its ranges cut (and joined) from
	// the source or the material, compressed and encoded into a temporary
	// MP3. A material file is never sent as it is.
	var texts []string
	resumed := 0
	if partial := job.Partial; partial != nil && partial.Chunks == len(chunks) && partial.ChunksDone > 0 && partial.ChunksDone < len(chunks) {
		// The requests an earlier run had answered are kept, not sent again.
		result, resumed = *partial, partial.ChunksDone
		if result.Transcription != "" {
			texts = []string{result.Transcription}
		}
	}
	result.Chunks = len(chunks)
	staging, err := os.MkdirTemp("", "mitsubachi-inference-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(staging)
	path := filepath.Join(staging, "chunk.mp3")
	for i, pieces := range chunks {
		if i < resumed {
			continue
		}
		preparing := time.Now()
		var originalMS int64
		for _, piece := range pieces {
			originalMS += (piece.End - piece.Start).Milliseconds()
		}
		inSource := make([]audio.Interval, len(pieces))
		for j, piece := range pieces {
			inSource[j] = audio.Interval{Start: offset + piece.Start, End: offset + piece.End}
		}
		sentMS, err := w.Media.EncodeRangesMP3(ctx, job.SourcePath, path, inSource, rangeBitrateKbps, speed)
		if err != nil {
			return result, err
		}
		mp3, err := readMP3(path)
		result.PrepareMS += time.Since(preparing).Milliseconds()
		if err != nil {
			return result, err
		}
		if err := w.Queue.PermitAnalysis(ctx, job); err != nil {
			return result, err
		}
		transcribing := time.Now()
		chunk, err := w.Gateway.Transcribe(ctx, mp3)
		result.TranscribeMS += time.Since(transcribing).Milliseconds()
		if mayHaveRunInference(err) {
			result.SentAudioMS += sentMS
			result.PlaybackMetrics.Add(speed, originalMS, sentMS)
		}
		*dispatched = *dispatched || mayHaveRunInference(err)
		if err != nil {
			return result, err
		}
		if err := os.Remove(path); err != nil {
			return result, err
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
			// Kept as it grows, so a later request that fails does not lose it.
			result.Transcription = strings.Join(texts, "\n")
		}
		for _, segment := range chunk.Segments {
			// Times in the request are mapped back to the segment's timeline.
			start := audio.ScaleMS(min(max(int64(math.Round(segment.Start*1000)), 0), sentMS), originalMS, sentMS)
			end := audio.ScaleMS(min(max(int64(math.Round(segment.End*1000)), 0), sentMS), originalMS, sentMS)
			ranges := requestSourceRanges(pieces, offset, start, end)
			if len(ranges) > 0 && strings.TrimSpace(segment.Text) != "" {
				startSeconds := float64(ranges[0][0]-job.SourceStartMS) / 1000
				endSeconds := float64(ranges[len(ranges)-1][1]-job.SourceStartMS) / 1000
				result.Segments = append(result.Segments, SpeechSegment{Start: startSeconds, End: endSeconds, Text: segment.Text, SourceRanges: ranges, Estimated: segment.Estimated})
			}
		}
		result.ChunksDone = i + 1
	}
	result.Transcription = strings.Join(texts, "\n")
	result.TimedSpansComplete = true
	return result, nil
}

// recognition returns the segment's recognition ranges, or nil to send the
// whole segment. Ranges that are not ordered inside the segment are refused.
func (job Job) recognition(duration time.Duration) ([]audio.Interval, error) {
	if len(job.RecognitionRanges) == 0 {
		return nil, nil
	}
	ranges := make([]audio.Interval, 0, len(job.RecognitionRanges))
	cursor := time.Duration(0)
	for _, value := range job.RecognitionRanges {
		interval := audio.Interval{Start: time.Duration(value[0]) * time.Millisecond, End: time.Duration(value[1]) * time.Millisecond}
		if interval.Start < cursor || interval.End <= interval.Start || interval.End > duration {
			return nil, errors.New("the recognition ranges are outside the registered segment")
		}
		ranges = append(ranges, interval)
		cursor = interval.End
	}
	return ranges, nil
}

// planChunks divides what is sent into requests of at most window audio. The
// whole segment (ranges nil) is cut every window, keeping a short tail in the
// last request; ranges are packed in order, and a range longer than the room
// left is split.
func planChunks(ranges []audio.Interval, duration, window time.Duration) [][]audio.Interval {
	var chunks [][]audio.Interval
	if ranges == nil {
		for start := time.Duration(0); start < duration; start += window {
			end := min(start+window, duration)
			if duration-end < 500*time.Millisecond {
				end = duration
			}
			chunks = append(chunks, []audio.Interval{{Start: start, End: end}})
			if end == duration {
				break
			}
		}
		return chunks
	}
	var current []audio.Interval
	var length time.Duration
	for _, interval := range ranges {
		for interval.Start < interval.End {
			piece := audio.Interval{Start: interval.Start, End: min(interval.End, interval.Start+window-length)}
			current = append(current, piece)
			length += piece.End - piece.Start
			interval.Start = piece.End
			if length == window {
				chunks = append(chunks, current)
				current, length = nil, 0
			}
		}
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	return chunks
}

// segmentTime maps seconds into a request made of pieces back to the
// segment's timeline.
func segmentTime(pieces []audio.Interval, seconds float64) time.Duration {
	at := time.Duration(max(seconds, 0) * float64(time.Second))
	for _, piece := range pieces {
		if length := piece.End - piece.Start; at <= length {
			return piece.Start + at
		} else {
			at -= length
		}
	}
	return pieces[len(pieces)-1].End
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
