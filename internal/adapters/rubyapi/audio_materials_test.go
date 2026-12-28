package rubyapi

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiojobs"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

func answering(status int, body string, seen func(*http.Request)) *Client {
	return &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if seen != nil {
			seen(req)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
}

func TestClaimMaterialsReadsWhatIsLeftToDecide(t *testing.T) {
	job, err := answering(200, `{"data":{"id":7,"lease_token":"t","source_path":"/a.mp3","bitrate_kbps":128,
		"boundaries":[{"id":2,"left":"次は","right":"鶴橋","before":null,"after":"です","silence_ms":900,"uncertain_times":true}]}}`, nil).ClaimMaterials(t.Context())
	if err != nil || job.Settled != nil || job.BitrateKbps != 128 || len(job.Boundaries) != 1 || *job.Boundaries[0].After != "です" || !job.Boundaries[0].UncertainTimes {
		t.Fatalf("%+v %v", job, err)
	}
	job, err = answering(200, `{"data":{"id":7,"lease_token":"t","intervals":[[0,6000],[9000,11000]],"published_segments":1}}`, nil).ClaimMaterials(t.Context())
	if err != nil || job.Settled == nil || job.Settled.Published != 1 || job.Settled.Intervals[1] != (audio.Interval{Start: 9 * time.Second, End: 11 * time.Second}) {
		t.Fatalf("%+v %v", job, err)
	}
	// A Ruby from before candidates has no such route: there is no work, not an error.
	for status, body := range map[int]string{200: `{"data":null}`, 404: `{"error":"not_found"}`} {
		if job, err := answering(status, body, nil).ClaimMaterials(t.Context()); job != nil || err != nil {
			t.Fatalf("HTTP %d: %+v %v", status, job, err)
		}
	}
	if _, err := answering(500, `{}`, nil).ClaimMaterials(t.Context()); err == nil {
		t.Fatal("a failing Ruby is an error")
	}
}

func TestSettleBoundariesPassesTheAnswerOn(t *testing.T) {
	var body map[string]any
	client := answering(200, `{"data":{"intervals":[[0,6000]],"published_segments":0}}`, func(req *http.Request) {
		if req.URL.Path != "/internal/ai/v1/audio_materials/7/boundaries" || req.Header.Get("X-AI-Lease") != "t" || req.ContentLength <= 0 {
			t.Fatalf("request %s", req.URL)
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
	})
	job := audiojobs.MaterialJob{ID: 7, Token: "t"}
	settled, err := client.SettleBoundaries(t.Context(), job, audiojobs.BoundaryAnswer{Decisions: json.RawMessage(`[{"id":2,"outcome":"merge"}]`), Model: "gemini-decision-2"})
	if err != nil || len(settled.Intervals) != 1 || body["model"] != "gemini-decision-2" || len(body["decisions"].([]any)) != 1 || body["failure"] != nil {
		t.Fatalf("%+v %v %v", settled, body, err)
	}
	if _, err := client.SettleBoundaries(t.Context(), job, audiojobs.BoundaryAnswer{Failure: &audioanalysis.Failure{Source: "gateway", Code: "quota_rpd"}}); err != nil ||
		body["failure"].(map[string]any)["failure_code"] != "quota_rpd" {
		t.Fatalf("%v %v", body, err)
	}
}

func TestPublishMaterialsSendsFilesWithTheirIntervals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "segment_0002.mp3")
	if err := os.WriteFile(path, []byte("generated mp3"), 0600); err != nil {
		t.Fatal(err)
	}
	var target string
	var fields map[string][]string
	client := answering(200, `{"data":null}`, func(req *http.Request) {
		target = req.URL.Path
		if err := req.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		fields = req.MultipartForm.Value
		if len(req.MultipartForm.File["files[]"]) != 1 {
			t.Fatal("the file is missing")
		}
	})
	segments := []audiosplit.Segment{{Path: path, Interval: audio.Interval{Start: 9 * time.Second, End: 11 * time.Second}}}
	job := audiojobs.MaterialJob{ID: 7, Token: "t"}
	if err := client.PublishMaterials(t.Context(), job, 1, segments, false, 0); err != nil || target != "/internal/ai/v1/audio_materials/7/segments" ||
		fields["offset"][0] != "1" || fields["intervals"][0] != "[[9000,11000]]" || fields["metrics"] != nil {
		t.Fatalf("%s %v %v", target, fields, err)
	}
	if err := client.PublishMaterials(t.Context(), job, 1, segments, true, 42); err != nil || target != "/internal/ai/v1/audio_materials/7/complete" ||
		fields["metrics"][0] != `{"encode_ms":42}` {
		t.Fatalf("%s %v %v", target, fields, err)
	}
}

func TestCandidatesAreSentWithoutFilesAndSaySo(t *testing.T) {
	var fields map[string][]string
	client := answering(200, `{"data":null}`, func(req *http.Request) {
		if err := req.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		if fields = req.MultipartForm.Value; len(req.MultipartForm.File) != 0 {
			t.Fatal("a candidate has no file")
		}
	})
	segments := []audiosplit.Segment{{Interval: audio.Interval{End: time.Second}}}
	if err := client.Append(t.Context(), audiojobs.Job{ID: 7, Deferred: true}, 0, segments); err != nil || fields["deferred"][0] != "true" {
		t.Fatalf("%v %v", fields, err)
	}
}
