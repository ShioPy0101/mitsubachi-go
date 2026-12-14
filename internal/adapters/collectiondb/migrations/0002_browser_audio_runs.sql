CREATE TABLE ai_browser_audio_runs (
    audio_job_id bigint PRIMARY KEY REFERENCES ai_audio_jobs(id) ON DELETE CASCADE,
    state text NOT NULL CHECK (state IN ('active', 'interrupted', 'ended', 'handed_off')),
    lease_token uuid,
    expires_at timestamptz,
    CHECK ((state = 'active') = (lease_token IS NOT NULL AND expires_at IS NOT NULL))
);

CREATE FUNCTION transition_ai_browser_audio_run(job_id bigint, action text, token uuid) RETURNS boolean
LANGUAGE sql AS $$
    WITH changed AS (
        UPDATE ai_browser_audio_runs
        SET state = CASE WHEN action = 'pause' THEN 'interrupted'
                         WHEN action = 'end' THEN 'ended'
                         WHEN action = 'handoff' THEN 'handed_off'
                         ELSE 'active' END,
            lease_token = CASE WHEN action IN ('resume', 'heartbeat') THEN token END,
            expires_at = CASE WHEN action IN ('resume', 'heartbeat') THEN now() + interval '90 seconds' END
        WHERE audio_job_id = job_id AND (
            (action IN ('resume', 'end') AND
                (state = 'interrupted' OR (state = 'active' AND expires_at <= now())))
            OR (action IN ('pause', 'heartbeat', 'handoff') AND state = 'active'
                AND lease_token = token AND expires_at > now())
        )
        RETURNING 1
    )
    SELECT EXISTS (SELECT 1 FROM changed);
$$;
