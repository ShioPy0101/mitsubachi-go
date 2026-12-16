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
	// Reviews of one member may share their syntax request, one document per
	// recording. Off (1) until it is compared with separate requests on real
	// recordings; naming always stays one request per review.
	review := collectionreview.Worker{Files: registry, Aggregation: collectionAggregation(),
		Documents: envInt("MITSUBACHI_AI_COLLECTION_DOCUMENTS", envInt("MITSUBACHI_AI_SYNTAX_DOCUMENTS", 5, 1, 50), 1, 50)}
	var inferenceGateway *gateway.Client
	if origin := os.Getenv("MITSUBACHI_AI_GATEWAY_URL"); origin != "" {
		client, err := gateway.New(origin, os.Getenv("MITSUBACHI_AI_GATEWAY_TOKEN"), os.Getenv("DEVKIT_GATEWAY_TOKEN"))
		if err != nil {
			log.Fatal(err)
		}
		inferenceGateway = client
		analysis.Gateway = client
		review.AI = client
	}
	worker := audiojobs.Worker{
		Queue:    registry,
		Splitter: audiosplit.Splitter{Media: media},
		Settings: audiosplit.Settings{
			NoiseDB: -35, MinimumSilence: 500 * time.Millisecond, Padding: 150 * time.Millisecond,
			MinimumSpeech: 250 * time.Millisecond, BitrateKbps: 96, MaximumDuration: 2 * time.Hour, MaximumSegments: 100,
		},
		Stage: func() (string, func(), error) {
			dir, err := os.MkdirTemp("", "mitsubachi-audio-")
			return dir, func() { _ = os.RemoveAll(dir) }, err
		},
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
			done := make(chan struct{})
			defer func() { cancel(); <-done }()
			go func() {
				defer close(done)
				for ctx.Err() == nil {
					claimed, err := review.RunOne(ctx)
					if err != nil {
						log.Printf("collection review operation failed (claimed=%t)", claimed)
					}
					if claimed && err == nil {
						continue
					}
					select {
					case <-ctx.Done():
					case <-time.After(2 * time.Second):
					}
				}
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

	for ctx.Err() == nil {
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
		if (claimed && err == nil) || (analyzed && analysisErr == nil) {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

// collectionAggregation reads how collection reviews share requests:
// file (each on its own), syntax, staged or full. The older setting
// MITSUBACHI_AI_SYNTAX_DOCUMENTS above 1 still means syntax.
func collectionAggregation() collectionreview.Aggregation {
	if name := os.Getenv("MITSUBACHI_AI_COLLECTION_AGGREGATION"); name != "" {
		return collectionreview.ParseAggregation(name)
	}
	if envInt("MITSUBACHI_AI_SYNTAX_DOCUMENTS", 1, 1, 50) > 1 {
		return collectionreview.AggregateSyntax
	}
	return collectionreview.AggregateNone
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
