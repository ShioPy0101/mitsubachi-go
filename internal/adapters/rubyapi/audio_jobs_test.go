package rubyapi

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiojobs"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestClaimUsesRubyAuthorizationWithoutMembershipFlags(t *testing.T) {
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/internal/ai/v1/audio_jobs/claim" || req.Body != nil {
			t.Fatalf("unexpected claim request: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":null}`))}, nil
	})}}
	job, err := client.Claim(t.Context())
	if err != nil || job != nil {
		t.Fatalf("Ruby returned no authorized lease, got job %+v and error %v", job, err)
	}
}

func TestGeneratingPropagatesRevokedRubyLease(t *testing.T) {
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/internal/ai/v1/audio_jobs/12/generating" || req.Header.Get("X-AI-Lease") != "lease" {
			t.Fatalf("unexpected request: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(strings.NewReader(`{"error":"job_unavailable"}`))}, nil
	})}}
	err := client.Generating(t.Context(), audiojobs.Job{ID: 12, Token: "lease"})
	if denied, ok := err.(jobHTTPError); !ok || denied.status != http.StatusConflict {
		t.Fatalf("expired or unauthorized lease must stop processing, got %v", err)
	}
}

func TestCompleteStreamsOnlyTheGeneratedSegments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "segment_001.mp3")
	if err := os.WriteFile(path, []byte("generated mp3"), 0600); err != nil {
		t.Fatal(err)
	}
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/internal/ai/v1/audio_jobs/12/complete" || req.Header.Get("X-AI-Lease") != "lease" || req.ContentLength <= 0 {
			t.Fatalf("invalid completion request: %s length %d", req.URL, req.ContentLength)
		}
		reader, err := req.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		want := []struct{ field, value string }{{"intervals", "[[100,500]]"}, {"recognition", "[[[50,200],[300,400]]]"}, {"files[]", "generated mp3"}}
		for _, part := range want {
			current, err := reader.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			val, err := io.ReadAll(current)
			if err != nil || current.FormName() != part.field || string(val) != part.value {
				t.Fatalf("unexpected multipart part %q: %q, %v", current.FormName(), val, err)
			}
		}
		if _, err := reader.NextPart(); err != io.EOF {
			t.Fatalf("unexpected extra part: %v", err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	segments := []audiosplit.Segment{{Path: path, Interval: audio.Interval{Start: 100 * time.Millisecond, End: 500 * time.Millisecond},
		Recognition: []audio.Interval{{Start: 50 * time.Millisecond, End: 200 * time.Millisecond}, {Start: 300 * time.Millisecond, End: 400 * time.Millisecond}}}}
	if err := client.Complete(t.Context(), audiojobs.Job{ID: 12, Token: "lease"}, nil, segments); err != nil {
		t.Fatal(err)
	}
}

func TestClaimReadsWhereAnEarlierSplitStopped(t *testing.T) {
	reply := func(body string) *Client {
		return &Client{http: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
	}
	job, err := reply(`{"data":{"id":7,"lease_token":"t","split_options":{"maximum_segments":1000},"published_segments":60,"published_until_ms":178000}}`).Claim(t.Context())
	if err != nil || job.Published == nil || *job.Published != (audiojobs.Published{Segments: 60, UntilMS: 178_000}) || job.SplitOptions.MaximumSegments != 1000 {
		t.Fatalf("job %+v, error %v", job, err)
	}
	job, err = reply(`{"data":{"id":7,"lease_token":"t"}}`).Claim(t.Context())
	if err != nil || job.Published != nil {
		t.Fatalf("an older Ruby takes no parts: %+v, error %v", job, err)
	}
}

func TestAppendSendsTheOffsetBeforeThePart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "segment_0051.mp3")
	if err := os.WriteFile(path, []byte("generated mp3"), 0600); err != nil {
		t.Fatal(err)
	}
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/internal/ai/v1/audio_jobs/12/segments" || req.Header.Get("X-AI-Lease") != "lease" {
			t.Fatalf("invalid part request: %s", req.URL)
		}
		reader, err := req.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []struct{ field, value string }{{"offset", "50"}, {"intervals", "[[1000,2000]]"}, {"recognition", "[[]]"}, {"files[]", "generated mp3"}} {
			part, err := reader.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			value, _ := io.ReadAll(part)
			if part.FormName() != want.field || string(value) != want.value {
				t.Fatalf("part %q: %q", part.FormName(), value)
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	segments := []audiosplit.Segment{{Path: path, Interval: audio.Interval{Start: time.Second, End: 2 * time.Second}}}
	if err := client.Append(t.Context(), audiojobs.Job{ID: 12, Token: "lease"}, 50, segments); err != nil {
		t.Fatal(err)
	}
}

func TestRangesOfASourceAreSentWithoutFiles(t *testing.T) {
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		reader, err := req.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		var fields []string
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			fields = append(fields, part.FormName())
		}
		if strings.Join(fields, ",") != "offset,intervals,recognition" {
			t.Fatalf("fields %v", fields)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	segments := []audiosplit.Segment{{Interval: audio.Interval{Start: time.Second, End: 2 * time.Second},
		Recognition: []audio.Interval{{End: time.Second}}}}
	offset := 0
	if err := client.Complete(t.Context(), audiojobs.Job{ID: 12, Token: "lease"}, &offset, segments); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyTheCompletionCarriesTheSplitMetrics(t *testing.T) {
	var fields [][]string
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		reader, err := req.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, part.FormName())
			if part.FormName() == "metrics" {
				body, _ := io.ReadAll(part)
				if string(body) != `{"source_duration_ms":90000,"detection":"browser_vad","detect_ms":12,"encode_ms":0}` {
					t.Fatalf("metrics %s", body)
				}
			}
		}
		fields = append(fields, names)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	job := audiojobs.Job{ID: 12, Token: "lease", Metrics: &audiojobs.SplitMetrics{SourceDurationMS: 90_000, Detection: "browser_vad", DetectMS: 12}}
	segments := []audiosplit.Segment{{Interval: audio.Interval{Start: time.Second, End: 2 * time.Second}}}
	if err := client.Append(t.Context(), job, 0, segments); err != nil {
		t.Fatal(err)
	}
	offset := 1
	if err := client.Complete(t.Context(), job, &offset, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(fields[0], ","), "metrics") || !strings.Contains(strings.Join(fields[1], ","), "metrics") {
		t.Fatalf("fields %v", fields)
	}
}

func TestTheCompletionCarriesThePlannedTranscriptionRequests(t *testing.T) {
	var batches []string
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		reader, err := req.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if part.FormName() == "transcription_batches" {
				body, _ := io.ReadAll(part)
				batches = append(batches, string(body))
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	job := audiojobs.Job{ID: 12, Token: "lease", Batches: []audio.RecognitionBatch{{DurationMS: 500,
		Parts: []audio.RecognitionPart{{StartMS: 0, EndMS: 500, SourceStartMS: 4000, SourceEndMS: 4500}}}}}
	offset := 0
	if err := client.Complete(t.Context(), job, &offset, nil); err != nil {
		t.Fatal(err)
	}
	job.Batches = []audio.RecognitionBatch{}
	if err := client.Complete(t.Context(), job, &offset, nil); err != nil {
		t.Fatal(err)
	}
	job.Batches = nil
	if err := client.Complete(t.Context(), job, &offset, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{`[{"duration_ms":500,"parts":[{"start_ms":0,"end_ms":500,"source_start_ms":4000,"source_end_ms":4500}]}]`, `[]`}
	if strings.Join(batches, "|") != strings.Join(want, "|") {
		t.Fatalf("batches %v", batches)
	}
}

func TestEveryPartCarriesTheNormalizationGain(t *testing.T) {
	var gains []string
	client := &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		reader, err := req.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		gain := "none"
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if part.FormName() == "volume_gain_db" {
				body, _ := io.ReadAll(part)
				gain = string(body)
			}
		}
		gains = append(gains, gain)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	value := 12.0
	job := audiojobs.Job{ID: 12, Token: "lease", GainDB: &value}
	segments := []audiosplit.Segment{{Interval: audio.Interval{Start: time.Second, End: 2 * time.Second}}}
	if err := client.Append(t.Context(), job, 0, segments); err != nil {
		t.Fatal(err)
	}
	offset := 1
	if err := client.Complete(t.Context(), job, &offset, nil); err != nil {
		t.Fatal(err)
	}
	job.GainDB = nil
	if err := client.Complete(t.Context(), job, nil, segments); err != nil {
		t.Fatal(err)
	}
	if strings.Join(gains, ",") != "12.0,12.0,none" {
		t.Fatalf("gains %v", gains)
	}
}
