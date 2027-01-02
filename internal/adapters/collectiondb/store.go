package collectiondb

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/audioanalysis"
	"github.com/ShioPy0101/mitsubachi-go/internal/application/collectionreview"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/0001_collection_reviews.sql
var collectionSchema string

//go:embed migrations/0002_browser_audio_runs.sql
var browserRunSchema string

//go:embed migrations/0003_gateway_settings.sql
var gatewaySettingsSchema string

//go:embed migrations/0004_collection_review_compatibility.sql
var collectionReviewCompatibilitySchema string

//go:embed migrations/0005_provider_quota_status.sql
var providerQuotaStatusSchema string

//go:embed migrations/0006_cancel_quota_wait.sql
var cancelQuotaWaitSchema string

//go:embed migrations/0007_allocation_wait.sql
var allocationWaitSchema string

//go:embed migrations/0008_skip_reason.sql
var skipReasonSchema string

type Store struct {
	*pgxpool.Pool
}

// PoolConfig parses the shared Rails database URL for the worker.
//
// The tables use timestamp without time zone, and Rails writes them in UTC.
// SQL here calls now() and compares it with Rails-written columns, so the
// session must use UTC too, whatever the server's default TimeZone is.
// Otherwise a server in Asia/Tokyo shifts every comparison by nine hours.
func PoolConfig(databaseURL string) (*pgxpool.Config, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	config.ConnConfig.RuntimeParams["timezone"] = "UTC"
	return config, nil
}

func (s Store) Migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(511090271949834914)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS ai_collection_schema_migrations (version bigint PRIMARY KEY)`); err != nil {
			return err
		}
		for index, migration := range []string{collectionSchema, browserRunSchema, gatewaySettingsSchema, collectionReviewCompatibilitySchema, providerQuotaStatusSchema, cancelQuotaWaitSchema, allocationWaitSchema, skipReasonSchema} {
			version := index + 1
			var applied bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ai_collection_schema_migrations WHERE version=$1)`, version).Scan(&applied); err != nil {
				return err
			}
			if applied {
				continue
			}
			if _, err := tx.Exec(ctx, migration, pgx.QueryExecModeSimpleProtocol); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO ai_collection_schema_migrations VALUES ($1)`, version); err != nil {
				return err
			}
		}
		return nil
	})
}

// SaveQuotaStatus stores the Gateway's latest provider quota report.
func (s Store) SaveQuotaStatus(ctx context.Context, report json.RawMessage, observedAt time.Time) error {
	_, err := s.Exec(ctx, `
		INSERT INTO ai_provider_quota_status (id, report, observed_at, updated_at) VALUES (1, $1, $2, now())
		ON CONFLICT (id) DO UPDATE SET report=EXCLUDED.report, observed_at=EXCLUDED.observed_at, updated_at=now()
	`, report, observedAt)
	return err
}

// Update the analysis, its existing reservation and the review in the same SQL
// statement. Delayed retries retain their reservation until a terminal outcome.
const settleFailedReviews = `,
	settled_analyses AS (
		UPDATE ai_audio_analyses AS analysis
		SET summary_state='failed', error_code='collection_review_failed'
		FROM failed
		JOIN ai_audio_jobs AS job ON job.id=failed.audio_job_id
		JOIN ai_audio_segments AS segment ON segment.ai_audio_job_id=job.id
		WHERE failed.audit_event='failed' AND job.processing_options->>'collection_pipeline'='two_stage'
		  AND analysis.ai_audio_segment_id=segment.id AND analysis.summary_state='queued'
		RETURNING analysis.id, failed.usage_state
	), settled_usage AS (
		UPDATE ai_audio_analysis_usages AS usage
		SET state=settled.usage_state, updated_at=now()
		FROM settled_analyses AS settled
		WHERE usage.ai_audio_analysis_id=settled.id AND usage.operation='summary' AND usage.state='reserved'
	)
