package collectiondb

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"

	"github.com/ShioPy0101/mitsubachi-go/internal/application/collectionreview"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/0001_collection_reviews.sql
var collectionSchema string

//go:embed migrations/0002_browser_audio_runs.sql
var browserRunSchema string

type Store struct {
	*pgxpool.Pool
}

func (s Store) Migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(511090271949834914)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS ai_collection_schema_migrations (version bigint PRIMARY KEY)`); err != nil {
			return err
		}
		for index, migration := range []string{collectionSchema, browserRunSchema} {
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

func (s Store) Claim(ctx context.Context) (*collectionreview.Job, error) {
	if _, err := s.Exec(ctx, `
		UPDATE ai_audio_collection_reviews
		SET state='failed', error_code='review_timeout', lease_token=NULL, lease_expires_at=NULL, updated_at=now()
		WHERE state IN ('running','applying') AND lease_expires_at <= now()
	`); err != nil {
		return nil, err
	}
	if _, err := s.Exec(ctx, `
		UPDATE ai_audio_collection_reviews AS review
		SET state='skipped', updated_at=now()
		FROM ai_audio_jobs AS job
		WHERE review.audio_job_id=job.id AND review.state='waiting' AND job.state='completed'
		  AND NOT EXISTS (SELECT 1 FROM ai_audio_segments WHERE ai_audio_job_id=job.id)
	`); err != nil {
		return nil, err
	}
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return nil, err
	}
	var job collectionreview.Job
	err := s.QueryRow(ctx, `
		WITH candidate AS (
			SELECT review.audio_job_id
			FROM ai_audio_collection_reviews AS review
			JOIN ai_audio_jobs AS job ON job.id=review.audio_job_id
			WHERE review.state='waiting' AND job.state='completed' AND job.output_folder_id IS NOT NULL
			  AND NOT EXISTS (
			  SELECT 1 FROM ai_audio_segments AS segment
			  LEFT JOIN ai_audio_analyses AS analysis ON analysis.ai_audio_segment_id=segment.id
			  WHERE segment.ai_audio_job_id=job.id
			    AND (analysis.transcription_state IS DISTINCT FROM 'succeeded'
			      OR (coalesce(analysis.transcription, '') <> '' AND (
			        analysis.summary_state IS DISTINCT FROM 'succeeded'
			        OR analysis.summary->>'correction_status' = 'not_applied')))
			)
			ORDER BY review.audio_job_id FOR UPDATE OF review SKIP LOCKED LIMIT 1
		)
		UPDATE ai_audio_collection_reviews AS review
		SET state=CASE WHEN result IS NULL THEN 'running' ELSE 'applying' END,
		    lease_token=$1, lease_expires_at=now() + interval '10 minutes', updated_at=now()
		FROM candidate WHERE review.audio_job_id=candidate.audio_job_id
		RETURNING review.audio_job_id, lease_token, input, result
	`, hex.EncodeToString(token)).Scan(&job.ID, &job.Token, &job.Input, &job.Plan)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &job, err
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

func (s Store) Finish(ctx context.Context, job collectionreview.Job, code string) error {
	state := "succeeded"
	if code != "" {
		state = "failed"
	}
	changed, err := s.Exec(ctx, `
		UPDATE ai_audio_collection_reviews
		SET state=$3, error_code=nullif($4,''), lease_token=NULL, lease_expires_at=NULL, updated_at=now()
		WHERE audio_job_id=$1 AND lease_token=$2 AND state IN ('running','applying') AND lease_expires_at > now()
	`, job.ID, job.Token, state, code)
	if err == nil && changed.RowsAffected() != 1 {
		var applied bool
		err = s.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ai_audio_collection_reviews WHERE audio_job_id=$1 AND state='succeeded')`, job.ID).Scan(&applied)
		if err == nil && !applied {
			err = errors.New("collection review lease expired")
		}
	}
	return err
}
