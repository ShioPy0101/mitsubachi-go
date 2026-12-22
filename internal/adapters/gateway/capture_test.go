package gateway

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
)

func TestOnlyTheDevkitGatewayKeepsTheSentAudio(t *testing.T) {
	production, err := New("https://gateway.example.com", strings.Repeat("a", 64), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := production.CaptureAudio(t.TempDir()); err == nil || production.captureDir != "" {
		t.Fatal("a production worker must not store the audio it sends")
	}
	devkit, err := New("http://127.0.0.1:8787", "", "devkit-token")
	if err != nil {
		t.Fatal(err)
	}
	if err := devkit.CaptureAudio("relative"); err == nil {
		t.Fatal("a relative directory was accepted")
	}
	dir := filepath.Join(t.TempDir(), "sent")
	if err := devkit.CaptureAudio(dir); err != nil {
		t.Fatal(err)
	}

	parts := []transcriptionbatch.Part{{Batch: 6, StartMS: 0, EndMS: 800, SourceStartMS: 200, SourceEndMS: 1000, SourcePath: "/storage/a.mp3"}}
	devkit.capture("batch", []byte("ID3audio"), parts, []transcriptionbatch.Piece{{Text: "東京"}}, "req-1", nil)
	devkit.capture("whisper", []byte("ID3other"), nil, nil, "", errors.New("gateway status 503"))
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	slices.Sort(files)
	if len(files) != 4 {
		t.Fatalf("files %v", files)
	}
	if data, _ := os.ReadFile(files[1]); string(data) != "ID3audio" || !strings.HasSuffix(files[1], "-batch-0001.mp3") {
		t.Fatalf("audio %s %q", files[1], data)
	}
	var record struct {
		RequestID string `json:"gateway_request_id"`
		Error     string `json:"error"`
		Pieces    []struct {
			Text string `json:"text"`
		} `json:"pieces"`
		Parts []struct {
			Batch         int    `json:"batch"`
			SentEndMS     int64  `json:"sent_end_ms"`
			Source        string `json:"source"`
			SourceStartMS int64  `json:"source_start_ms"`
		} `json:"parts"`
	}
	data, _ := os.ReadFile(files[0])
	if err := json.Unmarshal(data, &record); err != nil || record.RequestID != "req-1" || len(record.Parts) != 1 ||
		record.Parts[0].Batch != 6 || len(record.Pieces) != 1 || record.Pieces[0].Text != "東京" || record.Parts[0].SentEndMS != 800 || record.Parts[0].Source != "a.mp3" || record.Parts[0].SourceStartMS != 200 {
		t.Fatalf("record %s", data)
	}
	data, _ = os.ReadFile(files[2])
	if !strings.Contains(string(data), "gateway status 503") {
		t.Fatalf("a failed send keeps its error: %s", data)
	}
}
