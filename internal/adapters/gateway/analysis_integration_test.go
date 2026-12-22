package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

func TestGateway拒否とチャンク処理結果を利用枠の判定に渡す(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		duration   time.Duration
		firstOK    bool
		status     int
		body       string
		dispatched bool
	}{
		{"最初のチャンクで認証拒否", 110 * time.Second, false, 401, `{"error":"authentication_required"}`, false},
		{"一部処理後の認証拒否", 110 * time.Second, true, 403, `{"error":"source_ip_forbidden"}`, true},
		{"認証設定不足", 20 * time.Second, false, 503, `{"error":"gateway_auth_unavailable"}`, false},
		{"Gatewayが実行前に返したか不明な403", 110 * time.Second, false, 403, "edge denial", true},
		{"実行の有無が不明な通信切断", 110 * time.Second, false, 0, "", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			token := strings.Repeat("ab", 32)
			client, err := New("https://gateway.example", token, "")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				io.Copy(io.Discard, req.Body)
				req.Body.Close()
				if scenario.firstOK && calls == 1 {
					return response(200, `{"transcription":"テスト","duration_ms":55000,"model":"mock"}`), nil
				}
				if scenario.status == 0 {
					return nil, errors.New("interrupted")
				}
				return response(scenario.status, scenario.body), nil
			})
			file := filepath.Join(t.TempDir(), "source.mp3")
			if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			queue := &analysisQueue{job: audioanalysis.Job{
				ID: 1, Operation: "transcription", SourcePath: file, DurationMS: scenario.duration.Milliseconds(),
			}}
			worker := audioanalysis.Worker{Queue: queue, Gateway: client, Media: mockChunks{scenario.duration}}
			claimed, err := worker.RunOne(t.Context())
			if !claimed || err == nil || queue.failureCount != 1 || queue.dispatched != scenario.dispatched {
				t.Fatalf("claimed=%v err=%v failures=%d dispatched=%v", claimed, err, queue.failureCount, queue.dispatched)
			}
			wantCalls := 1
			if scenario.firstOK {
				wantCalls++
			}
			wantCode := "gateway_authentication_failed"
			if scenario.status == 0 {
				wantCode = "connection_failed"
			}
			if calls != wantCalls || queue.permits != wantCalls ||
				queue.failure.Source != "gateway" || queue.failure.Code != wantCode ||
				queue.failure.GatewayStatus != scenario.status {
				t.Fatalf("calls=%d permits=%d failure=%+v", calls, queue.permits, queue.failure)
			}
			wire, err := json.Marshal(queue.failure)
			if err != nil || strings.Contains(string(wire), token) {
				t.Fatal("failure data must omit credentials")
			}
		})
	}
}

type analysisQueue struct {
	job          audioanalysis.Job
	permits      int
	failureCount int
	dispatched   bool
	failure      audioanalysis.Failure
}

func (q *analysisQueue) ClaimAnalysis(context.Context) (*audioanalysis.Job, error) {
	return &q.job, nil
}

func (q *analysisQueue) PermitAnalysis(context.Context, audioanalysis.Job) error {
	q.permits++
	return nil
}

func (q *analysisQueue) CompleteAnalysis(context.Context, audioanalysis.Job, any) error {
	return errors.New("unexpected completion")
}

func (q *analysisQueue) FailAnalysis(_ context.Context, _ audioanalysis.Job, dispatched bool, failure audioanalysis.Failure) error {
	q.failureCount++
	q.dispatched, q.failure = dispatched, failure
	return nil
}

type mockChunks struct{ duration time.Duration }

func (m mockChunks) Probe(context.Context, string) (audio.Metadata, error) {
	return audio.Metadata{Duration: m.duration, Codec: "mp3"}, nil
}

func (m mockChunks) CopyMP3(_ context.Context, _, destination string, _ audio.Interval) error {
	return os.WriteFile(destination, []byte("chunk"), 0600)
}

func (m mockChunks) EncodeRangesMP3(_ context.Context, _, destination string, ranges []audio.Interval, _ int, speed audio.PlaybackSpeed, _ float64) (int64, error) {
	var duration int64
	for _, span := range ranges {
		duration += (span.End - span.Start).Milliseconds()
	}
	return speed.SentMS(duration), os.WriteFile(destination, []byte("chunk"), 0600)
}
