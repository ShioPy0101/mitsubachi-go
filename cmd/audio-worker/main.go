package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/collectiondb"
	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/ffmpeg"
	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/gateway"
	"github.com/ShioPy0101/mitsubachi-go/internal/adapters/rubyapi"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiojobs"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/audiosplit"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/collectionreview"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/transcriptionbatch"
	"github.com/ShioPy0101/mitsubachi-go/internal/domain/audio"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	migrateOnly := flag.Bool("migrate-only", false, "apply audio database migrations and exit")
	flag.Parse()
	if flag.NArg() != 0 {
		log.Fatal("unexpected audio-worker arguments")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *migrateOnly {
		databaseURL := os.Getenv("MITSUBACHI_AI_DATABASE_URL")
		if databaseURL == "" {
			log.Fatal("AI audio database configuration is required")
		}
		pool := migrateCollectionStore(ctx, databaseURL)
		pool.Close()
		return
	}

	registry, err := rubyapi.New(os.Getenv("MITSUBACHI_AI_INTERNAL_SOCKET"))
	if err != nil {
		log.Fatal(err)
	}
	media := ffmpeg.MediaTools{
		FFmpeg:  mediaTool("MEDIA_FFMPEG_PATH", "ffmpeg"),
		FFprobe: mediaTool("MEDIA_FFPROBE_PATH", "ffprobe"),
	}
	analysis := audioanalysis.Worker{Queue: registry, Media: media}
	review := collectionreview.Worker{Files: registry}
	var inferenceGateway *gateway.Client
	if origin := os.Getenv("MITSUBACHI_AI_GATEWAY_URL"); origin != "" {
		client, err := gateway.New(origin, os.Getenv("MITSUBACHI_AI_GATEWAY_TOKEN"), os.Getenv("DEVKIT_GATEWAY_TOKEN"))
		// DevKit only: keep the audio sent for transcription to listen to it.
		if dir := os.Getenv("MITSUBACHI_AI_CAPTURE_AUDIO_DIR"); err == nil && dir != "" {
			if captureErr := client.CaptureAudio(dir); captureErr != nil {
				log.Fatalf("MITSUBACHI_AI_CAPTURE_AUDIO_DIR: %v", captureErr)
			}
			log.Printf("keeping the audio sent for transcription in %s", dir)
		}
		if err != nil {
			log.Fatal(err)
		}
		inferenceGateway = client
		analysis.Gateway = client
		review.AI = client
	}
	// Ruby sends the processing values and the bounds with each job. These
	// defaults only serve jobs from a Ruby that sends none.
	worker := audiojobs.Worker{
		Queue:    registry,
		Splitter: audiosplit.Splitter{Media: media, Features: media},
		Settings: audiosplit.Settings{
			NoiseDB: -35, MinimumSilence: 500 * time.Millisecond, Padding: 150 * time.Millisecond,
			MinimumSpeech: 250 * time.Millisecond, BitrateKbps: 96, MaximumDuration: 2 * time.Hour, MaximumSegments: 100,
			Compression: recognitionCompression(),
		},
		Stage: func() (string, func(), error) {
			dir, err := os.MkdirTemp("", "mitsubachi-audio-")
			return dir, func() { _ = os.RemoveAll(dir) }, err
		},
		// The files of a cloud transcription are made after it. Without a
		// Gateway nothing is transcribed here, and they are made with the split.
		DeferMaterials: inferenceGateway != nil,
		BatchMS:        int64(envInt("MITSUBACHI_GEMINI_TRANSCRIBE_BATCH_MS", audiojobs.DefaultBatchMS, 1_000, audiojobs.DefaultBatchMS)),
	}
	if databaseURL := os.Getenv("MITSUBACHI_AI_DATABASE_URL"); databaseURL != "" {
		pool := migrateCollectionStore(ctx, databaseURL)
		defer pool.Close()
		store := collectiondb.Store{Pool: pool}
		if inferenceGateway != nil {
			review.Store = store
			reported := make(chan struct{})
			defer func() { cancel(); <-reported }()
			go func() {
				defer close(reported)
				reportQuotaStatus(ctx, inferenceGateway, store)
			}()
			// Ready reviews of all uploads go to one pool. A member's reviews
			// share an integrated request, one document per recording; the
			// oldest waits at most the window for others, not longer.
			pool := collectionreview.Scheduler{
				Worker:    review,
				Pool:      store,
				Workers:   envInt("MITSUBACHI_AI_COLLECTION_WORKERS", 2, 1, 8),
				Window:    time.Duration(envInt("MITSUBACHI_AI_COLLECTION_WINDOW_MS", 5000, 0, 60_000)) * time.Millisecond,
				HoldQuota: time.Duration(envInt("MITSUBACHI_AI_COLLECTION_HOLD_QUOTA_MS", 60_000, 0, 300_000)) * time.Millisecond,
				Idle:      2 * time.Second,
			}
			done := make(chan struct{})
			defer func() { cancel(); <-done }()
			go func() {
				defer close(done)
				pool.Run(ctx)
			}()
		}
	}
	if inferenceGateway != nil {
		// The scheduler leases ready batches in bulk, groups each member's
		// batches into one request and runs them on a pool of workers. Workers
		// bound how many requests run at once, not how many a minute use: the
		// Gateway admits each request against the provider quota, atomically.
		scheduler := transcriptionbatch.Scheduler{
			Worker:     transcriptionbatch.Worker{Queue: registry, Gateway: inferenceGateway, Media: media},
			Workers:    envInt("MITSUBACHI_AI_TRANSCRIPTION_WORKERS", 2, 1, 8),
			Window:     time.Duration(envInt("MITSUBACHI_AI_DISPATCH_WINDOW_MS", 3000, 0, 60_000)) * time.Millisecond,
			MaxBatches: envInt("MITSUBACHI_AI_DISPATCH_MAX_BATCHES", 20, 1, 100),
			Policy:     dispatchPolicy(),
			Idle:       2 * time.Second,
		}
		done := make(chan struct{})
		defer func() { cancel(); <-done }()
		go func() {
			defer close(done)
			scheduler.Run(ctx)
		}()
	}

	materials := audiojobs.Materials{Queue: registry, Decider: inferenceGateway, Splitter: worker.Splitter, Stage: worker.Stage}
	for ctx.Err() == nil {
		// Recordings already transcribed go first: they are nearly done, and
		// their review waits for the files.
		var made bool
		var madeErr error
		if inferenceGateway != nil {
			made, madeErr = materials.RunOne(ctx)
			if madeErr != nil {
				log.Printf("audio material operation failed (claimed=%t)", made)
			}
		}
		claimed, err := worker.RunOne(ctx)
		if err != nil {
			// FFmpeg and I/O errors can include local filenames. Log only the operation.
			log.Printf("audio job operation failed (claimed=%t)", claimed)
		}
		var analyzed bool
		var analysisErr error
		if analysis.Gateway != nil {
			analyzed, analysisErr = analysis.RunOne(ctx)
			if analysisErr != nil {
				log.Printf("audio analysis operation failed (claimed=%t)", analyzed)
			}
		}
		if (made && madeErr == nil) || (claimed && err == nil) || (analyzed && analysisErr == nil) {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

// recognitionCompression reads the stages that cut the audio sent for
// recognition down further than the speech detection's ranges (only when
// Ruby enables recognition ranges; materials are never affected). Each stage
// uses its built-in enabled default. Ruby controls the enabled state and threshold per job.
func recognitionCompression() audio.Compression {
	defaults := audio.DefaultCompression
	ms := func(name string, fallback time.Duration, high int) time.Duration {
		return time.Duration(envInt(name, int(fallback.Milliseconds()), 0, high)) * time.Millisecond
	}
	pauses, stationary := defaults.Pauses, defaults.Stationary
	return audio.Compression{
		Pauses: audio.PauseCompression{
			Enabled:       pauses.Enabled,
			Minimum:       ms("MITSUBACHI_AI_COMPRESS_PAUSES_MIN_MS", pauses.Minimum, 5000),
			Keep:          ms("MITSUBACHI_AI_COMPRESS_PAUSES_KEEP_MS", pauses.Keep, 1000),
			AboveFloorDB:  float64(envInt("MITSUBACHI_AI_COMPRESS_PAUSES_ABOVE_FLOOR_DB", int(pauses.AboveFloorDB), 0, 60)),
			BelowSpeechDB: pauses.BelowSpeechDB,
		},
		Stationary: audio.StationaryCompression{
			Enabled: stationary.Enabled,
			// In tenths of a decibel (25 = 2.5 dB).
			FluxDB:      float64(envInt("MITSUBACHI_AI_COMPRESS_STATIONARY_FLUX_DECIDB", int(stationary.FluxDB*10), 0, 200)) / 10,
			Minimum:     ms("MITSUBACHI_AI_COMPRESS_STATIONARY_MIN_MS", stationary.Minimum, 2000),
			KeepPercent: envInt("MITSUBACHI_AI_COMPRESS_STATIONARY_KEEP_PERCENT", stationary.KeepPercent, 1, 100),
			KeepMinimum: ms("MITSUBACHI_AI_COMPRESS_STATIONARY_KEEP_MIN_MS", stationary.KeepMinimum, 1000),
		},
	}
}

// envInt reads an integer setting within [low, high], or uses fallback.
func envInt(name string, fallback, low, high int) int {
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	number, err := strconv.Atoi(value)
	if err != nil || number < low || number > high {
		log.Printf("%s must be %d-%d; using %d", name, low, high, fallback)
		return fallback
	}
	return number
}

// dispatchPolicy reads MITSUBACHI_AI_DISPATCH_POLICY: fair (default) serves
// the organization, then the member, served longest ago; fifo keeps arrival order.
func dispatchPolicy() string {
	switch policy := os.Getenv("MITSUBACHI_AI_DISPATCH_POLICY"); policy {
	case "", "fair":
		return "fair"
	case "fifo":
		return policy
	default:
		log.Printf("MITSUBACHI_AI_DISPATCH_POLICY must be fair or fifo; using fair")
		return "fair"
	}
}

func migrateCollectionStore(ctx context.Context, databaseURL string) *pgxpool.Pool {
	config, err := collectiondb.PoolConfig(databaseURL)
	if err != nil {
		log.Fatal("invalid AI audio database configuration")
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		log.Fatal("invalid AI audio database configuration")
	}
	if err := (&collectiondb.Store{Pool: pool}).Migrate(ctx); err != nil {
		pool.Close()
		log.Fatal("AI audio schema migration failed")
	}
	return pool
}

func mediaTool(env, fallback string) string {
	path := os.Getenv(env)
	if path == "" {
		path = fallback
	}
	executable, err := exec.LookPath(path)
	if err != nil {
		log.Fatalf("%s is unavailable", fallback)
	}
	return executable
}

// reportQuotaStatus copies the Gateway's provider quota report into the
// database once a minute for the system administrator's view. Scheduling
// never reads the copy; the Gateway decides admission on every request.
func reportQuotaStatus(ctx context.Context, client *gateway.Client, store collectiondb.Store) {
	for ctx.Err() == nil {
		request, stop := context.WithTimeout(ctx, 10*time.Second)
		report, err := client.QuotaStatus(request)
		if err == nil {
			err = store.SaveQuotaStatus(request, report, time.Now())
		}
		stop()
		if err != nil && ctx.Err() == nil {
			log.Printf("provider quota report was not refreshed")
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Minute):
		}
	}
}
