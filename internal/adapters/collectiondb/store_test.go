package collectiondb

import (
	"context"
	"errors"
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
	config, err := PoolConfig(*testDatabase)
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
			organization_id bigint, organization_membership_id bigint, source_id bigint, processing_options jsonb, submission_id uuid, ai_audio_submission_id bigint);
		CREATE TABLE ai_audio_submissions(id bigint PRIMARY KEY, processing_mode text, preparation_timeout_ms integer);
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
	execute(`
		ALTER TABLE ai_audio_analyses ADD COLUMN id bigint GENERATED ALWAYS AS (ai_audio_segment_id) STORED,
			ADD COLUMN error_code text, ADD COLUMN updated_at timestamptz DEFAULT now(),
			ADD COLUMN lease_expires_at timestamptz, ADD COLUMN available_at timestamptz;
		CREATE TABLE ai_audio_transcription_batches(ai_audio_job_id bigint, state text, available_at timestamptz,
			lease_expires_at timestamptz, updated_at timestamptz DEFAULT now());
		CREATE TABLE ai_audio_analysis_usages(ai_audio_analysis_id bigint, operation text, state text, updated_at timestamptz DEFAULT now());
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
	job, err := claim(ctx, store)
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
	unusable := audioanalysis.Failure{Source: "gemini", Code: "provider_output_truncated", ProviderStatus: 200, GatewayStatus: 422,
		RequestID: "00000000-0000-4000-8000-000000000001", Model: "gemini-3.1-flash-lite", ProviderResponse: `{"candidates":[`,
		Validation: []byte(`{"stage":"provider_state","detail":"MAX_TOKENS"}`)}
	if err := store.RecordProviderResponse(ctx, *job, "documents", unusable); err != nil {
		t.Fatal(err)
	}
	var kept, keptStage, keptCheck string
	var keptStatus int
	if err := pool.QueryRow(ctx, `
		SELECT details->>'provider_response', details->>'stage', (details->>'provider_status')::int, details->'validation'->>'detail'
		FROM ai_audit_events WHERE audio_job_id=2 AND event='provider_response' AND operation='collection_review'
		  AND organization_id=7 AND actor_user_id=27
	`).Scan(&kept, &keptStage, &keptStatus, &keptCheck); err != nil || keptCheck != "MAX_TOKENS" || kept != unusable.ProviderResponse || keptStage != "documents" || keptStatus != 200 {
		t.Fatalf("unusable answer was not kept as received: %q %q %d %v", kept, keptStage, keptStatus, err)
	}
	execute(`SELECT retry_ai_audio_collection_review(2)`)
	retry, err := claim(ctx, store)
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
	job, err = claim(ctx, store)
	if err != nil || job == nil || job.ID != 1 {
		t.Fatalf("collection not ready after summarizing its last segment with the original text: %s %v", fmt.Sprint(job), err)
	}
	execute(`UPDATE ai_audio_collection_reviews SET lease_expires_at=now()-interval '1 second' WHERE audio_job_id=1`)
	if _, err := claim(ctx, store); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ai_audit_events WHERE details->>'reason'='review_timeout'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expired review audit missing: %d %v", count, err)
	}

	// A quota wait keeps the review queued until the quota recovers, as often
	// as it happens, without counting a retry.
	recovers := time.Now().Add(90 * time.Second)
	quota := &audioanalysis.GatewayError{
		Failure: audioanalysis.Failure{Source: "gateway", Code: "quota_rpd", GatewayStatus: 429},
		RetryAt: recovers, RejectedBeforeInference: true,
	}
	execute(`SELECT retry_ai_audio_collection_review(1)`)
	for range 4 {
		job, err := claim(ctx, store)
		if err != nil || job == nil || job.ID != 1 || len(job.Plan) != 0 {
			t.Fatalf("could not claim collection after its quota recovered: %+v %v", job, err)
		}
		if err := store.Finish(ctx, *job, "review_provider_failed", quota); err != nil {
			t.Fatal(err)
		}
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT state='waiting' AND error_code='quota_waiting' AND retry_count=0
			  AND next_attempt_at BETWEEN $1::timestamptz - interval '2 seconds' AND $1::timestamptz + interval '2 seconds'
			FROM ai_audio_collection_reviews WHERE audio_job_id=1`, recovers).Scan(&waiting); err != nil || !waiting {
			t.Fatalf("quota wait was not scheduled at the recovery time: %v %v", waiting, err)
		}
		if next, err := claim(ctx, store); err != nil || next != nil {
			t.Fatalf("reclaimed before the quota recovered: %+v %v", next, err)
		}
		execute(`UPDATE ai_audio_collection_reviews SET next_attempt_at=now()-interval '1 second' WHERE audio_job_id=1`)
	}
	var waits int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ai_audit_events WHERE audio_job_id=1 AND event='quota_wait'
		AND details->>'failure_code'='quota_rpd' AND details->>'quota_wait'='true'`).Scan(&waits); err != nil || waits != 4 {
		t.Fatalf("quota waits were not audited: %d %v", waits, err)
	}

	// A wait for the organization's own allocation is marked, and Rails can
	// ask for it to be tried now when the limits are relaxed. A provider quota
	// wait keeps its recovery time.
	wake := func(organization int64) int {
		t.Helper()
		var woken int
		if err := pool.QueryRow(ctx, `SELECT wake_ai_audio_collection_allocation_waits(ARRAY[$1]::bigint[])`, organization).Scan(&woken); err != nil {
			t.Fatal(err)
		}
		return woken
	}
	job, err = claim(ctx, store)
	if err != nil || job == nil || job.ID != 1 {
		t.Fatalf("could not claim collection before the allocation wait: %+v %v", job, err)
	}
	allocation := &audioanalysis.AllocationWait{RetryAt: time.Now().Add(time.Hour)}
	if err := store.Finish(ctx, *job, "review_source_unavailable", allocation); err != nil {
		t.Fatal(err)
	}
	if next, err := claim(ctx, store); err != nil || next != nil {
		t.Fatalf("claimed before the allocation recovered: %+v %v", next, err)
	}
	if woken := wake(8); woken != 0 {
		t.Fatalf("woke a review of another organization: %d", woken)
	}
	if woken := wake(7); woken != 1 {
		t.Fatalf("allocation wait was not woken: %d", woken)
	}
	job, err = claim(ctx, store)
	if err != nil || job == nil || job.ID != 1 {
		t.Fatalf("a woken review was not claimed: %+v %v", job, err)
	}
	if err := store.Finish(ctx, *job, "review_provider_failed", quota); err != nil {
		t.Fatal(err)
	}
	if woken := wake(7); woken != 0 {
		t.Fatalf("a provider quota wait was woken: %d", woken)
	}
	execute(`UPDATE ai_audio_collection_reviews SET next_attempt_at=now()-interval '1 second' WHERE audio_job_id=1`)

	// A person cancels a quota wait: the review stops as cancelled, is not
	// claimed, and starts again when retried.
	job, err = claim(ctx, store)
	if err != nil || job == nil || job.ID != 1 {
		t.Fatalf("could not claim collection before cancelling: %+v %v", job, err)
	}
	if err := store.Finish(ctx, *job, "review_provider_failed", quota); err != nil {
		t.Fatal(err)
	}
	var cancelled, again bool
	if err := pool.QueryRow(ctx, `SELECT cancel_ai_audio_collection_quota_wait(1), cancel_ai_audio_collection_quota_wait(1)`).Scan(&cancelled, &again); err != nil || !cancelled || again {
		t.Fatalf("quota wait was not cancelled once: %v %v %v", cancelled, again, err)
	}
	if next, err := claim(ctx, store); err != nil || next != nil {
		t.Fatalf("claimed a cancelled review: %+v %v", next, err)
	}
	execute(`SELECT retry_ai_audio_collection_review(1)`)

	// A review waiting for a transcription that Rails cancelled in the same
	// transaction is cancelled with it, not failed as a prerequisite; a review
	// that only waits is not cancelled.
	var plain bool
	if err := pool.QueryRow(ctx, `SELECT cancel_ai_audio_collection_quota_wait(1)`).Scan(&plain); err != nil || plain {
		t.Fatalf("a review waiting for no quota was cancelled: %v %v", plain, err)
	}
	execute(`UPDATE ai_audio_analyses SET transcription_state='failed', error_code='quota_wait_cancelled' WHERE ai_audio_segment_id=11`)
	if err := pool.QueryRow(ctx, `SELECT cancel_ai_audio_collection_quota_wait(1)`).Scan(&plain); err != nil || !plain {
		t.Fatalf("a review waiting for a cancelled transcription was not cancelled: %v %v", plain, err)
	}
	if _, err := claim(ctx, store); err != nil {
		t.Fatal(err)
	}
	var cancelledCode string
	if err := pool.QueryRow(ctx, `SELECT error_code FROM ai_audio_collection_reviews WHERE audio_job_id=1`).Scan(&cancelledCode); err != nil || cancelledCode != "review_cancelled" {
		t.Fatalf("upkeep turned a cancelled review into %q: %v", cancelledCode, err)
	}
	execute(`UPDATE ai_audio_analyses SET transcription_state='succeeded', error_code=NULL WHERE ai_audio_segment_id=11`)
	execute(`SELECT retry_ai_audio_collection_review(1)`)

	// A transient provider failure retries after 30 and 60 seconds, then fails.
	unavailable := &audioanalysis.GatewayError{Failure: audioanalysis.Failure{
		Source: "gemini", Code: "provider_error", GatewayStatus: 502, ProviderStatus: 503,
	}}
	for _, delay := range []int{30, 60, 0} {
		job, err := claim(ctx, store)
		if err != nil || job == nil || job.ID != 1 {
			t.Fatalf("could not claim collection retry: %+v %v", job, err)
		}
		if err := store.Finish(ctx, *job, "review_provider_failed", unavailable); err != nil {
			t.Fatal(err)
		}
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT state='waiting' AND error_code='retry_scheduled'
			FROM ai_audio_collection_reviews WHERE audio_job_id=1`).Scan(&waiting); err != nil || waiting != (delay > 0) {
			t.Fatalf("unexpected retry state: %v %v", waiting, err)
		}
		var cancelled bool
		if err := pool.QueryRow(ctx, `SELECT cancel_ai_audio_collection_quota_wait(1)`).Scan(&cancelled); err != nil || cancelled {
			t.Fatalf("a retry wait was cancelled as a quota wait: %v %v", cancelled, err)
		}
		if next, err := claim(ctx, store); err != nil || next != nil {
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
			execute(`UPDATE ai_audio_collection_reviews SET next_attempt_at=now()-interval '1 second' WHERE audio_job_id=1`)
		}
	}

	// An input the application could not serve is read again later; a
	// refused one fails at once.
	execute(`SELECT retry_ai_audio_collection_review(1)`)
	for _, cause := range []error{
		fmt.Errorf("%w: connection refused", collectionreview.ErrSourceUnavailable),
		errors.New("audio job API: HTTP 404"),
	} {
		job, err := claim(ctx, store)
		if err != nil || job == nil || job.ID != 1 {
			t.Fatalf("could not claim collection: %+v %v", job, err)
		}
		if err := store.Finish(ctx, *job, "review_source_unavailable", cause); err != nil {
			t.Fatal(err)
		}
		retried := errors.Is(cause, collectionreview.ErrSourceUnavailable)
		var state string
		if err := pool.QueryRow(ctx, `SELECT state||':'||coalesce(error_code,'') FROM ai_audio_collection_reviews WHERE audio_job_id=1`).
			Scan(&state); err != nil || (retried && state != "waiting:retry_scheduled") || (!retried && state != "failed:review_source_unavailable") {
			t.Fatalf("unexpected state after %v: %s %v", cause, state, err)
		}
		execute(`UPDATE ai_audio_collection_reviews SET next_attempt_at=now()-interval '1 second' WHERE audio_job_id=1`)
	}

	// A disabled quota never recovers by waiting.
	execute(`SELECT retry_ai_audio_collection_review(1)`)
	job, err = claim(ctx, store)
	if err != nil || job == nil {
		t.Fatalf("could not claim collection: %+v %v", job, err)
	}
	disabled := &audioanalysis.GatewayError{Failure: audioanalysis.Failure{
		Source: "gemini", Code: "provider_quota_disabled", GatewayStatus: 422, ProviderStatus: 429,
	}}
	if err := store.Finish(ctx, *job, "review_provider_failed", disabled); err != nil {
		t.Fatal(err)
	}
	var failed bool
	if err := pool.QueryRow(ctx, `SELECT state='failed' FROM ai_audio_collection_reviews WHERE audio_job_id=1`).Scan(&failed); err != nil || !failed {
		t.Fatalf("a disabled quota was scheduled again: %v %v", failed, err)
	}

	execute(`
		UPDATE ai_audio_jobs SET processing_options='{"collection_pipeline":"two_stage"}' WHERE id=1;
		UPDATE ai_audio_analyses SET summary_state='queued' WHERE ai_audio_segment_id IN (11,12);
		SELECT retry_ai_audio_collection_review(1);
	`)
	job, err = claim(ctx, store)
	if err != nil || job == nil || !job.TwoStage {
		t.Fatalf("queued group summaries did not become eligible: %+v %v", job, err)
	}
	// The policy is the one the job was created with; without it, off.
	if job.ProperNouns {
		t.Fatal("a job without the setting must not correct proper nouns")
	}
	progress := collectionreview.Progress{Text: collectionreview.TextProgress{Items: []collectionreview.Edit{{ID: 11}, {ID: 12}}, Complete: true}}
	record := collectionreview.StageRecord{Stage: "text", RequestID: "", Saved: 2, Documents: 3, Primary: true,
		Usage: &collectionreview.Usage{InputTokens: 120, OutputTokens: 40}}
	if err := store.SaveProgress(ctx, *job, collectionreview.Input{Snapshot: "test"}, progress, record); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(ctx, *job, "review_provider_failed", nil); err != nil {
		t.Fatal(err)
	}
	execute(`SELECT retry_ai_audio_collection_review(1); UPDATE ai_audio_analyses SET summary_state='queued' WHERE ai_audio_segment_id IN (11,12);
		UPDATE ai_audio_jobs SET processing_options=processing_options || '{"proper_noun_correction":true}' WHERE id=1`)
	job, err = claim(ctx, store)
	if err != nil || job == nil || !job.TwoStage || !job.ProperNouns || len(job.Progress) == 0 || len(job.Plan) != 0 {
		t.Fatalf("text checkpoint not available after retry: %+v %v", job, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ai_audit_events WHERE audio_job_id=1 AND event='stage_saved' AND details->>'stage'='text'
		AND details->>'aggregate_size'='3' AND details->>'request_count'='1' AND details->>'input_tokens'='120' AND details->>'output_tokens'='40'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("saved stage audit missing: %d %v", count, err)
	}

	// A stale execution may neither renew its lease nor overwrite progress.
	if err := store.RenewLease(ctx, collectionreview.Job{ID: job.ID, Token: "superseded"}); err == nil {
		t.Fatal("superseded lease was renewed")
	}
	if err := store.RenewLease(ctx, *job); err != nil {
		t.Fatal(err)
	}

	execute(`
		INSERT INTO ai_audio_jobs VALUES (4,'completed',4,7,17,39,'{"collection_pipeline":"two_stage"}');
		INSERT INTO ai_audio_segments VALUES (41,4),(42,4);
		INSERT INTO ai_audio_analyses(ai_audio_segment_id,transcription_state,transcription,summary_state)
			VALUES (41,'succeeded','fixture','queued'),(42,'failed',NULL,'idle');
		INSERT INTO ai_audio_analysis_usages(ai_audio_analysis_id,operation,state) VALUES (41,'summary','reserved');
		SELECT enqueue_ai_audio_collection_review(4);
	`)
	if _, err := claim(ctx, store); err != nil {
		t.Fatal(err)
	}
	assertSettled := func(jobID int, expected string) {
		t.Helper()
		var review, summary, usage string
		err := pool.QueryRow(ctx, `
			SELECT review.state, analysis.summary_state, usage.state
			FROM ai_audio_collection_reviews AS review
			JOIN ai_audio_segments AS segment ON segment.ai_audio_job_id=review.audio_job_id
			JOIN ai_audio_analyses AS analysis ON analysis.ai_audio_segment_id=segment.id
			JOIN ai_audio_analysis_usages AS usage ON usage.ai_audio_analysis_id=analysis.id
			WHERE review.audio_job_id=$1
		`, jobID).Scan(&review, &summary, &usage)
		if err != nil || review != "failed" || summary != "failed" || usage != expected {
			t.Fatalf("reservation settlement: review=%s summary=%s usage=%s err=%v", review, summary, usage, err)
		}
	}
	assertSettled(4, "released")
	var prerequisite string
	if err := pool.QueryRow(ctx, `SELECT error_code FROM ai_audio_collection_reviews WHERE audio_job_id=4`).Scan(&prerequisite); err != nil ||
		prerequisite != "review_prerequisite_failed" {
		t.Fatalf("a failed transcription is a prerequisite failure: %s %v", prerequisite, err)
	}

	// Work that stopped moving without a reason to wait is stalled: neither a
	// provider failure, a prerequisite failure nor a stale result. A job whose
	// batch waits for a quota is waiting, however long.
	execute(`
		INSERT INTO ai_audio_jobs VALUES (5,'completed',5,7,17,39,'{"collection_pipeline":"two_stage"}'),
			(6,'completed',6,7,17,39,'{"collection_pipeline":"two_stage"}');
		INSERT INTO ai_audio_segments VALUES (51,5),(61,6);
		INSERT INTO ai_audio_analyses(ai_audio_segment_id,transcription_state,transcription,summary_state,updated_at)
			VALUES (51,'queued',NULL,'idle',now() - interval '1 hour'),(61,'queued',NULL,'idle',now() - interval '1 hour');
		INSERT INTO ai_audio_transcription_batches VALUES
			(5,'queued',now() - interval '1 hour',NULL,now() - interval '1 hour'),
			(6,'quota_waiting',now() + interval '5 hours',NULL,now() - interval '3 hours');
		SELECT enqueue_ai_audio_collection_review(5);
		SELECT enqueue_ai_audio_collection_review(6);
		UPDATE ai_audio_collection_reviews SET updated_at=now() - interval '1 hour' WHERE audio_job_id IN (5,6);
	`)
	if _, err := claim(ctx, store); err != nil {
		t.Fatal(err)
	}
	codes := map[int]string{}
	rows, err := pool.Query(ctx, `SELECT audio_job_id, state || ':' || coalesce(error_code,'') FROM ai_audio_collection_reviews WHERE audio_job_id IN (5,6)`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id int
		var code string
		if err := rows.Scan(&id, &code); err != nil {
			t.Fatal(err)
		}
		codes[id] = code
	}
	if codes[5] != "failed:review_stalled" || codes[6] != "waiting:" {
		t.Fatalf("stalled and waiting reviews were not told apart: %v", codes)
	}

	execute(`INSERT INTO ai_audio_analysis_usages(ai_audio_analysis_id,operation,state) VALUES (11,'summary','reserved')`)
	job.MayHaveInferred = true
	if err := store.Finish(ctx, *job, "review_provider_failed", nil); err != nil {
		t.Fatal(err)
	}
	assertSettled(int(job.ID), "unknown")

	posts := []audioanalysis.ProviderPost{{
		Destination: "https://generativelanguage.googleapis.com/v1beta/models/test:generateContent",
		SentAt:      time.Now(), GatewayRequestID: "request-id",
		Body: []byte(`{"contents":[null]}`), RespondedAt: "2026-12-28T00:00:01.000Z", Response: `{"candidates":[]}`,
		Verdict: "unusable", FailureCode: "provider_invalid_decisions", ProviderStateAbsent: true, Validation: []byte(`{"stage":"content"}`),
	}}
	if err := store.RecordProviderPosts(ctx, *job, "organization", posts); err != nil {
		t.Fatal(err)
	}
	var stage, body, answer, outcome string
	if err := pool.QueryRow(ctx, `SELECT details->>'stage', details->'provider_posts'->0->'body'->>'contents', details->'provider_posts'->0->>'response',
		concat_ws(' ', details->'provider_posts'->0->>'verdict', details->'provider_posts'->0->>'failure_code',
		    details->'provider_posts'->0->>'provider_state_absent', details->'provider_posts'->0->'validation'->>'stage')
		FROM ai_audit_events WHERE audio_job_id=1 AND organization_id=7 AND actor_user_id=27 AND event='provider_post'`).
		Scan(&stage, &body, &answer, &outcome); err != nil || outcome != "unusable provider_invalid_decisions true content" || answer != `{"candidates":[]}` || stage != "organization" || body != "[null]" {
		t.Fatalf("provider POST audit missing: %q %q %v", stage, body, err)
	}

	computations := []audioanalysis.Computation{[]byte(`{"name":"route_hints","outcome":"succeeded"}`), []byte(`{"name":"station_correction","outcome":"failed","request":"{\"text\":1}"}`)}
	if err := store.RecordComputations(ctx, *job, "station_names", "request-id", computations); err != nil {
		t.Fatal(err)
	}
	var recorded string
	if err := pool.QueryRow(ctx, `SELECT string_agg(concat_ws(' ', details->>'stage', details->>'gateway_request_id', details->'computation'->>'name',
		details->'computation'->>'outcome', details->>'request', details->'computation' ? 'request', details ? 'provider_posts'), '|' ORDER BY details->'computation'->>'name')
		FROM ai_audit_events WHERE audio_job_id=1 AND organization_id=7 AND event='computation'`).Scan(&recorded); err != nil ||
		recorded != `station_names request-id route_hints succeeded f f|station_names request-id station_correction failed {"text":1} f f` {
		t.Fatalf("computation audit: %q %v", recorded, err)
	}

	// A summary queued after its review already failed (a person retried the
	// segment) is never sent by that review: its reservation is released, so
	// it does not use up the segment's attempts.
	execute(`
		INSERT INTO ai_audio_jobs VALUES (8,'completed',8,7,17,48,'{"collection_pipeline":"two_stage"}');
		INSERT INTO ai_audio_segments VALUES (81,8);
		INSERT INTO ai_audio_analyses(ai_audio_segment_id,transcription_state,transcription,summary_state)
			VALUES (81,'succeeded','fixture','queued');
		INSERT INTO ai_audio_analysis_usages(ai_audio_analysis_id,operation,state) VALUES (81,'summary','reserved');
		SELECT enqueue_ai_audio_collection_review(8);
		UPDATE ai_audio_collection_reviews SET state='failed', error_code='review_prerequisite_failed' WHERE audio_job_id=8;
	`)
	if _, err := claim(ctx, store); err != nil {
		t.Fatal(err)
	}
	assertSettled(8, "released")

	skipped := func() (outcome string, endedAt time.Time) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT state || ':' || coalesce(error_code,''), updated_at
			FROM ai_audio_collection_reviews WHERE audio_job_id=3`).Scan(&outcome, &endedAt); err != nil {
			t.Fatal(err)
		}
		return outcome, endedAt
	}
	if outcome, _ := skipped(); outcome != "skipped:review_no_segments" {
		t.Fatalf("empty collection was not skipped with its reason: %s", outcome)
	}
	var skipFailures int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ai_audit_events WHERE audio_job_id=3 AND event='failed'`).Scan(&skipFailures); err != nil || skipFailures != 0 {
		t.Fatalf("a skipped review was audited as a failure: %d %v", skipFailures, err)
	}
	// Reviews skipped before the reason was recorded get it from the
	// migration, and keep the time they ended.
	execute(`
		UPDATE ai_audio_collection_reviews SET error_code=NULL, updated_at=now() - interval '3 days' WHERE audio_job_id=3;
		INSERT INTO ai_audio_jobs(id,state) VALUES (9,'completed');
		INSERT INTO ai_audio_collection_reviews(audio_job_id,state) VALUES (9,'succeeded');
		DELETE FROM ai_collection_schema_migrations WHERE version=8;
	`)
	_, endedAt := skipped()
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if outcome, kept := skipped(); outcome != "skipped:review_no_segments" || !kept.Equal(endedAt) {
		t.Fatalf("an earlier skip was not given its reason in place: %s %v, ended %v", outcome, kept, endedAt)
	}
	var untouched bool
	if err := pool.QueryRow(ctx, `SELECT error_code IS NULL FROM ai_audio_collection_reviews WHERE audio_job_id=9`).Scan(&untouched); err != nil || !untouched {
		t.Fatalf("the reason was given to a review that was not skipped: %v", err)
	}
	// A review can be applied to the original file or to sibling segments
	// without a generated directory. Both still require the same analyses.
	for i, options := range []string{`{"naming_only":true}`, `{"folder_mode":"none"}`} {
		id := int64(900 + i)
		execute(fmt.Sprintf(`
			INSERT INTO ai_audio_jobs(id,state,organization_id,organization_membership_id,source_id,processing_options)
			VALUES (%d,'completed',7,17,37,'%s');
			INSERT INTO ai_audio_segments VALUES (%d,%d);
			INSERT INTO ai_audio_analyses(ai_audio_segment_id,transcription_state,transcription,summary_state,summary)
			VALUES (%d,'succeeded','音声','succeeded','{}');
			SELECT enqueue_ai_audio_collection_review(%d);
		`, id, options, id, id, id, id))
		leased, err := store.LeaseReviews(ctx, 100, 100)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, review := range leased {
			found = found || review.ID == id
		}
		if !found {
			t.Fatalf("review without output directory not leased: %s", options)
		}
	}

}

