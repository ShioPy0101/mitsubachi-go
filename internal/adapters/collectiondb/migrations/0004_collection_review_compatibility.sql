ALTER TABLE ai_audio_collection_reviews
    ADD COLUMN IF NOT EXISTS next_attempt_at timestamptz,
    ADD COLUMN IF NOT EXISTS retry_count integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS stage_progress jsonb;

CREATE OR REPLACE FUNCTION retry_ai_audio_collection_review(job_id bigint) RETURNS boolean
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