`

const auditFailedReviews = `
	INSERT INTO ai_audit_events (organization_id, actor_user_id, audio_job_id, event, operation, details, created_at)
	SELECT job.organization_id, membership.user_id, job.id, failed.audit_event, 'collection_review',
	       jsonb_strip_nulls(jsonb_build_object('reason', failed.error_code, 'source_id', job.source_id,
	                                           'output_folder_id', job.output_folder_id)) || failed.metadata, now()
	FROM failed
	JOIN ai_audio_jobs AS job ON job.id=failed.audio_job_id
	LEFT JOIN organization_memberships AS membership ON membership.id=job.organization_membership_id
`

// readyReview selects waiting reviews whose job finished and whose segments
// are all transcribed (and summarized, or reserved for two-stage reviews). A
// job whose segments are still candidates is reviewed before its files are
// made: the review judges the cuts between them. to_jsonb reads the phase, so
// a database that Rails has not migrated yet has none.
const readyReview = `
			WHERE review.state='waiting' AND (job.state='completed' OR (job.state='running' AND to_jsonb(job)->>'material_phase'='transcribing')) AND (job.output_folder_id IS NOT NULL OR job.processing_options->>'naming_only' = 'true' OR job.processing_options->>'folder_mode' = 'none')
			  AND (review.next_attempt_at IS NULL OR review.next_attempt_at <= now())
			  AND NOT EXISTS (
			    SELECT 1 FROM ai_browser_audio_runs AS run WHERE run.audio_job_id=job.id
			      AND (run.state IN ('interrupted','ended') OR (run.state='active' AND run.expires_at <= now()))
			  )
			  AND NOT EXISTS (
			  SELECT 1 FROM ai_audio_segments AS segment
			  LEFT JOIN ai_audio_analyses AS analysis ON analysis.ai_audio_segment_id=segment.id
			  WHERE segment.ai_audio_job_id=job.id
			    AND (analysis.transcription_state IS DISTINCT FROM 'succeeded'
			      OR (coalesce(analysis.transcription, '') <> ''
			          AND CASE WHEN job.processing_options->>'collection_pipeline'='two_stage'
			                   THEN analysis.summary_state NOT IN ('queued','succeeded')
			                   ELSE analysis.summary_state IS DISTINCT FROM 'succeeded' END))
			)
