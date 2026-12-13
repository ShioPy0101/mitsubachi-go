package collectiondb

import (
	"context"
	"flag"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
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
		CREATE TABLE ai_audio_jobs(id bigint PRIMARY KEY, state text, output_folder_id bigint,
			organization_id bigint, organization_membership_id bigint, source_id bigint, processing_options jsonb);
		CREATE TABLE organization_memberships(id bigint PRIMARY KEY, user_id bigint);
		CREATE TABLE ai_audit_events(organization_id bigint, actor_user_id bigint, audio_job_id bigint,
			event text, operation text, details jsonb, created_at timestamptz);
		INSERT INTO organization_memberships VALUES (17, 27);
		CREATE TABLE ai_audio_segments(id bigint PRIMARY KEY, ai_audio_job_id bigint);
		CREATE TABLE ai_audio_analyses(ai_audio_segment_id bigint PRIMARY KEY,
			transcription_state text, transcription text, summary_state text, summary jsonb);
		INSERT INTO ai_audio_jobs VALUES (1,'completed',1,7,17,37,NULL),(2,'completed',2,7,17,38,NULL),(3,'completed',NULL,7,17,39,NULL);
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
	// Simulate a database whose recorded version 1 predates stage checkpoints.
	execute(`
		ALTER TABLE ai_audio_collection_reviews DROP COLUMN next_attempt_at,
			DROP COLUMN retry_count, DROP COLUMN stage_progress;
		DELETE FROM ai_collection_schema_migrations WHERE version=4;
	`)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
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
	provider := &audioanalysis.GatewayError{Failure: audioanalysis.Failure{
		Source: "gemini", Code: "provider_invalid_request", ProviderStatus: 400, GatewayStatus: 502,
	}}
	if err := store.Finish(ctx, *job, "review_provider_failed", provider); err != nil {
		t.Fatal(err)
	}
	var source, code string
	if err := pool.QueryRow(ctx, `
		SELECT details->>'failure_source', details->>'failure_code'
		FROM ai_audit_events WHERE audio_job_id=2 AND organization_id=7 AND actor_user_id=27
		  AND event='failed' AND operation='collection_review' AND details->>'reason'='review_provider_failed'
	`).Scan(&source, &code); err != nil || source != "gemini" || code != "provider_invalid_request" {
		t.Fatalf("provider failure audit missing: %s %s %v", source, code, err)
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
	if err := store.Finish(ctx, *retry, "review_apply_failed", nil); err != nil {
		t.Fatal(err)
	}
	execute(`UPDATE ai_audio_analyses
		SET summary_state='succeeded', summary='{"correction_status":"not_applied"}'
		WHERE ai_audio_segment_id=12`)
	job, err = store.Claim(ctx)
	if err != nil || job == nil || job.ID != 1 {
		t.Fatalf("collection not ready after summarizing its last segment with the original text: %s %v", fmt.Sprint(job), err)
	}
	execute(`UPDATE ai_audio_collection_reviews SET lease_expires_at=now()-interval '1 second' WHERE audio_job_id=1`)
	if _, err := store.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ai_audit_events WHERE details->>'reason'='review_timeout'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expired review audit missing: %d %v", count, err)
	}

	rpm := &audioanalysis.GatewayError{Failure: audioanalysis.Failure{
		Source: "gemini", Code: "provider_rpm_limit", ProviderStatus: 429, RetryAfterSeconds: 90,
	}}
	for _, delay := range []int{90, 125, 0} {
		if delay == 90 {
			execute(`SELECT retry_ai_audio_collection_review(1)`)
		} else {
			execute(`UPDATE ai_audio_collection_reviews
				SET next_attempt_at=now()-interval '1 second' WHERE audio_job_id=1`)
		}
		job, err := store.Claim(ctx)
		if err != nil || job == nil || job.ID != 1 || len(job.Plan) != 0 {
			t.Fatalf("could not claim collection retry: %+v %v", job, err)
		}
		if err := store.Finish(ctx, *job, "review_provider_failed", rpm); err != nil {
			t.Fatal(err)
		}
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT state='waiting' AND error_code='provider_rpm_limit'
			FROM ai_audio_collection_reviews WHERE audio_job_id=1`).Scan(&waiting); err != nil || waiting != (delay > 0) {
			t.Fatalf("unexpected retry state: %v %v", waiting, err)
		}
		if next, err := store.Claim(ctx); err != nil || next != nil {
			t.Fatalf("reclaimed without waiting: %+v %v", next, err)
		}
		if delay > 0 {
			var recorded bool
			if err := pool.QueryRow(ctx, `SELECT EXISTS (
				SELECT 1 FROM ai_audit_events WHERE audio_job_id=1 AND event='retry_scheduled'
				  AND details->>'failure_source'='gemini' AND (details->>'retry_delay_seconds')::int=$1)`, delay).
				Scan(&recorded); err != nil || !recorded {
				t.Fatalf("retry was not audited: %v %v", recorded, err)
			}
		}
	}

	execute(`
		UPDATE ai_audio_jobs SET processing_options='{"collection_pipeline":"two_stage"}' WHERE id=1;
		UPDATE ai_audio_analyses SET summary_state='queued' WHERE ai_audio_segment_id IN (11,12);
		SELECT retry_ai_audio_collection_review(1);
	`)
	job, err = store.Claim(ctx)
	if err != nil || job == nil || !job.TwoStage {
		t.Fatalf("queued group summaries did not become eligible: %+v %v", job, err)
	}
	progress := collectionreview.Progress{Syntax: []collectionreview.Edit{{ID: 11}, {ID: 12}}}
	if err := store.SaveProgress(ctx, *job, collectionreview.Input{Snapshot: "test"}, progress, "syntax", "", 2); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(ctx, *job, "review_provider_failed", nil); err != nil {
		t.Fatal(err)
	}
	execute(`SELECT retry_ai_audio_collection_review(1)`)
	job, err = store.Claim(ctx)
	if err != nil || job == nil || !job.TwoStage || len(job.Progress) == 0 || len(job.Plan) != 0 {
		t.Fatalf("syntax progress not available after retry: %+v %v", job, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ai_audit_events WHERE audio_job_id=1 AND event='stage_saved' AND details->>'stage'='syntax'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("saved stage audit missing: %d %v", count, err)
	}

	posts := []audioanalysis.ProviderPost{{
		Destination: "https://generativelanguage.googleapis.com/v1beta/models/test:generateContent",
		SentAt:      time.Now(), GatewayRequestID: "request-id",
		Body: []byte(`{"contents":[null]}`),
	}}
	if err := store.RecordProviderPosts(ctx, *job, "organization", posts); err != nil {
		t.Fatal(err)
	}
	var stage, body string
	if err := pool.QueryRow(ctx, `SELECT details->>'stage', details->'provider_posts'->0->'body'->>'contents'
		FROM ai_audit_events WHERE audio_job_id=1 AND organization_id=7 AND actor_user_id=27 AND event='provider_post'`).
		Scan(&stage, &body); err != nil || stage != "organization" || body != "[null]" {
		t.Fatalf("provider POST audit missing: %q %q %v", stage, body, err)
	}

	var empty string
	if err := pool.QueryRow(ctx, `SELECT state FROM ai_audio_collection_reviews WHERE audio_job_id=3`).Scan(&empty); err != nil || empty != "skipped" {
		t.Fatalf("empty collection was not skipped: %s %v", empty, err)
	}
}
