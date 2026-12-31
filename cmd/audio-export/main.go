package main

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/ffmpeg"
	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/rubyapi"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
)

var tokenPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

const maxRanges = 5000

type exporter struct {
	registry *rubyapi.Client
	media    ffmpeg.MediaTools
	slots    chan struct{}
}

type countedResponse struct {
	http.ResponseWriter
	bytes int64
}

func (w *countedResponse) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (s exporter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/health" {
		w.WriteHeader(http.StatusOK)
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/internal/audio-exports/")
	if r.Method != http.MethodGet || !tokenPattern.MatchString(token) || token == r.URL.Path {
		http.NotFound(w, r)
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		w.Header().Set("Retry-After", "5")
		http.Error(w, "Audio export is busy", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Minute)
	defer cancel()
	start := time.Now()
	claimCtx, claimCancel := context.WithTimeout(ctx, 5*time.Second)
	manifest, err := s.registry.ClaimAudioExport(claimCtx, token)
	claimCancel()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	meta, err := s.media.Probe(ctx, manifest.SourcePath)
	if err != nil || meta.Channels > 8 || meta.SampleRate > 192000 {
		http.Error(w, "Audio unavailable", http.StatusUnprocessableEntity)
		return
	}
	ranges, total, err := validate(manifest, meta)
	if err != nil {
		http.Error(w, "Invalid audio ranges", http.StatusUnprocessableEntity)
		return
	}
	mix := exportChannels(manifest)
	format := ffmpeg.ExportFormat(mix.Metadata(meta))
	contentType := "audio/mpeg"
	if format == "flac" {
		contentType = "audio/flac"
	} else if format == "wav" {
		contentType = "audio/wav"
	}
	name := strings.Map(func(r rune) rune {
		if r < 32 || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, manifest.Filename) + "-clip." + format
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	output := &countedResponse{ResponseWriter: w}
	err = s.media.Export(ctx, manifest.SourcePath, meta, ranges, manifest.GainDB, mix, output)
	slog.Info("audio export", "job_id", manifest.JobID, "selected_count", manifest.SelectedCount, "range_count", len(ranges), "gain_db", manifest.GainDB, "channel_output", mix.Output, "channel_use", mix.Use, "duration_ms", total.Milliseconds(), "elapsed_ms", time.Since(start).Milliseconds(), "output_bytes", output.bytes, "error", err)
	if err != nil {
		if output.bytes == 0 {
			http.Error(w, "Audio generation failed", http.StatusBadGateway)
		} else {
			panic(http.ErrAbortHandler)
		}
	}
}

func exportChannels(m rubyapi.AudioExport) ffmpeg.ExportChannels {
	return ffmpeg.ExportChannels{Output: m.ChannelOutput, Use: m.ChannelUse}
}

func validate(m rubyapi.AudioExport, meta audio.Metadata) ([]audio.Interval, time.Duration, error) {
	// Up to every material interval of a 5-hour recording (Ruby's limit).
	if !filepath.IsAbs(m.SourcePath) || len(m.Ranges) == 0 || len(m.Ranges) > maxRanges || m.SelectedCount < 1 || m.SelectedCount > maxRanges || m.SourceDurationMS <= 0 || m.SourceDurationMS > 43200000 ||
		math.IsNaN(m.GainDB) || m.GainDB < -30 || m.GainDB > 30 || !exportChannels(m).Valid() {
		return nil, 0, fmt.Errorf("invalid manifest")
	}
	// Source duration is rounded to milliseconds by the recognition worker.
	if delta := meta.Duration - time.Duration(m.SourceDurationMS)*time.Millisecond; delta > time.Second || delta < -time.Second {
		return nil, 0, fmt.Errorf("source duration changed")
	}
	var result []audio.Interval
	var total time.Duration
	var previous int64
	for _, r := range m.Ranges {
		if r[0] < previous || r[1] <= r[0] || r[1] > m.SourceDurationMS {
			return nil, 0, fmt.Errorf("invalid interval")
		}
		previous = r[1]
		start, end := time.Duration(r[0])*time.Millisecond, min(time.Duration(r[1])*time.Millisecond, meta.Duration)
		if end <= start {
			return nil, 0, fmt.Errorf("empty interval")
		}
		result = append(result, audio.Interval{Start: start, End: end})
		total += end - start
	}
	if total > 12*time.Hour {
		return nil, 0, fmt.Errorf("duration limit")
	}
	return result, total, nil
}

func tool(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
func main() {
	socket := os.Getenv("MITSUBACHI_AUDIO_EXPORT_SOCKET")
	if !filepath.IsAbs(socket) {
		slog.Error("export socket must be absolute")
		os.Exit(1)
	}
	registry, err := rubyapi.New(os.Getenv("MITSUBACHI_AI_INTERNAL_SOCKET"))
	if err != nil {
		slog.Error("registry configuration", "error", err)
		os.Exit(1)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		slog.Error("listen", "error", err)
		os.Exit(1)
	}
	defer listener.Close()
	if err = os.Chmod(socket, 0660); err != nil {
		slog.Error("socket permissions", "error", err)
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	srv := http.Server{Handler: exporter{registry: registry, media: ffmpeg.MediaTools{FFmpeg: tool("MEDIA_FFMPEG_PATH", "ffmpeg"), FFprobe: tool("MEDIA_FFPROBE_PATH", "ffprobe")}, slots: make(chan struct{}, 1)}, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 21 * time.Minute, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() { <-ctx.Done(); srv.Close() }()
	if err = srv.Serve(listener); err != nil && err != http.ErrServerClosed {
		slog.Error("export server", "error", err)
		os.Exit(1)
	}
}