`

// submissionTranscribing holds a review of a batch submission back while
// other recordings of the submission are still being transcribed, so that
// the reviews become ready together and share requests. Recordings still
// being split are not waited for: Ruby plans the transcription once they are
// all ready, or left them behind. A batch that has not moved for the
// submission's own waiting time is not waited for either.
const submissionTranscribing = `EXISTS (
			    SELECT 1 FROM ai_audio_submissions AS submission
			    JOIN ai_audio_jobs AS sibling ON sibling.ai_audio_submission_id=submission.id AND sibling.id<>job.id
			    JOIN ai_audio_transcription_batches AS batch ON batch.ai_audio_job_id=sibling.id
			    WHERE submission.id=job.ai_audio_submission_id AND submission.processing_mode='batch'
			      AND batch.state IN ('queued','running')
			      AND batch.updated_at > now() - submission.preparation_timeout_ms * interval '1 millisecond'
			  )`

// submissionQueued is true while a batch submission's own transcription is
// queued: it waits for the other recordings to be planned with them, or for
// its request's turn. Nothing of the job moves then, and that is no stall.
const submissionQueued = `EXISTS (
			        SELECT 1 FROM ai_audio_submissions AS submission
			        JOIN ai_audio_transcription_batches AS batch ON batch.ai_audio_job_id=job.id
			        WHERE submission.id=job.ai_audio_submission_id AND submission.processing_mode='batch'
			          AND batch.state='queued'
			      )`

// upkeep fails expired leases and reviews whose prerequisites failed, and
// skips reviews of jobs without segments. It runs before every claim.
func (s Store) upkeep(ctx context.Context) error {
	if _, err := s.Exec(ctx, `
		WITH failed AS (
			UPDATE ai_audio_collection_reviews
			SET state='failed', error_code='review_timeout', lease_token=NULL, lease_expires_at=NULL, updated_at=now()
			WHERE state IN ('running','applying') AND lease_expires_at <= now()
			RETURNING audio_job_id, error_code, 'failed' AS audit_event, 'unknown' AS usage_state,
			          '{"failure_source":"mitsubachi","failure_code":"review_timeout","failure_class":"timeout"}'::jsonb AS metadata
		)
	`+settleFailedReviews+auditFailedReviews); err != nil {
		return err
	}
	// Nothing to review is not a failure: the state says it was skipped and
	// error_code why. The application shows the reason, so it is recorded here
	// rather than guessed from the segment count there.
	if _, err := s.Exec(ctx, `
		UPDATE ai_audio_collection_reviews AS review
		SET state='skipped', error_code='review_no_segments', updated_at=now()
		FROM ai_audio_jobs AS job
		WHERE review.audio_job_id=job.id AND review.state='waiting' AND job.state='completed'
		  AND NOT EXISTS (SELECT 1 FROM ai_audio_segments WHERE ai_audio_job_id=job.id)
	`); err != nil {
		return err
	}
	if _, err := s.Exec(ctx, `
		WITH candidates AS (
			SELECT review.audio_job_id, NOT prerequisite.failed AS stalled
			FROM ai_audio_collection_reviews AS review
			JOIN ai_audio_jobs AS job ON job.id=review.audio_job_id
			CROSS JOIN LATERAL (SELECT EXISTS (
			      SELECT 1 FROM ai_audio_segments AS segment
			      JOIN ai_audio_analyses AS analysis ON analysis.ai_audio_segment_id=segment.id
			      WHERE segment.ai_audio_job_id=job.id
			        AND (analysis.transcription_state='failed' OR analysis.summary_state='failed')
			    ) AS failed) AS prerequisite
			WHERE review.state='waiting' AND job.processing_options->>'collection_pipeline'='two_stage'
			  AND (
			    prerequisite.failed
			    OR (
			      -- Stalled: nothing of the job moved for 30 minutes and
			      -- nothing is waiting for a reason. A quota wait, a
			      -- scheduled retry, an allocation wait or work under a
			      -- live lease is waiting, however long it takes. So are a
			      -- batch submission's recordings while they wait for the
			      -- others, before their transcription or after it.
			      review.updated_at < now() - interval '30 minutes'
			      AND (review.next_attempt_at IS NULL OR review.next_attempt_at <= now())
			      AND NOT EXISTS (SELECT 1 FROM ai_browser_audio_runs WHERE audio_job_id=job.id
			        AND state='active' AND expires_at > now())
			      AND NOT `+submissionQueued+`
			      AND NOT (EXISTS (SELECT 1 FROM ai_audio_submissions WHERE id=job.ai_audio_submission_id AND processing_mode='batch') AND NOT EXISTS (
			        SELECT 1 FROM ai_audio_segments AS segment
			        LEFT JOIN ai_audio_analyses AS analysis ON analysis.ai_audio_segment_id=segment.id
			        WHERE segment.ai_audio_job_id=job.id
			          AND (analysis.transcription_state IS DISTINCT FROM 'succeeded'
			            OR (coalesce(analysis.transcription, '') <> '' AND analysis.summary_state NOT IN ('queued','succeeded')))
			      ))
			      AND NOT EXISTS (
			        SELECT 1 FROM ai_audio_segments AS segment
			        JOIN ai_audio_analyses AS analysis ON analysis.ai_audio_segment_id=segment.id
			        WHERE segment.ai_audio_job_id=job.id
			          AND (analysis.updated_at >= now() - interval '30 minutes' OR analysis.lease_expires_at > now()
			               OR analysis.available_at > now())
			      )
			      AND NOT EXISTS (
			        SELECT 1 FROM ai_audio_transcription_batches AS batch
			        WHERE batch.ai_audio_job_id=job.id
			          AND (batch.updated_at >= now() - interval '30 minutes'
			               OR (batch.state IN ('queued','quota_waiting') AND batch.available_at > now())
			               OR (batch.state='running' AND batch.lease_expires_at > now()))
			      )
			    )
			  )
			ORDER BY review.audio_job_id FOR UPDATE OF review SKIP LOCKED LIMIT 50
		), failed AS (
			UPDATE ai_audio_collection_reviews AS review
			-- A transcription or summary that failed stops the review
			-- (review_prerequisite_failed); work that stopped moving without
			-- a reason to wait is stalled (review_stalled). Neither is a
			-- provider failure, nor a result made stale by a changed source.
			SET state='failed', error_code=CASE WHEN candidates.stalled THEN 'review_stalled' ELSE 'review_prerequisite_failed' END,
			    next_attempt_at=NULL, updated_at=now()
			FROM candidates WHERE review.audio_job_id=candidates.audio_job_id
			RETURNING review.audio_job_id, review.error_code, 'failed' AS audit_event,
				CASE WHEN review.retry_count > 0 OR review.stage_progress IS NOT NULL OR review.result IS NOT NULL
				     THEN 'unknown' ELSE 'released' END AS usage_state,
				jsonb_build_object('failure_source', 'mitsubachi', 'failure_code', review.error_code,
				  'failure_class', CASE WHEN candidates.stalled THEN 'stalled' ELSE 'prerequisite' END) AS metadata
		)
	`+settleFailedReviews+auditFailedReviews); err != nil {
		return err
	}
	// A summary queued after its review failed (a person retried the segment)
	// was never sent by that review: release its reservation. Summaries that
	// were queued when the review failed were settled with that failure.
	if _, err := s.Exec(ctx, `
		WITH failed AS (
			SELECT review.audio_job_id, 'failed' AS audit_event, 'released' AS usage_state
			FROM ai_audio_collection_reviews AS review
			JOIN ai_audio_jobs AS job ON job.id=review.audio_job_id
			WHERE review.state='failed' AND job.processing_options->>'collection_pipeline'='two_stage'
			  AND EXISTS (
			    SELECT 1 FROM ai_audio_segments AS segment
			    JOIN ai_audio_analyses AS analysis ON analysis.ai_audio_segment_id=segment.id
			    WHERE segment.ai_audio_job_id=job.id AND analysis.summary_state='queued'
			  )
			ORDER BY review.audio_job_id FOR UPDATE OF review SKIP LOCKED LIMIT 50
		)
	`+settleFailedReviews+" SELECT 1"); err != nil {
		return err
	}
	return nil
}

// LeaseReviews leases up to limit ready reviews in one statement, at most
// perOwner of each organization member, oldest first. The pool in the
// worker groups them; the database stays the record of what is leased.
func (s Store) LeaseReviews(ctx context.Context, limit, perOwner int) ([]collectionreview.Job, error) {
	if limit < 1 {
		return nil, nil
	}
	if err := s.upkeep(ctx); err != nil {
		return nil, err
	}
	tokens := make([]string, limit)
	for i := range tokens {
		token := make([]byte, 32)
		if _, err := rand.Read(token); err != nil {
			return nil, err
		}
		tokens[i] = hex.EncodeToString(token)
	}
	rows, err := s.Query(ctx, `
		WITH ready AS (
			SELECT review.audio_job_id,
			       row_number() OVER (PARTITION BY job.organization_id, job.organization_membership_id
			                          ORDER BY coalesce(review.next_attempt_at, review.updated_at), review.audio_job_id) AS owner_rank
			FROM ai_audio_collection_reviews AS review
			JOIN ai_audio_jobs AS job ON job.id=review.audio_job_id
	`+readyReview+` AND NOT `+submissionTranscribing+`
		), candidate AS (
			SELECT review.audio_job_id, coalesce(review.next_attempt_at, review.updated_at) AS ready_at
			FROM ai_audio_collection_reviews AS review JOIN ready USING (audio_job_id)
			WHERE ready.owner_rank <= $2
			ORDER BY coalesce(review.next_attempt_at, review.updated_at), review.audio_job_id
			FOR UPDATE OF review SKIP LOCKED LIMIT $1
		), numbered AS (
			SELECT audio_job_id, ready_at, row_number() OVER (ORDER BY audio_job_id) AS position FROM candidate
		)
		UPDATE ai_audio_collection_reviews AS review
		SET state=CASE WHEN review.result IS NULL THEN 'running' ELSE 'applying' END,
		    lease_token=token.value, lease_expires_at=now() + interval '10 minutes', updated_at=now(),
		    next_attempt_at=NULL, error_code=NULL
		FROM numbered JOIN unnest($3::text[]) WITH ORDINALITY AS token(value, position) USING (position)
		     CROSS JOIN LATERAL (
		       -- Size of the review's request, for the pool to fill requests by.
		       SELECT count(*)::int AS segments, coalesce(sum(octet_length(analysis.transcription)), 0)::int AS bytes
		       FROM ai_audio_segments AS segment
		       LEFT JOIN ai_audio_analyses AS analysis ON analysis.ai_audio_segment_id=segment.id
		       WHERE segment.ai_audio_job_id=numbered.audio_job_id
		     ) AS size,
		     ai_audio_jobs AS job
		WHERE review.audio_job_id=numbered.audio_job_id AND job.id=review.audio_job_id
		RETURNING review.audio_job_id, review.lease_token, review.input, review.result,
		          coalesce(job.processing_options->>'collection_pipeline'='two_stage', false),
		          coalesce(job.processing_options->>'proper_noun_correction'='true', false), review.stage_progress,
		          job.organization_id, job.organization_membership_id, coalesce(job.submission_id::text, ''), numbered.ready_at,
		          size.segments, size.bytes
	`, limit, max(perOwner, 1), tokens)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []collectionreview.Job
	for rows.Next() {
		var job collectionreview.Job
		if err := rows.Scan(&job.ID, &job.Token, &job.Input, &job.Plan, &job.TwoStage, &job.ProperNouns, &job.Progress,
			&job.OrganizationID, &job.MembershipID, &job.SubmissionID, &job.ReadyAt, &job.Segments, &job.TextBytes); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// ReleaseReviews returns leased reviews that never started to the queue,
// keeping their progress, so another worker can take them at once.
func (s Store) ReleaseReviews(ctx context.Context, jobs []collectionreview.Job) error {
	ids, tokens := make([]int64, len(jobs)), make([]string, len(jobs))
	for i, job := range jobs {
		ids[i], tokens[i] = job.ID, job.Token
	}
	_, err := s.Exec(ctx, `
		UPDATE ai_audio_collection_reviews AS review
		SET state='waiting', lease_token=NULL, lease_expires_at=NULL, updated_at=now()
		FROM unnest($1::bigint[], $2::text[]) AS lease(id, token)
		WHERE review.audio_job_id=lease.id AND review.lease_token=lease.token
		  AND review.state IN ('running','applying') AND review.lease_expires_at > now()
	`, ids, tokens)
	return err
}

// RenewLeases extends the leases of reviews held in the pool, in one
// statement, and returns the ids whose lease was lost.
func (s Store) RenewLeases(ctx context.Context, jobs []collectionreview.Job) ([]int64, error) {
	ids, tokens := make([]int64, len(jobs)), make([]string, len(jobs))
	for i, job := range jobs {
		ids[i], tokens[i] = job.ID, job.Token
	}
	rows, err := s.Query(ctx, `
		WITH renewed AS (
			UPDATE ai_audio_collection_reviews AS review
			SET lease_expires_at=now() + interval '10 minutes', updated_at=now()
			FROM unnest($1::bigint[], $2::text[]) AS lease(id, token)
			WHERE review.audio_job_id=lease.id AND review.lease_token=lease.token
			  AND review.state IN ('running','applying') AND review.lease_expires_at > now()
			RETURNING review.audio_job_id
		)
		SELECT id FROM unnest($1::bigint[]) AS id WHERE id NOT IN (SELECT audio_job_id FROM renewed)
	`, ids, tokens)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lost []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		lost = append(lost, id)
	}
	return lost, rows.Err()
}

func (s Store) RenewLease(ctx context.Context, job collectionreview.Job) error {
	changed, err := s.Exec(ctx, `
		UPDATE ai_audio_collection_reviews
		SET lease_expires_at=now() + interval '10 minutes', updated_at=now()
		WHERE audio_job_id=$1 AND lease_token=$2 AND state='running' AND lease_expires_at > now()
	`, job.ID, job.Token)
	if err == nil && changed.RowsAffected() != 1 {
		return errors.New("collection review lease expired")
	}
	return err
}

func (s Store) SaveProgress(ctx context.Context, job collectionreview.Job, input collectionreview.Input, progress collectionreview.Progress, record collectionreview.StageRecord) error {
	var inputTokens, outputTokens *int64
	if record.Usage != nil {
		inputTokens, outputTokens = &record.Usage.InputTokens, &record.Usage.OutputTokens
	}
	requests := 0
	if record.Primary {
		requests = 1
	}
	changed, err := s.Exec(ctx, `
		WITH saved AS (
		    UPDATE ai_audio_collection_reviews
		    SET input=$3, stage_progress=$4, updated_at=now(), lease_expires_at=now() + interval '10 minutes'
		    WHERE audio_job_id=$1 AND lease_token=$2 AND state='running' AND lease_expires_at > now()
		    RETURNING audio_job_id
		)
		INSERT INTO ai_audit_events (organization_id, actor_user_id, audio_job_id, event, operation, details, created_at)
		SELECT job.organization_id, membership.user_id, job.id, 'stage_saved', 'collection_review',
		    jsonb_strip_nulls(jsonb_build_object('stage', $5::text, 'gateway_request_id', NULLIF($6::text, ''),
		        'saved_count', $7::integer, 'source_id', job.source_id, 'submission_id', job.submission_id,
		        'aggregate_size', NULLIF($8::integer, 0), 'request_count', $9::integer,
		        'input_tokens', $10::bigint, 'output_tokens', $11::bigint, 'decision_id', NULLIF($12::text, ''),
		        'model', NULLIF($13::text, ''))), now()
		FROM saved JOIN ai_audio_jobs AS job ON job.id=saved.audio_job_id
		LEFT JOIN organization_memberships AS membership ON membership.id=job.organization_membership_id
	`, job.ID, job.Token, input, progress, record.Stage, record.RequestID, record.Saved,
		record.Documents, requests, inputTokens, outputTokens, job.DecisionID, record.Model)
	if err == nil && changed.RowsAffected() != 1 {
		return errors.New("collection review lease expired")
	}
	return err
}

// RecordDispatch records, on each review, the pool's decision to send it:
// the reason, how long the group waited and its size. Nothing of the
// recordings' content is recorded.
func (s Store) RecordDispatch(ctx context.Context, jobs []collectionreview.Job, decision collectionreview.Decision) error {
	ids := make([]int64, len(jobs))
	for i, job := range jobs {
		ids[i] = job.ID
	}
	_, err := s.Exec(ctx, `
		INSERT INTO ai_audit_events (organization_id, actor_user_id, audio_job_id, event, operation, details, created_at)
		SELECT job.organization_id, membership.user_id, job.id, 'dispatched', 'collection_review',
		    jsonb_strip_nulls(jsonb_build_object('decision_id', $2::text, 'reason', $3::text, 'waited_ms', $4::bigint,
		        'review_count', $5::integer, 'segment_count', $6::integer, 'estimated_bytes', $7::integer,
		        'submission_id', job.submission_id)), now()
		FROM ai_audio_jobs AS job
		LEFT JOIN organization_memberships AS membership ON membership.id=job.organization_membership_id
		WHERE job.id = ANY($1::bigint[])
	`, ids, decision.ID, decision.Reason, decision.Waited.Milliseconds(), len(jobs), decision.Segments, decision.Bytes)
	return err
}

func (s Store) RecordProviderPosts(ctx context.Context, job collectionreview.Job, stage string, posts []audioanalysis.ProviderPost) error {
	_, err := s.Exec(ctx, `
		INSERT INTO ai_audit_events (organization_id, actor_user_id, audio_job_id, event, operation, details, created_at)
		SELECT job.organization_id, membership.user_id, job.id, 'provider_post', 'collection_review',
		    jsonb_strip_nulls(jsonb_build_object('stage', NULLIF($2::text, ''))) || jsonb_build_object('provider_posts', $3::jsonb), now()
		FROM ai_audio_jobs AS job
		LEFT JOIN organization_memberships AS membership ON membership.id=job.organization_membership_id
		WHERE job.id=$1
	`, job.ID, stage, posts)
	return err
}

// RecordComputations adds one event for each. What was sent is only there
// where the computation failed. It holds the transcript, so it is kept beside
// the record and not in it: lists read the record alone.
func (s Store) RecordComputations(ctx context.Context, job collectionreview.Job, stage, requestID string, computations []audioanalysis.Computation) error {
	_, err := s.Exec(ctx, `
		INSERT INTO ai_audit_events (organization_id, actor_user_id, audio_job_id, event, operation, details, created_at)
		SELECT job.organization_id, membership.user_id, job.id, 'computation', 'collection_review',
		    jsonb_strip_nulls(jsonb_build_object('stage', NULLIF($2::text, ''), 'gateway_request_id', NULLIF($3::text, ''),
		        'request', computation.record->'request')) || jsonb_build_object('computation', computation.record - 'request'), now()
		FROM ai_audio_jobs AS job
		LEFT JOIN organization_memberships AS membership ON membership.id=job.organization_membership_id
		CROSS JOIN LATERAL jsonb_array_elements($4::jsonb) WITH ORDINALITY AS computation(record, position)
		WHERE job.id=$1 AND jsonb_typeof(computation.record)='object'
		ORDER BY computation.position
	`, job.ID, stage, requestID, computations)
	return err
}

// RecordProviderResponse keeps an HTTP 2xx answer of the provider that could
// not be used, as received, on the first review of the request.
func (s Store) RecordProviderResponse(ctx context.Context, job collectionreview.Job, stage string, failure audioanalysis.Failure) error {
	_, err := s.Exec(ctx, `
		INSERT INTO ai_audit_events (organization_id, actor_user_id, audio_job_id, event, operation, details, created_at)
		SELECT job.organization_id, membership.user_id, job.id, 'provider_response', 'collection_review',
		    jsonb_strip_nulls(jsonb_build_object('stage', NULLIF($2::text, ''), 'gateway_request_id', NULLIF($3::text, ''),
		        'model', NULLIF($4::text, ''), 'failure_code', $5::text, 'provider_status', $6::integer,
		        'validation', $8::jsonb, 'provider_response', $7::text)), now()
		FROM ai_audio_jobs AS job
		LEFT JOIN organization_memberships AS membership ON membership.id=job.organization_membership_id
		WHERE job.id=$1
	`, job.ID, stage, failure.RequestID, failure.Model, failure.Code, failure.ProviderStatus, failure.ProviderResponse, failure.Validation)
	return err
}

func (s Store) Checkpoint(ctx context.Context, job collectionreview.Job, input collectionreview.Input, result collectionreview.Result) error {
	changed, err := s.Exec(ctx, `
		UPDATE ai_audio_collection_reviews SET state='applying', input=$3, result=$4, updated_at=now()
		WHERE audio_job_id=$1 AND lease_token=$2 AND state='running' AND lease_expires_at > now()
	`, job.ID, job.Token, input, result)
	if err == nil && changed.RowsAffected() != 1 {
		err = errors.New("collection review lease expired")
	}
	return err
}

// reviewClass is who stopped a review that ended without a provider answer
// to blame: Mitsubachi's own work, or a result that could not be applied.
func reviewClass(code string) string {
	switch code {
	case "review_apply_rejected", "review_apply_failed":
		return audioanalysis.ClassApplyFailed
	case "review_invalid":
		return audioanalysis.ClassRejected
	case "review_stale":
		return audioanalysis.ClassStale
	}
	return audioanalysis.ClassInternal
}

func (s Store) Finish(ctx context.Context, job collectionreview.Job, code string, cause error) error {
	if code != "" {
		failure := audioanalysis.Failure{Source: "mitsubachi", Code: code, Class: reviewClass(code)}
		var upstream *audioanalysis.GatewayError
		if errors.As(cause, &upstream) {
			failure = upstream.Failure
			// Both are recorded once for the request (RecordProviderPosts,
			// RecordProviderResponse), not on every review it carried.
			failure.ProviderPosts, failure.ProviderResponse = nil, ""
			failure.Class = audioanalysis.ClassOf(failure)
		}
		// A provider failure, or an input the application could not serve,
		// can leave the review queued: a quota wait until
		// the quota recovers, without counting a retry, or a transient failure
		// after a capped exponential backoff, at most twice. Saved stages are
		// kept, so the next attempt continues where this one stopped.
		schedule, quotaDelay, allocation := "", 0, false
		if code == "review_provider_failed" {
			now := time.Now()
			if retryAt, ok := audioanalysis.QuotaWait(cause, now); ok {
				failure = audioanalysis.Classify(failure, cause, now)
				schedule, quotaDelay = "quota", max(1, int(math.Ceil(retryAt.Sub(now).Seconds())))
			} else if errors.As(cause, &upstream) && audioanalysis.Transient(cause) {
				schedule = "transient"
			}
		} else if retryAt, ok := audioanalysis.QuotaWait(cause, time.Now()); ok && code == "review_source_unavailable" {
			// The organization's allocation is used up until retryAt (Ruby
			// answered the input with a recovery time): wait like a quota.
			failure = audioanalysis.AllocationFailure(retryAt)
			schedule, quotaDelay, allocation = "quota", max(1, int(math.Ceil(time.Until(retryAt).Seconds()))), true
		} else if code == "review_source_unavailable" && errors.Is(cause, collectionreview.ErrSourceUnavailable) {
			// The application could not be reached: read the input again later.
			schedule = "transient"
		}
		metadata, err := json.Marshal(failure)
		if err != nil {
			return err
		}
		changed, err := s.Exec(ctx, `
			WITH attempt AS (
				SELECT audio_job_id, CASE
				    WHEN state<>'running' THEN NULL
				    WHEN $5='quota' THEN $6::integer
				    WHEN $5='transient' AND retry_count < 2 THEN least(300, 15 * power(2, retry_count + 1))::integer
				    END AS delay
				FROM ai_audio_collection_reviews
				WHERE audio_job_id=$1 AND lease_token=$2 AND state IN ('running','applying') AND lease_expires_at > now()
				FOR UPDATE
			), failed AS (
				UPDATE ai_audio_collection_reviews AS review
				SET state=CASE WHEN attempt.delay IS NULL THEN 'failed' ELSE 'waiting' END,
				    error_code=CASE WHEN attempt.delay IS NULL THEN $3 WHEN $5='quota' THEN 'quota_waiting' ELSE 'retry_scheduled' END,
				    lease_token=NULL, lease_expires_at=NULL, updated_at=now(),
				    next_attempt_at=now() + make_interval(secs => attempt.delay),
				    allocation_wait=($5='quota' AND $8::boolean),
				    retry_count=review.retry_count + CASE WHEN attempt.delay IS NULL OR $5='quota' THEN 0 ELSE 1 END
				FROM attempt WHERE review.audio_job_id=attempt.audio_job_id
				RETURNING review.audio_job_id, $3::text AS error_code,
				    CASE WHEN attempt.delay IS NULL THEN 'failed' WHEN $5='quota' THEN 'quota_wait' ELSE 'retry_scheduled' END AS audit_event,
				    CASE WHEN $7 OR review.retry_count > 0 OR review.stage_progress IS NOT NULL OR review.result IS NOT NULL
				         THEN 'unknown' ELSE 'released' END AS usage_state,
				    $4::jsonb || CASE WHEN attempt.delay IS NULL THEN '{}'::jsonb ELSE
				        jsonb_build_object('retry_attempt', review.retry_count, 'retry_delay_seconds', attempt.delay) END AS metadata
			)
		`+settleFailedReviews+auditFailedReviews, job.ID, job.Token, code, metadata, schedule, quotaDelay, job.MayHaveInferred, allocation)
		if err != nil || changed.RowsAffected() == 1 {
			return err
		}
	}

	// Rails commits the file updates, success state and audit event together.
	// A lost response from Rails must not turn that completed review into a failure.
	var applied bool
	if err := s.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ai_audio_collection_reviews WHERE audio_job_id=$1 AND state='succeeded')`, job.ID).Scan(&applied); err != nil {
		return err
	}
	if !applied {
		return errors.New("collection review lease expired or application did not finish")
	}
	return nil
}