func TestPoolConfigUsesUTCSessionsLikeRails(t *testing.T) {
	config, err := PoolConfig("postgres:///mitsubachi?host=/tmp")
	if err != nil {
		t.Fatal(err)
	}
	if got := config.ConnConfig.RuntimeParams["timezone"]; got != "UTC" {
		t.Fatalf("session time zone = %q, want UTC", got)
	}
	if testing.Short() || *testDatabase == "" {
		return
	}
	// Against a server whose default is not UTC, now() must still match UTC.
	config, err = PoolConfig(*testDatabase)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var skew float64
	if err := pool.QueryRow(context.Background(),
		`SELECT abs(extract(epoch FROM (now()::timestamp - (now() AT TIME ZONE 'UTC'))))`).Scan(&skew); err != nil {
		t.Fatal(err)
	}
	if skew != 0 {
		t.Fatalf("now() differs from UTC by %v seconds", skew)
	}
}

func TestLeaseReviewsTakesReadyReviewsOfEveryUploadUpToEachOwnersShare(t *testing.T) {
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
	testSchema := pgx.Identifier{"collection_group_" + strconv.FormatInt(time.Now().UnixNano(), 10)}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+testSchema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+testSchema+" CASCADE")
	config, err := PoolConfig(*testDatabase)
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
			organization_id bigint, organization_membership_id bigint, source_id bigint, processing_options jsonb, submission_id uuid, ai_audio_submission_id bigint);
		CREATE TABLE ai_audio_submissions(id bigint PRIMARY KEY, processing_mode text, preparation_timeout_ms integer);
		CREATE TABLE organization_memberships(id bigint PRIMARY KEY, user_id bigint);
		CREATE TABLE ai_audit_events(organization_id bigint, actor_user_id bigint, audio_job_id bigint,
			event text, operation text, details jsonb, created_at timestamptz);
		CREATE TABLE ai_audio_segments(id bigint PRIMARY KEY, ai_audio_job_id bigint);
		CREATE TABLE ai_audio_analyses(ai_audio_segment_id bigint PRIMARY KEY,
			transcription_state text, transcription text, summary_state text, summary jsonb,
			id bigint GENERATED ALWAYS AS (ai_audio_segment_id) STORED, error_code text,
			updated_at timestamptz DEFAULT now(), lease_expires_at timestamptz, available_at timestamptz);
		CREATE TABLE ai_audio_transcription_batches(ai_audio_job_id bigint, state text, available_at timestamptz,
			lease_expires_at timestamptz, updated_at timestamptz DEFAULT now());
		CREATE TABLE ai_audio_analysis_usages(ai_audio_analysis_id bigint, operation text, state text, updated_at timestamptz DEFAULT now());
		INSERT INTO ai_audio_jobs VALUES
			(1,'completed',1,7,17,31,'{"collection_pipeline":"two_stage"}','00000000-0000-0000-0000-000000000001'),
			(2,'completed',2,7,17,32,'{"collection_pipeline":"two_stage"}','00000000-0000-0000-0000-000000000002'),
			(3,'completed',3,7,18,33,'{"collection_pipeline":"two_stage"}',NULL),
			(4,'completed',4,8,17,34,'{"collection_pipeline":"two_stage"}',NULL),
			(5,'completed',5,7,17,35,'{"collection_pipeline":"two_stage"}',NULL);
		INSERT INTO ai_audio_segments VALUES (1,1),(2,2),(3,3),(4,4),(5,5);
		INSERT INTO ai_audio_analyses VALUES
			(1,'succeeded','一','queued',NULL),(2,'succeeded','二','queued',NULL),(3,'succeeded','三','queued',NULL),
			(4,'succeeded','四','queued',NULL),(5,'running',NULL,'idle',NULL);
	`)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	execute(`SELECT enqueue_ai_audio_collection_review(id) FROM ai_audio_jobs`)
	// Jobs 1 and 2 are one member's two uploads; job 3 another member, job 4
	// another organization, job 5 not ready. One review per owner first.
	first, err := store.LeaseReviews(ctx, 10, 1)
	if err != nil || len(first) != 3 {
		t.Fatalf("first lease %+v %v", first, err)
	}
	owners := map[int64]collectionreview.Job{}
	for _, job := range first {
		owners[job.ID] = job
		if len(job.Token) != 64 || job.ReadyAt.IsZero() {
			t.Fatalf("lease without token or readiness: %+v", job)
		}
	}
	if job, ok := owners[1]; !ok || job.OrganizationID != 7 || job.MembershipID != 17 || job.SubmissionID != "00000000-0000-0000-0000-000000000001" ||
		job.Segments != 1 || job.TextBytes != len("一") {
		t.Fatalf("owner of review 1: %+v", owners)
	}
	if _, ok := owners[3]; !ok {
		t.Fatalf("review 3 missing: %+v", owners)
	}
	if _, ok := owners[4]; !ok {
		t.Fatalf("review 4 missing: %+v", owners)
	}
	// The member's second upload follows; a leased review is not leased twice.
	second, err := store.LeaseReviews(ctx, 10, 5)
	if err != nil || len(second) != 1 || second[0].ID != 2 || second[0].SubmissionID != "00000000-0000-0000-0000-000000000002" {
		t.Fatalf("second lease %+v %v", second, err)
	}
	if err := store.ReleaseReviews(ctx, second); err != nil {
		t.Fatal(err)
	}
	if again, err := store.LeaseReviews(ctx, 10, 5); err != nil || len(again) != 1 || again[0].ID != 2 {
		t.Fatalf("a released review must be leased again: %+v %v", again, err)
	}
	checkSubmissionReviews(ctx, t, store, execute)
	if err := store.RecordDispatch(ctx, []collectionreview.Job{owners[1], owners[3]},
		collectionreview.Decision{ID: "d1", Reason: "window", Waited: 5 * time.Second, Segments: 2, Bytes: 246}); err != nil {
		t.Fatal(err)
	}
	var recorded int
	var reason string
	if err := pool.QueryRow(ctx, `SELECT count(*), min(details->>'reason') FROM ai_audit_events
		WHERE event='dispatched' AND details->>'decision_id'='d1' AND (details->>'waited_ms')::int=5000`).Scan(&recorded, &reason); err != nil ||
		recorded != 2 || reason != "window" {
		t.Fatalf("dispatch not recorded per review: %d %s %v", recorded, reason, err)
	}
	lost, err := store.RenewLeases(ctx, []collectionreview.Job{owners[1], {ID: 3, Token: "stale"}})
	if err != nil || len(lost) != 1 || lost[0] != 3 {
		t.Fatalf("renewal must report the lost lease only: %v %v", lost, err)
	}
}

// The reviews of a batch submission become ready together, are not taken for
// stalled while they wait, and do not wait for a batch that stopped moving.
func checkSubmissionReviews(ctx context.Context, t *testing.T, store Store, execute func(string)) {
	t.Helper()
	execute(`
		INSERT INTO ai_audio_submissions VALUES (90,'batch',3600000),(91,'drive',NULL);
		INSERT INTO ai_audio_jobs SELECT id,'completed',id,9,19,id,'{"collection_pipeline":"two_stage"}',NULL,
			CASE WHEN id < 94 THEN 90 ELSE 91 END FROM generate_series(91,95) AS id;
		INSERT INTO ai_audio_segments SELECT id,id FROM generate_series(91,95) AS id;
		INSERT INTO ai_audio_analyses(ai_audio_segment_id,transcription_state,transcription,summary_state,updated_at)
			SELECT id, CASE WHEN id IN (93,95) THEN 'queued' ELSE 'succeeded' END, '案内', CASE WHEN id IN (93,95) THEN 'idle' ELSE 'queued' END,
				now() - interval '40 minutes' FROM generate_series(91,95) AS id;
		INSERT INTO ai_audio_transcription_batches VALUES
			(93,'queued',now() - interval '40 minutes',NULL,now() - interval '40 minutes'),
			(95,'queued',now(),NULL,now());
		SELECT enqueue_ai_audio_collection_review(id) FROM generate_series(91,95) AS id;
		UPDATE ai_audio_collection_reviews SET updated_at=now() - interval '40 minutes' WHERE audio_job_id BETWEEN 91 AND 93;
	`)
	leased := func() map[int64]bool {
		t.Helper()
		jobs, err := store.LeaseReviews(ctx, 10, 10)
		if err != nil {
			t.Fatal(err)
		}
		ids := map[int64]bool{}
		for _, job := range jobs {
			ids[job.ID] = true
		}
		if err := store.ReleaseReviews(ctx, jobs); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	// 94 is ready beside a transcribing sibling (95), but was started from the drive.
	if ids := leased(); !ids[94] || ids[91] || ids[92] || ids[93] {
		t.Fatalf("a batch submission must wait for its recordings: %v", ids)
	}
	var failed int
	if err := store.QueryRow(ctx, `SELECT count(*) FROM ai_audio_collection_reviews WHERE audio_job_id BETWEEN 91 AND 95 AND state<>'waiting'`).Scan(&failed); err != nil || failed != 0 {
		t.Fatalf("waiting reviews were taken for stalled: %d %v", failed, err)
	}
	execute(`UPDATE ai_audio_transcription_batches SET updated_at=now() - interval '2 hours' WHERE ai_audio_job_id=93`)
	if ids := leased(); !ids[91] || !ids[92] {
		t.Fatalf("a batch that stopped moving held the others back: %v", ids)
	}
	execute(`
		UPDATE ai_audio_transcription_batches SET state='completed', updated_at=now() WHERE ai_audio_job_id=93;
		UPDATE ai_audio_analyses SET transcription_state='succeeded', summary_state='queued' WHERE ai_audio_segment_id=93;
	`)
	if ids := leased(); !ids[91] || !ids[92] || !ids[93] {
		t.Fatalf("the reviews did not become ready together: %v", ids)
	}
	// Candidates are reviewed once transcribed, before their files are made,
	// and not while the files are being made. Until here the column did not
	// exist, as before the Rails migration.
	execute(`ALTER TABLE ai_audio_jobs ADD COLUMN material_phase text;
		UPDATE ai_audio_jobs SET state='running', material_phase='transcribing' WHERE id IN (91,92);
		UPDATE ai_audio_jobs SET state='running', material_phase='finalizing' WHERE id=93`)
	if ids := leased(); !ids[91] || !ids[92] || ids[93] {
		t.Fatalf("candidates were not reviewed before their files: %v", ids)
	}
	execute(`UPDATE ai_audio_jobs SET state='completed', material_phase='finalized' WHERE id=93`)
	if ids := leased(); !ids[93] {
		t.Fatalf("a finished recording was not ready: %v", ids)
	}
	execute(`DELETE FROM ai_audio_collection_reviews WHERE audio_job_id BETWEEN 91 AND 95`)
}

// claim leases the next ready review, as the pool does one at a time.
func claim(ctx context.Context, store Store) (*collectionreview.Job, error) {
	jobs, err := store.LeaseReviews(ctx, 1, 1)
	if err != nil || len(jobs) == 0 {
		return nil, err
	}
	return &jobs[0], nil
}
