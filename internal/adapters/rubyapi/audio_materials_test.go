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

func answering(status int, body string, seen func(*http.Request)) *Client {
	return &Client{http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if seen != nil {
			seen(req)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
}

func TestClaimMaterialsReadsTheSettledIntervals(t *testing.T) {
	job, err := answering(200, `{"data":{"id":7,"lease_token":"t","source_path":"/a.mp3","bitrate_kbps":128,"intervals":[[0,6000],[9000,11000]],"published_segments":1}}`, nil).ClaimMaterials(t.Context())
	if err != nil || job.BitrateKbps != 128 || job.Published != 1 || len(job.Intervals) != 2 || job.Intervals[1] != (audio.Interval{Start: 9 * time.Second, End: 11 * time.Second}) {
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
	segments := []audiosplit.Segment{{Interval: audio.Interval{End: time.Second}},
		{Interval: audio.Interval{Start: 3 * time.Second, End: 4 * time.Second}, Cut: &audio.Cut{Silence: 2300 * time.Millisecond, MayContinue: true}},
		{Interval: audio.Interval{Start: 9 * time.Second, End: 10 * time.Second}, Cut: &audio.Cut{Silence: 5300 * time.Millisecond}}}
	if err := client.Append(t.Context(), audiojobs.Job{ID: 7, Deferred: true}, 0, segments); err != nil || fields["deferred"][0] != "true" ||
		fields["cuts"][0] != `[null,{"may_continue":true,"silence_ms":2300},{"may_continue":false,"silence_ms":5300}]` {
		t.Fatalf("%v %v", fields, err)
	}
}
