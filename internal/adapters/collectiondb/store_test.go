package collectiondb

import (
	"context"
	"flag"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/collectionreview"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var testDatabase = flag.String("collection-test-db", "", "PostgreSQL database in which to create an isolated test schema")

func TestCollectionQueue(t *testing.T) {
	if *testDatabase == "" {
		t.Skip("collection-test-db is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, *testDatabase)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	testSchema := pgx.Identifier{"collection_test_" + strconv.FormatInt(time.Now().UnixNano(), 10)}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+testSchema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+testSchema+" CASCADE")
	config, err := pgxpool.ParseConfig(*testDatabase)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = testSchema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	store := Store{Pool: pool}
	execute := func(statement string) {
		t.Helper()
		if _, err := pool.Exec(ctx, statement, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatal(err)
		}
	}
	execute(`
		CREATE TABLE ai_audio_jobs(id bigint PRIMARY KEY, state text, output_folder_id bigint);
		CREATE TABLE ai_audio_segments(id bigint PRIMARY KEY, ai_audio_job_id bigint);
		CREATE TABLE ai_audio_analyses(ai_audio_segment_id bigint PRIMARY KEY,
			transcription_state text, transcription text, summary_state text, summary jsonb);
		INSERT INTO ai_audio_jobs VALUES (1,'completed',1),(2,'completed',2),(3,'completed',NULL);
		INSERT INTO ai_audio_segments VALUES (11,1),(12,1),(21,2);
		INSERT INTO ai_audio_analyses VALUES
			(11,'succeeded','音声1','succeeded','{}'),
			(12,'succeeded','音声2','running',NULL),
			(21,'succeeded','音声3','succeeded','{}');
	`)
	for range 2 {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	execute(`
		SELECT enqueue_ai_audio_collection_review(1), enqueue_ai_audio_collection_review(2), enqueue_ai_audio_collection_review(3);
		SELECT enqueue_ai_audio_collection_review(1);
	`)
	job, err := store.Claim(ctx)
	if err != nil || job == nil || job.ID != 2 {
		t.Fatalf("claim before all segments finished: %+v %v", job, err)
	}
	in := collectionreview.Input{Items: []collectionreview.Item{{ID: 21, Raw: "音声3"}}}
	out := collectionreview.Result{Items: []collectionreview.Edit{{ID: 21}}}
	if err := store.Checkpoint(ctx, *job, in, out); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(ctx, *job, "review_apply_failed"); err != nil {
		t.Fatal(err)
	}
	execute(`SELECT retry_ai_audio_collection_review(2)`)
	retry, err := store.Claim(ctx)
	if err != nil || retry == nil || retry.ID != 2 || retry.Token == job.Token || len(retry.Plan) == 0 {
		t.Fatalf("stored plan was not reclaimed: %+v %v", retry, err)
	}
	var finished bool
	if err := pool.QueryRow(ctx, `SELECT finish_ai_audio_collection_apply($1,$2)`, retry.ID, retry.Token).Scan(&finished); err != nil || !finished {
		t.Fatalf("application did not finish: %v", err)
	}
	if err := store.Finish(ctx, *retry, "review_apply_failed"); err != nil {
		t.Fatal(err)
	}
	execute(`UPDATE ai_audio_analyses
		SET summary_state='succeeded', summary='{"correction_status":"not_applied"}'
		WHERE ai_audio_segment_id=12`)
	job, err = store.Claim(ctx)
	if err != nil || job == nil || job.ID != 1 {
		t.Fatalf("collection not ready after summarizing its last segment with the original text: %s %v", fmt.Sprint(job), err)
	}
	var empty string
	if err := pool.QueryRow(ctx, `SELECT state FROM ai_audio_collection_reviews WHERE audio_job_id=3`).Scan(&empty); err != nil || empty != "skipped" {
		t.Fatalf("empty collection was not skipped: %s %v", empty, err)
	}
}
