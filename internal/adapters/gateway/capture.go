package gateway

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
)

// CaptureAudio keeps a copy of every audio file sent for transcription in
// dir, so that what the AI actually heard can be listened to. Only the
// DevKit's loopback Gateway allows it: a production worker never stores the
// audio it sends.
func (c *Client) CaptureAudio(dir string) error {
	if !c.devkit {
		return fmt.Errorf("audio capture is only for the DevKit gateway")
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("audio capture directory must be absolute")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	c.captureDir = dir
	return nil
}

var captureCount atomic.Int64

// capturedPart is where a part is in the sent audio and in its source.
type capturedPart struct {
	Batch         int    `json:"batch"`
	SentStartMS   int64  `json:"sent_start_ms"`
	SentEndMS     int64  `json:"sent_end_ms"`
	Source        string `json:"source"`
	SourceStartMS int64  `json:"source_start_ms"`
	SourceEndMS   int64  `json:"source_end_ms"`
}

// capture writes data as <time>-<kind>-<n>.mp3 and, beside it, a JSON file
// with the request's outcome and, for a batch, its parts. Failing to write
// only logs: capture never changes what is sent.
func (c *Client) capture(kind string, data []byte, parts []transcriptionbatch.Part, pieces []transcriptionbatch.Piece, requestID string, sendErr error) {
	if c.captureDir == "" {
		return
	}
	name := fmt.Sprintf("%s-%s-%04d", time.Now().UTC().Format("20060102T150405.000Z"), kind, captureCount.Add(1))
	record := struct {
		Kind      string         `json:"kind"`
		RequestID string         `json:"gateway_request_id,omitempty"`
		Error     string         `json:"error,omitempty"`
		Bytes     int            `json:"bytes"`
		Parts     []capturedPart `json:"parts,omitempty"`
		// The provider's pieces as the Gateway passed them on: local
		// debugging only, like the audio beside them.
		Pieces []transcriptionbatch.Piece `json:"pieces,omitempty"`
	}{Kind: kind, RequestID: requestID, Bytes: len(data), Pieces: pieces}
	if sendErr != nil {
		record.Error = sendErr.Error()
	}
	for _, part := range parts {
		record.Parts = append(record.Parts, capturedPart{Batch: part.Batch, SentStartMS: part.StartMS, SentEndMS: part.EndMS,
			Source: filepath.Base(part.SourcePath), SourceStartMS: part.SourceStartMS, SourceEndMS: part.SourceEndMS})
	}
	meta, _ := json.MarshalIndent(record, "", "  ")
	for path, content := range map[string][]byte{name + ".mp3": data, name + ".json": meta} {
		if err := os.WriteFile(filepath.Join(c.captureDir, path), content, 0o600); err != nil {
			slog.Warn("could not capture sent audio", "error", err)
			return
		}
	}
}
