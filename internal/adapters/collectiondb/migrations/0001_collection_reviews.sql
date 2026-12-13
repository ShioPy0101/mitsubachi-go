CREATE TABLE ai_audio_collection_reviews (
    audio_job_id bigint PRIMARY KEY REFERENCES ai_audio_jobs(id) ON DELETE CASCADE,
    state text NOT NULL DEFAULT 'waiting'
        CHECK (state IN ('waiting', 'running', 'applying', 'succeeded', 'failed', 'skipped')),
    lease_token text,
    lease_expires_at timestamptz,
    input jsonb,
    result jsonb,
    error_code text,
    next_attempt_at timestamptz,
    retry_count integer NOT NULL DEFAULT 0,
    stage_progress jsonb,
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ai_audio_collection_reviews_state_job
    ON ai_audio_collection_reviews (state, audio_job_id);

CREATE FUNCTION enqueue_ai_audio_collection_review(job_id bigint) RETURNS boolean
LANGUAGE sql AS $$
    WITH added AS (
        INSERT INTO ai_audio_collection_reviews (audio_job_id) VALUES (job_id)
        ON CONFLICT DO NOTHING
        RETURNING 1
    )
    SELECT EXISTS (SELECT 1 FROM added);
$$;

CREATE FUNCTION retry_ai_audio_collection_review(job_id bigint) RETURNS boolean
LANGUAGE sql AS $$
    WITH changed AS (
        UPDATE ai_audio_collection_reviews
           SET state = 'waiting', updated_at = now(), error_code = NULL,
               next_attempt_at = NULL, retry_count = 0,
               input = CASE WHEN error_code = 'review_apply_rejected' THEN NULL ELSE input END,
               result = CASE WHEN error_code = 'review_apply_rejected' THEN NULL ELSE result END
         WHERE audio_job_id = job_id AND state = 'failed'
        RETURNING 1
    )
    SELECT EXISTS (SELECT 1 FROM changed);
$$;

CREATE FUNCTION finish_ai_audio_collection_apply(job_id bigint, token text) RETURNS boolean
LANGUAGE sql AS $$
    WITH changed AS (
        UPDATE ai_audio_collection_reviews
           SET state = 'succeeded', lease_token = NULL, lease_expires_at = NULL, updated_at = now()
         WHERE audio_job_id = job_id AND state = 'applying'
           AND lease_token = token AND lease_expires_at > now()
        RETURNING 1
    )
    SELECT EXISTS (SELECT 1 FROM changed);
$$;
