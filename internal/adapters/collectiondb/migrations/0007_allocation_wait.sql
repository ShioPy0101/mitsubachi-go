-- A review that waits for the organization's own allocation (Ruby refused
-- its input with a recovery time) is kept apart from one that waits for a
-- provider quota. When an administrator relaxes the organization's limits,
-- Rails asks for the first kind to be tried now; provider waits keep their
-- recovery time. Rails calls the function and never writes the table itself.
ALTER TABLE ai_audio_collection_reviews ADD COLUMN IF NOT EXISTS allocation_wait boolean NOT NULL DEFAULT false;

CREATE FUNCTION wake_ai_audio_collection_allocation_waits(organization_ids bigint[]) RETURNS integer
LANGUAGE sql AS $$
    WITH changed AS (
        UPDATE ai_audio_collection_reviews AS review
           SET next_attempt_at = now(), updated_at = now()
          FROM ai_audio_jobs AS job
         WHERE job.id = review.audio_job_id AND job.organization_id = ANY(organization_ids)
           AND review.state = 'waiting' AND review.error_code = 'quota_waiting'
           AND review.allocation_wait AND review.next_attempt_at > now()
        RETURNING 1
    )
    SELECT count(*)::integer FROM changed;
$$;
