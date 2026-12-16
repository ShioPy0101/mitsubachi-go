-- A person (the uploader or a system administrator) may cancel work that
-- waits for a quota to recover. The review stops as review_cancelled: it is
-- not a failure of anyone's, and retry_ai_audio_collection_review starts it
-- again later. Saved stages are kept.
--
-- The review is cancelled when it waits for a quota itself, or when it waits
-- for a transcription or summary that Rails cancelled in the same transaction
-- (error_code quota_wait_cancelled): otherwise upkeep would take the cancelled
-- prerequisite for a failure. A retry wait (provider failure backoff) of the
-- review alone is not cancelled. Rails calls this function and never writes
-- the table itself.
CREATE FUNCTION cancel_ai_audio_collection_quota_wait(job_id bigint) RETURNS boolean
LANGUAGE sql AS $$
    WITH changed AS (
        UPDATE ai_audio_collection_reviews AS review
           SET state = 'failed', error_code = 'review_cancelled', next_attempt_at = NULL, updated_at = now()
         WHERE review.audio_job_id = job_id AND review.state = 'waiting'
           AND (review.error_code = 'quota_waiting' OR EXISTS (
                SELECT 1 FROM ai_audio_segments AS segment
                JOIN ai_audio_analyses AS analysis ON analysis.ai_audio_segment_id = segment.id
                WHERE segment.ai_audio_job_id = job_id AND analysis.error_code = 'quota_wait_cancelled'))
        RETURNING 1
    )
    SELECT EXISTS (SELECT 1 FROM changed);
$$;
